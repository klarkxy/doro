package hostcap

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

// WindowChange describes the resolved initial directory, a successful cd,
// or one explicit environment change. Never report the host environment.
type WindowChange struct {
	InitialCWD      string
	CWD             string
	Key             string
	Value           string
	Deleted         bool
	CaseInsensitive bool
}

// A windowBinding belongs to a single VM. Locate the actual preset state on
// first use so a shared registry retains its original guard, scrubber, argv,
// callbacks and custom InitialEnv without rebuilding the preset or MCP bridge.
type windowBinding struct {
	mu                  sync.Mutex
	state               *WindowState
	cwd                 string
	env                 map[string]string
	unset               []string
	changed             func(WindowChange)
	validateExternalCWD func(string) (resolved string, ok bool)
}

// BindWindowOptions configures a per-VM window binding.
type BindWindowOptions struct {
	CWD     string
	Env     map[string]string
	Unset   []string
	Changed func(WindowChange)
	// ValidateExternalCWD optionally validates/reconciles the active CWD of an
	// externally managed WindowState during VM binding (e.g. archive wake/reset).
	// When ok is true and resolved != "", the external WindowState's CWD is
	// updated to resolved before publishing WindowChange.
	ValidateExternalCWD func(string) (resolved string, ok bool)
}

// BindWindow returns a context decorator for one physical VM. Reuse the
// decorator across turns and background work, never across VMs.
func BindWindow(cwd string, env map[string]string, unset []string, changed func(WindowChange)) func(context.Context) context.Context {
	return BindWindowWithOptions(BindWindowOptions{
		CWD:     cwd,
		Env:     env,
		Unset:   unset,
		Changed: changed,
	})
}

// BindWindowWithOptions returns a context decorator for one physical VM with
// optional external WindowState CWD reconciliation.
func BindWindowWithOptions(opts BindWindowOptions) func(context.Context) context.Context {
	b := &windowBinding{
		cwd:                 opts.CWD,
		env:                 maps.Clone(opts.Env),
		unset:               slices.Clone(opts.Unset),
		changed:             opts.Changed,
		validateExternalCWD: opts.ValidateExternalCWD,
	}
	return func(ctx context.Context) context.Context {
		// Embedders may already supply a dedicated state for this call.
		if WindowStateFromContext(ctx) != nil {
			return ctx
		}
		ctx = pathguard.WithLiveCWDProvider(ctx, b)
		return context.WithValue(ctx, windowStateCtxKey{}, b)
	}
}

// A host operation such as session.save can capture the directory before
// any preset method runs. Establish a caller-managed window at VM startup
// instead of using the previous generation's possibly stale directory.
func (w *workspace) bindRegistry(reg *mode.StaticRegistry) {
	if !w.externalState {
		reg.SetHostContextInitializer(nil)
		return
	}
	reg.SetHostContextInitializer(func(ctx context.Context) {
		w.activeState(ctx)
	})
}

// CurrentCWD implements pathguard.CWDProvider.
func (b *windowBinding) CurrentCWD() string {
	return b.currentCWD()
}

func (b *windowBinding) currentCWD() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != nil {
		return b.state.CWD()
	}
	return b.cwd
}

func (b *windowBinding) resolve(base *WindowState, external bool) *WindowState {
	b.mu.Lock()
	if b.state != nil {
		state := b.state
		b.mu.Unlock()
		return state
	}

	// A caller-owned state is authoritative across generations. Reapplying
	// an old logical snapshot would overwrite later host-side mutations.
	var validateExt func(string) (string, bool)
	if external {
		b.state = base
		validateExt = b.validateExternalCWD
	} else {
		b.state = b.fromTemplate(base)
	}
	state := b.state
	initial := state.CWD()
	b.env, b.unset = nil, nil
	b.mu.Unlock()
	if external && validateExt != nil {
		if resolved, ok := validateExt(initial); ok && resolved != "" {
			if resolved != initial {
				state.setCWD(resolved)
			}
			initial = resolved
		}
	}
	if b.changed != nil && initial != "" {
		change := WindowChange{InitialCWD: initial, CaseInsensitive: state.caseFold}
		if external {
			change.CWD = initial
			if state.guard != nil {
				change.InitialCWD = state.guard.PrimaryRoot()
			}
		}
		b.changed(change)
	}
	return state
}

func (b *windowBinding) fromTemplate(base *WindowState) *WindowState {
	base.mu.RLock()
	s := &WindowState{
		guard: base.guard, secrets: base.secrets, caseFold: base.caseFold,
		cwd: base.cwd, env: maps.Clone(base.env),
		argv: base.argv, stdin: base.stdin,
	}
	base.mu.RUnlock()
	// Capture must not perform filesystem I/O on the event loop. As with
	// WithCWD, the workspace guard resolves this path when it is used.
	if b.cwd != "" {
		s.cwd = b.cwd
	}
	for _, key := range b.unset {
		s.EnvDelete(key)
	}
	for _, key := range slices.Sorted(maps.Keys(b.env)) {
		// Use the same validation as process.env. An inadmissible override
		// (e.g. a reserved model key) must not enter the window or child env.
		_ = s.EnvSet(key, b.env[key])
	}
	return s
}

// Observe the calling VM, never install a generation-specific callback on
// a WindowState owned by an embedder. WithWindowState still takes priority.
func notifyWindowChange(ctx context.Context, change WindowChange) {
	if ctx != nil {
		if b, ok := ctx.Value(windowStateCtxKey{}).(*windowBinding); ok && b.changed != nil {
			b.changed(change)
		}
	}
}

// captureChildContext freezes both command lookup (PATH/PATHEXT) and the
// child's environment at exec.run invocation, before the worker goroutine
// starts. Later process.env or cd() statements only affect future commands.
func (w *workspace) captureChildContext(ctx context.Context) context.Context {
	ctx = w.withActiveCWD(ctx)
	s := w.activeState(ctx)
	s.mu.RLock()
	child := &WindowState{
		guard: s.guard, secrets: s.secrets, caseFold: s.caseFold,
		cwd: s.cwd, env: maps.Clone(s.env),
	}
	s.mu.RUnlock()
	return WithWindowState(ctx, child)
}
