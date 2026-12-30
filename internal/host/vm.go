package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

// VM abstracts a single physical JavaScript runtime instance (L5).
// *mode.Session satisfies VM directly so Manager stays decoupled from mode/ internals.
//
// Contract for custom VM implementations:
//   - Submit MUST respect ctx.Done() cancellation so Manager.Close and caller deadlines
//     can terminate in-flight evaluations promptly.
//   - Close MUST be idempotent and safe to call concurrently with an in-flight Submit
//     to interrupt and terminate execution.
//   - ID MUST return a stable identifier for the lifetime of the VM.
//   - Decorator VMs wrapping *ModeVM or *mode.Session SHOULD implement `UnwrapVM() VM`
//     (or forward SlotInspector/SlotRestorer) so Host archiving can inspect and restore
//     top-level VM bindings cleanly.
type VM interface {
	ID() string
	Submit(ctx context.Context, req mode.Request) (mode.Result, error)
	Close() error
	Closed() bool
}

// VMSpec passes logical Session identity and environment to VMFactory when
// creating a physical VM.
type VMSpec struct {
	SessionID    string
	Key          SessionKey
	VMGeneration int
	Ephemeral    bool
	// InitialCWD anchors workspace configuration even after cd changes CWD.
	InitialCWD          string
	CWD                 string
	Env                 map[string]string
	UnsetEnv            []string
	onWindowChange      func(hostcap.WindowChange)
	onWindowBound       func(*hostcap.WindowState, mode.ModuleRegistry, func(context.Context) context.Context)
	validateExternalCWD func(string) (string, bool)
}

// VMFactory constructs a fresh physical VM for a logical session or ephemeral run.
// Returning (nil, nil) is treated as a factory error; successful calls MUST return a non-nil VM.
type VMFactory func(ctx context.Context, spec VMSpec) (VM, error)

// ModeVM adapts *mode.Session to host.VM, host.SlotInspector, and host.SlotRestorer
// using mode.Session's native InspectBindings and RestoreBindingWithContext APIs (#76).
type ModeVM struct {
	session           *mode.Session
	mu                sync.RWMutex
	protectedGlobals  map[string]struct{}
	windowState       *hostcap.WindowState
	boundRegistry     mode.ModuleRegistry
	windowCleanup     func() error
	hadUnknownReceipt bool
}

// NewModeVM wraps sess in a ModeVM implementing VM, SlotInspector, and SlotRestorer.
func NewModeVM(sess *mode.Session) *ModeVM {
	return NewModeVMWithProtectedGlobals(sess, nil)
}

// NewModeVMWithProtectedGlobals wraps sess in a ModeVM while marking the supplied
// mounted module / global shortcut names as protected from session.restore().
func NewModeVMWithProtectedGlobals(sess *mode.Session, globals []string) *ModeVM {
	if sess == nil {
		return nil
	}
	var protected map[string]struct{}
	if len(globals) > 0 {
		protected = make(map[string]struct{}, len(globals))
		for _, g := range globals {
			if name := strings.TrimSpace(g); name != "" {
				protected[name] = struct{}{}
			}
		}
		if len(protected) == 0 {
			protected = nil
		}
	}
	return &ModeVM{session: sess, protectedGlobals: protected}
}

// Session returns the underlying *mode.Session.
func (m *ModeVM) Session() *mode.Session {
	if m == nil {
		return nil
	}
	return m.session
}

func (m *ModeVM) ID() string { return m.session.ID() }
func (m *ModeVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	return m.session.Submit(ctx, req)
}
func (m *ModeVM) Close() error {
	err := m.session.Close()
	m.mu.RLock()
	cleanup := m.windowCleanup
	m.mu.RUnlock()
	if cleanup != nil {
		err = errors.Join(err, cleanup())
	}
	return err
}
func (m *ModeVM) Closed() bool { return m.session.Closed() }

// BindWindowCleanup attaches an idempotent per-VM WindowState cleanup callback
// invoked after the underlying mode.Session closes.
func (m *ModeVM) BindWindowCleanup(fn func() error) {
	if m == nil || fn == nil {
		return
	}
	m.mu.Lock()
	if m.windowCleanup == nil {
		m.windowCleanup = retryCleanup(fn)
	} else {
		prev := m.windowCleanup
		next := retryCleanup(fn)
		m.windowCleanup = func() error {
			return errors.Join(prev(), next())
		}
	}
	m.mu.Unlock()
}

// BindResumeState attaches the per-generation WindowState and registry so
// ModeVM can supply ResumeMetadata on archive without custom wiring.
func (m *ModeVM) BindResumeState(ws *hostcap.WindowState, reg mode.ModuleRegistry) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if ws != nil {
		m.windowState = ws
	}
	if reg != nil {
		m.boundRegistry = reg
	}
	m.mu.Unlock()
}

// WindowStateAndRegistry returns the per-generation WindowState and bound
// registry attached to m (if any).
func (m *ModeVM) WindowStateAndRegistry() (*hostcap.WindowState, mode.ModuleRegistry) {
	if m == nil {
		return nil, nil
	}
	m.mu.RLock()
	ws := m.windowState
	reg := m.boundRegistry
	m.mu.RUnlock()
	return ws, reg
}

// MarkUnknownReceipt records that this VM generation had an interrupted or
// timed-out mutating host action whose final outcome is unknown.
func (m *ModeVM) MarkUnknownReceipt() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.hadUnknownReceipt = true
	m.mu.Unlock()
}

// ResumeMetadata implements ResumeMetadataProvider for default MCP/ACP/host VMs.
func (m *ModeVM) ResumeMetadata(ctx context.Context) ResumeMetadata {
	if m == nil {
		return ResumeMetadata{}
	}
	m.mu.RLock()
	ws := m.windowState
	reg := m.boundRegistry
	unknown := m.hadUnknownReceipt
	m.mu.RUnlock()
	meta := ResumeMetadataFromWindowState(ctx, ws, pathGuardFromRegistry(reg), nil)
	if unknown {
		meta.HadUnknownReceipts = true
	}
	return meta
}

// InspectSlots implements SlotInspector via mode.Session.InspectBindings (#76).
// Inspection is strictly read-only and never invokes JS getters or Proxy traps.
func (m *ModeVM) InspectSlots(ctx context.Context) ([]SlotEntry, error) {
	if m == nil || m.session == nil || m.session.Closed() {
		return nil, nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	policy := snapshotPolicyFromContext(ctx)
	maxVar, maxSession := policy.effective()
	snaps, err := m.session.InspectBindings(mode.SnapshotOptions{
		MaxVarBytes:   maxVar,
		MaxTotalBytes: maxSession,
	})
	if err != nil {
		return nil, err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if len(snaps) == 0 {
		return nil, nil
	}
	entries := make([]SlotEntry, 0, len(snaps))
	for _, snap := range snaps {
		var rawJSON json.RawMessage
		if len(snap.ValueJSON) > 0 {
			rawJSON = json.RawMessage(bytes.Clone(snap.ValueJSON))
		}
		entries = append(entries, SlotEntry{
			Name:          snap.Name,
			IsConst:       snap.IsConst,
			Type:          snap.TypeSummary,
			Summary:       snap.TypeSummary,
			Serializable:  snap.Restorable,
			ValueJSON:     rawJSON,
			SizeBytes:     snap.SizeBytes,
			DroppedReason: snap.UnarchivedReason,
		})
	}
	return entries, nil
}

// RestoreSlots implements SlotRestorer via mode.Session.RestoreBindingWithContext (#76),
// preserving original const/let mutability from archive metadata when provided via context.
func (m *ModeVM) RestoreSlots(ctx context.Context, values map[string]json.RawMessage) (RestoreReport, error) {
	if m == nil || m.session == nil || m.session.Closed() {
		return RestoreReport{Restored: []string{}}, mode.ErrClosed
	}
	if len(values) == 0 {
		return RestoreReport{Restored: []string{}}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RestoreReport{}, err
	}

	isConstByName := RestoreConstMapFromContext(ctx)
	ctxProtected := RestoreProtectedGlobalsFromContext(ctx)
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)

	rep := RestoreReport{
		Restored: make([]string, 0, len(names)),
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if IsReservedRuntimeBinding(name) || m.isProtectedGlobal(name) || hasProtectedGlobal(ctxProtected, name) {
			rep.Skipped = append(rep.Skipped, SkippedBinding{
				Name:   name,
				Reason: "reserved runtime or host capability global cannot be overwritten by archive restore",
			})
			continue
		}
		err := m.session.RestoreBindingWithContext(ctx, name, values[name], isConstByName[name])
		if err == nil {
			rep.Restored = append(rep.Restored, name)
			continue
		}
		if errors.Is(err, mode.ErrClosed) ||
			errors.Is(err, mode.ErrBusy) ||
			errors.Is(err, mode.ErrTimeout) ||
			errors.Is(err, mode.ErrInterrupted) ||
			errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) {
			return rep, err
		}
		rep.Skipped = append(rep.Skipped, SkippedBinding{
			Name:   name,
			Reason: err.Error(),
		})
	}
	return rep, nil
}

type restoreProtectedGlobalsCtxKey struct{}

// WithRestoreProtectedGlobals attaches additional protected global names
// (mounted host modules, shortcuts, or window control objects) to ctx so
// SlotRestorer implementations refuse to overwrite them during session.restore().
func WithRestoreProtectedGlobals(ctx context.Context, names []string) context.Context {
	if len(names) == 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	merged := RestoreProtectedGlobalsFromContext(ctx)
	if merged == nil {
		merged = make(map[string]struct{}, len(names))
	}
	for _, raw := range names {
		if n := strings.TrimSpace(raw); n != "" {
			merged[n] = struct{}{}
		}
	}
	if len(merged) == 0 {
		return ctx
	}
	return context.WithValue(ctx, restoreProtectedGlobalsCtxKey{}, merged)
}

// RestoreProtectedGlobalsFromContext returns a copy of any protected global names
// attached via WithRestoreProtectedGlobals, or nil if none were attached.
func RestoreProtectedGlobalsFromContext(ctx context.Context) map[string]struct{} {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(restoreProtectedGlobalsCtxKey{}).(map[string]struct{})
	if len(m) == 0 {
		return nil
	}
	cp := make(map[string]struct{}, len(m))
	for k := range m {
		cp[k] = struct{}{}
	}
	return cp
}

func hasProtectedGlobal(set map[string]struct{}, name string) bool {
	if len(set) == 0 {
		return false
	}
	_, ok := set[name]
	return ok
}

// AddProtectedGlobals merges additional global names (such as host shortcuts
// installed by explicit BootstrapScripts) into m's restore-protection set.
func (m *ModeVM) AddProtectedGlobals(names ...string) {
	if m == nil || len(names) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, raw := range names {
		if name := strings.TrimSpace(raw); name != "" {
			if m.protectedGlobals == nil {
				m.protectedGlobals = make(map[string]struct{}, len(names))
			}
			m.protectedGlobals[name] = struct{}{}
		}
	}
}

func (m *ModeVM) isProtectedGlobal(name string) bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	ok := hasProtectedGlobal(m.protectedGlobals, name)
	m.mu.RUnlock()
	return ok
}

var reservedRuntimeBindings = map[string]struct{}{
	"__proto__": {}, "prototype": {}, "constructor": {},
	"globalThis": {}, "require": {}, "session": {}, "help": {}, "dir": {},
	"exit": {}, "sleep": {}, "console": {}, "inputs": {}, "arguments": {}, "eval": {},
	"undefined": {}, "NaN": {}, "Infinity": {},
	"doro": {}, "user": {}, "show_view": {}, "ask_view": {},
	"_": {}, "_error": {},
	"setTimeout": {}, "clearTimeout": {}, "setInterval": {}, "clearInterval": {},
	"setImmediate": {}, "clearImmediate": {}, "queueMicrotask": {},
}

// IsReservedRuntimeBinding reports whether name belongs to built-in JS/mode
// runtime primitives, turn-history bindings (_ / _n / _error), window control
// objects (session / doro / user / show_view / ask_view), or internal __doro_*
// slots that session.restore() must never overwrite.
func IsReservedRuntimeBinding(name string) bool {
	if _, bad := reservedRuntimeBindings[name]; bad {
		return true
	}
	if strings.HasPrefix(name, "__doro_") {
		return true
	}
	return isTurnResultBindingName(name)
}

func isTurnResultBindingName(name string) bool {
	if len(name) < 2 || name[0] != '_' || name[1] < '1' || name[1] > '9' {
		return false
	}
	for i := 2; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

// ProtectedGlobalsForRegistry inspects reg and returns the sorted list of mounted
// native module names and host global convenience shortcuts that session.restore()
// must refuse to overwrite for a VM created with reg.
func ProtectedGlobalsForRegistry(reg mode.ModuleRegistry) []string {
	if reg == nil {
		return nil
	}
	seen := make(map[string]struct{})
	add := func(name string) {
		n := strings.TrimSpace(name)
		if n == "" || strings.Contains(n, "/") {
			return
		}
		seen[n] = struct{}{}
	}
	for _, modName := range reg.ListNative() {
		add(modName)
		if strings.HasPrefix(modName, "mcp/") {
			add("mcp")
		}
	}
	for _, g := range hostcap.ProtectedGlobalsForRegistry(reg) {
		add(g)
	}
	if helper, ok := reg.(interface{ HelpGlobals() []string }); ok {
		for _, g := range helper.HelpGlobals() {
			add(g)
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// ModeVMFactory returns a VMFactory backed by *ModeVM (*mode.Session) using static opts.
//
// Shared host modules use the logical window's cwd and environment on each generation.
func ModeVMFactory(opts mode.Options) VMFactory {
	return func(ctx context.Context, spec VMSpec) (VM, error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		local := opts
		var winCleanup func() error
		if local.Modules != nil {
			winCleanup = spec.BindWindowWithCleanup(&local)
		}
		ok := false
		defer func() {
			if !ok && winCleanup != nil {
				_ = winCleanup()
			}
		}()
		sess, err := mode.New(local)
		if err != nil {
			return nil, err
		}
		defer func() {
			if !ok {
				_ = sess.Close()
			}
		}()
		mvm := NewModeVMWithProtectedGlobals(sess, ProtectedGlobalsForRegistry(local.Modules))
		mvm.BindResumeState(resolveBoundWindowState(&local), local.Modules)
		mvm.BindWindowCleanup(winCleanup)
		ok = true
		return mvm, nil
	}
}

// ModeVMFactoryWithBuilder returns a VMFactory that constructs per-generation mode.Options
// (and an optional cleanup callback invoked when that physical VM closes) from VMSpec.
// The cleanup callback should release only per-generation resources, never shared client-owned
// handles such as a long-lived downstream MCP bridge. On failure it may be
// retried at shutdown. A successful cleanup is never repeated.
func ModeVMFactoryWithBuilder(build func(ctx context.Context, spec VMSpec) (mode.Options, func() error, error)) VMFactory {
	return func(ctx context.Context, spec VMSpec) (VM, error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if build == nil {
			sess, err := mode.New(mode.Options{})
			if err != nil {
				return nil, err
			}
			return NewModeVM(sess), nil
		}
		opts, cleanup, err := build(ctx, spec)
		if err != nil {
			return nil, err
		}
		var winCleanup func() error
		if opts.Modules != nil {
			winCleanup = spec.BindWindowWithCleanup(&opts)
		}
		ok := false
		defer func() {
			if !ok {
				if winCleanup != nil {
					_ = winCleanup()
				}
				if cleanup != nil {
					_ = cleanup()
				}
			}
		}()
		sess, err := mode.New(opts)
		if err != nil {
			return nil, err
		}
		defer func() {
			if !ok {
				_ = sess.Close()
			}
		}()
		mvm := NewModeVMWithProtectedGlobals(sess, ProtectedGlobalsForRegistry(opts.Modules))
		mvm.BindResumeState(resolveBoundWindowState(&opts), opts.Modules)
		mvm.BindWindowCleanup(winCleanup)
		if cleanup == nil {
			ok = true
			return mvm, nil
		}
		wrapped := &cleanupVM{inner: mvm, closeRuntime: sync.OnceValue(mvm.Close), cleanup: retryCleanup(cleanup)}
		ok = true
		return wrapped, nil
	}
}

// HostCapsVMConfig configures HostCapsVMFactory so each new VM generation
// materializes VMSpec.CWD and VMSpec.Env (shared by process.env and child commands)
// into a fresh per-generation hostcap.BuildResult whose cleanup runs when that VM closes.
type HostCapsVMConfig struct {
	// Caps specifies the HostCaps to build on each VM generation (e.g. hostcap.FullLocal()).
	Caps hostcap.HostCaps

	// TrustMode is forwarded to hostcap.ApplyOptions.TrustMode.
	TrustMode bool

	// RunMode is forwarded to hostcap.ApplyOptions.RunMode.
	RunMode bool

	// ConfineWorkDir is forwarded to hostcap.ApplyOptions.ConfineWorkDir.
	ConfineWorkDir bool

	// BaseChildEnv optionally transforms the window's current subprocess environment
	// (e.g. attaching recursion-guard markers).
	BaseChildEnv func(base []string) []string

	// SourceLoader optionally provides virtual CommonJS modules for the built registry.
	SourceLoader mode.SourceLoader

	// SharedNativeModules optionally copies pre-built, client-owned native modules
	// (such as a process-shared MCP bridge) into each VM's registry without transferring
	// their close lifecycle to individual VM generations.
	SharedNativeModules map[string]map[string]any

	// BaseModeOptions provides baseline mode.Options (Modules is populated per generation).
	BaseModeOptions mode.Options
}

// HostCapsVMFactory returns a VMFactory that builds a per-generation hostcap registry
// applying VMSpec.CWD and VMSpec.Env so fs/exec and other host modules observe updated
// logical session environments across creation, archive wake-up, and Reset.
func HostCapsVMFactory(cfg HostCapsVMConfig) VMFactory {
	caps := cfg.Caps.Normalize()
	return ModeVMFactoryWithBuilder(func(ctx context.Context, spec VMSpec) (mode.Options, func() error, error) {
		opts := cfg.BaseModeOptions
		root := spec.InitialCWD
		if root == "" {
			root = spec.CWD
		}
		applyOpts := hostcap.ApplyOptions{
			WorkDir:        root,
			ConfineWorkDir: cfg.ConfineWorkDir,
			TrustMode:      cfg.TrustMode,
			RunMode:        cfg.RunMode,
			ChildEnv:       cfg.BaseChildEnv,
			VMGeneration:   spec.VMGeneration,
		}
		buildRes, err := hostcap.Build(ctx, caps, applyOpts, cfg.SourceLoader)
		if err != nil {
			return mode.Options{}, nil, err
		}

		if len(cfg.SharedNativeModules) > 0 {
			reg := buildRes.EnsureRegistry(cfg.SourceLoader)
			names := make([]string, 0, len(cfg.SharedNativeModules))
			for name := range cfg.SharedNativeModules {
				names = append(names, name)
			}
			slices.Sort(names)
			for _, name := range names {
				if err := reg.RegisterNative(name, cfg.SharedNativeModules[name]); err != nil {
					_ = buildRes.Close()
					return mode.Options{}, nil, fmt.Errorf("register shared module %q: %w", name, err)
				}
			}
		}

		opts = buildRes.ApplyModeOptions(opts)
		return opts, buildRes.Close, nil
	})
}

type cleanupVM struct {
	inner        *ModeVM
	closeRuntime func() error
	cleanup      func() error
}

func (c *cleanupVM) ID() string { return c.inner.ID() }
func (c *cleanupVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	return c.inner.Submit(ctx, req)
}
func (c *cleanupVM) Closed() bool { return c.inner.Closed() }
func (c *cleanupVM) UnwrapVM() VM { return c.inner }
func (c *cleanupVM) Close() error {
	return errors.Join(c.closeRuntime(), c.cleanup())
}

// The retry can outlive the VM. Keep only the callback and its serialization
// state, so a failed cleanup does not pin a stopped JS runtime until shutdown.
func retryCleanup(fn func() error) func() error {
	var mu sync.Mutex
	return func() error {
		mu.Lock()
		defer mu.Unlock()
		if fn == nil {
			return nil
		}
		if err := fn(); err != nil {
			return err
		}
		fn = nil
		return nil
	}
}

// managedVM wraps a physical VM inside Manager to cache its ID outside locks and
// guarantee Close() is serialized (never called concurrently on the same VM).
type managedVM struct {
	raw        VM
	id         string
	boundClose func() error

	closeMu     sync.Mutex
	rawClosedOK bool
	closedOK    bool
}

func newManagedVM(raw VM) *managedVM {
	return &managedVM{
		raw: raw,
		id:  raw.ID(),
	}
}

func (v *managedVM) closeOnce() error {
	if v == nil || v.raw == nil {
		return nil
	}
	v.closeMu.Lock()
	defer v.closeMu.Unlock()
	if v.closedOK {
		return nil
	}
	var rawErr error
	if !v.rawClosedOK {
		rawErr = v.raw.Close()
		if rawErr == nil {
			v.rawClosedOK = true
		}
	}
	var boundErr error
	if v.boundClose != nil && (v.rawClosedOK || v.raw.Closed()) {
		boundErr = v.boundClose()
	}
	err := errors.Join(rawErr, boundErr)
	if err == nil {
		v.closedOK = true
	}
	return err
}

// ArchiveStore optionally persists archived logical sessions across process restarts.
// All methods are invoked outside Manager's internal mutex and MUST NOT synchronously
// call mutating Manager methods for the same SessionKey.
type ArchiveStore interface {
	// Save persists an archived logical session. When vm is non-nil, the physical VM
	// is still open and idle so the store may inspect top-level bindings before Manager
	// closes it. When vm is nil, the physical VM was already closed/unavailable and the
	// store should persist logical metadata without inspecting live VM state.
	// Returning a non-nil *ArchiveRecord enriches the session's LastArchive.
	Save(ctx context.Context, snap PersistedSession, vm VM) (*ArchiveRecord, error)

	// Load retrieves a previously persisted logical session by key.
	// Returning (nil, nil) indicates no archive exists for key.
	Load(ctx context.Context, key SessionKey) (*PersistedSession, error)

	// Delete removes any persisted archive for key. Must be idempotent if absent.
	Delete(ctx context.Context, key SessionKey) error
}

// ArchiveObserver receives ordered per-session notifications for archive and wake transitions.
// All callbacks are invoked outside Manager's internal mutex and MUST NOT synchronously
// call mutating Manager methods for the same SessionKey.
type ArchiveObserver interface {
	// OnBeforeArchive is invoked before vm.Close() during Hot -> Archived demotion.
	// When vm is nil, the physical VM was already closed. Returning a non-nil *ArchiveRecord
	// enriches the archive record (zero required fields are preserved from the base record).
	OnBeforeArchive(ctx context.Context, snap PersistedSession, vm VM) *ArchiveRecord

	// OnArchived is invoked after the physical VM is closed and the session is Archived.
	OnArchived(snap SessionSnapshot)

	// OnWoken is invoked after an Archived session attaches a fresh VM and returns to Hot.
	OnWoken(snap SessionSnapshot, prev *ArchiveRecord)
}

// ArchiveObserverFuncs is an adapter allowing callers to provide only the observer
// callbacks they care about.
type ArchiveObserverFuncs struct {
	BeforeArchive func(ctx context.Context, snap PersistedSession, vm VM) *ArchiveRecord
	Archived      func(snap SessionSnapshot)
	Woken         func(snap SessionSnapshot, prev *ArchiveRecord)
}

func (f ArchiveObserverFuncs) OnBeforeArchive(ctx context.Context, snap PersistedSession, vm VM) *ArchiveRecord {
	if f.BeforeArchive != nil {
		return f.BeforeArchive(ctx, snap, vm)
	}
	return nil
}

func (f ArchiveObserverFuncs) OnArchived(snap SessionSnapshot) {
	if f.Archived != nil {
		f.Archived(snap)
	}
}

func (f ArchiveObserverFuncs) OnWoken(snap SessionSnapshot, prev *ArchiveRecord) {
	if f.Woken != nil {
		f.Woken(snap, prev)
	}
}
