package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/klarkxy/doro/internal/preset"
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
	CWD          string
	Env          map[string]string
}

// VMFactory constructs a fresh physical VM for a logical session or ephemeral run.
// Returning (nil, nil) is treated as a factory error; successful calls MUST return a non-nil VM.
type VMFactory func(ctx context.Context, spec VMSpec) (VM, error)

// ModeVM adapts *mode.Session to host.VM, host.SlotInspector, and host.SlotRestorer
// using mode.Session's native InspectBindings and RestoreBindingWithContext APIs (#76).
type ModeVM struct {
	session *mode.Session
}

// NewModeVM wraps sess in a ModeVM implementing VM, SlotInspector, and SlotRestorer.
func NewModeVM(sess *mode.Session) *ModeVM {
	if sess == nil {
		return nil
	}
	return &ModeVM{session: sess}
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
func (m *ModeVM) Close() error { return m.session.Close() }
func (m *ModeVM) Closed() bool { return m.session.Closed() }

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
		if isReservedRuntimeBinding(name) {
			rep.Skipped = append(rep.Skipped, SkippedBinding{
				Name:   name,
				Reason: "reserved runtime global cannot be overwritten by archive restore",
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

var reservedRuntimeBindings = map[string]struct{}{
	"__proto__": {}, "prototype": {}, "constructor": {},
	"globalThis": {}, "require": {}, "session": {}, "help": {}, "dir": {},
	"exit": {}, "console": {}, "inputs": {}, "arguments": {}, "eval": {},
	"undefined": {}, "NaN": {}, "Infinity": {},
}

func isReservedRuntimeBinding(name string) bool {
	if _, bad := reservedRuntimeBindings[name]; bad {
		return true
	}
	return strings.HasPrefix(name, "__doro_")
}

// ModeVMFactory returns a VMFactory backed by *ModeVM (*mode.Session) using static opts.
//
// Note: Because mode.Options itself carries no CWD/Env fields, ModeVMFactory does not
// materialize VMSpec.CWD or VMSpec.Env into module registries. Callers that mount
// presets (such as coding fs/exec) and need per-session CWD/Env materialized on every
// new VM generation should use PresetVMFactory or ModeVMFactoryWithBuilder.
func ModeVMFactory(opts mode.Options) VMFactory {
	return func(ctx context.Context, _ VMSpec) (VM, error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		sess, err := mode.New(opts)
		if err != nil {
			return nil, err
		}
		return NewModeVM(sess), nil
	}
}

// ModeVMFactoryWithBuilder returns a VMFactory that constructs per-generation mode.Options
// (and an optional cleanup callback invoked when that physical VM closes) from VMSpec.
// The cleanup callback should release only per-generation resources, never shared client-owned
// handles such as a long-lived downstream MCP bridge.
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
		sess, err := mode.New(opts)
		if err != nil {
			if cleanup != nil {
				_ = cleanup()
			}
			return nil, err
		}
		mvm := NewModeVM(sess)
		if cleanup == nil {
			return mvm, nil
		}
		return &cleanupVM{inner: mvm, cleanup: cleanup}, nil
	}
}

// PresetVMConfig configures PresetVMFactory so each new VM generation materializes
// VMSpec.CWD (as ApplyOptions.WorkDir) and VMSpec.Env (overlayed in ApplyOptions.ChildEnv)
// into a fresh per-generation preset.BuildResult whose cleanup runs when that VM closes.
type PresetVMConfig struct {
	// Registry holds the presets to build per VM generation.
	Registry *preset.Registry

	// Presets lists the preset names to apply on each VM generation (e.g. ["coding"]).
	Presets []string

	// TrustMode is forwarded to preset.ApplyOptions.TrustMode.
	TrustMode bool

	// BaseChildEnv optionally transforms subprocess environment slices before applying
	// VMSpec.Env overrides (e.g. attaching recursion-guard markers).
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

// PresetVMFactory returns a VMFactory that builds a per-generation preset registry
// applying VMSpec.CWD and VMSpec.Env so fs/exec and other presets observe updated
// logical session environments across creation, archive wake-up, and Reset.
func PresetVMFactory(cfg PresetVMConfig) VMFactory {
	presetNames := append([]string(nil), cfg.Presets...)
	return ModeVMFactoryWithBuilder(func(ctx context.Context, spec VMSpec) (mode.Options, func() error, error) {
		opts := cfg.BaseModeOptions
		var buildRes *preset.BuildResult

		if cfg.Registry != nil && (len(presetNames) > 0 || cfg.SourceLoader != nil) {
			applyOpts := preset.ApplyOptions{
				WorkDir:   spec.CWD,
				TrustMode: cfg.TrustMode,
				ChildEnv:  composeChildEnv(cfg.BaseChildEnv, spec.Env),
			}
			var err error
			buildRes, err = cfg.Registry.Build(ctx, presetNames, applyOpts, cfg.SourceLoader)
			if err != nil {
				return mode.Options{}, nil, err
			}
		}

		var reg *mode.StaticRegistry
		if buildRes != nil && buildRes.Registry != nil {
			reg = buildRes.Registry
		} else if len(cfg.SharedNativeModules) > 0 || cfg.SourceLoader != nil {
			reg = mode.NewStaticRegistry(cfg.SourceLoader)
		}

		if reg != nil && len(cfg.SharedNativeModules) > 0 {
			names := make([]string, 0, len(cfg.SharedNativeModules))
			for name := range cfg.SharedNativeModules {
				names = append(names, name)
			}
			slices.Sort(names)
			for _, name := range names {
				if err := reg.RegisterNative(name, cfg.SharedNativeModules[name]); err != nil {
					if buildRes != nil {
						_ = buildRes.Close()
					}
					return mode.Options{}, nil, fmt.Errorf("register shared module %q: %w", name, err)
				}
			}
		}

		if reg != nil {
			opts.Modules = reg
		}

		var cleanup func() error
		if buildRes != nil {
			cleanup = buildRes.Close
		}
		return opts, cleanup, nil
	})
}

func composeChildEnv(baseFn func([]string) []string, overrides map[string]string) func([]string) []string {
	if baseFn == nil && len(overrides) == 0 {
		return nil
	}
	envCopy := cloneStringMap(overrides)
	return func(base []string) []string {
		var env []string
		if baseFn != nil {
			env = baseFn(base)
		} else {
			// Preserve preset's default recursion-guard markers even when session Env overrides are present.
			env = defaultNestedChildEnv(base)
		}
		if len(envCopy) == 0 {
			return env
		}
		// Apply session overrides, then re-enforce recursion-guard markers if BaseChildEnv was nil.
		env = applyEnvOverrides(env, envCopy)
		if baseFn == nil {
			env = ensureRecursionGuardMarkers(base, env)
		}
		return env
	}
}

func defaultNestedChildEnv(base []string) []string {
	return ensureRecursionGuardMarkers(base, base)
}

func ensureRecursionGuardMarkers(source, target []string) []string {
	depth := 0
	for _, entry := range source {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(k, "DORO_NESTING_DEPTH") {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				depth = max(depth, n)
			} else if strings.TrimSpace(v) != "" {
				depth = max(depth, 1)
			}
		} else if strings.EqualFold(k, "DORO_NESTED") && strings.TrimSpace(v) != "" && v != "0" && !strings.EqualFold(v, "false") {
			depth = max(depth, 1)
		}
	}
	out := make([]string, 0, len(target)+2)
	for _, entry := range target {
		k, _, ok := strings.Cut(entry, "=")
		if ok && (strings.EqualFold(k, "DORO_NESTED") || strings.EqualFold(k, "DORO_NESTING_DEPTH")) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, "DORO_NESTED=1", "DORO_NESTING_DEPTH="+strconv.Itoa(depth+1))
	return out
}

func applyEnvOverrides(base []string, overrides map[string]string) []string {
	caseInsensitive := runtime.GOOS == "windows"
	normalizeKey := func(k string) string {
		if caseInsensitive {
			return strings.ToUpper(k)
		}
		return k
	}

	out := make([]string, 0, len(base)+len(overrides))
	indexByKey := make(map[string]int, len(base)+len(overrides))

	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		nk := normalizeKey(k)
		if idx, exists := indexByKey[nk]; exists {
			out[idx] = entry
		} else {
			indexByKey[nk] = len(out)
			out = append(out, entry)
		}
	}

	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, k := range keys {
		entry := k + "=" + overrides[k]
		nk := normalizeKey(k)
		if idx, exists := indexByKey[nk]; exists {
			out[idx] = entry
		} else {
			indexByKey[nk] = len(out)
			out = append(out, entry)
		}
	}
	return out
}

type cleanupVM struct {
	inner   VM
	cleanup func() error
	once    sync.Once
	err     error
}

func (c *cleanupVM) ID() string { return c.inner.ID() }
func (c *cleanupVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	return c.inner.Submit(ctx, req)
}
func (c *cleanupVM) Closed() bool { return c.inner.Closed() }
func (c *cleanupVM) UnwrapVM() VM { return c.inner }
func (c *cleanupVM) Close() error {
	c.once.Do(func() {
		vmErr := c.inner.Close()
		var cleanErr error
		if c.cleanup != nil {
			cleanErr = c.cleanup()
		}
		c.err = errors.Join(vmErr, cleanErr)
	})
	return c.err
}

// managedVM wraps a physical VM inside Manager to cache its ID outside locks and
// guarantee Close() is serialized (never called concurrently on the same VM).
type managedVM struct {
	raw VM
	id  string

	closeMu     sync.Mutex
	closeCalled bool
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
	v.closeCalled = true
	err := v.raw.Close()
	if err == nil {
		v.closedOK = true
	}
	return err
}

func (v *managedVM) isClosedOK() bool {
	if v == nil {
		return true
	}
	v.closeMu.Lock()
	defer v.closeMu.Unlock()
	return v.closedOK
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
