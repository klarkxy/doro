package hostcap

import (
	"context"
	"reflect"
	"strings"

	"github.com/klarkxy/doro/mode"
)

// GlobalsBootstrapJS generates the convenience global shortcut bootstrap script
// for the given HostCaps and RunMode. Every installed global points directly to
// the real export of its mounted neutral module (e.g. globalThis.fs === require("fs"),
// globalThis.glob === require("fs").glob, globalThis.cd === require("workspace").cd).
func GlobalsBootstrapJS(caps HostCaps, runMode bool) string {
	caps = caps.Normalize()
	return generateGlobalsBootstrapJS(
		caps.HasFS(),
		caps.HasWorkspace(),
		caps.Exec,
		caps.Exec,
		caps.HasProcess(runMode),
		false,
	)
}

// BootstrapScriptsForRegistry inspects actually mounted built-in neutral modules
// on reg (strictly verifying hostcap.Build provenance reached via explicit source
// delegation, never invoking external SourceLoaders or eagerly executing custom
// embedder packages) and returns the matching convenience global shortcut script(s).
func BootstrapScriptsForRegistry(reg mode.ModuleRegistry) []string {
	if reg == nil {
		return nil
	}
	_, hasFS := reg.LookupNative("fs")
	_, hasWorkspace := reg.LookupNative("workspace")
	_, hasExec := reg.LookupNative("exec")
	procMod, hasInternalProc := reg.LookupNative(internalProcessModuleName)
	var (
		hasDollar      bool
		hasProcess     bool
		hasLiveConsole bool
	)
	if hasExec || hasInternalProc {
		sr, rec := unwrapBuiltinHost(reg)
		hasDollar = hasExec && rec.hasDollar && hasBuiltinPackage(reg, sr, "$", rec.dollarPkgJSON, rec.dollarSource)
		hasProcess = hasInternalProc && rec.hasProcess && hasBuiltinPackage(reg, sr, "process", rec.procPkgJSON, rec.procSource)
		hasLiveConsole = rec.hasLiveConsole && hasInternalProc && procMod != nil && procMod.Exports["emitLog"] != nil
	}
	script := generateGlobalsBootstrapJS(hasFS, hasWorkspace, hasExec, hasDollar, hasProcess, hasLiveConsole)
	if script == "" {
		return nil
	}
	return []string{script}
}

const maxUnwrapOverlayDepth = 4096

// unwrapBuiltinHost follows explicit UnwrapModuleSources() delegation to the
// hostcap.Build-created *processOverlayRegistry and its underlying
// *mode.StaticRegistry. It rejects wrappers that embed *StaticRegistry or
// *processOverlayRegistry to override LoadSource, avoids panicking on
// non-comparable values, and bounds non-comparable / NaN-containing cycles.
func unwrapBuiltinHost(reg mode.ModuleRegistry) (*mode.StaticRegistry, builtinPackageRecord) {
	var seen map[any]struct{}
	var owner *processOverlayRegistry
	for cur, steps := reg, 0; cur != nil && steps < maxUnwrapOverlayDepth; steps++ {
		if sr, ok := cur.(*mode.StaticRegistry); ok {
			if owner != nil && owner.base == sr {
				return sr, owner.builtin
			}
			return nil, builtinPackageRecord{}
		}
		if prov, ok := cur.(*processOverlayRegistry); ok && prov != nil {
			owner = prov
		}
		overlay, ok := cur.(interface{ UnwrapModuleSources() mode.ModuleRegistry })
		if !ok {
			return nil, builtinPackageRecord{}
		}
		if reflect.ValueOf(cur).Comparable() && cur == cur {
			if seen == nil {
				seen = make(map[any]struct{})
			}
			if _, dup := seen[cur]; dup {
				return nil, builtinPackageRecord{}
			}
			seen[cur] = struct{}{}
		}
		cur = overlay.UnwrapModuleSources()
	}
	return nil, builtinPackageRecord{}
}

// hasBuiltinPackage verifies atomically under StaticRegistry's read lock that
// pkgName on sr still holds the exact manifest and entry source registered by
// hostcap.Build (never invoking external SourceLoaders) and is not shadowed by
// a native module on either reg or sr.
func hasBuiltinPackage(reg mode.ModuleRegistry, sr *mode.StaticRegistry, pkgName, wantPkgJSON, wantSource string) bool {
	if sr == nil || wantPkgJSON == "" || wantSource == "" {
		return false
	}
	if _, shadowed := reg.LookupNative(pkgName); shadowed {
		return false
	}
	want := map[string][]byte{
		"/node_modules/" + pkgName + "/package.json": []byte(wantPkgJSON),
		"/node_modules/" + pkgName + "/index.js":     []byte(wantSource),
	}
	if !sr.MatchRegisteredSources(want, pkgName) {
		return false
	}
	if _, shadowed := reg.LookupNative(pkgName); shadowed {
		return false
	}
	return true
}

// BootstrapSession silently executes each bootstrap script on sess without
// incrementing turn_seq or populating _ / _<n> / _error.
func BootstrapSession(ctx context.Context, sess *mode.Session, scripts []string) error {
	if sess == nil || sess.Closed() {
		return nil
	}
	for _, script := range scripts {
		if strings.TrimSpace(script) == "" {
			continue
		}
		if err := sess.Bootstrap(ctx, script); err != nil {
			return err
		}
	}
	return nil
}

func generateGlobalsBootstrapJS(hasFS, hasWorkspace, hasExec, hasDollar, hasProcess, hasLiveConsole bool) string {
	if !hasFS && !hasWorkspace && !hasExec && !hasDollar && !hasProcess && !hasLiveConsole {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\"use strict\";\n(function () {\n")
	if hasFS {
		sb.WriteString("  const __fs = require(\"fs\");\n")
		sb.WriteString("  globalThis.fs = __fs;\n")
		sb.WriteString("  if (typeof __fs.glob === \"function\") {\n")
		sb.WriteString("    globalThis.glob = __fs.glob;\n")
		sb.WriteString("  }\n")
	}
	if hasWorkspace {
		sb.WriteString("  const __ws = require(\"workspace\");\n")
		sb.WriteString("  if (typeof __ws.cd === \"function\") {\n")
		sb.WriteString("    globalThis.cd = __ws.cd;\n")
		sb.WriteString("  }\n")
		sb.WriteString("  if (typeof __ws.pwd === \"function\") {\n")
		sb.WriteString("    globalThis.pwd = __ws.pwd;\n")
		sb.WriteString("  }\n")
	}
	if hasExec {
		sb.WriteString("  globalThis.exec = require(\"exec\");\n")
	}
	if hasDollar {
		sb.WriteString("  globalThis.$ = require(\"$\");\n")
	}
	if hasProcess {
		sb.WriteString("  globalThis.process = require(\"process\");\n")
	}
	if hasLiveConsole {
		// Temporary live console bridge for `doro run` until #323 Phase 2 sinks
		// streaming console observation into mode.Options.
		sb.WriteString(liveConsoleBridgeJS)
	}
	sb.WriteString("})();\n")
	return sb.String()
}

const liveConsoleBridgeJS = `  const procHost = require("` + internalProcessModuleName + `");
  if (procHost && typeof procHost.emitLog === "function" && globalThis.console) {
    function formatArg(v) {
      if (v === undefined) return "undefined";
      if (v === null) return "null";
      if (typeof v === "string") return v;
      if (typeof v === "object") {
        if (v instanceof Error || v instanceof RegExp || v instanceof Date) {
          return String(v);
        }
        try {
          const s = JSON.stringify(v);
          if (s !== undefined) return s;
        } catch (_) {}
      }
      try {
        return String(v);
      } catch (_) {
        return "[unprintable value]";
      }
    }
    const levels = ["log", "info", "debug", "warn", "error"];
    for (let i = 0; i < levels.length; i++) {
      const level = levels[i];
      const orig = typeof globalThis.console[level] === "function"
        ? globalThis.console[level].bind(globalThis.console)
        : null;
      globalThis.console[level] = function () {
        const isLive = typeof procHost.liveLog === "function" ? !!procHost.liveLog() : !!procHost.liveLog;
        if (isLive) {
          const parts = new Array(arguments.length);
          for (let j = 0; j < arguments.length; j++) {
            parts[j] = formatArg(arguments[j]);
          }
          if (procHost.emitLog(level, parts.join(" "))) {
            return;
          }
        }
        if (orig) {
          orig.apply(null, arguments);
        }
      };
    }
  }
`
