package window

import (
	"context"
	"fmt"
	"sync"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

// HostBridge binds a *Window directly to the physical *mode.Session VM managed
// by a *host.Manager so JS execution, `session.status()`, `session.reset()`,
// `session.restore()`, and `session.close()` all operate on the exact same VM.
//
// Usage:
//
//	bridge := window.NewHostBridge(baseModeOpts)
//	mgr, _ := host.NewManager(host.Config{VMFactory: bridge.VMFactory()})
//	mgr.Acquire(ctx, key, host.AcquireOptions{CWD: workdir})
//	win, _ := window.New(window.Config{
//	    HostBridge:         bridge,
//	    HostSessionControl: mgr.SessionControl(key),
//	})
type HostBridge struct {
	baseOpts mode.Options

	mu   sync.RWMutex
	win  *Window
	sess *mode.Session
}

// NewHostBridge creates a HostBridge whose VMFactory produces window-aware
// *mode.Session VMs for host.Manager.
func NewHostBridge(baseOpts mode.Options) *HostBridge {
	return &HostBridge{baseOpts: baseOpts}
}

// CurrentSession returns the live *mode.Session currently attached by host.Manager.
func (b *HostBridge) CurrentSession() *mode.Session {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.sess
}

// attachWindow associates w with this bridge and ensures the currently active
// host VM (if already acquired before window.New) receives window globals.
func (b *HostBridge) attachWindow(w *Window) error {
	b.mu.Lock()
	b.win = w
	sess := b.sess
	b.mu.Unlock()

	if sess == nil || sess.Closed() {
		return fmt.Errorf("window: host bridge has no live session; call host.Manager.Acquire before window.New")
	}
	return w.bootstrapSession(sess)
}

// VMFactory returns a host.VMFactory that constructs *mode.Session VMs wired
// with window's reentrant actor rules, `doro/window` module overlay, and frozen
// globals (`session`, `user`, optional `doro`).
func (b *HostBridge) VMFactory() host.VMFactory {
	return func(ctx context.Context, _ host.VMSpec) (host.VM, error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}

		b.mu.RLock()
		w := b.win
		b.mu.RUnlock()

		var (
			sess *mode.Session
			err  error
		)
		if w != nil {
			sess, err = w.createBootstrappedSession(b.baseOpts)
		} else {
			// Acquire happened before window.New: mount a dynamic proxy registry
			// whose exports resolve lazily once window.New attaches `w`.
			sess, err = b.createDeferredSession()
		}
		if err != nil {
			return nil, err
		}

		b.mu.Lock()
		b.sess = sess
		b.mu.Unlock()

		return &bridgedHostVM{
			bridge: b,
			sess:   sess,
		}, nil
	}
}

func (b *HostBridge) createDeferredSession() (*mode.Session, error) {
	opts := b.baseOpts
	opts.Modules = &deferredWindowOverlayRegistry{
		base:   opts.Modules,
		bridge: b,
	}
	baseOnTurn := opts.OnTurnEvent
	opts.OnTurnEvent = func(ev mode.TurnEvent) {
		b.mu.RLock()
		w := b.win
		b.mu.RUnlock()
		if w != nil && w.isInternalSubmitActive() {
			return
		}
		if baseOnTurn != nil {
			baseOnTurn(ev)
		}
	}
	// Default human actor is "user"; ensure reentrant support is always enabled.
	if !containsString(opts.ReentrantActors, "user") {
		opts.ReentrantActors = append(append([]string(nil), opts.ReentrantActors...), "user")
	}
	return mode.New(opts)
}

type bridgedHostVM struct {
	bridge *HostBridge
	sess   *mode.Session
}

func (v *bridgedHostVM) ID() string { return v.sess.ID() }
func (v *bridgedHostVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	return v.sess.Submit(ctx, req)
}
func (v *bridgedHostVM) Closed() bool { return v.sess.Closed() }
func (v *bridgedHostVM) Close() error {
	v.bridge.mu.Lock()
	if v.bridge.sess == v.sess {
		v.bridge.sess = nil
	}
	v.bridge.mu.Unlock()
	return v.sess.Close()
}
func (v *bridgedHostVM) UnwrapVM() host.VM { return v.sess }

type deferredWindowOverlayRegistry struct {
	base   mode.ModuleRegistry
	bridge *HostBridge
}

func (d *deferredWindowOverlayRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if name == internalWindowModuleName {
		d.bridge.mu.RLock()
		w := d.bridge.win
		d.bridge.mu.RUnlock()
		if w != nil {
			return &mode.NativeModule{
				Name:    internalWindowModuleName,
				Exports: w.windowModuleExports(),
			}, true
		}
	}
	if d.base != nil {
		return d.base.LookupNative(name)
	}
	return nil, false
}

func (d *deferredWindowOverlayRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if d.base != nil {
		return d.base.LoadSource(virtualPath)
	}
	return nil, mode.ErrModuleNotFound
}

func (d *deferredWindowOverlayRegistry) ListNative() []string {
	if d.base != nil {
		return d.base.ListNative()
	}
	return nil
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
