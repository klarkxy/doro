package window

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

// Submit executes one user turn (JS code or comment-only `doro.ask` sugar) and
// streams WindowEvents to emit, implementing console.WindowBackend.
// Concurrent top-level Submit calls return mode.ErrBusy immediately.
func (w *Window) Submit(ctx context.Context, req console.SubmitRequest, emit func(console.WindowEvent) error) (out console.SubmitOutcome, err error) {
	if w.Closed() {
		return console.SubmitOutcome{SessionClosed: true, Exit: true}, mode.ErrClosed
	}
	if !w.submitMu.TryLock() {
		return console.SubmitOutcome{}, mode.ErrBusy
	}
	defer w.submitMu.Unlock()

	if w.Closed() {
		return console.SubmitOutcome{SessionClosed: true, Exit: true}, mode.ErrClosed
	}

	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = w.user.Name()
	}
	classification := req.Classification
	if classification.Kind == console.InputEmpty && strings.TrimSpace(req.Code) != "" {
		classification = console.ClassifyInput(req.Code)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	subID := w.submitSeq.Add(1)
	id := console.SubmissionID{Window: w.id, Number: subID}
	defer func() {
		out.Submission = id
		var current *mode.Session
		if out.SessionID == "" {
			out.SessionID, out.VMGeneration, current = w.publishedVM()
		}
		if out.SessionID == "" && out.Execution.SessionID != "" {
			out.SessionID, out.VMGeneration = out.Execution.SessionID, out.Execution.Generation
		}
		// Comments can complete without rebuilding a dead VM. A host exit
		// only detaches the view and already reports its explicit outcome.
		if !out.Exit {
			out.SessionClosed = out.SessionClosed || current == nil || current.Closed()
		}
	}()
	if classification.Kind == console.InputEmpty {
		return console.SubmitOutcome{}, nil
	}
	runCtx = context.WithValue(runCtx, submissionKey{}, id)
	runCtx = context.WithValue(runCtx, toolKey{}, toolOrigin{})
	runCtx = context.WithValue(runCtx, execOriginKey{}, execOrigin{})
	runCtx = context.WithValue(runCtx, agentInterruptKey{window: w.id}, nil)
	var streamedText atomic.Bool
	wrappedEmit := emit
	if emit != nil {
		events := console.Subscribe(func(ev console.WindowEvent) error {
			ev.Submission = id
			if ev.EventID == "" {
				ev.EventID = w.nextEventID(subID)
			}
			if ev.Type == console.EventTextDelta && ev.Text != "" {
				streamedText.Store(true)
			}
			return emit(ev)
		})
		defer events.Detach()
		wrappedEmit = events.Emit
	}
	w.activeMu.Lock()
	w.activeEmit = wrappedEmit
	w.activeCancel = cancel
	w.activeTurnUsedDoro = false
	w.activeExitRequested = false
	w.activeExitCode = 0
	w.activeSubmitID = subID
	w.inTopLevelSubmit = true
	w.lastDoroReply = ""
	w.hasLastDoroReply = false
	w.activeMu.Unlock()
	defer func() {
		w.activeMu.Lock()
		w.activeEmit = nil
		w.activeCancel = nil
		w.activeTurnUsedDoro = false
		w.activeExitRequested = false
		w.activeExitCode = 0
		w.activeSubmitID = 0
		w.inTopLevelSubmit = false
		w.activeMu.Unlock()
	}()

	// Comment-only input: syntax sugar for `await doro.ask("...")`.
	if classification.Kind == console.InputCommentOnly {
		// Empty-body comments like `//` or `/**/` are silent no-ops like blank input.
		if strings.TrimSpace(classification.CommentText) == "" {
			return console.SubmitOutcome{}, nil
		}
		if w.doro == nil {
			w.mu.Lock()
			firstNotice := !w.noModelNoticed
			w.noModelNoticed = true
			w.mu.Unlock()
			if firstNotice && wrappedEmit != nil {
				_ = wrappedEmit(console.WindowEvent{
					Type:       console.EventSystemNotice,
					FloorDepth: req.FloorDepth,
					Notice:     "未配置模型，注释不会发给 Agent",
				})
			}
			return console.SubmitOutcome{}, nil
		}

		quoted, err := json.Marshal(classification.CommentText)
		if err != nil {
			return console.SubmitOutcome{}, err
		}
		execCode := fmt.Sprintf("await doro.ask(%s)", string(quoted))
		return w.executeHumanTurn(runCtx, actor, req.FloorDepth, req.Code, execCode, classification.CommentText, true, req.AlreadyEchoed, wrappedEmit, &streamedText)
	}

	return w.executeHumanTurn(runCtx, actor, req.FloorDepth, req.Code, req.Code, "", false, req.AlreadyEchoed, wrappedEmit, &streamedText)
}

func (w *Window) executeHumanTurn(
	ctx context.Context,
	actor string,
	floorDepth int,
	displayCode string,
	execCode string,
	commentText string,
	isCommentOnly bool,
	alreadyEchoed bool,
	emit func(console.WindowEvent) error,
	streamedText *atomic.Bool,
) (console.SubmitOutcome, error) {
	sess, err := w.ensureLiveSession(ctx)
	if err != nil {
		closed := w.Closed()
		return console.SubmitOutcome{Exit: closed, SessionClosed: closed}, err
	}

	sessionID, gen, executing := w.publishedVM()
	if sess != executing {
		return console.SubmitOutcome{}, mode.ErrBusy
	}

	// Reserve the single monotonic logical TurnSeq BEFORE emitting EventInput so
	// EventInput, EventToolCallResult, and outer/nested turns share exact causal IDs.
	seq := w.record.NextSeq()
	subID := w.submission(ctx).Number
	if subID == 0 {
		if sid, ok := ctx.Value(submissionKey{}).(console.SubmissionID); ok && sid.Window == w.id {
			subID = sid.Number
		}
	}
	inputEventID := w.nextEventID(subID)

	// Emit EventInput before execution so PlainMode and structured consumers
	// record human input consistently with interactive TTY echo.
	if emit != nil {
		_ = emit(console.WindowEvent{
			Type:          console.EventInput,
			SessionID:     sessionID,
			VMGeneration:  gen,
			EventID:       inputEventID,
			TurnSeq:       seq,
			ShowIndex:     int(seq),
			Actor:         actor,
			ActorKind:     console.ActorHuman,
			FloorDepth:    floorDepth,
			Code:          displayCode,
			IsHuman:       true,
			IsCommentOnly: isCommentOnly,
			AlreadyEchoed: alreadyEchoed,
		})
	}

	ctxWithOrigin := context.WithValue(ctx, execOriginKey{}, execOrigin{
		window:    w.id,
		eventID:   inputEventID,
		turnSeq:   seq,
		sessionID: sessionID,
		vmGen:     gen,
		actor:     actor,
		actorKind: console.ActorHuman,
	})
	runCtx := w.withTurnActionApproval(ctxWithOrigin, actor, floorDepth, emit)
	runCtx, rCol, ownedReceipts := w.startTurnReceipts(runCtx)
	beforeDiffs := w.snapshotDiffVersions(runCtx)
	execCtx := withTurnDiffSnapshot(runCtx, beforeDiffs)
	res, runErr := w.submitRoot(execCtx, sess, mode.Request{
		MinTurnSeq: seq,
		Actor:      actor,
		Code:       execCode,
	})
	if res.ExitRequested {
		w.recordExitRequest(res.ExitCode)
	}
	var turnReceipts *receipts.TurnSummary
	if ownedReceipts && rCol != nil {
		canceledOrTimedOut := runCtx.Err() != nil || res.Status == mode.StatusCanceled || res.Status == mode.StatusTimeout || res.Status == mode.StatusInterrupted
		sum := rCol.Finalize(canceledOrTimedOut)
		if sum.Total > 0 {
			turnReceipts = &sum
			w.markUnknownReceipt(sum.HasUnknownWrite)
		}
	}
	turnDiffs := w.collectTurnDiffs(runCtx, beforeDiffs)

	// mode natively binds `_` and `_<res.TurnSeq>` to the live untruncated JS value
	// for every completed turn with a result (single or multi-statement, including Preview).
	valueBound := res.HasResult && !res.IsUndefined && !res.SessionClosed && res.Error == nil && runErr == nil && hasNumberedResult(res)

	var toolErr *agent.ToolError
	if res.Error != nil {
		toolErr = &agent.ToolError{
			Status:   string(res.Error.Status),
			Message:  res.Error.Message,
			Filename: res.Error.Filename,
			Line:     res.Error.Line,
			Column:   res.Error.Column,
			Stack:    res.Error.Stack,
		}
	} else if runErr != nil {
		toolErr = &agent.ToolError{
			Status:  string(res.Status),
			Message: runErr.Error(),
		}
	}

	turn := PublicTurn{
		BackgroundWarnings: agent.BackgroundWarningsFrom(res),

		SessionID:      sessionID,
		VMGeneration:   gen,
		EventID:        inputEventID,
		TurnSeq:        seq,
		VMSeq:          res.TurnSeq,
		Actor:          actor,
		ActorKind:      console.ActorHuman,
		FloorDepth:     floorDepth,
		Code:           displayCode,
		CommentText:    commentText,
		IsHuman:        true,
		IsCommentOnly:  isCommentOnly,
		Status:         res.Status,
		HasResult:      res.HasResult,
		Result:         res.Value,
		ValueAvailable: valueBound,
		IsNull:         res.IsNull,
		IsUndefined:    res.IsUndefined,
		Preview:        res.Preview,
		Truncated:      res.Truncated,
		Logs:           res.Logs,
		LogsTruncated:  res.LogsTruncated,
		LogsDropped:    res.LogsDropped,
		Error:          toolErr,
		Receipts:       turnReceipts,
		Notice:         res.AppendSourceNotice(""),
	}
	if toolErr != nil {
		turn.ErrorMessage = toolErr.Message
	}
	seq = w.record.appendVM(sess.ID(), turn)

	w.activeMu.RLock()
	usedDoro := w.activeTurnUsedDoro
	w.activeMu.RUnlock()
	if (isCommentOnly || usedDoro) && w.doro != nil && toolErr == nil {
		w.doro.markSeen(seq, turn.HasBackgroundWarnings())
	}

	if emit != nil {
		// Comment-only input (`// ...`) is rewritten to `await doro.ask("...")`,
		// where the Agent already streamed its final reply via EventTextDelta
		// (followed by EventTurnEnd). Suppress duplicate result rendering of
		// the returned answer string on success ONLY when non-empty text was
		// actually streamed, preserving visibility for non-streaming clients,
		// errors, logs, full history, and `_n`.
		didStream := streamedText != nil && streamedText.Load()
		suppressDuplicateResult := isCommentOnly && didStream && toolErr == nil && runErr == nil && res.Error == nil
		if !suppressDuplicateResult || len(res.Logs) > 0 || res.LogsTruncated || turn.Notice != "" || turn.HasBackgroundWarnings() || turnReceipts != nil || len(turnDiffs) > 0 {
			tr := &agent.ToolCallResultEvent{
				BackgroundWarnings: turn.BackgroundWarnings,

				Status:        string(res.Status),
				IsError:       toolErr != nil,
				HasResult:     res.HasResult && !suppressDuplicateResult,
				Result:        res.Value,
				Preview:       res.Preview,
				Truncated:     res.Truncated,
				IsNull:        res.IsNull,
				IsUndefined:   res.IsUndefined,
				Logs:          res.Logs,
				LogsTruncated: res.LogsTruncated,
				LogsDropped:   res.LogsDropped,
				StatePartial:  res.StatePartial,
				SessionClosed: res.SessionClosed || sess.Closed(),
				Error:         toolErr,
				Receipts:      cloneTurnSummary(turnReceipts),
				Notice:        turn.Notice,
			}
			if suppressDuplicateResult {
				tr.Result = nil
				tr.Preview = false
				tr.Truncated = false
				tr.IsNull = false
				tr.IsUndefined = false
			}
			turnIdx := 0
			if valueBound {
				turnIdx = int(res.TurnSeq)
			}
			_ = emit(console.WindowEvent{
				Type:          console.EventToolCallResult,
				SessionID:     sessionID,
				VMGeneration:  gen,
				ParentEventID: inputEventID,
				TurnSeq:       seq,
				Actor:         actor,
				ActorKind:     console.ActorHuman,
				FloorDepth:    floorDepth,
				TurnIndex:     turnIdx,
				ShowIndex:     int(seq),
				SourceCode:    displayCode,
				ToolResult:    tr,
				Receipts:      cloneTurnSummary(turnReceipts),
				FileDiffs:     turnDiffs,
			})
		}
	}

	// Surface and record any background timer logs / unhandled promise rejections.
	if len(res.BackgroundLogs) > 0 || res.BackgroundLogsTruncated || res.BackgroundLogsDropped > 0 {
		w.record.Append(PublicTurn{
			SessionID:      sessionID,
			VMGeneration:   gen,
			Actor:          actor,
			ActorKind:      console.ActorHuman,
			FloorDepth:     floorDepth,
			IsHuman:        true,
			Status:         mode.StatusCompleted,
			Logs:           res.BackgroundLogs,
			LogsTruncated:  res.BackgroundLogsTruncated,
			LogsDropped:    res.BackgroundLogsDropped,
			BackgroundLogs: true,
		})
		if emit != nil {
			_ = emit(console.WindowEvent{
				Type:         console.EventBackgroundLogs,
				SessionID:    sessionID,
				VMGeneration: gen,
				Actor:        actor,
				ActorKind:    console.ActorHuman,
				FloorDepth:   floorDepth,
				Detached:     true,
				BackgroundLogs: &agent.BackgroundLogsEvent{
					Entries:   res.BackgroundLogs,
					Truncated: res.BackgroundLogsTruncated,
					Dropped:   res.BackgroundLogsDropped,
				},
			})
		}
	}

	// Execute any deferred post-turn `session.reset()` or `session.close()`,
	// or honor JS `exit(code?)` (which leaves the frontend without deleting host archive).
	w.activeMu.RLock()
	activeSubID := w.activeSubmitID
	w.activeMu.RUnlock()
	pending := w.consumePendingAction(sess, activeSubID)
	exited, exitCode := w.activeTurnExit()
	outcome := console.SubmitOutcome{
		Execution:     console.VMIdentity{SessionID: sessionID, Generation: gen},
		TurnIndex:     int(seq),
		Exit:          exited,
		ExitCode:      exitCode,
		SessionClosed: res.SessionClosed || sess.Closed(),
	}

	switch pending {
	case "close":
		if w.cfg.HostSessionControl != nil {
			closed, err := w.cfg.HostSessionControl.Close(context.Background())
			if err != nil {
				return outcome, err
			}
			outcome.SessionID, outcome.VMGeneration = closed.SessionID, closed.VMGeneration
		}
		_ = w.Close()
		outcome.SessionClosed = true
		outcome.Exit = true
	case "reset":
		// Per API.md:143 & CLI.md:71, session.reset() rebuilds the live VM
		// (`vm_generation + 1`) while preserving logical Session identity & PublicRecord.
		if w.cfg.HostSessionControl != nil {
			reset, err := w.cfg.HostSessionControl.Reset(context.Background())
			if err != nil {
				return outcome, err
			}
			outcome.ResetPending = reset.Scheduled
		} else {
			if err := w.initStandaloneSession(true); err != nil {
				return outcome, err
			}
		}
		outcome.SessionClosed = w.Closed()
	default:
		if exited {
			// `exit(code)` leaves the interactive frontend and detaches/closes the local
			// Window without deleting a Host-managed logical session's archive or live VM.
			if w.cfg.HostBridge != nil {
				w.mu.Lock()
				w.closed = true
				w.mu.Unlock()
				w.cfg.HostBridge.detachWindow(w)
				outcome.SessionClosed = false
			} else {
				_ = w.Close()
				outcome.SessionClosed = true
			}
			outcome.Exit = true
		}
	}

	return outcome, nil
}
