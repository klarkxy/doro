package window

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

const (
	askSentinelSecretHandle = "__doro_ask_secret_handle__"
	defaultSystemPrefix     = "You have one tool: `run_code"
)

// RenderProjectContextPromptSection renders pc into a bounded system-prompt
// section when discovery produced any project root, instruction, tooling hint,
// omission note, or diagnostic (such as unreadable/out-of-bounds AGENTS.md).
// When execEnabled is true, it avoids the phrase "read-only" so the prompt
// never contradicts the fs+exec boundary.
func RenderProjectContextPromptSection(pc *projectctx.Context, execEnabled bool) string {
	if pc == nil {
		return ""
	}
	hasDiscovery := pc.IsGitRepo ||
		len(pc.Instructions) > 0 ||
		len(pc.Tooling.Languages) > 0 ||
		len(pc.Tooling.BuildHints) > 0 ||
		len(pc.Tooling.TestHints) > 0 ||
		len(pc.Tooling.EntryPoints) > 0 ||
		len(pc.Diagnostics) > 0 ||
		len(pc.Omitted) > 0
	if !hasDiscovery {
		return ""
	}
	sec := strings.TrimSpace(pc.PromptSection())
	if sec == "" {
		return ""
	}
	if execEnabled {
		sec = strings.Replace(sec, "Project context (read-only discovery; no scripts executed):", "Project context (static discovery; no scripts executed):", 1)
	}
	return sec
}

func (w *Window) boundaryMetadata() (hostcap.BoundaryMetadata, bool) {
	if w == nil {
		return hostcap.BoundaryMetadata{}, false
	}
	if w.cfg.HostBridge != nil {
		if meta, ok := w.cfg.HostBridge.BoundaryMetadata(); ok {
			return meta, true
		}
	}
	if w.cfg.ModeOptions.Modules != nil {
		if meta, ok := hostcap.BoundaryMetadataForRegistry(w.cfg.ModeOptions.Modules); ok {
			return meta, true
		}
	}
	return hostcap.BoundaryMetadata{}, false
}

func (w *Window) hasFSCapability() bool {
	if w == nil {
		return false
	}
	if slices.Contains(w.cfg.HostCaps, "fs") || slices.Contains(w.cfg.HostCaps, "fs:read") {
		return true
	}
	if meta, ok := w.boundaryMetadata(); ok && meta.Caps.HasFS() {
		return true
	}
	return false
}

func (w *Window) hasExecCapability() bool {
	if w == nil {
		return false
	}
	if slices.Contains(w.cfg.HostCaps, "exec") {
		return true
	}
	if meta, ok := w.boundaryMetadata(); ok && meta.Caps.Exec {
		return true
	}
	return false
}

func (w *Window) effectiveProjectBoundary() (workDirs []string, confine bool, guardCfg pathguard.PathGuardConfig) {
	if meta, ok := w.boundaryMetadata(); ok {
		workDirs = slices.Clone(meta.WorkDirs)
		confine = meta.ConfineWorkDir
		guardCfg = meta.Guardrails
	}
	if len(workDirs) == 0 {
		workDirs = slices.Clone(w.cfg.WorkDirs)
	}
	if len(workDirs) == 0 && strings.TrimSpace(w.cfg.WorkDir) != "" {
		workDirs = []string{strings.TrimSpace(w.cfg.WorkDir)}
	}
	if w.cfg.ConfineWorkDir {
		confine = true
	}
	return workDirs, confine, guardCfg
}

func (w *Window) recordVisitedCWD(dir string) {
	if w == nil || strings.TrimSpace(dir) == "" {
		return
	}
	clean := filepath.Clean(strings.TrimSpace(dir))
	w.projMu.Lock()
	if !slices.Contains(w.visitedCWDs, clean) && len(w.visitedCWDs) < 64 {
		w.visitedCWDs = append(w.visitedCWDs, clean)
	}
	w.projMu.Unlock()
}

func (w *Window) snapshotVisitedCWDs() []string {
	if w == nil {
		return nil
	}
	w.projMu.RLock()
	out := slices.Clone(w.visitedCWDs)
	w.projMu.RUnlock()
	return out
}

func (w *Window) liveActiveDir(ctx context.Context) string {
	if ws := w.activeWindowState(ctx); ws != nil {
		if dir := strings.TrimSpace(ws.EffectiveCWD(ctx)); dir != "" {
			return dir
		}
	}
	if dir := strings.TrimSpace(pathguard.CWDFromContext(pathguard.CaptureCWD(ctx))); dir != "" {
		return dir
	}
	return strings.TrimSpace(w.WorkDir())
}

func (w *Window) initProjectContext() {
	if w.cfg.ProjectContext != nil {
		w.projMu.Lock()
		w.projectCtx = w.cfg.ProjectContext
		w.projectDir = w.cfg.ProjectContext.ActiveDir
		w.projMu.Unlock()
		w.recordVisitedCWD(w.cfg.ProjectContext.ActiveDir)
		return
	}
	if !w.hasFSCapability() {
		return
	}
	workDirs, confine, guardCfg := w.effectiveProjectBoundary()
	activeDir := strings.TrimSpace(w.cfg.WorkDir)
	if activeDir == "" && len(workDirs) > 0 {
		activeDir = workDirs[0]
	}
	if activeDir == "" {
		return
	}
	w.recordVisitedCWD(activeDir)
	pc := projectctx.Resolve(projectctx.ResolveOptions{
		ActiveDir:      activeDir,
		WorkDirs:       workDirs,
		UserConfigDir:  guardCfg.UserConfigDir,
		HomeDir:        guardCfg.HomeDir,
		ConfineWorkDir: confine,
		Guard:          w.activePathGuard(),
	})
	w.projMu.Lock()
	w.projectCtx = pc
	w.projectDir = activeDir
	w.projMu.Unlock()
}

// ProjectContext returns the active project root, cascading AGENTS.md rules,
// and static tooling snapshot for this Window (nil when no workspace dir is set
// or when filesystem capability is not granted).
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
// never carries over rules from the previous project. Without filesystem
// capability, returns nil without probing disk.
func (w *Window) RefreshProjectContext(activeDir string) *projectctx.Context {
	if w == nil {
		return nil
	}
	target := strings.TrimSpace(activeDir)
	if target != "" {
		w.recordVisitedCWD(target)
	}
	if !w.hasFSCapability() && w.cfg.ProjectContext == nil {
		return nil
	}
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
		workDirs, confine, guardCfg := w.effectiveProjectBoundary()
		next = projectctx.Resolve(projectctx.ResolveOptions{
			ActiveDir:      target,
			WorkDirs:       workDirs,
			UserConfigDir:  guardCfg.UserConfigDir,
			HomeDir:        guardCfg.HomeDir,
			ConfineWorkDir: confine,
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

type baseApprovalKey struct{}

func (w *Window) activeApproval(ctx context.Context) *approval.Engine {
	if ctx != nil {
		if base, ok := ctx.Value(baseApprovalKey{}).(*approval.Engine); ok && base != nil {
			return base
		}
	}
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

func (w *Window) turnApproval(ctx context.Context) *approval.Engine {
	if eng := approval.FromContext(ctx); eng != nil {
		return eng
	}
	return w.activeApproval(ctx)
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
	workDirs, confine, guardCfg := w.effectiveProjectBoundary()
	if len(workDirs) == 0 {
		return nil
	}
	g, err := pathguard.NewPathGuard(workDirs, confine, guardCfg)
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

// withTurnActionApproval ensures the active approval.Engine (including
// window.Config.Approval for readonly/mutating/all policies even when Decider
// or emit is nil) is always bound to ctx via approval.WithEngine, and adds
// event-emitting wrappers when an interactive Decider and emit callback exist.
func (w *Window) withTurnActionApproval(ctx context.Context, actor string, floorDepth int, emit func(console.WindowEvent) error) context.Context {
	eng := w.activeApproval(ctx)
	if eng == nil {
		return ctx
	}
	if eng.Mode == approval.ModeYOLO || eng.Decider == nil || emit == nil {
		return approval.WithEngine(context.WithValue(ctx, baseApprovalKey{}, eng), eng)
	}
	parentOrigin := w.currentExecOrigin(ctx)
	tool, _ := ctx.Value(toolKey{}).(toolOrigin)
	if tool.window != w.id {
		tool = toolOrigin{}
	}
	sessID := parentOrigin.sessionID
	vmGen := parentOrigin.vmGen
	if sessID == "" {
		sessID, vmGen = w.currentIdentity()
	}
	parentEvID := tool.eventID
	if parentEvID == "" {
		parentEvID = parentOrigin.eventID
	}
	parentTurnSeq := tool.turnSeq
	if parentTurnSeq == 0 {
		parentTurnSeq = parentOrigin.turnSeq
	}
	actorKind := parentOrigin.actorKind
	if actorKind == console.ActorUnknown && actor != "" {
		if actor == w.user.Name() {
			actorKind = console.ActorHuman
		} else {
			actorKind = console.ActorAgent
		}
	}
	wrapped := &approval.Engine{
		Mode:     eng.Mode,
		Redactor: eng.Redactor,
		Decider: approval.DeciderFunc(func(dCtx context.Context, act approval.Action) (approval.Reply, error) {
			_ = emit(console.WindowEvent{
				Type:          console.EventActionApprovalRequest,
				SessionID:     sessID,
				VMGeneration:  vmGen,
				ParentEventID: parentEvID,
				CallID:        tool.id,
				ParentTurnSeq: parentTurnSeq,
				Actor:         actor,
				ActorKind:     actorKind,
				FloorDepth:    floorDepth,
				ActionApprovalRequest: &console.ActionApprovalRequestEvent{
					Action: act,
				},
			})
			reply, err := eng.Decider.DecideAction(dCtx, act)
			_ = emit(console.WindowEvent{
				Type:          console.EventActionApprovalReply,
				SessionID:     sessID,
				VMGeneration:  vmGen,
				ParentEventID: parentEvID,
				CallID:        tool.id,
				ParentTurnSeq: parentTurnSeq,
				Actor:         actor,
				ActorKind:     actorKind,
				FloorDepth:    floorDepth,
				ActionApprovalReply: &console.ActionApprovalReplyEvent{
					RequestID: act.RequestID,
					Decision:  reply.Decision,
					Reason:    reply.Reason,
				},
			})
			return reply, err
		}),
	}
	return approval.WithEngine(context.WithValue(ctx, baseApprovalKey{}, eng), wrapped)
}

const maxTurnDiffSnapshotBytes = 256 * 1024

type turnDiffSnapshotKey struct{}

type turnDiffFileState struct {
	diff        filediff.FileDiff
	absPath     string
	sig         string
	preText     string
	baseText    string
	hasText     bool
	existed     bool
	baseExisted bool
}

type turnDiffSnapshot struct {
	mu    sync.Mutex
	files map[string]turnDiffFileState
	order []string
}

func withTurnDiffSnapshot(ctx context.Context, snap *turnDiffSnapshot) context.Context {
	if snap == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, turnDiffSnapshotKey{}, snap)
}

func turnDiffSnapshotFromContext(ctx context.Context) *turnDiffSnapshot {
	if ctx == nil {
		return nil
	}
	snap, _ := ctx.Value(turnDiffSnapshotKey{}).(*turnDiffSnapshot)
	return snap
}

func (s *turnDiffSnapshot) snapshotCopy() (map[string]turnDiffFileState, []string) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	files := make(map[string]turnDiffFileState, len(s.files))
	for k, v := range s.files {
		files[k] = v
	}
	order := slices.Clone(s.order)
	return files, order
}

func (s *turnDiffSnapshot) setFile(key string, st turnDiffFileState) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.files == nil {
		s.files = make(map[string]turnDiffFileState)
	}
	if _, exists := s.files[key]; !exists {
		s.order = append(s.order, key)
	}
	s.files[key] = st
	s.mu.Unlock()
}

func (s *turnDiffSnapshot) deleteFile(key string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.files, key)
	if idx := slices.Index(s.order, key); idx >= 0 {
		s.order = slices.Delete(s.order, idx, idx+1)
	}
	s.mu.Unlock()
}

func turnDiffKeyFor(tr *filediff.Tracker, ch filediff.FileDiff) (key, absPath string) {
	if tr != nil && ch.ID != "" {
		if abs, ok := tr.AbsPathByID(ch.ID); ok && abs != "" {
			return filepath.Clean(abs), abs
		}
	}
	if ch.ID != "" {
		return ch.ID, ""
	}
	return ch.Path, ""
}

func (w *Window) captureTurnDiffState(ctx context.Context) *turnDiffSnapshot {
	tr := w.activeTracker(ctx)
	if tr == nil {
		return nil
	}
	changes := tr.ListChanges()
	snap := &turnDiffSnapshot{
		files: make(map[string]turnDiffFileState, len(changes)),
		order: make([]string, 0, len(changes)),
	}
	for _, ch := range changes {
		key, absPath := turnDiffKeyFor(tr, ch)
		baseText, curText, complete := tr.RedactedTextsByID(ch.ID, maxTurnDiffSnapshotBytes)
		st := turnDiffFileState{
			diff:        ch,
			absPath:     absPath,
			sig:         ch.ChangeType + ":" + ch.NewVersion,
			preText:     curText,
			baseText:    baseText,
			hasText:     complete,
			existed:     ch.ChangeType != "deleted",
			baseExisted: ch.ChangeType != "created",
		}
		if _, exists := snap.files[key]; !exists {
			snap.order = append(snap.order, key)
		}
		snap.files[key] = st
	}
	return snap
}

// snapshotDiffVersions captures bounded, secret-redacted pre-turn file state
// before a turn runs so post-turn WindowEvent.FileDiffs reflects exact per-turn
// changes (including subsequent edits to already-tracked files and undone files)
// while leaving fs.diff()'s task-cumulative baseline untouched.
func (w *Window) snapshotDiffVersions(ctx context.Context) *turnDiffSnapshot {
	return w.captureTurnDiffState(ctx)
}

func (w *Window) activeScrubber(ctx context.Context) *secrets.SecretScrubber {
	if ws := w.activeWindowState(ctx); ws != nil && ws.Vault() != nil {
		return ws.Vault().Scrubber()
	}
	return nil
}

func (w *Window) redactTarget(ctx context.Context, s string) string {
	if s == "" {
		return s
	}
	if sc := w.activeScrubber(ctx); sc != nil {
		s = sc.RedactOverlapping(s)
	}
	if fn := w.redactFunc(); fn != nil {
		s = fn(s)
	}
	return s
}

func (w *Window) collectTurnDiffs(ctx context.Context, before *turnDiffSnapshot) []filediff.FileDiff {
	afterSnap := w.captureTurnDiffState(ctx)
	if afterSnap == nil {
		return nil
	}
	beforeFiles, beforeOrder := before.snapshotCopy()
	afterFiles, afterOrder := afterSnap.snapshotCopy()
	scrubber := w.activeScrubber(ctx)
	parentSnap := turnDiffSnapshotFromContext(ctx)
	if parentSnap == before {
		parentSnap = nil
	}

	var out []filediff.FileDiff

	// 1. Files newly tracked or modified during this turn.
	for _, key := range afterOrder {
		after := afterFiles[key]
		prev, hadPrev := beforeFiles[key]
		if hadPrev && prev.sig == after.sig {
			continue
		}
		if parentSnap != nil {
			parentSnap.setFile(key, after)
		}
		if !hadPrev {
			// First mutation to this file in the task: task diff == turn diff.
			out = append(out, after.diff)
			continue
		}
		turnDiff := after.diff
		turnDiff.OldVersion = prev.diff.NewVersion
		switch {
		case !prev.existed && after.existed:
			turnDiff.ChangeType = "created"
		case prev.existed && !after.existed:
			turnDiff.ChangeType = "deleted"
		default:
			turnDiff.ChangeType = "modified"
		}
		if prev.hasText && after.hasText {
			var oldBytes, newBytes []byte
			if prev.existed {
				oldBytes = []byte(prev.preText)
			}
			if after.existed {
				newBytes = []byte(after.preText)
			}
			u := filediff.ComputeUnifiedDiff(after.diff.Path, oldBytes, newBytes, filediff.DiffOptions{
				Redactor: scrubber,
			})
			turnDiff.Additions = u.Additions
			turnDiff.Deletions = u.Deletions
			turnDiff.Binary = u.Binary
			turnDiff.Truncated = u.Truncated
			turnDiff.Unified = u.Unified
		} else if after.diff.Binary || prev.diff.Binary {
			turnDiff.Binary = true
			turnDiff.Additions = 0
			turnDiff.Deletions = 0
			turnDiff.Unified = fmt.Sprintf("Binary file %s changed in this turn", after.diff.Path)
		} else {
			turnDiff.Additions = 0
			turnDiff.Deletions = 0
			turnDiff.Truncated = true
			turnDiff.Unified = fmt.Sprintf("File %s modified in this turn (run session.diff(%q) for cumulative task diff)", after.diff.Path, after.diff.Path)
		}
		out = append(out, turnDiff)
	}

	// 2. Files removed from tracker during this turn (e.g. successful session.undo).
	for _, key := range beforeOrder {
		if _, stillTracked := afterFiles[key]; stillTracked {
			continue
		}
		prev := beforeFiles[key]
		if parentSnap != nil {
			parentSnap.deleteFile(key)
		}
		undoneDiff := filediff.FileDiff{
			ID:         prev.diff.ID,
			Path:       prev.diff.Path,
			OldVersion: prev.diff.NewVersion,
			NewVersion: prev.diff.OldVersion,
			Binary:     prev.diff.Binary,
		}
		switch {
		case !prev.baseExisted:
			undoneDiff.ChangeType = "deleted"
			undoneDiff.NewVersion = ""
		case !prev.existed:
			undoneDiff.ChangeType = "created"
		default:
			undoneDiff.ChangeType = "modified"
		}
		if prev.hasText {
			var oldBytes, newBytes []byte
			if prev.existed {
				oldBytes = []byte(prev.preText)
			}
			if prev.baseExisted {
				newBytes = []byte(prev.baseText)
			}
			u := filediff.ComputeUnifiedDiff(prev.diff.Path, oldBytes, newBytes, filediff.DiffOptions{
				Redactor: scrubber,
			})
			undoneDiff.Additions = u.Additions
			undoneDiff.Deletions = u.Deletions
			undoneDiff.Binary = u.Binary
			undoneDiff.Truncated = u.Truncated
			undoneDiff.Unified = u.Unified
		} else if !prev.baseExisted {
			undoneDiff.Unified = fmt.Sprintf("File %s removed by session.undo", prev.diff.Path)
		} else {
			undoneDiff.Unified = fmt.Sprintf("File %s restored by session.undo", prev.diff.Path)
		}
		out = append(out, undoneDiff)
	}

	return out
}

// TaskStateProvider returns a live agent.TaskStateProvider wired to this
// Window's active projectctx, filediff.Tracker, recent failing receipts, and
// unknown-write indicator for DevCompactor (#416).
func (w *Window) TaskStateProvider() agent.TaskStateProvider {
	return func() agent.TaskStateSnapshot {
		var snap agent.TaskStateSnapshot
		if w.hasFSCapability() || w.cfg.ProjectContext != nil {
			if pc := w.ProjectContext(); pc != nil {
				snap.ProjectRoot = filepath.ToSlash(pc.ProjectRoot)
				snap.RuleDigest = formatProjectRuleDigest(pc)
			} else if wd := w.WorkDir(); wd != "" {
				snap.ProjectRoot = filepath.ToSlash(wd)
			}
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

// resumeMetadata captures active TouchedFiles (using canonical workspace-root
// relative identity), running background process count, and unknown-receipt
// state when a HostBridge VM transitions to StateArchived.
func (w *Window) resumeMetadata(ctx context.Context) host.ResumeMetadata {
	var meta host.ResumeMetadata
	guard := w.activePathGuard()
	baseDir := w.liveActiveDir(ctx)
	if baseDir == "" && guard != nil {
		baseDir = guard.PrimaryRoot()
	}
	if tr := w.activeTracker(ctx); tr != nil {
		meta.TouchedFiles = host.BuildPersistedFileStates(tr, guard, baseDir, w.snapshotVisitedCWDs())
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

func (w *Window) captureUndoContext(ctx context.Context) context.Context {
	ctx = pathguard.CaptureCWD(ctx)
	if pathguard.CWDFromContext(ctx) == "" {
		if ws := w.activeWindowState(ctx); ws != nil {
			if dir := strings.TrimSpace(ws.EffectiveCWD(ctx)); dir != "" {
				ctx = pathguard.WithCWD(ctx, dir)
			}
		}
	}
	return ctx
}

func newSessionDiffFunc(captureFn func(context.Context) context.Context, handler mode.HostFuncHandler) *mode.HostFunc {
	if captureFn == nil {
		captureFn = pathguard.CaptureCWD
	}
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name: "session.diff", CaptureContext: captureFn,
		Description: "await session.diff(path?) -> FileDiff | FileDiff[]",
		Detail:      "Inspect bounded current-task unified diffs (for one file or all tracked files when omitted) with pre_task_git, can_undo, and external_drift metadata.\nExample: await session.diff(\"src/app.ts\")",
	}, handler)
}

func (w *Window) sessionDiffJS(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !w.hasFSCapability() {
		return nil, ErrSaveNotPermitted
	}
	tracker := w.activeTracker(ctx)
	redact := func(s string) string { return w.redactTarget(ctx, s) }

	if len(args) == 0 || args[0] == nil {
		return host.AuthorizedBatchDiffs(ctx, tracker, w.activePathGuard(), w.turnApproval(ctx), w.liveActiveDir(ctx), w.snapshotVisitedCWDs(), redact)
	}

	rawPath, ok := args[0].(string)
	if !ok {
		return nil, fmt.Errorf("%w: session.diff(path?) expects a string path", mode.ErrInvalidArgument)
	}
	if strings.TrimSpace(rawPath) == "" {
		return host.AuthorizedBatchDiffs(ctx, tracker, w.activePathGuard(), w.turnApproval(ctx), w.liveActiveDir(ctx), w.snapshotVisitedCWDs(), redact)
	}

	if pathguard.CWDFromContext(ctx) == "" {
		if ws := w.activeWindowState(ctx); ws != nil {
			if dir := strings.TrimSpace(ws.EffectiveCWD(ctx)); dir != "" {
				ctx = pathguard.WithCWD(ctx, dir)
			}
		}
	}

	guard := w.activePathGuard()
	absPath := rawPath
	displayPath := rawPath
	outOfWS := false
	if guard != nil {
		var (
			hops []string
			err  error
		)
		absPath, displayPath, hops, err = guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRead, false, redact(rawPath)); rh != nil {
				rh.MarkDenied("path_guard", err.Error())
			}
			return nil, err
		}
		if err == nil {
			if err := guard.CheckOperationWithHops(pathguard.PathOpRead, rawPath, absPath, displayPath, hops); err != nil {
				if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRead, false, redact(displayPath)); rh != nil {
					rh.MarkDenied("path_guard", err.Error())
				}
				return nil, err
			}
		}
		_, inWS := guard.MatchRoot(absPath)
		outOfWS = !inWS
	}

	safeDisplay := redact(displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRead, false, safeDisplay)
	if eng := w.turnApproval(ctx); eng != nil {
		if err := eng.Check(ctx, approval.Action{
			Kind:           approval.ActionFSRead,
			Mutating:       false,
			OutOfWorkspace: outOfWS,
			Target:         safeDisplay,
			Detail:         "session.diff",
		}, rh); err != nil {
			return nil, err
		}
	}
	rh.MarkCompleted(nil, nil)
	if tracker == nil {
		return nil, nil
	}
	if diff, found := tracker.GetDiff(absPath); found {
		return hostcap.FileDiffToJSMap(diff, redact), nil
	}
	return nil, nil
}

func newSessionUndoFunc(captureFn func(context.Context) context.Context, handler mode.HostFuncHandler) *mode.HostFunc {
	if captureFn == nil {
		captureFn = pathguard.CaptureCWD
	}
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name: "session.undo", CaptureContext: captureFn,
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

	// Only enter batch undo-all when NO argument was supplied. Explicit null,
	// empty, or whitespace-only arguments return ErrInvalidArgument; non-empty
	// paths preserve original leading/trailing whitespace verbatim.
	if len(args) >= 1 {
		if args[0] == nil {
			return nil, fmt.Errorf("%w: session.undo(path?, expectedID?) expects a non-empty string path (omit argument to undo all)", mode.ErrInvalidArgument)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, fmt.Errorf("%w: session.undo(path?, expectedID?) expects a string path", mode.ErrInvalidArgument)
		}
		if strings.TrimSpace(rawPath) == "" {
			return nil, fmt.Errorf("%w: session.undo(path?, expectedID?) path must not be empty", mode.ErrInvalidArgument)
		}
		var expectedID string
		if len(args) >= 2 && args[1] != nil {
			idStr, ok := args[1].(string)
			if !ok {
				return nil, fmt.Errorf("%w: session.undo(path?, expectedID?) expectedID must be a string", mode.ErrInvalidArgument)
			}
			expectedID = strings.TrimSpace(idStr)
		}

		// Ensure standalone windows without BindWindow still resolve relative to live WindowState CWD.
		if pathguard.CWDFromContext(ctx) == "" {
			if ws := w.activeWindowState(ctx); ws != nil {
				if dir := strings.TrimSpace(ws.EffectiveCWD(ctx)); dir != "" {
					ctx = pathguard.WithCWD(ctx, dir)
				}
			}
		}

		// Reject symlink swaps at the requested path BEFORE ResolvePathWithHopsCtx
		// follows the link onto another tracked file (e.g. a.txt -> b.txt).
		redactTarget := func(s string) string { return w.redactTarget(ctx, s) }
		checkRawSymlink := func() error {
			return host.CheckRawUndoSymlink(ctx, tracker, guard, rawPath, expectedID, redactTarget)
		}
		if err := checkRawSymlink(); err != nil {
			if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, w.redactTarget(ctx, rawPath)); rh != nil {
				rh.MarkFailed("undo_error", err.Error(), nil)
			}
			return nil, err
		}

		absPath := rawPath
		displayPath := rawPath
		outOfWS := false
		var resolvedHops []string
		if guard != nil {
			var err error
			absPath, displayPath, resolvedHops, err = guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
			if err != nil {
				if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, w.redactTarget(ctx, rawPath)); rh != nil {
					rh.MarkDenied("path_guard", err.Error())
				}
				return nil, err
			}
			_, inWS := guard.MatchRoot(absPath)
			outOfWS = !inWS
		}

		trackedDiff, hasTracked := tracker.GetDiff(absPath)
		safeDisplay := w.redactTarget(ctx, displayPath)
		if expectedID != "" {
			if !hasTracked {
				var err error
				if tracker.HasID(expectedID) {
					err = fmt.Errorf("%w: %s was redirected away from tracked record", filediff.ErrUndoConflict, safeDisplay)
				} else {
					err = fmt.Errorf("%w: %s", filediff.ErrUndoNotTracked, safeDisplay)
				}
				if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, safeDisplay); rh != nil {
					rh.MarkFailed("undo_error", err.Error(), nil)
				}
				return nil, err
			}
			if trackedDiff.ID != expectedID {
				err := fmt.Errorf("%w: %s resolved to a different tracked file", filediff.ErrUndoConflict, safeDisplay)
				if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, safeDisplay); rh != nil {
					rh.MarkFailed("undo_error", err.Error(), nil)
				}
				return nil, err
			}
		}

		actKind, rcptKind, pathOp, detail := classifyUndoAction(trackedDiff, hasTracked)

		if guard != nil {
			if err := guard.CheckOperationWithHops(pathOp, rawPath, absPath, displayPath, resolvedHops); err != nil {
				if rh := receipts.FromContext(ctx).Attempt(rcptKind, true, safeDisplay); rh != nil {
					rh.MarkDenied("path_guard", err.Error())
				}
				return nil, err
			}
		}

		rh := receipts.FromContext(ctx).Attempt(rcptKind, true, safeDisplay)
		if eng := w.turnApproval(ctx); eng != nil {
			if err := eng.Check(ctx, approval.Action{
				Kind:           actKind,
				Mutating:       true,
				OutOfWorkspace: outOfWS,
				Target:         safeDisplay,
				Detail:         detail,
			}, rh); err != nil {
				return nil, err
			}
		}

		if err := checkRawSymlink(); err != nil {
			rh.MarkFailed("undo_error", err.Error(), nil)
			return nil, err
		}

		undoExpectedID := expectedID
		if undoExpectedID == "" && hasTracked {
			undoExpectedID = trackedDiff.ID
		}

		rh.MarkStarted(nil)
		res, err := tracker.UndoExpected(ctx, absPath, undoExpectedID)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				rh.MarkFailed("undo_error", err.Error(), nil)
			}
			return nil, err
		}
		rh.MarkCompleted(host.UndoReceiptDiffStat(trackedDiff.ID, res), nil)
		return map[string]any{
			"path":        res.Path,
			"action":      res.Action,
			"new_version": res.NewVersion,
		}, nil
	}

	// Undo all tracked changes in reverse order, resolving each entry via its
	// canonical tracked absolute path (never mis-resolving CWD-relative display
	// paths against PrimaryRoot after cd()) and requesting per-file approval with
	// the exact delete/restore action kind, redacted path, and workspace flag.
	changes := tracker.ListChanges()
	if len(changes) == 0 {
		return map[string]any{
			"undone":    []any{},
			"conflicts": []any{},
		}, nil
	}

	baseDir := w.liveActiveDir(ctx)
	visited := w.snapshotVisitedCWDs()
	type resolvedChange struct {
		diff    filediff.FileDiff
		absPath string
		ok      bool
	}
	targets := make([]resolvedChange, len(changes))
	for i, ch := range changes {
		absPath, found := host.ResolveTrackedAbsPath(tracker, guard, baseDir, visited, ch)
		targets[i] = resolvedChange{diff: ch, absPath: absPath, ok: found}
	}

	eng := w.turnApproval(ctx)
	undone := make([]any, 0, len(changes))
	conflicts := make([]any, 0)
	for i := len(targets) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		tc := targets[i]
		ch := tc.diff
		actKind, rcptKind, pathOp, detail := classifyUndoAction(ch, true)
		if !tc.ok || tc.absPath == "" {
			conflicts = append(conflicts, map[string]any{
				"path":  w.redactTarget(ctx, ch.Path),
				"error": filediff.ErrUndoNotTracked.Error(),
			})
			continue
		}
		targetAbs := tc.absPath
		displayTarget := ch.Path
		outOfWS := false
		if err := host.CheckRawUndoSymlink(ctx, tracker, guard, tc.absPath, ch.ID, func(s string) string { return w.redactTarget(ctx, s) }); err != nil {
			safeDisp := w.redactTarget(ctx, ch.Path)
			if rh := receipts.FromContext(ctx).Attempt(rcptKind, true, safeDisp); rh != nil {
				rh.MarkFailed("undo_error", err.Error(), nil)
			}
			conflicts = append(conflicts, map[string]any{
				"path":  safeDisp,
				"error": err.Error(),
			})
			continue
		}
		if guard != nil {
			checkBase := guard.PrimaryRoot()
			if checkBase == "" {
				checkBase = filepath.Dir(targetAbs)
			}
			resolved, disp, hops, err := guard.ResolvePathFrom(checkBase, targetAbs, false)
			if err != nil {
				safeDisp := w.redactTarget(ctx, ch.Path)
				if rh := receipts.FromContext(ctx).Attempt(rcptKind, true, safeDisp); rh != nil {
					rh.MarkDenied("path_guard", err.Error())
				}
				conflicts = append(conflicts, map[string]any{
					"path":  safeDisp,
					"error": err.Error(),
				})
				continue
			}
			if disp != "" {
				displayTarget = disp
			}
			if err := guard.CheckOperationWithHops(pathOp, ch.Path, resolved, disp, hops); err != nil {
				safeDisp := w.redactTarget(ctx, displayTarget)
				if rh := receipts.FromContext(ctx).Attempt(rcptKind, true, safeDisp); rh != nil {
					rh.MarkDenied("path_guard", err.Error())
				}
				conflicts = append(conflicts, map[string]any{
					"path":  safeDisp,
					"error": err.Error(),
				})
				continue
			}
			targetAbs = resolved
			_, inWS := guard.MatchRoot(targetAbs)
			outOfWS = !inWS
		}
		if liveDiff, ok := tracker.GetDiff(targetAbs); !ok || liveDiff.ID != ch.ID {
			safeDisp := w.redactTarget(ctx, displayTarget)
			err := fmt.Errorf("%w: %s resolved away from tracked record", filediff.ErrUndoConflict, safeDisp)
			if rh := receipts.FromContext(ctx).Attempt(rcptKind, true, safeDisp); rh != nil {
				rh.MarkFailed("undo_error", err.Error(), nil)
			}
			conflicts = append(conflicts, map[string]any{
				"path":  safeDisp,
				"error": err.Error(),
			})
			continue
		}
		safeDisplay := w.redactTarget(ctx, displayTarget)
		rh := receipts.FromContext(ctx).Attempt(rcptKind, true, safeDisplay)
		if eng != nil {
			if err := eng.Check(ctx, approval.Action{
				Kind:           actKind,
				Mutating:       true,
				OutOfWorkspace: outOfWS,
				Target:         safeDisplay,
				Detail:         detail,
			}, rh); err != nil {
				if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil, err
				}
				if eng.Mode == approval.ModeReadOnly || errors.Is(err, approval.ErrNoChannel) {
					return nil, err
				}
				conflicts = append(conflicts, map[string]any{
					"path":  safeDisplay,
					"error": err.Error(),
				})
				continue
			}
		}

		rh.MarkStarted(nil)
		res, err := tracker.UndoExpected(ctx, targetAbs, ch.ID)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			rh.MarkFailed("undo_error", err.Error(), nil)
			conflicts = append(conflicts, map[string]any{
				"path":  safeDisplay,
				"error": err.Error(),
			})
			continue
		}
		rh.MarkCompleted(host.UndoReceiptDiffStat(ch.ID, res), nil)
		undone = append(undone, map[string]any{
			"path":        res.Path,
			"action":      res.Action,
			"new_version": res.NewVersion,
		})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return map[string]any{
		"undone":    undone,
		"conflicts": conflicts,
	}, nil
}

func classifyUndoAction(ch filediff.FileDiff, hasTracked bool) (approval.ActionKind, receipts.Kind, pathguard.PathOp, string) {
	if hasTracked && ch.ChangeType == "created" {
		return approval.ActionFSDelete, receipts.KindFSRemove, pathguard.PathOpRemove, "session.undo (delete created file)"
	}
	return approval.ActionFSWrite, receipts.KindFSWrite, pathguard.PathOpWrite, "session.undo (restore previous content)"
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
	rCtx, col := w.startChildTurnReceipts(ctx)
	return rCtx, col, true
}

func (w *Window) startChildTurnReceipts(ctx context.Context) (context.Context, *receipts.Collector) {
	var scrubber *secrets.SecretScrubber
	if ws := w.activeWindowState(ctx); ws != nil && ws.Vault() != nil {
		scrubber = ws.Vault().Scrubber()
	}
	return receipts.Start(ctx, receipts.Options{Redactor: scrubber})
}

func (d *DoroParticipant) initDynamicProjectPrompt() {
	if d == nil || d.win == nil {
		return
	}
	if !strings.HasPrefix(d.system, defaultSystemPrefix) || !d.win.hasFSCapability() {
		return
	}
	initSec := RenderProjectContextPromptSection(d.win.ProjectContext(), d.win.hasExecCapability())
	if initSec != "" {
		if idx := strings.Index(d.system, initSec); idx >= 0 {
			d.dynamicProjectPrompt = true
			d.systemBeforeProject = strings.TrimRight(d.system[:idx], "\n")
			d.systemAfterProject = strings.TrimLeft(d.system[idx+len(initSec):], "\n")
			return
		}
	}
	const workflowAnchor = "\n\nCoding workflow:\n"
	if idx := strings.Index(d.system, workflowAnchor); idx >= 0 {
		d.dynamicProjectPrompt = true
		d.systemBeforeProject = strings.TrimRight(d.system[:idx], "\n")
		d.systemAfterProject = strings.TrimLeft(d.system[idx:], "\n")
		return
	}
	// Default prompt without initial project section or Coding workflow (e.g. fs:read
	// starting in an empty non-git directory): append refreshed project section cleanly.
	d.dynamicProjectPrompt = true
	d.systemBeforeProject = strings.TrimRight(d.system, "\n")
	d.systemAfterProject = ""
}

func (d *DoroParticipant) effectiveSystemPrompt(ctx context.Context) string {
	if d == nil || !d.dynamicProjectPrompt || d.win == nil || !d.win.hasFSCapability() {
		return d.system
	}
	liveDir := d.win.liveActiveDir(ctx)
	pc := d.win.RefreshProjectContext(liveDir)
	sec := RenderProjectContextPromptSection(pc, d.win.hasExecCapability())
	var parts []string
	if d.systemBeforeProject != "" {
		parts = append(parts, d.systemBeforeProject)
	}
	if sec != "" {
		parts = append(parts, sec)
	}
	if d.systemAfterProject != "" {
		parts = append(parts, d.systemAfterProject)
	}
	return strings.Join(parts, "\n\n")
}
