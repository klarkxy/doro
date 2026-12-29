package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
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
	inner   *host.ModeVM
	cleanup func() error

	closeMu     sync.Mutex
	innerClosed bool
	cleanupDone bool
}

type mcpVMBuildConfig struct {
	ModeOpts         mode.Options
	BaseRegistry     mode.ModuleRegistry
	HostCaps         hostcap.HostCaps
	BootstrapScripts []string
	Cleanup          func() error
	HostMgr          *host.Manager
	Spec             host.VMSpec
}

func newMCPSessionVM(ctx context.Context, cfg mcpVMBuildConfig) (*mcpSessionVM, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			if cfg.Cleanup != nil {
				_ = cfg.Cleanup()
			}
			return nil, err
		}
	}

	overlay := &vmOverlayRegistry{
		base: cfg.BaseRegistry,
	}
	isNamed := !cfg.Spec.Ephemeral && cfg.HostMgr != nil
	if isNamed {
		hostCaps := cfg.HostCaps.Normalize().Names()
		if hostCaps == nil {
			hostCaps = []string{}
		}
		modules := []string{}
		if cfg.BaseRegistry != nil {
			if native := cfg.BaseRegistry.ListNative(); len(native) > 0 {
				modules = slices.Clone(native)
			}
		}
		overlay.sessionExports = cfg.HostMgr.SessionControl(cfg.Spec.Key).ModuleExportsWithCapabilities(cfg.ModeOpts.InputLimits, hostCaps, modules)
	}

	opts := cfg.ModeOpts
	if cfg.BaseRegistry != nil {
		opts.Modules = cfg.BaseRegistry
		cfg.Spec.BindWindow(&opts)
	}
	opts.Modules = overlay
	// Reserve 1 loaded-module slot for the built-in `session` control module so user code
	// reaching MaxModules cannot block session.archive()/restore()/reset()/close().
	if isNamed && opts.ModuleLimits.MaxModules > 0 {
		opts.ModuleLimits.MaxModules++
	}

	sess, err := mode.New(opts)
	if err != nil {
		if cfg.Cleanup != nil {
			_ = cfg.Cleanup()
		}
		return nil, err
	}

	ok := false
	vm := &mcpSessionVM{
		inner:   host.NewModeVM(sess),
		cleanup: cfg.Cleanup,
	}
	defer func() {
		if !ok {
			_ = vm.Close()
		}
	}()

	vm.inner = host.NewModeVMWithProtectedGlobals(sess, host.ProtectedGlobalsForRegistry(overlay))
	bootstrapScripts := resolveVMBootstrapScripts(cfg.BootstrapScripts, cfg.HostCaps, cfg.BaseRegistry)
	if err := vm.bootstrapSession(ctx, isNamed, bootstrapScripts); err != nil {
		return nil, err
	}
	ok = true
	return vm, nil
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
	return v.inner.Submit(ctx, req)
}

// InspectSlots delegates directly to host.ModeVM (native mode.Session.InspectBindings).
func (v *mcpSessionVM) InspectSlots(ctx context.Context) ([]host.SlotEntry, error) {
	return v.inner.InspectSlots(ctx)
}

// RestoreSlots delegates directly to host.ModeVM (native mode.Session.RestoreBindingWithContext).
func (v *mcpSessionVM) RestoreSlots(ctx context.Context, values map[string]json.RawMessage) (host.RestoreReport, error) {
	return v.inner.RestoreSlots(ctx, values)
}

func (v *mcpSessionVM) bootstrapSession(ctx context.Context, isNamed bool, hostScripts []string) error {
	if isNamed {
		if err := v.runBootstrapScript(ctx, mcpSessionGlobalBootstrapJS); err != nil {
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
