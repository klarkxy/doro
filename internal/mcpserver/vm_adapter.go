package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

const (
	// internalInspectModulePrefix prefixes a per-VM random native module name that is
	// ONLY resolvable while mcpSessionVM.InspectSlots is executing an idle internal turn.
	// It is never listed in ListNative() and never accessible to user code.
	internalInspectModulePrefix = "__doro_mcp_inspect_"

	maxSnapshotInspectNodes = 10000
	maxSnapshotInspectDepth = 64
)

// vmOverlayRegistry wraps an optional base ModuleRegistry, exposes an optional per-session
// native module (such as "session") without mutating the shared base registry, and supports
// an invisible, gated internal bridge active only during idle SlotInspector turns.
type vmOverlayRegistry struct {
	base           mode.ModuleRegistry
	sessionExports map[string]any

	inspectModName string
	inspectActive  *atomic.Bool
	inspectExports map[string]any
}

func (r *vmOverlayRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if r.inspectActive != nil && r.inspectActive.Load() && name == r.inspectModName {
		return &mode.NativeModule{Name: r.inspectModName, Exports: r.inspectExports}, true
	}
	if r.sessionExports != nil && name == "session" {
		return &mode.NativeModule{Name: "session", Exports: r.sessionExports}, true
	}
	if r.base != nil {
		return r.base.LookupNative(name)
	}
	return nil, false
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

// mcpSessionVM adapts *mode.Session to host.VM, host.SlotInspector, and host.SlotRestorer.
//
// Responsibilities:
//   - Injects VMSpec.CWD via preset.WithCWD on every Submit so fs/exec respect per-session CWD.
//   - Bootstraps named-session `session.*` globals and read-only fallback `help()`,
//     `require.available()`, and `require.list()` only when not already provided by `mode`.
//   - Implements SlotInspector and SlotRestorer (delegating to native *mode.Session methods
//     when available, or safely inspecting/restoring globalThis user bindings otherwise).
//   - Runs optional per-generation cleanup callbacks on Close.
type mcpSessionVM struct {
	inner         *mode.Session
	cleanup       func() error
	cwd           string
	isNamed       bool
	hasNativeRest bool

	baselineKeys []string

	inspectModName string
	inspectActive  atomic.Bool
	inspectMu      sync.Mutex
	inspectSink    []host.SlotEntry

	inSubmit  atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

type mcpVMBuildConfig struct {
	ModeOpts       mode.Options
	BaseRegistry   mode.ModuleRegistry
	Cleanup        func() error
	HostMgr        *host.Manager
	Spec           host.VMSpec
	VirtualModules []string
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

	var rawNonce [16]byte
	if _, err := rand.Read(rawNonce[:]); err != nil {
		if cfg.Cleanup != nil {
			_ = cfg.Cleanup()
		}
		return nil, fmt.Errorf("mcpserver: generate VM inspect nonce: %w", err)
	}
	inspectModName := internalInspectModulePrefix + hex.EncodeToString(rawNonce[:])

	vm := &mcpSessionVM{
		cleanup:        cfg.Cleanup,
		cwd:            strings.TrimSpace(cfg.Spec.CWD),
		isNamed:        !cfg.Spec.Ephemeral,
		inspectModName: inspectModName,
	}

	overlay := &vmOverlayRegistry{
		base:           cfg.BaseRegistry,
		inspectModName: inspectModName,
		inspectActive:  &vm.inspectActive,
		inspectExports: map[string]any{
			"record": mode.NewFunc("mcp_inspect.record", vm.handleInspectRecord),
		},
	}
	if !cfg.Spec.Ephemeral && cfg.HostMgr != nil {
		overlay.sessionExports = host.SessionModuleExports(cfg.HostMgr, cfg.Spec.Key)
	}

	opts := cfg.ModeOpts
	opts.Modules = overlay

	inner, err := mode.New(opts)
	if err != nil {
		if cfg.Cleanup != nil {
			_ = cfg.Cleanup()
		}
		return nil, err
	}
	vm.inner = inner
	_, vm.hasNativeRest = any(inner).(host.SlotRestorer)

	available := collectAvailableModuleNames(overlay, cfg.VirtualModules)
	if err := vm.bootstrap(ctx, available); err != nil {
		_ = vm.Close()
		return nil, fmt.Errorf("mcpserver: bootstrap VM: %w", err)
	}
	return vm, nil
}

func collectAvailableModuleNames(reg mode.ModuleRegistry, virtualModules []string) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(name string) {
		n := strings.TrimSpace(name)
		if n == "" || strings.HasPrefix(n, internalInspectModulePrefix) {
			return
		}
		if _, ok := seen[n]; ok {
			return
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	if reg != nil {
		for _, n := range reg.ListNative() {
			add(n)
		}
	}
	for _, n := range virtualModules {
		add(n)
	}
	slices.Sort(out)
	return out
}

func (v *mcpSessionVM) ID() string {
	return v.inner.ID()
}

func (v *mcpSessionVM) Closed() bool {
	return v.inner.Closed()
}

func (v *mcpSessionVM) Close() error {
	v.closeOnce.Do(func() {
		var errs []error
		if v.inner != nil {
			if err := v.inner.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if v.cleanup != nil {
			if err := v.cleanup(); err != nil {
				errs = append(errs, err)
			}
		}
		v.closeErr = errors.Join(errs...)
	})
	return v.closeErr
}

func (v *mcpSessionVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if v.cwd != "" {
		ctx = preset.WithCWD(ctx, v.cwd)
	}
	v.inSubmit.Store(true)
	defer v.inSubmit.Store(false)
	return v.inner.Submit(ctx, req)
}

func (v *mcpSessionVM) bootstrap(ctx context.Context, available []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if available == nil {
		available = []string{}
	}
	res, err := v.inner.Submit(ctx, mode.Request{
		Code: mcpVMBootstrapJS,
		Inputs: map[string]any{
			"available":      available,
			"isNamed":        v.isNamed,
			"nativeRestorer": v.hasNativeRest,
		},
	})
	if err != nil {
		return err
	}
	if list, ok := res.Value.([]any); ok {
		keys := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok && s != "" {
				keys = append(keys, s)
			}
		}
		v.baselineKeys = keys
	}
	return nil
}

func (v *mcpSessionVM) handleInspectRecord(_ context.Context, args []any) (any, error) {
	if !v.inspectActive.Load() {
		return nil, errors.New("internal inspect hook is inactive")
	}
	if len(args) == 0 {
		return nil, nil
	}
	rawStr, ok := args[0].(string)
	if !ok || rawStr == "" {
		return nil, nil
	}
	var entry host.SlotEntry
	if err := json.Unmarshal([]byte(rawStr), &entry); err != nil {
		return nil, err
	}
	v.inspectMu.Lock()
	v.inspectSink = append(v.inspectSink, entry)
	v.inspectMu.Unlock()
	return true, nil
}

// InspectSlots implements host.SlotInspector. If the underlying *mode.Session natively
// implements SlotInspector, it delegates directly; otherwise it safely inspects own
// globalThis user bindings without triggering custom getters or hitting MaxResultBytes.
func (v *mcpSessionVM) InspectSlots(ctx context.Context) ([]host.SlotEntry, error) {
	if insp, ok := any(v.inner).(host.SlotInspector); ok {
		return insp.InspectSlots(ctx)
	}
	if v.inner == nil || v.inner.Closed() {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	v.inspectMu.Lock()
	v.inspectSink = nil
	v.inspectMu.Unlock()

	v.inspectActive.Store(true)
	defer func() {
		v.inspectActive.Store(false)
	}()

	baseline := v.baselineKeys
	if baseline == nil {
		baseline = []string{}
	}
	_, err := v.inner.Submit(ctx, mode.Request{
		Code: mcpInspectSlotsJS,
		Inputs: map[string]any{
			"modName":     v.inspectModName,
			"baseline":    baseline,
			"maxVarBytes": host.DefaultMaxVarSnapshotBytes,
			"maxNodes":    maxSnapshotInspectNodes,
			"maxDepth":    maxSnapshotInspectDepth,
		},
	})
	if err != nil {
		return nil, err
	}

	v.inspectMu.Lock()
	entries := slices.Clone(v.inspectSink)
	v.inspectSink = nil
	v.inspectMu.Unlock()
	return entries, nil
}

// RestoreSlots implements host.SlotRestorer. If the underlying *mode.Session natively
// implements SlotRestorer, it delegates directly. Otherwise:
//   - When called from inside an active JS turn (`await session.restore()`), it validates
//     binding names and JSON payloads so Manager returns RestoreReport.Values and the JS
//     session.restore wrapper applies them directly onto globalThis in-turn.
//   - When called externally on an idle VM, it restores bindings directly onto globalThis
//     via an internal Submit turn.
func (v *mcpSessionVM) RestoreSlots(ctx context.Context, values map[string]json.RawMessage) (host.RestoreReport, error) {
	if rest, ok := any(v.inner).(host.SlotRestorer); ok {
		return rest.RestoreSlots(ctx, values)
	}
	if v.inner == nil || v.inner.Closed() {
		return host.RestoreReport{Restored: []string{}}, mode.ErrClosed
	}
	if len(values) == 0 {
		return host.RestoreReport{Restored: []string{}}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return host.RestoreReport{}, err
	}

	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)

	valid := make(map[string]string, len(names))
	var validNames []string
	var skipped []host.SkippedBinding
	for _, name := range names {
		if !isSafeJSBindingName(name) {
			skipped = append(skipped, host.SkippedBinding{
				Name:   name,
				Reason: "invalid or reserved JavaScript binding name",
			})
			continue
		}
		raw := values[name]
		if len(raw) == 0 || !json.Valid(raw) {
			skipped = append(skipped, host.SkippedBinding{
				Name:   name,
				Reason: "invalid JSON snapshot payload",
			})
			continue
		}
		valid[name] = string(raw)
		validNames = append(validNames, name)
	}
	if len(validNames) == 0 {
		return host.RestoreReport{Restored: []string{}, Skipped: skipped}, nil
	}

	// If we are inside an active JS Submit (e.g. `await session.restore()`), avoid reentrant
	// inner.Submit (which would return ErrBusy); return validNames as Restored so Manager
	// populates RestoreReport.Values and our JS wrapper binds them onto globalThis.
	if v.inSubmit.Load() {
		return host.RestoreReport{
			Restored: validNames,
			Skipped:  skipped,
		}, nil
	}

	// Idle VM external restore: apply directly onto globalThis via an internal Submit.
	res, err := v.inner.Submit(ctx, mode.Request{
		Code: mcpRestoreSlotsJS,
		Inputs: map[string]any{
			"entries": valid,
		},
	})
	if err != nil {
		return host.RestoreReport{}, err
	}
	rep := host.RestoreReport{
		Restored: []string{},
		Skipped:  skipped,
	}
	if m, ok := res.Value.(map[string]any); ok {
		if rList, ok := m["restored"].([]any); ok {
			for _, item := range rList {
				if s, ok := item.(string); ok && s != "" {
					rep.Restored = append(rep.Restored, s)
				}
			}
		}
		if sList, ok := m["skipped"].([]any); ok {
			for _, item := range sList {
				if sm, ok := item.(map[string]any); ok {
					name, _ := sm["name"].(string)
					reason, _ := sm["reason"].(string)
					if name != "" {
						rep.Skipped = append(rep.Skipped, host.SkippedBinding{
							Name:   name,
							Reason: reason,
						})
					}
				}
			}
		}
	}
	slices.Sort(rep.Restored)
	return rep, nil
}

var reservedJSBindingNames = map[string]struct{}{
	"__proto__": {}, "prototype": {}, "constructor": {},
	"globalThis": {}, "require": {}, "session": {}, "help": {}, "console": {},
	"inputs": {}, "undefined": {}, "NaN": {}, "Infinity": {}, "eval": {}, "arguments": {},
	"break": {}, "case": {}, "catch": {}, "class": {}, "const": {}, "continue": {},
	"debugger": {}, "default": {}, "delete": {}, "do": {}, "else": {}, "enum": {},
	"export": {}, "extends": {}, "false": {}, "finally": {}, "for": {}, "function": {},
	"if": {}, "import": {}, "in": {}, "instanceof": {}, "new": {}, "null": {},
	"return": {}, "super": {}, "switch": {}, "this": {}, "throw": {}, "true": {},
	"try": {}, "typeof": {}, "var": {}, "void": {}, "while": {}, "with": {}, "yield": {},
	"let": {}, "static": {}, "implements": {}, "interface": {}, "package": {},
	"private": {}, "protected": {}, "public": {}, "await": {},
}

func isSafeJSBindingName(name string) bool {
	if name == "" {
		return false
	}
	if _, bad := reservedJSBindingNames[name]; bad {
		return false
	}
	if strings.HasPrefix(name, "__doro_") {
		return false
	}
	for i, r := range name {
		if i == 0 {
			if r != '_' && r != '$' && !unicode.IsLetter(r) {
				return false
			}
		} else {
			if r != '_' && r != '$' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				return false
			}
		}
	}
	return true
}

const mcpVMBootstrapJS = `(function() {
  const availableList = Array.isArray(inputs.available) ? inputs.available.slice() : [];
  const isNamed = !!inputs.isNamed;
  const nativeRestorer = !!inputs.nativeRestorer;
  const loadedModules = new Set();

  function applyRestoredValues(rep) {
    if (!rep || typeof rep !== "object" || nativeRestorer) {
      return rep;
    }
    const vals = rep.values;
    if (!vals || typeof vals !== "object") {
      return rep;
    }
    const restoredIn = Array.isArray(rep.restored) ? rep.restored.slice() : [];
    const skipped = Array.isArray(rep.skipped) ? rep.skipped.slice() : [];
    const restoredOut = [];
    for (let i = 0; i < restoredIn.length; i++) {
      const k = restoredIn[i];
      if (!Object.prototype.hasOwnProperty.call(vals, k)) {
        continue;
      }
      try {
        const desc = Object.getOwnPropertyDescriptor(globalThis, k);
        if (desc && desc.configurable === false && desc.writable === false && !desc.set) {
          skipped.push({ name: k, reason: "binding already exists as non-writable property" });
          continue;
        }
        if (desc && (desc.get || desc.set)) {
          // Existing slot accessor (e.g. const/let/var); try assigning directly first.
          globalThis[k] = vals[k];
        } else {
          Object.defineProperty(globalThis, k, {
            value: vals[k],
            writable: true,
            enumerable: true,
            configurable: true
          });
        }
        restoredOut.push(k);
      } catch (e) {
        skipped.push({ name: k, reason: String(e && e.message ? e.message : e) });
      }
    }
    rep.restored = restoredOut;
    if (skipped.length > 0) {
      rep.skipped = skipped;
    }
    return rep;
  }

  let wrappedSessionMod = null;
  function wrapSessionModule(mod) {
    if (!mod || typeof mod !== "object") return mod;
    if (wrappedSessionMod) return wrappedSessionMod;
    const origRestore = typeof mod.restore === "function" ? mod.restore : null;
    if (origRestore && !nativeRestorer) {
      const wrappedRestore = async function(names) {
        const rep = arguments.length === 0 ? await origRestore() : await origRestore(names);
        return applyRestoredValues(rep);
      };
      try {
        mod.restore = wrappedRestore;
        wrappedSessionMod = mod;
        return mod;
      } catch (_) {
        wrappedSessionMod = {
          archive: mod.archive,
          restore: wrappedRestore,
          history: mod.history,
          status: mod.status,
          reset: mod.reset,
          close: mod.close
        };
        return wrappedSessionMod;
      }
    }
    wrappedSessionMod = mod;
    return mod;
  }

  const origRequire = typeof globalThis.require === "function" ? globalThis.require : null;
  const needRequireHelpers = origRequire && (typeof origRequire.available !== "function" || typeof origRequire.list !== "function");
  if (origRequire && (needRequireHelpers || (isNamed && !nativeRestorer))) {
    const wrappedRequire = function(spec) {
      const mod = origRequire(spec);
      if (typeof spec === "string") {
        const trimmed = spec.trim();
        if (trimmed && trimmed.indexOf("__doro_mcp_inspect_") !== 0) {
          loadedModules.add(trimmed);
        }
        if (isNamed && trimmed === "session") {
          return wrapSessionModule(mod);
        }
      }
      return mod;
    };
    wrappedRequire.available = typeof origRequire.available === "function"
      ? origRequire.available.bind(origRequire)
      : function() { return availableList.slice(); };
    wrappedRequire.list = typeof origRequire.list === "function"
      ? origRequire.list.bind(origRequire)
      : function() { return Array.from(loadedModules).sort(); };
    Object.defineProperty(globalThis, "require", {
      value: wrappedRequire,
      writable: true,
      enumerable: false,
      configurable: true
    });
  }

  if (isNamed && typeof globalThis.session === "undefined" && typeof globalThis.require === "function") {
    const getSess = function() { return globalThis.require("session"); };
    const sessionFacade = {
      archive: function() { return getSess().archive(); },
      restore: function() {
        const s = getSess();
        return arguments.length === 0 ? s.restore() : s.restore(arguments[0]);
      },
      history: function() {
        const s = getSess();
        return arguments.length === 0 ? s.history() : s.history(arguments[0]);
      },
      status: function() { return getSess().status(); },
      reset: function() { return getSess().reset(); },
      close: function() { return getSess().close(); }
    };
    Object.defineProperty(globalThis, "session", {
      value: sessionFacade,
      writable: true,
      enumerable: false,
      configurable: true
    });
  }

  // Capture baseline own properties AFTER installing require/session, BEFORE installing help
  // (then include "help" explicitly if installed).
  const baseline = Object.getOwnPropertyNames(globalThis);
  if (typeof globalThis.help === "undefined") {
    baseline.push("help");
    const baselineSet = new Set(baseline);
    function isDoroSlotAccessor(d) {
      if (!d || typeof d.get !== "function" || typeof d.set !== "function") return false;
      try {
        const gs = Function.prototype.toString.call(d.get);
        const ss = Function.prototype.toString.call(d.set);
        return gs.indexOf("slot.value") !== -1 && ss.indexOf("slot.isConst") !== -1;
      } catch (_) {
        return false;
      }
    }
    function safeOwnKeys(obj) {
      const out = [];
      const names = Object.getOwnPropertyNames(obj);
      const limit = Math.min(names.length, 64);
      for (let i = 0; i < limit; i++) {
        const k = names[i];
        const d = Object.getOwnPropertyDescriptor(obj, k);
        if (!d) continue;
        if (d.get || d.set) {
          out.push(k + " (accessor)");
        } else {
          out.push(k + " (" + typeof d.value + ")");
        }
      }
      if (names.length > limit) {
        out.push("... +" + (names.length - limit) + " more");
      }
      return out;
    }
    const helpFn = function(topic) {
      if (topic !== undefined) {
        if (typeof topic === "string") {
          const name = topic.trim();
          const avail = typeof globalThis.require === "function" && typeof globalThis.require.available === "function"
            ? globalThis.require.available()
            : availableList;
          if (avail.indexOf(name) === -1) {
            return "Module \"" + name + "\" is not available. Available modules: " + (avail.length ? avail.join(", ") : "(none)");
          }
          try {
            const mod = globalThis.require(name);
            if (mod && (typeof mod === "object" || typeof mod === "function")) {
              return "Module \"" + name + "\" exports: " + safeOwnKeys(mod).join(", ");
            }
            return "Module \"" + name + "\" (" + typeof mod + ")";
          } catch (e) {
            return "Module \"" + name + "\" could not be inspected: " + String(e && e.message ? e.message : e);
          }
        }
        if (topic && (typeof topic === "object" || typeof topic === "function")) {
          return "Own properties: " + safeOwnKeys(topic).join(", ");
        }
        return "Value type: " + typeof topic;
      }
      const avail = typeof globalThis.require === "function" && typeof globalThis.require.available === "function"
        ? globalThis.require.available()
        : availableList;
      const userVars = [];
      const all = Object.getOwnPropertyNames(globalThis);
      for (let i = 0; i < all.length && userVars.length < 32; i++) {
        const k = all[i];
        if (baselineSet.has(k) || k.indexOf("__doro_") === 0) continue;
        const d = Object.getOwnPropertyDescriptor(globalThis, k);
        if (!d) continue;
        if (d.get || d.set) {
          if (isDoroSlotAccessor(d)) {
            userVars.push(k);
          } else {
            userVars.push(k + " (accessor)");
          }
        } else if (d.enumerable) {
          userVars.push(k);
        }
      }
      const lines = [
        "doro MCP JavaScript window",
        "Available modules (require.available()): " + (avail.length ? avail.join(", ") : "(none)"),
        "Loaded modules (require.list()): " + (loadedModules.size ? Array.from(loadedModules).sort().join(", ") : "(none)"),
        "User globals: " + (userVars.length ? userVars.join(", ") : "(none)")
      ];
      if (isNamed) {
        lines.push("Named session controls: session.status(), session.history(limit?), session.archive(), session.restore(names?), session.reset(), session.close()");
      } else {
        lines.push("Ephemeral session: state is discarded after this turn; pass session name or session: \"new\" to persist state.");
      }
      return lines.join("\n");
    };
    Object.defineProperty(globalThis, "help", {
      value: helpFn,
      writable: true,
      enumerable: false,
      configurable: true
    });
  }
  return baseline;
})()`

const mcpInspectSlotsJS = `(async function() {
  const bridge = require(inputs.modName);
  const baselineSet = new Set(Array.isArray(inputs.baseline) ? inputs.baseline : []);
  const maxVarBytes = typeof inputs.maxVarBytes === "number" && inputs.maxVarBytes > 0 ? inputs.maxVarBytes : 1048576;
  const maxNodes = typeof inputs.maxNodes === "number" && inputs.maxNodes > 0 ? inputs.maxNodes : 10000;
  const maxDepth = typeof inputs.maxDepth === "number" && inputs.maxDepth > 0 ? inputs.maxDepth : 64;

  function isDoroSlotAccessor(d) {
    if (!d || typeof d.get !== "function" || typeof d.set !== "function") return false;
    try {
      const gs = Function.prototype.toString.call(d.get);
      const ss = Function.prototype.toString.call(d.set);
      return gs.indexOf("slot.value") !== -1 && ss.indexOf("slot.isConst") !== -1;
    } catch (_) {
      return false;
    }
  }

  function summarizeValue(val, type) {
    if (type === "null") return "null";
    if (type === "boolean" || type === "number") return String(val);
    if (type === "string") {
      return val.length > 64 ? JSON.stringify(val.slice(0, 61) + "...") : JSON.stringify(val);
    }
    if (Array.isArray(val)) return "Array(" + val.length + ")";
    if (type === "object") {
      const keys = Object.keys(val);
      return "Object{" + keys.slice(0, 5).join(", ") + (keys.length > 5 ? ", ..." : "") + "}";
    }
    return type;
  }

  function validateJSONSafe(root) {
    const ancestors = new Set();
    let nodes = 0;
    function walk(v, depth) {
      if (v === null) return null;
      const t = typeof v;
      if (t === "boolean" || t === "string") return null;
      if (t === "number") {
        if (!Number.isFinite(v)) return "contains non-finite number (" + String(v) + ")";
        return null;
      }
      if (t === "undefined") return "contains undefined value";
      if (t === "function") return "contains function/closure";
      if (t === "symbol") return "contains symbol";
      if (t === "bigint") return "contains bigint";
      if (v instanceof Promise) return "contains Promise";
      if (v instanceof Map) return "contains Map";
      if (v instanceof Set) return "contains Set";
      if (v instanceof RegExp) return "contains RegExp";
      if (v instanceof Error) return "contains Error";
      if (v instanceof Date) return "contains Date (non-plain JSON)";
      if (typeof ArrayBuffer !== "undefined" && (v instanceof ArrayBuffer || ArrayBuffer.isView(v))) {
        return "contains binary buffer";
      }
      if (depth > maxDepth) return "exceeds maximum snapshot nesting depth";
      nodes++;
      if (nodes > maxNodes) return "exceeds maximum snapshot node count";
      if (ancestors.has(v)) return "contains circular reference";
      const proto = Object.getPrototypeOf(v);
      const isArr = Array.isArray(v);
      if (!isArr && proto !== Object.prototype && proto !== null) {
        return "contains non-plain object instance";
      }
      ancestors.add(v);
      try {
        if (isArr) {
          for (let i = 0; i < v.length; i++) {
            const d = Object.getOwnPropertyDescriptor(v, i);
            if (!d) return "contains sparse array hole";
            if (d.get || d.set) return "contains accessor property";
            const bad = walk(d.value, depth + 1);
            if (bad) return bad;
          }
        } else {
          const keys = Object.getOwnPropertyNames(v);
          for (let i = 0; i < keys.length; i++) {
            const k = keys[i];
            const d = Object.getOwnPropertyDescriptor(v, k);
            if (!d || !d.enumerable) continue;
            if (d.get || d.set) return "contains getter/accessor property";
            if (k === "toJSON") return "contains custom toJSON property";
            const bad = walk(d.value, depth + 1);
            if (bad) return bad;
          }
        }
      } finally {
        ancestors.delete(v);
      }
      return null;
    }
    return walk(root, 0);
  }

  const names = Object.getOwnPropertyNames(globalThis);
  for (let i = 0; i < names.length; i++) {
    const name = names[i];
    if (baselineSet.has(name) || name.indexOf("__doro_") === 0) continue;
    const desc = Object.getOwnPropertyDescriptor(globalThis, name);
    if (!desc) continue;

    let val;
    if (desc.get || desc.set) {
      if (!isDoroSlotAccessor(desc)) {
        await bridge.record(JSON.stringify({
          name: name,
          type: "accessor",
          serializable: false,
          dropped_reason: "accessor property (getter not evaluated)"
        }));
        continue;
      }
      try {
        val = desc.get.call(globalThis);
      } catch (e) {
        await bridge.record(JSON.stringify({
          name: name,
          type: "unknown",
          serializable: false,
          dropped_reason: "failed to read binding: " + String(e && e.message ? e.message : e)
        }));
        continue;
      }
    } else {
      if (!desc.enumerable) continue;
      val = desc.value;
    }

    if (val === undefined) {
      await bridge.record(JSON.stringify({
        name: name,
        type: "undefined",
        serializable: false,
        dropped_reason: "undefined value"
      }));
      continue;
    }
    if (val === null) {
      await bridge.record(JSON.stringify({
        name: name,
        type: "null",
        summary: "null",
        serializable: true,
        value_json: null,
        size_bytes: 4
      }));
      continue;
    }

    const t = typeof val;
    if (t === "function" || t === "symbol" || t === "bigint") {
      await bridge.record(JSON.stringify({
        name: name,
        type: t,
        serializable: false,
        dropped_reason: t + " is not JSON-serializable"
      }));
      continue;
    }
    if (t === "number" && !Number.isFinite(val)) {
      await bridge.record(JSON.stringify({
        name: name,
        type: "number",
        serializable: false,
        dropped_reason: "non-finite number (" + String(val) + ")"
      }));
      continue;
    }
    if (val instanceof Promise) {
      await bridge.record(JSON.stringify({
        name: name,
        type: "Promise",
        serializable: false,
        dropped_reason: "Promise is not JSON-serializable"
      }));
      continue;
    }
    if (val instanceof Map || val instanceof Set || val instanceof RegExp || val instanceof Error) {
      const ctorName = val instanceof Map ? "Map" : val instanceof Set ? "Set" : val instanceof RegExp ? "RegExp" : "Error";
      await bridge.record(JSON.stringify({
        name: name,
        type: ctorName,
        serializable: false,
        dropped_reason: ctorName + " is not JSON-serializable"
      }));
      continue;
    }

    const displayType = Array.isArray(val) ? "array" : t;
    const unsafeReason = validateJSONSafe(val);
    if (unsafeReason) {
      await bridge.record(JSON.stringify({
        name: name,
        type: displayType,
        summary: summarizeValue(val, displayType),
        serializable: false,
        dropped_reason: unsafeReason
      }));
      continue;
    }

    let encoded;
    try {
      encoded = JSON.stringify(val);
    } catch (e) {
      await bridge.record(JSON.stringify({
        name: name,
        type: displayType,
        serializable: false,
        dropped_reason: "JSON.stringify failed: " + String(e && e.message ? e.message : e)
      }));
      continue;
    }
    if (typeof encoded !== "string") {
      await bridge.record(JSON.stringify({
        name: name,
        type: displayType,
        serializable: false,
        dropped_reason: "value did not produce JSON"
      }));
      continue;
    }
    if (encoded.length > maxVarBytes) {
      await bridge.record(JSON.stringify({
        name: name,
        type: displayType,
        summary: summarizeValue(val, displayType),
        size_bytes: encoded.length,
        serializable: false,
        dropped_reason: "exceeds per-variable snapshot limit (" + encoded.length + " bytes > " + maxVarBytes + " bytes)"
      }));
      continue;
    }
    await bridge.record(JSON.stringify({
      name: name,
      type: displayType,
      summary: summarizeValue(val, displayType),
      size_bytes: encoded.length,
      serializable: true,
      value_json: JSON.parse(encoded)
    }));
  }
  return true;
})()`

const mcpRestoreSlotsJS = `(function() {
  const entries = inputs.entries || {};
  const restored = [];
  const skipped = [];
  const keys = Object.keys(entries).sort();
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    try {
      const val = JSON.parse(entries[k]);
      const desc = Object.getOwnPropertyDescriptor(globalThis, k);
      if (desc && desc.configurable === false && desc.writable === false && !desc.set) {
        skipped.push({ name: k, reason: "binding already exists as non-writable property" });
        continue;
      }
      if (desc && (desc.get || desc.set)) {
        globalThis[k] = val;
      } else {
        Object.defineProperty(globalThis, k, {
          value: val,
          writable: true,
          enumerable: true,
          configurable: true
        });
      }
      restored.push(k);
    } catch (e) {
      skipped.push({ name: k, reason: String(e && e.message ? e.message : e) });
    }
  }
  return { restored: restored, skipped: skipped };
})()`
