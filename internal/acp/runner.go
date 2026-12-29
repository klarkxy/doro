package acp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

type hostSessionRunnerOptions struct {
	getWindowState  func() *hostcap.WindowState
	bindWSInContext bool
	guard           *pathguard.PathGuard
	approval        *approval.Engine
	getApproval     func() *approval.Engine
	redactor        *secrets.SecretScrubber
}

// hostSessionRunner adapts a logical session managed by *host.Manager to the
// internal/agent.Runner interface so ACP reuses the exact same Host VM pool
// and soft-interrupt semantics as all other doro frontends.
type hostSessionRunner struct {
	mgr             *host.Manager
	key             host.SessionKey
	cwd             string
	debugRec        *debuglog.Recorder
	getWindowState  func() *hostcap.WindowState
	bindWSInContext bool
	guard           *pathguard.PathGuard
	approval        *approval.Engine
	getApproval     func() *approval.Engine
	redactor        *secrets.SecretScrubber

	mu              sync.Mutex
	activeCallID    string
	closed          bool
	callArtifacts   map[string]*turnCallArtifacts
	recentFailures  []string
	hasUnknownWrite bool
}

func newHostSessionRunner(mgr *host.Manager, key host.SessionKey, cwd string, debugRec *debuglog.Recorder) *hostSessionRunner {
	return newHostSessionRunnerWithOptions(mgr, key, cwd, debugRec, hostSessionRunnerOptions{})
}

func newHostSessionRunnerWithOptions(mgr *host.Manager, key host.SessionKey, cwd string, debugRec *debuglog.Recorder, opts hostSessionRunnerOptions) *hostSessionRunner {
	return &hostSessionRunner{
		mgr:             mgr,
		key:             key,
		cwd:             cwd,
		debugRec:        debugRec,
		getWindowState:  opts.getWindowState,
		bindWSInContext: opts.bindWSInContext,
		guard:           opts.guard,
		approval:        opts.approval,
		getApproval:     opts.getApproval,
		redactor:        opts.redactor,
		callArtifacts:   make(map[string]*turnCallArtifacts),
	}
}

func (r *hostSessionRunner) activeApproval() *approval.Engine {
	if r == nil {
		return nil
	}
	if r.getApproval != nil {
		if eng := r.getApproval(); eng != nil {
			return eng
		}
	}
	return r.approval
}

func (r *hostSessionRunner) windowState() *hostcap.WindowState {
	if r == nil || r.getWindowState == nil {
		return nil
	}
	return r.getWindowState()
}

func (r *hostSessionRunner) activeRedactor(ws *hostcap.WindowState) *secrets.SecretScrubber {
	if ws != nil && ws.Vault() != nil && ws.Vault().Scrubber() != nil {
		return ws.Vault().Scrubber()
	}
	return r.redactor
}

func (r *hostSessionRunner) storeCallArtifacts(callID string, art *turnCallArtifacts) {
	if r == nil || callID == "" || art == nil {
		return
	}
	r.mu.Lock()
	if r.callArtifacts == nil {
		r.callArtifacts = make(map[string]*turnCallArtifacts)
	}
	r.callArtifacts[callID] = art
	r.mu.Unlock()
}

func (r *hostSessionRunner) takeCallArtifacts(callID string) *turnCallArtifacts {
	if r == nil || callID == "" {
		return nil
	}
	r.mu.Lock()
	art := r.callArtifacts[callID]
	delete(r.callArtifacts, callID)
	r.mu.Unlock()
	return art
}

func (r *hostSessionRunner) clearCallArtifacts() {
	if r == nil {
		return
	}
	r.mu.Lock()
	clear(r.callArtifacts)
	r.mu.Unlock()
}

func (r *hostSessionRunner) recordReceiptState(sum *receipts.TurnSummary) {
	if r == nil || sum == nil {
		return
	}
	r.mu.Lock()
	if sum.HasUnknownWrite {
		r.hasUnknownWrite = true
	}
	for _, item := range sum.Items {
		if item.Status != receipts.StatusFailed && item.Status != receipts.StatusDenied {
			continue
		}
		brief := strings.TrimSpace(item.ErrorBrief)
		if brief == "" {
			brief = item.ErrorCategory
		}
		entry := strings.TrimSpace(fmt.Sprintf("%s %s: %s", item.Kind, item.Target, brief))
		if entry == "" {
			continue
		}
		r.recentFailures = append(r.recentFailures, entry)
		if len(r.recentFailures) > 5 {
			r.recentFailures = append([]string(nil), r.recentFailures[len(r.recentFailures)-5:]...)
		}
	}
	mgr := r.mgr
	key := r.key
	r.mu.Unlock()
	if sum.HasUnknownWrite && mgr != nil {
		mgr.MarkUnknownReceipt(key)
	}
}

// TaskStateProvider returns a live agent.TaskStateProvider for DevCompactor (#416)
// capturing this ACP session's active project context, current-task file edits,
// recent failed/denied receipts, and unknown-write status.
func (r *hostSessionRunner) TaskStateProvider(initialProjectCtx *projectctx.Context) agent.TaskStateProvider {
	return func() agent.TaskStateSnapshot {
		var snap agent.TaskStateSnapshot
		ws := r.windowState()
		pc := initialProjectCtx
		if pc != nil && ws != nil {
			if curCWD := strings.TrimSpace(ws.CWD()); curCWD != "" && filepath.Clean(curCWD) != filepath.Clean(pc.ActiveDir) {
				pc = pc.ForSubdir(curCWD)
			}
		}
		if pc != nil {
			snap.ProjectRoot = filepath.ToSlash(pc.ProjectRoot)
			snap.RuleDigest = formatACPProjectRuleDigest(pc)
		} else if r.cwd != "" {
			snap.ProjectRoot = filepath.ToSlash(r.cwd)
		}
		if ws != nil && ws.Tracker() != nil {
			for _, ch := range ws.Tracker().ListChanges() {
				tag := "M"
				switch ch.ChangeType {
				case "created":
					tag = "A"
				case "deleted":
					tag = "D"
				}
				snap.CompletedEdits = append(snap.CompletedEdits, fmt.Sprintf("%s %s (+%d/-%d)", tag, ch.Path, ch.Additions, ch.Deletions))
			}
		}
		r.mu.Lock()
		snap.RecentFailures = slices.Clone(r.recentFailures)
		snap.UnknownSideEffect = r.hasUnknownWrite
		r.mu.Unlock()
		return snap
	}
}

func formatACPProjectRuleDigest(pc *projectctx.Context) string {
	if pc == nil {
		return ""
	}
	var lines []string
	for _, src := range pc.Instructions {
		lines = append(lines, fmt.Sprintf("- [%s] %s (%d bytes)", src.Scope, src.Path, src.Bytes))
	}
	if len(pc.Tooling.Languages) > 0 {
		lines = append(lines, "- Languages: "+strings.Join(pc.Tooling.Languages, ", "))
	}
	if len(pc.Tooling.TestHints) > 0 {
		lines = append(lines, "- Tests: "+strings.Join(pc.Tooling.TestHints, "; "))
	}
	return strings.Join(lines, "\n")
}

// Optional tracker extensions added on #425 so ACP resolves canonical absolute
// paths, exact last-written hashes, and bounded redacted before/after file texts
// directly from filediff.Tracker without guessing from post-cd() CWD or slicing
// truncated unified diff hunks.
type trackerAbsPathResolver interface {
	AbsPathByID(id string) (string, bool)
}

type trackerLastWrittenHasher interface {
	LastWrittenHashByID(id string) (hash string, deleted bool, ok bool)
}

type trackerRedactedTextsProvider interface {
	RedactedTextsByID(id string, maxBytes int) (oldText, newText string, complete bool)
}

const maxACPDiffTextBytes = 256 * 1024

// resumeMetadata captures touched files, running background processes, and
// unknown-write status when an ACP session VM is archived (#416/#10).
func (r *hostSessionRunner) resumeMetadata() host.ResumeMetadata {
	var meta host.ResumeMetadata
	ws := r.windowState()
	wsRoot := r.cwd
	if r.guard != nil && strings.TrimSpace(r.guard.PrimaryRoot()) != "" {
		wsRoot = r.guard.PrimaryRoot()
	}
	if ws != nil && ws.Tracker() != nil {
		tracker := ws.Tracker()
		absResolver, _ := any(tracker).(trackerAbsPathResolver)
		hashResolver, _ := any(tracker).(trackerLastWrittenHasher)
		activeCWD := strings.TrimSpace(ws.CWD())
		for _, ch := range tracker.ListChanges() {
			var canonicalAbs string
			if absResolver != nil && ch.ID != "" {
				if p, ok := absResolver.AbsPathByID(ch.ID); ok && strings.TrimSpace(p) != "" {
					canonicalAbs = filepath.Clean(p)
				}
			}

			persistedPath := ch.Path
			if canonicalAbs != "" {
				persistedPath = acpPersistedArchivePath(canonicalAbs, ch.Path, r.guard)
			}

			lastHash := ""
			if hashResolver != nil && ch.ID != "" {
				if h, deleted, ok := hashResolver.LastWrittenHashByID(ch.ID); ok {
					if !deleted && ch.ChangeType != "deleted" {
						lastHash = h
					}
				}
			} else if ch.ChangeType != "deleted" && !ch.ExternalDrift {
				target := ch.Path
				if canonicalAbs != "" {
					target = canonicalAbs
				}
				if absPath, ok := r.resolveSafeHashPath(target, activeCWD, wsRoot); ok {
					if h, err := sha256RegularFileBounded(absPath, 64<<20); err == nil {
						lastHash = h
					}
				}
			}
			meta.TouchedFiles = append(meta.TouchedFiles, host.PersistedFileState{
				Path:            persistedPath,
				LastWrittenHash: lastHash,
				ChangeType:      ch.ChangeType,
			})
		}
	}
	if ws != nil && ws.BGProc() != nil {
		for _, info := range ws.BGProc().List() {
			if info.Status == bgproc.StateRunning {
				meta.HadRunningBGProcs++
			}
		}
	}
	r.mu.Lock()
	meta.HadUnknownReceipts = r.hasUnknownWrite
	r.mu.Unlock()
	return meta
}

func acpPersistedArchivePath(absPath, fallbackDisplay string, guard *pathguard.PathGuard) string {
	cleanAbs := filepath.Clean(absPath)
	if guard != nil {
		if root := strings.TrimSpace(guard.PrimaryRoot()); root != "" {
			if rel, err := filepath.Rel(root, cleanAbs); err == nil && rel != "" && rel != "." &&
				rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
				return filepath.ToSlash(rel)
			}
		}
	}
	if cleanAbs != "" {
		return filepath.ToSlash(cleanAbs)
	}
	return fallbackDisplay
}

func (r *hostSessionRunner) resolveSafeHashPath(displayPath, activeCWD, wsRoot string) (string, bool) {
	p := strings.TrimSpace(displayPath)
	if p == "" {
		return "", false
	}
	if r.guard != nil {
		base := wsRoot
		if base == "" {
			base = r.guard.PrimaryRoot()
		}
		absPath, dispPath, hops, err := r.guard.ResolvePathFrom(base, p, false)
		if err != nil && activeCWD != "" && filepath.Clean(activeCWD) != filepath.Clean(base) {
			absPath, dispPath, hops, err = r.guard.ResolvePathFrom(activeCWD, p, false)
		}
		if err != nil {
			return "", false
		}
		for _, hop := range hops {
			rel, relErr := filepath.Rel(hop, base)
			if relErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				return "", false
			}
		}
		if err := r.guard.CheckOperationWithHops(pathguard.PathOpRead, p, absPath, dispPath, hops); err != nil {
			return "", false
		}
		return absPath, true
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p), true
	}
	if wsRoot != "" {
		return filepath.Clean(filepath.Join(wsRoot, filepath.FromSlash(p))), true
	}
	return filepath.Clean(filepath.FromSlash(p)), true
}

func sha256RegularFileBounded(absPath string, maxBytes int64) (string, error) {
	lfi, err := os.Lstat(absPath)
	if err != nil || !lfi.Mode().IsRegular() || lfi.Size() > maxBytes {
		return "", errors.New("skip hash")
	}
	f, err := os.Open(absPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) || fi.Size() > maxBytes {
		return "", errors.New("skip hash")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if err != nil || n > maxBytes {
		return "", errors.New("skip hash")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func diffTrackKey(ch filediff.FileDiff) string {
	if ch.ID != "" {
		return ch.ID
	}
	return ch.Path
}

type preCallFileSnapshot struct {
	sig         string
	existed     bool
	text        string
	hasFullText bool
	binary      bool
}

func snapshotPreCallDiffs(ws *hostcap.WindowState) map[string]preCallFileSnapshot {
	if ws == nil || ws.Tracker() == nil {
		return nil
	}
	tracker := ws.Tracker()
	changes := tracker.ListChanges()
	if len(changes) == 0 {
		return nil
	}
	textProvider, _ := any(tracker).(trackerRedactedTextsProvider)
	out := make(map[string]preCallFileSnapshot, len(changes))
	for _, ch := range changes {
		snap := preCallFileSnapshot{
			sig:     ch.ChangeType + ":" + ch.NewVersion,
			existed: ch.ChangeType != "deleted",
			binary:  ch.Binary,
		}
		if !ch.Binary && ch.ID != "" && textProvider != nil {
			if _, curText, complete := textProvider.RedactedTextsByID(ch.ID, maxACPDiffTextBytes); complete {
				snap.text = curText
				snap.hasFullText = true
			}
		}
		out[diffTrackKey(ch)] = snap
	}
	return out
}

func collectTurnDiffs(ws *hostcap.WindowState, before map[string]preCallFileSnapshot, redactor *secrets.SecretScrubber) []turnDiffArtifact {
	if ws == nil || ws.Tracker() == nil {
		return nil
	}
	tracker := ws.Tracker()
	changes := tracker.ListChanges()
	if len(changes) == 0 {
		return nil
	}
	absResolver, _ := any(tracker).(trackerAbsPathResolver)
	textProvider, _ := any(tracker).(trackerRedactedTextsProvider)

	var out []turnDiffArtifact
	for _, ch := range changes {
		key := diffTrackKey(ch)
		sig := ch.ChangeType + ":" + ch.NewVersion
		prev, hadPrev := before[key]
		if hadPrev && prev.sig == sig {
			continue
		}
		art := turnDiffArtifact{diff: ch}
		if absResolver != nil && ch.ID != "" {
			if absPath, ok := absResolver.AbsPathByID(ch.ID); ok && strings.TrimSpace(absPath) != "" {
				art.absPath = filepath.Clean(absPath)
			}
		}

		var afterOldText, afterNewText string
		var afterHasFull bool
		if textProvider != nil && ch.ID != "" && !ch.Binary {
			afterOldText, afterNewText, afterHasFull = textProvider.RedactedTextsByID(ch.ID, maxACPDiffTextBytes)
		}

		if !hadPrev {
			// First mutation of this file in the current task: task baseline == call baseline.
			if afterHasFull {
				art.oldText = afterOldText
				art.newText = afterNewText
				art.hasFullText = true
			}
			out = append(out, art)
			continue
		}

		// Consecutive tool call editing an already-tracked file: derive per-call
		// changeType, before/after text, and line counts from the pre-call snapshot
		// instead of re-emitting cumulative task-start diffs.
		callChangeType := "modified"
		switch {
		case ch.ChangeType == "deleted":
			callChangeType = "deleted"
		case !prev.existed:
			callChangeType = "created"
		}
		art.diff.ChangeType = callChangeType

		if !ch.Binary && !prev.binary && prev.hasFullText && afterHasFull {
			preText := prev.text
			if !prev.existed {
				preText = ""
			}
			postText := afterNewText
			if callChangeType == "deleted" {
				postText = ""
			}
			perCallRes := filediff.ComputeUnifiedDiff(ch.Path, []byte(preText), []byte(postText), filediff.DiffOptions{
				Redactor: redactor,
			})
			art.diff.Additions = perCallRes.Additions
			art.diff.Deletions = perCallRes.Deletions
			art.diff.Binary = perCallRes.Binary
			art.diff.Truncated = perCallRes.Truncated
			art.diff.Unified = perCallRes.Unified
			if !perCallRes.Binary {
				art.oldText = preText
				art.newText = postText
				art.hasFullText = true
			}
		} else {
			// Cannot reconstruct exact per-call before/after texts reliably (e.g.,
			// oversized file, snapshot cap exceeded, binary, or external drift):
			// never emit cumulative task-start content as a per-call ToolDiffContent.
			art.hasFullText = false
			art.cumulativeFallback = true
		}
		out = append(out, art)
	}
	return out
}

func (r *hostSessionRunner) ActiveCallID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeCallID
}

func (r *hostSessionRunner) MarkClosed() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}

// Closed reports whether the logical session has been closed.
func (r *hostSessionRunner) Closed() bool {
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed || r.mgr == nil {
		return true
	}
	_, err := r.mgr.SessionControl(r.key).Status()
	return err != nil
}

// Execute submits JS code to the logical session in host.Manager under WakeTwoBeat
// with actor attribution ("doro"). The host can also close a window
// independently of a soft interruption.
func (r *hostSessionRunner) Execute(ctx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
	var start time.Time
	if debuglog.Enabled && r.debugRec != nil {
		start = time.Now()
	}

	r.mu.Lock()
	if r.closed || r.mgr == nil {
		r.mu.Unlock()
		return agent.ExecResult{
			Status:            agent.StatusCapabilityMissing,
			SessionClosed:     true,
			CapabilityMissing: true,
			Error: &agent.ToolError{
				Status:  agent.StatusCapabilityMissing,
				Code:    "no_session",
				Message: "no runtime window is attached",
			},
		}, agent.ErrCapabilityMissing
	}
	r.activeCallID = req.CallID
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		if r.activeCallID == req.CallID {
			r.activeCallID = ""
		}
		r.mu.Unlock()
	}()

	ws := r.windowState()
	redactor := r.activeRedactor(ws)
	beforeDiffs := snapshotPreCallDiffs(ws)

	execCtx := ctx
	var col *receipts.Collector
	if existing := receipts.FromContext(execCtx); existing == nil {
		execCtx, col = receipts.Start(execCtx, receipts.Options{Redactor: redactor})
	} else {
		col = existing
	}
	if eng := r.activeApproval(); eng != nil {
		execCtx = approval.WithEngine(execCtx, eng)
	}
	if ws != nil && r.bindWSInContext {
		execCtx = hostcap.WithWindowState(execCtx, ws)
	}

	subRes, err := r.mgr.Submit(execCtx, r.key, mode.Request{
		Code:    req.Code,
		Inputs:  req.Inputs,
		Timeout: req.Timeout,
		Actor:   "doro",
	}, host.SubmitOptions{
		WakePolicy:  host.WakeTwoBeat,
		Participant: "doro",
		CWD:         r.cwd,
	})

	// Under WakeTwoBeat, hitting an Archived session attaches a fresh VM without
	// executing submitted code so the model is explicitly warned that prior vars were lost.
	if subRes.Result.Status == host.StatusSessionArchived {
		notice := subRes.Notice
		if notice == "" {
			notice = "Session was archived while idle; attached a fresh VM (previous variables were lost). Re-submit code to execute in the new window."
		}
		out := agent.ExecResult{
			SessionID:      subRes.SessionID,
			VMGeneration:   subRes.VMGeneration,
			Status:         string(host.StatusSessionArchived),
			SessionRebuilt: true,
			Notice:         notice,
			Error: &agent.ToolError{
				Status:  string(host.StatusSessionArchived),
				Code:    string(host.StatusSessionArchived),
				Message: notice,
			},
		}
		if debuglog.Enabled && r.debugRec != nil {
			r.recordExec(start, req, out, errors.New(notice))
		}
		return out, nil
	}

	res := subRes.Result
	interrupted := ctx.Err() != nil ||
		res.Status == mode.StatusCanceled ||
		res.Status == mode.StatusInterrupted ||
		res.Status == mode.StatusTimeout
	var turnReceipts *receipts.TurnSummary
	if col != nil {
		sum := col.Finalize(interrupted)
		if sum.Total > 0 {
			turnReceipts = &sum
			r.recordReceiptState(turnReceipts)
		}
	}

	// Capture files mutated during THIS call for ACP ToolDiffContent + ToolCallLocation.
	wsAfter := r.windowState()
	if wsAfter == nil {
		wsAfter = ws
	}
	redactorAfter := r.activeRedactor(wsAfter)
	if turnDiffs := collectTurnDiffs(wsAfter, beforeDiffs, redactorAfter); len(turnDiffs) > 0 && req.CallID != "" {
		wsRoot := r.cwd
		if r.guard != nil && strings.TrimSpace(r.guard.PrimaryRoot()) != "" {
			wsRoot = r.guard.PrimaryRoot()
		}
		activeCWD := wsRoot
		if wsAfter != nil && strings.TrimSpace(wsAfter.CWD()) != "" {
			activeCWD = wsAfter.CWD()
		}
		r.storeCallArtifacts(req.CallID, &turnCallArtifacts{
			diffs:     turnDiffs,
			wsRoot:    wsRoot,
			activeCWD: activeCWD,
			guard:     r.guard,
			redactor:  redactorAfter,
		})
	}
	// The manager knows whether the VM was replaced after this turn. Avoid
	// copying the entire history before every call just to infer that change.
	postTurnRebuilt := subRes.ResetAfterTurn
	sessArchived := subRes.State == host.StateArchived
	sessRebuilt := subRes.WokeFromArchive || postTurnRebuilt
	sessClosed := res.SessionClosed || subRes.State == host.StateClosed ||
		errors.Is(err, host.ErrSessionClosed) || errors.Is(err, host.ErrHostClosed)
	vmGen := subRes.VMGeneration
	if vmGen == 0 && !sessClosed && !sessArchived {
		if status, statusErr := r.mgr.SessionControl(r.key).Status(); statusErr == nil && status.State == host.StateHot {
			vmGen = status.VMGeneration
		}
	}
	turnIndex := res.TurnSeq
	if sessRebuilt || sessClosed || sessArchived {
		turnIndex = 0
	}
	out := agent.ExecResult{
		SessionID:               subRes.SessionID,
		Index:                   turnIndex,
		VMGeneration:            vmGen,
		Status:                  string(res.Status),
		HasResult:               res.HasResult,
		Value:                   res.Value,
		Preview:                 res.Preview,
		Truncated:               res.Truncated,
		IsNull:                  res.IsNull,
		IsUndefined:             res.IsUndefined,
		Logs:                    res.Logs,
		LogsTruncated:           res.LogsTruncated,
		LogsDropped:             res.LogsDropped,
		BackgroundLogs:          res.BackgroundLogs,
		BackgroundLogsTruncated: res.BackgroundLogsTruncated,
		BackgroundLogsDropped:   res.BackgroundLogsDropped,
		BackgroundWarnings:      agent.BackgroundWarningsFrom(res),
		StatePartial:            res.StatePartial,
		SessionClosed:           sessClosed,
		SessionRebuilt:          sessRebuilt,
		Receipts:                turnReceipts,
	}
	switch {
	case postTurnRebuilt:
		out.Notice = "Session VM was rebuilt after this turn; previous variables were cleared."
	case sessArchived:
		out.Notice = "Session was archived after this turn; previous variables were cleared (submit again to wake a fresh VM)."
	}
	if out.SessionID == "" {
		out.SessionID = res.SessionID
	}

	if res.Error != nil {
		out.Error = &agent.ToolError{
			Status:   string(res.Error.Status),
			Message:  res.Error.Message,
			Filename: res.Error.Filename,
			Line:     res.Error.Line,
			Column:   res.Error.Column,
			Stack:    res.Error.Stack,
		}
	}

	// SessionClosed also describes a later host close. Only the original
	// runtime error can attribute the closure to interrupt escalation.
	graceExpired := sessClosed && res.Error != nil && res.Error.SessionClosed
	switch res.Status {
	case mode.StatusInterrupted, mode.StatusCanceled:
		if graceExpired {
			out.Notice = "Execution did not stop within the grace period. The JS window was destroyed and previous variables were lost."
		} else if sessClosed {
			out.Notice = "Execution was interrupted. The JS window is closed."
		} else if res.StatePartial {
			out.Notice = "Execution interrupted mid-turn; the JS window and variables were preserved, though partial state may have changed."
		} else {
			out.Notice = "Execution interrupted before starting; the JS window and variables were preserved."
		}
	case mode.StatusTimeout:
		if graceExpired {
			out.Notice = "Execution timed out and did not stop within the grace period. The JS window was destroyed and previous variables were lost."
		} else if sessClosed {
			out.Notice = "Execution timed out. The JS window is closed."
		} else if res.StatePartial {
			out.Notice = "Execution timed out mid-turn; the JS window and variables were preserved, though partial state may have changed."
		} else {
			out.Notice = "Execution timed out before starting; the JS window and variables were preserved."
		}
	case mode.StatusClosed:
		if ctx.Err() != nil {
			out.Status = string(mode.StatusCanceled)
			out.StatePartial = true
			out.Notice = "Execution hard-interrupted; the JS window was destroyed and previous variables were lost."
			if out.Error != nil {
				out.Error.Status = string(mode.StatusCanceled)
				out.Error.Message = "execution hard-interrupted; window destroyed"
			}
		}
	}
	if out.Notice == "" && subRes.Notice != "" {
		out.Notice = subRes.Notice
	}

	if out.Status == "" {
		if err != nil {
			out.Status = string(mode.StatusRuntimeError)
		} else {
			out.Status = agent.StatusCompleted
		}
	}
	if err != nil && out.Error == nil {
		out.Error = &agent.ToolError{
			Status:  out.Status,
			Message: err.Error(),
		}
	}

	out.ApplySourceWarnings(res)
	if debuglog.Enabled && r.debugRec != nil {
		r.recordExec(start, req, out, err)
	}

	return out, err
}

func (r *hostSessionRunner) recordExec(start time.Time, req agent.ExecRequest, out agent.ExecResult, execErr error) {
	ev := debuglog.Execution{
		SessionID:               out.SessionID,
		SessionRebuilt:          out.SessionRebuilt,
		SessionClosed:           out.SessionClosed,
		CallID:                  req.CallID,
		Interrupted:             out.Status == string(mode.StatusCanceled) || out.Status == string(mode.StatusInterrupted),
		Code:                    req.Code,
		Inputs:                  req.Inputs,
		Duration:                time.Since(start),
		Status:                  out.Status,
		IsError:                 execErr != nil,
		HasResult:               out.HasResult,
		Result:                  out.Value,
		IsNull:                  out.IsNull,
		IsUndefined:             out.IsUndefined,
		Preview:                 out.Preview,
		Truncated:               out.Truncated,
		LogsCount:               len(out.Logs),
		LogsTruncated:           out.LogsTruncated,
		LogsDropped:             out.LogsDropped,
		BackgroundLogsCount:     len(out.BackgroundLogs),
		BackgroundLogsTruncated: out.BackgroundLogsTruncated,
		BackgroundLogsDropped:   out.BackgroundLogsDropped,
		Notice:                  out.Notice,
	}
	if out.Error != nil {
		ev.ErrorStatus = out.Error.Status
		ev.ErrorMessage = out.Error.Message
		ev.ErrorFilename = out.Error.Filename
		ev.ErrorLine = out.Error.Line
		ev.ErrorColumn = out.Error.Column
	} else if execErr != nil {
		ev.ErrorMessage = execErr.Error()
	}
	r.debugRec.Record(ev)
}
