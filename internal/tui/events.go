package tui

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

// WindowEventType discriminates all events rendered by the TUI and plain line-mode
// consumers across both human REPL turns and Agent loop turns.
type WindowEventType string

const (
	EventInput             WindowEventType = "input"
	EventTextDelta         WindowEventType = "text_delta"
	EventThinkingDelta     WindowEventType = "thinking_delta"
	EventToolCallStart     WindowEventType = "tool_call_start"
	EventToolCallResult    WindowEventType = "tool_call_result"
	EventBackgroundLogs    WindowEventType = "background_logs"
	EventPermissionRequest WindowEventType = "permission_request"
	EventPermissionReply   WindowEventType = "permission_reply"
	EventLimitReminder     WindowEventType = "limit_reminder"
	EventContextPruned     WindowEventType = "context_pruned"
	EventLoopGuard         WindowEventType = "loop_guard"
	EventStreamRetry       WindowEventType = "stream_retry"
	EventUsage             WindowEventType = "usage"
	EventAskPrompt         WindowEventType = "ask_prompt"
	EventTurnEnd           WindowEventType = "turn_end"
	EventSystemNotice      WindowEventType = "system_notice"
)

// WindowEvent is the unified event envelope consumed by both the IPython-style
// TUIConsumer and the plain line-mode fallback PlainConsumer.
type WindowEvent struct {
	Type       WindowEventType `json:"type"`
	Seq        int64           `json:"seq,omitempty"`
	Timestamp  time.Time       `json:"timestamp,omitempty"`
	Actor      string          `json:"actor,omitempty"`
	FloorDepth int             `json:"floor_depth,omitempty"`
	TurnIndex  int             `json:"turn_index,omitempty"`
	ShowIndex  int             `json:"show_index,omitempty"`
	Step       int             `json:"step,omitempty"`

	// Input / code submission fields (used by EventInput and EventToolCallStart).
	Code          string `json:"code,omitempty"`
	IsHuman       bool   `json:"is_human,omitempty"`
	IsCommentOnly bool   `json:"is_comment_only,omitempty"`
	AlreadyEchoed bool   `json:"already_echoed,omitempty"`

	// Streaming text / private thinking fields.
	Text     string `json:"text,omitempty"`
	Thinking string `json:"thinking,omitempty"`

	// Structured ACP-aligned payloads reused directly from internal/agent.
	ToolCall          *agent.ToolCallStartEvent     `json:"tool_call,omitempty"`
	ToolResult        *agent.ToolCallResultEvent    `json:"tool_result,omitempty"`
	BackgroundLogs    *agent.BackgroundLogsEvent    `json:"background_logs,omitempty"`
	PermissionRequest *agent.PermissionRequestEvent `json:"permission_request,omitempty"`
	PermissionReply   *agent.PermissionReplyEvent   `json:"permission_reply,omitempty"`
	LimitReminder     *agent.LimitReminderEvent     `json:"limit_reminder,omitempty"`
	ContextPruned     *agent.ContextPrunedEvent     `json:"context_pruned,omitempty"`
	LoopGuard         *agent.LoopGuardEvent         `json:"loop_guard,omitempty"`
	StreamRetry       *agent.StreamRetryEvent       `json:"stream_retry,omitempty"`
	Usage             *agent.UsageEvent             `json:"usage,omitempty"`
	TurnEnd           *agent.TurnEndEvent           `json:"turn_end,omitempty"`

	// SourceCode optionally provides the turn source for error caret excerpts.
	SourceCode string `json:"source_code,omitempty"`
	// Duration optionally supplies elapsed turn wall-clock time for the Agent summary line.
	Duration time.Duration `json:"duration,omitempty"`

	// AskPrompt carries nested user.ask() prompt metadata.
	AskPrompt *AskPromptEvent `json:"ask_prompt,omitempty"`
	// Notice carries system/lifecycle messages for EventSystemNotice.
	Notice string `json:"notice,omitempty"`
}

// AskPromptEvent announces a nested `user.ask(question, { secret })` prompt.
type AskPromptEvent struct {
	FromActor string `json:"from_actor,omitempty"`
	Question  string `json:"question,omitempty"`
	Secret    bool   `json:"secret,omitempty"`
}

// FromAgentEvent adapts an internal/agent.Event into a WindowEvent at actor and floorDepth.
func FromAgentEvent(actor string, floorDepth int, ev agent.Event) WindowEvent {
	if actor == "" {
		actor = "doro"
	}
	we := WindowEvent{
		Seq:               ev.Seq,
		Timestamp:         ev.Timestamp,
		Actor:             actor,
		FloorDepth:        floorDepth,
		Step:              ev.Step,
		Text:              ev.Text,
		Thinking:          ev.Thinking,
		ToolCall:          ev.ToolCall,
		ToolResult:        ev.ToolResult,
		BackgroundLogs:    ev.BackgroundLogs,
		PermissionRequest: ev.PermissionRequest,
		PermissionReply:   ev.PermissionReply,
		LimitReminder:     ev.LimitReminder,
		ContextPruned:     ev.ContextPruned,
		LoopGuard:         ev.LoopGuard,
		StreamRetry:       ev.StreamRetry,
		Usage:             ev.Usage,
		TurnEnd:           ev.TurnEnd,
	}
	switch ev.Type {
	case agent.EventTextDelta:
		we.Type = EventTextDelta
	case agent.EventThinkingDelta:
		we.Type = EventThinkingDelta
	case agent.EventToolCallStart:
		we.Type = EventToolCallStart
		if ev.ToolCall != nil {
			we.Code = ev.ToolCall.Code
		}
	case agent.EventToolCallResult:
		we.Type = EventToolCallResult
	case agent.EventBackgroundLogs:
		we.Type = EventBackgroundLogs
	case agent.EventPermissionRequest:
		we.Type = EventPermissionRequest
	case agent.EventPermissionReply:
		we.Type = EventPermissionReply
	case agent.EventLimitReminder:
		we.Type = EventLimitReminder
	case agent.EventContextPruned:
		we.Type = EventContextPruned
	case agent.EventLoopGuard:
		we.Type = EventLoopGuard
	case agent.EventStreamRetry:
		we.Type = EventStreamRetry
	case agent.EventUsage:
		we.Type = EventUsage
	case agent.EventTurnEnd:
		we.Type = EventTurnEnd
	default:
		we.Type = WindowEventType(ev.Type)
	}
	return we
}

// ToolOutcomeRecord records normalized semantic outcomes for parity verification
// between TUI mode and plain line-mode fallback.
type ToolOutcomeRecord struct {
	CallID        string
	ToolName      string
	Status        string
	HasResult     bool
	ResultJSON    string
	IsNull        bool
	IsUndefined   bool
	Preview       bool
	Truncated     bool
	ErrorMessage  string
	SessionClosed bool
	Unconfirmed   bool
}

// PermissionRecord captures a single-use permission decision observed in the stream.
type PermissionRecord struct {
	RequestID string
	CallID    string
	Decision  agent.PermissionDecision
	Reason    string
}

// TranscriptSummary captures the normalized semantic outcome of consuming a
// WindowEvent sequence, allowing automated tests to assert parity between
// TUIConsumer and PlainConsumer.
type TranscriptSummary struct {
	Inputs         []string
	ToolCalls      []string
	ToolResults    []ToolOutcomeRecord
	Logs           []mode.LogEntry
	BackgroundLogs []mode.LogEntry
	Permissions    []PermissionRecord
	Notices        []string
	StreamedText   string
	FinalText      string
	StopReason     agent.StopReason
	TurnError      string
	SessionClosed  bool
	UsageModel     string
	Usage          *llm.Usage
}

type summaryTracker struct {
	summary      TranscriptSummary
	stepTextBuf  strings.Builder
	callCodeByID map[string]string
}

func newSummaryTracker() *summaryTracker {
	return &summaryTracker{
		callCodeByID: make(map[string]string),
	}
}

func (s *summaryTracker) record(ev WindowEvent) {
	switch ev.Type {
	case EventInput:
		s.summary.Inputs = append(s.summary.Inputs, ev.Code)

	case EventTextDelta:
		if ev.Text != "" {
			s.stepTextBuf.WriteString(ev.Text)
		}

	case EventStreamRetry:
		if ev.StreamRetry != nil && ev.StreamRetry.HadPartialOutput {
			s.stepTextBuf.Reset()
		}

	case EventToolCallStart:
		s.flushStepText()
		if ev.ToolCall != nil {
			s.summary.ToolCalls = append(s.summary.ToolCalls, ev.ToolCall.Code)
			if ev.ToolCall.CallID != "" {
				s.callCodeByID[ev.ToolCall.CallID] = ev.ToolCall.Code
			}
		} else if ev.Code != "" {
			s.summary.ToolCalls = append(s.summary.ToolCalls, ev.Code)
		}

	case EventToolCallResult:
		s.flushStepText()
		if tr := ev.ToolResult; tr != nil {
			s.summary.Logs = append(s.summary.Logs, tr.Logs...)
			rec := ToolOutcomeRecord{
				CallID:        tr.CallID,
				ToolName:      tr.ToolName,
				Status:        tr.Status,
				HasResult:     tr.HasResult,
				IsNull:        tr.IsNull,
				IsUndefined:   tr.IsUndefined,
				Preview:       tr.Preview,
				Truncated:     tr.Truncated,
				SessionClosed: tr.SessionClosed,
				Unconfirmed:   tr.Unconfirmed,
			}
			if tr.HasResult {
				if data, err := json.Marshal(tr.Result); err == nil {
					rec.ResultJSON = string(data)
				} else {
					rec.ResultJSON = fmt.Sprint(tr.Result)
				}
			}
			if tr.Error != nil {
				rec.ErrorMessage = tr.Error.Message
			}
			if notice := tr.DisplayNotice(); notice != "" {
				s.summary.Notices = append(s.summary.Notices, notice)
			}
			s.summary.ToolResults = append(s.summary.ToolResults, rec)
		}

	case EventBackgroundLogs:
		if ev.BackgroundLogs != nil {
			s.summary.BackgroundLogs = append(s.summary.BackgroundLogs, ev.BackgroundLogs.Entries...)
		}

	case EventPermissionReply:
		if pr := ev.PermissionReply; pr != nil {
			s.summary.Permissions = append(s.summary.Permissions, PermissionRecord{
				RequestID: pr.RequestID,
				CallID:    pr.CallID,
				Decision:  pr.Decision,
				Reason:    pr.Reason,
			})
		}

	case EventUsage:
		if ev.Usage != nil {
			if ev.Usage.Model != "" {
				s.summary.UsageModel = ev.Usage.Model
			}
			u := ev.Usage.Usage
			s.summary.Usage = &u
		}

	case EventTurnEnd:
		s.flushStepText()
		if te := ev.TurnEnd; te != nil {
			s.summary.StopReason = te.StopReason
			s.summary.FinalText = te.FinalText
			s.summary.TurnError = te.Error
			s.summary.SessionClosed = te.SessionClosed
			if te.Model != "" {
				s.summary.UsageModel = te.Model
			}
			if te.Usage != nil {
				u := *te.Usage
				s.summary.Usage = &u
			}
			if te.Notice != "" {
				s.summary.Notices = append(s.summary.Notices, te.Notice)
			}
		}

	case EventSystemNotice:
		if ev.Notice != "" {
			s.summary.Notices = append(s.summary.Notices, ev.Notice)
		}
	}
}

func (s *summaryTracker) flushStepText() {
	if s.stepTextBuf.Len() > 0 {
		s.summary.StreamedText += s.stepTextBuf.String()
		s.stepTextBuf.Reset()
	}
}

func (s *summaryTracker) lookupSource(callID, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if callID != "" {
		return s.callCodeByID[callID]
	}
	return ""
}

func (s *summaryTracker) snapshot() TranscriptSummary {
	s.flushStepText()
	out := s.summary
	out.Inputs = append([]string(nil), s.summary.Inputs...)
	out.ToolCalls = append([]string(nil), s.summary.ToolCalls...)
	out.ToolResults = append([]ToolOutcomeRecord(nil), s.summary.ToolResults...)
	out.Logs = append([]mode.LogEntry(nil), s.summary.Logs...)
	out.BackgroundLogs = append([]mode.LogEntry(nil), s.summary.BackgroundLogs...)
	out.Permissions = append([]PermissionRecord(nil), s.summary.Permissions...)
	out.Notices = append([]string(nil), s.summary.Notices...)
	if s.summary.Usage != nil {
		u := *s.summary.Usage
		out.Usage = &u
	}
	return out
}

// EventConsumer consumes WindowEvents and renders them to a terminal or plain stream.
type EventConsumer interface {
	Consume(ev WindowEvent) error
	Summary() TranscriptSummary
}

// TUIConsumer renders WindowEvents in IPython-style scrolling format using *Renderer.
type TUIConsumer struct {
	mu          sync.Mutex
	renderer    *Renderer
	tracker     *summaryTracker
	wroteText   bool
	endsNewline bool
	lastSource  string
}

// NewTUIConsumer creates an IPython-style event consumer backed by r.
func NewTUIConsumer(r *Renderer) *TUIConsumer {
	if r == nil {
		r = NewRenderer(io.Discard, RenderConfig{})
	}
	return &TUIConsumer{
		renderer: r,
		tracker:  newSummaryTracker(),
	}
}

// Renderer returns the underlying *Renderer.
func (c *TUIConsumer) Renderer() *Renderer {
	return c.renderer
}

// Summary returns the normalized semantic summary of all consumed events.
func (c *TUIConsumer) Summary() TranscriptSummary {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tracker.snapshot()
}

func (c *TUIConsumer) finishTextLine() error {
	if c.wroteText && !c.endsNewline {
		c.endsNewline = true
		c.wroteText = false
		_, err := io.WriteString(c.renderer.out, "\n")
		return err
	}
	c.wroteText = false
	return nil
}

// Consume renders a single WindowEvent immutably into scrollback.
func (c *TUIConsumer) Consume(ev WindowEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.tracker.record(ev)

	switch ev.Type {
	case EventInput:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		c.lastSource = ev.Code
		if ev.AlreadyEchoed {
			return nil
		}
		actor := ev.Actor
		if actor == "" {
			actor = "user"
		}
		isHuman := ev.IsHuman || actor == "user"
		_, err := c.renderer.WriteCodeBlock(actor, ev.FloorDepth, ev.Code, ev.TurnIndex, isHuman)
		return err

	case EventThinkingDelta:
		// Per design: private Agent reasoning stays off the public scrollback screen.
		return nil

	case EventTextDelta:
		if ev.Text == "" {
			return nil
		}
		theme, _, _, _, _, _, _ := c.renderer.snapshot()
		indent := FloorIndent(ev.FloorDepth)
		chunk := ev.Text
		if !c.wroteText || c.endsNewline {
			if indent != "" {
				if _, err := io.WriteString(c.renderer.out, indent); err != nil {
					return err
				}
			}
		}
		if indent != "" && strings.ContainsRune(chunk, '\n') {
			endsNL := strings.HasSuffix(chunk, "\n")
			trimmed := strings.TrimSuffix(chunk, "\n")
			trimmed = strings.ReplaceAll(trimmed, "\n", "\n"+indent)
			if endsNL {
				chunk = trimmed + "\n"
			} else {
				chunk = trimmed
			}
		}
		var styledBuf strings.Builder
		writeMultilineWrapped(&styledBuf, theme, theme.CommentAgent, chunk)
		if _, err := io.WriteString(c.renderer.out, styledBuf.String()); err != nil {
			return err
		}
		c.wroteText = true
		c.endsNewline = strings.HasSuffix(ev.Text, "\n")
		return nil

	case EventToolCallStart:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		code := ev.Code
		if code == "" && ev.ToolCall != nil {
			code = ev.ToolCall.Code
		}
		c.lastSource = code
		actor := ev.Actor
		if actor == "" {
			actor = "doro"
		}
		if strings.TrimSpace(code) == "" {
			return nil
		}
		_, err := c.renderer.WriteCodeBlock(actor, ev.FloorDepth, code, ev.TurnIndex, false)
		return err

	case EventBackgroundLogs:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if ev.BackgroundLogs == nil {
			return nil
		}
		out := c.renderer.RenderLogs(ev.FloorDepth, ev.BackgroundLogs.Entries, ev.BackgroundLogs.Truncated, ev.BackgroundLogs.Dropped, true)
		return c.renderer.WriteLine(out)

	case EventToolCallResult:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		tr := ev.ToolResult
		if tr == nil {
			return nil
		}
		if len(tr.Logs) > 0 || tr.LogsTruncated {
			out := c.renderer.RenderLogs(ev.FloorDepth, tr.Logs, tr.LogsTruncated, tr.LogsDropped, false)
			if err := c.renderer.WriteLine(out); err != nil {
				return err
			}
		}
		if tr.HasResult {
			_, err := c.renderer.WriteResult(tr.Result, ResultRenderOptions{
				FloorDepth:  ev.FloorDepth,
				TurnIndex:   ev.TurnIndex,
				ShowIndex:   ev.ShowIndex,
				IsUndefined: tr.IsUndefined,
				IsNull:      tr.IsNull,
				Preview:     tr.Preview,
				Truncated:   tr.Truncated,
			})
			if err != nil {
				return err
			}
		}
		if tr.Error != nil {
			src := c.tracker.lookupSource(tr.CallID, ev.SourceCode)
			if src == "" {
				src = c.lastSource
			}
			errOut := c.renderer.RenderError(ErrorInfo{
				Status:   tr.Error.Status,
				Message:  tr.Error.Message,
				Filename: tr.Error.Filename,
				Line:     tr.Error.Line,
				Column:   tr.Error.Column,
				Stack:    tr.Error.Stack,
				Source:   src,
			}, ev.FloorDepth)
			if err := c.renderer.WriteLine(errOut); err != nil {
				return err
			}
		}
		if notice := tr.DisplayNotice(); notice != "" {
			if err := c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, notice)); err != nil {
				return err
			}
		}
		return nil

	case EventPermissionRequest:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if pr := ev.PermissionRequest; pr != nil {
			msg := fmt.Sprintf("permission request: %s (%s)", pr.ToolName, pr.RequestID)
			if pr.Reason != "" {
				msg += " — " + pr.Reason
			}
			return c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, msg))
		}
		return nil

	case EventPermissionReply:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if pr := ev.PermissionReply; pr != nil {
			msg := fmt.Sprintf("permission %s", pr.Decision)
			if pr.Reason != "" {
				msg += ": " + pr.Reason
			}
			return c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, msg))
		}
		return nil

	case EventLimitReminder:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if lr := ev.LimitReminder; lr != nil {
			var msg string
			isPureStep := len(lr.Reasons) <= 1 && (lr.Reason == "" || lr.Reason == agent.LimitReminderReasonStepLimit || lr.Reason == "max_steps") && lr.MaxSteps > 0
			switch {
			case isPureStep && lr.FinalStep:
				msg = fmt.Sprintf("final step (%d/%d): wrapping up", lr.Step, lr.MaxSteps)
			case isPureStep:
				msg = fmt.Sprintf("step %d/%d (%d remaining)", lr.Step, lr.MaxSteps, lr.RemainingSteps)
			default:
				msg = lr.Message
			}
			return c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, msg))
		}
		return nil

	case EventContextPruned:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if cp := ev.ContextPruned; cp != nil {
			msg := fmt.Sprintf("pruned %d historical thinking block(s) (source=%s)", cp.RemovedBlocks, cp.Source)
			if cp.EstimatedTokensBefore != nil && cp.EstimatedTokensAfter != nil {
				msg = fmt.Sprintf("pruned %d historical thinking block(s) (~%d -> ~%d tokens, source=%s)",
					cp.RemovedBlocks, *cp.EstimatedTokensBefore, *cp.EstimatedTokensAfter, cp.Source)
			}
			return c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, msg))
		}
		return nil

	case EventLoopGuard:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if lg := ev.LoopGuard; lg != nil && lg.Message != "" {
			return c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, lg.Message))
		}
		return nil

	case EventStreamRetry:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if sr := ev.StreamRetry; sr != nil {
			var msg string
			if sr.HadPartialOutput {
				msg = fmt.Sprintf("retrying stream (%d/%d) in %dms (discarding partial output: %s)", sr.Attempt, sr.MaxRetries, sr.DelayMs, sr.Error)
			} else {
				msg = fmt.Sprintf("retrying stream (%d/%d) in %dms: %s", sr.Attempt, sr.MaxRetries, sr.DelayMs, sr.Error)
			}
			return c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, msg))
		}
		return nil

	case EventAskPrompt:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if ap := ev.AskPrompt; ap != nil && ap.Question != "" {
			return c.renderer.WriteLine(c.renderer.RenderAgentComment(ev.FloorDepth, ap.Question))
		}
		return nil

	case EventUsage:
		// Usage is rolled into the per-task summary line on EventTurnEnd.
		return nil

	case EventTurnEnd:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		te := ev.TurnEnd
		if te == nil {
			return nil
		}
		if te.Notice != "" {
			if err := c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, te.Notice)); err != nil {
				return err
			}
		}
		if te.StopReason != "" && te.StopReason != agent.StopCompleted {
			msg := string(te.StopReason)
			if te.Error != "" {
				msg += ": " + te.Error
			}
			if err := c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, msg)); err != nil {
				return err
			}
		}
		summaryLine := c.renderer.RenderTaskSummary(ev.FloorDepth, TaskSummary{
			Steps:     te.Steps,
			ToolCalls: te.ToolCalls,
			Duration:  ev.Duration,
			Model:     te.Model,
			Usage:     te.Usage,
		})
		if summaryLine != "" {
			return c.renderer.WriteLine(summaryLine)
		}
		return nil

	case EventSystemNotice:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		return c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, ev.Notice))
	}
	return nil
}

// PlainConsumer renders WindowEvents in uncolored plain line-mode fallback
// (used when NO_COLOR is set, output is redirected, or stdin/stdout is not a TTY).
// It emits zero ANSI escape sequences while maintaining semantic parity with TUIConsumer.
type PlainConsumer struct {
	mu          sync.Mutex
	stdout      io.Writer
	stderr      io.Writer
	renderer    *Renderer
	tracker     *summaryTracker
	wroteText   bool
	endsNewline bool
	lastSource  string
}

// NewPlainConsumer creates a plain line-mode EventConsumer writing primary
// output to stdout and diagnostics to stderr (defaults to stdout if stderr is nil).
func NewPlainConsumer(stdout, stderr io.Writer, cfg RenderConfig) *PlainConsumer {
	plainCfg := cfg
	plainCfg.Color = false
	return NewPlainConsumerWithRenderer(stdout, stderr, NewRenderer(stdout, plainCfg))
}

// NewPlainConsumerWithRenderer creates a plain line-mode EventConsumer sharing r
// (with ANSI color disabled on r) so dynamic settings like SetResultFoldLines apply.
func NewPlainConsumerWithRenderer(stdout, stderr io.Writer, r *Renderer) *PlainConsumer {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = stdout
	}
	if r == nil {
		r = NewRenderer(stdout, RenderConfig{Color: false})
	} else {
		r.SetColor(false)
	}
	return &PlainConsumer{
		stdout:   stdout,
		stderr:   stderr,
		renderer: r,
		tracker:  newSummaryTracker(),
	}
}

// Summary returns the normalized semantic summary of all consumed events.
func (p *PlainConsumer) Summary() TranscriptSummary {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tracker.snapshot()
}

func (p *PlainConsumer) finishTextLine() error {
	if p.wroteText && !p.endsNewline {
		p.endsNewline = true
		p.wroteText = false
		_, err := io.WriteString(p.stdout, "\n")
		return err
	}
	p.wroteText = false
	return nil
}

// Consume renders a WindowEvent in plain, uncolored line mode.
func (p *PlainConsumer) Consume(ev WindowEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.tracker.record(ev)

	switch ev.Type {
	case EventInput:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		p.lastSource = ev.Code
		if ev.AlreadyEchoed {
			return nil
		}
		actor := ev.Actor
		if actor == "" {
			actor = "user"
		}
		isHuman := ev.IsHuman || actor == "user"
		block, _ := p.renderer.RenderCodeBlock(actor, ev.FloorDepth, ev.Code, ev.TurnIndex, isHuman)
		_, err := io.WriteString(p.stderr, block+"\n")
		return err

	case EventThinkingDelta:
		return nil

	case EventTextDelta:
		if ev.Text == "" {
			return nil
		}
		if _, err := io.WriteString(p.stdout, ev.Text); err != nil {
			return err
		}
		p.wroteText = true
		p.endsNewline = strings.HasSuffix(ev.Text, "\n")
		return nil

	case EventToolCallStart:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		code := ev.Code
		if code == "" && ev.ToolCall != nil {
			code = ev.ToolCall.Code
		}
		p.lastSource = code
		actor := ev.Actor
		if actor == "" {
			actor = "doro"
		}
		if strings.TrimSpace(code) == "" {
			return nil
		}
		block, _ := p.renderer.RenderCodeBlock(actor, ev.FloorDepth, code, ev.TurnIndex, false)
		_, err := io.WriteString(p.stderr, block+"\n")
		return err

	case EventBackgroundLogs:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if ev.BackgroundLogs == nil {
			return nil
		}
		out := p.renderer.RenderLogs(ev.FloorDepth, ev.BackgroundLogs.Entries, ev.BackgroundLogs.Truncated, ev.BackgroundLogs.Dropped, true)
		if out != "" {
			_, err := io.WriteString(p.stderr, out+"\n")
			return err
		}
		return nil

	case EventToolCallResult:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		tr := ev.ToolResult
		if tr == nil {
			return nil
		}
		if len(tr.Logs) > 0 || tr.LogsTruncated {
			out := p.renderer.RenderLogs(ev.FloorDepth, tr.Logs, tr.LogsTruncated, tr.LogsDropped, false)
			if out != "" {
				if _, err := io.WriteString(p.stdout, out+"\n"); err != nil {
					return err
				}
			}
		}
		if tr.HasResult {
			resOut, _ := p.renderer.RenderResult(tr.Result, ResultRenderOptions{
				FloorDepth:  ev.FloorDepth,
				TurnIndex:   ev.TurnIndex,
				ShowIndex:   ev.ShowIndex,
				IsUndefined: tr.IsUndefined,
				IsNull:      tr.IsNull,
				Preview:     tr.Preview,
				Truncated:   tr.Truncated,
			})
			if resOut != "" {
				if _, err := io.WriteString(p.stdout, resOut+"\n"); err != nil {
					return err
				}
			}
		}
		if tr.Error != nil {
			src := p.tracker.lookupSource(tr.CallID, ev.SourceCode)
			if src == "" {
				src = p.lastSource
			}
			errOut := p.renderer.RenderError(ErrorInfo{
				Status:   tr.Error.Status,
				Message:  tr.Error.Message,
				Filename: tr.Error.Filename,
				Line:     tr.Error.Line,
				Column:   tr.Error.Column,
				Stack:    tr.Error.Stack,
				Source:   src,
			}, ev.FloorDepth)
			if _, err := io.WriteString(p.stderr, errOut+"\n"); err != nil {
				return err
			}
		}
		if notice := tr.DisplayNotice(); notice != "" {
			if _, err := fmt.Fprintf(p.stderr, "%s%s\n", FloorIndent(ev.FloorDepth), notice); err != nil {
				return err
			}
		}
		return nil

	case EventPermissionRequest:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if pr := ev.PermissionRequest; pr != nil {
			_, err := fmt.Fprintf(p.stderr, "%spermission request: %s (%s)\n", FloorIndent(ev.FloorDepth), pr.ToolName, pr.RequestID)
			return err
		}
		return nil

	case EventPermissionReply:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if pr := ev.PermissionReply; pr != nil {
			if pr.Reason != "" {
				_, err := fmt.Fprintf(p.stderr, "%spermission %s: %s\n", FloorIndent(ev.FloorDepth), pr.Decision, pr.Reason)
				return err
			}
			_, err := fmt.Fprintf(p.stderr, "%spermission %s\n", FloorIndent(ev.FloorDepth), pr.Decision)
			return err
		}
		return nil

	case EventLimitReminder:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if lr := ev.LimitReminder; lr != nil {
			isPureStep := len(lr.Reasons) <= 1 && (lr.Reason == "" || lr.Reason == agent.LimitReminderReasonStepLimit || lr.Reason == "max_steps") && lr.MaxSteps > 0
			switch {
			case isPureStep && lr.FinalStep:
				_, err := fmt.Fprintf(p.stderr, "%sfinal step (%d/%d): wrapping up\n", FloorIndent(ev.FloorDepth), lr.Step, lr.MaxSteps)
				return err
			case isPureStep:
				_, err := fmt.Fprintf(p.stderr, "%sstep %d/%d (%d remaining)\n", FloorIndent(ev.FloorDepth), lr.Step, lr.MaxSteps, lr.RemainingSteps)
				return err
			default:
				_, err := fmt.Fprintf(p.stderr, "%s%s\n", FloorIndent(ev.FloorDepth), lr.Message)
				return err
			}
		}
		return nil

	case EventContextPruned:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if cp := ev.ContextPruned; cp != nil {
			if cp.EstimatedTokensBefore != nil && cp.EstimatedTokensAfter != nil {
				_, err := fmt.Fprintf(p.stderr, "%spruned %d historical thinking block(s) (~%d -> ~%d tokens, source=%s)\n",
					FloorIndent(ev.FloorDepth), cp.RemovedBlocks, *cp.EstimatedTokensBefore, *cp.EstimatedTokensAfter, cp.Source)
				return err
			}
			_, err := fmt.Fprintf(p.stderr, "%spruned %d historical thinking block(s) (source=%s)\n",
				FloorIndent(ev.FloorDepth), cp.RemovedBlocks, cp.Source)
			return err
		}
		return nil

	case EventLoopGuard:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if lg := ev.LoopGuard; lg != nil && lg.Message != "" {
			_, err := fmt.Fprintf(p.stderr, "%s%s\n", FloorIndent(ev.FloorDepth), lg.Message)
			return err
		}
		return nil

	case EventStreamRetry:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if sr := ev.StreamRetry; sr != nil {
			if sr.HadPartialOutput {
				_, err := fmt.Fprintf(p.stderr, "%sretrying stream (%d/%d) in %dms (discarding partial output: %s)\n", FloorIndent(ev.FloorDepth), sr.Attempt, sr.MaxRetries, sr.DelayMs, sr.Error)
				return err
			}
			_, err := fmt.Fprintf(p.stderr, "%sretrying stream (%d/%d) in %dms: %s\n", FloorIndent(ev.FloorDepth), sr.Attempt, sr.MaxRetries, sr.DelayMs, sr.Error)
			return err
		}
		return nil

	case EventAskPrompt:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if ap := ev.AskPrompt; ap != nil && ap.Question != "" {
			_, err := fmt.Fprintf(p.stderr, "%s%s\n", FloorIndent(ev.FloorDepth), ap.Question)
			return err
		}
		return nil

	case EventUsage:
		return nil

	case EventTurnEnd:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if te := ev.TurnEnd; te != nil {
			if te.Notice != "" {
				if _, err := fmt.Fprintf(p.stderr, "%s%s\n", FloorIndent(ev.FloorDepth), te.Notice); err != nil {
					return err
				}
			}
			if te.StopReason != "" && te.StopReason != agent.StopCompleted {
				if te.Error != "" {
					if _, err := fmt.Fprintf(p.stderr, "%s%s: %s\n", FloorIndent(ev.FloorDepth), te.StopReason, te.Error); err != nil {
						return err
					}
				} else {
					if _, err := fmt.Fprintf(p.stderr, "%s%s\n", FloorIndent(ev.FloorDepth), te.StopReason); err != nil {
						return err
					}
				}
			}
			summaryLine := p.renderer.RenderTaskSummary(ev.FloorDepth, TaskSummary{
				Steps:     te.Steps,
				ToolCalls: te.ToolCalls,
				Duration:  ev.Duration,
				Model:     te.Model,
				Usage:     te.Usage,
			})
			if summaryLine != "" {
				_, err := io.WriteString(p.stderr, summaryLine+"\n")
				return err
			}
		}
		return nil

	case EventSystemNotice:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if ev.Notice != "" {
			_, err := fmt.Fprintf(p.stderr, "%s%s\n", FloorIndent(ev.FloorDepth), ev.Notice)
			return err
		}
		return nil
	}
	return nil
}
