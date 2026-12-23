package host

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/mode"
)

const (
	minAutoReapInterval = 10 * time.Millisecond
	maxAutoReapInterval = 30 * time.Second
)

// Config configures a Host Manager.
type Config struct {
	// MaxHotVMs bounds simultaneously live Hot VMs in the pool.
	// Zero means unlimited; negative values are rejected.
	// DefaultConfig sets this to DefaultMaxHotVMs (64).
	MaxHotVMs int

	// IdleTTL is the foreground-inactivity duration after which an idle Hot session
	// is demoted to StateArchived and its physical VM is closed.
	// Zero disables automatic idle demotion; negative values are rejected.
	// DefaultConfig sets this to DefaultIdleTTL (30m).
	IdleTTL time.Duration

	// ReapInterval controls how often the background idle reaper runs when IdleTTL > 0.
	// Zero auto-derives an interval from IdleTTL (clamped between 10ms and 30s).
	// Negative values are rejected.
	ReapInterval time.Duration

	// DisableReaper disables the background idle reaper goroutine even when IdleTTL > 0.
	// Callers (such as deterministic tests with an injectable Clock) can call SweepIdle explicitly.
	DisableReaper bool

	// MaxHistoryEntries optionally caps the per-session TurnRecord history length.
	// Zero means unlimited; negative values are rejected.
	MaxHistoryEntries int

	// DefaultCWD is applied to newly created logical sessions when Acquire/Submit
	// options leave CWD empty.
	DefaultCWD string

	// ModeOptions configures the default *mode.Session VMFactory when VMFactory is nil.
	ModeOptions mode.Options

	// VMFactory constructs physical VMs. If nil, ModeVMFactory(ModeOptions) is used.
	VMFactory VMFactory

	// ArchiveStore optionally persists archived logical sessions across process restarts (#91).
	ArchiveStore ArchiveStore

	// ArchiveObserver optionally observes archive and wake lifecycle transitions.
	ArchiveObserver ArchiveObserver

	// Clock optionally supplies the time source (defaults to time.Now) for deterministic tests.
	Clock func() time.Time
}

// DefaultConfig returns the recommended Host Manager configuration
// (MaxHotVMs: 64, IdleTTL: 30m).
func DefaultConfig() Config {
	return Config{
		MaxHotVMs: DefaultMaxHotVMs,
		IdleTTL:   DefaultIdleTTL,
	}
}

type archiveWork struct {
	session   *logicalSession
	vm        VM
	persisted PersistedSession
}

// Manager is the Host (L3) coordinator managing logical Sessions and the Hot VM pool.
// All exported methods are safe for concurrent use by multiple goroutines.
type Manager struct {
	maxHotVMs         int
	idleTTL           time.Duration
	reapInterval      time.Duration
	maxHistoryEntries int
	defaultCWD        string
	vmFactory         VMFactory
	store             ArchiveStore
	observer          ArchiveObserver
	clock             func() time.Time

	closeCtx    context.Context
	closeCancel context.CancelFunc
	closeDone   chan struct{}

	reaperStop chan struct{}
	reaperDone chan struct{}

	inFlightWG      sync.WaitGroup
	activeEphemeral atomic.Int64
	totalEphemeral  atomic.Uint64
	uniqueNameSeq   atomic.Uint64

	mu                  sync.Mutex
	closed              bool
	sessions            map[SessionKey]*logicalSession
	hotSlots            int
	activeSeq           uint64
	totalIdleDemotions  uint64
	totalLRUDemotions   uint64
	totalPoolBusyErrors uint64
}

// NewManager validates cfg, initializes the Host Manager, and starts the
// background idle reaper when IdleTTL > 0 and DisableReaper is false.
func NewManager(cfg Config) (*Manager, error) {
	if cfg.MaxHotVMs < 0 {
		return nil, fmt.Errorf("host: invalid MaxHotVMs %d: must be >= 0", cfg.MaxHotVMs)
	}
	if cfg.IdleTTL < 0 {
		return nil, fmt.Errorf("host: invalid IdleTTL %s: must be >= 0", cfg.IdleTTL)
	}
	if cfg.ReapInterval < 0 {
		return nil, fmt.Errorf("host: invalid ReapInterval %s: must be >= 0", cfg.ReapInterval)
	}
	if cfg.MaxHistoryEntries < 0 {
		return nil, fmt.Errorf("host: invalid MaxHistoryEntries %d: must be >= 0", cfg.MaxHistoryEntries)
	}

	factory := cfg.VMFactory
	if factory == nil {
		factory = ModeVMFactory(cfg.ModeOptions)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = time.Now
	}

	reapInterval := cfg.ReapInterval
	if reapInterval == 0 && cfg.IdleTTL > 0 {
		reapInterval = cfg.IdleTTL / 4
		if reapInterval < minAutoReapInterval {
			reapInterval = minAutoReapInterval
		}
		if reapInterval > maxAutoReapInterval {
			reapInterval = maxAutoReapInterval
		}
	}

	closeCtx, closeCancel := context.WithCancel(context.Background())

	m := &Manager{
		maxHotVMs:         cfg.MaxHotVMs,
		idleTTL:           cfg.IdleTTL,
		reapInterval:      reapInterval,
		maxHistoryEntries: cfg.MaxHistoryEntries,
		defaultCWD:        cfg.DefaultCWD,
		vmFactory:         factory,
		store:             cfg.ArchiveStore,
		observer:          cfg.ArchiveObserver,
		clock:             clk,
		closeCtx:          closeCtx,
		closeCancel:       closeCancel,
		closeDone:         make(chan struct{}),
		sessions:          make(map[SessionKey]*logicalSession),
	}

	if m.idleTTL > 0 && !cfg.DisableReaper {
		m.reaperStop = make(chan struct{})
		m.reaperDone = make(chan struct{})
		go m.reaperLoop()
	}

	return m, nil
}

func (m *Manager) now() time.Time {
	return m.clock()
}

func (m *Manager) nextSeqLocked() uint64 {
	m.activeSeq++
	return m.activeSeq
}

func (m *Manager) claimHotSlotLocked(s *logicalSession) {
	if !s.hasHotSlot {
		s.hasHotSlot = true
		m.hotSlots++
	}
}

func (m *Manager) releaseHotSlotLocked(s *logicalSession) {
	if s.hasHotSlot {
		s.hasHotSlot = false
		m.hotSlots--
	}
}

func (m *Manager) beginInFlight() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.inFlightWG.Add(1)
	return true
}

func (m *Manager) reaperLoop() {
	defer close(m.reaperDone)
	ticker := time.NewTicker(m.reapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.reaperStop:
			return
		case <-ticker.C:
			m.SweepIdle(m.closeCtx)
		}
	}
}

func (m *Manager) deriveFactoryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	merged, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.closeCtx, cancel)
	return merged, func() {
		stop()
		cancel()
	}
}

// Acquire ensures the logical session for key exists and is StateHot with a live VM attached.
// If key refers to an Archived session (in memory or in ArchiveStore), Acquire wakes it by
// attaching a fresh VM (incrementing VMGeneration) and returns WokeFromArchive=true with
// PreviousArchive and Notice populated.
func (m *Manager) Acquire(ctx context.Context, key SessionKey, opts AcquireOptions) (AcquireResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return AcquireResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return AcquireResult{}, err
	}
	if !m.beginInFlight() {
		return AcquireResult{}, ErrHostClosed
	}
	defer m.inFlightWG.Done()

	s, created, woke, prevArchive, err := m.ensureHotSession(ctx, key, opts.CWD, opts.Env, false)
	if err != nil {
		return AcquireResult{}, err
	}

	m.mu.Lock()
	snap := s.snapshotLocked()
	m.mu.Unlock()

	var notice string
	if woke {
		notice = formatWakeNotice(key, prevArchive, snap.VMGeneration, true)
	}

	return AcquireResult{
		Session:         snap,
		Created:         created,
		WokeFromArchive: woke,
		PreviousArchive: prevArchive,
		Notice:          notice,
	}, nil
}

// Submit executes one foreground turn on the logical session identified by key.
//
// If the logical session is currently StateArchived:
//   - WakeDirect attaches a fresh VM (VMGeneration+1) and runs req immediately.
//   - WakeTwoBeat attaches a fresh VM (VMGeneration+1), does NOT execute req,
//     and returns StatusSessionArchived with WokeFromArchive=true, CodeExecuted=false.
//
// If the session is already busy with another foreground turn, Submit returns ErrSessionBusy.
// If all MaxHotVMs slots are simultaneously busy and a new VM is required, Submit returns
// a retryable *PoolBusyError wrapping ErrPoolBusy.
func (m *Manager) Submit(ctx context.Context, key SessionKey, req mode.Request, opts SubmitOptions) (SubmitResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return SubmitResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return SubmitResult{}, err
	}
	if !m.beginInFlight() {
		return SubmitResult{}, ErrHostClosed
	}
	defer m.inFlightWG.Done()

	// For WakeTwoBeat, we don't reserve busy across the JS execution if we wake from archive,
	// because two-beat returns immediately after attaching the fresh VM without running code.
	s, _, woke, prevArchive, err := m.ensureHotSession(ctx, key, opts.CWD, opts.Env, true)
	if err != nil {
		return SubmitResult{}, err
	}

	if woke && opts.WakePolicy == WakeTwoBeat {
		m.mu.Lock()
		s.busy = false
		if m.closed {
			m.mu.Unlock()
			return SubmitResult{}, ErrHostClosed
		}
		now := m.now()
		s.lastActiveAt = now
		s.lastActiveSeq = m.nextSeqLocked()
		snap := s.snapshotLocked()
		m.mu.Unlock()

		notice := formatWakeNotice(key, prevArchive, snap.VMGeneration, false)
		return SubmitResult{
			SessionID:       snap.SessionID,
			Key:             snap.Key,
			State:           snap.State,
			VMID:            snap.VMID,
			VMGeneration:    snap.VMGeneration,
			Turn:            snap.TurnCount,
			WokeFromArchive: true,
			CodeExecuted:    false,
			Notice:          notice,
			PreviousArchive: prevArchive,
			Result: mode.Result{
				SessionID: snap.SessionID,
				Status:    StatusSessionArchived,
			},
		}, nil
	}

	m.mu.Lock()
	if m.closed || s.state != StateHot || s.vm == nil {
		s.busy = false
		m.mu.Unlock()
		return SubmitResult{}, ErrHostClosed
	}
	vm := s.vm
	vmGen := s.vmGen
	sessionID := s.id
	startTime := m.now()
	s.lastActiveAt = startTime
	s.lastActiveSeq = m.nextSeqLocked()
	m.mu.Unlock()

	res, submitErr := vm.Submit(ctx, req)
	endTime := m.now()
	duration := endTime.Sub(startTime)
	if duration < 0 {
		duration = 0
	}

	var postArchive *archiveWork
	m.mu.Lock()
	s.busy = false
	s.turnCount++
	turnNum := s.turnCount
	summary, errMsg := summarizeModeResult(res)
	s.recordTurnLocked(TurnRecord{
		Turn:          turnNum,
		VMGeneration:  vmGen,
		Participant:   strings.TrimSpace(opts.Participant),
		Timestamp:     startTime,
		Duration:      duration,
		Code:          req.Code,
		Status:        res.Status,
		HasResult:     res.HasResult,
		ResultSummary: summary,
		ErrorMessage:  errMsg,
	}, m.maxHistoryEntries)

	vmDead := res.SessionClosed || vm.Closed()
	if s.state == StateHot {
		s.lastActiveAt = endTime
		s.lastActiveSeq = m.nextSeqLocked()
		if vmDead && s.vm == vm {
			s.vm = nil
			s.state = StateArchived
			m.releaseHotSlotLocked(s)
			rec := ArchiveRecord{
				ArchivedAt:   endTime,
				Reason:       ArchiveReasonVMClosed,
				VMGeneration: vmGen,
				Note:         fmt.Sprintf("physical VM closed during turn (status: %s)", res.Status),
			}
			s.lastArchive = &rec
			s.startOpLocked(opArchiving)
			postArchive = &archiveWork{
				session:   s,
				vm:        vm,
				persisted: s.persistedLocked(rec),
			}
		}
	}
	finalState := s.state
	vmID := vm.ID()
	m.mu.Unlock()

	if postArchive != nil {
		m.finishArchive(context.Background(), *postArchive)
	}

	var notice string
	if woke {
		notice = formatWakeNotice(key, prevArchive, vmGen, true)
	}

	return SubmitResult{
		SessionID:       sessionID,
		Key:             key,
		State:           finalState,
		VMID:            vmID,
		VMGeneration:    vmGen,
		Turn:            turnNum,
		WokeFromArchive: woke,
		CodeExecuted:    true,
		Notice:          notice,
		PreviousArchive: prevArchive,
		Result:          res,
	}, submitErr
}

// RunEphemeral creates a throwaway physical VM, runs a single turn, and immediately
// closes the VM without entering the named session registry or invoking archive hooks.
func (m *Manager) RunEphemeral(ctx context.Context, req mode.Request, opts EphemeralOptions) (SubmitResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SubmitResult{}, err
	}
	if !m.beginInFlight() {
		return SubmitResult{}, ErrHostClosed
	}
	defer m.inFlightWG.Done()

	m.activeEphemeral.Add(1)
	defer m.activeEphemeral.Add(-1)
	m.totalEphemeral.Add(1)

	cwd := opts.CWD
	if cwd == "" {
		cwd = m.defaultCWD
	}

	spec := VMSpec{
		SessionID:    newLogicalSessionID(),
		VMGeneration: 1,
		Ephemeral:    true,
		CWD:          cwd,
		Env:          cloneStringMap(opts.Env),
	}

	factoryCtx, cancelFactory := m.deriveFactoryContext(ctx)
	vm, err := m.vmFactory(factoryCtx, spec)
	cancelFactory()
	if err != nil {
		return SubmitResult{}, fmt.Errorf("host: create ephemeral VM: %w", err)
	}

	// Ensure Host Manager.Close() cancels/closes an in-flight ephemeral VM promptly.
	stopCloser := context.AfterFunc(m.closeCtx, func() {
		_ = vm.Close()
	})
	defer func() {
		stopCloser()
		_ = vm.Close()
	}()

	res, submitErr := vm.Submit(ctx, req)
	res.SessionClosed = true

	return SubmitResult{
		SessionID:    spec.SessionID,
		State:        StateClosed,
		VMID:         vm.ID(),
		VMGeneration: 1,
		Turn:         1,
		Ephemeral:    true,
		CodeExecuted: true,
		Result:       res,
	}, submitErr
}

// Archive explicitly demotes an idle Hot session to StateArchived, releasing its VM.
// It never interrupts a busy session (returning ErrSessionBusy instead).
// Calling Archive on an already Archived session is an idempotent no-op.
func (m *Manager) Archive(ctx context.Context, key SessionKey, reason ArchiveReason) (SessionSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return SessionSnapshot{}, err
	}
	if reason == "" {
		reason = ArchiveReasonManual
	}
	if !m.beginInFlight() {
		return SessionSnapshot{}, ErrHostClosed
	}
	defer m.inFlightWG.Done()

	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return SessionSnapshot{}, ErrHostClosed
		}
		s, ok := m.sessions[key]
		if !ok || !s.isInitializedLocked() || s.state == StateClosed {
			m.mu.Unlock()
			return SessionSnapshot{}, ErrSessionNotFound
		}
		if s.opKind == opArchiving || s.opKind == opLoading {
			waitCh := s.opDone
			m.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return SessionSnapshot{}, ctx.Err()
			case <-m.closeCtx.Done():
				return SessionSnapshot{}, ErrHostClosed
			}
		}
		if s.busy || s.opKind != opNone {
			m.mu.Unlock()
			return SessionSnapshot{}, ErrSessionBusy
		}
		if s.state == StateArchived {
			snap := s.snapshotLocked()
			m.mu.Unlock()
			return snap, nil
		}

		// StateHot && !busy && opNone -> detach VM and archive.
		work := m.detachForArchiveLocked(s, reason, m.now())
		m.mu.Unlock()

		saveErr := m.finishArchive(ctx, work)

		m.mu.Lock()
		snap := s.snapshotLocked()
		m.mu.Unlock()
		return snap, saveErr
	}
}

// Reset replaces the physical VM of a logical session with a fresh VM (incrementing
// VMGeneration) while preserving logical identity, CWD, Env, and history.
// Reset never interrupts a busy session (returns ErrSessionBusy).
func (m *Manager) Reset(ctx context.Context, key SessionKey) (SessionSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return SessionSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return SessionSnapshot{}, err
	}
	if !m.beginInFlight() {
		return SessionSnapshot{}, ErrHostClosed
	}
	defer m.inFlightWG.Done()

	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return SessionSnapshot{}, ErrHostClosed
		}
		s, ok := m.sessions[key]
		if !ok || !s.isInitializedLocked() || s.state == StateClosed {
			m.mu.Unlock()
			return SessionSnapshot{}, ErrSessionNotFound
		}
		if s.opKind == opArchiving || s.opKind == opLoading {
			waitCh := s.opDone
			m.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return SessionSnapshot{}, ctx.Err()
			case <-m.closeCtx.Done():
				return SessionSnapshot{}, ErrHostClosed
			}
		}
		if s.busy || s.opKind != opNone {
			m.mu.Unlock()
			return SessionSnapshot{}, ErrSessionBusy
		}

		var (
			oldVM  VM
			victim *archiveWork
		)

		if s.state == StateHot {
			oldVM = s.vm
			s.vm = nil
		} else {
			var poolErr error
			victim, poolErr = m.ensureHotSlotForLocked(s, m.now())
			if poolErr != nil {
				m.mu.Unlock()
				return SessionSnapshot{}, poolErr
			}
		}

		s.startOpLocked(opResetting)
		spec := s.vmSpecLocked(s.vmGen + 1)
		m.mu.Unlock()

		if victim != nil {
			m.finishArchive(context.Background(), *victim)
		}
		if oldVM != nil {
			_ = oldVM.Close()
		}
		if m.store != nil {
			_ = m.store.Delete(ctx, key)
		}

		factoryCtx, cancelFactory := m.deriveFactoryContext(ctx)
		newVM, createErr := m.vmFactory(factoryCtx, spec)
		cancelFactory()

		m.mu.Lock()
		if createErr != nil || m.closed || s.state == StateClosed {
			m.releaseHotSlotLocked(s)
			if s.state != StateClosed {
				s.state = StateArchived
			}
			s.finishOpLocked()
			closed := m.closed
			m.mu.Unlock()
			if newVM != nil {
				_ = newVM.Close()
			}
			if createErr != nil {
				return SessionSnapshot{}, fmt.Errorf("host: reset VM for session %q: %w", key, createErr)
			}
			if closed {
				return SessionSnapshot{}, ErrHostClosed
			}
			return SessionSnapshot{}, ErrSessionNotFound
		}

		now := m.now()
		s.vm = newVM
		s.vmGen++
		s.state = StateHot
		s.lastArchive = nil
		s.lastActiveAt = now
		s.lastActiveSeq = m.nextSeqLocked()
		s.finishOpLocked()
		snap := s.snapshotLocked()
		m.mu.Unlock()

		return snap, nil
	}
}

// CloseSession transitions the logical session for key to terminal StateClosed,
// closes any attached VM, removes it from the registry, and deletes any persisted archive.
func (m *Manager) CloseSession(ctx context.Context, key SessionKey) error {
	if ctx == nil {
		ctx = context.Background()
	}
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return err
	}
	if !m.beginInFlight() {
		return ErrHostClosed
	}
	defer m.inFlightWG.Done()

	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return ErrHostClosed
		}
		s, ok := m.sessions[key]
		if !ok {
			m.mu.Unlock()
			// Still purge any disk-only archive if ArchiveStore is configured.
			if m.store != nil {
				if err := m.store.Delete(ctx, key); err != nil {
					return err
				}
			}
			return ErrSessionNotFound
		}
		if s.opKind != opNone {
			waitCh := s.opDone
			m.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return ctx.Err()
			case <-m.closeCtx.Done():
				return ErrHostClosed
			}
		}

		vm := s.vm
		s.vm = nil
		s.state = StateClosed
		m.releaseHotSlotLocked(s)
		delete(m.sessions, key)
		m.mu.Unlock()

		var closeErr error
		if vm != nil {
			closeErr = vm.Close()
		}
		if m.store != nil {
			if delErr := m.store.Delete(ctx, key); delErr != nil && closeErr == nil {
				closeErr = delErr
			}
		}
		return closeErr
	}
}

// UpdateEnvironment updates the logical CWD and/or Env overrides on an existing
// Hot or Archived session so changes persist across future VM generations.
func (m *Manager) UpdateEnvironment(key SessionKey, cwd *string, envSet map[string]string, envUnset []string) (SessionSnapshot, error) {
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return SessionSnapshot{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return SessionSnapshot{}, ErrHostClosed
	}
	s, ok := m.sessions[key]
	if !ok || !s.isInitializedLocked() || s.state == StateClosed {
		return SessionSnapshot{}, ErrSessionNotFound
	}
	if cwd != nil {
		s.cwd = *cwd
	}
	if len(envSet) > 0 {
		if s.env == nil {
			s.env = make(map[string]string, len(envSet))
		}
		for k, v := range envSet {
			s.env[k] = v
		}
	}
	for _, k := range envUnset {
		delete(s.env, k)
	}
	return s.snapshotLocked(), nil
}

// Get returns a point-in-time snapshot of an in-memory logical session without
// extending its idle timer.
func (m *Manager) Get(key SessionKey) (SessionSnapshot, bool) {
	key = key.Normalize()
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[key]
	if !ok || !s.isInitializedLocked() || s.state == StateClosed {
		return SessionSnapshot{}, false
	}
	return s.snapshotLocked(), true
}

// List returns point-in-time snapshots of all in-memory logical sessions (Hot and Archived),
// sorted deterministically by Namespace then Name. Does not extend idle timers.
func (m *Manager) List() []SessionSnapshot {
	m.mu.Lock()
	out := make([]SessionSnapshot, 0, len(m.sessions))
	for _, s := range m.sessions {
		if !s.isInitializedLocked() || s.state == StateClosed {
			continue
		}
		out = append(out, s.snapshotLocked())
	}
	m.mu.Unlock()

	slices.SortFunc(out, func(a, b SessionSnapshot) int {
		if c := cmp.Compare(a.Key.Namespace, b.Key.Namespace); c != 0 {
			return c
		}
		return cmp.Compare(a.Key.Name, b.Key.Name)
	})
	return out
}

// Stats returns point-in-time pool metrics and configuration.
func (m *Manager) Stats() Stats {
	m.mu.Lock()
	var (
		logical  int
		hot      int
		busy     int
		idle     int
		archived int
	)
	for _, s := range m.sessions {
		if !s.isInitializedLocked() || s.state == StateClosed {
			continue
		}
		logical++
		switch s.state {
		case StateHot:
			hot++
			if s.busy {
				busy++
			} else {
				idle++
			}
		case StateArchived:
			archived++
		}
	}
	stats := Stats{
		LogicalSessions:     logical,
		HotVMs:              hot,
		BusyVMs:             busy,
		IdleVMs:             idle,
		ArchivedSessions:    archived,
		MaxHotVMs:           m.maxHotVMs,
		IdleTTL:             m.idleTTL,
		ActiveEphemeral:     int(m.activeEphemeral.Load()),
		TotalEphemeralRuns:  m.totalEphemeral.Load(),
		TotalIdleDemotions:  m.totalIdleDemotions,
		TotalLRUDemotions:   m.totalLRUDemotions,
		TotalPoolBusyErrors: m.totalPoolBusyErrors,
		Closed:              m.closed,
	}
	m.mu.Unlock()
	return stats
}

// NewUniqueName allocates a unique session name with the given prefix that does
// not collide with any currently tracked session in the Manager.
func (m *Manager) NewUniqueName(prefix string) string {
	clean := strings.TrimSpace(prefix)
	if clean == "" {
		clean = "session"
	}
	for {
		seq := m.uniqueNameSeq.Add(1)
		candidate := fmt.Sprintf("%s-%d-%s", clean, seq, randomHexSuffix(4))
		m.mu.Lock()
		collision := false
		for key := range m.sessions {
			if key.Name == candidate {
				collision = true
				break
			}
		}
		m.mu.Unlock()
		if !collision {
			return candidate
		}
	}
}

// SweepIdle demotes all idle (!busy) Hot sessions whose foreground inactivity
// duration (now - LastActiveAt) is >= IdleTTL. Returns the number of sessions demoted.
func (m *Manager) SweepIdle(ctx context.Context) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if m.idleTTL <= 0 {
		return 0
	}
	if !m.beginInFlight() {
		return 0
	}
	defer m.inFlightWG.Done()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return 0
	}
	now := m.now()
	var victims []archiveWork
	for _, s := range m.sessions {
		if !s.isEvictableIdleLocked() {
			continue
		}
		if now.Sub(s.lastActiveAt) >= m.idleTTL {
			work := m.detachForArchiveLocked(s, ArchiveReasonIdleTTL, now)
			m.totalIdleDemotions++
			victims = append(victims, work)
		}
	}
	m.mu.Unlock()

	for _, w := range victims {
		m.finishArchive(ctx, w)
	}
	return len(victims)
}

// Close stops the background idle reaper, gracefully archives idle live sessions,
// closes all remaining live VMs (unblocking any in-flight Submit calls), and waits
// for all in-flight operations to exit with zero goroutine leaks. Safe to call repeatedly.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		done := m.closeDone
		m.mu.Unlock()
		<-done
		return nil
	}
	m.closed = true
	reaperStop := m.reaperStop
	reaperDone := m.reaperDone
	m.mu.Unlock()

	defer close(m.closeDone)

	// 1. Stop background reaper first so no new sweeps start.
	if reaperStop != nil {
		close(reaperStop)
		<-reaperDone
	}

	// 2. Cancel any in-flight VMFactory / ArchiveStore.Load operations.
	m.closeCancel()

	// 3. Snapshot and detach all live VMs: idle ones archive gracefully, busy ones close immediately.
	m.mu.Lock()
	now := m.now()
	var (
		idleArchives []archiveWork
		busyVMs      []VM
	)
	for _, s := range m.sessions {
		if s.vm == nil {
			continue
		}
		if s.isEvictableIdleLocked() {
			idleArchives = append(idleArchives, m.detachForArchiveLocked(s, ArchiveReasonHostShutdown, now))
		} else {
			vm := s.vm
			s.vm = nil
			m.releaseHotSlotLocked(s)
			if s.state == StateHot {
				s.state = StateArchived
				rec := ArchiveRecord{
					ArchivedAt:   now,
					Reason:       ArchiveReasonHostShutdown,
					VMGeneration: s.vmGen,
				}
				s.lastArchive = &rec
			}
			busyVMs = append(busyVMs, vm)
		}
	}
	m.mu.Unlock()

	var firstErr error
	for _, vm := range busyVMs {
		if err := vm.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, w := range idleArchives {
		if err := m.finishArchive(context.Background(), w); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	// 4. Wait for all in-flight operations to drain completely.
	m.inFlightWG.Wait()

	// 5. Final safety cleanup for any VM attached right before close.
	m.mu.Lock()
	var stragglers []VM
	for _, s := range m.sessions {
		if s.vm != nil {
			stragglers = append(stragglers, s.vm)
			s.vm = nil
		}
		m.releaseHotSlotLocked(s)
	}
	m.mu.Unlock()

	for _, vm := range stragglers {
		if err := vm.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	return firstErr
}

// ensureHotSession ensures key has a live Hot VM attached. If markBusy is true,
// s.busy is atomically set to true before returning (or ErrSessionBusy is returned
// if another foreground Submit is already running).
func (m *Manager) ensureHotSession(ctx context.Context, key SessionKey, initCWD string, initEnv map[string]string, markBusy bool) (s *logicalSession, created bool, woke bool, prevArchive *ArchiveRecord, err error) {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, false, false, nil, ErrHostClosed
		}

		existing, ok := m.sessions[key]
		if ok {
			// If another Submit already owns the session, fail fast with ErrSessionBusy.
			if existing.busy {
				if markBusy {
					m.mu.Unlock()
					return nil, false, false, nil, ErrSessionBusy
				}
				// Acquire on an already Hot & busy session succeeds without blocking.
				if existing.state == StateHot && existing.vm != nil {
					m.mu.Unlock()
					return existing, false, false, nil, nil
				}
			}

			// Wait for any in-flight lifecycle transition (archive/load/create/reset) to complete.
			if existing.opKind != opNone {
				if markBusy && (existing.opKind == opResetting || existing.opKind == opClosing) {
					m.mu.Unlock()
					return nil, false, false, nil, ErrSessionBusy
				}
				waitCh := existing.opDone
				m.mu.Unlock()
				select {
				case <-waitCh:
					continue
				case <-ctx.Done():
					return nil, false, false, nil, ctx.Err()
				case <-m.closeCtx.Done():
					return nil, false, false, nil, ErrHostClosed
				}
			}

			if existing.state == StateClosed {
				// Stale closed pointer (should already be removed); loop cleanly.
				delete(m.sessions, key)
				m.mu.Unlock()
				continue
			}

			// Fast path: already Hot with a healthy VM.
			if existing.state == StateHot {
				if existing.vm != nil && !existing.vm.Closed() {
					if markBusy {
						existing.busy = true
					}
					now := m.now()
					existing.lastActiveAt = now
					existing.lastActiveSeq = m.nextSeqLocked()
					m.mu.Unlock()
					return existing, false, false, nil, nil
				}
				// Underlying VM died unexpectedly outside Submit: demote to Archived and wake fresh.
				existing.vm = nil
				existing.state = StateArchived
				m.releaseHotSlotLocked(existing)
				rec := ArchiveRecord{
					ArchivedAt:   m.now(),
					Reason:       ArchiveReasonVMClosed,
					VMGeneration: existing.vmGen,
				}
				existing.lastArchive = &rec
			}

			// StateArchived -> wake by reserving a hot slot and attaching a fresh VM.
			now := m.now()
			victim, poolErr := m.ensureHotSlotForLocked(existing, now)
			if poolErr != nil {
				m.mu.Unlock()
				return nil, false, false, nil, poolErr
			}

			prev := cloneArchiveRecord(existing.lastArchive)
			existing.startOpLocked(opCreatingVM)
			if markBusy {
				existing.busy = true
			}
			spec := existing.vmSpecLocked(existing.vmGen + 1)
			m.mu.Unlock()

			return m.attachFreshVM(ctx, existing, spec, victim, false, true, prev)
		}

		// Not in memory: insert placeholder so concurrent callers for the same key coordinate.
		placeholder := &logicalSession{
			key: key,
		}
		placeholder.startOpLocked(opLoading)
		if markBusy {
			placeholder.busy = true
		}
		m.sessions[key] = placeholder
		m.mu.Unlock()

		// Check ArchiveStore outside the lock if configured.
		var persisted *PersistedSession
		if m.store != nil {
			loadCtx, cancelLoad := m.deriveFactoryContext(ctx)
			var loadErr error
			persisted, loadErr = m.store.Load(loadCtx, key)
			cancelLoad()
			if loadErr != nil {
				m.mu.Lock()
				placeholder.busy = false
				delete(m.sessions, key)
				placeholder.finishOpLocked()
				m.mu.Unlock()
				return nil, false, false, nil, fmt.Errorf("host: load archived session %q: %w", key, loadErr)
			}
		}

		// Re-acquire lock to hydrate placeholder and reserve a hot slot.
		m.mu.Lock()
		if m.closed {
			placeholder.busy = false
			delete(m.sessions, key)
			placeholder.finishOpLocked()
			m.mu.Unlock()
			return nil, false, false, nil, ErrHostClosed
		}

		now := m.now()
		var (
			isCreated bool
			isWoke    bool
			prev      *ArchiveRecord
		)
		if persisted != nil {
			placeholder.id = persisted.SessionID
			if placeholder.id == "" {
				placeholder.id = newLogicalSessionID()
			}
			placeholder.state = StateArchived
			placeholder.vmGen = persisted.VMGeneration
			placeholder.turnCount = persisted.TurnCount
			placeholder.cwd = persisted.CWD
			placeholder.env = cloneStringMap(persisted.Env)
			placeholder.history = cloneHistory(persisted.History)
			placeholder.createdAt = persisted.CreatedAt
			if placeholder.createdAt.IsZero() {
				placeholder.createdAt = now
			}
			placeholder.lastActiveAt = persisted.LastActiveAt
			if placeholder.lastActiveAt.IsZero() {
				placeholder.lastActiveAt = now
			}
			rec := *cloneArchiveRecord(&persisted.Archive)
			placeholder.lastArchive = &rec
			prev = cloneArchiveRecord(&rec)
			isWoke = true
		} else {
			cwd := initCWD
			if cwd == "" {
				cwd = m.defaultCWD
			}
			placeholder.id = newLogicalSessionID()
			placeholder.cwd = cwd
			placeholder.env = cloneStringMap(initEnv)
			placeholder.createdAt = now
			placeholder.lastActiveAt = now
			isCreated = true
		}

		victim, poolErr := m.ensureHotSlotForLocked(placeholder, now)
		if poolErr != nil {
			placeholder.busy = false
			if isCreated {
				delete(m.sessions, key)
			}
			// If hydrated from ArchiveStore, keep it cleanly in StateArchived for retry.
			placeholder.finishOpLocked()
			m.mu.Unlock()
			return nil, false, false, nil, poolErr
		}

		placeholder.opKind = opCreatingVM
		spec := placeholder.vmSpecLocked(placeholder.vmGen + 1)
		m.mu.Unlock()

		return m.attachFreshVM(ctx, placeholder, spec, victim, isCreated, isWoke, prev)
	}
}

func (m *Manager) attachFreshVM(
	ctx context.Context,
	s *logicalSession,
	spec VMSpec,
	victim *archiveWork,
	isCreated bool,
	isWoke bool,
	prevArchive *ArchiveRecord,
) (*logicalSession, bool, bool, *ArchiveRecord, error) {
	// Complete any LRU victim archival before spinning up the replacement VM.
	if victim != nil {
		m.finishArchive(context.Background(), *victim)
	}

	factoryCtx, cancelFactory := m.deriveFactoryContext(ctx)
	vm, createErr := m.vmFactory(factoryCtx, spec)
	cancelFactory()

	m.mu.Lock()
	if createErr != nil || m.closed || s.state == StateClosed {
		m.releaseHotSlotLocked(s)
		s.busy = false
		if isCreated && s.state == "" {
			delete(m.sessions, s.key)
		}
		s.finishOpLocked()
		closed := m.closed
		m.mu.Unlock()

		if vm != nil {
			_ = vm.Close()
		}
		if createErr != nil {
			return nil, false, false, nil, fmt.Errorf("host: create VM for session %q: %w", s.key, createErr)
		}
		if closed {
			return nil, false, false, nil, ErrHostClosed
		}
		return nil, false, false, nil, ErrSessionNotFound
	}

	now := m.now()
	s.vm = vm
	s.vmGen++
	s.state = StateHot
	s.lastActiveAt = now
	s.lastActiveSeq = m.nextSeqLocked()
	s.finishOpLocked()
	var wakeSnap SessionSnapshot
	if isWoke && m.observer != nil {
		wakeSnap = s.snapshotLocked()
	}
	m.mu.Unlock()

	if isWoke && m.observer != nil {
		m.observer.OnWoken(wakeSnap, cloneArchiveRecord(prevArchive))
	}
	return s, isCreated, isWoke, prevArchive, nil
}

// ensureHotSlotForLocked guarantees a hot slot for target under m.mu.
// If the pool is at MaxHotVMs, it detaches the least-recently-used idle (!busy) Hot
// session for archival and transfers its slot to target.
// If all hot slots are simultaneously busy, it returns *PoolBusyError without mutating state.
func (m *Manager) ensureHotSlotForLocked(target *logicalSession, now time.Time) (*archiveWork, error) {
	if target.hasHotSlot {
		return nil, nil
	}
	if m.maxHotVMs == 0 || m.hotSlots < m.maxHotVMs {
		m.claimHotSlotLocked(target)
		return nil, nil
	}

	// Pool full: pick the least-recently-used idle (!busy) Hot session.
	var victim *logicalSession
	for _, cand := range m.sessions {
		if cand == target || !cand.isEvictableIdleLocked() {
			continue
		}
		if victim == nil || isOlderLRU(cand, victim) {
			victim = cand
		}
	}

	if victim == nil {
		m.totalPoolBusyErrors++
		return nil, &PoolBusyError{
			MaxHotVMs: m.maxHotVMs,
			HotVMs:    m.hotSlots,
			BusyVMs:   m.hotSlots,
		}
	}

	work := m.detachForArchiveLocked(victim, ArchiveReasonLRUEviction, now)
	m.totalLRUDemotions++
	m.claimHotSlotLocked(target)
	return &work, nil
}

func isOlderLRU(a, b *logicalSession) bool {
	if !a.lastActiveAt.Equal(b.lastActiveAt) {
		return a.lastActiveAt.Before(b.lastActiveAt)
	}
	return a.lastActiveSeq < b.lastActiveSeq
}

func (m *Manager) detachForArchiveLocked(s *logicalSession, reason ArchiveReason, now time.Time) archiveWork {
	vm := s.vm
	s.vm = nil
	s.state = StateArchived
	m.releaseHotSlotLocked(s)

	rec := ArchiveRecord{
		ArchivedAt:   now,
		Reason:       reason,
		VMGeneration: s.vmGen,
	}
	s.lastArchive = &rec
	s.startOpLocked(opArchiving)

	return archiveWork{
		session:   s,
		vm:        vm,
		persisted: s.persistedLocked(rec),
	}
}

func (m *Manager) finishArchive(ctx context.Context, w archiveWork) error {
	if ctx == nil {
		ctx = context.Background()
	}

	persisted := w.persisted
	if m.observer != nil {
		if enriched := m.observer.OnBeforeArchive(ctx, persisted, w.vm); enriched != nil {
			persisted.Archive = *cloneArchiveRecord(enriched)
		}
	}

	var saveErr error
	if m.store != nil {
		savedRec, err := m.store.Save(ctx, persisted, w.vm)
		if err != nil {
			saveErr = err
		}
		if savedRec != nil {
			persisted.Archive = *cloneArchiveRecord(savedRec)
		}
	}

	// Always close the physical VM even if ArchiveStore.Save failed, so VMs never leak.
	if w.vm != nil {
		_ = w.vm.Close()
	}

	m.mu.Lock()
	if w.session.state == StateArchived {
		w.session.lastArchive = cloneArchiveRecord(&persisted.Archive)
	}
	w.session.finishOpLocked()
	var archivedSnap SessionSnapshot
	if m.observer != nil {
		archivedSnap = w.session.snapshotLocked()
	}
	m.mu.Unlock()

	if m.observer != nil {
		m.observer.OnArchived(archivedSnap)
	}
	return saveErr
}
