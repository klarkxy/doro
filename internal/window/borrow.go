package window

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// A nested user.ask can outlive its tool. Carry the owning Agent's cancel
// function through that tool's context so a late interrupt cannot target
// another invocation, even on the same session.
type agentInterruptKey struct{ window uint64 }

func (w *Window) borrowForAgent(ctx context.Context, d *DoroParticipant, question string) (any, error) {
	sess := w.currentSession()
	if sess == nil || sess.Closed() {
		return nil, mode.ErrClosed
	}
	return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: d.Name()}, func(floorCtx context.Context) (any, error) {
		depth := sess.FloorDepth() - 1
		if depth < 1 {
			depth = 1
		}
		agentCtx, cancelAgent := context.WithCancel(floorCtx)
		defer cancelAgent()
		agentCtx = context.WithValue(agentCtx, agentInterruptKey{window: w.id}, cancelAgent)
		return d.runOnBorrowedFloor(agentCtx, sess, depth, question, w.getActiveEmit(floorCtx))
	})
}

func (w *Window) askUser(ctx context.Context, u *UserParticipant, question string, secret bool) (any, error) {
	// Fail closed BEFORE borrowing floor or emitting any ask event if the active
	// frontend has not opted into protected non-echoing secret input (#412).
	if secret && w.cfg.SecretAsker == nil && !w.cfg.SupportsSecretAsk {
		return nil, secrets.ErrSecretInputUnavailable
	}
	sess := w.currentSession()
	if sess == nil || sess.Closed() {
		return nil, mode.ErrClosed
	}
	fromActor := ""
	if top, ok := sess.FloorTop(); ok {
		fromActor = top.Actor
	}
	sid, vmGen := w.currentIdentity()
	if sid == "" {
		sid = sess.ID()
	}

	var interruptedExec <-chan struct{}
	value, err := sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: u.Name()}, func(floorCtx context.Context) (any, error) {
		depth := sess.FloorDepth() - 1
		if depth < 1 {
			depth = 1
		}
		var (
			frameID       uint64
			parentTurnSeq int64
		)
		if top, ok := sess.FloorTop(); ok {
			frameID = top.FrameID
			parentTurnSeq = top.ParentTurnSeq
		}
		// BorrowFloor can detach this callback during the read. Capture the
		// owning submit and tool together while this borrow is still live.
		submission := w.submission(floorCtx)
		var cancel context.CancelFunc
		tool, _ := floorCtx.Value(toolKey{}).(toolOrigin)
		if tool.done != nil {
			select {
			case <-tool.done:
				tool = toolOrigin{}
			default:
			}
		}
		if tool.window != w.id || (tool.root != 0 && tool.root != submission.Number) {
			tool = toolOrigin{}
		}
		parentOrigin := w.currentExecOrigin(floorCtx)
		parentEventID := tool.eventID
		if parentEventID == "" {
			parentEventID = parentOrigin.eventID
		}
		if parentTurnSeq == 0 {
			if tool.turnSeq > 0 {
				parentTurnSeq = tool.turnSeq
			} else {
				parentTurnSeq = parentOrigin.turnSeq
			}
		}
		var emit func(console.WindowEvent) error
		if submission.Number != 0 {
			w.activeMu.RLock()
			if w.activeSubmitID == submission.Number && w.activeExitRequested {
				w.activeMu.RUnlock()
				return nil, mode.ErrClosed
			}
			if w.activeSubmitID == submission.Number {
				cancel, emit = w.activeCancel, w.activeEmit
			} else {
				// A direct Session.Submit can use context.WithoutCancel on a
				// prior prompt. Its fresh floor must not inherit that routing.
				submission.Number = 0
				if w.activeExitRequested {
					tool = toolOrigin{}
				}
			}
			w.activeMu.RUnlock()
		}
		if err := floorCtx.Err(); err != nil {
			return nil, err
		}
		// The application may retain or reuse the public callback context.
		// Strip private routing credentials, including during result delivery
		// before the enclosing Submit returns. The request carries its identity.
		replyCtx := context.WithValue(floorCtx, submissionKey{}, nil)
		replyCtx = context.WithValue(replyCtx, toolKey{}, nil)
		replyCtx = context.WithValue(replyCtx, execOriginKey{}, nil)
		replyCtx = context.WithValue(replyCtx, agentInterruptKey{window: w.id}, nil)
		fromActorKind := parentOrigin.actorKind
		if fromActorKind == console.ActorUnknown && fromActor != "" {
			if fromActor == w.user.Name() {
				fromActorKind = console.ActorHuman
			} else {
				fromActorKind = console.ActorAgent
			}
		}
		askReq := UserAskRequest{
			Submission:    submission,
			SessionID:     sid,
			VMGeneration:  vmGen,
			EventID:       w.nextEventID(submission.Number),
			ToolCallID:    tool.id,
			ParentEventID: parentEventID,
			ParentTurnSeq: parentTurnSeq,
			FloorFrameID:  frameID,
			FromActor:     fromActor,
			FromActorKind: fromActorKind,
			FloorDepth:    depth,
			Question:      question,
			Secret:        secret,
		}
		if secret {
			var secretVal string
			var askErr error
			if w.cfg.SecretAsker != nil {
				secretVal, askErr = w.cfg.SecretAsker(replyCtx, askReq)
			} else {
				var rep UserAskReply
				rep, askErr = u.asker(replyCtx, askReq)
				if askErr == nil {
					if !rep.SecretProtected {
						return nil, secrets.ErrSecretInputUnavailable
					}
					if rep.HasDirectValue {
						if s, ok := rep.DirectValue.(string); ok {
							secretVal = s
						} else {
							return nil, secrets.ErrSecretInputUnavailable
						}
					} else {
						secretVal = rep.RawInput
					}
				}
			}
			if askErr != nil {
				if errors.Is(askErr, console.ErrInterrupted) {
					interruptedExec = tool.done
					if cancel != nil {
						cancel()
					} else {
						w.interruptDirect(floorCtx, sess)
					}
					if cancelAgent, ok := floorCtx.Value(agentInterruptKey{window: w.id}).(context.CancelFunc); ok {
						cancelAgent()
					}
					return nil, context.Canceled
				}
				return nil, askErr
			}
			if floorCtx.Err() != nil {
				return nil, context.Canceled
			}
			if submission.Number != 0 {
				w.activeMu.RLock()
				stillActive := w.activeSubmitID == submission.Number
				w.activeMu.RUnlock()
				if !stillActive {
					return nil, context.Canceled
				}
			}
			// Store secret exclusively in the per-window in-memory Vault; NEVER append
			// plaintext to PublicRecord, EventInput, or JS return values (#412).
			vault := w.activeVault(ctx)
			label := sanitizeSecretLabel(question)
			handle := vault.Put(label, secretVal)
			return map[string]any{
				askSentinelSecretHandle: true,
				"id":                    handle.ID,
				"label":                 handle.Label,
			}, nil
		}
		reply, err := u.asker(replyCtx, askReq)
		if err != nil {
			if errors.Is(err, console.ErrInterrupted) {
				interruptedExec = tool.done
				if cancel != nil {
					// Stop the outer evaluation first so JS cannot catch the
					// Agent's rejection. The session slot may then be reused.
					cancel()
				} else {
					// A direct Session.Submit has no window cancel function.
					// Its root TurnEventEnd takes w.mu before releasing the
					// slot, so it cannot be replaced between check and signal.
					w.interruptDirect(floorCtx, sess)
				}
				// Cancellation of the outer evaluation can reach async host
				// calls later. Cancel this Agent before releasing the user
				// floor and letting a timed-out tool return to its loop.
				if cancelAgent, ok := floorCtx.Value(agentInterruptKey{window: w.id}).(context.CancelFunc); ok {
					cancelAgent()
				}
				return nil, context.Canceled
			}
			return nil, err
		}
		// A responder may ignore cancellation and finish after the floor
		// has been detached. Never look up a newer submission's callbacks.
		valid := func() bool {
			if floorCtx.Err() != nil {
				return false
			}
			if submission.Number == 0 {
				return true
			}
			w.activeMu.RLock()
			defer w.activeMu.RUnlock()
			return w.activeSubmitID == submission.Number
		}
		if !valid() {
			return nil, context.Canceled
		}
		if reply.HasDirectValue || !reply.EvaluateAsJS {
			return reply.DirectValue, nil
		}

		// Recheck after classification, JS evaluation and any slow event
		// observer. Do not let the owner turn change while committing a record.
		appendCurrent := func(turn PublicTurn) bool {
			w.activeMu.RLock()
			defer w.activeMu.RUnlock()
			if floorCtx.Err() != nil || (submission.Number != 0 && submission.Number != w.activeSubmitID) {
				return false
			}
			w.record.Append(turn)
			return true
		}

		// TUI semantics: comment-only reply -> string; JS expression/script -> live evaluated value!
		cls := console.ClassifyInput(reply.RawInput)
		if !valid() {
			return nil, context.Canceled
		}
		if cls.Kind == console.InputCommentOnly {
			if reply.CommentText != nil {
				cls.CommentText = *reply.CommentText
			}
			seq := w.record.NextSeq()
			replyEvID := w.nextEventID(submission.Number)
			if !appendCurrent(PublicTurn{
				SessionID:      sid,
				VMGeneration:   vmGen,
				EventID:        replyEvID,
				ParentEventID:  parentEventID,
				CallID:         tool.id,
				TurnSeq:        seq,
				ParentTurnSeq:  parentTurnSeq,
				FloorFrameID:   frameID,
				Actor:          u.Name(),
				ActorKind:      console.ActorHuman,
				FloorDepth:     depth,
				Code:           reply.RawInput,
				CommentText:    cls.CommentText,
				IsHuman:        true,
				IsCommentOnly:  true,
				Status:         mode.StatusCompleted,
				HasResult:      true,
				Result:         cls.CommentText,
				ValueAvailable: false,
			}) {
				return nil, context.Canceled
			}
			if emit != nil {
				_ = emit(console.WindowEvent{
					Type:          console.EventInput,
					SessionID:     sid,
					VMGeneration:  vmGen,
					EventID:       replyEvID,
					ParentEventID: parentEventID,
					CallID:        tool.id,
					TurnSeq:       seq,
					ShowIndex:     int(seq),
					ParentTurnSeq: parentTurnSeq,
					FloorFrameID:  frameID,
					Actor:         u.Name(),
					ActorKind:     console.ActorHuman,
					FloorDepth:    depth,
					Code:          reply.RawInput,
					IsHuman:       true,
					IsCommentOnly: true,
				})
			}
			return cls.CommentText, nil
		}
		if cls.Kind == console.InputEmpty {
			return "", nil
		}

		// Reserve TurnSeq and EventID before emitting EventInput so input and
		// result share explicit parent/turn correlation.
		seq := w.record.NextSeq()
		replyEvID := w.nextEventID(submission.Number)
		if emit != nil {
			_ = emit(console.WindowEvent{
				Type:          console.EventInput,
				SessionID:     sid,
				VMGeneration:  vmGen,
				EventID:       replyEvID,
				ParentEventID: parentEventID,
				CallID:        tool.id,
				TurnSeq:       seq,
				ShowIndex:     int(seq),
				ParentTurnSeq: parentTurnSeq,
				FloorFrameID:  frameID,
				Actor:         u.Name(),
				ActorKind:     console.ActorHuman,
				FloorDepth:    depth,
				Code:          reply.RawInput,
				IsHuman:       true,
			})
		}

		if !valid() {
			return nil, context.Canceled
		}
		// Execute reply verbatim on the borrowed `user` floor. mode natively binds
		// `_<res.TurnSeq>` to the exact live JS value (even for multi-statement scripts,
		// Map/Set/functions/circular objects, or >64 KiB strings that trigger Preview).
		res, subErr := sess.Submit(floorCtx, mode.Request{
			MinTurnSeq: seq,
			Actor:      u.Name(),
			Code:       reply.RawInput,
		})
		if res.ExitRequested {
			w.activeMu.Lock()
			if submission.Number != 0 && w.activeSubmitID == submission.Number && floorCtx.Err() == nil {
				w.activeExitRequested = true
				w.activeExitCode = res.ExitCode
			}
			w.activeMu.Unlock()
		}
		// An expired answer that never entered JS must leave no trace.
		// Once admitted, the evaluation has a reserved sequence and may
		// have changed state or drained pending logs even on cancellation.
		if !valid() && res.TurnSeq == 0 && len(res.BackgroundLogs) == 0 && !res.BackgroundLogsTruncated &&
			res.BackgroundLogsDropped == 0 && len(res.BackgroundSourceWarnings) == 0 && res.BackgroundSourceWarningsDropped == 0 {
			return nil, context.Canceled
		}

		valueBound := res.HasResult && !res.IsUndefined && !res.SessionClosed && res.Error == nil && subErr == nil && hasNumberedResult(res)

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
		} else if subErr != nil {
			toolErr = &agent.ToolError{
				Status:  string(res.Status),
				Message: subErr.Error(),
			}
		}

		notice := res.AppendSourceNotice("")
		warnings := agent.BackgroundWarningsFrom(res)
		completed := PublicTurn{
			BackgroundWarnings: warnings,

			SessionID:      sid,
			VMGeneration:   vmGen,
			EventID:        replyEvID,
			ParentEventID:  parentEventID,
			CallID:         tool.id,
			TurnSeq:        seq,
			VMSeq:          res.TurnSeq,
			ParentTurnSeq:  parentTurnSeq,
			FloorFrameID:   frameID,
			Actor:          u.Name(),
			ActorKind:      console.ActorHuman,
			Notice:         notice,
			FloorDepth:     depth,
			Code:           reply.RawInput,
			IsHuman:        true,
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
		}
		// The VM has drained these logs. Commit them before calling a
		// potentially blocking consumer. Detached observers must not receive them.
		batch := []PublicTurn{completed}
		if len(res.BackgroundLogs) > 0 || res.BackgroundLogsTruncated || res.BackgroundLogsDropped > 0 {
			batch = append(batch, PublicTurn{
				SessionID:      sid,
				VMGeneration:   vmGen,
				Actor:          u.Name(),
				ActorKind:      console.ActorHuman,
				FloorDepth:     depth,
				IsHuman:        true,
				Status:         mode.StatusCompleted,
				Logs:           res.BackgroundLogs,
				LogsTruncated:  res.BackgroundLogsTruncated,
				LogsDropped:    res.BackgroundLogsDropped,
				BackgroundLogs: true,
			})
		}
		for _, turn := range batch {
			w.record.appendVM(sess.ID(), turn)
		}
		// A tool can expire while the top-level submission and observer
		// remain live. Deliver completed data to that observer only; the
		// subscription itself revokes delivery on return or detach.
		if emit != nil {
			turnIdx := 0
			if valueBound {
				turnIdx = int(res.TurnSeq)
			}
			_ = emit(console.WindowEvent{
				Type:          console.EventToolCallResult,
				SessionID:     sid,
				VMGeneration:  vmGen,
				ParentEventID: replyEvID,
				CallID:        tool.id,
				TurnSeq:       seq,
				ParentTurnSeq: parentTurnSeq,
				FloorFrameID:  frameID,
				Actor:         u.Name(),
				ActorKind:     console.ActorHuman,
				FloorDepth:    depth,
				TurnIndex:     turnIdx,
				ShowIndex:     int(seq),
				SourceCode:    reply.RawInput,
				ToolResult: &agent.ToolCallResultEvent{
					BackgroundWarnings: warnings,

					Status:        string(res.Status),
					IsError:       toolErr != nil,
					HasResult:     res.HasResult,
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
					Notice:        notice,
				},
			})
		}

		if len(batch) > 1 {
			if emit != nil {
				_ = emit(console.WindowEvent{
					Type:         console.EventBackgroundLogs,
					SessionID:    sid,
					VMGeneration: vmGen,
					Actor:        u.Name(),
					ActorKind:    console.ActorHuman,
					FloorDepth:   depth,
					Detached:     true,
					BackgroundLogs: &agent.BackgroundLogsEvent{
						Entries:   res.BackgroundLogs,
						Truncated: res.BackgroundLogsTruncated,
						Dropped:   res.BackgroundLogsDropped,
					},
				})
			}
		}

		if !valid() {
			return nil, context.Canceled
		}
		if subErr != nil {
			return nil, subErr
		}
		if res.Error != nil {
			return nil, fmt.Errorf("user.ask reply %s: %s", res.Error.Status, res.Error.Message)
		}
		if res.ExitRequested {
			return nil, mode.ErrClosed
		}
		if res.SessionClosed {
			return nil, mode.ErrClosed
		}
		if !res.HasResult || res.IsUndefined {
			return map[string]any{askSentinelUndefined: true}, nil
		}
		if hasNumberedResult(res) || res.ResultRef == "_" {
			return map[string]any{askSentinelTurnVar: res.ResultRef}, nil
		}
		// No result slot could be committed. The serialized display value
		// can be partial or redacted and cannot replace the actual JS value.
		return nil, fmt.Errorf("user.ask: could not bind the reply in the current VM")
	})
	// The asking JS must finish aborting before its try/catch can see a
	// rejection. Release the user floor first: the tool cannot finish while
	// that frame is borrowed, and waiting inside it can exhaust interrupt
	// grace and destroy a responsive window.
	if interruptedExec != nil {
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-interruptedExec:
		case <-timer.C:
		}
		timer.Stop()
	}
	return value, err
}

// Match HostBridge.attachWindow's bridge-before-window lock order.
// onTurnEvent cannot release the old root while the interrupt is delivered.
func (w *Window) interruptDirect(ctx context.Context, sess *mode.Session) {
	b := w.cfg.HostBridge
	if b != nil {
		b.mu.RLock()
		defer b.mu.RUnlock()
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	current := w.sess
	if b != nil {
		if b.win != w {
			return
		}
		current = b.sess
	}
	if !w.closed && current == sess && ctx.Err() == nil {
		sess.InterruptAll()
	}
}
