// Package nodestdlib provides empirical Node.js built-in module and global
// compatibility shims for doro's JavaScript runtime (#434).
//
// Design invariants:
//   - Zero direct moejs/moego imports: built exclusively on public mode APIs,
//     internal/hostcap, internal/pathguard, internal/approval, internal/receipts,
//     internal/secrets, Go stdlib, and pure JS module shims.
//   - Every module is addressable by both "node:<name>" and bare "<name>" via
//     NormalizeBuiltinName / ModuleSource / BuiltinNames, and registered onto
//     *mode.StaticRegistry so CommonJS require() works immediately and Wave 2/3
//     ESM/unified resolution binds seamlessly.
//   - Private Go host bridges ("doro/internal/nodestdlib/*") are served only
//     through the registry overlay and hidden from public catalogs / help().
//   - Zero fake-success stubs: capability-gated APIs (such as node:child_process)
//     are always linkable so packages like unicorn-magic/globby load cleanly,
//     and enforce HostCaps + approval + receipts + secret scrubbing at call time.
//   - Never defines global window or self (preserving Node-branch detection in
//     dual-target npm packages such as debug, yaml, and csv-parse).
package nodestdlib

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

const (
	// DefaultNodeVersion is the default Node.js compatibility version reported
	// by process.versions.node ("22.0.0") and process.version ("v22.0.0").
	DefaultNodeVersion = "22.0.0"

	internalModulePrefix = "doro/internal/nodestdlib/"
	internalOSMod        = internalModulePrefix + "os"
	internalProcessMod   = internalModulePrefix + "process"
	internalChildProcMod = internalModulePrefix + "child_process"
	internalClockMod     = internalModulePrefix + "clock"
)

// Options configures the Node.js compatibility built-ins and globals.
type Options struct {
	// HostCaps controls capability gating (e.g. Exec for node:child_process,
	// Env for process.env, FS/Workspace for process.chdir and cwd).
	HostCaps capstate.HostCaps

	// Platform optionally overrides the Node.js platform string
	// ("win32", "darwin", "linux"). Defaults to NodePlatform(runtime.GOOS).
	Platform string

	// Arch optionally overrides the Node.js CPU architecture string
	// ("x64", "arm64", "ia32", "arm"). Defaults to NodeArch(runtime.GOARCH).
	Arch string

	// NodeVersion optionally overrides process.versions.node (default "22.0.0").
	NodeVersion string

	// WindowState optionally supplies the per-window cwd/env/approval state.
	// A per-request *capstate.WindowState attached to ctx via
	// capstate.WithWindowState takes precedence when present.
	WindowState *capstate.WindowState

	// ResolveWindowState optionally resolves a lazy BindWindow context binding
	// (such as hostcap.workspace.activeState) before falling back to WindowState.
	ResolveWindowState func(context.Context) *capstate.WindowState

	// Guard optionally supplies a PathGuard for CWD validation when WindowState
	// is nil.
	Guard *pathguard.PathGuard

	// Approval optionally sets a fallback dispatch-time approval engine for
	// node:child_process when neither ctx nor WindowState supplies one.
	Approval *approval.Engine

	// Scrubber optionally supplies a SecretScrubber for child_process env
	// scrubbing and output redaction.
	Scrubber *secrets.SecretScrubber

	// ExtraSecretEnvVars optionally lists extra developer secret env var names
	// to hide from process.env and child_process environments (in addition to
	// WindowState.HiddenEnvNames() and secrets.DefaultSecretEnvVars).
	ExtraSecretEnvVars []string

	// ChildEnv optionally injects recursion-guard markers into subprocess envs.
	ChildEnv func(base []string) []string

	// Argv optionally sets process.argv (defaults to ["doro"]).
	Argv []string

	// RunMode enables process.exit(code) via mode.RequestExit.
	RunMode bool

	// ConfineWorkDir indicates --confine-workdir is active, preventing host
	// home/temp directory path leakage from os.homedir() / os.tmpdir().
	ConfineWorkDir bool

	// AllowHomeDir permits os.homedir() to return the host user's home directory
	// when ConfineWorkDir is false. Defaults to false (fail-safe empty string).
	AllowHomeDir bool

	// TmpDir optionally overrides os.tmpdir() with a controlled path.
	TmpDir string

	// MaxExecOutputBytes optionally bounds per-stream captured bytes in
	// node:child_process (default 4 MiB, hard cap 32 MiB).
	MaxExecOutputBytes int

	// OnOutput optionally receives secret-redacted, bounded chunks written to
	// process.stdout ("stdout") and process.stderr ("stderr"). When nil,
	// process.stdout/stderr forward redacted chunks to console.log / console.error.
	OnOutput func(stream, chunk string)

	// MaxStdioBytes optionally bounds per-stream bytes written via
	// process.stdout / process.stderr (default 4 MiB, hard cap 32 MiB).
	MaxStdioBytes int

	// PreserveHostProcess skips overwriting an existing "process" package in
	// static (for example when hostcap.Build already mounted its own process
	// package) and instead enriches globalThis.process during bootstrap.
	PreserveHostProcess bool
}

func (o Options) normalized() Options {
	o.HostCaps = o.HostCaps.Normalize()
	if strings.TrimSpace(o.Platform) == "" {
		o.Platform = NodePlatform(runtime.GOOS)
	}
	if strings.TrimSpace(o.Arch) == "" {
		o.Arch = NodeArch(runtime.GOARCH)
	}
	v := strings.TrimPrefix(strings.TrimSpace(o.NodeVersion), "v")
	if v == "" {
		v = DefaultNodeVersion
	}
	o.NodeVersion = v
	if o.MaxExecOutputBytes <= 0 {
		o.MaxExecOutputBytes = defaultChildProcMaxOutput
	}
	if o.MaxExecOutputBytes > hardChildProcMaxOutput {
		o.MaxExecOutputBytes = hardChildProcMaxOutput
	}
	if o.MaxStdioBytes <= 0 {
		o.MaxStdioBytes = defaultChildProcMaxOutput
	}
	if o.MaxStdioBytes > hardChildProcMaxOutput {
		o.MaxStdioBytes = hardChildProcMaxOutput
	}
	if len(o.Argv) == 0 {
		o.Argv = []string{"doro"}
	} else {
		o.Argv = slices.Clone(o.Argv)
	}
	return o
}

// NodePlatform maps a Go runtime.GOOS value to its Node.js process.platform string.
func NodePlatform(goos string) string {
	switch strings.ToLower(strings.TrimSpace(goos)) {
	case "windows", "win32":
		return "win32"
	case "darwin":
		return "darwin"
	case "linux":
		return "linux"
	case "freebsd":
		return "freebsd"
	case "openbsd":
		return "openbsd"
	case "sunos", "solaris":
		return "sunos"
	case "aix":
		return "aix"
	default:
		if goos == "" {
			return "linux"
		}
		return goos
	}
}

// NodeArch maps a Go runtime.GOARCH value to its Node.js process.arch string.
func NodeArch(goarch string) string {
	switch strings.ToLower(strings.TrimSpace(goarch)) {
	case "amd64", "x64":
		return "x64"
	case "386", "ia32":
		return "ia32"
	case "arm64":
		return "arm64"
	case "arm":
		return "arm"
	case "ppc64", "ppc64le":
		return "ppc64"
	case "s390x":
		return "s390x"
	case "riscv64":
		return "riscv64"
	default:
		if goarch == "" {
			return "x64"
		}
		return goarch
	}
}

// IsReservedInternalModule reports whether name is a private internal
// nodestdlib Go bridge module that must stay hidden from public catalogs.
func IsReservedInternalModule(name string) bool {
	return strings.HasPrefix(strings.TrimSpace(name), internalModulePrefix)
}

// Bundle holds the installed registry overlay, bootstrap scripts, and support
// matrix produced by Install or Build.
type Bundle struct {
	Registry         mode.ModuleRegistry
	Static           *mode.StaticRegistry
	BootstrapScripts []string
	Support          []ModuleSupport
}

// ApplyModeOptions attaches b.Registry onto opts.
func (b *Bundle) ApplyModeOptions(opts mode.Options) mode.Options {
	if b == nil {
		return opts
	}
	if b.Registry != nil {
		opts.Modules = b.Registry
	}
	return opts
}

// BootstrapSession executes b.BootstrapScripts as internal setup turns on sess,
// installing all Node.js compatibility globals without advancing TurnSeq.
func (b *Bundle) BootstrapSession(ctx context.Context, sess *mode.Session) error {
	if b == nil || sess == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, script := range b.BootstrapScripts {
		if strings.TrimSpace(script) == "" {
			continue
		}
		if _, err := sess.Submit(ctx, mode.Request{
			Code:     script,
			Internal: true,
		}); err != nil {
			return fmt.Errorf("nodestdlib bootstrap: %w", err)
		}
	}
	return nil
}

// ProtectedGlobals returns the global names installed by nodestdlib bootstrap
// so archive restore does not overwrite runtime built-in constructors.
func ProtectedGlobals() []string {
	return []string{
		"global",
		"URL",
		"URLSearchParams",
		"AbortController",
		"AbortSignal",
		"EventTarget",
		"Event",
		"DOMException",
		"setImmediate",
		"clearImmediate",
		"performance",
		"process",
	}
}

// Build creates a standalone *mode.StaticRegistry and installs all Node.js
// compatibility built-in modules and bootstrap globals configured by opts.
func Build(opts Options) (*Bundle, error) {
	static := mode.NewStaticRegistry(nil)
	return Install(static, static, opts)
}

// Install registers the Node.js compatibility built-in packages onto static
// and wraps base (defaulting to static when base is nil) with a private host
// bridge overlay.
func Install(base mode.ModuleRegistry, static *mode.StaticRegistry, opts Options) (*Bundle, error) {
	if static == nil {
		static = mode.NewStaticRegistry(nil)
	}
	if base == nil {
		base = static
	}
	opts = opts.normalized()

	preserveProcess := opts.PreserveHostProcess

	if err := registerAllPackages(static, preserveProcess); err != nil {
		return nil, err
	}

	startTime := time.Now()
	internals := map[string]map[string]any{
		internalOSMod:        buildOSHostExports(opts),
		internalProcessMod:   buildProcessHostExports(opts, startTime),
		internalChildProcMod: buildChildProcessHostExports(opts),
		internalClockMod:     buildClockHostExports(startTime),
	}

	reg := &overlayRegistry{
		base:            base,
		static:          static,
		baseWrapsStatic: registryWraps(base, static),
		internals:       internals,
	}

	return &Bundle{
		Registry:         reg,
		Static:           static,
		BootstrapScripts: []string{buildGlobalsBootstrapJS(opts, preserveProcess)},
		Support:          SupportTable(opts.HostCaps),
	}, nil
}

// builtinSpec maps canonical bare module names to their JS source.
type builtinEntry struct {
	pkg     string
	file    string
	source  string
	subpath string // "" for package root ".", else "./<subpath>"
}

var builtinCatalog = []builtinEntry{
	{pkg: "path", file: "index.js", source: pathIndexJS},
	{pkg: "path", file: "posix.js", subpath: "./posix", source: pathPosixJS},
	{pkg: "path", file: "win32.js", subpath: "./win32", source: pathWin32JS},
	{pkg: "url", file: "index.js", source: urlJS},
	{pkg: "events", file: "index.js", source: eventsJS},
	{pkg: "string_decoder", file: "index.js", source: stringDecoderJS},
	{pkg: "stream", file: "index.js", source: streamIndexJS},
	{pkg: "stream", file: "promises.js", subpath: "./promises", source: streamPromisesJS},
	{pkg: "stream", file: "web.js", subpath: "./web", source: streamWebJS},
	{pkg: "util", file: "index.js", source: utilIndexJS},
	{pkg: "util", file: "types.js", subpath: "./types", source: utilTypesJS},
	{pkg: "os", file: "index.js", source: osJS},
	{pkg: "process", file: "index.js", source: processJS},
	{pkg: "assert", file: "index.js", source: assertIndexJS},
	{pkg: "assert", file: "strict.js", subpath: "./strict", source: assertStrictJS},
	{pkg: "timers", file: "index.js", source: timersIndexJS},
	{pkg: "timers", file: "promises.js", subpath: "./promises", source: timersPromisesJS},
	{pkg: "child_process", file: "index.js", source: childProcessJS},
	{pkg: "tty", file: "index.js", source: ttyJS},
}

func builtinBareName(e builtinEntry) string {
	if e.subpath == "" {
		return e.pkg
	}
	return e.pkg + "/" + strings.TrimPrefix(e.subpath, "./")
}

// BuiltinNames returns the sorted list of canonical bare built-in module names
// provided by nodestdlib (each also addressable with a "node:" prefix).
func BuiltinNames() []string {
	out := make([]string, 0, len(builtinCatalog))
	for _, e := range builtinCatalog {
		out = append(out, builtinBareName(e))
	}
	slices.Sort(out)
	return out
}

// NormalizeBuiltinName strips an optional "node:" prefix and checks whether
// spec names a built-in module provided by nodestdlib.
func NormalizeBuiltinName(spec string) (string, bool) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return "", false
	}
	if rest, ok := strings.CutPrefix(s, "node:"); ok {
		s = rest
	}
	for _, e := range builtinCatalog {
		if builtinBareName(e) == s {
			return s, true
		}
	}
	return "", false
}

// ModuleSource returns the CommonJS JS module source for spec (accepting both
// "node:<name>" and bare "<name>").
func ModuleSource(spec string) (string, bool) {
	bare, ok := NormalizeBuiltinName(spec)
	if !ok {
		return "", false
	}
	for _, e := range builtinCatalog {
		if builtinBareName(e) == bare {
			return e.source, true
		}
	}
	return "", false
}

func registerAllPackages(static *mode.StaticRegistry, preserveProcess bool) error {
	grouped := make(map[string][]builtinEntry)
	pkgOrder := make([]string, 0, 16)
	for _, e := range builtinCatalog {
		if e.pkg == "process" && preserveProcess {
			// Preserve the host-mounted process implementation while also registering
			// the canonical "process" builtin source so explicit `require("node:process")`
			// and `import("node:process")` share the exact same host singleton.
			var hostSrc []byte
			if src, err := static.LoadSource("/node_modules/process/index.js"); err == nil && len(src) > 0 {
				hostSrc = src
			} else if src, err := static.LoadSource("/node_modules/process.js"); err == nil && len(src) > 0 {
				hostSrc = src
			} else {
				hostSrc = []byte("\"use strict\";\nmodule.exports = globalThis.process;\n")
			}
			if err := static.RegisterBuiltinSource("process", hostSrc); err != nil {
				return fmt.Errorf("nodestdlib: register preserved process builtin: %w", err)
			}
			continue
		}
		if err := static.RegisterBuiltinSource(builtinBareName(e), []byte(e.source)); err != nil {
			return fmt.Errorf("nodestdlib: register builtin %q: %w", builtinBareName(e), err)
		}
		if _, seen := grouped[e.pkg]; !seen {
			pkgOrder = append(pkgOrder, e.pkg)
		}
		grouped[e.pkg] = append(grouped[e.pkg], e)
	}

	for _, pkg := range pkgOrder {
		entries := grouped[pkg]
		files := make(map[string]string, len(entries)+1)
		var expParts []string
		for _, e := range entries {
			// Thin forwarding wrapper so file aliases (e.g. "events/index.js",
			// "path/posix.js") always return the exact canonical "node:*" singleton.
			files[e.file] = "\"use strict\";\nmodule.exports = require(\"node:" + builtinBareName(e) + "\");\n"
			if e.subpath == "" {
				expParts = append(expParts, `".":"./`+e.file+`"`, `"./index":"./`+e.file+`"`, `"./index.js":"./`+e.file+`"`)
			} else {
				expParts = append(expParts, `"`+e.subpath+`":"./`+e.file+`"`, `"`+e.subpath+`.js":"./`+e.file+`"`)
			}
		}
		files["package.json"] = `{"name":"` + pkg + `","main":"./index.js","exports":{` + strings.Join(expParts, ",") + `}}`
		if err := static.RegisterPackage(pkg, files); err != nil {
			return fmt.Errorf("nodestdlib: register package %q: %w", pkg, err)
		}
	}
	return nil
}

func buildClockHostExports(startTime time.Time) map[string]any {
	return map[string]any{
		"nowMs": mode.NewSyncFunc("performance.now", func(_ context.Context, _ []any) (any, error) {
			return float64(time.Since(startTime).Nanoseconds()) / 1e6, nil
		}),
		"hrtimeNs": mode.NewSyncFunc("process.hrtime", func(_ context.Context, _ []any) (any, error) {
			return time.Since(startTime).Nanoseconds(), nil
		}),
		"timeOrigin": float64(startTime.UnixMilli()),
	}
}

const maxRegistryUnwrapDepth = 4096

// registryWraps reports whether base is target or delegates virtual module
// sources to target through UnwrapModuleSources(), guarding against
// non-comparable registry values and cycles.
func registryWraps(base mode.ModuleRegistry, target *mode.StaticRegistry) bool {
	if base == nil || target == nil {
		return false
	}
	var seen map[any]struct{}
	for cur, steps := base, 0; cur != nil && steps < maxRegistryUnwrapDepth; steps++ {
		if sr, ok := cur.(*mode.StaticRegistry); ok && sr == target {
			return true
		}
		if reflect.ValueOf(cur).Comparable() && cur == cur {
			if seen == nil {
				seen = make(map[any]struct{})
			}
			if _, dup := seen[cur]; dup {
				return false
			}
			seen[cur] = struct{}{}
		}
		overlay, ok := cur.(interface{ UnwrapModuleSources() mode.ModuleRegistry })
		if !ok {
			return false
		}
		cur = overlay.UnwrapModuleSources()
	}
	return false
}

// overlayRegistry serves private internal Go host bindings for nodestdlib
// while keeping them completely hidden from ListNative, ListAvailable, and
// CatalogNativeSource, and preserving UnwrapModuleSources for hostcap provenance.
type overlayRegistry struct {
	base            mode.ModuleRegistry
	static          *mode.StaticRegistry
	baseWrapsStatic bool
	internals       map[string]map[string]any
}

func (o *overlayRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if exports, ok := o.internals[name]; ok {
		return &mode.NativeModule{
			Name:    name,
			Exports: exports,
		}, true
	}
	if o.base != nil {
		return o.base.LookupNative(name)
	}
	return nil, false
}

func (o *overlayRegistry) CatalogNativeSource(owner mode.ModuleRegistry, name string) mode.ModuleRegistry {
	if owner != o || IsReservedInternalModule(name) {
		return nil
	}
	if p, ok := o.base.(interface {
		CatalogNativeSource(mode.ModuleRegistry, string) mode.ModuleRegistry
	}); ok {
		return p.CatalogNativeSource(o.base, name)
	}
	return o.base
}

func (o *overlayRegistry) UnwrapModuleSources() mode.ModuleRegistry {
	return o.base
}

// UnwrapInMemoryHelp opts nodestdlib's additive host-bridge overlay into
// in-memory subpath help delegation (e.g. help("doro/edit"), help("doro/grep")).
func (o *overlayRegistry) UnwrapInMemoryHelp() mode.ModuleRegistry {
	if o == nil {
		return nil
	}
	return o.base
}

func (o *overlayRegistry) LookupBuiltinSource(bareName string) ([]byte, bool) {
	if o == nil {
		return nil, false
	}
	if o.static != nil {
		if src, ok := o.static.LookupBuiltinSource(bareName); ok {
			return src, true
		}
	}
	if o.base != nil && o.base != o.static {
		if bl, ok := o.base.(interface {
			LookupBuiltinSource(string) ([]byte, bool)
		}); ok {
			return bl.LookupBuiltinSource(bareName)
		}
	}
	return nil, false
}

func (o *overlayRegistry) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	if o.base != nil {
		src, origin, err := mode.LoadSourceWithOrigin(o.base, virtualPath)
		if err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
			return src, origin, err
		}
	}
	if o.static != nil && o.static != o.base {
		return mode.LoadSourceWithOrigin(o.static, virtualPath)
	}
	return nil, "", mode.ErrModuleNotFound
}

func (o *overlayRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if o.base != nil {
		src, err := o.base.LoadSource(virtualPath)
		if err == nil || !errors.Is(err, mode.ErrModuleNotFound) {
			return src, err
		}
	}
	if o.static != nil && o.static != o.base {
		return o.static.LoadSource(virtualPath)
	}
	return nil, mode.ErrModuleNotFound
}

func (o *overlayRegistry) ListNative() []string {
	if o == nil || o.base == nil {
		return nil
	}
	type nativeLister interface {
		ListNative() []string
	}
	l, ok := o.base.(nativeLister)
	if !ok {
		return nil
	}
	names := slices.DeleteFunc(slices.Clone(l.ListNative()), IsReservedInternalModule)
	slices.Sort(names)
	return names
}

func (o *overlayRegistry) ListAvailable() []mode.ModuleInfo {
	if o == nil {
		return nil
	}
	var out []mode.ModuleInfo
	if o.base != nil {
		out = append(out, mode.ModuleCandidates(o.base)...)
	}
	if o.static != nil && o.static != o.base && !o.baseWrapsStatic {
		seen := make(map[string]struct{}, len(out))
		for _, info := range out {
			seen[info.Kind+":"+info.Name] = struct{}{}
		}
		for _, info := range mode.ModuleCandidates(o.static) {
			k := info.Kind + ":" + info.Name
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				out = append(out, info)
			}
		}
	}
	return slices.DeleteFunc(out, func(info mode.ModuleInfo) bool {
		return IsReservedInternalModule(info.Name)
	})
}

func (o *overlayRegistry) HostContextInitializer() func(context.Context) {
	if o == nil || o.base == nil {
		return nil
	}
	type initProvider interface {
		HostContextInitializer() func(context.Context)
	}
	if p, ok := o.base.(initProvider); ok {
		return p.HostContextInitializer()
	}
	return nil
}

func (o *overlayRegistry) ListSourcePackages() []string {
	if o == nil {
		return nil
	}
	var out []string
	if o.base != nil {
		if l, ok := o.base.(interface{ ListSourcePackages() []string }); ok {
			out = append(out, l.ListSourcePackages()...)
		}
	}
	if o.static != nil && o.static != o.base && !o.baseWrapsStatic {
		out = append(out, o.static.ListSourcePackages()...)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}
