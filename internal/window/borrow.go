package window

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/internal/subagent"
	"github.com/klarkxy/doro/mode"
)

// A nested user.ask can outlive its tool. Carry the owning Agent's cancel
// function through that tool's context so a late interrupt cannot target
// another invocation, even on the same session.
type agentInterruptKey struct{ window uint64 }

func (w *Window) borrowForAgent(ctx context.Context, d *DoroParticipant, question string) (any, error) {
	if d == nil || d.left.Load() {
		return nil, ErrParticipantNotFound
	}
	if !d.isAvailable() {
		reason := d.offlineReasonText()
		if reason != "" {
			return nil, fmt.Errorf("%w: %s (%s)", ErrParticipantUnavailable, d.Name(), reason)
		}
		return nil, fmt.Errorf("%w: %s", ErrParticipantUnavailable, d.Name())
	}
	if sub := w.submission(ctx); sub.Number != 0 && w.isSubmissionTakenOver(sub.Number) {
		return nil, context.Canceled
	}
	sess := w.currentSession()
	if sess == nil || sess.Closed() {
		return nil, mode.ErrClosed
	}
	return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: d.Name()}, func(floorCtx context.Context) (any, error) {
		if d.left.Load() {
			return nil, ErrParticipantNotFound
		}
		if sub := w.submission(floorCtx); sub.Number != 0 && w.isSubmissionTakenOver(sub.Number) {
			return nil, context.Canceled
		}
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

// RequestTakeover initiates a non-blocking safe human takeover:
//   - marks the active submission taken over so subsequent Agent actions/dispatches stop immediately;
//   - revokes every pending approval belonging to the interrupted submission;
//   - cancels the active submission context and sends InterruptAll() to unwind nested floor frames.
//
// It NEVER forcibly unlocks or destroys a still-busy VM and NEVER modifies user drafts.
func (w *Window) RequestTakeover() (wasBusy bool, revoked int) {
	if w == nil {
		return false, 0
	}
	w.activeMu.Lock()
	wasBusy = w.inTopLevelSubmit
	if wasBusy {
		w.activeTakeover = true
	}
	cancel := w.activeCancel
	var approvalCancels []context.CancelFunc
	for id, fn := range w.activeApprovalCancels {
		delete(w.activeApprovalCancels, id)
		if fn != nil {
			approvalCancels = append(approvalCancels, fn)
		}
	}
	revoked = len(approvalCancels)
	w.activeMu.Unlock()

	for _, fn := range approvalCancels {
		fn()
	}
	if sb := w.SubagentBridge(); sb != nil && sb.Manager() != nil {
		if subRevoked := sb.Manager().RevokePendingApprovals("revoked by human takeover"); subRevoked > 0 {
			revoked += subRevoked
		}
	}
	if cancel != nil {
		cancel()
	}
	if sess := w.currentSession(); sess != nil && !sess.Closed() {
		if sess.FloorDepth() > 0 {
			wasBusy = true
			sess.InterruptAll()
		}
	}
	return wasBusy, revoked
}

// Takeover performs a safe human takeover and waits up to ctx for the VM floor
// to release cleanly.
//
// If ctx expires while the VM is still busy, Takeover returns StillBusy=true
// and Released=false WITHOUT forcibly unlocking or closing the VM. Callers MUST
// keep showing a stopping/waiting state until the floor actually releases or the
// user explicitly requests HardInterrupt().
func (w *Window) Takeover(ctx context.Context) TakeoverResult {
	if w == nil {
		return TakeoverResult{Released: true}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	w.activeMu.RLock()
	startSeq := w.activeStartTurnSeq
	startWriteSeq := w.activeStartWriteSeq
	var startDiffs map[string]string
	if len(w.activeStartDiffVersions) > 0 {
		startDiffs = make(map[string]string, len(w.activeStartDiffVersions))
		for k, v := range w.activeStartDiffVersions {
			startDiffs[k] = v
		}
	}
	submitDone := w.activeSubmitDone
	w.activeMu.RUnlock()

	wasBusy, revoked := w.RequestTakeover()
	var runningSubagents []subagent.TaskSnapshot
	if sb := w.SubagentBridge(); sb != nil && sb.Manager() != nil {
		runningSubagents = sb.Manager().RunningTasks()
	}
	sess := w.currentSession()
	if !wasBusy && (sess == nil || sess.Closed() || sess.FloorDepth() == 0) {
		sideEffects, diffs, recs := w.collectSideEffectsSince(startSeq, startWriteSeq, startDiffs)
		return TakeoverResult{
			WasBusy:          false,
			Released:         true,
			PreservedVM:      sess != nil && !sess.Closed(),
			RevokedApprovals: revoked,
			SideEffects:      sideEffects,
			FileDiffs:        diffs,
			Receipts:         recs,
			RunningSubagents: runningSubagents,
		}
	}

	released := true
	if sess != nil && !sess.Closed() {
		if err := sess.WaitFloorIdle(ctx); err != nil && !errors.Is(err, mode.ErrClosed) {
			released = false
		}
	}
	if released && submitDone != nil {
		select {
		case <-submitDone:
		case <-ctx.Done():
			released = false
		}
	}

	var holders []string
	preservedVM := false
	if cur := w.currentSession(); cur != nil && !cur.Closed() {
		preservedVM = true
		for _, f := range cur.FloorStack() {
			if f.Actor != "" && !slices.Contains(holders, f.Actor) {
				holders = append(holders, f.Actor)
			}
		}
		if len(holders) > 0 {
			released = false
		}
	}

	if sb := w.SubagentBridge(); sb != nil && sb.Manager() != nil {
		runningSubagents = sb.Manager().RunningTasks()
	}
	sideEffects, diffs, recs := w.collectSideEffectsSince(startSeq, startWriteSeq, startDiffs)
	return TakeoverResult{
		WasBusy:          true,
		Released:         released,
		StillBusy:        !released,
		PreservedVM:      preservedVM,
		RevokedApprovals: revoked,
		FloorHolders:     holders,
		SideEffects:      sideEffects,
		FileDiffs:        diffs,
		Receipts:         recs,
		RunningSubagents: runningSubagents,
	}
}

func (w *Window) collectSideEffectsSince(startSeq int64, startWriteSeq uint64, startDiffs map[string]string) ([]string, []filediff.FileDiff, []receipts.TurnSummary) {
	var (
		effects []string
		diffs   []filediff.FileDiff
		recs    []receipts.TurnSummary
	)
	if tr := w.activeTracker(context.Background()); tr != nil {
		for _, ch := range tr.ListChanges() {
			if prev, existed := startDiffs[ch.Path]; existed && prev == ch.NewVersion+"|"+ch.ChangeType {
				continue
			}
			diffs = append(diffs, ch)
			effects = append(effects, fmt.Sprintf("file %s: %s (+%d/-%d)", ch.ChangeType, ch.Path, ch.Additions, ch.Deletions))
		}
	}
	if wg := w.WriteGuard(); wg != nil {
		for _, m := range wg.RecentMutations() {
			if m.Seq <= startWriteSeq {
				continue
			}
			disp := m.DisplayPath
			if disp == "" {
				disp = m.Path
			}
			desc := fmt.Sprintf("[%s] file %s: %s", m.Owner, m.ChangeType, disp)
			if !slices.Contains(effects, desc) {
				effects = append(effects, desc)
			}
		}
	}
	for _, t := range w.record.Since(startSeq) {
		if t.Receipts == nil || t.Receipts.Total == 0 {
			continue
		}
		recs = append(recs, *cloneTurnSummary(t.Receipts))
		for _, item := range t.Receipts.Items {
			if !item.Mutating {
				continue
			}
			if item.Status == receipts.StatusCompleted || item.Status == receipts.StatusUnknown {
				desc := fmt.Sprintf("%s %s (%s)", item.Kind, strings.TrimSpace(item.Target), item.Status)
				if !slices.Contains(effects, desc) {
					effects = append(effects, desc)
				}
			}
		}
	}
	return effects, diffs, recs
}

// TakeoverStatus invokes Takeover(ctx) and returns primitive fields so
// internal/tui can trigger safe human takeover without importing internal/window.
func (w *Window) TakeoverStatus(ctx context.Context) (wasBusy, released, stillBusy, preservedVM bool, revoked int, holders, sideEffects []string) {
	res := w.Takeover(ctx)
	return res.WasBusy, res.Released, res.StillBusy, res.PreservedVM, res.RevokedApprovals, res.FloorHolders, res.SideEffects
}

// RunningSubagentSummaries returns formatted summaries of any currently active
// background subagent tasks (duck-typed by internal/tui without import cycles).
func (w *Window) RunningSubagentSummaries() []string {
	sb := w.SubagentBridge()
	if sb == nil || sb.Manager() == nil {
		return nil
	}
	running := sb.Manager().RunningTasks()
	if len(running) == 0 {
		return nil
	}
	out := make([]string, 0, len(running))
	for _, tk := range running {
		out = append(out, fmt.Sprintf("%s (%s · %s)", tk.ID, tk.Title, tk.Status))
	}
	return out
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
		bf, err := w.prepareBorrowFloor(sess, floorCtx)
		if err != nil {
			return nil, err
		}
		depth, frameID, parentTurnSeq := bf.depth, bf.frameID, bf.parentTurnSeq
		submission, tool, parentOrigin := bf.submission, bf.tool, bf.parentOrigin
		parentEventID, cancel, emit, replyCtx := bf.parentEventID, bf.cancel, bf.emit, bf.replyCtx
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
		toolErr := toolErrorFromModeResult(res, subErr)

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
				ToolResult:    newToolCallResultEvent(res, toolErr, warnings, notice, res.SessionClosed || sess.Closed()),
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

type borrowFloorContext struct {
	depth         int
	frameID       uint64
	parentTurnSeq int64
	submission    console.SubmissionID
	tool          toolOrigin
	parentOrigin  execOrigin
	parentEventID string
	cancel        context.CancelFunc
	emit          func(console.WindowEvent) error
	replyCtx      context.Context
}

func (w *Window) prepareBorrowFloor(sess *mode.Session, floorCtx context.Context) (borrowFloorContext, error) {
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
			return borrowFloorContext{}, mode.ErrClosed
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
		return borrowFloorContext{}, err
	}
	// The application may retain or reuse the public callback context.
	// Strip private routing credentials, including during result delivery
	// before the enclosing Submit returns. The request carries its identity.
	replyCtx := context.WithValue(floorCtx, submissionKey{}, nil)
	replyCtx = context.WithValue(replyCtx, toolKey{}, nil)
	replyCtx = context.WithValue(replyCtx, execOriginKey{}, nil)
	replyCtx = context.WithValue(replyCtx, agentInterruptKey{window: w.id}, nil)
	return borrowFloorContext{
		depth:         depth,
		frameID:       frameID,
		parentTurnSeq: parentTurnSeq,
		submission:    submission,
		tool:          tool,
		parentOrigin:  parentOrigin,
		parentEventID: parentEventID,
		cancel:        cancel,
		emit:          emit,
		replyCtx:      replyCtx,
	}, nil
}
