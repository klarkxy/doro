package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// vmOverlayRegistry wraps an optional base ModuleRegistry and exposes the per-session
// native "session" control module without mutating the shared base registry.
// It implements mode.AvailableLister so native #76 require.available() and help()
// accurately enumerate native modules, local virtual packages, and "session".
type vmOverlayRegistry struct {
	base           mode.ModuleRegistry
	sessionExports map[string]any
}

// HelpGlobals opts the lazy session facade into identity-based member help.
// The facade is installed only in named sessions, before any user code runs.
func (r *vmOverlayRegistry) HelpGlobals() []string {
	if r.sessionExports == nil {
		return nil
	}
	return []string{"session"}
}

func (r *vmOverlayRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if r.sessionExports != nil && name == "session" {
		return &mode.NativeModule{
			Name:        "session",
			Description: "Logical session controls (status, history, archive, restore, reset, close)",
			Exports:     r.sessionExports,
		}, true
	}
	if r.base != nil {
		return r.base.LookupNative(name)
	}
	return nil, false
}

func (r *vmOverlayRegistry) CatalogNativeSource(owner mode.ModuleRegistry, name string) mode.ModuleRegistry {
	if owner != r || (r.sessionExports != nil && name == "session") {
		return nil
	}
	return r.base
}

func (r *vmOverlayRegistry) UnwrapModuleSources() mode.ModuleRegistry { return r.base }
func (r *vmOverlayRegistry) UnwrapInMemoryHelp() mode.ModuleRegistry  { return r.base }

func (r *vmOverlayRegistry) HostContextInitializer() func(context.Context) {
	if h, ok := r.base.(interface{ HostContextInitializer() func(context.Context) }); ok && h != nil {
		return h.HostContextInitializer()
	}
	return nil
}

func (r *vmOverlayRegistry) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	return mode.LoadSourceWithOrigin(r.base, virtualPath)
}

func (r *vmOverlayRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if r.base != nil {
		return r.base.LoadSource(virtualPath)
	}
	return nil, mode.ErrModuleNotFound
}

func (r *vmOverlayRegistry) ListNative() []string {
	var out []string
	if r.base != nil {
		out = append(out, r.base.ListNative()...)
	}
	if r.sessionExports != nil && !slices.Contains(out, "session") {
		out = append(out, "session")
	}
	slices.Sort(out)
	return out
}

func (r *vmOverlayRegistry) ListAvailable() []mode.ModuleInfo {
	// Do not collapse a host's same-name package and native candidates.
	// Only the named-session control module actually overrides the base.
	out := mode.ModuleCandidates(r.base)
	if r.sessionExports != nil {
		out = slices.DeleteFunc(out, func(info mode.ModuleInfo) bool { return info.Name == "session" })
		out = append(out, mode.ModuleInfo{
			Name: "session", Kind: "native",
			Description: "Logical session controls (status, history, archive, restore, reset, close)",
		})
		slices.SortFunc(out, func(a, b mode.ModuleInfo) int { return strings.Compare(a.Name, b.Name) })
	}
	return out
}

// mcpSessionVM adapts *host.ModeVM (*mode.Session) for MCP execution:
//   - Binds one private, mutable host window for all turns and timers of this VM.
//   - Delegates SlotInspector and SlotRestorer directly to native *host.ModeVM (#76
//     mode.Session.InspectBindings & RestoreBindingWithContext).
//   - Installs a lightweight non-enumerable global `session` facade in named sessions
//     delegating to require("session") (leaving help(), require.available(), require.list(),
//     and _ / _n entirely to mode's native #76 builtins).
//   - Runs optional per-generation cleanup callbacks on Close with retry-safe tracking.
type mcpSessionVM struct {
	inner       *host.ModeVM
	cleanup     func() error
	baseReg     mode.ModuleRegistry
	hostCtxWrap func(context.Context) context.Context
	pathGuard   *pathguard.PathGuard
	initialCWD  string
	hasExecBG   bool
	hasFSDiff   bool
	bgCollector *receipts.Collector

	submitted           atomic.Bool
	mayHaveBGProcs      atomic.Bool
	mayHaveTouchedFiles atomic.Bool
	hadUnknownReceipt   atomic.Bool

	closeMu     sync.Mutex
	innerClosed bool
	bgReaped    bool
	cleanupDone bool
}

var _ host.ResumeMetadataProvider = (*mcpSessionVM)(nil)

type mcpVMBuildConfig struct {
	ModeOpts         mode.Options
	BaseRegistry     mode.ModuleRegistry
	HostCaps         hostcap.HostCaps
	BootstrapScripts []string
	Cleanup          func() error
	HostMgr          *host.Manager
	Spec             host.VMSpec
	PathGuard        *pathguard.PathGuard
	ProjectCtx       *projectctx.Context
	ConfineWorkDir   bool
	Scrubber         *secrets.SecretScrubber
	Approval         *approval.Engine
}

func newMCPSessionVM(ctx context.Context, cfg mcpVMBuildConfig) (*mcpSessionVM, error) {
	cleanup := cfg.Cleanup
	defer func() {
		if cleanup != nil {
			_ = cleanup()
		}
	}()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	hostMetaReg := unwrapHostBaseRegistry(cfg.BaseRegistry)
	overlay := &vmOverlayRegistry{
		base: cfg.BaseRegistry,
	}
	effectiveCaps := effectiveVMHostCaps(cfg.HostCaps, hostMetaReg)
	isNamed := !cfg.Spec.Ephemeral && cfg.HostMgr != nil
	if isNamed {
		hostCaps := effectiveCaps.Names()
		if hostCaps == nil {
			hostCaps = []string{}
		}
		modules := publicNativeModules(cfg.BaseRegistry)
		ctrl := cfg.HostMgr.SessionControl(cfg.Spec.Key)
		overlay.sessionExports = ctrl.ModuleExportsWithCapabilities(cfg.ModeOpts.InputLimits, hostCaps, modules)
		if cfg.ProjectCtx != nil || hasPublicDownstreamMCPModules(cfg.BaseRegistry) {
			overlay.sessionExports["status"] = wrapMCPSessionStatusFunc(
				ctrl,
				cfg.ModeOpts.InputLimits,
				hostCaps,
				modules,
				cfg.BaseRegistry,
				cfg.ProjectCtx,
				cfg.ConfineWorkDir,
				cfg.ModeOpts.Redact,
			)
		}
	}

	bgCollector := receipts.NewCollector(receipts.Options{
		MaxItems: 64,
		Redactor: cfg.Scrubber,
	})

	opts := cfg.ModeOpts
	var baseHostCtxWrap func(context.Context) context.Context
	if cfg.BaseRegistry != nil {
		opts.Modules = cfg.BaseRegistry
		cfg.Spec.BindWindow(&opts)
		baseHostCtxWrap = opts.WithHostContext
	}
	opts.WithHostContext = func(hctx context.Context) context.Context {
		if baseHostCtxWrap != nil {
			hctx = baseHostCtxWrap(hctx)
		}
		if cfg.Approval != nil && approval.FromContext(hctx) == nil {
			hctx = approval.WithEngine(hctx, cfg.Approval)
		}
		if receipts.FromContext(hctx) == nil {
			hctx = receipts.WithCollector(hctx, bgCollector)
		}
		return hctx
	}
	opts.Modules = overlay
	// Reserve 1 loaded-module slot for the built-in `session` control module so user code
	// reaching MaxModules cannot block session.archive()/restore()/reset()/close().
	if isNamed && opts.ModuleLimits.MaxModules > 0 {
		opts.ModuleLimits.MaxModules++
	}

	sess, err := mode.New(opts)
	if err != nil {
		return nil, err
	}

	initialCWD := strings.TrimSpace(cfg.Spec.CWD)
	if initialCWD == "" {
		initialCWD = strings.TrimSpace(cfg.Spec.InitialCWD)
	}
	if initialCWD == "" && cfg.PathGuard != nil {
		initialCWD = cfg.PathGuard.PrimaryRoot()
	}

	ok := false
	vm := &mcpSessionVM{
		inner:       host.NewModeVM(sess),
		cleanup:     cleanup,
		baseReg:     cfg.BaseRegistry,
		hostCtxWrap: baseHostCtxWrap,
		pathGuard:   cfg.PathGuard,
		initialCWD:  initialCWD,
		bgCollector: bgCollector,
	}
	cleanup = nil // ownership transferred to vm.Close()
	defer func() {
		if !ok {
			_ = vm.Close()
		}
	}()

	protectedGlobals := host.ProtectedGlobalsForRegistry(&vmOverlayRegistry{
		base:           hostMetaReg,
		sessionExports: overlay.sessionExports,
	})
	vm.inner = host.NewModeVMWithProtectedGlobals(sess, protectedGlobals)
	vm.hasExecBG = registryHasHostFuncs(hostMetaReg, "exec", "list", "stop")
	vm.hasFSDiff = effectiveCaps.HasFS() || registryHasHostFuncs(hostMetaReg, "fs", "diff")
	hasSessionDiff := overlay.sessionExports != nil && overlay.sessionExports["diff"] != nil
	hasSessionUndo := overlay.sessionExports != nil && overlay.sessionExports["undo"] != nil
	bootstrapScripts := resolveVMBootstrapScripts(cfg.BootstrapScripts, cfg.HostCaps, hostMetaReg)
	if err := vm.bootstrapSession(ctx, isNamed, hasSessionDiff, hasSessionUndo, bootstrapScripts); err != nil {
		return nil, err
	}
	ok = true
	return vm, nil
}

// publicNativeModules returns the sorted, deduplicated native module names
// exposed by reg's public catalog visibility (respecting AvailableLister when
// implemented so private/hidden modules are never leaked in session.status()).
func publicNativeModules(reg mode.ModuleRegistry) []string {
	if reg == nil {
		return []string{}
	}
	seen := make(map[string]struct{})
	out := []string{}
	for _, info := range mode.ModuleCandidates(reg) {
		if info.Kind != "native" || info.Name == "" {
			continue
		}
		if _, dup := seen[info.Name]; dup {
			continue
		}
		if mod, ok := reg.LookupNative(info.Name); !ok || mod == nil {
			continue
		}
		seen[info.Name] = struct{}{}
		out = append(out, info.Name)
	}
	slices.Sort(out)
	return out
}

// effectiveVMHostCaps returns the effective host capabilities actually mounted
// in reg for this VM generation. When reg carries authoritative hostcap build
// metadata it is used directly; for custom registries (or ModuleFactory results
// without hostcap metadata), declared capabilities are narrowed to the host
// modules actually mounted in reg without inferring write access from names.
func effectiveVMHostCaps(declared hostcap.HostCaps, reg mode.ModuleRegistry) hostcap.HostCaps {
	reg = unwrapHostBaseRegistry(reg)
	if reg == nil {
		return hostcap.HostCaps{}
	}
	if meta, ok := hostcap.BoundaryMetadataForRegistry(reg); ok {
		return meta.Caps.Normalize()
	}
	if builtinCaps, ok := hostcap.BuiltinHostCapsForRegistry(reg); ok {
		return builtinCaps.Normalize()
	}
	caps := declared.Normalize()
	if caps.IsEmpty() {
		return hostcap.HostCaps{}
	}
	if caps.HasFS() {
		// Without authoritative hostcap metadata, never infer FS write access
		// merely from a module or JS package named "fs": require a native "fs"
		// module, and narrow FSReadWrite to FSRead unless a mutating host func
		// is actually exported on that native module.
		mod, ok := reg.LookupNative("fs")
		if !ok || mod == nil {
			caps.FS = hostcap.FSNone
		} else if caps.FS == hostcap.FSReadWrite {
			hasWriteExport := false
			for _, name := range []string{"write", "writeFile", "edit", "remove", "rm", "mkdir"} {
				if _, exists := mod.Exports[name]; exists {
					hasWriteExport = true
					break
				}
			}
			if !hasWriteExport {
				caps.FS = hostcap.FSRead
			}
		}
	}
	if caps.Exec {
		if mod, ok := reg.LookupNative("exec"); !ok || mod == nil {
			caps.Exec = false
		}
	}
	if caps.Env {
		if mod, ok := reg.LookupNative("process"); !ok || mod == nil {
			caps.Env = false
		}
	}
	return caps.Normalize()
}

func (v *mcpSessionVM) ID() string {
	return v.inner.ID()
}

func (v *mcpSessionVM) Closed() bool {
	return v.inner.Closed()
}

func (v *mcpSessionVM) UnwrapVM() host.VM {
	return v.inner
}

func (v *mcpSessionVM) Close() error {
	v.closeMu.Lock()
	defer v.closeMu.Unlock()

	var errs []error
	if v.inner != nil && !v.innerClosed {
		if err := v.inner.Close(); err != nil {
			errs = append(errs, err)
		} else {
			v.innerClosed = true
		}
	}
	// After v.inner is closed (halting JS & timers so no new exec.start can fire),
	// reap any running background process trees bound to this VM's WindowState.
	if !v.bgReaped {
		if v.shouldReapBGProcs() {
			if err := v.reapBGProcs(); err != nil {
				errs = append(errs, err)
			} else {
				v.bgReaped = true
			}
		} else {
			v.bgReaped = true
		}
	}
	if v.cleanup != nil && !v.cleanupDone {
		if err := v.cleanup(); err != nil {
			errs = append(errs, err)
		} else {
			v.cleanupDone = true
		}
	}
	return errors.Join(errs...)
}

func (v *mcpSessionVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	v.submitted.Store(true)
	res, err := v.inner.Submit(ctx, req)
	v.observeTurnReceipts(ctx, res)
	return res, err
}

func (v *mcpSessionVM) observeTurnReceipts(ctx context.Context, res mode.Result) {
	if col := receipts.FromContext(ctx); col != nil {
		snap := col.Snapshot()
		if hasReceiptBGProcActivity(snap) {
			v.mayHaveBGProcs.Store(true)
		}
		if hasReceiptFileMutation(snap) {
			v.mayHaveTouchedFiles.Store(true)
		}
		if snap.Truncated || snap.Dropped > 0 {
			if v.hasExecBG {
				v.mayHaveBGProcs.Store(true)
			}
			if v.hasFSDiff {
				v.mayHaveTouchedFiles.Store(true)
			}
		}
		if snap.HasUnknownWrite {
			v.hadUnknownReceipt.Store(true)
		}
		if res.Status == mode.StatusTimeout || res.Status == mode.StatusInterrupted || res.Status == mode.StatusCanceled || res.StatePartial {
			for _, item := range snap.Items {
				if item.Mutating && (item.Status == receipts.StatusStarted || item.Status == receipts.StatusUnknown) {
					v.hadUnknownReceipt.Store(true)
					break
				}
			}
		}
	}
	if res.Status == mode.StatusTimeout || res.Status == mode.StatusInterrupted || res.Status == mode.StatusCanceled || res.StatePartial {
		if v.hasExecBG {
			v.mayHaveBGProcs.Store(true)
		}
		if v.hasFSDiff {
			v.mayHaveTouchedFiles.Store(true)
		}
	}
}

func (v *mcpSessionVM) shouldReapBGProcs() bool {
	if !v.hasExecBG || !v.submitted.Load() || v.hostCtxWrap == nil || v.baseReg == nil {
		return false
	}
	if v.mayHaveBGProcs.Load() {
		return true
	}
	if v.bgCollector != nil {
		bgSnap := v.bgCollector.Snapshot()
		if bgSnap.Truncated || bgSnap.Dropped > 0 || hasReceiptBGProcActivity(bgSnap) {
			return true
		}
	}
	return false
}

// reapBGProcs uses a tiny isolated throwaway mode.Session carrying ONLY this
// VM's native exec module and hostCtxWrap (with ModeYOLO bypass) so user JS
// mutations to globals/require or hard-interrupt closure of v.inner can never
// prevent deterministic reaping of background process trees.
func (v *mcpSessionVM) reapBGProcs() error {
	execMod, ok := v.baseReg.LookupNative("exec")
	if !ok || execMod == nil {
		return nil
	}
	helperReg := mode.NewStaticRegistry(nil)
	if err := helperReg.RegisterModule(mode.NativeModule{
		Name:    "exec",
		Exports: execMod.Exports,
	}); err != nil {
		return err
	}
	helperSess, err := mode.New(mode.Options{
		Modules: helperReg,
		WithHostContext: func(hctx context.Context) context.Context {
			hctx = v.hostCtxWrap(hctx)
			return approval.WithEngine(hctx, &approval.Engine{Mode: approval.ModeYOLO})
		},
	})
	if err != nil {
		return err
	}
	defer helperSess.Close()

	reapCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const reapJS = `
const exec = require("exec");
if (typeof exec.list === "function" && typeof exec.stop === "function") {
  const procs = await exec.list();
  const running = Array.isArray(procs) ? procs.filter(p => p && p.id && p.status === "running") : [];
  await Promise.all(running.map(p => exec.stop(p.id, { graceMs: 1500 }).catch(() => null)));
  running.length;
} else {
  0;
}
`
	_, err = helperSess.Submit(reapCtx, mode.Request{
		Code:     reapJS,
		Internal: true,
		Timeout:  5 * time.Second,
	})
	return err
}

// ResumeMetadata implements host.ResumeMetadataProvider so archiving a named
// MCP session captures TouchedFiles (for on-disk reconciliation), running
// background process count (terminated at archive time), and unknown-write flags.
func (v *mcpSessionVM) ResumeMetadata(ctx context.Context) host.ResumeMetadata {
	if v == nil || !v.submitted.Load() {
		return host.ResumeMetadata{}
	}
	var bgSnap receipts.TurnSummary
	if v.bgCollector != nil {
		bgSnap = v.bgCollector.Snapshot()
	}
	needDiff := v.hasFSDiff && v.hostCtxWrap != nil && v.baseReg != nil &&
		(v.mayHaveTouchedFiles.Load() || bgSnap.Truncated || bgSnap.Dropped > 0 || hasReceiptFileMutation(bgSnap))
	needBG := v.hasExecBG && v.hostCtxWrap != nil && v.baseReg != nil &&
		(v.mayHaveBGProcs.Load() || bgSnap.Truncated || bgSnap.Dropped > 0 || hasReceiptBGProcActivity(bgSnap))
	hadUnknown := v.hadUnknownReceipt.Load() || bgSnap.HasUnknownWrite

	meta := host.ResumeMetadata{
		HadUnknownReceipts: hadUnknown,
	}
	if !needDiff && !needBG {
		return meta
	}

	// Prefer direct Go access to this VM's bound WindowState via host's shared
	// canonical resume-metadata builder so archive reconciliation uses exact
	// (HasRootIndex, RootIndex, Path, LastWrittenHash) identities matching
	// host.Manager's vmWindow without duplicating entries or conflating cd()-relative
	// display paths with PrimaryRoot.
	if ws := hostcap.WindowStateFromContext(v.hostCtxWrap(context.Background())); ws != nil {
		var visited []string
		if strings.TrimSpace(v.initialCWD) != "" {
			visited = []string{v.initialCWD}
		}
		wsMeta := host.ResumeMetadataFromWindowState(ctx, ws, v.pathGuard, visited)
		if needDiff {
			meta.TouchedFiles = wsMeta.TouchedFiles
		}
		if needBG {
			meta.HadRunningBGProcs = wsMeta.HadRunningBGProcs
		}
		return meta
	}

	helperReg := mode.NewStaticRegistry(nil)
	if needDiff {
		if fsMod, ok := v.baseReg.LookupNative("fs"); ok && fsMod != nil {
			_ = helperReg.RegisterModule(mode.NativeModule{Name: "fs", Exports: fsMod.Exports})
		} else {
			needDiff = false
		}
	}
	if needBG {
		if execMod, ok := v.baseReg.LookupNative("exec"); ok && execMod != nil {
			_ = helperReg.RegisterModule(mode.NativeModule{Name: "exec", Exports: execMod.Exports})
		} else {
			needBG = false
		}
	}
	if !needDiff && !needBG {
		return meta
	}

	helperSess, err := mode.New(mode.Options{
		Modules: helperReg,
		WithHostContext: func(hctx context.Context) context.Context {
			hctx = v.hostCtxWrap(hctx)
			return approval.WithEngine(hctx, &approval.Engine{Mode: approval.ModeYOLO})
		},
	})
	if err != nil {
		return meta
	}
	defer helperSess.Close()

	if ctx == nil {
		ctx = context.Background()
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	res, err := helperSess.Submit(inspectCtx, mode.Request{
		Code: `
const out = { files: [], runningBG: 0 };
if (inputs.needDiff) {
  const diffs = await require("fs").diff();
  if (Array.isArray(diffs)) {
    for (const d of diffs) {
      if (d && typeof d.path === "string") {
        out.files.push({
          path: d.path,
          change_type: typeof d.change_type === "string" ? d.change_type : "modified",
          external_drift: Boolean(d.external_drift),
        });
      }
    }
  }
}
if (inputs.needBG) {
  const procs = await require("exec").list();
  if (Array.isArray(procs)) {
    for (const p of procs) {
      if (p && p.status === "running") out.runningBG++;
    }
  }
}
out;
`,
		Inputs:   map[string]any{"needDiff": needDiff, "needBG": needBG},
		Internal: true,
		Timeout:  3 * time.Second,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		return meta
	}

	payload, ok := res.Value.(map[string]any)
	if !ok {
		return meta
	}
	if n, ok := toIntFromAny(payload["runningBG"]); ok && n > 0 {
		meta.HadRunningBGProcs = n
	}
	if rawFiles, ok := payload["files"].([]any); ok && len(rawFiles) > 0 {
		meta.TouchedFiles = make([]host.PersistedFileState, 0, len(rawFiles))
		for _, elem := range rawFiles {
			row, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			p, _ := row["path"].(string)
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			changeType, _ := row["change_type"].(string)
			extDrift, _ := row["external_drift"].(bool)
			lastHash := ""
			if changeType != "deleted" && !extDrift {
				if h, hErr := safeHashTouchedFile(p, v.initialCWD, v.pathGuard); hErr == nil {
					lastHash = h
				}
			}
			meta.TouchedFiles = append(meta.TouchedFiles, host.PersistedFileState{
				Path:            p,
				LastWrittenHash: lastHash,
				ChangeType:      changeType,
			})
		}
	}
	return meta
}

// persistedArchivePath returns a stable, collision-free path identity for
// host.PersistedFileState: PrimaryRoot-relative slash path when canonicalAbs
// lies inside PrimaryRoot (preserving confinement privacy and avoiding cd()
// ambiguity), or canonical absolute path for secondary/unconfined workdirs.
func persistedArchivePath(canonicalAbs, displayPath, activeCWD string, guard *pathguard.PathGuard) string {
	abs := strings.TrimSpace(canonicalAbs)
	if abs == "" {
		disp := strings.TrimSpace(displayPath)
		if disp == "" {
			return ""
		}
		if filepath.IsAbs(disp) {
			abs = filepath.Clean(disp)
		} else if base := strings.TrimSpace(activeCWD); base != "" {
			if guard != nil {
				if resolved, _, _, err := guard.ResolvePathFrom(base, disp, false); err == nil {
					abs = filepath.Clean(resolved)
				}
			}
			if abs == "" {
				abs = filepath.Clean(filepath.Join(base, filepath.FromSlash(disp)))
			}
		} else {
			return filepath.ToSlash(disp)
		}
	}
	cleanAbs := filepath.Clean(abs)
	if guard != nil {
		if root := strings.TrimSpace(guard.PrimaryRoot()); root != "" {
			if rel, err := filepath.Rel(root, cleanAbs); err == nil && rel != "" && rel != "." &&
				rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
				return filepath.ToSlash(rel)
			}
		}
	}
	return filepath.ToSlash(cleanAbs)
}

func registryHasHostFuncs(reg mode.ModuleRegistry, modName string, fnNames ...string) bool {
	if reg == nil {
		return false
	}
	mod, ok := reg.LookupNative(modName)
	if !ok || mod == nil || len(mod.Exports) == 0 {
		return false
	}
	for _, fnName := range fnNames {
		fn, ok := mod.Exports[fnName].(*mode.HostFunc)
		if !ok || fn == nil {
			return false
		}
	}
	return true
}

func wrapMCPSessionStatusFunc(
	ctrl *host.SessionControl,
	limits mode.InputLimits,
	hostCaps []string,
	modules []string,
	baseReg mode.ModuleRegistry,
	projectCtx *projectctx.Context,
	confined bool,
	redact func(string) string,
) *mode.HostFunc {
	summaryDoc, detailDoc := host.SessionHelp("status")
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name:        "session.status",
		Description: summaryDoc,
		Detail:      detailDoc,
	}, func(_ context.Context, _ []any) (any, error) {
		st, err := ctrl.Status()
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(st)
		if err != nil {
			return nil, err
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		if limits.MaxDepth == 1 {
			delete(out, "background_activity")
			delete(out, "last_reconcile")
		} else {
			out["host_caps"] = slices.Clone(hostCaps)
			out["modules"] = slices.Clone(modules)
		}
		allowNested := limits.MaxDepth <= 0 || limits.MaxDepth >= 3
		if projectCtx != nil {
			liveCtx := projectCtx
			if strings.TrimSpace(st.CWD) != "" {
				liveCtx = projectCtx.ForSubdir(st.CWD)
			}
			if hint := strings.TrimSpace(liveCtx.MCPSummary()); hint != "" {
				if redact != nil {
					hint = redact(hint)
				}
				out["project_context_hint"] = hint
			}
			if allowNested {
				if compact := compactProjectContextForStatus(liveCtx, confined, redact); len(compact) > 0 {
					out["project_context"] = compact
				}
			}
		}
		if allowNested {
			if sources := inspectDownstreamSources(baseReg); len(sources) > 0 {
				out["downstream_sources"] = downstreamSourcesToJSList(sources, redact)
			}
		}
		return out, nil
	})
}

func toIntFromAny(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

// safeHashTouchedFile computes a bounded SHA-256 hex digest of a regular file
// while validating PathGuard read rules, rejecting symlink/reparse hops below
// the workspace root, and checking os.SameFile against TOCTOU swaps.
func safeHashTouchedFile(rawPath, baseDir string, guard *pathguard.PathGuard) (string, error) {
	const maxHashBytes = 64 * 1024 * 1024
	base := strings.TrimSpace(baseDir)
	if guard != nil && strings.TrimSpace(guard.PrimaryRoot()) != "" {
		base = guard.PrimaryRoot()
	}

	targetAbs := rawPath
	if !filepath.IsAbs(targetAbs) && base != "" {
		targetAbs = filepath.Join(base, filepath.FromSlash(rawPath))
	}
	if guard != nil {
		absPath, dispPath, hops, err := guard.ResolvePathFrom(base, rawPath, false)
		if err != nil {
			return "", err
		}
		if hasDisallowedReconcileHop(hops, base) {
			return "", errors.New("symlink rejected")
		}
		if err := guard.CheckOperationWithHops(pathguard.PathOpRead, rawPath, absPath, dispPath, hops); err != nil {
			return "", err
		}
		targetAbs = absPath
	}

	lfi, err := os.Lstat(targetAbs)
	if err != nil || !lfi.Mode().IsRegular() || lfi.Size() > maxHashBytes {
		return "", errors.New("not a hashable regular file")
	}
	f, err := os.Open(targetAbs)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) || fi.Size() > maxHashBytes {
		return "", errors.New("file changed during hash")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxHashBytes+1))
	if err != nil || n > maxHashBytes {
		return "", errors.New("hash limit exceeded")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hasDisallowedReconcileHop(hops []string, canonBase string) bool {
	if len(hops) == 0 {
		return false
	}
	cleanBase := filepath.Clean(canonBase)
	isStrictAncestor := func(ancestor, descendant string) bool {
		if ancestor == "" || descendant == "" || samePathForHop(ancestor, descendant) {
			return false
		}
		rel, err := filepath.Rel(ancestor, descendant)
		return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
	}
	for _, hop := range hops {
		if cleanBase == "" {
			return true
		}
		cleanHop := filepath.Clean(hop)
		if isStrictAncestor(cleanHop, cleanBase) {
			continue
		}
		if evalHop, err1 := filepath.EvalSymlinks(cleanHop); err1 == nil {
			if evalParent, err2 := filepath.EvalSymlinks(filepath.Dir(cleanHop)); err2 == nil &&
				isStrictAncestor(filepath.Clean(evalHop), cleanBase) &&
				isStrictAncestor(filepath.Clean(evalParent), cleanBase) {
				continue
			}
		}
		return true
	}
	return false
}

func samePathForHop(a, b string) bool {
	ca := filepath.ToSlash(filepath.Clean(a))
	cb := filepath.ToSlash(filepath.Clean(b))
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// InspectSlots delegates directly to host.ModeVM (native mode.Session.InspectBindings).
func (v *mcpSessionVM) InspectSlots(ctx context.Context) ([]host.SlotEntry, error) {
	return v.inner.InspectSlots(ctx)
}

// RestoreSlots delegates directly to host.ModeVM (native mode.Session.RestoreBindingWithContext).
func (v *mcpSessionVM) RestoreSlots(ctx context.Context, values map[string]json.RawMessage) (host.RestoreReport, error) {
	return v.inner.RestoreSlots(ctx, values)
}

func (v *mcpSessionVM) bootstrapSession(ctx context.Context, isNamed, hasSessionDiff, hasSessionUndo bool, hostScripts []string) error {
	if isNamed {
		script := mcpSessionGlobalBootstrapJS
		switch {
		case hasSessionDiff && hasSessionUndo:
			script = mcpSessionGlobalWithDiffUndoBootstrapJS
		case hasSessionDiff:
			script = mcpSessionGlobalWithDiffBootstrapJS
		}
		if err := v.runBootstrapScript(ctx, script); err != nil {
			return fmt.Errorf("mcpserver: bootstrap session global: %w", err)
		}
	}
	var nonEmpty []string
	for _, script := range hostScripts {
		if strings.TrimSpace(script) != "" {
			nonEmpty = append(nonEmpty, script)
		}
	}
	if len(nonEmpty) == 0 {
		return nil
	}
	before, err := v.snapshotGlobalNames(ctx)
	if err != nil {
		return fmt.Errorf("mcpserver: inspect pre-bootstrap globals: %w", err)
	}
	for _, script := range nonEmpty {
		if err := v.runBootstrapScript(ctx, script); err != nil {
			return fmt.Errorf("mcpserver: bootstrap host globals: %w", err)
		}
	}
	after, err := v.snapshotGlobalNames(ctx)
	if err != nil {
		return fmt.Errorf("mcpserver: inspect post-bootstrap globals: %w", err)
	}
	var added []string
	for name := range after {
		if _, existed := before[name]; !existed {
			added = append(added, name)
		}
	}
	if len(added) > 0 {
		slices.Sort(added)
		v.inner.AddProtectedGlobals(added...)
	}
	return nil
}

func (v *mcpSessionVM) snapshotGlobalNames(ctx context.Context) (map[string]struct{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := v.inner.Submit(ctx, mode.Request{
		Code:     `Object.getOwnPropertyNames(globalThis)`,
		Internal: true,
	})
	if err != nil {
		return nil, err
	}
	names := make(map[string]struct{})
	if !res.Truncated {
		if arr, ok := res.Value.([]any); ok {
			for _, item := range arr {
				if s, ok := item.(string); ok {
					names[s] = struct{}{}
				}
			}
			return names, nil
		}
	}
	// Fallback when a tiny MaxResultBytes truncated the full array: read in small pages.
	const pageSize = 8
	for offset := 0; ; offset += pageSize {
		pageRes, pageErr := v.inner.Submit(ctx, mode.Request{
			Code:     `Object.getOwnPropertyNames(globalThis).slice(inputs.offset, inputs.offset + inputs.limit)`,
			Inputs:   map[string]any{"offset": offset, "limit": pageSize},
			Internal: true,
		})
		if pageErr != nil {
			return nil, pageErr
		}
		arr, ok := pageRes.Value.([]any)
		if !ok || len(arr) == 0 {
			break
		}
		for _, item := range arr {
			if s, ok := item.(string); ok {
				names[s] = struct{}{}
			}
		}
		if len(arr) < pageSize {
			break
		}
	}
	return names, nil
}

// runBootstrapScript silently executes VM bootstrap scripts without incrementing
// turn_seq or populating _ / _<n> / _error.
func (v *mcpSessionVM) runBootstrapScript(ctx context.Context, code string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := v.inner.Submit(ctx, mode.Request{
		Code:     code,
		Internal: true,
	})
	return err
}

func resolveVMBootstrapScripts(explicit []string, caps hostcap.HostCaps, reg mode.ModuleRegistry) []string {
	if len(explicit) > 0 {
		out := make([]string, 0, len(explicit))
		for _, s := range explicit {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	}
	if caps.IsEmpty() || reg == nil {
		return nil
	}
	return hostcap.BootstrapScriptsForRegistry(reg)
}

// mcpSessionGlobalBootstrapJS installs a non-enumerable `globalThis.session` facade
// capturing the immutable bootstrap `require` reference and lazily resolving
// `require("session")` on first use. Because it ends as a statement block (no value),
// it does not populate `_` / `_n` turn result history or enter the slots table.
const mcpSessionGlobalBootstrapJS = `{
  const __doroReq = globalThis.require;
  if (typeof globalThis.session === "undefined" && typeof __doroReq === "function") {
    const __getSess = function() { return __doroReq("session"); };
    const __facade = {
      archive: function() { return __getSess().archive(); },
      restore: function() {
        const s = __getSess();
        return arguments.length === 0 ? s.restore() : s.restore(arguments[0]);
      },
      history: function() {
        const s = __getSess();
        return arguments.length === 0 ? s.history() : s.history(arguments[0]);
      },
      status: function() { return __getSess().status(); },
      reset: function() { return __getSess().reset(); },
      close: function() { return __getSess().close(); }
    };
    Object.defineProperty(globalThis, "session", {
      value: __facade,
      writable: true,
      enumerable: false,
      configurable: true
    });
  }
}`

const mcpSessionGlobalWithDiffBootstrapJS = `{
  const __doroReq = globalThis.require;
  if (typeof globalThis.session === "undefined" && typeof __doroReq === "function") {
    const __getSess = function() { return __doroReq("session"); };
    const __facade = {
      archive: function() { return __getSess().archive(); },
      restore: function() {
        const s = __getSess();
        return arguments.length === 0 ? s.restore() : s.restore(arguments[0]);
      },
      history: function() {
        const s = __getSess();
        return arguments.length === 0 ? s.history() : s.history(arguments[0]);
      },
      status: function() { return __getSess().status(); },
      reset: function() { return __getSess().reset(); },
      close: function() { return __getSess().close(); },
      diff: function() {
        const s = __getSess();
        return arguments.length === 0 ? s.diff() : s.diff(arguments[0]);
      }
    };
    Object.defineProperty(globalThis, "session", {
      value: __facade,
      writable: true,
      enumerable: false,
      configurable: true
    });
  }
}`

const mcpSessionGlobalWithDiffUndoBootstrapJS = `{
  const __doroReq = globalThis.require;
  if (typeof globalThis.session === "undefined" && typeof __doroReq === "function") {
    const __getSess = function() { return __doroReq("session"); };
    const __facade = {
      archive: function() { return __getSess().archive(); },
      restore: function() {
        const s = __getSess();
        return arguments.length === 0 ? s.restore() : s.restore(arguments[0]);
      },
      history: function() {
        const s = __getSess();
        return arguments.length === 0 ? s.history() : s.history(arguments[0]);
      },
      status: function() { return __getSess().status(); },
      reset: function() { return __getSess().reset(); },
      close: function() { return __getSess().close(); },
      diff: function() {
        const s = __getSess();
        return arguments.length === 0 ? s.diff() : s.diff(arguments[0]);
      },
      undo: function() {
        const s = __getSess();
        return arguments.length === 0 ? s.undo() : s.undo(arguments[0]);
      }
    };
    Object.defineProperty(globalThis, "session", {
      value: __facade,
      writable: true,
      enumerable: false,
      configurable: true
    });
  }
}`
