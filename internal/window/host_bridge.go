package window

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

// HostBridgeConfig configures a HostBridge binding one logical host session
// (`Key`) to a *Window so host.Manager and Window execute on the exact same
// physical *mode.Session VM while ignoring other session keys and ephemeral VMs.
type HostBridgeConfig struct {
	// Key is the logical host.SessionKey owned by the attached Window.
	// Other session keys and ephemeral VMs created on the same host.Manager
	// are served by BaseModeOptions without touching this bridge's session slot.
	Key host.SessionKey
	// HumanActor is the human actor name (defaults to "user") registered in
	// mode.Options.ReentrantActors before window.New attaches.
	HumanActor string
	// BaseModeOptions configures newly created *mode.Session instances when
	// BuildModeOptions is nil.
	BaseModeOptions mode.Options
	// BuildModeOptions optionally builds per-generation mode.Options (and an
	// optional per-generation cleanup hook invoked when that VM closes) from
	// host.VMSpec so spec.CWD and spec.Env are materialized into preset registries.
	BuildModeOptions func(ctx context.Context, spec host.VMSpec) (mode.Options, func() error, error)
}

// HostBridge binds a *Window directly to the physical *mode.Session VM managed
// by a *host.Manager for a single logical SessionKey so JS execution,
// `session.status()`, `session.archive()`, `session.restore()`, `session.reset()`,
// and `session.close()` all operate on the exact same VM.
type HostBridge struct {
	key        host.SessionKey
	humanActor string
	baseOpts   mode.Options
	buildOpts  func(ctx context.Context, spec host.VMSpec) (mode.Options, func() error, error)

	mu            sync.RWMutex
	win           *Window
	sess          *mode.Session
	activeModules []string
}

// NewHostBridge creates a HostBridge bound to key using baseOpts (with default
// human actor "user"). Use NewHostBridgeWithConfig to customize HumanActor.
func NewHostBridge(key host.SessionKey, baseOpts mode.Options) *HostBridge {
	return NewHostBridgeWithConfig(HostBridgeConfig{
		Key:             key,
		BaseModeOptions: baseOpts,
	})
}

// NewHostBridgeWithConfig creates a HostBridge from cfg.
func NewHostBridgeWithConfig(cfg HostBridgeConfig) *HostBridge {
	humanActor := strings.TrimSpace(cfg.HumanActor)
	if humanActor == "" {
		humanActor = "user"
	}
	return &HostBridge{
		key:        cfg.Key.Normalize(),
		humanActor: humanActor,
		baseOpts:   cfg.BaseModeOptions,
		buildOpts:  cfg.BuildModeOptions,
	}
}

// Key returns the normalized host.SessionKey bound to this bridge.
func (b *HostBridge) Key() host.SessionKey {
	return b.key
}

// CurrentSession returns the live *mode.Session currently attached by host.Manager
// for this bridge's SessionKey.
func (b *HostBridge) CurrentSession() *mode.Session {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.sess
}

func (b *HostBridge) registeredModules() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return slices.Clone(b.activeModules)
}

// attachWindow validates that the bridge's session is live and that the human
// actor matches, binds w to the bridge, and mounts window globals. On any
// error, b.win is rolled back so the bridge remains cleanly retryable.
func (b *HostBridge) attachWindow(w *Window) error {
	if w.user.Name() != b.humanActor {
		return fmt.Errorf("%w: HostBridge HumanActor (%q) must match Window HumanActor (%q)",
			mode.ErrInvalidArgument, b.humanActor, w.user.Name())
	}

	b.mu.Lock()
	sess := b.sess
	if sess == nil || sess.Closed() {
		b.mu.Unlock()
		return fmt.Errorf("window: host bridge has no live session for key %q; call host.Manager.Acquire before window.New", b.key.String())
	}
	prevWin := b.win
	b.win = w
	b.mu.Unlock()

	if err := w.bootstrapSession(sess); err != nil {
		b.mu.Lock()
		if b.win == w {
			b.win = prevWin
		}
		b.mu.Unlock()
		return err
	}
	return nil
}

// detachWindow unbinds w from this bridge on Window.Close so future host VMs
// never mount globals belonging to a closed Window and a new Window can attach.
func (b *HostBridge) detachWindow(w *Window) {
	b.mu.Lock()
	if b.win == w {
		b.win = nil
	}
	b.mu.Unlock()
}

// VMFactory returns a host.VMFactory that constructs *mode.Session VMs for
// host.Manager. Only non-ephemeral VMs matching b.key are bound into this
// bridge and receive window globals; other keys and ephemeral VMs receive
// independent *mode.Session instances without affecting this Window.
func (b *HostBridge) VMFactory() host.VMFactory {
	return func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}

		opts := b.baseOpts
		var cleanup func() error
		if b.buildOpts != nil {
			var err error
			opts, cleanup, err = b.buildOpts(ctx, spec)
			if err != nil {
				return nil, err
			}
		}

		// Isolate: ephemeral runs and unrelated session keys must NEVER overwrite
		// or clear this Window's bound session slot.
		if spec.Ephemeral || spec.Key.Normalize() != b.key {
			s, err := mode.New(opts)
			if err != nil {
				if cleanup != nil {
					_ = cleanup()
				}
				return nil, err
			}
			if cleanup != nil {
				return &cleanupHostVM{sess: s, cleanup: cleanup}, nil
			}
			return s, nil
		}

		b.mu.RLock()
		w := b.win
		b.mu.RUnlock()

		var modNames []string
		if opts.Modules != nil {
			modNames = opts.Modules.ListNative()
		}

		var (
			sess *mode.Session
			err  error
		)
		if w != nil && !w.Closed() {
			sess, err = w.createBootstrappedSession(opts)
		} else {
			// Acquire happened before window.New: mount a dynamic proxy registry
			// whose exports resolve once window.New attaches `w`.
			sess, err = b.createDeferredSession(opts)
		}
		if err != nil {
			if cleanup != nil {
				_ = cleanup()
			}
			return nil, err
		}

		b.mu.Lock()
		b.sess = sess
		b.activeModules = modNames
		b.mu.Unlock()

		return &bridgedHostVM{
			bridge:  b,
			sess:    sess,
			cleanup: cleanup,
		}, nil
	}
}

func (b *HostBridge) createDeferredSession(opts mode.Options) (*mode.Session, error) {
	opts.Modules = &deferredWindowOverlayRegistry{
		base:   opts.Modules,
		bridge: b,
	}
	baseOnTurn := opts.OnTurnEvent
	opts.OnTurnEvent = func(ev mode.TurnEvent) {
		b.mu.RLock()
		w := b.win
		b.mu.RUnlock()
		if w != nil {
			if w.isInternalSubmitActive() {
				return
			}
			w.onTurnEvent(ev)
		}
		if baseOnTurn != nil {
			baseOnTurn(ev)
		}
	}
	baseOnExit := opts.OnExit
	opts.OnExit = func(code int) {
		b.mu.RLock()
		w := b.win
		b.mu.RUnlock()
		if w != nil {
			w.recordExitRequest(code)
		}
		if baseOnExit != nil {
			baseOnExit(code)
		}
	}
	if !containsString(opts.ReentrantActors, b.humanActor) {
		opts.ReentrantActors = append(append([]string(nil), opts.ReentrantActors...), b.humanActor)
	}
	return mode.New(opts)
}

type bridgedHostVM struct {
	bridge      *HostBridge
	sess        *mode.Session
	cleanup     func() error
	cleanupOnce sync.Once
}

var _ host.VM = (*bridgedHostVM)(nil)
var _ host.SlotInspector = (*bridgedHostVM)(nil)
var _ host.SlotRestorer = (*bridgedHostVM)(nil)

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
	err := v.sess.Close()
	if v.cleanup != nil {
		v.cleanupOnce.Do(func() {
			if cErr := v.cleanup(); cErr != nil && err == nil {
				err = cErr
			}
		})
	}
	return err
}
func (v *bridgedHostVM) UnwrapVM() host.VM { return v.sess }

type cleanupHostVM struct {
	sess        *mode.Session
	cleanup     func() error
	cleanupOnce sync.Once
}

func (v *cleanupHostVM) ID() string { return v.sess.ID() }
func (v *cleanupHostVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	return v.sess.Submit(ctx, req)
}
func (v *cleanupHostVM) Closed() bool { return v.sess.Closed() }
func (v *cleanupHostVM) Close() error {
	err := v.sess.Close()
	if v.cleanup != nil {
		v.cleanupOnce.Do(func() {
			if cErr := v.cleanup(); cErr != nil && err == nil {
				err = cErr
			}
		})
	}
	return err
}
func (v *cleanupHostVM) UnwrapVM() host.VM { return v.sess }

// InspectSlots delegates directly to mode.Session.InspectBindings (#76) so host
// archives capture true IsConst metadata and bounded JSON snapshots (up to 1 MiB
// per binding / 8 MiB per session) without invoking JS getters/Proxies or hitting
// mode.Result's 64 KiB MaxResultBytes truncation.
func (v *bridgedHostVM) InspectSlots(ctx context.Context) ([]host.SlotEntry, error) {
	if v.sess == nil || v.sess.Closed() {
		return nil, mode.ErrClosed
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	snaps, err := v.sess.InspectBindings(mode.SnapshotOptions{})
	if err != nil {
		return nil, err
	}
	if len(snaps) == 0 {
		return nil, nil
	}

	entries := make([]host.SlotEntry, 0, len(snaps))
	for _, s := range snaps {
		entry := host.SlotEntry{
			Name:          s.Name,
			IsConst:       s.IsConst,
			Type:          s.TypeSummary,
			Summary:       s.TypeSummary,
			Serializable:  s.Restorable,
			SizeBytes:     s.SizeBytes,
			DroppedReason: s.UnarchivedReason,
		}
		if len(s.ValueJSON) > 0 {
			cp := make(json.RawMessage, len(s.ValueJSON))
			copy(cp, s.ValueJSON)
			entry.ValueJSON = cp
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// RestoreSlots delegates directly to mode.Session.RestoreBindingWithContext (#76)
// so archived JSON snapshots are restored natively into the live VM slots table
// (including from inside an active async `session.restore()` HostFunc) with
// per-entry isolation and prototype-pollution protection.
func (v *bridgedHostVM) RestoreSlots(ctx context.Context, values map[string]json.RawMessage) (host.RestoreReport, error) {
	if v.sess == nil || v.sess.Closed() {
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

	rep := host.RestoreReport{
		Restored: []string{},
		Values:   make(map[string]any, len(names)),
	}
	for _, name := range names {
		raw := values[name]
		if isReservedWindowGlobal(name) {
			rep.Skipped = append(rep.Skipped, host.SkippedBinding{
				Name:   name,
				Reason: "reserved window global cannot be overwritten",
			})
			continue
		}
		if err := v.sess.RestoreBindingWithContext(ctx, name, raw, false); err != nil {
			rep.Skipped = append(rep.Skipped, host.SkippedBinding{
				Name:   name,
				Reason: err.Error(),
			})
			continue
		}
		rep.Restored = append(rep.Restored, name)
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			rep.Values[name] = decoded
		}
	}
	if len(rep.Values) == 0 {
		rep.Values = nil
	}
	return rep, nil
}

func isReservedWindowGlobal(name string) bool {
	switch name {
	case "session", "user", "doro", "_", "_error", "__proto__", "constructor", "prototype":
		return true
	default:
		return false
	}
}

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
