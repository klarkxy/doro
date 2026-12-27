package moengine

import (
	"slices"
	"sync"
)

// SourceWarning reports one partial host call. Truncated means that more
// results are known to exist. Otherwise coverage could not be verified.
// Use short, non-sensitive descriptions, never paths or source content.
type SourceWarning struct {
	Source     string `json:"source"`
	Reason     string `json:"reason"`
	Truncated  bool   `json:"truncated"`
	NextOffset int    `json:"next_offset,omitempty"`
	Hint       string `json:"hint"`
}

const (
	MaxSourceNameBytes   = 64
	MaxSourceReasonBytes = 64
	MaxSourceHintBytes   = 512
	maxSourceWarnings    = 8
)

// Return false only for work that outlived its foreground response.
// An interrupted scope must never produce a late receipt.
func (s *evalScope) recordSourceWarning(w SourceWarning) bool {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	if s.aborted.Load() {
		return true
	}
	if s.outcomeSent.Load() {
		return false
	}
	if slices.Contains(s.sourceWarnings, w) {
		return true
	}
	if len(s.sourceWarnings) < maxSourceWarnings {
		s.sourceWarnings = append(s.sourceWarnings, w)
	} else {
		s.sourceWarningsDropped++
	}
	return true
}

// An interrupt or Close can return while a synchronous handler is still on
// the event loop. Seal under the writer's lock before transferring ownership.
func (s *evalScope) takeSourceWarnings(result *ExecResult) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	s.outcomeSent.Store(true)
	result.SourceWarnings, s.sourceWarnings = s.sourceWarnings, nil
	result.SourceWarningsDropped = s.sourceWarningsDropped
}

// BackgroundSourceWarning identifies the original public turn of a late
// delivery. The submission collecting this receipt may be unrelated.
type BackgroundSourceWarning struct {
	TurnSeq int64 `json:"turn_seq"`
	SourceWarning
}

type backgroundWarningBuffer struct {
	mu      sync.Mutex
	entries []BackgroundSourceWarning
	dropped int
}

func (r *Runtime) routeSourceWarning(scope *evalScope, warning SourceWarning) {
	if (scope != nil && scope.recordSourceWarning(warning)) || r.closed.Load() {
		return
	}
	// Timers and Promise reactions can initiate calls after unregisterScope.
	// Both sync delivery and async withAsyncScope retain the initiating ID.
	seq := r.loop.CurrentExecScope()
	if seq <= 0 || seq > MaxSafeInteger {
		return
	}
	entry := BackgroundSourceWarning{TurnSeq: seq, SourceWarning: warning}
	b := &r.backgroundWarnings
	b.mu.Lock()
	defer b.mu.Unlock()
	if slices.Contains(b.entries, entry) {
		return
	}
	if len(b.entries) < maxSourceWarnings {
		b.entries = append(b.entries, entry)
	} else {
		b.dropped++
	}
}

// DrainBackgroundSourceWarnings hands off a bounded snapshot, including
// deliveries that occurred while the caller was awaiting a saved Promise.
func (r *Runtime) DrainBackgroundSourceWarnings() ([]BackgroundSourceWarning, int) {
	b := &r.backgroundWarnings
	b.mu.Lock()
	defer b.mu.Unlock()
	entries, dropped := b.entries, b.dropped
	b.entries, b.dropped = nil, 0
	return entries, dropped
}
