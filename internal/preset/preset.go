// Package preset manages named module presets that register controlled
// capabilities into a doro mode module registry.
//
// All CLI modes default to zero presets and zero modules; capabilities are
// enabled only when the caller explicitly selects one or more presets.
package preset

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/doro/mode"
)

var (
	// ErrInvalidPresetName indicates a malformed or empty preset name.
	ErrInvalidPresetName = errors.New("invalid preset name")

	// ErrDuplicatePreset indicates a preset with the same name is already registered.
	ErrDuplicatePreset = errors.New("preset already registered")

	// ErrUnknownPreset indicates a requested preset name is not registered.
	ErrUnknownPreset = errors.New("unknown preset")

	// ErrPresetRequiresTrustMode indicates a preset cannot be applied without --trust-mode.
	ErrPresetRequiresTrustMode = errors.New("preset requires --trust-mode")

	// ErrPresetConflict indicates two selected presets register conflicting capabilities
	// (such as combining coding and readonly presets).
	ErrPresetConflict = errors.New("conflicting presets")
)

// PromptContext supplies effective runtime and workspace metadata when rendering
// a preset's concise, model-facing system prompt section.
type PromptContext struct {
	WorkDir             string
	WorkDirs            []string
	ConfineWorkDir      bool
	DynamicWorkDir      bool // true when each session may choose its own CWD (e.g. unpinned ACP)
	GlobalsBootstrapped bool
	HasOtherCaps        bool
}

// PromptProvider is optionally implemented by a Preset to co-locate its concise
// model-facing capability description alongside its module registration logic.
type PromptProvider interface {
	PromptSection(ctx PromptContext) string
	OwnedModules() []string
}

// GlobalsProvider is optionally implemented by a Preset to supply JavaScript
// bootstrap code that installs convenience window globals for its modules.
type GlobalsProvider interface {
	GlobalsBootstrapJS() string
}

// ConflictProvider is optionally implemented by a Preset to declare mutually
// exclusive preset names enforced symmetrically during Registry.Resolve.
type ConflictProvider interface {
	ConflictingPresets() []string
}

// Info describes a registered preset's static metadata.
type Info struct {
	Name              string `json:"name"`
	Description       string `json:"description"`
	RequiresTrustMode bool   `json:"requires_trust_mode"`
}

// ApplyOptions supplies host context when applying presets to a module registry.
type ApplyOptions struct {
	// WorkDir is the primary effective working directory for presets that access
	// local files or commands. When WorkDirs is also set, WorkDir is prepended if
	// not already present.
	WorkDir string

	// WorkDirs optionally configures multiple workspace root directories.
	// The first entry (or WorkDir when set) is the initial working directory.
	WorkDirs []string

	// ConfineWorkDir, when true (--confine-workdir), strictly confines fs.* and
	// exec cwd to the union of all configured WorkDirs, blocking parent traversals
	// and escaping symlinks/Windows NTFS junctions. When false (default), relative
	// paths follow the workspace cwd and explicit cross-directory / absolute paths
	// are permitted subject to sensitive-path guardrails.
	ConfineWorkDir bool

	// PathGuard optionally customizes extensible sensitive-path guardrails layered
	// on top of built-in defaults.
	PathGuard PathGuardConfig

	// SecretValues optionally registers literal secret values (such as the active
	// model API key loaded from user config) so child process environments strip
	// matching entries and captured outputs redact them as "***".
	SecretValues []string

	// TrustMode reports whether --trust-mode was explicitly enabled by the user.
	TrustMode bool

	// ChildEnv returns a subprocess environment with recursion-guard markers attached.
	// Presets that spawn child processes (such as coding exec tools) should apply this.
	ChildEnv func(base []string) []string

	// InitialEnv optionally seeds the per-window process.env map (KEY=VALUE entries).
	// When nil, os.Environ() is snapshotted and scrubbed of doro API keys.
	InitialEnv []string

	// EnvCaseInsensitive optionally overrides platform default case sensitivity for
	// per-window process.env lookup (default: true on Windows, false on Unix).
	EnvCaseInsensitive *bool

	// Argv optionally sets process.argv for script execution (e.g. ["doro", script, arg1, ...]).
	Argv []string

	// Stdin optionally provides the readable stream backing process.stdin.text().
	// Bindings of this registry share one cached read. Supply separate
	// WindowStates when different sessions should read different streams.
	Stdin io.Reader

	// OnExit is optionally invoked by process.exit(code) before unwinding execution.
	OnExit func(code int)

	// OnExecOutput is optionally invoked with real-time secret-redacted stdout/stderr
	// chunks produced by exec.run / $ (when not called with .quiet()).
	OnExecOutput func(stream, chunk string)

	// OnConsoleOutput is optionally invoked with real-time secret-redacted console
	// lines (level: "log"|"info"|"debug"|"warn"|"error") in streaming script runners.
	OnConsoleOutput func(level, message string)

	// WindowState optionally supplies an externally managed per-window cwd/env
	// state (e.g. preserved across VM generations in a host pool). When nil, each
	// CodingPreset.Apply allocates a fresh isolated WindowState; callers sharing
	// one registry across multiple sessions may also attach per-session state via
	// WithWindowState(ctx, ws).
	WindowState *WindowState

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

// Preset registers a cohesive set of host modules into a controlled mode.StaticRegistry.
type Preset interface {
	Name() string
	Description() string
	RequiresTrustMode() bool
	Apply(ctx context.Context, opts ApplyOptions, reg *mode.StaticRegistry) error
}

// FuncPreset is a convenience Preset implementation backed by a function.
type FuncPreset struct {
	PresetName        string
	PresetDescription string
	NeedsTrustMode    bool
	ApplyFunc         func(ctx context.Context, opts ApplyOptions, reg *mode.StaticRegistry) error
}

// Name returns the preset name.
func (f FuncPreset) Name() string { return f.PresetName }

// Description returns the preset description.
func (f FuncPreset) Description() string { return f.PresetDescription }

// RequiresTrustMode reports whether this preset requires --trust-mode.
func (f FuncPreset) RequiresTrustMode() bool { return f.NeedsTrustMode }

// Apply invokes ApplyFunc if non-nil.
func (f FuncPreset) Apply(ctx context.Context, opts ApplyOptions, reg *mode.StaticRegistry) error {
	if f.ApplyFunc == nil {
		return nil
	}
	return f.ApplyFunc(ctx, opts, reg)
}

// BuildResult holds the effective module registry and metadata produced by Registry.Build.
type BuildResult struct {
	// Registry is nil when neither presets nor a SourceLoader were configured (zero modules).
	Registry *mode.StaticRegistry
	Presets  []Info
	Modules  []string

	closeMu  sync.Mutex
	cleanups []func() error
}

// Close releases any resources registered by applied presets in reverse order.
// It is safe to call repeatedly or on a nil BuildResult.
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

// Registry stores named presets and builds unified mode module registries from them.
type Registry struct {
	mu      sync.RWMutex
	presets map[string]Preset
}

// NewRegistry creates an empty preset Registry (zero built-in presets).
func NewRegistry() *Registry {
	return &Registry{
		presets: make(map[string]Preset),
	}
}

// Register adds a preset to the registry.
func (r *Registry) Register(p Preset) error {
	if r == nil {
		return errors.New("preset registry is nil")
	}
	if p == nil {
		return fmt.Errorf("%w: preset is nil", ErrInvalidPresetName)
	}
	name := strings.TrimSpace(p.Name())
	if !isValidPresetName(name) {
		return fmt.Errorf("%w: %q (must start with a-z/0-9 and contain only a-z, 0-9, '-', '_')", ErrInvalidPresetName, name)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.presets[name]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicatePreset, name)
	}
	r.presets[name] = p
	return nil
}

// Get looks up a preset by name.
func (r *Registry) Get(name string) (Preset, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	p, ok := r.presets[strings.TrimSpace(name)]
	r.mu.RUnlock()
	return p, ok
}

// Names returns all registered preset names in sorted order.
func (r *Registry) Names() []string {
	if r == nil {
		return []string{}
	}
	r.mu.RLock()
	names := make([]string, 0, len(r.presets))
	for name := range r.presets {
		names = append(names, name)
	}
	r.mu.RUnlock()
	slices.Sort(names)
	return names
}

// List returns static metadata for all registered presets in sorted order.
func (r *Registry) List() []Info {
	if r == nil {
		return []Info{}
	}
	r.mu.RLock()
	names := make([]string, 0, len(r.presets))
	for name := range r.presets {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]Info, 0, len(names))
	for _, name := range names {
		p := r.presets[name]
		out = append(out, Info{
			Name:              name,
			Description:       p.Description(),
			RequiresTrustMode: p.RequiresTrustMode(),
		})
	}
	r.mu.RUnlock()
	return out
}

// Resolve validates and deduplicates requested preset names while preserving order.
// An empty slice resolves to zero presets. Unknown names fail immediately and list
// all currently known presets.
func (r *Registry) Resolve(names []string) ([]Preset, error) {
	if len(names) == 0 {
		return nil, nil
	}

	known := r.Names()
	resolved := make([]Preset, 0, len(names))
	seen := make(map[string]bool, len(names))

	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, fmt.Errorf("%w: empty preset name", ErrInvalidPresetName)
		}
		if seen[name] {
			continue
		}
		p, ok := r.Get(name)
		if !ok {
			if len(known) == 0 {
				return nil, fmt.Errorf("%w %q (no presets are currently registered)", ErrUnknownPreset, name)
			}
			return nil, fmt.Errorf("%w %q (known presets: %s)", ErrUnknownPreset, name, strings.Join(known, ", "))
		}
		seen[name] = true
		resolved = append(resolved, p)
	}
	for _, p := range resolved {
		cp, ok := p.(ConflictProvider)
		if !ok {
			continue
		}
		for _, conflict := range cp.ConflictingPresets() {
			c := strings.TrimSpace(conflict)
			if c != "" && seen[c] {
				return nil, fmt.Errorf("%w: presets %q and %q cannot be combined", ErrPresetConflict, strings.TrimSpace(p.Name()), c)
			}
		}
	}
	return resolved, nil
}

// Build resolves the requested presets, enforces preset trust-mode requirements,
// and applies them onto a unified mode.StaticRegistry (optionally backed by sourceLoader).
//
// When no presets are requested and sourceLoader is nil, Build returns a BuildResult
// with Registry == nil (zero modules).
func (r *Registry) Build(ctx context.Context, names []string, opts ApplyOptions, sourceLoader mode.SourceLoader) (*BuildResult, error) {
	resolved, err := r.Resolve(names)
	if err != nil {
		return nil, err
	}

	for _, p := range resolved {
		if p.RequiresTrustMode() && !opts.TrustMode {
			return nil, fmt.Errorf("%w: preset %q requires --trust-mode because it exposes host capabilities without isolation or approval", ErrPresetRequiresTrustMode, p.Name())
		}
	}

	infos := make([]Info, 0, len(resolved))
	for _, p := range resolved {
		infos = append(infos, Info{
			Name:              strings.TrimSpace(p.Name()),
			Description:       p.Description(),
			RequiresTrustMode: p.RequiresTrustMode(),
		})
	}

	if len(resolved) == 0 && sourceLoader == nil {
		return &BuildResult{
			Registry: nil,
			Presets:  infos,
			Modules:  []string{},
		}, nil
	}

	if ctx == nil {
		ctx = context.Background()
	}

	reg := mode.NewStaticRegistry(sourceLoader)
	var cleanups []func() error
	applyOpts := opts
	applyOpts.onClose = func(fn func() error) {
		cleanups = append(cleanups, fn)
	}

	res := &BuildResult{
		Registry: reg,
		Presets:  infos,
	}

	for _, p := range resolved {
		if err := p.Apply(ctx, applyOpts, reg); err != nil {
			res.cleanups = cleanups
			_ = res.Close()
			return nil, fmt.Errorf("apply preset %q: %w", p.Name(), err)
		}
	}

	res.cleanups = cleanups
	mods := reg.ListNative()
	if mods == nil {
		mods = []string{}
	}
	res.Modules = mods
	return res, nil
}

// BootstrapScripts returns the individual JS bootstrap snippets for all
// selected presets that implement GlobalsProvider (in deduplicated selection
// order). Running each snippet in its own Submit call isolates lexical
// declarations, ASI boundaries, and "use strict" directives across presets.
func (r *Registry) BootstrapScripts(names []string) []string {
	if r == nil || len(names) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(names))
	var scripts []string
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		p, ok := r.Get(name)
		if !ok {
			continue
		}
		gp, ok := p.(GlobalsProvider)
		if !ok {
			continue
		}
		if code := strings.TrimSpace(gp.GlobalsBootstrapJS()); code != "" {
			scripts = append(scripts, code)
		}
	}
	return scripts
}

// BootstrapSession silently executes each selected preset's GlobalsBootstrapJS
// snippet in its own Bootstrap call so snippets never collide on top-level
// lexical bindings, ASI boundaries, or "use strict" prologues, and never bump
// turn_seq or bind _ / _<n> / _error.
func (r *Registry) BootstrapSession(ctx context.Context, sess *mode.Session, names []string) error {
	if sess == nil || sess.Closed() {
		return nil
	}
	for _, script := range r.BootstrapScripts(names) {
		if err := sess.Bootstrap(ctx, script); err != nil {
			return err
		}
	}
	return nil
}

// BootstrapScript returns the combined JS bootstrap code for all selected
// presets that implement GlobalsProvider, isolating each snippet in an IIFE
// boundary to prevent cross-snippet lexical or ASI collisions.
func (r *Registry) BootstrapScript(names []string) string {
	scripts := r.BootstrapScripts(names)
	if len(scripts) == 0 {
		return ""
	}
	if len(scripts) == 1 {
		return scripts[0]
	}
	wrapped := make([]string, len(scripts))
	for i, s := range scripts {
		wrapped[i] = ";(function(){\n" + s + "\n})();"
	}
	return strings.Join(wrapped, "\n")
}

func isValidPresetName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLower && !isDigit {
				return false
			}
			continue
		}
		if !isLower && !isDigit && c != '-' && c != '_' {
			return false
		}
	}
	return true
}
