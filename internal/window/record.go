package window

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

// PublicTurn represents a single turn that appeared on the shared screen.
// Everything in PublicRecord is visible to both the human and Agent participants;
// private Agent reasoning/thinking never enters PublicRecord.
type PublicTurn struct {
	TurnSeq       int64           `json:"turn_seq"`
	Actor         string          `json:"actor"`
	FloorDepth    int             `json:"floor_depth"`
	Timestamp     time.Time       `json:"timestamp"`
	Code          string          `json:"code"`
	IsHuman       bool            `json:"is_human"`
	IsCommentOnly bool            `json:"is_comment_only,omitempty"`
	Status        mode.Status     `json:"status"`
	HasResult     bool            `json:"has_result,omitempty"`
	Result        any             `json:"result,omitempty"`
	IsNull        bool            `json:"is_null,omitempty"`
	IsUndefined   bool            `json:"is_undefined,omitempty"`
	Preview       bool            `json:"preview,omitempty"`
	Truncated     bool            `json:"truncated,omitempty"`
	Logs          []mode.LogEntry `json:"logs,omitempty"`
	ErrorMessage  string          `json:"error_message,omitempty"`
	// FoldedResult and FoldedLines mirror the exact screen-folded view so Agent
	// context matches what the human sees on screen.
	FoldedResult string `json:"folded_result,omitempty"`
	FoldedLines  int    `json:"folded_lines,omitempty"`
}

// PublicRecord maintains the append-only shared screen transcript for a Window.
type PublicRecord struct {
	mu       sync.RWMutex
	nextSeq  int64
	turns    []PublicTurn
	bySeq    map[int64]int
	renderer *tui.Renderer
}

// NewPublicRecord creates a PublicRecord sharing renderer's folding thresholds.
func NewPublicRecord(r *tui.Renderer) *PublicRecord {
	if r == nil {
		r = tui.NewRenderer(nil, tui.RenderConfig{Color: false})
	}
	return &PublicRecord{
		bySeq:    make(map[int64]int),
		renderer: r,
	}
}

// Append adds a turn to the shared public record, computing its screen-aligned
// folded summary and returning its monotonic public turn sequence number.
func (p *PublicRecord) Append(turn PublicTurn) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()

	if turn.TurnSeq <= p.nextSeq {
		p.nextSeq++
		turn.TurnSeq = p.nextSeq
	} else {
		p.nextSeq = turn.TurnSeq
	}
	if turn.Timestamp.IsZero() {
		turn.Timestamp = time.Now().UTC()
	}
	if len(turn.Logs) > 0 {
		turn.Logs = append([]mode.LogEntry(nil), turn.Logs...)
	}

	if turn.HasResult {
		// Use an uncolored copy of current fold thresholds so Agent context and
		// stored folded views contain clean plain text matching screen folding.
		plainRenderer := p.plainMirrorRenderer()
		folded, hidden := plainRenderer.RenderResult(turn.Result, tui.ResultRenderOptions{
			FloorDepth:  0,
			TurnIndex:   int(turn.TurnSeq),
			IsUndefined: turn.IsUndefined,
			IsNull:      turn.IsNull,
			Preview:     turn.Preview,
			Truncated:   turn.Truncated,
		})
		turn.FoldedResult = tui.StripANSI(folded)
		turn.FoldedLines = hidden
	}

	p.bySeq[turn.TurnSeq] = len(p.turns)
	p.turns = append(p.turns, turn)
	return turn.TurnSeq
}

func (p *PublicRecord) plainMirrorRenderer() *tui.Renderer {
	// Derive an uncolored renderer with the exact same fold thresholds as p.renderer.
	cfg := tui.RenderConfig{Color: false}
	if p.renderer != nil {
		// Copy live fold thresholds via snapshot helper? Since Renderer fields are
		// private to package tui, RenderResult + StripANSI guarantees 100% identical
		// folding thresholds even after dynamic session.set({ fold }) updates!
		return p.renderer
	}
	return tui.NewRenderer(nil, cfg)
}

// Get returns the recorded PublicTurn for turnSeq.
func (p *PublicRecord) Get(turnSeq int64) (PublicTurn, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	idx, ok := p.bySeq[turnSeq]
	if !ok || idx < 0 || idx >= len(p.turns) {
		return PublicTurn{}, false
	}
	cp := p.turns[idx]
	if len(cp.Logs) > 0 {
		cp.Logs = append([]mode.LogEntry(nil), cp.Logs...)
	}
	return cp, true
}

// LastSeq returns the highest recorded turn sequence number (0 if empty).
func (p *PublicRecord) LastSeq() int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.nextSeq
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
			cp := t
			if len(cp.Logs) > 0 {
				cp.Logs = append([]mode.LogEntry(nil), cp.Logs...)
			}
			out = append(out, cp)
		}
	}
	return out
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
		cp := t
		if len(cp.Logs) > 0 {
			cp.Logs = append([]mode.LogEntry(nil), cp.Logs...)
		}
		out = append(out, cp)
	}
	return out
}

// Reset clears recorded public turns (preserving the renderer reference).
func (p *PublicRecord) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.turns = nil
	p.bySeq = make(map[int64]int)
	p.nextSeq = 0
}

// FormatTurnsForAgent formats a slice of newly observed public turns using the
// exact same folding as the screen so Agent sees what the human sees.
func (p *PublicRecord) FormatTurnsForAgent(turns []PublicTurn) string {
	if len(turns) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[Recent shared window activity (folded identically to screen; inspect full values via _n, session.show(n), or session.history())]\n")
	for _, t := range turns {
		codeRendered := p.renderFoldedCodeForAgent(t)
		b.WriteString(codeRendered)
		b.WriteByte('\n')
		for _, entry := range t.Logs {
			if entry.Level != "" && entry.Level != "log" {
				fmt.Fprintf(&b, "[%s] %s\n", entry.Level, entry.Message)
			} else {
				fmt.Fprintf(&b, "%s\n", entry.Message)
			}
		}
		if t.HasResult {
			res := tui.StripANSI(t.FoldedResult)
			if res != "" {
				b.WriteString(res)
				b.WriteByte('\n')
			}
		}
		if t.ErrorMessage != "" {
			fmt.Fprintf(&b, "error: %s\n", t.ErrorMessage)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func (p *PublicRecord) renderFoldedCodeForAgent(t PublicTurn) string {
	if p.renderer != nil {
		rendered, _ := p.renderer.RenderCodeBlock(t.Actor, t.FloorDepth, t.Code, int(t.TurnSeq), t.IsHuman)
		return tui.StripANSI(rendered)
	}
	return fmt.Sprintf("%s › %s", t.Actor, t.Code)
}

// ExportJS exports the full public session transcript as clean, commented,
// runnable JavaScript (always unfolded, preserving every turn in full).
func (p *PublicRecord) ExportJS() string {
	p.mu.RLock()
	turns := make([]PublicTurn, len(p.turns))
	copy(turns, p.turns)
	p.mu.RUnlock()

	var b strings.Builder
	b.WriteString("// Exported doro session\n")
	for _, t := range turns {
		b.WriteByte('\n')
		fmt.Fprintf(&b, "// [turn %d] %s", t.TurnSeq, t.Actor)
		if t.FloorDepth > 0 {
			fmt.Fprintf(&b, " (depth %d)", t.FloorDepth)
		}
		b.WriteByte('\n')
		code := strings.TrimRight(strings.ReplaceAll(t.Code, "\r\n", "\n"), "\n")
		if code != "" {
			b.WriteString(code)
			b.WriteByte('\n')
		}
		if t.ErrorMessage != "" {
			fmt.Fprintf(&b, "// error: %s\n", strings.ReplaceAll(t.ErrorMessage, "\n", " "))
		}
	}
	return b.String()
}
