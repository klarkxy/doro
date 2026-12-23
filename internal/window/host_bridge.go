package window

import (
	"context"
	"encoding/json"
	"fmt"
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
	// BaseModeOptions configures newly created *mode.Session instances.
	BaseModeOptions mode.Options
}

// HostBridge binds a *Window directly to the physical *mode.Session VM managed
// by a *host.Manager for a single logical SessionKey so JS execution,
// `session.status()`, `session.archive()`, `session.restore()`, `session.reset()`,
// and `session.close()` all operate on the exact same VM.
type HostBridge struct {
	key        host.SessionKey
	humanActor string
	baseOpts   mode.Options

	mu   sync.RWMutex
	win  *Window
	sess *mode.Session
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

		// Isolate: ephemeral runs and unrelated session keys must NEVER overwrite
		// or clear this Window's bound session slot.
		if spec.Ephemeral || spec.Key.Normalize() != b.key {
			return mode.New(b.baseOpts)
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
			// whose exports resolve once window.New attaches `w`.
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
	if !containsString(opts.ReentrantActors, b.humanActor) {
		opts.ReentrantActors = append(append([]string(nil), opts.ReentrantActors...), b.humanActor)
	}
	return mode.New(opts)
}

type bridgedHostVM struct {
	bridge *HostBridge
	sess   *mode.Session
}

var _ host.VM = (*bridgedHostVM)(nil)
var _ host.SlotInspector = (*bridgedHostVM)(nil)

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

// InspectSlots implements host.SlotInspector so host.Manager archives capture
// real user-defined top-level bindings (var/let/const) from the live Window VM,
// enabling `session.restore()` to restore them after archival/reset.
func (v *bridgedHostVM) InspectSlots(ctx context.Context) ([]host.SlotEntry, error) {
	if v.sess == nil || v.sess.Closed() {
		return nil, mode.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	v.bridge.mu.RLock()
	w := v.bridge.win
	actor := v.bridge.humanActor
	v.bridge.mu.RUnlock()

	if w != nil {
		w.internalSubmitDepth.Add(1)
		defer w.internalSubmitDepth.Add(-1)
	}

	res, err := v.sess.Submit(ctx, mode.Request{
		Actor: actor,
		Code:  `typeof globalThis.__doro_win_internal__ === "object" && typeof globalThis.__doro_win_internal__.inspectSlots === "function" ? globalThis.__doro_win_internal__.inspectSlots() : []`,
	})
	if err != nil {
		return nil, err
	}
	if res.Error != nil {
		return nil, fmt.Errorf("window: inspect slots: %s", res.Error.Message)
	}

	rawItems, ok := res.Value.([]any)
	if !ok || len(rawItems) == 0 {
		return nil, nil
	}

	entries := make([]host.SlotEntry, 0, len(rawItems))
	for _, raw := range rawItems {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		if name == "" {
			continue
		}
		typ, _ := m["type"].(string)
		isConst, _ := m["is_const"].(bool)
		serializable, _ := m["serializable"].(bool)
		droppedReason, _ := m["dropped_reason"].(string)
		entry := host.SlotEntry{
			Name:          name,
			IsConst:       isConst,
			Type:          typ,
			Serializable:  serializable,
			DroppedReason: droppedReason,
		}
		if vj, ok := m["value_json"].(string); ok && vj != "" {
			entry.ValueJSON = json.RawMessage(vj)
			entry.SizeBytes = len(vj)
		}
		entries = append(entries, entry)
	}
	return entries, nil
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
