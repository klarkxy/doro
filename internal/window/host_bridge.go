package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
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

	mu               sync.RWMutex
	win              *Window
	sess             *mode.Session
	vm               *bridgedHostVM
	windowState      *hostcap.WindowState
	boundaryMeta     hostcap.BoundaryMetadata
	hasBoundaryMeta  bool
	sessionID        string
	generation       int
	bootstrappedSess *mode.Session
	mountedHasDoro   bool
	mountedDoroName  string
	mountedHasSave   bool
	mountedHasUndo   bool
	mountedHasView   bool
	activeCatalog    windowCatalog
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

// ActiveWindowState returns the *hostcap.WindowState bound to the currently
// active physical VM for this bridge (nil when no hostcap WindowState exists).
func (b *HostBridge) ActiveWindowState() *hostcap.WindowState {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.windowState
}

// BoundaryMetadata returns the compiled hostcap.BoundaryMetadata captured from
// the bridge's base or active VM module registry.
func (b *HostBridge) BoundaryMetadata() (hostcap.BoundaryMetadata, bool) {
	if b == nil {
		return hostcap.BoundaryMetadata{}, false
	}
	b.mu.RLock()
	has := b.hasBoundaryMeta
	meta := b.boundaryMeta
	b.mu.RUnlock()
	if has {
		return meta, true
	}
	if b.baseOpts.Modules != nil {
		return hostcap.BoundaryMetadataForRegistry(b.baseOpts.Modules)
	}
	return hostcap.BoundaryMetadata{}, false
}

func (b *HostBridge) registeredModules() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return slices.Clone(b.activeCatalog.native)
}

// CloseCurrentVMFor closes the bridge's currently attached bridgedHostVM ONLY
// if w is still the bridge's active Window, preventing a deferred Close() on an
// already-exited Window from terminating a newly re-attached Window's live VM.
func (b *HostBridge) CloseCurrentVMFor(w *Window) error {
	b.mu.Lock()
	if b.win != w {
		b.mu.Unlock()
		return nil
	}
	b.win = nil
	vm := b.vm
	sess := b.sess
	b.mu.Unlock()
	if vm != nil {
		return vm.Close()
	}
	if sess != nil {
		return sess.Close()
	}
	return nil
}

// HardInterruptVMFor terminates the bridge's currently attached VM for w
// without detaching w from the bridge, so a subsequent HostSessionControl.Reset
// creates a fresh VM and automatically re-bootstraps `session`/`user`/`doro`
// (and any OnSessionReady hook) for w.
func (b *HostBridge) HardInterruptVMFor(w *Window) error {
	b.mu.Lock()
	if b.win != w {
		b.mu.Unlock()
		return nil
	}
	vm := b.vm
	sess := b.sess
	b.mu.Unlock()
	if vm != nil {
		return vm.Close()
	}
	if sess != nil {
		return sess.Close()
	}
	return nil
}

// attachWindow validates that the bridge's session is live, that no other open
// Window is currently attached, and that the human actor (and mounted global
// shape on re-attach) matches; binds w to the bridge, and mounts window globals.
func (b *HostBridge) attachWindow(w *Window) error {
	if w.user.Name() != b.humanActor {
		return fmt.Errorf("%w: HostBridge HumanActor (%q) must match Window HumanActor (%q)",
			mode.ErrInvalidArgument, b.humanActor, w.user.Name())
	}

	wantHasDoro := w.doro != nil
	wantDoroName := ""
	if wantHasDoro {
		wantDoroName = w.doro.Name()
	}
	wantHasSave := w.cfg.SaveFileFunc != nil
	wantHasUndo := w.canUndo()
	wantHasView := w.cfg.ViewHost != nil

	b.mu.Lock()
	sess := b.sess
	if sess == nil || sess.Closed() {
		b.mu.Unlock()
		return fmt.Errorf("window: host bridge has no live session for key %q; call host.Manager.Acquire before window.New", b.key.String())
	}
	if b.win != nil && !b.win.Closed() {
		b.mu.Unlock()
		return fmt.Errorf("%w: host bridge for key %q already has an active window attached", mode.ErrBusy, b.key.String())
	}
	alreadyBootstrapped := b.bootstrappedSess == sess
	if alreadyBootstrapped {
		if b.mountedHasDoro != wantHasDoro || b.mountedDoroName != wantDoroName || b.mountedHasSave != wantHasSave || b.mountedHasUndo != wantHasUndo || b.mountedHasView != wantHasView {
			b.mu.Unlock()
			return fmt.Errorf("%w: re-attaching to a live VM requires matching doro/save/undo/view configuration (reset the host session to change mounted globals)", mode.ErrInvalidArgument)
		}
		b.win = w
		b.mu.Unlock()
		return nil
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
	b.mu.Lock()
	if b.sess == sess {
		b.bootstrappedSess = sess
		b.mountedHasDoro = wantHasDoro
		b.mountedDoroName = wantDoroName
		b.mountedHasSave = wantHasSave
		b.mountedHasUndo = wantHasUndo
		b.mountedHasView = wantHasView
	}
	b.mu.Unlock()
	return nil
}

func (b *HostBridge) activeWindow() (*Window, error) {
	b.mu.RLock()
	w := b.win
	b.mu.RUnlock()
	if w == nil || w.Closed() {
		return nil, mode.ErrClosed
	}
	return w, nil
}

// dynamicWindowModuleExports exposes stable JS-facing HostFuncs that dynamically
// dispatch to whichever *Window is currently attached to this HostBridge, so
// detaching on `exit()` and re-attaching a new *Window to the same live VM works
// seamlessly despite per-Runtime CommonJS module caching.
func (b *HostBridge) dynamicWindowModuleExports(owner *statusVM) map[string]any {
	sessionExports := map[string]any{
		"status": windowSessionFunc("status", true, func(ctx context.Context, _ []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return w.sessionStatusFor(ctx, owner)
		}),
		"history": windowSessionFunc("history", true, func(_ context.Context, args []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return w.sessionHistoryJS(args)
		}),
		"show": windowSessionFunc("show", true, func(_ context.Context, args []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return w.sessionShowJS(args)
		}),
		"set": windowSessionFunc("set", true, func(_ context.Context, args []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return w.sessionSetJS(args)
		}),
		"reset": windowSessionFunc("reset", true, func(_ context.Context, _ []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return w.sessionResetJS()
		}),
		"close": windowSessionFunc("close", true, func(_ context.Context, _ []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return w.sessionCloseJS()
		}),
		"archive": windowSessionFunc("archive", false, func(_ context.Context, _ []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return w.sessionArchiveJS()
		}),
		"restore": windowSessionFunc("restore", false, func(ctx context.Context, args []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return w.sessionRestoreJS(ctx, args)
		}),
	}
	if w, err := b.activeWindow(); err == nil && w.cfg.SaveFileFunc != nil {
		sessionExports["save"] = newSessionSaveFunc(func(ctx context.Context, args []any) (any, error) {
			cur, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			if cur.cfg.SaveFileFunc == nil {
				return nil, ErrSaveNotPermitted
			}
			return cur.sessionSaveJS(ctx, args)
		})
	}
	if w, err := b.activeWindow(); err == nil && w.hasFSCapability() {
		sessionExports["diff"] = newSessionDiffFunc(func(ctx context.Context) context.Context {
			if cur, err := b.activeWindow(); err == nil {
				return cur.captureUndoContext(ctx)
			}
			return pathguard.CaptureCWD(ctx)
		}, func(ctx context.Context, args []any) (any, error) {
			cur, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return cur.sessionDiffJS(ctx, args)
		})
	}
	if w, err := b.activeWindow(); err == nil && w.canUndo() {
		sessionExports["undo"] = newSessionUndoFunc(func(ctx context.Context) context.Context {
			if cur, err := b.activeWindow(); err == nil {
				return cur.captureUndoContext(ctx)
			}
			return pathguard.CaptureCWD(ctx)
		}, func(ctx context.Context, args []any) (any, error) {
			cur, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return cur.sessionUndoJS(ctx, args)
		})
	}

	userExports := map[string]any{
		"name": b.humanActor,
		"__askRaw": mode.NewFunc("user.ask", func(ctx context.Context, args []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return w.userAskJS(ctx, args)
		}),
		"status": mode.NewSyncFunc("user.status", func(_ context.Context, _ []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return w.user.statusMap(), nil
		}),
	}

	exports := map[string]any{
		"session": sessionExports,
		"user":    userExports,
	}
	if w, err := b.activeWindow(); err == nil && w.doro != nil {
		exports["doro"] = b.dynamicDoroExports(w.doro.Name())
	}
	if w, err := b.activeWindow(); err == nil && w.cfg.ViewHost != nil {
		exports["show_view"] = mode.NewSyncFunc("show_view", func(ctx context.Context, args []any) (any, error) {
			cur, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return cur.showViewJS(ctx, args)
		})
		exports["ask_view"] = mode.NewFunc("ask_view", func(ctx context.Context, args []any) (any, error) {
			cur, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			return cur.askViewJS(ctx, args)
		})
	}
	return exports
}

func (b *HostBridge) dynamicDoroExports(name string) map[string]any {
	return map[string]any{
		"name": name,
		"ask": mode.NewFunc("doro.ask", func(ctx context.Context, args []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			if w.doro == nil {
				return nil, ErrModelNotConfigured
			}
			return w.doroAskJS(ctx, args)
		}),
		"set": mode.NewSyncFunc("doro.set", func(_ context.Context, args []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			if w.doro == nil {
				return nil, ErrModelNotConfigured
			}
			return w.doroSetJS(args)
		}),
		"status": mode.NewSyncFunc("doro.status", func(_ context.Context, _ []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			if w.doro == nil {
				return nil, ErrModelNotConfigured
			}
			return w.doro.statusMap(), nil
		}),
		"compact": mode.NewSyncFunc("doro.compact", func(_ context.Context, _ []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			if w.doro == nil {
				return nil, ErrModelNotConfigured
			}
			return w.doro.Compact(), nil
		}),
		"forget": mode.NewSyncFunc("doro.forget", func(_ context.Context, _ []any) (any, error) {
			w, err := b.activeWindow()
			if err != nil {
				return nil, err
			}
			if w.doro == nil {
				return nil, ErrModelNotConfigured
			}
			return w.doro.Forget(), nil
		}),
	}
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

		var boundRelease func() error
		if opts.Modules != nil {
			boundRelease = spec.BindWindowWithCleanup(&opts)
		}
		vmCleanup := combineCleanup(cleanup, boundRelease)

		var vmWindowState *hostcap.WindowState
		if opts.WithHostContext != nil {
			vmWindowState = hostcap.WindowStateFromContext(opts.WithHostContext(context.Background()))
		}
		if vmWindowState == nil && opts.Modules != nil {
			vmWindowState = hostcap.WindowStateForRegistry(opts.Modules)
		}

		// Isolate: ephemeral runs and unrelated session keys must NEVER overwrite
		// or clear this Window's bound session slot.
		if spec.Ephemeral || spec.Key.Normalize() != b.key {
			s, err := mode.New(opts)
			if err != nil {
				if vmCleanup != nil {
					_ = vmCleanup()
				}
				return nil, err
			}
			if vmCleanup != nil {
				return &cleanupHostVM{sess: s, cleanup: vmCleanup}, nil
			}
			return s, nil
		}

		b.mu.RLock()
		w := b.win
		b.mu.RUnlock()

		catalog := newWindowCatalog(opts)

		// The active Window can change on reattach. The VM owning these
		// exports stays the same, including during the initial ready hook.
		owner := &statusVM{sessionID: spec.SessionID, generation: spec.VMGeneration, bridgeModules: catalog.native}
		sess, err := b.createDeferredSession(opts, catalog, owner)
		bootstrapped := false
		if err == nil && w != nil && !w.Closed() {
			if err = w.bootstrapSession(sess); err != nil {
				_ = sess.Close()
			} else {
				bootstrapped = true
			}
		}
		if err != nil {
			if vmCleanup != nil {
				_ = vmCleanup()
			}
			return nil, err
		}

		vm := &bridgedHostVM{
			bridge:           b,
			sess:             sess,
			windowState:      vmWindowState,
			cleanup:          vmCleanup,
			protectedGlobals: host.ProtectedGlobalsForRegistry(opts.Modules),
		}
		b.mu.Lock()
		b.sess = sess
		b.sessionID, b.generation = spec.SessionID, spec.VMGeneration
		b.vm = vm
		b.windowState = vmWindowState
		if meta, ok := hostcap.BoundaryMetadataForRegistry(opts.Modules); ok {
			b.boundaryMeta = meta
			b.hasBoundaryMeta = true
		}
		if bootstrapped {
			b.bootstrappedSess = sess
			b.mountedHasDoro = w.doro != nil
			if w.doro != nil {
				b.mountedDoroName = w.doro.Name()
			} else {
				b.mountedDoroName = ""
			}
			b.mountedHasSave = w.cfg.SaveFileFunc != nil
			b.mountedHasUndo = w.canUndo()
		} else {
			b.bootstrappedSess = nil
			b.mountedHasDoro = false
			b.mountedDoroName = ""
			b.mountedHasSave = false
			b.mountedHasUndo = false
		}
		b.activeCatalog = catalog
		b.mu.Unlock()

		return vm, nil
	}
}

func (b *HostBridge) createDeferredSession(opts mode.Options, catalog windowCatalog, owner *statusVM) (*mode.Session, error) {
	opts.Modules = &deferredWindowOverlayRegistry{
		windowCatalog: catalog,
		base:          opts.Modules,
		bridge:        b,
		owner:         owner,
	}
	baseOnTurn := opts.OnTurnEvent
	opts.OnTurnEvent = func(ev mode.TurnEvent) {
		b.mu.RLock()
		w := b.win
		b.mu.RUnlock()
		if w != nil {
			if w.isBootstrapping(owner.sess) {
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
	bindSubmissionScope(&opts)
	sess, err := mode.New(opts)
	owner.sess = sess
	return sess, err
}

type bridgedHostVM struct {
	bridge           *HostBridge
	sess             *mode.Session
	windowState      *hostcap.WindowState
	cleanup          func() error
	protectedGlobals []string
	closeOnce        sync.Once
	closeErr         error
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
	v.closeOnce.Do(func() {
		v.bridge.mu.Lock()
		if v.bridge.sess == v.sess {
			v.bridge.sess = nil
			v.bridge.vm = nil
			v.bridge.windowState = nil
			v.bridge.bootstrappedSess = nil
			v.bridge.mountedHasDoro = false
			v.bridge.mountedDoroName = ""
			v.bridge.mountedHasSave = false
			v.bridge.activeCatalog = windowCatalog{}
		}
		v.bridge.mu.Unlock()
		sessErr := v.sess.Close()
		var cleanErr error
		if v.cleanup != nil {
			cleanErr = v.cleanup()
		}
		v.closeErr = errors.Join(sessErr, cleanErr)
	})
	return v.closeErr
}
func (v *bridgedHostVM) UnwrapVM() host.VM { return v.sess }

type cleanupHostVM struct {
	sess      *mode.Session
	cleanup   func() error
	closeOnce sync.Once
	closeErr  error
}

func (v *cleanupHostVM) ID() string { return v.sess.ID() }
func (v *cleanupHostVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	return v.sess.Submit(ctx, req)
}
func (v *cleanupHostVM) Closed() bool { return v.sess.Closed() }
func (v *cleanupHostVM) Close() error {
	v.closeOnce.Do(func() {
		sessErr := v.sess.Close()
		var cleanErr error
		if v.cleanup != nil {
			cleanErr = v.cleanup()
		}
		v.closeErr = errors.Join(sessErr, cleanErr)
	})
	return v.closeErr
}
func (v *cleanupHostVM) UnwrapVM() host.VM { return v.sess }

func combineCleanup(first, second func() error) func() error {
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	default:
		var once sync.Once
		var err error
		return func() error {
			once.Do(func() {
				err = errors.Join(first(), second())
			})
			return err
		}
	}
}

var _ host.ResumeMetadataProvider = (*bridgedHostVM)(nil)

// ResumeMetadata supplies active task file/bgproc/unknown-receipt metadata when
// host.Manager archives this logical session for disk-reconciled resume (#416).
func (v *bridgedHostVM) ResumeMetadata(ctx context.Context) host.ResumeMetadata {
	if v == nil || v.bridge == nil {
		return host.ResumeMetadata{}
	}
	w, err := v.bridge.activeWindow()
	if err != nil {
		return host.ResumeMetadata{}
	}
	if v.windowState != nil && hostcap.WindowStateFromContext(ctx) == nil {
		ctx = hostcap.WithWindowState(ctx, v.windowState)
	}
	return w.resumeMetadata(ctx)
}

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

	isConstByName := host.RestoreConstMapFromContext(ctx)
	ctxProtected := host.RestoreProtectedGlobalsFromContext(ctx)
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
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		raw := values[name]
		_, inCtxProtected := ctxProtected[name]
		if host.IsReservedRuntimeBinding(name) || inCtxProtected || slices.Contains(v.protectedGlobals, name) {
			rep.Skipped = append(rep.Skipped, host.SkippedBinding{
				Name:   name,
				Reason: "reserved window or host capability global cannot be overwritten",
			})
			continue
		}
		if err := v.sess.RestoreBindingWithContext(ctx, name, raw, isConstByName[name]); err != nil {
			if errors.Is(err, mode.ErrClosed) ||
				errors.Is(err, mode.ErrBusy) ||
				errors.Is(err, mode.ErrTimeout) ||
				errors.Is(err, mode.ErrInterrupted) ||
				errors.Is(err, context.Canceled) ||
				errors.Is(err, context.DeadlineExceeded) {
				return rep, err
			}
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

type deferredWindowOverlayRegistry struct {
	windowCatalog
	base   mode.ModuleRegistry
	bridge *HostBridge
	owner  *statusVM
}

func (d *deferredWindowOverlayRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if name == internalWindowModuleName {
		return &mode.NativeModule{
			Name:    internalWindowModuleName,
			Exports: d.bridge.dynamicWindowModuleExports(d.owner),
		}, true
	}
	if name == internalWindowDoroModuleName {
		if w, err := d.bridge.activeWindow(); err == nil && w.doro != nil {
			return &mode.NativeModule{
				Name:    internalWindowDoroModuleName,
				Exports: d.bridge.dynamicDoroExports(w.doro.Name()),
			}, true
		}
	}
	if d.base != nil {
		return d.base.LookupNative(name)
	}
	return nil, false
}

func (d *deferredWindowOverlayRegistry) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	return mode.LoadSourceWithOrigin(d.base, virtualPath)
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
