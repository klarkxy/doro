package window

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
	"unicode"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

const askSentinelSecretHandle = "__doro_ask_secret_handle__"

func (w *Window) initProjectContext() {
	if w.cfg.ProjectContext != nil {
		w.projMu.Lock()
		w.projectCtx = w.cfg.ProjectContext
		w.projectDir = w.cfg.ProjectContext.ActiveDir
		w.projMu.Unlock()
		return
	}
	activeDir := strings.TrimSpace(w.cfg.WorkDir)
	workDirs := slices.Clone(w.cfg.WorkDirs)
	if len(workDirs) == 0 && activeDir != "" {
		workDirs = []string{activeDir}
	}
	if activeDir == "" && len(workDirs) > 0 {
		activeDir = workDirs[0]
	}
	if activeDir == "" {
		return
	}
	pc := projectctx.Resolve(projectctx.ResolveOptions{
		ActiveDir:      activeDir,
		WorkDirs:       workDirs,
		ConfineWorkDir: w.cfg.ConfineWorkDir,
		Guard:          w.activePathGuard(),
	})
	w.projMu.Lock()
	w.projectCtx = pc
	w.projectDir = activeDir
	w.projMu.Unlock()
}

// ProjectContext returns the active project root, cascading AGENTS.md rules,
// and static tooling snapshot for this Window (nil when no workspace dir is set).
func (w *Window) ProjectContext() *projectctx.Context {
	if w == nil {
		return nil
	}
	w.projMu.RLock()
	pc := w.projectCtx
	w.projMu.RUnlock()
	return pc
}

// RefreshProjectContext resolves project context for activeDir (e.g. after
// workspace.cd or switching directories). Moving into a different project root
// never carries over rules from the previous project.
func (w *Window) RefreshProjectContext(activeDir string) *projectctx.Context {
	if w == nil {
		return nil
	}
	target := strings.TrimSpace(activeDir)
	if target == "" {
		return w.ProjectContext()
	}
	w.projMu.RLock()
	cur := w.projectCtx
	curDir := w.projectDir
	w.projMu.RUnlock()
	if cur != nil && sameDirPath(curDir, target) {
		return cur
	}
	var next *projectctx.Context
	if cur != nil {
		next = cur.ForSubdir(target)
	} else {
		workDirs := slices.Clone(w.cfg.WorkDirs)
		if len(workDirs) == 0 && w.cfg.WorkDir != "" {
			workDirs = []string{w.cfg.WorkDir}
		}
		next = projectctx.Resolve(projectctx.ResolveOptions{
			ActiveDir:      target,
			WorkDirs:       workDirs,
			ConfineWorkDir: w.cfg.ConfineWorkDir,
			Guard:          w.activePathGuard(),
		})
	}
	w.projMu.Lock()
	w.projectCtx = next
	w.projectDir = target
	w.projMu.Unlock()
	return next
}

func sameDirPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return filepath.ToSlash(filepath.Clean(a)) == filepath.ToSlash(filepath.Clean(b))
}

func (w *Window) activeWindowState(ctx context.Context) *hostcap.WindowState {
	if ws := hostcap.WindowStateFromContext(ctx); ws != nil {
		return ws
	}
	if w.cfg.HostBridge != nil {
		if ws := w.cfg.HostBridge.ActiveWindowState(); ws != nil {
			return ws
		}
	}
	if w.cfg.WindowState != nil {
		return w.cfg.WindowState
	}
	if w.cfg.ModeOptions.Modules != nil {
		if ws := hostcap.WindowStateForRegistry(w.cfg.ModeOptions.Modules); ws != nil {
			return ws
		}
	}
	return nil
}

func (w *Window) activeVault(ctx context.Context) *secrets.Vault {
	if ws := w.activeWindowState(ctx); ws != nil && ws.Vault() != nil {
		return ws.Vault()
	}
	w.vaultMu.Lock()
	defer w.vaultMu.Unlock()
	if w.fallbackVault == nil {
		w.fallbackVault = secrets.NewVault(nil)
	}
	return w.fallbackVault
}

func (w *Window) activeTracker(ctx context.Context) *filediff.Tracker {
	if ws := w.activeWindowState(ctx); ws != nil && ws.Tracker() != nil {
		return ws.Tracker()
	}
	return nil
}

func (w *Window) activeBGProc(ctx context.Context) *bgproc.Manager {
	if ws := w.activeWindowState(ctx); ws != nil && ws.BGProc() != nil {
		return ws.BGProc()
	}
	return nil
}

func (w *Window) activeApproval(ctx context.Context) *approval.Engine {
	if eng := approval.FromContext(ctx); eng != nil {
		return eng
	}
	if ws := w.activeWindowState(ctx); ws != nil {
		if eng := ws.ApprovalEngine(); eng != nil {
			return eng
		}
	}
	return w.cfg.Approval
}

func (w *Window) activePathGuard() *pathguard.PathGuard {
	if w.cfg.PathGuard != nil {
		return w.cfg.PathGuard
	}
	w.guardMu.Lock()
	defer w.guardMu.Unlock()
	if w.lazyGuard != nil {
		return w.lazyGuard
	}
	workDirs := slices.Clone(w.cfg.WorkDirs)
	if len(workDirs) == 0 && strings.TrimSpace(w.cfg.WorkDir) != "" {
		workDirs = []string{w.cfg.WorkDir}
	}
	if len(workDirs) == 0 {
		return nil
	}
	g, err := pathguard.NewPathGuard(workDirs, w.cfg.ConfineWorkDir, pathguard.PathGuardConfig{})
	if err != nil {
		return nil
	}
	w.lazyGuard = g
	return g
}

func (w *Window) canUndo() bool {
	return slices.Contains(w.cfg.HostCaps, "fs")
}

func (w *Window) redactFunc() func(string) string {
	if w.cfg.ModeOptions.Redact != nil {
		return w.cfg.ModeOptions.Redact
	}
	return nil
}

func (w *Window) markUnknownReceipt(hasUnknown bool) {
	if !hasUnknown {
		return
	}
	w.unknownReceiptMu.Lock()
	w.hadUnknownReceipt = true
	w.unknownReceiptMu.Unlock()
}

func (w *Window) hasUnknownReceipt() bool {
	w.unknownReceiptMu.RLock()
	v := w.hadUnknownReceipt
	w.unknownReceiptMu.RUnlock()
	return v
}

// withTurnActionApproval attaches an event-emitting wrapper around the active
// approval.Engine when emit != nil so TUI and Desktop GUI receive structured
// EventActionApprovalRequest and EventActionApprovalReply events on every
// dispatch-time confirmation prompt (#411).
func (w *Window) withTurnActionApproval(ctx context.Context, actor string, floorDepth int, emit func(console.WindowEvent) error) context.Context {
	eng := w.activeApproval(ctx)
	if eng == nil || eng.Mode == approval.ModeYOLO || eng.Decider == nil || emit == nil {
		return ctx
	}
	wrapped := &approval.Engine{
		Mode:     eng.Mode,
		Redactor: eng.Redactor,
		Decider: approval.DeciderFunc(func(dCtx context.Context, act approval.Action) (approval.Reply, error) {
			_ = emit(console.WindowEvent{
				Type:       console.EventActionApprovalRequest,
				Actor:      actor,
				FloorDepth: floorDepth,
				ActionApprovalRequest: &console.ActionApprovalRequestEvent{
					Action: act,
				},
			})
			reply, err := eng.Decider.DecideAction(dCtx, act)
			_ = emit(console.WindowEvent{
				Type:       console.EventActionApprovalReply,
				Actor:      actor,
				FloorDepth: floorDepth,
				ActionApprovalReply: &console.ActionApprovalReplyEvent{
					RequestID: act.RequestID,
					Decision:  reply.Decision,
					Reason:    reply.Reason,
				},
			})
			return reply, err
		}),
	}
	return approval.WithEngine(ctx, wrapped)
}

// snapshotDiffVersions captures current tracked diff new_version tokens before
// a turn runs so post-turn WindowEvent.FileDiffs contains only files changed
// during this turn.
func (w *Window) snapshotDiffVersions(ctx context.Context) map[string]string {
	tr := w.activeTracker(ctx)
	if tr == nil {
		return nil
	}
	changes := tr.ListChanges()
	if len(changes) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(changes))
	for _, ch := range changes {
		out[ch.Path] = ch.ChangeType + ":" + ch.NewVersion
	}
	return out
}

func (w *Window) collectTurnDiffs(ctx context.Context, before map[string]string) []filediff.FileDiff {
	tr := w.activeTracker(ctx)
	if tr == nil {
		return nil
	}
	changes := tr.ListChanges()
	if len(changes) == 0 {
		return nil
	}
	var out []filediff.FileDiff
	for _, ch := range changes {
		sig := ch.ChangeType + ":" + ch.NewVersion
		if before != nil && before[ch.Path] == sig {
			continue
		}
		out = append(out, ch)
	}
	return out
}

// TaskStateProvider returns a live agent.TaskStateProvider wired to this
// Window's active projectctx, filediff.Tracker, recent failing receipts, and
// unknown-write indicator for DevCompactor (#416).
func (w *Window) TaskStateProvider() agent.TaskStateProvider {
	return func() agent.TaskStateSnapshot {
		var snap agent.TaskStateSnapshot
		if pc := w.ProjectContext(); pc != nil {
			snap.ProjectRoot = filepath.ToSlash(pc.ProjectRoot)
			snap.RuleDigest = formatProjectRuleDigest(pc)
		} else if wd := w.WorkDir(); wd != "" {
			snap.ProjectRoot = filepath.ToSlash(wd)
		}
		if tr := w.activeTracker(context.Background()); tr != nil {
			for _, ch := range tr.ListChanges() {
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
		recent := w.record.History(12)
		for i := len(recent) - 1; i >= 0 && len(snap.RecentFailures) < 5; i-- {
			t := recent[i]
			if t.Receipts != nil {
				if t.Receipts.HasUnknownWrite {
					snap.UnknownSideEffect = true
				}
				for _, item := range t.Receipts.Items {
					if item.Status == receipts.StatusFailed || item.Status == receipts.StatusDenied {
						brief := strings.TrimSpace(item.ErrorBrief)
						if brief == "" {
							brief = item.ErrorCategory
						}
						entry := fmt.Sprintf("%s %s: %s", item.Kind, item.Target, brief)
						snap.RecentFailures = append(snap.RecentFailures, strings.TrimSpace(entry))
						if len(snap.RecentFailures) >= 5 {
							break
						}
					}
				}
			}
		}
		if w.hasUnknownReceipt() {
			snap.UnknownSideEffect = true
		}
		return snap
	}
}

func formatProjectRuleDigest(pc *projectctx.Context) string {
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

// resumeMetadata captures active TouchedFiles, running background process count,
// and unknown-receipt state when a HostBridge VM transitions to StateArchived.
func (w *Window) resumeMetadata(ctx context.Context) host.ResumeMetadata {
	var meta host.ResumeMetadata
	guard := w.activePathGuard()
	if tr := w.activeTracker(ctx); tr != nil {
		changes := tr.ListChanges()
		if len(changes) > 0 {
			meta.TouchedFiles = make([]host.PersistedFileState, 0, len(changes))
			baseDir := w.WorkDir()
			if guard != nil && guard.PrimaryRoot() != "" {
				baseDir = guard.PrimaryRoot()
			}
			for _, ch := range changes {
				lastHash := ""
				if ch.ChangeType != "deleted" && !ch.ExternalDrift {
					if absPath, ok := resolveHashTargetForResume(guard, baseDir, ch.Path); ok {
						if h, err := sha256RegularFileHex(absPath, 64*1024*1024); err == nil {
							lastHash = h
						}
					}
				}
				meta.TouchedFiles = append(meta.TouchedFiles, host.PersistedFileState{
					Path:            ch.Path,
					LastWrittenHash: lastHash,
					ChangeType:      ch.ChangeType,
				})
			}
		}
	}
	if mgr := w.activeBGProc(ctx); mgr != nil {
		for _, info := range mgr.List() {
			if info.Status == bgproc.StateRunning {
				meta.HadRunningBGProcs++
			}
		}
	}
	meta.HadUnknownReceipts = w.hasUnknownReceipt()
	return meta
}

func resolveHashTargetForResume(guard *pathguard.PathGuard, baseDir, rawPath string) (string, bool) {
	if guard != nil {
		absPath, dispPath, hops, err := guard.ResolvePathFrom(baseDir, rawPath, false)
		if err != nil {
			return "", false
		}
		for _, hop := range hops {
			if !isStrictAncestorOf(hop, baseDir) {
				return "", false
			}
		}
		if err := guard.CheckOperationWithHops(pathguard.PathOpRead, rawPath, absPath, dispPath, hops); err != nil {
			return "", false
		}
		return absPath, true
	}
	absPath := rawPath
	if !filepath.IsAbs(absPath) && baseDir != "" {
		absPath = filepath.Join(baseDir, filepath.FromSlash(absPath))
	}
	return absPath, absPath != ""
}

func isStrictAncestorOf(ancestor, target string) bool {
	if ancestor == "" || target == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(ancestor), filepath.Clean(target))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func sha256RegularFileHex(absPath string, maxBytes int64) (string, error) {
	lfi, err := os.Lstat(absPath)
	if err != nil || lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !lfi.Mode().IsRegular() || lfi.Size() > maxBytes {
		return "", fmt.Errorf("skip hash")
	}
	f, err := os.Open(absPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	ffi, err := f.Stat()
	if err != nil || !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) || ffi.Size() > maxBytes {
		return "", fmt.Errorf("skip hash: file changed")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if err != nil || n > maxBytes {
		return "", fmt.Errorf("skip hash")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func newSessionUndoFunc(handler mode.HostFuncHandler) *mode.HostFunc {
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name: "session.undo", CaptureContext: pathguard.CaptureCWD,
		Description: "await session.undo(path?) -> UndoResult | { undone, conflicts }",
		Detail:      "Revert current-task edits for one file (or all tracked files when omitted) with conflict checking. Never overwrites files modified externally after doro's edit.\nExample: await session.undo(\"src/app.ts\")",
	}, handler)
}

func (w *Window) sessionUndoJS(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !w.canUndo() {
		return nil, ErrSaveNotPermitted
	}
	tracker := w.activeTracker(ctx)
	if tracker == nil {
		return nil, filediff.ErrUndoNotTracked
	}
	guard := w.activePathGuard()

	var rawPath string
	if len(args) >= 1 && args[0] != nil {
		s, ok := args[0].(string)
		if !ok {
			return nil, fmt.Errorf("%w: session.undo(path?) expects a string path", mode.ErrInvalidArgument)
		}
		rawPath = strings.TrimSpace(s)
	}

	if rawPath != "" {
		absPath := rawPath
		displayPath := rawPath
		outOfWS := false
		if guard != nil {
			var hops []string
			var err error
			absPath, displayPath, hops, err = guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
			if err != nil {
				if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, rawPath); rh != nil {
					rh.MarkDenied("path_guard", err.Error())
				}
				return nil, err
			}
			if err := guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, absPath, displayPath, hops); err != nil {
				if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, displayPath); rh != nil {
					rh.MarkDenied("path_guard", err.Error())
				}
				return nil, err
			}
			_, inWS := guard.MatchRoot(absPath)
			outOfWS = !inWS
		}

		rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, displayPath)
		if eng := w.activeApproval(ctx); eng != nil {
			if err := eng.Check(ctx, approval.Action{
				Kind:           approval.ActionFSWrite,
				Mutating:       true,
				OutOfWorkspace: outOfWS,
				Target:         displayPath,
				Detail:         "session.undo",
			}, rh); err != nil {
				return nil, err
			}
		}

		rh.MarkStarted(nil)
		res, err := tracker.Undo(ctx, absPath)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				rh.MarkFailed("undo_error", err.Error(), nil)
			}
			return nil, err
		}
		rh.MarkCompleted(&receipts.DiffStat{
			ChangeType: res.Action,
			Version:    res.NewVersion,
		}, nil)
		return map[string]any{
			"path":        res.Path,
			"action":      res.Action,
			"new_version": res.NewVersion,
		}, nil
	}

	// Undo all tracked changes in reverse order, reporting conflicts without overwriting external edits.
	changes := tracker.ListChanges()
	if len(changes) == 0 {
		return map[string]any{
			"undone":    []any{},
			"conflicts": []any{},
		}, nil
	}

	allOutOfWS := false
	if guard != nil {
		for _, ch := range changes {
			resolved, _, _, err := guard.ResolvePathFrom(guard.PrimaryRoot(), ch.Path, false)
			if err != nil {
				allOutOfWS = true
				break
			}
			if _, inWS := guard.MatchRoot(resolved); !inWS {
				allOutOfWS = true
				break
			}
		}
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, "session.undo(all)")
	if eng := w.activeApproval(ctx); eng != nil {
		if err := eng.Check(ctx, approval.Action{
			Kind:           approval.ActionFSWrite,
			Mutating:       true,
			OutOfWorkspace: allOutOfWS,
			Target:         "session.undo",
			Detail:         fmt.Sprintf("files=%d", len(changes)),
		}, rh); err != nil {
			return nil, err
		}
	}

	rh.MarkStarted(nil)
	undone := make([]any, 0, len(changes))
	conflicts := make([]any, 0)
	for i := len(changes) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		ch := changes[i]
		targetAbs := ch.Path
		if guard != nil {
			resolved, disp, hops, err := guard.ResolvePathFrom(guard.PrimaryRoot(), ch.Path, false)
			if err != nil {
				conflicts = append(conflicts, map[string]any{
					"path":  ch.Path,
					"error": err.Error(),
				})
				continue
			}
			if err := guard.CheckOperationWithHops(pathguard.PathOpWrite, ch.Path, resolved, disp, hops); err != nil {
				conflicts = append(conflicts, map[string]any{
					"path":  ch.Path,
					"error": err.Error(),
				})
				continue
			}
			targetAbs = resolved
		}
		res, err := tracker.Undo(ctx, targetAbs)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			conflicts = append(conflicts, map[string]any{
				"path":  ch.Path,
				"error": err.Error(),
			})
			continue
		}
		undone = append(undone, map[string]any{
			"path":        res.Path,
			"action":      res.Action,
			"new_version": res.NewVersion,
		})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(conflicts) > 0 && len(undone) == 0 {
		rh.MarkFailed("conflict", fmt.Sprintf("%d undo conflict(s)", len(conflicts)), nil)
	} else {
		rh.MarkCompleted(nil, nil)
	}
	return map[string]any{
		"undone":    undone,
		"conflicts": conflicts,
	}, nil
}

func sanitizeSecretLabel(question string) string {
	s := strings.TrimSpace(question)
	if s == "" {
		return "user_secret"
	}
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= 32 {
			break
		}
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-':
			b.WriteRune(r)
		case unicode.IsSpace(r):
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "_") {
				b.WriteByte('_')
			}
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "" {
		return "user_secret"
	}
	return out
}

func cloneTurnSummary(in *receipts.TurnSummary) *receipts.TurnSummary {
	if in == nil {
		return nil
	}
	cp := *in
	if in.MutatedPaths != nil {
		cp.MutatedPaths = slices.Clone(in.MutatedPaths)
	}
	if in.UnknownPaths != nil {
		cp.UnknownPaths = slices.Clone(in.UnknownPaths)
	}
	if in.Items != nil {
		cp.Items = make([]receipts.Receipt, len(in.Items))
		for i, item := range in.Items {
			rec := item
			if item.Diff != nil {
				d := *item.Diff
				rec.Diff = &d
			}
			if item.Command != nil {
				c := *item.Command
				if item.Command.ExitCode != nil {
					ec := *item.Command.ExitCode
					c.ExitCode = &ec
				}
				rec.Command = &c
			}
			cp.Items[i] = rec
		}
	}
	return &cp
}

func (w *Window) startTurnReceipts(ctx context.Context) (context.Context, *receipts.Collector, bool) {
	if existing := receipts.FromContext(ctx); existing != nil {
		return ctx, existing, false
	}
	var scrubber *secrets.SecretScrubber
	if ws := w.activeWindowState(ctx); ws != nil && ws.Vault() != nil {
		scrubber = ws.Vault().Scrubber()
	}
	rCtx, col := receipts.Start(ctx, receipts.Options{Redactor: scrubber})
	return rCtx, col, true
}
