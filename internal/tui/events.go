package tui

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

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
// console.WindowEvent sequence, allowing automated tests to assert parity between
// TUIConsumer and PlainConsumer.
type TranscriptSummary struct {
	Inputs          []string
	ToolCalls       []string
	ToolResults     []ToolOutcomeRecord
	Logs            []mode.LogEntry
	BackgroundLogs  []mode.LogEntry
	Permissions     []PermissionRecord
	ActionApprovals []console.ActionApprovalReplyEvent
	Receipts        []receipts.TurnSummary
	FileDiffs       []filediff.FileDiff
	CommandFailures []CommandFailureSummary
	Notices         []string
	StreamedText    string
	FinalText       string
	StopReason      agent.StopReason
	TurnError       string
	SessionClosed   bool
	UsageModel      string
	Usage           *llm.Usage
}

type summaryTracker struct {
	summary                 TranscriptSummary
	projector               *console.TranscriptProjector
	stepTextBuf             strings.Builder
	callCodeByID            map[string]string
	lastAnnouncedApprovalID string
	latestDiffs             map[string]filediff.FileDiff
	latestDiffOrder         []string
}

func newSummaryTracker() *summaryTracker {
	return &summaryTracker{
		projector:    console.NewTranscriptProjector(),
		callCodeByID: make(map[string]string),
		latestDiffs:  make(map[string]filediff.FileDiff),
	}
}

func eventReceipts(ev console.WindowEvent) *receipts.TurnSummary {
	if ev.Receipts != nil {
		return ev.Receipts
	}
	if ev.ToolResult != nil && ev.ToolResult.Receipts != nil {
		return ev.ToolResult.Receipts
	}
	return nil
}

func (s *summaryTracker) recordDiffs(diffs []filediff.FileDiff) {
	if len(diffs) == 0 {
		return
	}
	s.summary.FileDiffs = append(s.summary.FileDiffs, diffs...)
	for _, d := range diffs {
		if _, exists := s.latestDiffs[d.Path]; !exists {
			s.latestDiffOrder = append(s.latestDiffOrder, d.Path)
		}
		s.latestDiffs[d.Path] = d
	}
}

func (s *summaryTracker) recordCommandFailure(f CommandFailureSummary) {
	cp := f
	cp.Lines = append([]FailureLine(nil), f.Lines...)
	s.summary.CommandFailures = append(s.summary.CommandFailures, cp)
}

func (s *summaryTracker) latestDiffSnapshot() []filediff.FileDiff {
	if len(s.latestDiffOrder) == 0 {
		return nil
	}
	out := make([]filediff.FileDiff, 0, len(s.latestDiffOrder))
	for _, path := range s.latestDiffOrder {
		if d, ok := s.latestDiffs[path]; ok {
			out = append(out, d)
		}
	}
	return out
}

func (s *summaryTracker) record(ev console.WindowEvent) {
	if s.projector != nil {
		s.projector.Apply(ev)
	}
	switch ev.Type {
	case console.EventInput:
		s.summary.Inputs = append(s.summary.Inputs, ev.Code)

	case console.EventTextDelta:
		if ev.Text != "" {
			s.stepTextBuf.WriteString(ev.Text)
		}

	case console.EventStreamRetry:
		if ev.StreamRetry != nil && ev.StreamRetry.HadPartialOutput {
			s.stepTextBuf.Reset()
		}

	case console.EventToolCallStart:
		s.flushStepText()
		if ev.ToolCall != nil {
			s.summary.ToolCalls = append(s.summary.ToolCalls, ev.ToolCall.Code)
			if ev.ToolCall.CallID != "" {
				s.callCodeByID[ev.ToolCall.CallID] = ev.ToolCall.Code
			}
		} else if ev.Code != "" {
			s.summary.ToolCalls = append(s.summary.ToolCalls, ev.Code)
		}

	case console.EventToolCallResult:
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
		if sum := eventReceipts(ev); sum != nil && sum.Total > 0 {
			s.summary.Receipts = append(s.summary.Receipts, *sum)
		}
		s.recordDiffs(ev.FileDiffs)

	case console.EventBackgroundLogs:
		if ev.BackgroundLogs != nil {
			s.summary.BackgroundLogs = append(s.summary.BackgroundLogs, ev.BackgroundLogs.Entries...)
		}

	case console.EventPermissionReply:
		if pr := ev.PermissionReply; pr != nil {
			s.summary.Permissions = append(s.summary.Permissions, PermissionRecord{
				RequestID: pr.RequestID,
				CallID:    pr.CallID,
				Decision:  pr.Decision,
				Reason:    pr.Reason,
			})
		}

	case console.EventActionApprovalRequest:
		if ev.ActionApprovalRequest != nil && ev.ActionApprovalRequest.Action.RequestID != "" {
			s.lastAnnouncedApprovalID = ev.ActionApprovalRequest.Action.RequestID
		}

	case console.EventActionApprovalReply:
		if ar := ev.ActionApprovalReply; ar != nil {
			s.summary.ActionApprovals = append(s.summary.ActionApprovals, *ar)
		}

	case console.EventUsage:
		if ev.Usage != nil {
			if ev.Usage.Model != "" {
				s.summary.UsageModel = ev.Usage.Model
			}
			u := ev.Usage.Usage
			s.summary.Usage = &u
		}

	case console.EventTurnEnd:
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
		if ev.Receipts != nil && ev.Receipts.Total > 0 {
			s.summary.Receipts = append(s.summary.Receipts, *ev.Receipts)
		}
		s.recordDiffs(ev.FileDiffs)

	case console.EventSystemNotice:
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
	out.ActionApprovals = append([]console.ActionApprovalReplyEvent(nil), s.summary.ActionApprovals...)
	out.Receipts = append([]receipts.TurnSummary(nil), s.summary.Receipts...)
	out.FileDiffs = append([]filediff.FileDiff(nil), s.summary.FileDiffs...)
	out.CommandFailures = append([]CommandFailureSummary(nil), s.summary.CommandFailures...)
	out.Notices = append([]string(nil), s.summary.Notices...)
	if s.summary.Usage != nil {
		u := *s.summary.Usage
		out.Usage = &u
	}
	return out
}

// EventConsumer consumes WindowEvents and renders them to a terminal or plain stream.
type EventConsumer interface {
	Consume(ev console.WindowEvent) error
	Summary() TranscriptSummary
}

type draftPreserver interface {
	WithPreservedDraft(fn func(draftActive bool) error) error
}

type consumerSpeakerState struct {
	tracker            console.SpeakerSegmentTracker
	activeSessionID    string
	activeVMGeneration int
}

func eventVMGeneration(ev console.WindowEvent) int {
	if ev.VMGeneration > 0 {
		return ev.VMGeneration
	}
	if ev.ToolResult != nil && ev.ToolResult.VMGeneration > 0 {
		return ev.ToolResult.VMGeneration
	}
	return 0
}

func (s *consumerSpeakerState) isStale(ev console.WindowEvent, vmGen int) bool {
	if s.activeSessionID != "" && ev.SessionID != "" && ev.SessionID != s.activeSessionID {
		return true
	}
	if s.activeVMGeneration > 0 && vmGen > 0 && vmGen < s.activeVMGeneration {
		if s.activeSessionID == "" || ev.SessionID == "" || ev.SessionID == s.activeSessionID {
			return true
		}
	}
	return false
}

func (s *consumerSpeakerState) observe(ev console.WindowEvent, actor string, kind console.ActorKind, detached bool) console.SpeakerSegmentDecision {
	vmGen := eventVMGeneration(ev)
	late := s.isStale(ev, vmGen)
	if late {
		detached = true
	} else if !detached {
		if ev.SessionID != "" && s.activeSessionID == "" {
			s.activeSessionID = ev.SessionID
		}
		if vmGen > s.activeVMGeneration && (s.activeSessionID == "" || ev.SessionID == "" || ev.SessionID == s.activeSessionID) {
			s.activeVMGeneration = vmGen
		}
	}
	return s.tracker.Observe(console.SpeakerSegmentInput{
		Actor:        actor,
		ActorKind:    kind,
		SessionID:    ev.SessionID,
		VMGeneration: vmGen,
		FloorDepth:   ev.FloorDepth,
		Detached:     detached,
		Late:         late,
	})
}

func (s *consumerSpeakerState) breakSegment() {
	s.tracker.Observe(console.SpeakerSegmentInput{BreakOnly: true})
}

// TUIConsumer renders WindowEvents in IPython-style scrolling format using *console.Renderer.
type TUIConsumer struct {
	mu               sync.Mutex
	renderer         *console.Renderer
	tracker          *summaryTracker
	speaker          consumerSpeakerState
	preserver        draftPreserver
	interactiveHints bool
	wroteText        bool
	endsNewline      bool
	lastSource       string
}

// NewTUIConsumer creates an IPython-style event consumer backed by r.
func NewTUIConsumer(r *console.Renderer) *TUIConsumer {
	if r == nil {
		r = console.NewRenderer(io.Discard, console.RenderConfig{})
	}
	return &TUIConsumer{
		renderer: r,
		tracker:  newSummaryTracker(),
	}
}

// SetDraftPreserver attaches a ReadlineEditor/draft-preserving coordinator so
// incoming streaming output never wipes or corrupts an in-progress draft.
func (c *TUIConsumer) SetDraftPreserver(p any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if dp, ok := p.(draftPreserver); ok {
		c.preserver = dp
		return
	}
	if w, ok := p.(DraftPreservingWriter); ok {
		c.preserver = draftPreserverAdapter{w}
		return
	}
	c.preserver = nil
}

type draftPreserverAdapter struct {
	w DraftPreservingWriter
}

func (a draftPreserverAdapter) WithPreservedDraft(fn func(draftActive bool) error) error {
	return a.w.WritePreservingDraft(func() error { return fn(true) })
}

// SetInteractiveHints toggles `.diff`/`.undo` interactive hints on diff stats.
func (c *TUIConsumer) SetInteractiveHints(enabled bool) {
	c.mu.Lock()
	c.interactiveHints = enabled
	c.mu.Unlock()
}

// LastAnnouncedApprovalID returns the most recently rendered action approval RequestID.
func (c *TUIConsumer) LastAnnouncedApprovalID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tracker.lastAnnouncedApprovalID
}

// LatestDiffs returns the latest observed FileDiff per path in observation order.
func (c *TUIConsumer) LatestDiffs() []filediff.FileDiff {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tracker.latestDiffSnapshot()
}

// Renderer returns the underlying *console.Renderer.
func (c *TUIConsumer) Renderer() *console.Renderer {
	return c.renderer
}

// Summary returns the normalized semantic summary of all consumed events.
func (c *TUIConsumer) Summary() TranscriptSummary {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tracker.snapshot()
}

// ProjectedTranscript returns an immutable snapshot of the shared transcript
// projection for append-only trace/failure recall without mutating state.
func (c *TUIConsumer) ProjectedTranscript() console.ProjectedTranscript {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tracker == nil || c.tracker.projector == nil {
		return console.ProjectedTranscript{}
	}
	return c.tracker.projector.Snapshot()
}

func (c *TUIConsumer) finishTextLine() error {
	if c.wroteText && !c.endsNewline {
		c.endsNewline = true
		c.wroteText = false
		return c.renderer.WriteDelta(0, "\n", false)
	}
	c.wroteText = false
	return nil
}

// Consume renders a single console.WindowEvent immutably into scrollback.
func (c *TUIConsumer) Consume(ev console.WindowEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.preserver != nil {
		return c.preserver.WithPreservedDraft(func(draftActive bool) error {
			err := c.consumeLocked(ev)
			if err == nil && draftActive {
				err = c.finishTextLine()
			}
			return err
		})
	}
	return c.consumeLocked(ev)
}

func (c *TUIConsumer) consumeLocked(ev console.WindowEvent) error {
	c.tracker.record(ev)

	switch ev.Type {
	case console.EventInput:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		c.lastSource = ev.Code
		actor := strings.TrimSpace(ev.Actor)
		isHuman := ev.IsHuman || ev.ActorKind == console.ActorHuman || actor == "user" || (actor != "" && actor == c.renderer.HumanActor())
		kind := ev.ActorKind
		if kind == console.ActorUnknown {
			if isHuman {
				kind = console.ActorHuman
			} else if actor != "" {
				kind = console.ActorAgent
			}
		}
		dec := c.speaker.observe(ev, actor, kind, ev.Detached)
		if ev.AlreadyEchoed {
			return nil
		}
		if dec.ShowSpeaker && (!isHuman || dec.Late || dec.Detached) {
			if err := c.renderer.WriteSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); err != nil {
				return err
			}
		}
		isQuestion := ev.IsCommentOnly || console.ClassifyInput(ev.Code).Kind == console.InputCommentOnly
		_, err := c.renderer.WriteHistoryCodeBlock(ev.FloorDepth, ev.Code, ev.TurnIndex, isHuman, isQuestion)
		return err

	case console.EventThinkingDelta:
		// Per design: private Agent reasoning stays off the public scrollback screen.
		return nil

	case console.EventTextDelta:
		if ev.Text == "" {
			return nil
		}
		actor := strings.TrimSpace(ev.Actor)
		kind := ev.ActorKind
		if kind == console.ActorUnknown && actor != "" {
			kind = console.ActorAgent
		}
		dec := c.speaker.observe(ev, actor, kind, ev.Detached)
		if dec.ShowSpeaker {
			if err := c.finishTextLine(); err != nil {
				return err
			}
			if err := c.renderer.WriteSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); err != nil {
				return err
			}
		}
		if err := c.renderer.WriteDelta(ev.FloorDepth, ev.Text, !c.wroteText || c.endsNewline); err != nil {
			return err
		}
		c.wroteText = true
		c.endsNewline = strings.HasSuffix(ev.Text, "\n")
		return nil

	case console.EventToolCallStart:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		code := ev.Code
		if code == "" && ev.ToolCall != nil {
			code = ev.ToolCall.Code
		}
		c.lastSource = code
		if strings.TrimSpace(code) == "" {
			return nil
		}
		actor := strings.TrimSpace(ev.Actor)
		kind := ev.ActorKind
		if kind == console.ActorUnknown && actor != "" {
			kind = console.ActorAgent
		}
		dec := c.speaker.observe(ev, actor, kind, ev.Detached)
		if dec.ShowSpeaker {
			if err := c.renderer.WriteSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); err != nil {
				return err
			}
		}
		_, err := c.renderer.WriteHistoryCodeBlock(ev.FloorDepth, code, ev.TurnIndex, false, false)
		return err

	case console.EventBackgroundLogs:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if ev.BackgroundLogs == nil {
			return nil
		}
		actor := strings.TrimSpace(ev.Actor)
		kind := ev.ActorKind
		if kind == console.ActorUnknown && actor != "" {
			kind = console.ActorAgent
		}
		dec := c.speaker.observe(ev, actor, kind, true)
		if dec.ShowSpeaker {
			if err := c.renderer.WriteSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); err != nil {
				return err
			}
		}
		out := c.renderer.RenderLogs(ev.FloorDepth, ev.BackgroundLogs.Entries, ev.BackgroundLogs.Truncated, ev.BackgroundLogs.Dropped, true)
		return c.renderer.WriteLine(out)

	case console.EventToolCallResult:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if ev.Detached || c.speaker.isStale(ev, eventVMGeneration(ev)) {
			actor := strings.TrimSpace(ev.Actor)
			kind := ev.ActorKind
			if kind == console.ActorUnknown && actor != "" {
				if ev.IsHuman || actor == "user" || actor == c.renderer.HumanActor() {
					kind = console.ActorHuman
				} else {
					kind = console.ActorAgent
				}
			}
			dec := c.speaker.observe(ev, actor, kind, true)
			if dec.ShowSpeaker {
				if err := c.renderer.WriteSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); err != nil {
					return err
				}
			}
		}
		if tr := ev.ToolResult; tr != nil {
			if len(tr.Logs) > 0 || tr.LogsTruncated {
				out := c.renderer.RenderLogs(ev.FloorDepth, tr.Logs, tr.LogsTruncated, tr.LogsDropped, false)
				if err := c.renderer.WriteLine(out); err != nil {
					return err
				}
			}
			var folded int
			if tr.HasResult {
				var err error
				folded, err = c.renderer.WriteResult(tr.Result, console.ResultRenderOptions{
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
				if folded == 0 && (tr.Truncated || tr.Preview) && !tr.IsUndefined && !tr.IsNull {
					if hint := FormatResultRetrievalHint(ev.TurnIndex, ev.ShowIndex, ev.FloorDepth, c.renderer.Theme()); hint != "" {
						if err := c.renderer.WriteLine(hint); err != nil {
							return err
						}
					}
				}
				if failSummary := ExtractCommandFailures(tr.Result, folded); failSummary != nil {
					c.tracker.recordCommandFailure(*failSummary)
					if err := c.renderer.WriteLine(FormatCommandFailures(failSummary, ev.FloorDepth, c.renderer.Theme())); err != nil {
						return err
					}
				}
			}
			if tr.Error != nil {
				src := c.tracker.lookupSource(tr.CallID, ev.SourceCode)
				if src == "" {
					src = c.lastSource
				}
				errOut := c.renderer.RenderError(console.ErrorInfo{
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
		}
		if err := c.renderReceiptsAndDiffsLocked(ev.FloorDepth, eventReceipts(ev), ev.FileDiffs); err != nil {
			return err
		}
		return nil

	case console.EventActionApprovalRequest:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if ar := ev.ActionApprovalRequest; ar != nil {
			return c.renderer.WriteLine(FormatActionApprovalRequest(ar.Action, ev.FloorDepth, c.renderer.Theme()))
		}
		return nil

	case console.EventActionApprovalReply:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if ar := ev.ActionApprovalReply; ar != nil {
			return c.renderer.WriteLine(FormatActionApprovalReply(*ar, ev.FloorDepth, c.renderer.Theme()))
		}
		return nil

	case console.EventPermissionRequest:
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

	case console.EventPermissionReply:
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

	case console.EventLimitReminder:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		c.speaker.breakSegment()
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

	case console.EventContextPruned:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		c.speaker.breakSegment()
		if cp := ev.ContextPruned; cp != nil {
			msg := fmt.Sprintf("pruned %d historical thinking block(s) (source=%s)", cp.RemovedBlocks, cp.Source)
			if cp.EstimatedTokensBefore != nil && cp.EstimatedTokensAfter != nil {
				msg = fmt.Sprintf("pruned %d historical thinking block(s) (~%d -> ~%d tokens, source=%s)",
					cp.RemovedBlocks, *cp.EstimatedTokensBefore, *cp.EstimatedTokensAfter, cp.Source)
			}
			return c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, msg))
		}
		return nil

	case console.EventLoopGuard:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		c.speaker.breakSegment()
		if lg := ev.LoopGuard; lg != nil && lg.Message != "" {
			return c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, lg.Message))
		}
		return nil

	case console.EventStreamRetry:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		c.speaker.breakSegment()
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

	case console.EventAskPrompt:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		if ap := ev.AskPrompt; ap != nil && ap.Question != "" {
			actor := strings.TrimSpace(ev.Actor)
			if actor == "" {
				actor = strings.TrimSpace(ap.FromActor)
			}
			kind := ev.ActorKind
			if kind == console.ActorUnknown && actor != "" {
				kind = console.ActorAgent
			}
			dec := c.speaker.observe(ev, actor, kind, ev.Detached)
			if dec.ShowSpeaker {
				if err := c.renderer.WriteSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); err != nil {
					return err
				}
			}
			q := ap.Question
			if ap.Secret {
				q += " (secret input — echo disabled)"
			}
			return c.renderer.WriteLine(c.renderer.RenderAgentComment(ev.FloorDepth, q))
		}
		return nil

	case console.EventUsage:
		// Usage is rolled into the per-task summary line on console.EventTurnEnd.
		return nil

	case console.EventTurnEnd:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		c.speaker.breakSegment()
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
		summaryLine := c.renderer.RenderTaskSummary(ev.FloorDepth, console.TaskSummary{
			Steps:     te.Steps,
			ToolCalls: te.ToolCalls,
			Duration:  ev.Duration,
			Model:     te.Model,
			Usage:     te.Usage,
		})
		if summaryLine != "" {
			if err := c.renderer.WriteLine(summaryLine); err != nil {
				return err
			}
		}
		if err := c.renderReceiptsAndDiffsLocked(ev.FloorDepth, ev.Receipts, ev.FileDiffs); err != nil {
			return err
		}
		if c.interactiveHints && te.ToolCalls >= console.DefaultAgentTraceStepThreshold {
			hint := console.FloorIndent(ev.FloorDepth) + wrapTheme(c.renderer.Theme(), c.renderer.Theme().FoldNotice,
				"  hint: run .trace [step] / .failures / .receipts to append execution details")
			if err := c.renderer.WriteLine(hint); err != nil {
				return err
			}
		}
		return nil

	case console.EventSystemNotice:
		if err := c.finishTextLine(); err != nil {
			return err
		}
		c.speaker.breakSegment()
		return c.renderer.WriteLine(c.renderer.RenderSystemNotice(ev.FloorDepth, ev.Notice))
	}
	return nil
}

func (c *TUIConsumer) renderReceiptsAndDiffsLocked(floorDepth int, sum *receipts.TurnSummary, diffs []filediff.FileDiff) error {
	theme := c.renderer.Theme()
	if sum != nil && sum.Total > 0 {
		if badge := FormatReceiptBadge(sum, floorDepth, theme); badge != "" {
			if err := c.renderer.WriteLine(badge); err != nil {
				return err
			}
		}
		if warn := FormatUnknownWriteWarning(sum, floorDepth, theme); warn != "" {
			if err := c.renderer.WriteLine(warn); err != nil {
				return err
			}
		}
	}
	if len(diffs) > 0 {
		if stats := FormatFileDiffStats(diffs, floorDepth, theme, c.interactiveHints); stats != "" {
			if err := c.renderer.WriteLine(stats); err != nil {
				return err
			}
		}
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
	renderer    *console.Renderer
	tracker     *summaryTracker
	speaker     consumerSpeakerState
	wroteText   bool
	endsNewline bool
	lastSource  string
}

// NewPlainConsumer creates a plain line-mode EventConsumer writing primary
// output to stdout and diagnostics to stderr (defaults to stdout if stderr is nil).
func NewPlainConsumer(stdout, stderr io.Writer, cfg console.RenderConfig) *PlainConsumer {
	plainCfg := cfg
	plainCfg.Color = false
	return NewPlainConsumerWithRenderer(stdout, stderr, console.NewRenderer(stdout, plainCfg))
}

// NewPlainConsumerWithRenderer creates a plain line-mode EventConsumer sharing r
// (with ANSI color disabled on r) so dynamic settings like SetResultFoldLines apply.
func NewPlainConsumerWithRenderer(stdout, stderr io.Writer, r *console.Renderer) *PlainConsumer {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = stdout
	}
	if r == nil {
		r = console.NewRenderer(stdout, console.RenderConfig{Color: false})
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

// ProjectedTranscript returns an immutable snapshot of the shared transcript
// projection for append-only trace/failure recall without mutating state.
func (p *PlainConsumer) ProjectedTranscript() console.ProjectedTranscript {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tracker == nil || p.tracker.projector == nil {
		return console.ProjectedTranscript{}
	}
	return p.tracker.projector.Snapshot()
}

// LastAnnouncedApprovalID returns the most recently rendered action approval RequestID.
func (p *PlainConsumer) LastAnnouncedApprovalID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tracker.lastAnnouncedApprovalID
}

// LatestDiffs returns the latest observed FileDiff per path in observation order.
func (p *PlainConsumer) LatestDiffs() []filediff.FileDiff {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tracker.latestDiffSnapshot()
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

// Consume renders a console.WindowEvent in plain, uncolored line mode.
func (p *PlainConsumer) Consume(ev console.WindowEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.tracker.record(ev)

	switch ev.Type {
	case console.EventInput:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		p.lastSource = ev.Code
		actor := strings.TrimSpace(ev.Actor)
		isHuman := ev.IsHuman || ev.ActorKind == console.ActorHuman || actor == "user" || (actor != "" && actor == p.renderer.HumanActor())
		kind := ev.ActorKind
		if kind == console.ActorUnknown {
			if isHuman {
				kind = console.ActorHuman
			} else if actor != "" {
				kind = console.ActorAgent
			}
		}
		dec := p.speaker.observe(ev, actor, kind, ev.Detached)
		if ev.AlreadyEchoed {
			return nil
		}
		if dec.ShowSpeaker && (!isHuman || dec.Late || dec.Detached) {
			if hdr := p.renderer.RenderSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); hdr != "" {
				if _, err := io.WriteString(p.stderr, hdr+"\n"); err != nil {
					return err
				}
			}
		}
		isQuestion := ev.IsCommentOnly || console.ClassifyInput(ev.Code).Kind == console.InputCommentOnly
		block, _ := p.renderer.RenderHistoryCodeBlock(ev.FloorDepth, ev.Code, ev.TurnIndex, isHuman, isQuestion)
		_, err := io.WriteString(p.stderr, block+"\n")
		return err

	case console.EventThinkingDelta:
		return nil

	case console.EventTextDelta:
		if ev.Text == "" {
			return nil
		}
		actor := strings.TrimSpace(ev.Actor)
		kind := ev.ActorKind
		if kind == console.ActorUnknown && actor != "" {
			kind = console.ActorAgent
		}
		dec := p.speaker.observe(ev, actor, kind, ev.Detached)
		if dec.ShowSpeaker {
			if err := p.finishTextLine(); err != nil {
				return err
			}
			if hdr := p.renderer.RenderSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); hdr != "" {
				if _, err := io.WriteString(p.stderr, hdr+"\n"); err != nil {
					return err
				}
			}
		}
		if _, err := io.WriteString(p.stdout, ev.Text); err != nil {
			return err
		}
		p.wroteText = true
		p.endsNewline = strings.HasSuffix(ev.Text, "\n")
		return nil

	case console.EventToolCallStart:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		code := ev.Code
		if code == "" && ev.ToolCall != nil {
			code = ev.ToolCall.Code
		}
		p.lastSource = code
		if strings.TrimSpace(code) == "" {
			return nil
		}
		actor := strings.TrimSpace(ev.Actor)
		kind := ev.ActorKind
		if kind == console.ActorUnknown && actor != "" {
			kind = console.ActorAgent
		}
		dec := p.speaker.observe(ev, actor, kind, ev.Detached)
		if dec.ShowSpeaker {
			if hdr := p.renderer.RenderSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); hdr != "" {
				if _, err := io.WriteString(p.stderr, hdr+"\n"); err != nil {
					return err
				}
			}
		}
		block, _ := p.renderer.RenderHistoryCodeBlock(ev.FloorDepth, code, ev.TurnIndex, false, false)
		_, err := io.WriteString(p.stderr, block+"\n")
		return err

	case console.EventBackgroundLogs:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if ev.BackgroundLogs == nil {
			return nil
		}
		actor := strings.TrimSpace(ev.Actor)
		kind := ev.ActorKind
		if kind == console.ActorUnknown && actor != "" {
			kind = console.ActorAgent
		}
		dec := p.speaker.observe(ev, actor, kind, true)
		if dec.ShowSpeaker {
			if hdr := p.renderer.RenderSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); hdr != "" {
				if _, err := io.WriteString(p.stderr, hdr+"\n"); err != nil {
					return err
				}
			}
		}
		out := p.renderer.RenderLogs(ev.FloorDepth, ev.BackgroundLogs.Entries, ev.BackgroundLogs.Truncated, ev.BackgroundLogs.Dropped, true)
		if out != "" {
			_, err := io.WriteString(p.stderr, out+"\n")
			return err
		}
		return nil

	case console.EventToolCallResult:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if ev.Detached || p.speaker.isStale(ev, eventVMGeneration(ev)) {
			actor := strings.TrimSpace(ev.Actor)
			kind := ev.ActorKind
			if kind == console.ActorUnknown && actor != "" {
				if ev.IsHuman || actor == "user" || actor == p.renderer.HumanActor() {
					kind = console.ActorHuman
				} else {
					kind = console.ActorAgent
				}
			}
			dec := p.speaker.observe(ev, actor, kind, true)
			if dec.ShowSpeaker {
				if hdr := p.renderer.RenderSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); hdr != "" {
					if _, err := io.WriteString(p.stderr, hdr+"\n"); err != nil {
						return err
					}
				}
			}
		}
		if tr := ev.ToolResult; tr != nil {
			if len(tr.Logs) > 0 || tr.LogsTruncated {
				out := p.renderer.RenderLogs(ev.FloorDepth, tr.Logs, tr.LogsTruncated, tr.LogsDropped, false)
				if out != "" {
					if _, err := io.WriteString(p.stdout, out+"\n"); err != nil {
						return err
					}
				}
			}
			if tr.HasResult {
				resOut, folded := p.renderer.RenderResult(tr.Result, console.ResultRenderOptions{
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
				if folded == 0 && (tr.Truncated || tr.Preview) && !tr.IsUndefined && !tr.IsNull {
					if hint := FormatResultRetrievalHint(ev.TurnIndex, ev.ShowIndex, ev.FloorDepth, console.DefaultTheme(false)); hint != "" {
						if _, err := io.WriteString(p.stdout, hint+"\n"); err != nil {
							return err
						}
					}
				}
				if failSummary := ExtractCommandFailures(tr.Result, folded); failSummary != nil {
					p.tracker.recordCommandFailure(*failSummary)
					if _, err := io.WriteString(p.stderr, FormatCommandFailures(failSummary, ev.FloorDepth, console.DefaultTheme(false))+"\n"); err != nil {
						return err
					}
				}
			}
			if tr.Error != nil {
				src := p.tracker.lookupSource(tr.CallID, ev.SourceCode)
				if src == "" {
					src = p.lastSource
				}
				errOut := p.renderer.RenderError(console.ErrorInfo{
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
				if _, err := fmt.Fprintf(p.stderr, "%s%s\n", console.FloorIndent(ev.FloorDepth), notice); err != nil {
					return err
				}
			}
		}
		if err := p.renderReceiptsAndDiffsLocked(ev.FloorDepth, eventReceipts(ev), ev.FileDiffs); err != nil {
			return err
		}
		return nil

	case console.EventActionApprovalRequest:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if ar := ev.ActionApprovalRequest; ar != nil {
			_, err := io.WriteString(p.stderr, FormatActionApprovalRequest(ar.Action, ev.FloorDepth, console.DefaultTheme(false))+"\n")
			return err
		}
		return nil

	case console.EventActionApprovalReply:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if ar := ev.ActionApprovalReply; ar != nil {
			_, err := io.WriteString(p.stderr, FormatActionApprovalReply(*ar, ev.FloorDepth, console.DefaultTheme(false))+"\n")
			return err
		}
		return nil

	case console.EventPermissionRequest:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if pr := ev.PermissionRequest; pr != nil {
			_, err := fmt.Fprintf(p.stderr, "%spermission request: %s (%s)\n", console.FloorIndent(ev.FloorDepth), pr.ToolName, pr.RequestID)
			return err
		}
		return nil

	case console.EventPermissionReply:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if pr := ev.PermissionReply; pr != nil {
			if pr.Reason != "" {
				_, err := fmt.Fprintf(p.stderr, "%spermission %s: %s\n", console.FloorIndent(ev.FloorDepth), pr.Decision, pr.Reason)
				return err
			}
			_, err := fmt.Fprintf(p.stderr, "%spermission %s\n", console.FloorIndent(ev.FloorDepth), pr.Decision)
			return err
		}
		return nil

	case console.EventLimitReminder:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		p.speaker.breakSegment()
		if lr := ev.LimitReminder; lr != nil {
			isPureStep := len(lr.Reasons) <= 1 && (lr.Reason == "" || lr.Reason == agent.LimitReminderReasonStepLimit || lr.Reason == "max_steps") && lr.MaxSteps > 0
			switch {
			case isPureStep && lr.FinalStep:
				_, err := fmt.Fprintf(p.stderr, "%sfinal step (%d/%d): wrapping up\n", console.FloorIndent(ev.FloorDepth), lr.Step, lr.MaxSteps)
				return err
			case isPureStep:
				_, err := fmt.Fprintf(p.stderr, "%sstep %d/%d (%d remaining)\n", console.FloorIndent(ev.FloorDepth), lr.Step, lr.MaxSteps, lr.RemainingSteps)
				return err
			default:
				_, err := fmt.Fprintf(p.stderr, "%s%s\n", console.FloorIndent(ev.FloorDepth), lr.Message)
				return err
			}
		}
		return nil

	case console.EventContextPruned:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		p.speaker.breakSegment()
		if cp := ev.ContextPruned; cp != nil {
			if cp.EstimatedTokensBefore != nil && cp.EstimatedTokensAfter != nil {
				_, err := fmt.Fprintf(p.stderr, "%spruned %d historical thinking block(s) (~%d -> ~%d tokens, source=%s)\n",
					console.FloorIndent(ev.FloorDepth), cp.RemovedBlocks, *cp.EstimatedTokensBefore, *cp.EstimatedTokensAfter, cp.Source)
				return err
			}
			_, err := fmt.Fprintf(p.stderr, "%spruned %d historical thinking block(s) (source=%s)\n",
				console.FloorIndent(ev.FloorDepth), cp.RemovedBlocks, cp.Source)
			return err
		}
		return nil

	case console.EventLoopGuard:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		p.speaker.breakSegment()
		if lg := ev.LoopGuard; lg != nil && lg.Message != "" {
			_, err := fmt.Fprintf(p.stderr, "%s%s\n", console.FloorIndent(ev.FloorDepth), lg.Message)
			return err
		}
		return nil

	case console.EventStreamRetry:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		p.speaker.breakSegment()
		if sr := ev.StreamRetry; sr != nil {
			if sr.HadPartialOutput {
				_, err := fmt.Fprintf(p.stderr, "%sretrying stream (%d/%d) in %dms (discarding partial output: %s)\n", console.FloorIndent(ev.FloorDepth), sr.Attempt, sr.MaxRetries, sr.DelayMs, sr.Error)
				return err
			}
			_, err := fmt.Fprintf(p.stderr, "%sretrying stream (%d/%d) in %dms: %s\n", console.FloorIndent(ev.FloorDepth), sr.Attempt, sr.MaxRetries, sr.DelayMs, sr.Error)
			return err
		}
		return nil

	case console.EventAskPrompt:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		if ap := ev.AskPrompt; ap != nil && ap.Question != "" {
			actor := strings.TrimSpace(ev.Actor)
			if actor == "" {
				actor = strings.TrimSpace(ap.FromActor)
			}
			kind := ev.ActorKind
			if kind == console.ActorUnknown && actor != "" {
				kind = console.ActorAgent
			}
			dec := p.speaker.observe(ev, actor, kind, ev.Detached)
			if dec.ShowSpeaker {
				if hdr := p.renderer.RenderSpeakerHeader(dec.Actor, ev.FloorDepth, dec.Late); hdr != "" {
					if _, err := io.WriteString(p.stderr, hdr+"\n"); err != nil {
						return err
					}
				}
			}
			q := ap.Question
			if ap.Secret {
				q += " (secret input — echo disabled)"
			}
			_, err := fmt.Fprintf(p.stderr, "%s%s\n", console.FloorIndent(ev.FloorDepth), q)
			return err
		}
		return nil

	case console.EventUsage:
		return nil

	case console.EventTurnEnd:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		p.speaker.breakSegment()
		if te := ev.TurnEnd; te != nil {
			if te.Notice != "" {
				if _, err := fmt.Fprintf(p.stderr, "%s%s\n", console.FloorIndent(ev.FloorDepth), te.Notice); err != nil {
					return err
				}
			}
			if te.StopReason != "" && te.StopReason != agent.StopCompleted {
				if te.Error != "" {
					if _, err := fmt.Fprintf(p.stderr, "%s%s: %s\n", console.FloorIndent(ev.FloorDepth), te.StopReason, te.Error); err != nil {
						return err
					}
				} else {
					if _, err := fmt.Fprintf(p.stderr, "%s%s\n", console.FloorIndent(ev.FloorDepth), te.StopReason); err != nil {
						return err
					}
				}
			}
			summaryLine := p.renderer.RenderTaskSummary(ev.FloorDepth, console.TaskSummary{
				Steps:     te.Steps,
				ToolCalls: te.ToolCalls,
				Duration:  ev.Duration,
				Model:     te.Model,
				Usage:     te.Usage,
			})
			if summaryLine != "" {
				if _, err := io.WriteString(p.stderr, summaryLine+"\n"); err != nil {
					return err
				}
			}
		}
		if err := p.renderReceiptsAndDiffsLocked(ev.FloorDepth, ev.Receipts, ev.FileDiffs); err != nil {
			return err
		}
		return nil

	case console.EventSystemNotice:
		if err := p.finishTextLine(); err != nil {
			return err
		}
		p.speaker.breakSegment()
		if ev.Notice != "" {
			_, err := fmt.Fprintf(p.stderr, "%s%s\n", console.FloorIndent(ev.FloorDepth), ev.Notice)
			return err
		}
		return nil
	}
	return nil
}

func (p *PlainConsumer) renderReceiptsAndDiffsLocked(floorDepth int, sum *receipts.TurnSummary, diffs []filediff.FileDiff) error {
	plainTheme := console.DefaultTheme(false)
	if sum != nil && sum.Total > 0 {
		if badge := FormatReceiptBadge(sum, floorDepth, plainTheme); badge != "" {
			if _, err := io.WriteString(p.stderr, badge+"\n"); err != nil {
				return err
			}
		}
		if warn := FormatUnknownWriteWarning(sum, floorDepth, plainTheme); warn != "" {
			if _, err := io.WriteString(p.stderr, warn+"\n"); err != nil {
				return err
			}
		}
	}
	if len(diffs) > 0 {
		if stats := FormatFileDiffStats(diffs, floorDepth, plainTheme, false); stats != "" {
			if _, err := io.WriteString(p.stderr, stats+"\n"); err != nil {
				return err
			}
		}
	}
	return nil
}
