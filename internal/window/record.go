package window

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

// PublicTurn represents a single turn that appeared on the shared screen.
// Everything in PublicRecord is visible to both the human and Agent participants;
// private Agent reasoning/thinking never enters PublicRecord.
type PublicTurn struct {
	agent.BackgroundWarnings
	SessionID      string                `json:"session_id,omitempty"`
	VMGeneration   int                   `json:"vm_generation,omitempty"`
	EventID        string                `json:"event_id,omitempty"`
	ParentEventID  string                `json:"parent_event_id,omitempty"`
	CallID         string                `json:"call_id,omitempty"`
	TurnSeq        int64                 `json:"turn_seq"`
	VMSeq          int64                 `json:"vm_seq,omitempty"`
	ParentTurnSeq  int64                 `json:"parent_turn_seq,omitempty"`
	FloorFrameID   uint64                `json:"floor_frame_id,omitempty"`
	Actor          string                `json:"actor"`
	ActorKind      console.ActorKind     `json:"actor_kind,omitempty"`
	TargetActor    string                `json:"target_actor,omitempty"`
	FloorDepth     int                   `json:"floor_depth"`
	Timestamp      time.Time             `json:"timestamp"`
	Code           string                `json:"code"`
	CommentText    string                `json:"comment_text,omitempty"`
	IsHuman        bool                  `json:"is_human"`
	IsCommentOnly  bool                  `json:"is_comment_only,omitempty"`
	Status         mode.Status           `json:"status"`
	HasResult      bool                  `json:"has_result,omitempty"`
	Result         any                   `json:"result,omitempty"`
	ValueAvailable bool                  `json:"value_available,omitempty"`
	IsNull         bool                  `json:"is_null,omitempty"`
	IsUndefined    bool                  `json:"is_undefined,omitempty"`
	Preview        bool                  `json:"preview,omitempty"`
	Truncated      bool                  `json:"truncated,omitempty"`
	Logs           []mode.LogEntry       `json:"logs,omitempty"`
	LogsTruncated  bool                  `json:"logs_truncated,omitempty"`
	LogsDropped    int                   `json:"logs_dropped,omitempty"`
	BackgroundLogs bool                  `json:"background_logs,omitempty"`
	Notice         string                `json:"notice,omitempty"`
	ErrorMessage   string                `json:"error_message,omitempty"`
	Error          *agent.ToolError      `json:"error,omitempty"`
	Receipts       *receipts.TurnSummary `json:"receipts,omitempty"`
	// FoldedCode, FoldedResult, and FoldedLines freeze the screen-folded view at
	// append time so immutable scrollback and Agent context remain identical even
	// if session.set({ fold }) changes thresholds later.
	FoldedCode   string `json:"folded_code,omitempty"`
	FoldedResult string `json:"folded_result,omitempty"`
	FoldedLines  int    `json:"folded_lines,omitempty"`
}

// PublicRecord maintains the append-only shared screen transcript for a Window.
type PublicRecord struct {
	mu       sync.RWMutex
	nextSeq  int64
	turns    []PublicTurn
	bySeq    map[int64]int
	renderer *console.Renderer
	recent   []boundTurn
}

// Keep the physical VM identity out of serialized public turns. A logical
// session can be reattached or rebuilt while its transcript survives.
type boundTurn struct {
	vmID string
	seq  int64
}

// NewPublicRecord creates a PublicRecord sharing renderer's folding thresholds.
func NewPublicRecord(r *console.Renderer) *PublicRecord {
	if r == nil {
		r = console.NewRenderer(nil, console.RenderConfig{Color: false})
	}
	return &PublicRecord{
		bySeq:    make(map[int64]int),
		renderer: r,
	}
}

// NextSeq reserves the next monotonic public turn sequence number without
// appending yet (so in-turn expression capture can bind `_n` to the exact seq).
func (p *PublicRecord) NextSeq() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextSeq++
	return p.nextSeq
}

// Append adds a turn to the shared public record, freezing its screen-aligned
// folded code & result views and returning its monotonic public turn sequence.
func (p *PublicRecord) Append(turn PublicTurn) int64 {
	return p.appendVM("", turn)
}

func hasNumberedResult(r mode.Result) bool {
	return r.TurnSeq > 0 && r.ResultRef == fmt.Sprintf("_%d", r.TurnSeq)
}

func (p *PublicRecord) appendVM(vmID string, turn PublicTurn) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Guarantee strictly unique monotonic TurnSeq values (never duplicate an existing seq).
	if turn.TurnSeq <= 0 {
		p.nextSeq++
		turn.TurnSeq = p.nextSeq
	} else if _, exists := p.bySeq[turn.TurnSeq]; exists {
		p.nextSeq++
		turn.TurnSeq = p.nextSeq
	} else if turn.TurnSeq > p.nextSeq {
		p.nextSeq = turn.TurnSeq
	}
	if turn.Timestamp.IsZero() {
		turn.Timestamp = time.Now().UTC()
	}
	turn.BackgroundSourceWarnings = slices.Clone(turn.BackgroundSourceWarnings)
	if len(turn.Logs) > 0 {
		turn.Logs = append([]mode.LogEntry(nil), turn.Logs...)
	}
	if turn.Error != nil {
		cpErr := *turn.Error
		if len(cpErr.Stack) > 0 {
			cpErr.Stack = append([]mode.StackFrame(nil), cpErr.Stack...)
		}
		turn.Error = &cpErr
		if turn.ErrorMessage == "" {
			turn.ErrorMessage = cpErr.Message
		}
	}
	if turn.Receipts != nil {
		turn.Receipts = cloneTurnSummary(turn.Receipts)
	}

	plainRenderer := p.plainMirrorRenderer()
	if turn.Code != "" {
		// Use turnIndex=0 for code blocks (matching screen EventToolCallStart) so
		// code fold notices never point to the result slot `_n`.
		renderedCode, _ := plainRenderer.RenderCodeBlock(turn.Actor, turn.FloorDepth, turn.Code, 0, turn.IsHuman)
		turn.FoldedCode = console.StripANSI(renderedCode)
	}
	if turn.HasResult {
		turnIdx := 0
		if turn.ValueAvailable && turn.VMSeq > 0 {
			turnIdx = int(turn.VMSeq)
		}
		folded, hidden := plainRenderer.RenderResult(turn.Result, console.ResultRenderOptions{
			FloorDepth:  turn.FloorDepth,
			TurnIndex:   turnIdx,
			ShowIndex:   int(turn.TurnSeq),
			IsUndefined: turn.IsUndefined,
			IsNull:      turn.IsNull,
			Preview:     turn.Preview,
			Truncated:   turn.Truncated,
		})
		turn.FoldedResult = console.StripANSI(folded)
		turn.FoldedLines = hidden
	}

	// Insert in strict ascending TurnSeq order so nested turns that finish
	// before their outer turn never reorder History(), Since(), or ExportJS().
	insertAt := len(p.turns)
	for insertAt > 0 && p.turns[insertAt-1].TurnSeq > turn.TurnSeq {
		insertAt--
	}
	if insertAt == len(p.turns) {
		p.bySeq[turn.TurnSeq] = len(p.turns)
		p.turns = append(p.turns, turn)
	} else {
		p.turns = append(p.turns, PublicTurn{})
		copy(p.turns[insertAt+1:], p.turns[insertAt:])
		p.turns[insertAt] = turn
		for i := insertAt; i < len(p.turns); i++ {
			p.bySeq[p.turns[i].TurnSeq] = i
		}
	}
	if vmID != "" && turn.ValueAvailable && turn.VMSeq > 0 {
		// Match the engine's 64-name history ring. The order of completion
		// is independent of the reserved public turn order.
		if len(p.recent) == 64 {
			p.recent = slices.Delete(p.recent, 0, 1)
		}
		p.recent = append(p.recent, boundTurn{vmID, turn.TurnSeq})
	}
	return turn.TurnSeq
}

func (p *PublicRecord) plainMirrorRenderer() *console.Renderer {
	if p.renderer != nil {
		return p.renderer
	}
	return console.NewRenderer(nil, console.RenderConfig{Color: false})
}

// Get returns the recorded PublicTurn for turnSeq.
func (p *PublicRecord) Get(turnSeq int64) (PublicTurn, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	idx, ok := p.bySeq[turnSeq]
	if !ok || idx < 0 || idx >= len(p.turns) {
		return PublicTurn{}, false
	}
	return clonePublicTurn(p.turns[idx]), true
}

// toolWarnings is called just after the tool is recorded. Its reserved
// sequence precedes any user.ask replies made while it held the floor.
// Only model feedback combines them. Each screen turn keeps its own receipt.
func (p *PublicRecord) toolWarnings(seq int64) agent.BackgroundWarnings {
	p.mu.RLock()
	defer p.mu.RUnlock()
	idx, ok := p.bySeq[seq]
	if !ok {
		return agent.BackgroundWarnings{}
	}
	tool := p.turns[idx]
	out := tool.BackgroundWarnings
	out.BackgroundSourceWarnings = slices.Clone(out.BackgroundSourceWarnings)
	const limit = 8 // Match the mode background warning batch limit.
	for _, reply := range p.turns[idx+1:] {
		if reply.FloorDepth <= tool.FloorDepth {
			break
		}
		if !reply.IsHuman || reply.FloorDepth != tool.FloorDepth+1 {
			continue
		}
		ws := reply.BackgroundSourceWarnings
		keep := min(max(0, limit-len(out.BackgroundSourceWarnings)), len(ws))
		out.BackgroundSourceWarnings = append(out.BackgroundSourceWarnings, ws[:keep]...)
		out.BackgroundSourceWarningsDropped += reply.BackgroundSourceWarningsDropped + len(ws) - keep
	}
	return out
}

func clonePublicTurn(t PublicTurn) PublicTurn {
	t.BackgroundSourceWarnings = slices.Clone(t.BackgroundSourceWarnings)
	if len(t.Logs) > 0 {
		t.Logs = append([]mode.LogEntry(nil), t.Logs...)
	}
	if t.Error != nil {
		cp := *t.Error
		if len(cp.Stack) > 0 {
			cp.Stack = append([]mode.StackFrame(nil), cp.Stack...)
		}
		t.Error = &cp
	}
	if t.Receipts != nil {
		t.Receipts = cloneTurnSummary(t.Receipts)
	}
	return t
}

// LatestAppendedSeq returns the highest TurnSeq actually committed into turns
// (0 if empty), ignoring reserved-but-not-yet-appended outer turns.
func (p *PublicRecord) LatestAppendedSeq() int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.turns) == 0 {
		return 0
	}
	return p.turns[len(p.turns)-1].TurnSeq
}

// Len returns the number of recorded public turns.
func (p *PublicRecord) Len() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.turns)
}

// Since returns all public turns strictly after afterSeq, in chronological order.
func (p *PublicRecord) Since(afterSeq int64) []PublicTurn {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var out []PublicTurn
	for _, t := range p.turns {
		if t.TurnSeq > afterSeq {
			out = append(out, clonePublicTurn(t))
		}
	}
	return out
}

// ToLegacyTurnInput converts a PublicTurn into a console.LegacyTurnInput for
// shared frontend projection without mutating the underlying record or result value.
func (t PublicTurn) ToLegacyTurnInput() console.LegacyTurnInput {
	return console.LegacyTurnInput{
		SessionID:          t.SessionID,
		VMGeneration:       t.VMGeneration,
		TurnSeq:            t.TurnSeq,
		VMSeq:              t.VMSeq,
		ParentTurnSeq:      t.ParentTurnSeq,
		EventID:            t.EventID,
		ParentEventID:      t.ParentEventID,
		CallID:             t.CallID,
		FloorDepth:         t.FloorDepth,
		FloorFrameID:       t.FloorFrameID,
		Actor:              t.Actor,
		ActorKind:          t.ActorKind,
		IsHuman:            t.IsHuman,
		IsCommentOnly:      t.IsCommentOnly,
		CommentText:        t.CommentText,
		Code:               t.Code,
		Status:             t.Status,
		HasResult:          t.HasResult,
		Result:             t.Result,
		ValueAvailable:     t.ValueAvailable,
		IsNull:             t.IsNull,
		IsUndefined:        t.IsUndefined,
		Preview:            t.Preview,
		Truncated:          t.Truncated,
		Logs:               slices.Clone(t.Logs),
		LogsTruncated:      t.LogsTruncated,
		LogsDropped:        t.LogsDropped,
		BackgroundLogs:     t.BackgroundLogs,
		Notice:             t.Notice,
		ErrorMessage:       t.ErrorMessage,
		Error:              t.Error,
		Receipts:           cloneTurnSummary(t.Receipts),
		BackgroundWarnings: t.BackgroundWarnings,
		Timestamp:          t.Timestamp,
	}
}

// ProjectTranscript projects all recorded public turns into an immutable
// console.ProjectedTranscript without mutating stored turns, results, or context.
func (p *PublicRecord) ProjectTranscript() console.ProjectedTranscript {
	turns := p.History(0)
	proj := console.NewTranscriptProjector()
	for _, t := range turns {
		proj.ApplyLegacyTurn(t.ToLegacyTurnInput())
	}
	return proj.Snapshot()
}

// History returns public turns (all when limit <= 0, or the last limit turns).
// Always returns a non-nil slice so JS callers receive [] instead of null.
func (p *PublicRecord) History(limit int) []PublicTurn {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.turns) == 0 {
		return []PublicTurn{}
	}
	start := 0
	if limit > 0 && len(p.turns) > limit {
		start = len(p.turns) - limit
	}
	out := make([]PublicTurn, 0, len(p.turns)-start)
	for _, t := range p.turns[start:] {
		out = append(out, clonePublicTurn(t))
	}
	return out
}

// FormatTurnsForAgentWithBudget formats newly observed public turns using the
// exact screen-aligned rendering. When maxBytes > 0 and the formatted turns
// exceed maxBytes, older turns are omitted in favor of the most recent turns
// with an explicit range notice pointing to session.history() / session.show(n).
func (p *PublicRecord) FormatTurnsForAgentWithBudget(turns []PublicTurn, maxBytes int) string {
	if len(turns) == 0 {
		return ""
	}

	rendered := make([]string, len(turns))
	for i, t := range turns {
		rendered[i] = p.formatSingleTurnForAgent(t)
	}

	header := "[Recent shared window activity (folded identically to screen; inspect full values via _n, session.show(n), or session.history())]"

	startIdx := 0
	if maxBytes > 0 {
		total := len(header) + 1
		keepFrom := len(rendered)
		for i := len(rendered) - 1; i >= 0; i-- {
			entryCost := len(rendered[i]) + 1
			if total+entryCost > maxBytes && keepFrom < len(rendered) {
				break
			}
			total += entryCost
			keepFrom = i
		}
		startIdx = keepFrom
	}

	var b strings.Builder
	b.WriteString(header)
	b.WriteByte('\n')
	if startIdx > 0 {
		fmt.Fprintf(&b, "[omitted turns #%d..#%d due to context budget; inspect via session.history() or session.show(n)]\n",
			turns[0].TurnSeq, turns[startIdx-1].TurnSeq)
	}
	for i := startIdx; i < len(rendered); i++ {
		if rendered[i] == "" {
			continue
		}
		b.WriteString(rendered[i])
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func (p *PublicRecord) formatSingleTurnForAgent(t PublicTurn) string {
	r := p.plainMirrorRenderer()
	var b strings.Builder

	if t.FoldedCode != "" {
		b.WriteString(t.FoldedCode)
		b.WriteByte('\n')
	} else if t.Code != "" {
		rendered, _ := r.RenderCodeBlock(t.Actor, t.FloorDepth, t.Code, 0, t.IsHuman)
		b.WriteString(console.StripANSI(rendered))
		b.WriteByte('\n')
	}

	if len(t.Logs) > 0 || t.LogsTruncated || t.LogsDropped > 0 {
		logs := console.StripANSI(r.RenderLogs(t.FloorDepth, t.Logs, t.LogsTruncated, t.LogsDropped, t.BackgroundLogs))
		if logs != "" {
			b.WriteString(logs)
			b.WriteByte('\n')
		}
	}

	if t.HasResult {
		res := console.StripANSI(t.FoldedResult)
		if res != "" {
			b.WriteString(res)
			b.WriteByte('\n')
		}
	}

	if notice := t.BackgroundNotice(); notice != "" {
		b.WriteString(console.StripANSI(r.RenderSystemNotice(t.FloorDepth, notice)))
		b.WriteByte('\n')
	}

	if t.Error != nil || t.ErrorMessage != "" {
		errInfo := console.ErrorInfo{
			Status:  string(t.Status),
			Message: t.ErrorMessage,
			Source:  t.Code,
		}
		if t.Error != nil {
			if t.Error.Status != "" {
				errInfo.Status = t.Error.Status
			}
			if t.Error.Message != "" {
				errInfo.Message = t.Error.Message
			}
			errInfo.Filename = t.Error.Filename
			errInfo.Line = t.Error.Line
			errInfo.Column = t.Error.Column
			errInfo.Stack = t.Error.Stack
		}
		errRendered := console.StripANSI(r.RenderError(errInfo, t.FloorDepth))
		if errRendered != "" {
			b.WriteString(errRendered)
			b.WriteByte('\n')
		}
	}
	if t.Notice != "" {
		b.WriteString(console.StripANSI(r.RenderSystemNotice(t.FloorDepth, t.Notice)))
	}
	return strings.TrimRight(b.String(), "\n")
}

// ExportJS exports the full public session transcript as clean, commented,
// runnable JavaScript (always unfolded, preserving every turn in full).
func (p *PublicRecord) ExportJS() string {
	p.mu.RLock()
	turns := make([]PublicTurn, len(p.turns))
	for i, t := range p.turns {
		turns[i] = clonePublicTurn(t)
	}
	p.mu.RUnlock()

	var b strings.Builder
	b.WriteString("// Exported doro session\n")
	for _, t := range turns {
		b.WriteByte('\n')
		fmt.Fprintf(&b, "// [turn %d] %s", t.TurnSeq, sanitizeJSLineComment(t.Actor))
		if t.FloorDepth > 0 {
			fmt.Fprintf(&b, " (depth %d)", t.FloorDepth)
		}
		b.WriteByte('\n')

		code := strings.TrimRight(strings.ReplaceAll(t.Code, "\r\n", "\n"), "\n")
		if t.FloorDepth > 0 {
			// Nested turns (e.g. Agent `doro` tool calls and nested `user.ask`
			// replies inside an outer `doro.ask` turn) are emitted as commented-out
			// audit blocks so replaying the exported script via `doro run` never
			// aborts on nested top-level `return` statements or double-executes.
			if code != "" {
				writeCommentedCodeBlock(&b, code)
			}
		} else if t.IsCommentOnly && strings.TrimSpace(t.CommentText) != "" {
			if code != "" {
				b.WriteString(code)
				b.WriteByte('\n')
			}
			if quoted, err := json.Marshal(t.CommentText); err == nil {
				switch {
				case t.TargetActor == "":
					fmt.Fprintf(&b, "await doro.ask(%s);\n", string(quoted))
				case isJSIdentString(t.TargetActor):
					fmt.Fprintf(&b, "await %s.ask(%s);\n", t.TargetActor, string(quoted))
				default:
					// Non-JS-identifier participant name (e.g. "my-agent"): NEVER
					// silently fall back to doro.ask(); preserve true target as an audit comment (#463).
					fmt.Fprintf(&b, "// target participant %q (non-JS identifier; not rerouted to doro): ask(%s)\n",
						sanitizeJSLineComment(t.TargetActor), sanitizeJSLineComment(string(quoted)))
				}
			}
		} else if code != "" {
			b.WriteString(code)
			b.WriteByte('\n')
		}

		if t.HasResult {
			summary := sanitizeJSLineComment(summarizeResultForExport(t))
			if summary != "" {
				fmt.Fprintf(&b, "// => %s\n", summary)
			}
		}
		if notice := t.BackgroundNotice(); notice != "" {
			fmt.Fprintf(&b, "// %s\n", sanitizeJSLineComment(notice))
		}
		if t.ErrorMessage != "" {
			fmt.Fprintf(&b, "// error: %s\n", sanitizeJSLineComment(t.ErrorMessage))
		}
	}
	return b.String()
}

func writeCommentedCodeBlock(b *strings.Builder, code string) {
	normalized := strings.ReplaceAll(code, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		safe := sanitizeJSLineComment(line)
		if safe == "" {
			b.WriteString("//\n")
		} else {
			b.WriteString("// ")
			b.WriteString(safe)
			b.WriteByte('\n')
		}
	}
}

func summarizeResultForExport(t PublicTurn) string {
	if t.IsUndefined {
		return "undefined"
	}
	if t.IsNull {
		return "null"
	}
	if raw, err := json.Marshal(t.Result); err == nil {
		return string(raw)
	}
	return fmt.Sprint(t.Result)
}

// sanitizeJSLineComment neutralizes every ECMAScript LineTerminator
// (\r, \n, U+2028, U+2029) so untrusted text can never break out of a `//` line comment.
func sanitizeJSLineComment(s string) string {
	repl := strings.NewReplacer(
		"\r\n", " ",
		"\r", " ",
		"\n", " ",
		"\u2028", " ",
		"\u2029", " ",
	)
	return repl.Replace(s)
}
