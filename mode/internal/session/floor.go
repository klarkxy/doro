package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DefaultMaxFloorDepth is the default maximum floor stack nesting depth
// (root frame + nested BorrowFloor frames).
const DefaultMaxFloorDepth = 16

var (
	// ErrAskCycle indicates a cyclic floor borrow (e.g. direct self-ask A -> A,
	// or indirect cycle A -> B -> A when AllowReentry is false).
	ErrAskCycle = errors.New("doro: cyclic ask detected")

	// ErrMaxFloorDepth indicates the floor stack exceeded its configured nesting depth cap.
	ErrMaxFloorDepth = errors.New("doro: maximum floor stack depth exceeded")
)

// BorrowOptions configures a nested BorrowFloor call (the runtime primitive underlying ask).
type BorrowOptions struct {
	// TargetActor identifies the participant receiving the floor (e.g. "doro", "user", "ds").
	// Must be non-empty.
	TargetActor string

	// AllowReentry permits TargetActor to appear more than once in the floor stack
	// (e.g. user -> doro -> user.ask in interactive TUI/ACP), while still forbidding
	// direct self-ask (top.Actor == TargetActor) and bounding total depth by MaxFloorDepth.
	// Defaults to false: any repeat actor already on the stack returns ErrAskCycle.
	AllowReentry bool
}

// FloorFrameInfo is a read-only snapshot of a floor stack entry.
type FloorFrameInfo struct {
	Actor         string `json:"actor,omitempty"`
	Depth         int    `json:"depth"`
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

	// TurnEventEnd fires when a started turn finishes (completed, error, or interrupted).
	TurnEventEnd TurnEventKind = "turn_end"
)

// TurnEvent records turn attribution metadata (actor, monotonic TurnSeq, floor depth,
// and final status) for frontends such as TUI/ACP to render nesting and speaker markers.
type TurnEvent struct {
	Kind          TurnEventKind `json:"kind"`
	SessionID     string        `json:"session_id"`
	TurnSeq       int64         `json:"turn_seq"`
	Actor         string        `json:"actor,omitempty"`
	FloorDepth    int           `json:"floor_depth"`
	Code          string        `json:"code,omitempty"`
	Status        Status        `json:"status,omitempty"`
	StatePartial  bool          `json:"state_partial,omitempty"`
	SessionClosed bool          `json:"session_closed,omitempty"`
}

type floorFrame struct {
	id            uint64
	actor         string
	depth         int
	borrowed      bool
	allowReentry  bool
	activeTurn    bool
	activeTurnSeq int64
	turnCancel    context.CancelFunc
	borrowCancel  context.CancelFunc
	poppedCh      chan struct{}
}

// FloorTop returns a snapshot of the top entry on the floor stack, or false when idle.
func (s *Session) FloorTop() (FloorFrameInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.floor) == 0 {
		return FloorFrameInfo{}, false
	}
	top := s.floor[len(s.floor)-1]
	return FloorFrameInfo{
		Actor:         top.actor,
		Depth:         top.depth,
		Borrowed:      top.borrowed,
		ActiveTurn:    top.activeTurn,
		ActiveTurnSeq: top.activeTurnSeq,
	}, true
}

// FloorDepth returns the current number of frames on the floor stack (0 when idle).
func (s *Session) FloorDepth() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.floor)
}

// BorrowFloor lends the session floor from the currently executing top turn to opts.TargetActor
// for the duration of fn. While fn executes, only opts.TargetActor may Submit nested turns
// into this Session; submissions from any other actor (or concurrent submissions while a turn
// is already running on the top frame) return ErrBusy.
//
// Cycle & depth rules:
//   - Empty TargetActor -> ErrInvalidInput
//   - Direct self-ask (top.Actor == TargetActor) -> ErrAskCycle
//   - Indirect cycle (TargetActor already in stack && !AllowReentry) -> ErrAskCycle
//   - Stack depth >= MaxFloorDepth -> ErrMaxFloorDepth
//   - Stack always unwinds strictly LIFO on return, soft interrupt, or session close.
func (s *Session) BorrowFloor(ctx context.Context, opts BorrowOptions, fn func(ctx context.Context) (any, error)) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return nil, fmt.Errorf("%w: BorrowFloor callback must not be nil", ErrInvalidInput)
	}
	target := strings.TrimSpace(opts.TargetActor)
	if target == "" {
		return nil, fmt.Errorf("%w: BorrowFloor TargetActor must not be empty", ErrInvalidInput)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	if len(s.floor) == 0 {
		s.mu.Unlock()
		return nil, &Error{
			Status:  StatusBusy,
			Message: "cannot borrow floor when no turn is active",
		}
	}
	top := s.floor[len(s.floor)-1]
	if !top.activeTurn {
		s.mu.Unlock()
		return nil, &Error{
			Status:  StatusBusy,
			Message: "cannot borrow floor from an idle floor frame",
		}
	}

	// 1. Direct self-ask (A -> A) is always forbidden.
	if top.actor == target {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: actor %q cannot ask itself", ErrAskCycle, target)
	}
	// 2. Indirect cycle (A -> ... -> A) is forbidden unless AllowReentry is true.
	if !opts.AllowReentry {
		for _, f := range s.floor {
			if f.actor == target {
				s.mu.Unlock()
				return nil, fmt.Errorf("%w: actor %q is already active on floor stack", ErrAskCycle, target)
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

	childCtx, borrowCancel := context.WithCancel(ctx)
	s.nextFloorID++
	frame := &floorFrame{
		id:           s.nextFloorID,
		actor:        target,
		depth:        len(s.floor),
		borrowed:     true,
		allowReentry: opts.AllowReentry,
		borrowCancel: borrowCancel,
		poppedCh:     make(chan struct{}),
	}
	s.floor = append(s.floor, frame)
	s.mu.Unlock()

	defer func() {
		borrowCancel()
		s.popFloorFrame(frame)
	}()

	return fn(childCtx)
}

// InterruptTop soft-interrupts ONLY the top frame on the floor stack:
//   - If a turn is actively running on the top frame, cancels that turn's context.
//     Outer frames stay suspended; if the enclosing BorrowFloor returns the resulting
//     error, the outer JS `await ask(...)` receives a catchable Promise rejection.
//   - Otherwise, if the top frame is an idle borrowed frame waiting on the participant,
//     cancels that borrowed frame's context so the enclosing ask() unwinds cleanly.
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

// waitAndCancelChildrenAbove ensures any borrowed child frames strictly above frame
// are canceled and popped before frame itself exits (preserving strict LIFO stack
// discipline even when an outer turn returns early or forgets to await ask()).
func (s *Session) waitAndCancelChildrenAbove(frame *floorFrame) {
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
		grace := s.interruptGrace
		cancels := make([]context.CancelFunc, 0, (len(s.floor)-1-idx)*2)
		for i := len(s.floor) - 1; i > idx; i-- {
			f := s.floor[i]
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
		if !closed {
			<-poppedCh
			continue
		}
		if grace <= 0 {
			grace = DefaultInterruptGrace
		}
		timer := time.NewTimer(grace)
		select {
		case <-poppedCh:
			timer.Stop()
		case <-timer.C:
			return
		}
	}
}

func (s *Session) popFloorFrame(frame *floorFrame) {
	s.waitAndCancelChildrenAbove(frame)

	s.mu.Lock()
	idx := s.indexOfFrameLocked(frame)
	if idx >= 0 {
		s.floor = append(s.floor[:idx], s.floor[idx+1:]...)
	}
	if frame.poppedCh != nil {
		select {
		case <-frame.poppedCh:
		default:
			close(frame.poppedCh)
		}
	}
	s.mu.Unlock()
}

func (s *Session) indexOfFrameLocked(frame *floorFrame) int {
	for i := len(s.floor) - 1; i >= 0; i-- {
		if s.floor[i] == frame {
			return i
		}
	}
	return -1
}
