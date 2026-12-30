package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/doro/mode/internal/engine"
)

// DefaultMaxFloorDepth is the default maximum floor stack nesting depth
// (root frame + nested BorrowFloor frames).
const DefaultMaxFloorDepth = 16

var (
	// ErrAskCycle indicates a cyclic floor borrow (e.g. direct self-ask A -> A,
	// or indirect cycle A -> B -> A when TargetActor is not in Options.ReentrantActors).
	ErrAskCycle = errors.New("doro: cyclic ask detected")

	// ErrMaxFloorDepth indicates the floor stack exceeded its configured nesting depth cap.
	ErrMaxFloorDepth = errors.New("doro: maximum floor stack depth exceeded")
)

// BorrowOptions configures a nested BorrowFloor call (the runtime primitive underlying ask).
//
// Re-entry policy is configured once at the Session level via Options.ReentrantActors
// (e.g. []string{"user"} so interactive `user -> doro -> user` works while
// `user -> doro -> user -> doro` and `doro -> ds -> doro` remain rejected with ErrAskCycle).
type BorrowOptions struct {
	// TargetActor identifies the participant receiving the floor (e.g. "doro", "user", "ds").
	// Leading and trailing whitespace is trimmed; must be non-empty.
	TargetActor string
}

// FloorFrameInfo is a read-only snapshot of a floor stack entry.
type FloorFrameInfo struct {
	FrameID       uint64 `json:"frame_id,omitempty"`
	ParentFrameID uint64 `json:"parent_frame_id,omitempty"`
	ParentTurnSeq int64  `json:"parent_turn_seq,omitempty"`
	ParentActor   string `json:"parent_actor,omitempty"`
	Actor         string `json:"actor,omitempty"`
	Depth         int    `json:"depth"` // 0-based index on the floor stack
	Borrowed      bool   `json:"borrowed"`
	ActiveTurn    bool   `json:"active_turn"`
	ActiveTurnSeq int64  `json:"active_turn_seq,omitempty"`
}

// TurnEventKind classifies lifecycle events emitted via Options.OnTurnEvent.
type TurnEventKind string

const (
	// TurnEventStart fires once a submitted turn passes syntax/input validation and
	// receives its globally monotonic TurnSeq, immediately before JS execution begins.
	TurnEventStart TurnEventKind = "turn_start"

	// TurnEventEnd fires when a started turn finishes (completed, error, or interrupted),
	// strictly before the floor slot is released for the next turn.
	TurnEventEnd TurnEventKind = "turn_end"
)

// TurnEvent records session-internal turn attribution metadata (actor, monotonic TurnSeq,
// 0-based floor depth, parent floor linkage, and final status). Higher-level adapters
// (such as internal/agent or TUI/ACP frontends) map TurnEvent onto their own unified event stream.
type TurnEvent struct {
	Kind          TurnEventKind `json:"kind"`
	SessionID     string        `json:"session_id"`
	TurnSeq       int64         `json:"turn_seq"`
	Actor         string        `json:"actor,omitempty"`
	FloorDepth    int           `json:"floor_depth"`
	FrameID       uint64        `json:"frame_id,omitempty"`
	ParentFrameID uint64        `json:"parent_frame_id,omitempty"`
	ParentTurnSeq int64         `json:"parent_turn_seq,omitempty"`
	ParentActor   string        `json:"parent_actor,omitempty"`
	Code          string        `json:"code,omitempty"`
	Status        Status        `json:"status,omitempty"`
	StatePartial  bool          `json:"state_partial,omitempty"`
	SessionClosed bool          `json:"session_closed,omitempty"`
}

type floorTokenKey struct{}

type floorToken struct {
	sessionID string
	frameID   uint64
	turnID    uint64 // non-zero for an active turn executing on frameID
}

func withFloorToken(ctx context.Context, tok floorToken) context.Context {
	return context.WithValue(ctx, floorTokenKey{}, tok)
}

func floorTokenFromContext(ctx context.Context) (floorToken, bool) {
	if ctx == nil {
		return floorToken{}, false
	}
	tok, ok := ctx.Value(floorTokenKey{}).(floorToken)
	return tok, ok
}

func normalizeActor(actor string) string {
	return strings.TrimSpace(actor)
}

type floorFrame struct {
	id            uint64
	parentFrameID uint64
	parentTurnSeq int64
	parentActor   string
	actor         string
	depth         int
	borrowed      bool
	closing       bool
	finishing     bool
	popped        bool
	activeTurn    bool
	activeTurnID  uint64
	activeTurnSeq int64
	turnCancel    context.CancelFunc
	borrowCtx     context.Context
	borrowCancel  context.CancelFunc
	poppedCh      chan struct{}
}

func (f *floorFrame) info() FloorFrameInfo {
	return FloorFrameInfo{
		FrameID:       f.id,
		ParentFrameID: f.parentFrameID,
		ParentTurnSeq: f.parentTurnSeq,
		ParentActor:   f.parentActor,
		Actor:         f.actor,
		Depth:         f.depth,
		Borrowed:      f.borrowed,
		ActiveTurn:    f.activeTurn,
		ActiveTurnSeq: f.activeTurnSeq,
	}
}

// FloorTop returns a snapshot of the top entry on the floor stack, or false when idle.
func (s *Session) FloorTop() (FloorFrameInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.floor) == 0 {
		return FloorFrameInfo{}, false
	}
	return s.floor[len(s.floor)-1].info(), true
}

// FloorStack returns a read-only bottom-to-top snapshot of the active floor stack,
// or nil when idle. Callers may inspect parent/child floor attribution without
// mutating session state.
func (s *Session) FloorStack() []FloorFrameInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.floor) == 0 {
		return nil
	}
	out := make([]FloorFrameInfo, len(s.floor))
	for i, f := range s.floor {
		out[i] = f.info()
	}
	return out
}

// FloorDepth returns the current number of frames on the floor stack (0 when idle).
func (s *Session) FloorDepth() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.floor)
}

// WaitFloorIdle blocks until the floor stack becomes completely empty (depth 0),
// the session closes, or ctx is canceled. It NEVER forcibly unlocks or mutates
// a still-busy floor frame on timeout; callers inspect ctx.Err() to keep showing
// a stopping/waiting state until the VM actually releases or is explicitly closed.
func (s *Session) WaitFloorIdle(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		s.mu.Lock()
		if len(s.floor) == 0 {
			s.mu.Unlock()
			return nil
		}
		if s.closed {
			s.mu.Unlock()
			return ErrClosed
		}
		// Wait on the bottom-most active frame; LIFO unwinding guarantees every
		// nested child frame has already popped once the root frame pops.
		waitCh := s.floor[0].poppedCh
		closedCh := s.closedCh
		s.mu.Unlock()

		if waitCh == nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
			continue
		}

		select {
		case <-waitCh:
			continue
		case <-closedCh:
			s.mu.Lock()
			idle := len(s.floor) == 0
			s.mu.Unlock()
			if idle {
				return nil
			}
			return ErrClosed
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// BorrowFloor lends the session floor from the currently executing top turn to opts.TargetActor
// for the duration of fn. While fn executes, only opts.TargetActor may Submit nested turns
// into this Session; submissions from any other actor (or concurrent submissions while a turn
// is already running on the top frame) return ErrBusy.
//
// Prerequisite: BorrowFloor MUST be invoked from an asynchronous HostFunc (off the JS event
// loop goroutine) with the HostFunc's call ctx propagated. Calling BorrowFloor synchronously
// from a Sync: true HostFunc on the event loop goroutine returns ErrInvalidInput instead of
// deadlocking. When ctx carries a turn floor token (automatically propagated by async HostFunc),
// BorrowFloor verifies that the caller belongs to the currently executing top turn, rejecting
// concurrent sibling asks (e.g. Promise.all([ask(...), ask(...)])) with ErrBusy.
//
// Cycle & depth rules:
//   - Empty TargetActor (after TrimSpace) -> ErrInvalidInput
//   - Direct self-ask (top.Actor == TargetActor) -> ErrAskCycle
//   - Indirect cycle (TargetActor already in stack && not in Options.ReentrantActors) -> ErrAskCycle
//   - Stack depth >= MaxFloorDepth -> ErrMaxFloorDepth
//   - Stack always unwinds strictly LIFO on return, soft interrupt, or session close.
func (s *Session) BorrowFloor(ctx context.Context, opts BorrowOptions, fn func(ctx context.Context) (any, error)) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return nil, fmt.Errorf("%w: BorrowFloor callback must not be nil", ErrInvalidInput)
	}
	if engine.IsSyncHostCall(ctx) || s.rt.OnLoopGoroutine() {
		return nil, fmt.Errorf("%w: BorrowFloor cannot be called from a synchronous HostFunc on the event loop; use an async HostFunc", ErrInvalidInput)
	}
	if engine.IsBackgroundHostCall(ctx) {
		return nil, &Error{
			Status:  StatusBusy,
			Message: "background host call cannot borrow session floor",
		}
	}
	target := normalizeActor(opts.TargetActor)
	if target == "" {
		return nil, fmt.Errorf("%w: BorrowFloor TargetActor must not be empty", ErrInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		status := StatusInterrupted
		if errors.Is(err, context.DeadlineExceeded) {
			status = StatusTimeout
		}
		return nil, &Error{
			Status:  status,
			Message: "cannot borrow floor with canceled context: " + err.Error(),
			Cause:   err,
		}
	}

	callerTok, hasTok := floorTokenFromContext(ctx)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	if s.maintActive {
		s.mu.Unlock()
		return nil, &Error{
			Status:  StatusBusy,
			Message: "cannot borrow floor while a maintenance operation is active",
		}
	}
	if len(s.floor) == 0 {
		s.mu.Unlock()
		return nil, &Error{
			Status:  StatusBusy,
			Message: "cannot borrow floor when no turn is active",
		}
	}
	top := s.floor[len(s.floor)-1]
	if !top.activeTurn || top.finishing || top.closing || (top.borrowCtx != nil && top.borrowCtx.Err() != nil) {
		s.mu.Unlock()
		return nil, &Error{
			Status:  StatusBusy,
			Message: "cannot borrow floor from an idle or closing floor frame",
		}
	}
	if hasTok {
		if callerTok.sessionID != s.id || callerTok.frameID != top.id || callerTok.turnID == 0 || callerTok.turnID != top.activeTurnID {
			s.mu.Unlock()
			return nil, &Error{
				Status:  StatusBusy,
				Message: "floor is already borrowed by another active turn",
			}
		}
	}

	// 1. Direct self-ask (A -> A) is always forbidden.
	if top.actor == target {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: actor %q cannot ask itself", ErrAskCycle, target)
	}
	// 2. Indirect cycle (A -> ... -> A) is forbidden unless target is in Session.ReentrantActors.
	if !s.isActorReentrantLocked(target) {
		for _, f := range s.floor {
			if f.actor == target {
				chain := s.formatFloorChainLocked(target)
				s.mu.Unlock()
				return nil, fmt.Errorf("%w: actor %q is already active on floor stack (%s)", ErrAskCycle, target, chain)
			}
		}
	}
	maxDepth := s.maxFloorDepth
	if maxDepth <= 0 {
		maxDepth = DefaultMaxFloorDepth
	}
	if len(s.floor) >= maxDepth {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: depth %d >= limit %d", ErrMaxFloorDepth, len(s.floor), maxDepth)
	}

	s.nextFloorID++
	frameID := s.nextFloorID
	rawChildCtx, borrowCancel := context.WithCancel(ctx)
	childCtx := withFloorToken(rawChildCtx, floorToken{
		sessionID: s.id,
		frameID:   frameID,
		turnID:    0,
	})
	frame := &floorFrame{
		id:            frameID,
		parentFrameID: top.id,
		parentTurnSeq: top.activeTurnSeq,
		parentActor:   top.actor,
		actor:         target,
		depth:         len(s.floor),
		borrowed:      true,
		borrowCtx:     childCtx,
		borrowCancel:  borrowCancel,
		poppedCh:      make(chan struct{}),
	}
	s.floor = append(s.floor, frame)
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		frame.closing = true
		s.mu.Unlock()
		borrowCancel()
		s.popFloorFrame(frame)
	}()

	return fn(childCtx)
}

func (s *Session) isActorReentrantLocked(actor string) bool {
	if actor == "" || len(s.reentrantActors) == 0 {
		return false
	}
	_, ok := s.reentrantActors[actor]
	return ok
}

func (s *Session) formatFloorChainLocked(nextTarget string) string {
	parts := make([]string, 0, len(s.floor)+1)
	for _, f := range s.floor {
		name := f.actor
		if name == "" {
			name = "anonymous"
		}
		parts = append(parts, name)
	}
	if nextTarget != "" {
		parts = append(parts, nextTarget)
	}
	return strings.Join(parts, " -> ")
}

// InterruptTop soft-interrupts ONLY the top frame on the floor stack:
//   - If a turn is actively running on the top frame, cancels that turn's context.
//     Outer frames stay suspended; if the enclosing BorrowFloor returns the resulting
//     error, the outer JS `await ask(...)` receives a catchable Promise rejection.
//   - Otherwise, if the top frame is an idle borrowed frame waiting on the participant,
//     marks the frame closing and cancels its borrowed context so the enclosing ask()
//     unwinds cleanly and no further Submit can be accepted on the canceled frame.
//
// Returns true if a frame was signaled, false if the session is idle.
func (s *Session) InterruptTop() bool {
	s.mu.Lock()
	if len(s.floor) == 0 {
		s.mu.Unlock()
		return false
	}
	top := s.floor[len(s.floor)-1]
	turnCancel := top.turnCancel
	borrowCancel := top.borrowCancel
	if turnCancel == nil && borrowCancel != nil {
		top.closing = true
	}
	s.mu.Unlock()

	if turnCancel != nil {
		turnCancel()
		return true
	}
	if borrowCancel != nil {
		borrowCancel()
		return true
	}
	return false
}

// InterruptAll cancels every active turn and borrowed floor frame from top to bottom
// so the entire floor stack unwinds cleanly in LIFO order while preserving the session
// (unless the event loop is stuck past InterruptGrace, in which case the session is destroyed).
// Returns true if at least one frame was signaled.
func (s *Session) InterruptAll() bool {
	s.mu.Lock()
	if len(s.floor) == 0 {
		s.mu.Unlock()
		return false
	}
	for _, f := range s.floor {
		f.closing = true
	}
	cancels := s.collectFloorCancelsLocked()
	s.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels) > 0
}

func (s *Session) collectFloorCancelsLocked() []context.CancelFunc {
	cancels := make([]context.CancelFunc, 0, len(s.floor)*2)
	for i := len(s.floor) - 1; i >= 0; i-- {
		f := s.floor[i]
		if f.turnCancel != nil {
			cancels = append(cancels, f.turnCancel)
		}
		if f.borrowCancel != nil {
			cancels = append(cancels, f.borrowCancel)
		}
	}
	return cancels
}

func (s *Session) closePoppedLocked(f *floorFrame) {
	if f == nil || f.popped || f.poppedCh == nil {
		return
	}
	f.popped = true
	close(f.poppedCh)
}

// detachFromIndexLocked atomically removes the suffix s.floor[startIdx:] while holding s.mu,
// marking every removed frame closing, closing its poppedCh idempotently, and returning any
// cancel funcs (and whether any detached frame still had an active JS turn) so the caller can
// cancel them outside s.mu. Strictly truncating a suffix preserves LIFO invariants and
// guarantees s.floor[i].depth == i.
func (s *Session) detachFromIndexLocked(startIdx int) (cancels []context.CancelFunc, hadActiveTurn bool) {
	if startIdx < 0 || startIdx >= len(s.floor) {
		return nil, false
	}
	for i := len(s.floor) - 1; i >= startIdx; i-- {
		f := s.floor[i]
		f.closing = true
		if f.activeTurn {
			hadActiveTurn = true
		}
		if f.turnCancel != nil {
			cancels = append(cancels, f.turnCancel)
		}
		if f.borrowCancel != nil {
			cancels = append(cancels, f.borrowCancel)
		}
		s.closePoppedLocked(f)
		s.floor[i] = nil
	}
	s.floor = s.floor[:startIdx]
	return cancels, hadActiveTurn
}

// waitAndCancelChildrenAbove ensures any borrowed child frames strictly above frame
// are canceled and popped before frame itself exits (preserving strict LIFO stack
// discipline even when an outer turn returns early or forgets to await ask()).
// Wait is bounded by InterruptGrace and wakes on Session.Close so an uncooperative
// BorrowFloor callback cannot hang the outer turn or Close() indefinitely; on timeout
// the remaining suffix strictly above frame is atomically detached and canceled.
func (s *Session) waitAndCancelChildrenAbove(frame *floorFrame) {
	grace := s.interruptGrace
	if grace <= 0 {
		grace = DefaultInterruptGrace
	}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	detachAbove := func() {
		var (
			cancels   []context.CancelFunc
			hadActive bool
		)
		s.mu.Lock()
		if curIdx := s.indexOfFrameLocked(frame); curIdx >= 0 && curIdx < len(s.floor)-1 {
			cancels, hadActive = s.detachFromIndexLocked(curIdx + 1)
		}
		s.mu.Unlock()
		for _, c := range cancels {
			c()
		}
		if hadActive {
			// A detached child still had an active JS turn that did not unwind within
			// InterruptGrace; escalate session closure immediately so parent Result.SessionClosed
			// stays consistent with subsequent session state.
			_ = s.closeWithWait(0)
		}
	}

	for {
		s.mu.Lock()
		idx := s.indexOfFrameLocked(frame)
		if idx < 0 || idx == len(s.floor)-1 {
			s.mu.Unlock()
			return
		}
		top := s.floor[len(s.floor)-1]
		poppedCh := top.poppedCh
		closed := s.closed
		cancels := make([]context.CancelFunc, 0, (len(s.floor)-1-idx)*2)
		for i := len(s.floor) - 1; i > idx; i-- {
			f := s.floor[i]
			f.closing = true
			if f.turnCancel != nil {
				cancels = append(cancels, f.turnCancel)
			}
			if f.borrowCancel != nil {
				cancels = append(cancels, f.borrowCancel)
			}
		}
		s.mu.Unlock()

		for _, c := range cancels {
			c()
		}
		if poppedCh == nil {
			return
		}
		if timer == nil {
			timer = time.NewTimer(grace)
		}

		if closed {
			select {
			case <-poppedCh:
				continue
			case <-timer.C:
				detachAbove()
				return
			}
		}

		select {
		case <-poppedCh:
			continue
		case <-s.closedCh:
			continue
		case <-timer.C:
			detachAbove()
			return
		}
	}
}

func (s *Session) popFloorFrame(frame *floorFrame) {
	s.waitAndCancelChildrenAbove(frame)

	s.mu.Lock()
	var cancels []context.CancelFunc
	if idx := s.indexOfFrameLocked(frame); idx >= 0 {
		cancels, _ = s.detachFromIndexLocked(idx)
	} else {
		s.closePoppedLocked(frame)
	}
	s.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

func (s *Session) indexOfFrameLocked(frame *floorFrame) int {
	for i := len(s.floor) - 1; i >= 0; i-- {
		if s.floor[i] == frame {
			return i
		}
	}
	return -1
}
