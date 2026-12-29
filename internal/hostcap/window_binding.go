package hostcap

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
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
	release             func() error
	closed              bool
	vmGen               int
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
	// VMGeneration optionally provides the physical VM generation bound to this
	// window (used to namespace bgproc handles). When <= 0, each template-spawned
	// WindowState allocates a strictly increasing generation automatically.
	VMGeneration int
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
	decorate, _ := BindWindowWithCleanup(opts)
	return decorate
}

// BindWindowWithCleanup returns both the per-VM context decorator and an
// idempotent cleanup callback that closes any template-spawned WindowState
// (e.g. background processes and vault memory) and removes it from the shared
// build registry's spawned list when the physical VM closes, archives, or resets.
func BindWindowWithCleanup(opts BindWindowOptions) (func(context.Context) context.Context, func() error) {
	b := &windowBinding{
		vmGen:               opts.VMGeneration,
		cwd:                 opts.CWD,
		env:                 maps.Clone(opts.Env),
		unset:               slices.Clone(opts.Unset),
		changed:             opts.Changed,
		validateExternalCWD: opts.ValidateExternalCWD,
	}
	decorate := func(ctx context.Context) context.Context {
		// Embedders may already supply a dedicated state for this call.
		if explicitWindowStateFromContext(ctx) != nil {
			return ctx
		}
		ctx = pathguard.WithLiveCWDProvider(ctx, b)
		return context.WithValue(ctx, windowStateCtxKey{}, b)
	}
	return decorate, b.close
}

// CloseBoundWindow closes any template-spawned WindowState associated with a
// context decorated by BindWindow / BindWindowWithOptions / BindWindowWithCleanup
// and untracks it from the shared build registry. It is a safe no-op for
// externally owned WindowStates or undecorated contexts.
func CloseBoundWindow(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	b, ok := ctx.Value(windowStateCtxKey{}).(*windowBinding)
	if !ok || b == nil {
		return nil
	}
	return b.close()
}

func (b *windowBinding) close() error {
	b.mu.Lock()
	b.closed = true
	release := b.release
	b.release = nil
	b.mu.Unlock()
	if release != nil {
		return release()
	}
	return nil
}

// A host operation such as session.save, user.ask({secret:true}), or
// HostBridge VM binding needs the resolved WindowState at VM startup
// before any hostcap method runs.
func (w *workspace) bindRegistry(reg *mode.StaticRegistry) {
	reg.SetHostContextInitializer(func(ctx context.Context) {
		w.activeState(ctx)
	})
}

func (b *windowBinding) resolvedState() *WindowState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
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

func (b *windowBinding) resolve(base *WindowState, external bool, onSpawn func(*WindowState) func() error) *WindowState {
	b.mu.Lock()
	if b.state != nil {
		state := b.state
		b.mu.Unlock()
		return state
	}

	// A caller-owned state is authoritative across generations. Reapplying
	// an old logical snapshot would overwrite later host-side mutations.
	var validateExt func(string) (string, bool)
	var spawned *WindowState
	alreadyClosed := b.closed
	if external {
		b.state = base
		validateExt = b.validateExternalCWD
	} else {
		spawned = b.fromTemplate(base)
		b.state = spawned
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
	if spawned != nil {
		var release func() error
		if onSpawn != nil {
			release = onSpawn(spawned)
		} else {
			release = spawned.CloseResources
		}
		b.mu.Lock()
		if b.closed || alreadyClosed {
			b.mu.Unlock()
			if release != nil {
				_ = release()
			}
		} else {
			b.release = release
			b.mu.Unlock()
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
	clonedScrubber := base.secrets.Clone()
	clonedVault := secrets.NewVault(clonedScrubber)
	modelKeys := slices.Clone(base.modelKeyValues)
	if len(modelKeys) > 0 {
		clonedVault.RegisterModelKey(modelKeys...)
	}
	// Re-seed ONLY the initial template's hidden env vars from base.vault into
	// this window's isolated vault. Runtime Vault.Put handles in other windows
	// are never visible across concurrent windows sharing a registry.
	var hiddenNames []string
	if base.vault != nil && len(base.hiddenEnvNames) > 0 {
		seedEnv := make([]string, 0, len(base.hiddenEnvNames))
		for _, name := range base.hiddenEnvNames {
			if val, ok, err := base.vault.ResolveForSubprocess(name); err == nil && ok {
				seedEnv = append(seedEnv, name+"="+val)
			}
		}
		if len(seedEnv) > 0 {
			_, hiddenNames = clonedVault.SeedFromEnv(seedEnv, base.extraSecretNames)
		}
	}
	vmGen := b.vmGen
	if vmGen <= 0 {
		vmGen = int(base.nextSpawnGen.Add(1))
	}
	s := &WindowState{
		guard:            base.guard,
		secrets:          clonedScrubber,
		vault:            clonedVault,
		sharedVault:      false,
		tracker:          filediff.NewTrackerWithOptions(base.guard, clonedScrubber, filediff.TrackerOptions{ExtraSecretNames: base.extraSecretNames}),
		bgproc:           bgproc.NewManager(vmGen, base.maxBGProcs, clonedScrubber),
		bgSecrets:        newBGSecretStore(),
		approval:         base.approval,
		extraSecretNames: slices.Clone(base.extraSecretNames),
		hiddenEnvNames:   hiddenNames,
		modelKeyValues:   modelKeys,
		vmGen:            vmGen,
		maxBGProcs:       base.maxBGProcs,
		caseFold:         base.caseFold,
		cwd:              base.cwd,
		env:              maps.Clone(base.env),
		argv:             base.argv,
		stdin:            base.stdin,
	}
	s.nextSpawnGen.Store(int64(vmGen))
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
	bgMgr := w.activeBGProc(ctx)
	bgSec := w.activeBGSecrets(ctx)
	s.mu.RLock()
	child := &WindowState{
		guard:            s.guard,
		secrets:          s.secrets,
		vault:            s.vault,
		sharedVault:      true,
		tracker:          s.tracker,
		bgproc:           bgMgr,
		bgSecrets:        bgSec,
		approval:         s.approval,
		extraSecretNames: s.extraSecretNames,
		caseFold:         s.caseFold,
		cwd:              s.cwd,
		env:              maps.Clone(s.env),
	}
	s.mu.RUnlock()
	return WithWindowState(ctx, child)
}
