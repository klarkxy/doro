package hostcap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/fsbackend"
	"github.com/klarkxy/doro/internal/nodestdlib"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

const (
	internalProcessModuleName = "doro/internal/process"
	builtinHostPackageJSON    = `{"exports":{".":"./index.js","./index":"./index.js","./index.js":"./index.js"}}`
)

type builtinPackageRecord struct {
	hasDollar      bool
	dollarPkgJSON  string
	dollarSource   string
	hasProcess     bool
	procPkgJSON    string
	procSource     string
	hasLegacyFS    bool
	hasNodeStdlib  bool
	nodeBootstraps []string
}

// IsReservedInternalModule reports whether name is a reserved internal hostcap,
// fsbackend, or nodestdlib bridge module name that embedders and local modules
// must not register or shadow.
func IsReservedInternalModule(name string) bool {
	trimmed := strings.TrimSpace(name)
	return trimmed == internalProcessModuleName ||
		fsbackend.IsReservedInternalModule(trimmed) ||
		nodestdlib.IsReservedInternalModule(trimmed)
}

// ReservedInternalModules returns the private internal module names hidden
// from public catalogs and listings for caps and runMode.
func ReservedInternalModules(caps HostCaps, runMode bool) []string {
	c := caps.Normalize()
	var out []string
	if c.HasProcess(runMode) || c.Exec {
		out = append(out, internalProcessModuleName)
	}
	if c.HasFS() {
		out = append(out, fsbackend.InternalBridgeModuleName, fsbackend.InternalGrepBridgeModuleName)
		if c.HasFSWrite() {
			out = append(out, fsbackend.InternalEditBridgeModuleName)
		}
	}
	return out
}

// ApplyOptions supplies host context when building host capability modules.
type ApplyOptions struct {
	// WorkDir is the primary effective working directory for local file/command
	// access. When WorkDirs is also set, WorkDir is prepended if not present.
	WorkDir string

	// WorkDirs optionally configures multiple workspace root directories.
	// The first entry (or WorkDir when set) is the initial working directory.
	WorkDirs []string

	// ConfineWorkDir, when true (--confine-workdir), strictly confines fs.* and
	// exec cwd to the union of all configured WorkDirs, blocking parent traversals
	// and escaping symlinks/Windows NTFS junctions.
	ConfineWorkDir bool

	// PathGuard optionally customizes extensible sensitive-path guardrails layered
	// on top of built-in defaults.
	PathGuard pathguard.PathGuardConfig

	// SecretValues optionally registers literal secret values (such as the active
	// model API key loaded from user config) so child process environments strip
	// matching entries and captured outputs redact them as "***".
	SecretValues []string

	// TrustMode reports whether --trust-mode was explicitly enabled by the user.
	TrustMode bool

	// RunMode indicates the script-runner entrypoint (`doro run`). When true,
	// `process` exposes argv, stdin.text()/read(), and exit(code).
	RunMode bool

	// CompatLegacyFS enables the explicit legacy filesystem rollback mode
	// (--compat-legacy-fs): bare require("fs") and globals fs/glob stay bound
	// to the legacy doro fs API (backed by the exact same PathGuard/Approval/
	// Receipts/FileDiff pipeline) while node:fs/promises, doro/edit, doro/grep,
	// and all Node.js stdlib built-ins remain mounted.
	CompatLegacyFS bool

	// ChildEnv returns a subprocess environment with recursion-guard markers attached.
	ChildEnv func(base []string) []string

	// InitialEnv optionally seeds the per-window process.env map (KEY=VALUE entries).
	// When nil and env/exec is enabled, os.Environ() is snapshotted and scrubbed of
	// reserved doro API keys.
	InitialEnv []string

	// EnvCaseInsensitive optionally overrides platform default case sensitivity for
	// per-window process.env lookup (default: true on Windows, false on Unix).
	EnvCaseInsensitive *bool

	// Argv optionally sets process.argv for script execution (e.g. ["doro", script, arg1, ...]).
	Argv []string

	// Stdin optionally provides the readable stream backing process.stdin.text().
	Stdin io.Reader

	// OnExecOutput is optionally invoked with real-time secret-redacted stdout/stderr
	// chunks produced by exec.run / $ (when not called with .quiet()).
	OnExecOutput func(stream, chunk string)

	// WindowState optionally supplies an externally managed per-window cwd/env
	// state (e.g. preserved across VM generations in a host pool).
	WindowState *WindowState

	// ExtraSecretEnvVars optionally lists extra env var names to classify as
	// developer secrets (hidden from process.env and stored in the per-window
	// secrets.Vault for explicit secretEnv passing).
	ExtraSecretEnvVars []string

	// Approval optionally sets a default dispatch-time per-action confirmation
	// engine for host operations in this build. A per-turn engine attached via
	// approval.WithEngine(ctx, eng) overrides this fallback. When both are nil,
	// ModeYOLO applies.
	Approval *approval.Engine

	// VMGeneration identifies the window/VM generation bound to the background
	// process manager (defaults to 1 when <= 0).
	VMGeneration int

	// MaxBGProcs optionally caps concurrent background processes per window
	// (defaults to bgproc.DefaultMaxProcs when <= 0).
	MaxBGProcs int

	onClose func(func() error)
}

// EffectiveWorkDirs returns the ordered, deduplicated list of configured workspace
// directories (combining WorkDir and WorkDirs).
func (o ApplyOptions) EffectiveWorkDirs() []string {
	var out []string
	seen := make(map[string]bool)
	add := func(dir string) {
		d := strings.TrimSpace(dir)
		if d == "" || seen[d] {
			return
		}
		seen[d] = true
		out = append(out, d)
	}
	add(o.WorkDir)
	for _, d := range o.WorkDirs {
		add(d)
	}
	return out
}

// RegisterCleanup registers a cleanup callback to be invoked when BuildResult.Close is called.
// Cleanups run in reverse registration order (LIFO). A later Close retries
// only callbacks that returned an error.
func (o *ApplyOptions) RegisterCleanup(fn func() error) {
	if o == nil || fn == nil || o.onClose == nil {
		return
	}
	o.onClose(fn)
}

// BuildResult holds the effective module registry, metadata, bootstrap scripts,
// diagnostics, and cleanup lifecycle produced by Build.
type BuildResult struct {
	// Registry is the composed ModuleRegistry ready to pass to mode.Options.Modules.
	Registry mode.ModuleRegistry

	// Static is the underlying *mode.StaticRegistry when non-nil, allowing callers
	// to register additional host modules (such as downstream MCP bridges or CLI
	// discovery metadata) while preserving private bindings on Registry.
	Static *mode.StaticRegistry

	// Caps is the normalized effective HostCaps built into this result.
	Caps HostCaps

	// RunMode records whether RunMode script process interfaces were built.
	RunMode bool

	// CompatLegacyFS records whether legacy fs/glob rollback mode was enabled.
	CompatLegacyFS bool

	// Modules lists sorted public native module names registered in Static.
	Modules []string

	// BootstrapScripts holds the auto-generated convenience-global bootstrap snippet(s).
	BootstrapScripts []string

	// MisuseHints supplies migration & unavailable-module hints.
	MisuseHints []mode.MisuseHint

	// UnavailableCapabilities lists intentionally omitted capabilities.
	UnavailableCapabilities []mode.UnavailableCapability

	// WindowState is the base per-window runtime state constructed for this build.
	WindowState *WindowState

	// FSBackend exposes the governed Node.js filesystem backend when caps.HasFS() is true.
	FSBackend *fsbackend.Backend

	closeMu   sync.Mutex
	cleanups  []func() error
	drainExec func(time.Duration) bool
}

// DrainExec waits up to timeout for any in-flight exec.run calls on this
// workspace to finish cleanup and live-output flushing. It returns true when
// no exec.run calls remain active.
func (r *BuildResult) DrainExec(timeout time.Duration) bool {
	if r == nil || r.drainExec == nil {
		return true
	}
	return r.drainExec(timeout)
}

// Close releases any resources registered during Build or added via AddCleanup /
// PrependCleanup in reverse registration order (LIFO). It is safe to call
// repeatedly or on a nil BuildResult; a later Close retries only failed callbacks.
func (r *BuildResult) Close() error {
	if r == nil {
		return nil
	}
	r.closeMu.Lock()
	defer r.closeMu.Unlock()
	var errs []error
	for i := len(r.cleanups) - 1; i >= 0; i-- {
		if r.cleanups[i] == nil {
			continue
		}
		if err := r.cleanups[i](); err != nil {
			errs = append(errs, err)
			continue
		}
		r.cleanups[i] = nil
	}
	return errors.Join(errs...)
}

// EnsureRegistry returns r.Static if non-nil, or creates a new *mode.StaticRegistry
// and binds it to both r.Static and r.Registry.
func (r *BuildResult) EnsureRegistry(loader mode.SourceLoader) *mode.StaticRegistry {
	if r.Static == nil {
		r.Static = mode.NewStaticRegistry(loader)
		if r.Registry == nil {
			r.Registry = r.Static
		}
	}
	return r.Static
}

// AddCleanup appends a cleanup callback to run when BuildResult.Close is called.
func (r *BuildResult) AddCleanup(fn func() error) {
	if r == nil || fn == nil {
		return
	}
	r.closeMu.Lock()
	r.cleanups = append(r.cleanups, fn)
	r.closeMu.Unlock()
}

// PrependCleanup registers a resource acquired before host modules were built.
// Close runs callbacks in reverse order (LIFO), so modules can still use it
// during their own cleanup.
func (r *BuildResult) PrependCleanup(fn func() error) {
	if r == nil || fn == nil {
		return
	}
	r.closeMu.Lock()
	r.cleanups = slices.Insert(r.cleanups, 0, fn)
	r.closeMu.Unlock()
}

// RefreshModules recomputes BuildResult.Modules from public native modules,
// excluding all private internal bridge modules.
func (r *BuildResult) RefreshModules() {
	if r == nil {
		return
	}
	if r.Static == nil {
		r.Modules = []string{}
		return
	}
	mods := slices.DeleteFunc(slices.Clone(r.Static.ListNative()), IsReservedInternalModule)
	slices.Sort(mods)
	if mods == nil {
		mods = []string{}
	}
	r.Modules = mods
}

// ApplyModeOptions populates opts.Modules and appends BuildResult's MisuseHints
// and UnavailableCapabilities without overwriting caller-provided entries.
func (r *BuildResult) ApplyModeOptions(opts mode.Options) mode.Options {
	if r == nil {
		opts.MisuseHints = appendMisuseHints(opts.MisuseHints, LegacyModuleMisuseHints())
		return opts
	}
	if r.Registry != nil {
		opts.Modules = r.Registry
	}
	opts.MisuseHints = appendMisuseHints(opts.MisuseHints, r.MisuseHints)
	opts.UnavailableCapabilities = appendUnavailableCaps(opts.UnavailableCapabilities, r.UnavailableCapabilities)
	return opts
}

// Build validates caps and trust-mode requirements, then positively registers
// the governed Node.js runtime (nodestdlib + fsbackend + doro/edit + doro/grep,
// or legacy fs under CompatLegacyFS) and neutral host modules (workspace, exec, $)
// onto a unified mode.StaticRegistry (optionally backed by sourceLoader).
func Build(ctx context.Context, caps HostCaps, opts ApplyOptions, sourceLoader mode.SourceLoader) (*BuildResult, error) {
	if err := caps.Validate(); err != nil {
		return nil, err
	}
	caps = caps.Normalize()

	if caps.RequiresTrustMode() && !opts.TrustMode {
		return nil, fmt.Errorf(
			"%w: host capabilities [%s] expose host access in-process without isolation (#5/#7) or approval (#17); model-generated code and read files may carry prompt injection — pass --trust-mode to explicitly opt in",
			ErrHostCapRequiresTrustMode, strings.Join(caps.TrustRequiredNames(), ", "),
		)
	}

	hints := misuseHintsFor(caps, opts.RunMode, opts.CompatLegacyFS)
	unavail := unavailableCapabilitiesFor(caps, opts.RunMode, opts.CompatLegacyFS)

	if ctx == nil {
		ctx = context.Background()
	}

	static := mode.NewStaticRegistry(sourceLoader)
	var cleanups []func() error
	applyOpts := opts
	applyOpts.onClose = func(fn func() error) {
		cleanups = append(cleanups, fn)
	}
	// Do not snapshot host environment variables into WindowState unless env/exec
	// is actually granted (and no caller-managed WindowState or InitialEnv was passed).
	if applyOpts.WindowState == nil && applyOpts.InitialEnv == nil && !caps.Env && !caps.Exec {
		applyOpts.InitialEnv = []string{}
	}

	res := &BuildResult{
		Registry:                static,
		Static:                  static,
		Caps:                    caps,
		RunMode:                 opts.RunMode,
		CompatLegacyFS:          opts.CompatLegacyFS,
		MisuseHints:             hints,
		UnavailableCapabilities: unavail,
	}

	fail := func(err error) (*BuildResult, error) {
		res.cleanups = cleanups
		_ = res.Close()
		return nil, err
	}

	effectiveWorkDirs := opts.EffectiveWorkDirs()
	effectiveGuardrails := opts.PathGuard

	ws, err := newWorkspace(applyOpts)
	if err != nil {
		return fail(err)
	}
	res.drainExec = ws.drainExec
	if ws.guard != nil {
		effectiveWorkDirs = ws.guard.Roots()
		effectiveGuardrails.HomeDir = ws.guard.HomeDir()
		effectiveGuardrails.UserConfigDir = ws.guard.UserConfigDir()
	}
	ws.fsAccess = caps.FS
	ws.bindRegistry(static)
	applyOpts.RegisterCleanup(ws.closeOwnedResources)
	res.WindowState = ws.state

	internals := make(map[string]map[string]any)
	var builtinRec builtinPackageRecord

	if caps.HasFS() {
		fsb, err := fsbackend.New(fsbackend.Config{
			FSAccess:           caps.FS,
			Guard:              ws.guard,
			WindowState:        ws.state,
			ResolveWindowState: ws.activeState,
			Approval:           ws.approval,
			Secrets:            ws.secrets,
			ExtraSecretNames:   ws.extraSecretNames,
		})
		if err != nil {
			return fail(fmt.Errorf("init fsbackend: %w", err))
		}
		res.FSBackend = fsb

		// Serve private fsbackend bridges exclusively through the overlay so they
		// never leak into ListNative(), require.available(), or help() catalogs.
		internals[fsbackend.InternalBridgeModuleName] = fsbackend.BuildNodeFSModule(fsb)
		internals[fsbackend.InternalGrepBridgeModuleName] = fsbackend.BuildDoroGrepModule(fsb)
		if caps.HasFSWrite() {
			internals[fsbackend.InternalEditBridgeModuleName] = fsbackend.BuildDoroEditModule(fsb)
		}
		if err := fsbackend.RegisterDoroHelperWrappers(static, caps.FS); err != nil {
			return fail(fmt.Errorf("register doro helpers: %w", err))
		}

		if opts.CompatLegacyFS {
			// Explicit rollback mode (--compat-legacy-fs): keep legacy fs & globals
			// active while STILL mounting node:fs/promises, doro/edit, doro/grep, and nodestdlib.
			var fsExports map[string]any
			var fsDesc string
			switch {
			case caps.HasFSWrite():
				fsExports = ws.fsModule()
				fsDesc = "legacy filesystem read/write/edit/list/grep/glob/stat/remove/diff (--compat-legacy-fs rollback mode)"
			case caps.Exec:
				fsExports = ws.readOnlyFSModule()
				fsDesc = "legacy filesystem inspection API (read, list, grep, glob, stat, diff; PathGuard restricts fs APIs and exec cwd checks, while launched exec subprocesses have no OS sandbox and may modify host files)"
			default:
				fsExports = ws.readOnlyFSModule()
				fsDesc = "legacy filesystem inspection (read, list, grep, glob, stat, diff) with PathGuard sensitive-path guardrails (interface restriction, not an OS sandbox)"
			}
			if err := static.RegisterNativeWithDescription("fs", fsDesc, fsExports); err != nil {
				return fail(fmt.Errorf("register legacy fs module: %w", err))
			}
			if err := fsbackend.RegisterNodeFSWrappers(static, false); err != nil {
				return fail(fmt.Errorf("register node:fs/promises compat wrapper: %w", err))
			}
			builtinRec.hasLegacyFS = true
		} else {
			// Default Node-first mode (#435/#436): mount governed node:fs / fs and
			// node:fs/promises / fs/promises without polluting globalThis.fs / globalThis.glob.
			if err := fsbackend.RegisterNodeFSWrappers(static, true); err != nil {
				return fail(fmt.Errorf("register node:fs wrappers: %w", err))
			}
		}
	}

	if caps.HasWorkspace() {
		if err := static.RegisterNativeWithDescription(
			"workspace",
			"window working directory controls (cd, pwd) converging with process.chdir/process.cwd",
			ws.workspaceModule(),
		); err != nil {
			return fail(fmt.Errorf("register workspace module: %w", err))
		}
	}

	if caps.Exec {
		if err := static.RegisterNativeWithDescription(
			"exec",
			"direct subprocess execution (exec.run, exec.start/status/logs/waitReady/waitExit/stop/restart/list) with secret scrubbing, secretEnv, and output bounds",
			ws.execModule(),
		); err != nil {
			return fail(fmt.Errorf("register exec module: %w", err))
		}
		if err := registerHostPackage(static, "$", dollarModuleSource, dollarHelp()); err != nil {
			return fail(fmt.Errorf("register $ module: %w", err))
		}
		builtinRec.hasDollar = true
		builtinRec.dollarPkgJSON = builtinHostPackageJSON
		builtinRec.dollarSource = dollarModuleSource
		// Keep private process helper for $.env(...) batch merging & validation.
		internals[internalProcessModuleName] = ws.processHostExports(caps.Env, opts.RunMode)
	}

	hostOverlay := &processOverlayRegistry{
		base:      static,
		internals: internals,
		builtin:   builtinRec,
		caps:      caps,
	}

	nodeBundle, err := nodestdlib.Install(hostOverlay, static, nodestdlib.Options{
		HostCaps:            caps,
		WindowState:         ws.state,
		ResolveWindowState:  ws.activeState,
		Guard:               ws.guard,
		Approval:            ws.approval,
		Scrubber:            ws.secrets,
		ExtraSecretEnvVars:  ws.extraSecretNames,
		ChildEnv:            ws.childEnv,
		Argv:                opts.Argv,
		RunMode:             opts.RunMode,
		ConfineWorkDir:      opts.ConfineWorkDir,
		PreserveHostProcess: false,
	})
	if err != nil {
		return fail(fmt.Errorf("install nodestdlib: %w", err))
	}

	hostOverlay.builtin.hasNodeStdlib = true
	hostOverlay.builtin.nodeBootstraps = slices.Clone(nodeBundle.BootstrapScripts)
	res.Registry = nodeBundle.Registry

	res.cleanups = cleanups
	res.RefreshModules()
	if res.Registry != nil {
		var modConfigured, modReal string
		if mountInfo, ok := sourceLoader.(interface {
			ConfiguredRoot() string
			RealRoot() string
		}); ok && mountInfo != nil {
			modConfigured = mountInfo.ConfiguredRoot()
			modReal = mountInfo.RealRoot()
		}
		res.AddCleanup(registerBoundaryMetadata(BoundaryMetadata{
			Caps:                 caps,
			WorkDirs:             effectiveWorkDirs,
			ConfineWorkDir:       opts.ConfineWorkDir,
			Guardrails:           effectiveGuardrails,
			RunMode:              opts.RunMode,
			CompatLegacyFS:       opts.CompatLegacyFS,
			HasSourceLoader:      sourceLoader != nil,
			ModulesDirConfigured: modConfigured,
			ModulesDirReal:       modReal,
		}, res.WindowState, static, hostOverlay, res.Registry))
	}

	var scripts []string
	scripts = append(scripts, nodeBundle.BootstrapScripts...)
	if globalsScript := generateGlobalsBootstrapJS(
		builtinRec.hasLegacyFS,
		caps.HasWorkspace(),
		caps.Exec,
		caps.Exec,
		false, // nodestdlib bootstrap already installs globalThis.process === require("process")
	); globalsScript != "" {
		scripts = append(scripts, globalsScript)
	}
	res.BootstrapScripts = scripts
	return res, nil
}

// Bare require probes package.json and sibling files before index.js. Keep
// bootstrap entirely in memory even when a local module mount is unavailable.
// Export the existing index aliases without importing local subpaths.
func registerHostPackage(reg *mode.StaticRegistry, name, source string, help *mode.PackageHelp) error {
	if err := reg.RegisterPackage(name, map[string]string{
		"package.json": builtinHostPackageJSON,
	}); err != nil {
		return err
	}
	return reg.RegisterSourceWithHelp("/node_modules/"+name+"/index.js", []byte(source), help)
}

// LegacyModuleMisuseHints returns migration hints for the removed "coding" and
// "readonly" preset facade modules so require("coding") and require("readonly")
// always return explicit guidance pointing to neutral modules.
func LegacyModuleMisuseHints() []mode.MisuseHint {
	return []mode.MisuseHint{
		{
			Module:  "coding",
			Message: `require("coding") was removed; use require("node:fs/promises"), require("doro/edit"), require("doro/grep"), require("exec"), require("workspace"), and require("$") instead`,
		},
		{
			Module:  "readonly",
			Message: `require("readonly") was removed; use require("node:fs/promises"), require("doro/grep"), and require("workspace") instead`,
		},
	}
}

// MisuseHints returns module migration and capability-availability hints for
// the given normalized HostCaps and RunMode (using default Node-first mode).
func MisuseHints(caps HostCaps, runMode bool) []mode.MisuseHint {
	return misuseHintsFor(caps, runMode, false)
}

func misuseHintsFor(caps HostCaps, runMode, compatLegacyFS bool) []mode.MisuseHint {
	caps = caps.Normalize()
	hints := LegacyModuleMisuseHints()

	if !caps.HasFS() {
		for _, mod := range []string{"fs", "node:fs", "fs/promises", "node:fs/promises", "doro/grep", "doro/edit"} {
			hints = append(hints, mode.MisuseHint{
				Module:  mod,
				Message: fmt.Sprintf(`module %q requires filesystem capability; enable --cap fs:read (read-only) or --cap fs (read/write)`, mod),
			})
		}
	} else {
		if !caps.HasFSWrite() {
			hints = append(hints, mode.MisuseHint{
				Module:  "doro/edit",
				Message: `module "doro/edit" requires write filesystem capability; enable --cap fs (currently --cap fs:read)`,
			})
		}
		if !compatLegacyFS {
			// Guide callers migrating from legacy doro fs.* methods to standard Node fs + doro helpers + session.diff().
			hints = append(hints,
				mode.MisuseHint{
					Module:  "fs",
					Member:  "edit",
					Message: `fs.edit() moved to require("doro/edit").edit(path, { target, replacement }) (or await import("doro/edit"))`,
				},
				mode.MisuseHint{
					Module:  "fs",
					Member:  "grep",
					Message: `fs.grep() moved to require("doro/grep").grep(pattern, opts) (or await import("doro/grep"))`,
				},
				mode.MisuseHint{
					Module:  "fs",
					Member:  "diff",
					Message: `fs.diff() moved to await session.diff(path?)`,
				},
				mode.MisuseHint{
					Module:  "fs",
					Member:  "list",
					Message: `fs.list() was replaced by standard Node.js await fs.promises.readdir(dir, { withFileTypes: true })`,
				},
				mode.MisuseHint{
					Module:  "fs",
					Member:  "remove",
					Message: `fs.remove() was replaced by standard Node.js await fs.promises.rm(path, { recursive: true, force: true })`,
				},
				mode.MisuseHint{
					Module:  "fs",
					Member:  "read",
					Message: `fs.read(path) was replaced by standard Node.js await fs.promises.readFile(path, "utf8")`,
				},
				mode.MisuseHint{
					Module:  "fs",
					Member:  "write",
					Message: `fs.write(path, data) was replaced by standard Node.js await fs.promises.writeFile(path, data, "utf8")`,
				},
			)
		}
	}

	if !caps.Exec {
		hints = append(hints,
			mode.MisuseHint{
				Module:  "exec",
				Message: `module "exec" requires command execution capability; enable --cap exec`,
			},
			mode.MisuseHint{
				Module:  "$",
				Message: `module "$" requires command execution capability; enable --cap exec`,
			},
		)
	}

	return hints
}

// UnavailableCapabilities returns intentionally omitted capability markers for
// help() introspection (using default Node-first mode).
func UnavailableCapabilities(caps HostCaps, runMode bool) []mode.UnavailableCapability {
	return unavailableCapabilitiesFor(caps, runMode, false)
}

func unavailableCapabilitiesFor(caps HostCaps, runMode, compatLegacyFS bool) []mode.UnavailableCapability {
	caps = caps.Normalize()
	var out []mode.UnavailableCapability
	if !caps.HasFS() {
		fsReason := "enable with --cap fs:read (read-only) or --cap fs (read/write)"
		if caps.Exec {
			fsReason = "enable with --cap fs:read (inspection-only) or --cap fs (read/write)"
		}
		out = append(out, mode.UnavailableCapability{
			Name:   "node:fs",
			Reason: fsReason,
		})
	} else if !caps.HasFSWrite() {
		out = append(out, mode.UnavailableCapability{
			Name:   "doro/edit",
			Reason: "enable with --cap fs (currently --cap fs:read)",
		})
	}
	if !caps.Exec {
		out = append(out, mode.UnavailableCapability{
			Name:   "exec",
			Reason: "enable with --cap exec",
		})
	}
	if !caps.Env {
		out = append(out, mode.UnavailableCapability{
			Name:   "process.env",
			Reason: "enable with --cap env or --cap exec",
		})
	}
	return out
}

func appendMisuseHints(existing, extra []mode.MisuseHint) []mode.MisuseHint {
	if len(extra) == 0 {
		return existing
	}
	out := slices.Clone(existing)
	for _, h := range extra {
		dup := false
		for _, cur := range out {
			if cur.Module == h.Module && cur.Member == h.Member {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, h)
		}
	}
	return out
}

func appendUnavailableCaps(existing, extra []mode.UnavailableCapability) []mode.UnavailableCapability {
	if len(extra) == 0 {
		return existing
	}
	out := slices.Clone(existing)
	for _, u := range extra {
		dup := false
		for _, cur := range out {
			if cur.Name == u.Name {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, u)
		}
	}
	return out
}

type builtinHostCapsProvider interface {
	builtinHostCaps() HostCaps
}

// BuiltinHostCapsForRegistry returns the authorized built-in HostCaps built
// into reg by hostcap.Build (following UnwrapModuleSources up to 16 layers),
// or (HostCaps{}, false) when reg does not originate from hostcap.Build.
func BuiltinHostCapsForRegistry(reg mode.ModuleRegistry) (HostCaps, bool) {
	cur := reg
	for range 16 {
		if cur == nil {
			return HostCaps{}, false
		}
		if p, ok := cur.(builtinHostCapsProvider); ok {
			return p.builtinHostCaps(), true
		}
		u, ok := cur.(interface{ UnwrapModuleSources() mode.ModuleRegistry })
		if !ok {
			return HostCaps{}, false
		}
		next := u.UnwrapModuleSources()
		if next == nil {
			return HostCaps{}, false
		}
		if reflect.ValueOf(cur).Comparable() && reflect.ValueOf(next).Comparable() && next == cur {
			return HostCaps{}, false
		}
		cur = next
	}
	if p, ok := cur.(builtinHostCapsProvider); ok {
		return p.builtinHostCaps(), true
	}
	return HostCaps{}, false
}

// processOverlayRegistry exposes private internal host bindings
// ("doro/internal/process", "doro/internal/fsbackend", "doro/internal/edit",
// "doro/internal/grep") to built-in JS wrappers while keeping them completely
// hidden from ListNative, ListAvailable, help(), require.available(), and
// capability catalogs.
type processOverlayRegistry struct {
	base      *mode.StaticRegistry
	internals map[string]map[string]any
	builtin   builtinPackageRecord
	caps      HostCaps
}

func (o *processOverlayRegistry) builtinHostCaps() HostCaps {
	if o == nil {
		return HostCaps{}
	}
	return o.caps.Normalize()
}

func (o *processOverlayRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if o != nil && o.internals != nil {
		if exports, ok := o.internals[name]; ok {
			return &mode.NativeModule{
				Name:    name,
				Exports: exports,
			}, true
		}
	}
	if o != nil && o.base != nil {
		return o.base.LookupNative(name)
	}
	return nil, false
}

func (o *processOverlayRegistry) CatalogNativeSource(owner mode.ModuleRegistry, name string) mode.ModuleRegistry {
	if owner != o || IsReservedInternalModule(name) {
		return nil
	}
	return o.base
}

func (o *processOverlayRegistry) UnwrapModuleSources() mode.ModuleRegistry {
	return o.base
}

func (o *processOverlayRegistry) UnwrapInMemoryHelp() mode.ModuleRegistry {
	return o.base
}

func (o *processOverlayRegistry) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	return mode.LoadSourceWithOrigin(o.base, virtualPath)
}

func (o *processOverlayRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if o.base != nil {
		return o.base.LoadSource(virtualPath)
	}
	return nil, mode.ErrModuleNotFound
}

func (o *processOverlayRegistry) ListNative() []string {
	if o == nil || o.base == nil {
		return nil
	}
	names := slices.DeleteFunc(slices.Clone(o.base.ListNative()), IsReservedInternalModule)
	slices.Sort(names)
	return names
}

func (o *processOverlayRegistry) ListAvailable() []mode.ModuleInfo {
	if o == nil || o.base == nil {
		return nil
	}
	return slices.DeleteFunc(mode.ModuleCandidates(o.base), func(info mode.ModuleInfo) bool {
		return IsReservedInternalModule(info.Name)
	})
}

// HostContextInitializer forwards StaticRegistry's Go-side context initializer
// so host.VMSpec.BindWindow can initialize externally owned WindowState.
func (o *processOverlayRegistry) HostContextInitializer() func(context.Context) {
	if o == nil || o.base == nil {
		return nil
	}
	return o.base.HostContextInitializer()
}

// ListSourcePackages forwards StaticRegistry's local source package listing.
func (o *processOverlayRegistry) ListSourcePackages() []string {
	if o.base == nil {
		return nil
	}
	return o.base.ListSourcePackages()
}
