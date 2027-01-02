package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

// BindWindow scopes a shared hostcap registry to this VM generation. Both
// foreground HostFuncs and timers see the same state, even across submissions.
func (spec VMSpec) BindWindow(opts *mode.Options) {
	_ = spec.BindWindowWithCleanup(opts)
}

// BindWindowWithCleanup scopes a shared hostcap registry to this VM generation
// and returns an idempotent cleanup callback that closes and untracks any
// template-spawned hostcap.WindowState when the physical VM closes.
func (spec VMSpec) BindWindowWithCleanup(opts *mode.Options) func() error {
	bind, release := hostcap.BindWindowWithCleanup(hostcap.BindWindowOptions{
		CWD:                 spec.CWD,
		Env:                 spec.Env,
		Unset:               spec.UnsetEnv,
		VMGeneration:        spec.VMGeneration,
		Changed:             spec.onWindowChange,
		ValidateExternalCWD: spec.validateExternalCWD,
	})
	if reg, ok := opts.Modules.(interface{ HostContextInitializer() func(context.Context) }); ok && reg != nil {
		if typedNil, isStatic := reg.(*mode.StaticRegistry); !isStatic || typedNil != nil {
			if init := reg.HostContextInitializer(); init != nil {
				init(bind(context.Background()))
			}
		}
	}
	if prev := opts.WithHostContext; prev != nil {
		opts.WithHostContext = func(ctx context.Context) context.Context { return bind(prev(ctx)) }
	} else {
		opts.WithHostContext = bind
	}
	if spec.onWindowBound != nil {
		spec.onWindowBound(resolveBoundWindowState(opts), opts.Modules, opts.WithHostContext)
	}
	return release
}

func resolveBoundWindowState(opts *mode.Options) *hostcap.WindowState {
	if opts == nil {
		return nil
	}
	if opts.WithHostContext != nil {
		if ws := hostcap.WindowStateFromContext(opts.WithHostContext(context.Background())); ws != nil {
			return ws
		}
	}
	if opts.Modules != nil {
		return hostcap.WindowStateForRegistry(opts.Modules)
	}
	return nil
}

// Each creation attempt has its own identity. A failed wake can retry the
// same generation number. Its callbacks must never reach the retry.
type vmWindow struct {
	observe func(hostcap.WindowChange)
	pending []hostcap.WindowChange

	stateMu           sync.RWMutex
	windowState       *hostcap.WindowState
	boundRegistry     mode.ModuleRegistry
	bindCtx           func(context.Context) context.Context
	visitedCWDs       []string
	hadUnknownReceipt bool
}

func (w *vmWindow) bindState(ws *hostcap.WindowState, reg mode.ModuleRegistry, bindCtx func(context.Context) context.Context) {
	if w == nil {
		return
	}
	w.stateMu.Lock()
	if ws != nil {
		w.windowState = ws
		if cwd := strings.TrimSpace(ws.CurrentCWD()); cwd != "" {
			w.recordVisitedCWDLocked(cwd)
		}
	}
	if reg != nil {
		w.boundRegistry = reg
	}
	if bindCtx != nil {
		w.bindCtx = bindCtx
	}
	w.stateMu.Unlock()
}

func (w *vmWindow) recordVisitedCWD(dir string) {
	if w == nil || strings.TrimSpace(dir) == "" {
		return
	}
	w.stateMu.Lock()
	w.recordVisitedCWDLocked(dir)
	w.stateMu.Unlock()
}

func (w *vmWindow) recordVisitedCWDLocked(dir string) {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || slices.Contains(w.visitedCWDs, clean) {
		return
	}
	if len(w.visitedCWDs) < 64 {
		w.visitedCWDs = append(w.visitedCWDs, clean)
	}
}

func (w *vmWindow) markUnknownReceipt() {
	if w == nil {
		return
	}
	w.stateMu.Lock()
	w.hadUnknownReceipt = true
	w.stateMu.Unlock()
}

func markVMUnknownReceipt(vm VM) {
	cur := vm
	for range 16 {
		if cur == nil {
			break
		}
		if rv := reflect.ValueOf(cur); rv.Kind() == reflect.Pointer && rv.IsNil() {
			break
		}
		if m, ok := cur.(interface{ MarkUnknownReceipt() }); ok {
			m.MarkUnknownReceipt()
			return
		}
		if unwrap, ok := cur.(vmUnwrapper); ok {
			cur = unwrap.UnwrapVM()
			continue
		}
		break
	}
}

func extractWindowResumeMetadata(ctx context.Context, w *vmWindow, fallbackGuard *pathguard.PathGuard) ResumeMetadata {
	if w == nil {
		return ResumeMetadata{}
	}
	w.stateMu.RLock()
	ws := w.windowState
	reg := w.boundRegistry
	bindCtx := w.bindCtx
	visited := slices.Clone(w.visitedCWDs)
	unknown := w.hadUnknownReceipt
	w.stateMu.RUnlock()

	if bindCtx != nil {
		if liveWS := hostcap.WindowStateFromContext(bindCtx(context.Background())); liveWS != nil {
			ws = liveWS
		}
	}

	guard := fallbackGuard
	if guard == nil && reg != nil {
		guard = pathGuardFromRegistry(reg)
	}
	meta := ResumeMetadataFromWindowState(ctx, ws, guard, visited)
	if unknown {
		meta.HadUnknownReceipts = true
	}
	return meta
}

func pathGuardFromRegistry(reg mode.ModuleRegistry) *pathguard.PathGuard {
	if reg == nil {
		return nil
	}
	meta, ok := hostcap.BoundaryMetadataForRegistry(reg)
	if !ok || len(meta.WorkDirs) == 0 {
		return nil
	}
	g, err := pathguard.NewPathGuard(meta.WorkDirs, meta.ConfineWorkDir, meta.Guardrails)
	if err != nil {
		return nil
	}
	return g
}

// ResumeMetadataFromWindowState captures touched-file canonical identities and
// running background process counts from a live WindowState for archive resume.
func ResumeMetadataFromWindowState(ctx context.Context, ws *hostcap.WindowState, guard *pathguard.PathGuard, visitedCWDs []string) ResumeMetadata {
	var meta ResumeMetadata
	if ws == nil {
		return meta
	}
	baseDir := strings.TrimSpace(ws.EffectiveCWD(ctx))
	if guard != nil && strings.TrimSpace(guard.PrimaryRoot()) != "" && baseDir == "" {
		baseDir = guard.PrimaryRoot()
	}
	if tr := ws.Tracker(); tr != nil {
		meta.TouchedFiles = BuildPersistedFileStates(tr, guard, baseDir, visitedCWDs)
	}
	if mgr := ws.BGProc(); mgr != nil {
		for _, info := range mgr.List() {
			if info.Status == bgproc.StateRunning {
				meta.HadRunningBGProcs++
			}
		}
	}
	return meta
}

type trackerAbsPathByID interface {
	AbsPathByID(id string) (string, bool)
}

type trackerLastWrittenHashByID interface {
	LastWrittenHashByID(id string) (hash string, deleted bool, ok bool)
}

// ResolveTrackedAbsPath resolves a FileDiff entry back to its canonical tracked
// absolute path without trusting a CWD-relative or redacted display path blindly.
func ResolveTrackedAbsPath(tracker *filediff.Tracker, guard *pathguard.PathGuard, baseDir string, visitedCWDs []string, ch filediff.FileDiff) (string, bool) {
	if tracker == nil {
		return "", false
	}
	if lookup, ok := any(tracker).(trackerAbsPathByID); ok && ch.ID != "" {
		if abs, found := lookup.AbsPathByID(ch.ID); found && abs != "" {
			return abs, true
		}
	}

	matchesID := func(abs string) bool {
		if abs == "" {
			return false
		}
		got, ok := tracker.GetDiff(abs)
		if !ok {
			return false
		}
		if ch.ID != "" {
			return got.ID == ch.ID
		}
		return true
	}

	raw := strings.TrimSpace(ch.Path)
	if raw == "" {
		return "", false
	}
	if filepath.IsAbs(raw) {
		cleanAbs := filepath.Clean(raw)
		if matchesID(cleanAbs) {
			return cleanAbs, true
		}
	}

	// Build deterministic candidate base directories: live CWD first, then visited
	// CWDs, then all configured PathGuard roots.
	var dirs []string
	addDir := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		clean := filepath.Clean(d)
		if !slices.Contains(dirs, clean) {
			dirs = append(dirs, clean)
		}
	}
	addDir(baseDir)
	for _, d := range visitedCWDs {
		addDir(d)
	}
	if guard != nil {
		for _, r := range guard.Roots() {
			addDir(r)
		}
	}

	tryFromDir := func(dir string) (string, bool) {
		if guard != nil {
			if abs, _, _, err := guard.ResolvePathFrom(dir, raw, false); err == nil && matchesID(abs) {
				return abs, true
			}
		}
		joined := filepath.Clean(filepath.Join(dir, filepath.FromSlash(raw)))
		if matchesID(joined) {
			return joined, true
		}
		return "", false
	}

	for _, dir := range dirs {
		if abs, ok := tryFromDir(dir); ok {
			return abs, true
		}
	}

	// Bounded subdirectory scan under configured roots handles same-turn cd("sub")
	// followed by cd("..") where intermediate subdirs were not recorded externally.
	const maxDirsScanned = 512
	scanned := 0
	for _, root := range dirs {
		if scanned >= maxDirsScanned {
			break
		}
		var found string
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			name := d.Name()
			if p != root && (name == ".git" || name == "node_modules") {
				return filepath.SkipDir
			}
			scanned++
			if scanned > maxDirsScanned {
				return filepath.SkipAll
			}
			if abs, ok := tryFromDir(p); ok {
				found = abs
				return filepath.SkipAll
			}
			return nil
		})
		if found != "" {
			return found, true
		}
	}
	return "", false
}

// BuildPersistedFileStates snapshots tracked edits using stable workspace-root
// relative paths (plus RootIndex) for archive deduplication and reconciliation,
// keeping the redacted display path strictly in DisplayPath.
func BuildPersistedFileStates(tracker *filediff.Tracker, guard *pathguard.PathGuard, baseDir string, visitedCWDs []string) []PersistedFileState {
	if tracker == nil {
		return nil
	}
	changes := tracker.ListChangesMetadata()
	if len(changes) == 0 {
		return nil
	}
	out := make([]PersistedFileState, 0, len(changes))
	roots := []string(nil)
	if guard != nil {
		roots = guard.Roots()
	}

	for _, ch := range changes {
		absPath, resolved := ResolveTrackedAbsPath(tracker, guard, baseDir, visitedCWDs, ch)

		lastHash := ""
		if hashLookup, ok := any(tracker).(trackerLastWrittenHashByID); ok && ch.ID != "" {
			if h, del, found := hashLookup.LastWrittenHashByID(ch.ID); found {
				if !del {
					lastHash = h
				}
			}
		} else if resolved && ch.ChangeType != "deleted" && !ch.ExternalDrift {
			if isSafeRegularHashTarget(guard, absPath) {
				if h, err := sha256RegularFileHex(absPath, 64*1024*1024); err == nil {
					lastHash = h
				}
			}
		}

		pfs := PersistedFileState{
			Path:            ch.Path,
			DisplayPath:     ch.Path,
			LastWrittenHash: lastHash,
			ChangeType:      ch.ChangeType,
		}
		if resolved {
			if rootIdx, rel, ok := matchWorkspaceRootRel(roots, absPath); ok {
				pfs.Path = rel
				pfs.RootIndex = rootIdx
				pfs.HasRootIndex = true
			} else if guard == nil || !guard.Confined() {
				pfs.Path = filepath.ToSlash(absPath)
			}
		}
		out = append(out, pfs)
	}
	return out
}

func matchWorkspaceRootRel(roots []string, absPath string) (int, string, bool) {
	if absPath == "" || len(roots) == 0 {
		return 0, "", false
	}
	cleanAbs := filepath.Clean(absPath)
	for i, root := range roots {
		cleanRoot := filepath.Clean(root)
		rel, err := filepath.Rel(cleanRoot, cleanAbs)
		if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			continue
		}
		return i, filepath.ToSlash(rel), true
	}
	return 0, "", false
}

func isSafeRegularHashTarget(guard *pathguard.PathGuard, absPath string) bool {
	if absPath == "" {
		return false
	}
	if guard == nil {
		return true
	}
	baseDir := guard.PrimaryRoot()
	if baseDir == "" {
		baseDir = filepath.Dir(absPath)
	}
	resolvedAbs, dispPath, hops, err := guard.ResolvePathFrom(baseDir, absPath, false)
	if err != nil {
		return false
	}
	if err := guard.CheckOperationWithHops(pathguard.PathOpRead, absPath, resolvedAbs, dispPath, hops); err != nil {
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

func (m *Manager) newWindowLocked(key SessionKey) *vmWindow {
	w := new(vmWindow)
	w.observe = func(change hostcap.WindowChange) {
		if change.InitialCWD != "" {
			w.recordVisitedCWD(change.InitialCWD)
		}
		if change.CWD != "" {
			w.recordVisitedCWD(change.CWD)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		s := m.sessions[key]
		if m.closed || s == nil || s.window != w {
			return
		}
		if s.state == StateHot && s.vm != nil {
			switch s.opKind {
			case opArchiving, opResetting, opClosing:
				// Timers can still run while the VM is retiring. Keep their
				// changes private unless this very window survives Close.
				w.pending = append(w.pending, change)
				return
			}
			// OnWoken may still be running for the published VM.
			s.applyWindowChangeLocked(change)
		} else if s.opKind == opCreatingVM || s.opKind == opResetting {
			w.pending = append(w.pending, change)
		}
	}
	return w
}

// Commit bootstrap mutations in the same critical section as publishing
// the new VM. finishOpLocked discards an unpublished window on failure.
func (s *logicalSession) publishVMLocked(vm *managedVM) {
	s.vm = vm
	s.vmGen++
	s.state = StateHot
	s.applyPendingWindowChangesLocked()
}

func (s *logicalSession) applyPendingWindowChangesLocked() {
	for _, change := range s.window.pending {
		s.applyWindowChangeLocked(change)
	}
	s.window.pending = nil
}

func (s *logicalSession) applyWindowChangeLocked(change hostcap.WindowChange) {
	if change.InitialCWD != "" || change.Key != "" {
		s.envCaseFold = change.CaseInsensitive
	}
	if change.InitialCWD != "" && s.initialCWD == "" {
		s.initialCWD = change.InitialCWD
		if s.cwd == "" {
			s.cwd = change.InitialCWD
		}
	}
	if change.CWD != "" {
		s.cwd = change.CWD
		return
	}
	key := change.Key
	if key == "" {
		return
	}
	s.clearEnvOverrideLocked(key, change.CaseInsensitive)
	if change.Deleted {
		s.unsetEnv = append(s.unsetEnv, key)
	} else {
		if s.env == nil {
			s.env = make(map[string]string)
		}
		s.env[key] = change.Value
	}
}

func (s *logicalSession) clearEnvOverrideLocked(key string, fold bool) {
	if fold {
		for k := range s.env {
			if strings.EqualFold(k, key) {
				delete(s.env, k)
			}
		}
	} else {
		delete(s.env, key)
	}
	s.unsetEnv = slices.DeleteFunc(s.unsetEnv, func(k string) bool {
		return key == k || (fold && strings.EqualFold(key, k))
	})
}
