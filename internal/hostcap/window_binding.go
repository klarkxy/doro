package hostcap

import (
	"context"

	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/mode"
)

// WindowChange describes the resolved initial directory, a successful cd,
// or one explicit environment change. Never report the host environment.
type WindowChange = capstate.WindowChange

// BindWindowOptions configures a per-VM window binding.
type BindWindowOptions = capstate.BindWindowOptions

// BindWindow returns a context decorator for one physical VM.
func BindWindow(cwd string, env map[string]string, unset []string, changed func(WindowChange)) func(context.Context) context.Context {
	return capstate.BindWindow(cwd, env, unset, changed)
}

// BindWindowWithOptions returns a context decorator for one physical VM with
// optional external WindowState CWD reconciliation.
func BindWindowWithOptions(opts BindWindowOptions) func(context.Context) context.Context {
	return capstate.BindWindowWithOptions(opts)
}

// BindWindowWithCleanup returns both the per-VM context decorator and an
// idempotent cleanup callback.
func BindWindowWithCleanup(opts BindWindowOptions) (func(context.Context) context.Context, func() error) {
	return capstate.BindWindowWithCleanup(opts)
}

// CloseBoundWindow closes any template-spawned WindowState associated with a
// context decorated by BindWindow*.
func CloseBoundWindow(ctx context.Context) error {
	return capstate.CloseBoundWindow(ctx)
}

// A host operation such as session.save, user.ask({secret:true}), or
// HostBridge VM binding needs the resolved WindowState at VM startup
// before any hostcap method runs.
func (w *workspace) bindRegistry(reg *mode.StaticRegistry) {
	reg.SetHostContextInitializer(func(ctx context.Context) {
		w.activeState(ctx)
	})
}

// captureChildContext freezes both command lookup (PATH/PATHEXT) and the
// child's environment at exec.run invocation, before the worker goroutine
// starts. Later process.env or cd() statements only affect future commands.
func (w *workspace) captureChildContext(ctx context.Context) context.Context {
	ctx = w.withActiveCWD(ctx)
	s := w.activeState(ctx)
	bgMgr := w.activeBGProc(ctx)
	bgSec := w.activeBGSecrets(ctx)
	child := s.CloneForChild(bgMgr, bgSec)
	return WithWindowState(ctx, child)
}
