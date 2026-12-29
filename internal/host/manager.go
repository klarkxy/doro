package host

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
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

	// ShutdownArchiveTimeout bounds archive hooks invoked during Manager.Close.
	// Zero uses DefaultShutdownArchiveTimeout (10s); negative values are rejected.
	ShutdownArchiveTimeout time.Duration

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

	// SnapshotMetadataProvider optionally supplies ResumeMetadata (touched files,
	// active bgprocs, unknown-outcome receipts) during session archiving (#416/#10).
	SnapshotMetadataProvider SnapshotMetadataProvider

	// RestorePolicy optionally hardens same-scope archive wake-up and binding restore
	// (scope enforcement, PathGuard CWD re-validation, disabled-env dropping, and
	// protected host/window globals).
	RestorePolicy *RestorePolicy

	// Clock optionally supplies the time source (defaults to time.Now) for deterministic tests.
	Clock func() time.Time
}

// DefaultConfig returns the recommended Host Manager configuration
// (MaxHotVMs: 64, IdleTTL: 30m, ShutdownArchiveTimeout: 10s).
func DefaultConfig() Config {
	return Config{
		MaxHotVMs:              DefaultMaxHotVMs,
		IdleTTL:                DefaultIdleTTL,
		ShutdownArchiveTimeout: DefaultShutdownArchiveTimeout,
	}
}

// Manager is the Host (L3) coordinator managing logical Sessions and the Hot VM pool.
// All exported methods are safe for concurrent use by multiple goroutines.
type Manager struct {
	maxHotVMs              int
	idleTTL                time.Duration
	reapInterval           time.Duration
	shutdownArchiveTimeout time.Duration
	maxHistoryEntries      int
	defaultCWD             string
	vmFactory              VMFactory
	store                  ArchiveStore
	observer               ArchiveObserver
	snapshotMetaProvider   SnapshotMetadataProvider
	restorePolicy          *RestorePolicy
	clock                  func() time.Time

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
	ephemeralVMs        map[*managedVM]struct{}
	pendingCloses       []func() error
	unreleasedVMs       []*managedVM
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
	if cfg.ShutdownArchiveTimeout < 0 {
		return nil, fmt.Errorf("host: invalid ShutdownArchiveTimeout %s: must be >= 0", cfg.ShutdownArchiveTimeout)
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

	shutdownTimeout := cfg.ShutdownArchiveTimeout
	if shutdownTimeout == 0 {
		shutdownTimeout = DefaultShutdownArchiveTimeout
	}

	closeCtx, closeCancel := context.WithCancel(context.Background())

	m := &Manager{
		maxHotVMs:              cfg.MaxHotVMs,
		idleTTL:                cfg.IdleTTL,
		reapInterval:           reapInterval,
		shutdownArchiveTimeout: shutdownTimeout,
		maxHistoryEntries:      cfg.MaxHistoryEntries,
		defaultCWD:             cfg.DefaultCWD,
		vmFactory:              factory,
		store:                  cfg.ArchiveStore,
		observer:               cfg.ArchiveObserver,
		snapshotMetaProvider:   cfg.SnapshotMetadataProvider,
		restorePolicy:          cloneRestorePolicy(cfg.RestorePolicy),
		clock:                  clk,
		closeCtx:               closeCtx,
		closeCancel:            closeCancel,
		closeDone:              make(chan struct{}),
		sessions:               make(map[SessionKey]*logicalSession),
		ephemeralVMs:           make(map[*managedVM]struct{}),
	}

	if m.idleTTL > 0 && !cfg.DisableReaper {
		m.reaperStop = make(chan struct{})
		m.reaperDone = make(chan struct{})
		go m.reaperLoop()
	}

	return m, nil
}

func (m *Manager) withLock(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn()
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
		case <-m.closeCtx.Done():
			return
		case <-ticker.C:
			m.SweepIdle(m.closeCtx)
		}
	}
}

func (m *Manager) deriveRunContext(ctx context.Context) (context.Context, context.CancelFunc) {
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

	_, snap, created, woke, prevArchive, reconcileRep, restoreNotice, err := m.ensureHotSession(ctx, key, opts.CWD, opts.Env, false)
	if err != nil {
		return AcquireResult{}, err
	}

	var notice string
	if woke {
		notice = appendNotice(formatWakeNotice(key, prevArchive, snap.VMGeneration, true), restoreNotice)
	}

	return AcquireResult{
		Session:         snap,
		Created:         created,
		WokeFromArchive: woke,
		PreviousArchive: cloneArchiveRecord(prevArchive),
		Reconcile:       reconcileRep.Clone(),
		Notice:          notice,
	}, nil
}

// A VM can pass its context to another Submit. Only the turn whose Done
// channel we canceled should classify that cancellation as a local close.
type submitCloseCause struct {
	turn <-chan struct{}
	by   error
}

// Preserve cancellation for VMs that return context.Cause instead of ctx.Err.
func (*submitCloseCause) Error() string { return context.Canceled.Error() }
func (*submitCloseCause) Unwrap() error { return context.Canceled }

// A custom VM may report cancellation only in Result. Preserve its typed
// error when present, and never infer failure solely from a canceled context.
func interruptedSubmitError(by error, res mode.Result, err error) error {
	status := res.Status
	if status == "" && res.Error != nil {
		status = res.Error.Status
	}
	// The runtime fixes the outcome before invoking TurnEventEnd. A close
	// in that callback cancels the host context, not the completed evaluation.
	switch status {
	case mode.StatusTimeout, mode.StatusRuntimeError, mode.StatusSyntaxError, mode.StatusInvalidInput, mode.StatusBusy:
		if err == nil {
			return nil
		}
		return errors.Join(by, err)
	}

	if err == nil {
		switch status {
		case mode.StatusCanceled:
			err = mode.ErrCanceled
		case mode.StatusInterrupted:
			err = mode.ErrInterrupted
		case mode.StatusClosed:
			err = mode.ErrClosed
		default:
			return nil
		}
		if res.Error != nil {
			// A custom VM need not repeat Result.Status in Error.Status.
			if res.Error.Status == status {
				err = res.Error
			} else {
				err = errors.Join(err, res.Error)
			}
		}
	}
	// Leave arbitrary Is and Unwrap methods to the caller. Even after
	// releasing busy, a reentrant Close would wait for this Submit.
	if err == mode.ErrClosed || (res.Error != nil && err == res.Error && res.Error.Status == mode.StatusClosed) {
		return errors.Join(by, err)
	}
	return errors.Join(by, mode.ErrClosed, err)
}

// Submit executes one foreground turn on the logical session identified by key.
//
// If the logical session is currently StateArchived:
//   - WakeDirect attaches a fresh VM (VMGeneration+1) and runs req immediately.
//   - WakeTwoBeat attaches a fresh VM (VMGeneration+1), does NOT execute req,
//     and returns StatusSessionArchived with WokeFromArchive=true, CodeExecuted=false.
//     If that freshly woken VM is evicted again before Beat 2 executes, Beat 2 still
//     executes directly without looping on StatusSessionArchived.
//
// If the session is already busy with another foreground turn, Submit returns ErrSessionBusy.
// If all MaxHotVMs slots are simultaneously busy executing foreground turns and a new VM
// is required, Submit returns a retryable *PoolBusyError wrapping ErrPoolBusy.
// If CloseSession or Close cancels a running turn first, an interruption
// or an unclassified VM error matches ErrSessionClosed or ErrHostClosed,
// mode.ErrClosed, and the original VM error. A close during finalization
// adds only the host marker to an existing error. It does not reclassify
// a caller cancellation or turn a successful evaluation into a failure.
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
	if opts.LogicalTurnSeq && (req.MinTurnSeq < 0 || req.MinTurnSeq > min(int64(math.MaxInt), int64(mode.MaxSafeInteger))) {
		err := &mode.Error{Status: mode.StatusInvalidInput, Message: "turn sequence out of range", Cause: mode.ErrInvalidInput}
		return SubmitResult{Result: mode.Result{Status: err.Status, Error: err}}, err
	}
	if !m.beginInFlight() {
		return SubmitResult{}, ErrHostClosed
	}
	defer m.inFlightWG.Done()

	s, _, _, woke, prevArchive, reconcileRep, restoreNotice, err := m.ensureHotSession(ctx, key, opts.CWD, opts.Env, true)
	if err != nil {
		return SubmitResult{}, err
	}

	// Panic-safe busy cleanup: guarantees s.busy and s.busyDone are always released even if
	// a custom VM.Submit panics and an outer framework recovers.
	busyReleased := false
	releaseBusy := func() {
		if busyReleased {
			return
		}
		busyReleased = true
		m.withLock(func() {
			s.postTurn = postTurnNone
			s.endBusyLocked()
		})
	}
	defer releaseBusy()

	// Check two-beat interception or continuation linearly inside a single critical section.
	var (
		interceptTwoBeat   bool
		twoBeatSnap        SessionSnapshot
		vm                 *managedVM
		vmGen              int
		sessionID          string
		startTime          time.Time
		effectivePrev      = prevArchive
		effectiveReconcile = reconcileRep
		pendingNotice      string
		preExecErr         error
	)

	execCtx, cancelExec := context.WithCancelCause(ctx)
	defer cancelExec(nil)
	cancelForClose := func(by error) {
		cancelExec(&submitCloseCause{turn: execCtx.Done(), by: by})
	}
	stop := context.AfterFunc(m.closeCtx, func() { cancelForClose(ErrHostClosed) })
	defer stop()

	m.withLock(func() {
		if m.closed {
			s.postTurn = postTurnNone
			s.endBusyLocked()
			busyReleased = true
			preExecErr = ErrHostClosed
			return
		}
		if s.closing || s.state == StateClosed || m.sessions[key] != s {
			s.postTurn = postTurnNone
			s.endBusyLocked()
			busyReleased = true
			preExecErr = ErrSessionClosed
			return
		}
		if s.state != StateHot || s.vm == nil {
			s.postTurn = postTurnNone
			s.endBusyLocked()
			busyReleased = true
			preExecErr = ErrSessionClosed
			return
		}

		// If Beat 1 previously warned and no foreground turn executed since, Beat 2
		// proceeds directly (even if an intervening LRU/TTL cycle forced a fresh VM),
		// carrying forward the original archive context.
		continuingFromTwoBeat := s.twoBeatPending && s.turnCount == s.twoBeatTurn
		if woke && opts.WakePolicy == WakeTwoBeat && !continuingFromTwoBeat {
			s.twoBeatPending = true
			s.twoBeatTurn = s.turnCount
			s.twoBeatPrevArchive = prevArchive
			pendingNotice = s.pendingNotice
			s.pendingNotice = ""
			s.twoBeatReconcile = reconcileRep
			s.postTurn = postTurnNone
			s.endBusyLocked()
			busyReleased = true
			now := m.now()
			s.lastActiveAt = now
			s.lastActiveSeq = m.nextSeqLocked()
			twoBeatSnap = s.identityLocked()
			interceptTwoBeat = true
			return
		}

		if continuingFromTwoBeat {
			if s.twoBeatPrevArchive != nil {
				effectivePrev = s.twoBeatPrevArchive
			}
			if s.twoBeatReconcile != nil && effectiveReconcile == nil {
				effectiveReconcile = s.twoBeatReconcile
			}
		}

		vm = s.vm
		vmGen = s.vmGen
		sessionID = s.id
		// Number from the logical session, including turns that precede
		// a reset or cold wake. Beat one and setup scripts do not run here.
		if opts.LogicalTurnSeq {
			if s.turnCount == math.MaxInt {
				preExecErr = fmt.Errorf("%w: turn sequence exceeds host history range", mode.ErrInvalidArgument)
				return
			}
			req.MinTurnSeq = max(req.MinTurnSeq, int64(s.turnCount)+1)
		}
		pendingNotice = s.pendingNotice
		s.pendingNotice = ""
		startTime = m.now()
		s.lastActiveAt = startTime
		s.lastActiveSeq = m.nextSeqLocked()
		s.submitCancel = cancelForClose
	})

	if preExecErr != nil {
		return SubmitResult{}, preExecErr
	}

	if interceptTwoBeat {
		notice := appendNotice(appendNotice(formatWakeNotice(key, prevArchive, twoBeatSnap.VMGeneration, false), restoreNotice), pendingNotice)
		return SubmitResult{
			SessionID:       twoBeatSnap.SessionID,
			Key:             twoBeatSnap.Key,
			State:           twoBeatSnap.State,
			VMID:            twoBeatSnap.VMID,
			VMGeneration:    twoBeatSnap.VMGeneration,
			Turn:            twoBeatSnap.TurnCount,
			WokeFromArchive: true,
			CodeExecuted:    false,
			Notice:          notice,
			PreviousArchive: opts.previousArchive(prevArchive),
			Reconcile:       reconcileRep.Clone(),
			Result: mode.Result{
				SessionID: twoBeatSnap.VMID,
				Status:    StatusSessionArchived,
			},
		}, nil
	}

	res, submitErr := vm.raw.Submit(execCtx, req)
	// Snapshot the first cancellation before Closed or result marshaling
	// can race a later close. A parent may forward another turn's cause.
	var canceledBy, closingBy error
	callerCanceled := false
	if execCtx.Err() != nil {
		if cause, ok := context.Cause(execCtx).(*submitCloseCause); ok && cause.turn == execCtx.Done() {
			canceledBy = cause.by
		} else {
			callerCanceled = true
		}
	}
	endTime := m.now()
	duration := endTime.Sub(startTime)
	if duration < 0 {
		duration = 0
	}

	// Check VM closed status outside m.mu so external VM.Closed() never runs under the lock.
	vmDead := res.SessionClosed || vm.raw.Closed()
	// Marshaling a large result (or a custom VM's MarshalJSON) must not
	// hold the pool lock and block unrelated sessions.
	summary, errMsg := summarizeModeResult(res)

	var (
		postArchive  *archiveWork
		turnNum      int
		finalState   SessionState
		finalVMID    = vm.id
		finalVMGen   = vmGen
		participant  = strings.Clone(strings.TrimSpace(opts.Participant))
		scheduledAct postTurnAction
		actOldVM     *managedVM
	)

	m.withLock(func() {
		s.twoBeatPending = false
		s.twoBeatPrevArchive = nil
		s.twoBeatReconcile = nil
		scheduledAct = s.postTurn
		s.postTurn = postTurnNone

		// A caller floor or nested evaluation can skip public numbers.
		// Do not create a logical turn if the VM rejected the request
		// before allocating one. Per-generation runners still count calls.
		if !opts.LogicalTurnSeq || res.TurnSeq > 0 {
			s.turnCount++
			if opts.LogicalTurnSeq && res.TurnSeq > int64(s.turnCount) {
				s.turnCount = int(res.TurnSeq)
			}
			turnNum = s.turnCount
			// Nested turns own public numbers but are not separate host
			// submissions. Preserve the outer receipt and skip those numbers.
			if opts.LogicalTurnSeq && res.LastTurnSeq > int64(s.turnCount) {
				s.turnCount = int(min(res.LastTurnSeq, int64(math.MaxInt)))
			}
			s.recordTurnLocked(TurnRecord{
				Turn:          turnNum,
				VMGeneration:  vmGen,
				Participant:   participant,
				Timestamp:     startTime,
				Duration:      duration,
				Code:          req.Code,
				Status:        res.Status,
				HasResult:     res.HasResult,
				ResultSummary: summary,
				ErrorMessage:  errMsg,
			}, m.maxHistoryEntries)
		}

		if m.closed || s.closing || s.state == StateClosed {
			scheduledAct = postTurnNone
			// The closer can be waiting for busyDone. Report the disposition
			// of this window without waiting for physical teardown.
			finalState, closingBy = StateClosed, ErrSessionClosed
			if m.closed && s.opKind != opClosing && s.state != StateClosed {
				finalState, closingBy = StateArchived, ErrHostClosed
			}
			res.SessionClosed = true
			s.endBusyLocked()
			busyReleased = true
			return
		}

		// A scheduled reset or close may fail and leave this VM live. Its
		// idle interval starts when the foreground work finished as usual.
		s.lastActiveAt = endTime
		s.lastActiveSeq = m.nextSeqLocked()

		// Atomically transition busy -> opClosing/opResetting for any in-turn session.close()/reset().
		if scheduledAct == postTurnClose {
			s.closing = true
			s.startOpLocked(opClosing)
			actOldVM = s.vm
			s.endBusyLocked()
			busyReleased = true
			finalState = StateClosed
			return
		}
		if scheduledAct == postTurnReset {
			actOldVM = s.vm
			s.startOpLocked(opResetting)
			s.endBusyLocked()
			busyReleased = true
			finalState = StateArchived
			return
		}

		s.endBusyLocked()
		busyReleased = true

		if s.state == StateHot {
			if vmDead && s.vm == vm {
				s.vm = nil
				s.state = StateArchived
				rec := ArchiveRecord{
					ArchivedAt:   endTime,
					Reason:       ArchiveReasonVMClosed,
					VMGeneration: vmGen,
					Note:         fmt.Sprintf("physical VM closed during turn (status: %s)", res.Status),
				}
				s.lastArchive = &rec
				s.startOpLocked(opArchiving)
				postArchive = &archiveWork{
					session:         s,
					vm:              vm,
					window:          s.window,
					vmAlreadyClosed: true,
					persisted:       s.persistedLocked(rec),
				}
			}
		}
		finalState = s.state
	})

	if canceledBy != nil {
		submitErr = interruptedSubmitError(canceledBy, res, submitErr)
	} else if closingBy != nil && !callerCanceled && submitErr != nil {
		submitErr = errors.Join(closingBy, submitErr)
	}

	switch scheduledAct {
	case postTurnClose:
		state, actErr := m.finishSessionClose(ctx, s, actOldVM, nil)
		res.SessionClosed = (actErr == nil)
		finalState = state
		if actErr != nil {
			submitErr = errors.Join(submitErr, actErr)
		}
	case postTurnReset:
		resetSnap, actErr := m.completeReset(ctx, s, actOldVM, nil, true, false)
		if resetSnap.State == StateHot {
			finalState = resetSnap.State
			finalVMGen = resetSnap.VMGeneration
			finalVMID = resetSnap.VMID
		} else {
			finalState = StateArchived
		}
		if actErr != nil {
			submitErr = errors.Join(submitErr, actErr)
		}
	default:
		if postArchive != nil {
			archCtx, cancelArch := m.deriveRunContext(ctx)
			defer cancelArch()
			_, _, _ = m.finishArchive(archCtx, *postArchive)
		}
	}

	var notice string
	if woke {
		notice = appendNotice(formatWakeNotice(key, effectivePrev, vmGen, true), restoreNotice)
	}
	notice = appendNotice(notice, pendingNotice)

	return SubmitResult{
		SessionID:       sessionID,
		Key:             key,
		State:           finalState,
		VMID:            finalVMID,
		VMGeneration:    finalVMGen,
		ResetAfterTurn:  finalVMGen != vmGen,
		Turn:            turnNum,
		WokeFromArchive: woke,
		CodeExecuted:    true,
		Notice:          notice,
		PreviousArchive: opts.previousArchive(effectivePrev),
		Reconcile:       effectiveReconcile.Clone(),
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
		InitialCWD:   cwd,
		CWD:          cwd,
		Env:          cloneStringMap(opts.Env),
	}

	vm, err := m.createManagedVM(ctx, spec)
	if err != nil {
		return SubmitResult{}, fmt.Errorf("host: create ephemeral VM: %w", err)
	}

	// Register ephemeral VM so Manager.Close can synchronously close it without
	// spawning an untracked AfterFunc goroutine.
	var closedDuringStart bool
	m.withLock(func() {
		if m.closed {
			closedDuringStart = true
			return
		}
		m.ephemeralVMs[vm] = struct{}{}
	})
	if closedDuringStart {
		if cErr := vm.closeOnce(); cErr != nil {
			m.withLock(func() { m.recordFailedCloseLocked(vm) })
		}
		return SubmitResult{}, ErrHostClosed
	}

	var closeErr error
	closeEphemeral := func() {
		m.withLock(func() {
			delete(m.ephemeralVMs, vm)
		})
		closeErr = vm.closeOnce()
		if closeErr != nil {
			m.withLock(func() {
				m.recordFailedCloseLocked(vm)
			})
		}
	}

	// Panic-safe cleanup in case vm.raw.Submit panics.
	cleaned := false
	defer func() {
		if !cleaned {
			closeEphemeral()
		}
	}()

	execCtx, cancelExec := m.deriveRunContext(ctx)
	res, submitErr := vm.raw.Submit(execCtx, req)
	cancelExec()

	cleaned = true
	closeEphemeral()

	if closeErr == nil {
		res.SessionClosed = true
	}
	finalState := StateClosed
	if closeErr != nil {
		res.SessionClosed = false
		submitErr = errors.Join(submitErr, fmt.Errorf("host: close ephemeral VM: %w", closeErr))
	}

	return SubmitResult{
		SessionID:    spec.SessionID,
		State:        finalState,
		VMID:         vm.id,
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
		var (
			waitCh  chan struct{}
			already bool
			snap    SessionSnapshot
			work    archiveWork
			retErr  error
		)
		m.withLock(func() {
			if m.closed {
				retErr = ErrHostClosed
				return
			}
			s, ok := m.sessions[key]
			if !ok || !s.isInitializedLocked() || s.state == StateClosed {
				retErr = ErrSessionNotFound
				return
			}
			if s.opKind == opArchiving || s.opKind == opLoading {
				waitCh = s.opDone
				return
			}
			if s.busy || s.closing || s.opKind != opNone {
				retErr = ErrSessionBusy
				return
			}
			if s.state == StateArchived {
				snap = s.snapshotLocked()
				already = true
				return
			}
			// Keep hot slot reserved until vm.Close() finishes inside finishArchive.
			work = m.beginArchiveLocked(s, reason, m.now())
			work.returnSnapshot = true
		})

		if retErr != nil {
			return SessionSnapshot{}, retErr
		}
		if waitCh != nil {
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return SessionSnapshot{}, ctx.Err()
			case <-m.closeCtx.Done():
				return SessionSnapshot{}, ErrHostClosed
			}
		}
		if already {
			return snap, nil
		}

		archCtx, cancelArch := m.deriveRunContext(ctx)
		defer cancelArch()
		finalSnap, _, archErr := m.finishArchive(archCtx, work)
		return finalSnap, archErr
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
		var (
			waitCh       chan struct{}
			s            *logicalSession
			oldVM        *managedVM
			victim       *archiveWork
			fromArchived bool
			retErr       error
		)
		m.withLock(func() {
			if m.closed {
				retErr = ErrHostClosed
				return
			}
			cand, ok := m.sessions[key]
			if !ok || !cand.isInitializedLocked() || cand.state == StateClosed {
				retErr = ErrSessionNotFound
				return
			}
			if cand.opKind == opArchiving || cand.opKind == opLoading {
				waitCh = cand.opDone
				return
			}
			if cand.busy || cand.closing || cand.opKind != opNone {
				retErr = ErrSessionBusy
				return
			}

			s = cand
			if s.state == StateHot {
				oldVM = s.vm
			} else {
				fromArchived = true
				var poolWait chan struct{}
				var poolErr error
				victim, poolWait, poolErr = m.ensureHotSlotForLocked(s, m.now())
				if poolWait != nil {
					waitCh = poolWait
					return
				}
				if poolErr != nil {
					retErr = poolErr
					return
				}
			}

			s.startOpLocked(opResetting)
		})

		if retErr != nil {
			return SessionSnapshot{}, retErr
		}
		if waitCh != nil {
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return SessionSnapshot{}, ctx.Err()
			case <-m.closeCtx.Done():
				return SessionSnapshot{}, ErrHostClosed
			}
		}

		return m.completeReset(ctx, s, oldVM, victim, false, fromArchived)
	}
}

// CloseSession transitions the logical session for key to terminal StateClosed,
// closes any attached VM (interrupting an active turn if busy), deletes any persisted
// archive before releasing the session tombstone, and removes it from the registry.
//
// If key is absent from memory but exists in ArchiveStore, CloseSession deletes the
// cold archive and returns nil. If key exists neither in memory nor in ArchiveStore,
// CloseSession returns ErrSessionNotFound.
func (m *Manager) CloseSession(ctx context.Context, key SessionKey) error {
	if ctx == nil {
		ctx = context.Background()
	}
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !m.beginInFlight() {
		return ErrHostClosed
	}
	defer m.inFlightWG.Done()

	for {
		var (
			waitCh    chan struct{}
			tombstone *logicalSession
			vm        *managedVM
			busyWait  chan struct{}
			cancelSub context.CancelCauseFunc
			diskOnly  bool
			retErr    error
		)
		m.withLock(func() {
			if m.closed {
				retErr = ErrHostClosed
				return
			}
			s, ok := m.sessions[key]
			if !ok {
				if m.store == nil {
					retErr = ErrSessionNotFound
					return
				}
				// Insert closing tombstone so concurrent Submit/Acquire cannot load
				// the old archive from disk while we inspect and delete it.
				tombstone = &logicalSession{
					key:     key,
					state:   StateClosed,
					closing: true,
				}
				tombstone.startOpLocked(opClosing)
				m.sessions[key] = tombstone
				diskOnly = true
				return
			}
			if s.opKind != opNone {
				waitCh = s.opDone
				return
			}

			// Keep s in m.sessions as an opClosing tombstone until vm.Close(), busy drain,
			// and ArchiveStore.Delete have all completed.
			tombstone = s
			s.closing = true
			s.startOpLocked(opClosing)
			vm = s.vm
			busyWait = s.busyDone
			cancelSub = s.submitCancel
		})

		if retErr != nil {
			return retErr
		}
		if waitCh != nil {
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return ctx.Err()
			case <-m.closeCtx.Done():
				return ErrHostClosed
			}
		}

		if !diskOnly {
			if cancelSub != nil {
				cancelSub(ErrSessionClosed)
			}
			_, err := m.finishSessionClose(ctx, tombstone, vm, busyWait)
			return err
		}

		// A disk-only key has no live VM to drain.
		defer m.withLock(func() {
			if m.sessions[key] == tombstone {
				delete(m.sessions, key)
			}
			tombstone.finishOpLocked()
		})
		storeCtx, cancelStore := m.deriveRunContext(ctx)
		defer cancelStore()
		persisted, err := m.store.Load(storeCtx, key)
		if err != nil {
			return fmt.Errorf("host: inspect archived session %q for close: %w", key, err)
		}
		if persisted == nil {
			return ErrSessionNotFound
		}
		return m.store.Delete(storeCtx, key)
	}
}

// UpdateEnvironment updates the logical CWD and/or Env overrides on an existing
// Hot or Archived session so changes persist across future VM generations.
// envUnset removes an override (including an explicit process.env deletion),
// allowing the base environment to supply the value again.
func (m *Manager) UpdateEnvironment(key SessionKey, cwd *string, envSet map[string]string, envUnset []string) (SessionSnapshot, error) {
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return SessionSnapshot{}, err
	}
	var (
		snap SessionSnapshot
		err  error
	)
	m.withLock(func() {
		if m.closed {
			err = ErrHostClosed
			return
		}
		s, ok := m.sessions[key]
		if !ok || !s.isInitializedLocked() || s.state == StateClosed || s.closing {
			err = ErrSessionNotFound
			return
		}
		if s.opKind != opNone {
			err = ErrSessionBusy
			return
		}
		if cwd != nil {
			s.cwd = strings.Clone(*cwd)
		}
		if len(envSet) > 0 {
			if s.env == nil {
				s.env = make(map[string]string, len(envSet))
			}
			for _, k := range slices.Sorted(maps.Keys(envSet)) {
				s.clearEnvOverrideLocked(k, s.envCaseFold)
				s.env[strings.Clone(k)] = strings.Clone(envSet[k])
			}
		}
		for _, k := range envUnset {
			s.clearEnvOverrideLocked(k, s.envCaseFold)
		}
		if m.store != nil && s.state == StateArchived && (cwd != nil || len(envSet)+len(envUnset) > 0) {
			s.queuePersistLocked()
		}
		snap = s.snapshotLocked()
	})
	return snap, err
}

// Get returns a point-in-time snapshot of an in-memory logical session without
// extending its idle timer.
func (m *Manager) Get(key SessionKey) (SessionSnapshot, bool) {
	key = key.Normalize()
	var (
		snap SessionSnapshot
		ok   bool
	)
	m.withLock(func() {
		s := m.visibleSessionLocked(key)
		if s == nil {
			return
		}
		snap = s.snapshotLocked()
		ok = true
	})
	return snap, ok
}

// List returns point-in-time snapshots of all in-memory logical sessions (Hot and Archived),
// sorted deterministically by Namespace then Name. Does not extend idle timers.
func (m *Manager) List() []SessionSnapshot {
	var out []SessionSnapshot
	m.withLock(func() {
		out = make([]SessionSnapshot, 0, len(m.sessions))
		for _, s := range m.sessions {
			if !s.isInitializedLocked() || s.state == StateClosed {
				continue
			}
			out = append(out, s.snapshotLocked())
		}
	})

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
	var stats Stats
	m.withLock(func() {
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
				if s.vm != nil {
					hot++
					if s.busy {
						busy++
					} else {
						idle++
					}
				}
			case StateArchived:
				archived++
			}
		}
		stats = Stats{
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
	})
	return stats
}

// NewUniqueName allocates a unique session name with the given prefix that does
// not collide with any currently tracked session in the Manager.
func (m *Manager) NewUniqueName(prefix string) string {
	clean := strings.TrimSpace(prefix)
	if clean == "" {
		clean = "session"
	} else {
		clean = strings.Clone(clean)
	}
	for {
		seq := m.uniqueNameSeq.Add(1)
		candidate := fmt.Sprintf("%s-%d-%s", clean, seq, randomHexSuffix(8))
		collision := false
		m.withLock(func() {
			for key := range m.sessions {
				if key.Name == candidate {
					collision = true
					break
				}
			}
		})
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

	var victims []archiveWork
	m.withLock(func() {
		if m.closed {
			return
		}
		now := m.now()
		for _, s := range m.sessions {
			if !s.isEvictableIdleLocked() {
				continue
			}
			if now.Sub(s.lastActiveAt) >= m.idleTTL {
				work := m.beginArchiveLocked(s, ArchiveReasonIdleTTL, now)
				work.idleSweep = true
				victims = append(victims, work)
			}
		}
	})

	if len(victims) == 0 {
		return 0
	}

	archCtx, cancelArch := m.deriveRunContext(ctx)
	defer cancelArch()

	// finishArchive releases its own claim even on panic. Roll back the
	// remaining claims if a callback unwinds the sweep.
	defer func() {
		if len(victims) != 0 {
			m.withLock(func() {
				for _, w := range victims {
					w.session.finishOpLocked()
				}
			})
		}
	}()
	demoted := 0
	for len(victims) > 0 {
		w := victims[0]
		victims = victims[1:]
		if _, retired, _ := m.finishArchive(archCtx, w); retired {
			demoted++
		}
	}
	return demoted
}

// finishSessionClose owns opClosing for both CloseSession and session.close().
// Keep the key reserved through physical close, busy drain and archive deletion.
func (m *Manager) finishSessionClose(ctx context.Context, s *logicalSession, vm *managedVM, busyWait <-chan struct{}) (SessionState, error) {
	deleted := false
	defer m.withLock(func() {
		switch {
		case s.vm != nil:
			// Only reopen admission if shutdown has not taken ownership.
			// A canceled turn may already have dropped its busy flag.
			s.closing = m.closed
		case !deleted:
			// Keep the tombstone until the persisted archive is gone.
			s.pendingDelete = true
		case m.sessions[s.key] == s:
			delete(m.sessions, s.key)
		}
		s.finishOpLocked()
	})

	released, closeErr := m.closeForRelease(vm)
	if released {
		m.withLock(func() {
			s.vm = nil
			s.state = StateClosed
			// A failed Delete can only be retried as a delete, never a save.
			s.pendingPersist = nil
			m.releaseHotSlotLocked(s)
		})
	}
	if busyWait != nil {
		<-busyWait
	}
	if !released {
		return StateHot, closeErr
	}

	var delErr error
	if m.store != nil {
		delCtx, cancel := m.deriveRunContext(ctx)
		defer cancel()
		delErr = m.store.Delete(delCtx, s.key)
	}
	deleted = delErr == nil
	return StateClosed, errors.Join(closeErr, delErr)
}

type shutdownVM struct {
	session *logicalSession
	vm      *managedVM
}

// Busy shutdown never snapshots a partially executed generation. A pending
// save from an earlier generation must survive the interruption.
func (m *Manager) closeForShutdown(w shutdownVM) error {
	released, err := m.closeForRelease(w.vm)
	if released {
		m.withLock(func() {
			s := w.session
			s.vm = nil
			s.window = nil
			s.state = StateArchived
			s.lastArchive = &ArchiveRecord{
				ArchivedAt: m.now(), Reason: ArchiveReasonHostShutdown, VMGeneration: s.vmGen,
			}
			m.releaseHotSlotLocked(s)
		})
	}
	return err
}

// Close cancels in-flight operations, stops the background idle reaper, gracefully
// archives idle live sessions (bounded by ShutdownArchiveTimeout), closes all remaining
// live VMs (named and ephemeral), retries any previously failed VM closes, and waits
// for all in-flight operations to exit with zero goroutine leaks. Safe to call repeatedly.
func (m *Manager) Close() error {
	var (
		alreadyClosed bool
		closeDone     chan struct{}
		reaperStop    chan struct{}
		reaperDone    chan struct{}
		ephemeralVMs  []*managedVM
	)
	m.withLock(func() {
		if m.closed {
			alreadyClosed = true
			closeDone = m.closeDone
			return
		}
		m.closed = true
		// A turn or reset can finish during cancellation. Reserve those
		// generations for close without inspection before their owners can
		// make them look idle and overwrite a recoverable archive.
		for _, s := range m.sessions {
			if s.vm != nil && (s.busy || s.opKind == opResetting) {
				s.closing = true
			}
		}
		reaperStop = m.reaperStop
		reaperDone = m.reaperDone
		for vm := range m.ephemeralVMs {
			ephemeralVMs = append(ephemeralVMs, vm)
		}
	})
	if alreadyClosed {
		<-closeDone
		return nil
	}

	defer close(m.closeDone)

	// 1. Cancel closeCtx FIRST so any reaper blocked inside SweepIdle hooks,
	// any in-flight VMFactory/Load, and any in-flight VM.Submit unblock immediately.
	m.closeCancel()

	// 2. Stop and wait for background reaper goroutine.
	if reaperStop != nil {
		close(reaperStop)
		<-reaperDone
	}

	// 3. Claim live VMs. The owning operation detaches each after physical close.
	var (
		idleArchives  []archiveWork
		busyVMs       []shutdownVM
		busyCancels   []context.CancelCauseFunc
		pendingCloses []func() error
	)
	m.withLock(func() {
		now := m.now()
		for _, s := range m.sessions {
			// Existing owners will release their VM before inFlightWG drains.
			if s.vm == nil || s.opKind == opArchiving || s.opKind == opClosing || s.opKind == opResetting {
				continue
			}
			if s.isEvictableIdleLocked() {
				idleArchives = append(idleArchives, m.beginArchiveLocked(s, ArchiveReasonHostShutdown, now))
			} else {
				s.closing = true
				if s.submitCancel != nil {
					busyCancels = append(busyCancels, s.submitCancel)
				}
				busyVMs = append(busyVMs, shutdownVM{s, s.vm})
			}
		}
	})

	var errs []error
	for _, cancel := range busyCancels {
		cancel(ErrHostClosed)
	}
	for _, vm := range ephemeralVMs {
		if err := vm.closeOnce(); err != nil {
			errs = append(errs, err)
		}
	}
	for _, vm := range busyVMs {
		if err := m.closeForShutdown(vm); err != nil {
			errs = append(errs, err)
		}
	}

	if len(idleArchives) > 0 {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), m.shutdownArchiveTimeout)
		for _, w := range idleArchives {
			if _, _, err := m.finishArchive(shutdownCtx, w); err != nil {
				errs = append(errs, err)
			}
		}
		cancelShutdown()
	}

	// 4. Wait for all in-flight operations to drain completely.
	m.inFlightWG.Wait()

	// 5. Final cleanup pass for any straggler or previously failed-close VMs,
	// plus best-effort persistence for any Archived session whose in-flight Save was canceled by Close.
	var (
		stragglers   []shutdownVM
		unreleased   []*managedVM
		retryPersist []PersistedSession
	)
	m.withLock(func() {
		for _, s := range m.sessions {
			if s.vm != nil {
				stragglers = append(stragglers, shutdownVM{s, s.vm})
			} else {
				m.releaseHotSlotLocked(s)
			}
			// A detached save is still valid if both Save and physical Close
			// failed. Only a newer save, reset or terminal delete supersedes it.
			if m.store != nil && s.state != StateClosed && s.pendingPersist != nil {
				retryPersist = append(retryPersist, *s.pendingPersist)
				s.pendingPersist = nil
			}
		}
		unreleased = m.unreleasedVMs
		m.unreleasedVMs = nil
		for vm := range m.ephemeralVMs {
			pendingCloses = append(pendingCloses, vm.closeOnce)
			delete(m.ephemeralVMs, vm)
		}
	})

	if len(retryPersist) > 0 {
		retryCtx, cancelRetry := context.WithTimeout(context.Background(), m.shutdownArchiveTimeout)
		for _, snap := range retryPersist {
			if _, err := m.store.Save(retryCtx, snap, nil); err != nil {
				errs = append(errs, err)
			}
		}
		cancelRetry()
	}

	for _, vm := range stragglers {
		if err := m.closeForShutdown(vm); err != nil {
			errs = append(errs, err)
		}
	}
	for _, vm := range unreleased {
		if _, err := m.closeForRelease(vm); err != nil {
			errs = append(errs, err)
		}
	}
	// Include cleanup failures from the last physical close attempts.
	m.withLock(func() {
		pendingCloses = append(pendingCloses, m.pendingCloses...)
		m.pendingCloses = nil
	})
	for _, retry := range pendingCloses {
		if err := retry(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// ensureHotSession ensures key has a live Hot VM attached and returns a linearizable
// snapshot captured in the same critical section. If markBusy is true, s.busy is
// atomically acquired before returning (or ErrSessionBusy is returned if another
// foreground Submit is already running). The previous archive is an immutable
// internal record. Callers copy it at the public boundary, outside m.mu.
func (m *Manager) ensureHotSession(
	ctx context.Context,
	key SessionKey,
	initCWD string,
	initEnv map[string]string,
	markBusy bool,
) (s *logicalSession, snap SessionSnapshot, created bool, woke bool, prevArchive *ArchiveRecord, reconcileRep *ReconcileReport, restoreNotice string, err error) {
	for {
		var (
			waitCh          chan struct{}
			fastHit         bool
			checkVMClosed   *managedVM
			checkSession    *logicalSession
			wakeExisting    *logicalSession
			wakeSpec        VMSpec
			wakeVictim      *archiveWork
			wakePrev        *ArchiveRecord
			loadPlaceholder *logicalSession
			retErr          error
		)

		m.withLock(func() {
			if m.closed {
				retErr = ErrHostClosed
				return
			}

			existing, ok := m.sessions[key]
			if ok {
				if existing.busy {
					if markBusy {
						retErr = ErrSessionBusy
						return
					}
					if existing.state == StateHot && existing.vm != nil && !existing.closing {
						s = existing
						snap = existing.snapshotLocked()
						fastHit = true
						return
					}
				}

				if existing.opKind != opNone {
					if markBusy && existing.opKind == opResetting {
						retErr = ErrSessionBusy
						return
					}
					waitCh = existing.opDone
					return
				}

				if existing.state == StateClosed || existing.closing {
					if existing.pendingDelete {
						// Previous CloseSession failed ArchiveStore.Delete; refuse resurrection
						// until CloseSession succeeds in purging the persisted archive.
						retErr = ErrSessionClosed
						return
					}
					delete(m.sessions, key)
					// Loop cleanly to create a fresh session.
					return
				}

				if existing.state == StateHot {
					if existing.vm != nil {
						// Check VM.Closed() outside m.mu to avoid holding the lock across custom VM code.
						checkVMClosed = existing.vm
						checkSession = existing
						return
					}
					// Defensive fallback if vm is nil.
					existing.state = StateArchived
					m.releaseHotSlotLocked(existing)
				}

				// StateArchived -> reserve hot slot and attach fresh VM.
				now := m.now()
				victim, poolWait, poolErr := m.ensureHotSlotForLocked(existing, now)
				if poolWait != nil {
					waitCh = poolWait
					return
				}
				if poolErr != nil {
					retErr = poolErr
					return
				}

				wakePrev = existing.lastArchive
				existing.startOpLocked(opCreatingVM)
				if markBusy {
					existing.beginBusyLocked()
				}
				wakeSpec = m.vmSpecLocked(existing)
				wakeExisting = existing
				wakeVictim = victim
				return
			}

			// Not in memory: insert placeholder so concurrent callers coordinate.
			placeholder := &logicalSession{key: key, envCaseFold: runtime.GOOS == "windows"}
			placeholder.startOpLocked(opLoading)
			if markBusy {
				placeholder.beginBusyLocked()
			}
			m.sessions[key] = placeholder
			loadPlaceholder = placeholder
		})

		if retErr != nil {
			return nil, SessionSnapshot{}, false, false, nil, nil, "", retErr
		}
		if fastHit {
			return s, snap, false, false, nil, nil, "", nil
		}
		if waitCh != nil {
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, SessionSnapshot{}, false, false, nil, nil, "", ctx.Err()
			case <-m.closeCtx.Done():
				return nil, SessionSnapshot{}, false, false, nil, nil, "", ErrHostClosed
			}
		}

		// Outside-lock health check for existing Hot VM.
		if checkVMClosed != nil {
			vmDead := checkVMClosed.raw.Closed()
			var deadArchive *archiveWork
			var confirmedHit bool
			m.withLock(func() {
				if m.closed {
					retErr = ErrHostClosed
					return
				}
				if m.sessions[key] != checkSession || checkSession.vm != checkVMClosed || checkSession.state != StateHot || checkSession.closing || checkSession.opKind != opNone {
					// State changed concurrently; retry loop cleanly.
					return
				}
				if checkSession.busy {
					if markBusy {
						retErr = ErrSessionBusy
						return
					}
					s = checkSession
					snap = checkSession.snapshotLocked()
					confirmedHit = true
					return
				}
				if !vmDead {
					if markBusy {
						checkSession.beginBusyLocked()
						now := m.now()
						checkSession.lastActiveAt = now
						checkSession.lastActiveSeq = m.nextSeqLocked()
					} else {
						// Only Acquire consumes the snapshot. Submit uses the
						// busy session directly, regardless of its history size.
						snap = checkSession.snapshotLocked()
					}
					s = checkSession
					confirmedHit = true
					return
				}
				// Underlying VM died externally: archive uniformly (vm=nil to hooks), then retry loop to wake.
				now := m.now()
				checkSession.vm = nil
				checkSession.state = StateArchived
				rec := ArchiveRecord{
					ArchivedAt:   now,
					Reason:       ArchiveReasonVMClosed,
					VMGeneration: checkSession.vmGen,
					Note:         "physical VM closed before turn",
				}
				checkSession.lastArchive = &rec
				checkSession.startOpLocked(opArchiving)
				deadArchive = &archiveWork{
					session:         checkSession,
					vm:              checkVMClosed,
					window:          checkSession.window,
					vmAlreadyClosed: true,
					persisted:       checkSession.persistedLocked(rec),
				}
			})
			if retErr != nil {
				return nil, SessionSnapshot{}, false, false, nil, nil, "", retErr
			}
			if confirmedHit {
				return s, snap, false, false, nil, nil, "", nil
			}
			if deadArchive != nil {
				archCtx, cancelArch := m.deriveRunContext(ctx)
				_, _, _ = m.finishArchive(archCtx, *deadArchive)
				cancelArch()
			}
			continue
		}

		if wakeExisting != nil {
			return m.attachFreshVM(ctx, wakeExisting, wakeSpec, wakeVictim, false, true, wakePrev)
		}

		if loadPlaceholder == nil {
			// Stale closed entry was cleaned; loop cleanly.
			continue
		}

		// Handle placeholder hydration from ArchiveStore outside m.mu with panic-safe cleanup.
		persisted, loadErr := m.loadPlaceholderFromStore(ctx, key, loadPlaceholder)
		if loadErr != nil {
			return nil, SessionSnapshot{}, false, false, nil, nil, "", loadErr
		}

		// Re-acquire lock to hydrate placeholder and reserve a hot slot.
		var (
			isCreated bool
			isWoke    bool
			prev      *ArchiveRecord
			victim    *archiveWork
			spec      VMSpec
			poolWait  chan struct{}
			poolErr   error
		)
		m.withLock(func() {
			if m.closed {
				loadPlaceholder.endBusyLocked()
				if m.sessions[key] == loadPlaceholder {
					delete(m.sessions, key)
				}
				loadPlaceholder.finishOpLocked()
				retErr = ErrHostClosed
				return
			}

			now := m.now()
			if persisted != nil {
				loadPlaceholder.id = persisted.SessionID
				if loadPlaceholder.id == "" {
					loadPlaceholder.id = newLogicalSessionID()
				}
				loadPlaceholder.state = StateArchived
				loadPlaceholder.vmGen = persisted.VMGeneration
				loadPlaceholder.turnCount = persisted.TurnCount
				loadPlaceholder.initialCWD = persisted.InitialCWD
				if loadPlaceholder.initialCWD == "" {
					loadPlaceholder.initialCWD = persisted.CWD
				}
				loadPlaceholder.cwd = persisted.CWD
				loadPlaceholder.env = persisted.Env
				loadPlaceholder.unsetEnv = persisted.UnsetEnv
				loadPlaceholder.history = persisted.History
				loadPlaceholder.createdAt = persisted.CreatedAt
				if loadPlaceholder.createdAt.IsZero() {
					loadPlaceholder.createdAt = now
				}
				loadPlaceholder.lastActiveAt = persisted.LastActiveAt
				if loadPlaceholder.lastActiveAt.IsZero() {
					loadPlaceholder.lastActiveAt = now
				}
				rec := persisted.Archive
				loadPlaceholder.lastArchive = &rec
				loadPlaceholder.lastResumeMeta = ResumeMetadata{
					TouchedFiles:       slices.Clone(persisted.TouchedFiles),
					HadRunningBGProcs:  max(0, persisted.HadRunningBGProcs),
					HadUnknownReceipts: persisted.HadUnknownReceipts,
				}
				prev = &rec
				isWoke = true
			} else {
				cwd := initCWD
				if cwd == "" {
					cwd = m.defaultCWD
				}
				loadPlaceholder.id = newLogicalSessionID()
				loadPlaceholder.cwd = strings.Clone(cwd)
				loadPlaceholder.initialCWD = loadPlaceholder.cwd
				loadPlaceholder.env = cloneStringMap(initEnv)
				loadPlaceholder.createdAt = now
				loadPlaceholder.lastActiveAt = now
				isCreated = true
			}

			victim, poolWait, poolErr = m.ensureHotSlotForLocked(loadPlaceholder, now)
			if poolWait != nil || poolErr != nil {
				loadPlaceholder.endBusyLocked()
				if isCreated && m.sessions[key] == loadPlaceholder {
					delete(m.sessions, key)
				}
				loadPlaceholder.finishOpLocked()
				return
			}

			loadPlaceholder.opKind = opCreatingVM
			spec = m.vmSpecLocked(loadPlaceholder)
		})

		if retErr != nil {
			return nil, SessionSnapshot{}, false, false, nil, nil, "", retErr
		}
		if poolWait != nil {
			select {
			case <-poolWait:
				continue
			case <-ctx.Done():
				return nil, SessionSnapshot{}, false, false, nil, nil, "", ctx.Err()
			case <-m.closeCtx.Done():
				return nil, SessionSnapshot{}, false, false, nil, nil, "", ErrHostClosed
			}
		}
		if poolErr != nil {
			return nil, SessionSnapshot{}, false, false, nil, nil, "", poolErr
		}

		return m.attachFreshVM(ctx, loadPlaceholder, spec, victim, isCreated, isWoke, prev)
	}
}

func (m *Manager) loadPlaceholderFromStore(ctx context.Context, key SessionKey, placeholder *logicalSession) (*PersistedSession, error) {
	if m.store == nil {
		return nil, nil
	}

	completed := false
	defer func() {
		if completed {
			return
		}
		m.withLock(func() {
			placeholder.endBusyLocked()
			if m.sessions[key] == placeholder {
				delete(m.sessions, key)
			}
			placeholder.finishOpLocked()
		})
	}()

	loadCtx, cancelLoad := m.deriveRunContext(ctx)
	persisted, loadErr := m.store.Load(loadCtx, key)
	cancelLoad()
	if loadErr != nil {
		return nil, fmt.Errorf("host: load archived session %q: %w", key, loadErr)
	}
	if persisted != nil {
		// Verify archive belongs to the exact requested physical scope/key BEFORE
		// hydrating History, manifest, bindings, CWD, or Env onto the logical session.
		loadedKey := persisted.Key.Normalize()
		if loadedKey != key || (m.restorePolicy != nil && m.restorePolicy.ExpectedNamespace != "" && loadedKey.Namespace != m.restorePolicy.ExpectedNamespace) {
			completed = true
			return nil, nil
		}

		// FileArchiveStore decodes into a new, exclusively owned session.
		// A custom store may retain everything it returns. Take private
		// copies before publishing and without holding the pool lock.
		_, owned := m.store.(*FileArchiveStore)
		if !owned {
			local := *persisted
			local.Env = cloneStringMap(persisted.Env)
			local.UnsetEnv = slices.Clone(persisted.UnsetEnv)
			local.Archive = *cloneArchiveRecord(&persisted.Archive)
			local.TouchedFiles = slices.Clone(persisted.TouchedFiles)
			persisted = &local
		}
		if !owned || (m.maxHistoryEntries > 0 && len(persisted.History) > m.maxHistoryEntries) {
			persisted.History = trimAndCloneHistory(persisted.History, m.maxHistoryEntries)
		}
		if m.restorePolicy != nil && m.restorePolicy.DiscardEnv {
			persisted.Env = nil
			persisted.UnsetEnv = nil
		}
	}
	completed = true
	return persisted, nil
}

func (m *Manager) sanitizeWakeSpec(spec *VMSpec) (mutated bool, notice string, err error) {
	if m.restorePolicy == nil {
		return false, "", nil
	}
	if m.restorePolicy.DiscardEnv && (len(spec.Env) > 0 || len(spec.UnsetEnv) > 0) {
		spec.Env = nil
		spec.UnsetEnv = nil
		mutated = true
	}
	pg := m.restorePolicy.PathGuard
	if pg == nil {
		return mutated, "", nil
	}
	fallbackRaw := m.restorePolicy.FallbackCWD
	if strings.TrimSpace(fallbackRaw) == "" {
		fallbackRaw = pg.PrimaryRoot()
	}
	if strings.TrimSpace(fallbackRaw) == "" {
		fallbackRaw = m.defaultCWD
	}

	var (
		fallbackChecked  bool
		fallbackResolved string
		fallbackReason   string
		fallbackOK       bool
	)
	resolveFallback := func() (string, error) {
		if !fallbackChecked {
			fallbackChecked = true
			fallbackResolved, fallbackReason, fallbackOK = validateRestoredDirectory(pg, fallbackRaw)
		}
		if !fallbackOK {
			return "", fmt.Errorf("host: fallback working directory is no longer valid (%s)", fallbackReason)
		}
		return fallbackResolved, nil
	}

	var notices []string
	origCWD := spec.CWD
	origInitial := spec.InitialCWD

	if strings.TrimSpace(spec.CWD) == "" {
		fb, fbErr := resolveFallback()
		if fbErr != nil {
			return mutated, "", fbErr
		}
		if spec.CWD != fb {
			spec.CWD = fb
			mutated = true
		}
	} else {
		resolved, reason, ok := validateRestoredDirectory(pg, spec.CWD)
		if !ok {
			fb, fbErr := resolveFallback()
			if fbErr != nil {
				return mutated, "", fbErr
			}
			spec.CWD = fb
			mutated = true
			notices = append(notices, fmt.Sprintf("Archived working directory is no longer valid (%s); fell back to the current primary workspace.", reason))
		} else if resolved != spec.CWD {
			spec.CWD = resolved
			mutated = true
		}
	}

	if strings.TrimSpace(spec.InitialCWD) == "" {
		fb, fbErr := resolveFallback()
		if fbErr != nil {
			return mutated, "", fbErr
		}
		if spec.InitialCWD != fb {
			spec.InitialCWD = fb
			mutated = true
		}
	} else if origInitial == origCWD {
		if spec.InitialCWD != spec.CWD {
			spec.InitialCWD = spec.CWD
			mutated = true
		}
	} else {
		resolved, reason, ok := validateRestoredDirectory(pg, spec.InitialCWD)
		if !ok {
			fb, fbErr := resolveFallback()
			if fbErr != nil {
				return mutated, "", fbErr
			}
			spec.InitialCWD = fb
			mutated = true
			if len(notices) == 0 {
				notices = append(notices, fmt.Sprintf("Archived initial working directory is no longer valid (%s); fell back to the current primary workspace.", reason))
			}
		} else if resolved != spec.InitialCWD {
			spec.InitialCWD = resolved
			mutated = true
		}
	}

	return mutated, strings.Join(notices, " "), nil
}

func (m *Manager) makeExternalCWDValidator() (validate func(string) (string, bool), result func() (called bool, notice string, err error)) {
	if m.restorePolicy == nil || m.restorePolicy.PathGuard == nil {
		return nil, func() (bool, string, error) { return false, "", nil }
	}
	pg := m.restorePolicy.PathGuard
	fallbackRaw := m.restorePolicy.FallbackCWD
	if strings.TrimSpace(fallbackRaw) == "" {
		fallbackRaw = pg.PrimaryRoot()
	}
	if strings.TrimSpace(fallbackRaw) == "" {
		fallbackRaw = m.defaultCWD
	}

	var (
		mu     sync.Mutex
		called bool
		notice string
		retErr error
	)
	validate = func(extDir string) (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		called = true
		if resolved, reason, ok := validateRestoredDirectory(pg, extDir); ok {
			notice = ""
			retErr = nil
			return resolved, true
		} else {
			fb, fbReason, fbOK := validateRestoredDirectory(pg, fallbackRaw)
			if !fbOK {
				notice = ""
				retErr = fmt.Errorf("host: fallback working directory is no longer valid (%s)", fbReason)
				return "", false
			}
			notice = fmt.Sprintf("Archived working directory is no longer valid (%s); fell back to the current primary workspace.", reason)
			retErr = nil
			return fb, true
		}
	}
	result = func() (bool, string, error) {
		mu.Lock()
		defer mu.Unlock()
		return called, notice, retErr
	}
	return validate, result
}

func (m *Manager) attachFreshVM(
	ctx context.Context,
	s *logicalSession,
	spec VMSpec,
	victim *archiveWork,
	isCreated bool,
	isWoke bool,
	prevArchive *ArchiveRecord,
) (*logicalSession, SessionSnapshot, bool, bool, *ArchiveRecord, *ReconcileReport, string, error) {
	completed := false
	var createdVM *managedVM

	defer func() {
		if completed {
			return
		}
		defer m.withLock(func() {
			m.releaseHotSlotLocked(s)
			s.postTurn = postTurnNone
			s.endBusyLocked()
			if isCreated && s.state == "" && m.sessions[s.key] == s {
				delete(m.sessions, s.key)
			}
			s.finishOpLocked()
		})
		if createdVM != nil {
			_, _ = m.discardUnpublished(createdVM)
		}
	}()

	// Complete LRU victim archival (and close its physical VM) BEFORE creating the replacement VM
	// so live physical VMs never exceed MaxHotVMs.
	if err := m.evictForReplacement(ctx, victim); err != nil {
		return nil, SessionSnapshot{}, false, false, nil, nil, "", err
	}

	var (
		specMutated   bool
		restoreNotice string
		extResult     = func() (bool, string, error) { return false, "", nil }
		reconcilePtr  *ReconcileReport
	)
	if isWoke && m.restorePolicy != nil {
		var sanitizeErr error
		specMutated, restoreNotice, sanitizeErr = m.sanitizeWakeSpec(&spec)
		if sanitizeErr != nil {
			return nil, SessionSnapshot{}, false, false, nil, nil, "", fmt.Errorf("host: restore working directory for session %q: %w", s.key, sanitizeErr)
		}
	}

	if isWoke {
		var resumeMeta ResumeMetadata
		m.withLock(func() {
			resumeMeta = cloneResumeMetadata(s.lastResumeMeta)
		})
		var archCopy ArchiveRecord
		if prevArchive != nil {
			archCopy = *cloneArchiveRecord(prevArchive)
		}
		reconcileInput := PersistedSession{
			Key:                s.key,
			CWD:                spec.CWD,
			Archive:            archCopy,
			TouchedFiles:       resumeMeta.TouchedFiles,
			HadRunningBGProcs:  resumeMeta.HadRunningBGProcs,
			HadUnknownReceipts: resumeMeta.HadUnknownReceipts,
		}
		var pg *pathguard.PathGuard
		var scrubber *secrets.SecretScrubber
		if m.restorePolicy != nil {
			pg = m.restorePolicy.PathGuard
			scrubber = m.restorePolicy.Redactor
		}
		rep := ReconcileArchiveWithRedactor(&reconcileInput, pg, scrubber)
		if !rep.IsEmpty() {
			reconcilePtr = &rep
			restoreNotice = appendNotice(restoreNotice, rep.Notice())
		}
		var extValidate func(string) (string, bool)
		extValidate, extResult = m.makeExternalCWDValidator()
		spec.validateExternalCWD = extValidate
	}

	var createErr error
	createdVM, createErr = m.createManagedVM(ctx, spec)
	if createErr != nil {
		return nil, SessionSnapshot{}, false, false, nil, nil, "", fmt.Errorf("host: create VM for session %q: %w", s.key, createErr)
	}
	if extCalled, extNotice, extErr := extResult(); extErr != nil {
		return nil, SessionSnapshot{}, false, false, nil, nil, "", fmt.Errorf("host: restore working directory for session %q: %w", s.key, extErr)
	} else if extCalled {
		if reconcilePtr != nil {
			restoreNotice = appendNotice(extNotice, reconcilePtr.Notice())
		} else {
			restoreNotice = extNotice
		}
	}
	now := m.now()

	var (
		snap   SessionSnapshot
		retErr error
	)
	m.withLock(func() {
		if m.closed || s.closing || s.state == StateClosed {
			if m.closed {
				retErr = ErrHostClosed
			} else {
				retErr = ErrSessionClosed
			}
			return
		}

		if specMutated {
			s.initialCWD = strings.Clone(spec.InitialCWD)
			s.cwd = strings.Clone(spec.CWD)
			if m.restorePolicy != nil && m.restorePolicy.DiscardEnv {
				s.env = nil
				s.unsetEnv = nil
			}
		}
		if isWoke {
			s.lastReconcile = reconcilePtr
		}
		s.publishVMLocked(createdVM)
		s.lastActiveAt = now
		s.lastActiveSeq = m.nextSeqLocked()
		if !s.busy || (isWoke && m.observer != nil) {
			snap = s.snapshotLocked()
		}
		// Keep s.opKind active until OnWoken completes so per-session observer events stay strictly ordered.
		if !isWoke || m.observer == nil {
			s.finishOpLocked()
		}
	})

	if retErr != nil {
		return nil, SessionSnapshot{}, false, false, nil, nil, "", retErr
	}

	if isWoke && m.observer != nil {
		defer func() {
			m.withLock(func() {
				s.finishOpLocked()
			})
		}()
		completed = true
		m.observer.OnWoken(snap, cloneArchiveRecord(prevArchive))
		return s, snap, isCreated, isWoke, prevArchive, reconcilePtr, restoreNotice, nil
	}

	completed = true
	return s, snap, isCreated, isWoke, prevArchive, reconcilePtr, restoreNotice, nil
}

// MarkUnknownReceipt records that key's currently active VM generation had an
// interrupted or timed-out mutating host action whose final outcome is unknown,
// ensuring subsequent archiving persists HadUnknownReceipts for safe resume.
func (m *Manager) MarkUnknownReceipt(key SessionKey) {
	if m == nil {
		return
	}
	norm := key.Normalize()
	m.withLock(func() {
		if m.closed {
			return
		}
		s := m.sessions[norm]
		if s == nil {
			return
		}
		if s.window != nil {
			s.window.markUnknownReceipt()
		}
		if s.vm != nil {
			markVMUnknownReceipt(s.vm.raw)
		}
	})
}

// ensureHotSlotForLocked guarantees a hot slot for target under m.mu.
//   - If a free slot exists, claims it immediately.
//   - If full, reserves an idle LRU victim. Its slot transfers to target after close.
//   - If full with no idle victim, but some slot is held by a non-busy transition
//     (e.g. opArchiving/opClosing/opCreatingVM/opResetting), returns waitCh so the caller
//     waits for that transition to settle instead of spuriously returning ErrPoolBusy.
//   - When all slots are occupied or reserved by foreground turns, return
//     *PoolBusyError wrapping ErrPoolBusy.
func (m *Manager) ensureHotSlotForLocked(target *logicalSession, now time.Time) (victim *archiveWork, waitCh chan struct{}, err error) {
	if target.hasHotSlot {
		return nil, nil, nil
	}
	if m.maxHotVMs == 0 || m.hotSlots < m.maxHotVMs {
		m.claimHotSlotLocked(target)
		return nil, nil, nil
	}

	var (
		lruVictim     *logicalSession
		transitioning *logicalSession
		busyCount     int
	)
	for _, cand := range m.sessions {
		if cand == target {
			continue
		}
		// A foreground replacement already owns admission, but the victim
		// keeps its physical slot until Close returns. A callback acquiring
		// another key must not wait for its own eviction to finish.
		if cand.hasHotSlot && (cand.busy || (cand.slotTarget != nil && cand.slotTarget.busy)) {
			busyCount++
			continue
		}
		if cand.isEvictableIdleLocked() {
			if lruVictim == nil || isOlderLRU(cand, lruVictim) {
				lruVictim = cand
			}
			continue
		}
		if cand.hasHotSlot && cand.opDone != nil && transitioning == nil {
			transitioning = cand
		}
	}

	if lruVictim != nil {
		work := m.beginArchiveLocked(lruVictim, ArchiveReasonLRUEviction, now)
		lruVictim.slotTarget = target
		return &work, nil, nil
	}

	if transitioning != nil {
		return nil, transitioning.opDone, nil
	}

	m.totalPoolBusyErrors++
	return nil, nil, &PoolBusyError{
		MaxHotVMs: m.maxHotVMs,
		HotVMs:    m.hotSlots,
		BusyVMs:   busyCount,
	}
}

func isOlderLRU(a, b *logicalSession) bool {
	if !a.lastActiveAt.Equal(b.lastActiveAt) {
		return a.lastActiveAt.Before(b.lastActiveAt)
	}
	return a.lastActiveSeq < b.lastActiveSeq
}

func (m *Manager) schedulePostTurnAction(key SessionKey, action postTurnAction) (scheduled bool, res SessionActionResult, err error) {
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return false, SessionActionResult{}, err
	}
	actionName := "reset"
	if action == postTurnClose {
		actionName = "close"
	}
	m.withLock(func() {
		if m.closed {
			err = ErrHostClosed
			return
		}
		s, ok := m.sessions[key]
		if !ok || !s.isInitializedLocked() || s.state == StateClosed || s.closing {
			err = ErrSessionNotFound
			return
		}
		if !s.busy || s.opKind != opNone {
			return
		}
		// Close takes precedence if both reset and close are requested during the same turn.
		if action == postTurnClose || s.postTurn != postTurnClose {
			s.postTurn = action
		}
		scheduled = true
		res = SessionActionResult{
			Action:       actionName,
			Scheduled:    true,
			SessionID:    s.id,
			State:        s.state,
			VMGeneration: s.vmGen,
		}
	})
	return scheduled, res, err
}

// completeReset is shared by Reset and an in-turn session.reset(). The old
// generation owns its slot and stays visible until it has stopped. Only then
// may the replacement factory bind a new window.
func (m *Manager) completeReset(ctx context.Context, s *logicalSession, oldVM *managedVM, victim *archiveWork, scheduled, fromArchived bool) (snap SessionSnapshot, err error) {
	var newVM *managedVM
	published := false
	defer func() {
		if published {
			return
		}
		// A custom replacement Close may panic during rollback. Always
		// finish the operation, even while that panic is unwinding.
		defer m.withLock(func() {
			if s.vm == nil {
				m.releaseHotSlotLocked(s)
			}
			s.finishOpLocked()
			if s.vm != nil {
				snap = s.snapshotLocked()
			}
		})
		if newVM != nil {
			if _, closeErr := m.discardUnpublished(newVM); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()

	if err := m.evictForReplacement(ctx, victim); err != nil {
		return SessionSnapshot{}, err
	}
	released, oldCloseErr := m.closeForRelease(oldVM)
	if !released {
		// The rollback publishes any timer changes before taking the snapshot.
		return SessionSnapshot{}, oldCloseErr
	}

	var spec VMSpec
	m.withLock(func() {
		s.vm = nil
		s.state = StateArchived
		if m.closed {
			err = ErrHostClosed
			return
		}
		spec = m.vmSpecLocked(s)
	})
	if err != nil {
		return SessionSnapshot{}, errors.Join(oldCloseErr, err)
	}

	action := "reset"
	if scheduled {
		action = "scheduled reset"
	}

	var (
		specMutated bool
		resetNotice string
		extResult   = func() (bool, string, error) { return false, "", nil }
	)
	if fromArchived && m.restorePolicy != nil {
		var sanitizeErr error
		specMutated, resetNotice, sanitizeErr = m.sanitizeWakeSpec(&spec)
		if sanitizeErr != nil {
			return SessionSnapshot{}, errors.Join(oldCloseErr, fmt.Errorf("host: %s working directory for session %q: %w", action, s.key, sanitizeErr))
		}
		var extValidate func(string) (string, bool)
		extValidate, extResult = m.makeExternalCWDValidator()
		spec.validateExternalCWD = extValidate
	}

	newVM, err = m.createManagedVM(ctx, spec)
	if err != nil {
		return SessionSnapshot{}, errors.Join(oldCloseErr, fmt.Errorf("host: %s VM for session %q: %w", action, s.key, err))
	}
	if extCalled, extNotice, extErr := extResult(); extErr != nil {
		return SessionSnapshot{}, errors.Join(oldCloseErr, fmt.Errorf("host: %s working directory for session %q: %w", action, s.key, extErr))
	} else if extCalled {
		resetNotice = extNotice
	}

	// Sample the injected clock before deleting a recoverable archive or
	// publishing the replacement. No external code runs during publication.
	now := m.now()
	if m.store != nil {
		delCtx, cancelDel := m.deriveRunContext(ctx)
		defer cancelDel()
		if err := m.store.Delete(delCtx, s.key); err != nil {
			return SessionSnapshot{}, errors.Join(oldCloseErr, fmt.Errorf("host: delete stale archive on %s %q: %w", action, s.key, err))
		}
	}

	m.withLock(func() {
		if m.closed {
			err = ErrHostClosed
			return
		}
		if s.closing || s.state == StateClosed {
			err = ErrSessionClosed
			return
		}
		if specMutated {
			s.initialCWD = strings.Clone(spec.InitialCWD)
			s.cwd = strings.Clone(spec.CWD)
			if m.restorePolicy != nil && m.restorePolicy.DiscardEnv {
				s.env = nil
				s.unsetEnv = nil
			}
		}
		s.publishVMLocked(newVM)
		s.lastArchive = nil
		s.lastResumeMeta = ResumeMetadata{}
		s.lastReconcile = nil
		s.pendingPersist = nil
		s.twoBeatPending = false
		s.twoBeatPrevArchive = nil
		s.pendingNotice = resetNotice
		s.twoBeatReconcile = nil
		s.lastActiveAt = now
		s.lastActiveSeq = m.nextSeqLocked()
		s.finishOpLocked()
		published = true
		snap = s.snapshotLocked()
		snap.Notice = resetNotice
	})
	if err != nil {
		return SessionSnapshot{}, errors.Join(oldCloseErr, err)
	}
	return snap, oldCloseErr
}

func (m *Manager) restoreSessionArchive(ctx context.Context, key SessionKey, names []string) (RestoreReport, error) {
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return RestoreReport{}, err
	}
	if !m.beginInFlight() {
		return RestoreReport{}, ErrHostClosed
	}
	defer m.inFlightWG.Done()

	var (
		archiveRec *ArchiveRecord
		vm         *managedVM
		retErr     error
	)
	m.withLock(func() {
		if m.closed {
			retErr = ErrHostClosed
			return
		}
		s, ok := m.sessions[key]
		if !ok || !s.isInitializedLocked() || s.state == StateClosed || s.closing {
			retErr = ErrSessionNotFound
			return
		}
		if s.opKind == opArchiving || s.opKind == opResetting {
			retErr = ErrSessionBusy
			return
		}
		// Published records are immutable. buildRestorePlan makes private
		// copies of just the selected values before calling an external VM.
		archiveRec = s.lastArchive
		vm = s.vm
	})
	if retErr != nil {
		return RestoreReport{}, retErr
	}

	// Fall back to ArchiveStore if the in-memory session has no cached LastArchive.
	if archiveRec == nil && m.store != nil {
		loadCtx, cancelLoad := m.deriveRunContext(ctx)
		persisted, err := m.store.Load(loadCtx, key)
		cancelLoad()
		if err != nil {
			return RestoreReport{}, fmt.Errorf("host: load archive for restore %q: %w", key, err)
		}
		if persisted != nil {
			loadedKey := persisted.Key.Normalize()
			if loadedKey == key && (m.restorePolicy == nil || m.restorePolicy.ExpectedNamespace == "" || loadedKey.Namespace == m.restorePolicy.ExpectedNamespace) {
				archiveRec = cloneArchiveRecord(&persisted.Archive)
			}
		}
	}

	toRestore, skipped := buildRestorePlan(archiveRec, names)
	if len(toRestore) == 0 {
		return RestoreReport{
			Restored: []string{},
			Skipped:  skipped,
		}, nil
	}

	var (
		restoredNames []string
		decodeTargets []string
	)
	if vm != nil {
		if restorer, ok := findSlotRestorer(vm.raw); ok {
			var isConstByName map[string]bool
			if archiveRec != nil && len(archiveRec.Bindings) > 0 {
				for _, b := range archiveRec.Bindings {
					if b.IsConst {
						if isConstByName == nil {
							isConstByName = make(map[string]bool)
						}
						isConstByName[b.Name] = true
					}
				}
			}
			vmCtx, cancelVM := m.deriveRunContext(ctx)
			restoreCtx := withRestoreConstMap(vmCtx, isConstByName)
			if m.restorePolicy != nil && len(m.restorePolicy.ProtectedGlobals) > 0 {
				restoreCtx = WithRestoreProtectedGlobals(restoreCtx, m.restorePolicy.ProtectedGlobals)
			}
			vmReport, err := restorer.RestoreSlots(restoreCtx, toRestore)
			cancelVM()
			if err != nil {
				return RestoreReport{}, fmt.Errorf("host: restore slots into VM for %q: %w", key, err)
			}
			restoredNames = append(restoredNames, vmReport.Restored...)
			decodeTargets = append(decodeTargets, vmReport.Restored...)
			skipped = append(skipped, vmReport.Skipped...)
		} else {
			for name := range toRestore {
				decodeTargets = append(decodeTargets, name)
				skipped = append(skipped, SkippedBinding{
					Name:   name,
					Reason: "no SlotRestorer attached; snapshot value returned in values only",
				})
			}
		}
	} else {
		for name := range toRestore {
			decodeTargets = append(decodeTargets, name)
			skipped = append(skipped, SkippedBinding{
				Name:   name,
				Reason: "no live VM attached; snapshot value returned in values only",
			})
		}
	}

	slices.Sort(restoredNames)
	slices.Sort(decodeTargets)

	values := make(map[string]any, len(decodeTargets))
	restoredSet := make(map[string]bool, len(restoredNames))
	for _, name := range restoredNames {
		restoredSet[name] = true
	}
	finalRestored := make([]string, 0, len(restoredNames))
	for _, name := range decodeTargets {
		raw, ok := toRestore[name]
		if !ok {
			continue
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			if restoredSet[name] {
				skipped = append(skipped, SkippedBinding{Name: name, Reason: fmt.Sprintf("decode snapshot JSON: %v", err)})
			}
			continue
		}
		values[name] = decoded
		if restoredSet[name] {
			finalRestored = append(finalRestored, name)
		}
	}
	if len(values) == 0 {
		values = nil
	}
	slices.SortFunc(skipped, func(a, b SkippedBinding) int {
		return cmp.Compare(a.Name, b.Name)
	})

	return RestoreReport{
		Restored: finalRestored,
		Skipped:  skipped,
		Values:   values,
	}, nil
}
