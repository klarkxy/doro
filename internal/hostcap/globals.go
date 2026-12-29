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
	)
}

type registryBuiltinGlobals struct {
	hasFS        bool
	hasWorkspace bool
	hasExec      bool
	hasDollar    bool
	hasProcess   bool
}

func detectRegistryBuiltinGlobals(reg mode.ModuleRegistry) registryBuiltinGlobals {
	if reg == nil {
		return registryBuiltinGlobals{}
	}
	_, hasFS := reg.LookupNative("fs")
	_, hasWorkspace := reg.LookupNative("workspace")
	_, hasExec := reg.LookupNative("exec")
	_, hasInternalProc := reg.LookupNative(internalProcessModuleName)
	var (
		hasDollar  bool
		hasProcess bool
	)
	if hasExec || hasInternalProc {
		sr, rec := unwrapBuiltinHost(reg)
		hasDollar = hasExec && rec.hasDollar && hasBuiltinPackage(reg, sr, "$", rec.dollarPkgJSON, rec.dollarSource)
		hasProcess = hasInternalProc && rec.hasProcess && hasBuiltinPackage(reg, sr, "process", rec.procPkgJSON, rec.procSource)
	}
	return registryBuiltinGlobals{
		hasFS:        hasFS,
		hasWorkspace: hasWorkspace,
		hasExec:      hasExec,
		hasDollar:    hasDollar,
		hasProcess:   hasProcess,
	}
}

// ProtectedGlobalsForRegistry returns the built-in convenience global names
// installed for reg, strictly verifying hostcap.Build provenance reached via
// explicit source delegation without invoking external SourceLoaders.
func ProtectedGlobalsForRegistry(reg mode.ModuleRegistry) []string {
	g := detectRegistryBuiltinGlobals(reg)
	var out []string
	if g.hasFS {
		out = append(out, "fs", "glob")
	}
	if g.hasWorkspace {
		out = append(out, "workspace", "cd", "pwd")
	}
	if g.hasExec {
		out = append(out, "exec")
	}
	if g.hasDollar {
		out = append(out, "$")
	}
	if g.hasProcess {
		out = append(out, "process")
	}
	return out
}

// BootstrapScriptsForRegistry inspects actually mounted built-in neutral modules
// on reg (strictly verifying hostcap.Build provenance reached via explicit source
// delegation, never invoking external SourceLoaders or eagerly executing custom
// embedder packages) and returns the matching convenience global shortcut script(s).
func BootstrapScriptsForRegistry(reg mode.ModuleRegistry) []string {
	if reg == nil {
		return nil
	}
	g := detectRegistryBuiltinGlobals(reg)
	script := generateGlobalsBootstrapJS(g.hasFS, g.hasWorkspace, g.hasExec, g.hasDollar, g.hasProcess)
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

func generateGlobalsBootstrapJS(hasFS, hasWorkspace, hasExec, hasDollar, hasProcess bool) string {
	if !hasFS && !hasWorkspace && !hasExec && !hasDollar && !hasProcess {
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
	sb.WriteString("})();\n")
	return sb.String()
}
