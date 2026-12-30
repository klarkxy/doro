package receipts

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/klarkxy/doro/internal/secrets"
)

type ctxKey struct{}

// Collector gathers per-turn host action receipts in a concurrency-safe,
// bounded, and secret-redacted buffer.
//
// Nil-safe: all methods on a nil *Collector are no-ops.
type Collector struct {
	mu              sync.Mutex
	maxItems        int
	maxJSONBytes    int
	maxMutatedPaths int
	redactor        *secrets.SecretScrubber
	nowFn           func() time.Time

	nextSeq   int
	finalized bool
	dropped   int
	entries   []*entry // strictly bounded to <= maxItems stored receipts

	// Bounded aggregate state for dropped (> maxItems) operations so huge bursts
	// never accumulate unbounded per-call detail structs in RAM.
	droppedActive          map[*entry]struct{}
	droppedCompleted       int
	droppedFailed          int
	droppedDenied          int
	droppedUnknown         int
	droppedHasUnknownWrite bool
	droppedMutatedSet      map[string]struct{}
	droppedMutatedPaths    []string
	droppedMutatedOverflow bool
	droppedUnknownSet      map[string]struct{}
	droppedUnknownPaths    []string
	droppedUnknownOverflow bool
}

type entry struct {
	rec       Receipt
	stored    bool // true if retained in Collector.entries
	terminal  bool // true once denied/completed/failed/unknown
	startedAt time.Time
}

// Handle references one host operation tracked by a Collector.
// All methods on a nil *Handle are no-ops.
type Handle struct {
	collector *Collector
	ent       *entry
}

// Start creates a per-turn Collector and binds it to a derived context.
// The derived context flows into foreground HostFuncs for this turn only.
func Start(ctx context.Context, opts Options) (context.Context, *Collector) {
	if ctx == nil {
		ctx = context.Background()
	}
	c := NewCollector(opts)
	return context.WithValue(ctx, ctxKey{}, c), c
}

// WithCollector binds an existing Collector to ctx.
func WithCollector(ctx context.Context, c *Collector) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if c == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, c)
}

// FromContext retrieves the active turn's Collector from ctx, or nil if absent.
func FromContext(ctx context.Context) *Collector {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(ctxKey{}).(*Collector)
	return c
}

// NewCollector constructs a standalone Collector.
func NewCollector(opts Options) *Collector {
	maxItems := opts.MaxItems
	if maxItems <= 0 {
		maxItems = DefaultMaxItems
	}
	maxJSON := opts.MaxJSONBytes
	if maxJSON <= 0 {
		maxJSON = DefaultMaxJSONBytes
	}
	maxPaths := opts.MaxMutatedPaths
	if maxPaths <= 0 {
		maxPaths = DefaultMaxMutatedPaths
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Collector{
		maxItems:        maxItems,
		maxJSONBytes:    maxJSON,
		maxMutatedPaths: maxPaths,
		redactor:        opts.Redactor,
		nowFn:           nowFn,
	}
}

func (c *Collector) now() time.Time {
	if c == nil || c.nowFn == nil {
		return time.Now().UTC()
	}
	return c.nowFn().UTC()
}

// Attempt registers a host operation entering dispatch (before approval or OS execution).
func (c *Collector) Attempt(kind Kind, mutating bool, target string) *Handle {
	if c == nil {
		return nil
	}
	now := c.now()
	safeTarget := sanitizeField(target, c.redactor, DefaultMaxFieldBytes)

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.finalized {
		// Late goroutines racing after turn finalization must not mutate the
		// frozen turn receipt history.
		return nil
	}

	c.nextSeq++
	if len(c.entries) < c.maxItems {
		e := &entry{
			rec: Receipt{
				ID:        fmt.Sprintf("rcpt_%d", c.nextSeq),
				Kind:      kind,
				Status:    StatusAttempted,
				Mutating:  mutating,
				Target:    safeTarget,
				StartedAt: now,
			},
			stored:    true,
			startedAt: now,
		}
		c.entries = append(c.entries, e)
		return &Handle{collector: c, ent: e}
	}

	// Unstored entry: track only minimal fields while in-flight, and fold into
	// aggregate counters once terminal so burst memory stays O(maxItems).
	c.dropped++
	e := &entry{
		rec: Receipt{
			Kind:     kind,
			Status:   StatusAttempted,
			Mutating: mutating,
		},
	}
	if mutating || isFileMutationKind(kind) {
		e.rec.Target = safeTarget
	}
	if c.droppedActive == nil {
		c.droppedActive = make(map[*entry]struct{})
	}
	c.droppedActive[e] = struct{}{}
	return &Handle{collector: c, ent: e}
}

// MarkDenied records that the operation was blocked before side effects occurred.
func (h *Handle) MarkDenied(category, brief string) {
	if h == nil || h.collector == nil || h.ent == nil {
		return
	}
	c := h.collector
	now := c.now()
	var cat, msg string
	if h.ent.stored {
		cat = sanitizeToken(category, 64)
		msg = sanitizeField(brief, c.redactor, DefaultMaxFieldBytes)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finalized || h.ent.terminal {
		return
	}
	h.ent.terminal = true
	if !h.ent.stored {
		delete(c.droppedActive, h.ent)
		h.ent.rec = Receipt{}
		c.droppedDenied++
		return
	}
	h.ent.rec.Status = StatusDenied
	h.ent.rec.DurationMs = nonNegMillis(now.Sub(h.ent.startedAt))
	h.ent.rec.ErrorCategory = cat
	h.ent.rec.ErrorBrief = msg
}

// MarkStarted records that the operation passed checks and began executing.
func (h *Handle) MarkStarted(cmd *CommandMeta) {
	if h == nil || h.collector == nil || h.ent == nil {
		return
	}
	c := h.collector
	var sanitizedCmd *CommandMeta
	if h.ent.stored {
		sanitizedCmd = sanitizeCommandMeta(cmd, c.redactor)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finalized || h.ent.terminal {
		return
	}
	h.ent.rec.Status = StatusStarted
	if h.ent.stored && sanitizedCmd != nil {
		h.ent.rec.Command = sanitizedCmd
	}
}

// MarkCompleted records confirmed completion of the host operation.
func (h *Handle) MarkCompleted(diff *DiffStat, cmd *CommandMeta) {
	if h == nil || h.collector == nil || h.ent == nil {
		return
	}
	c := h.collector
	now := c.now()
	var sanitizedDiff *DiffStat
	var sanitizedCmd *CommandMeta
	hasDiff := diff != nil
	if h.ent.stored {
		sanitizedDiff = sanitizeDiffStat(diff, c.redactor)
		sanitizedCmd = sanitizeCommandMeta(cmd, c.redactor)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finalized || h.ent.terminal {
		return
	}
	h.ent.terminal = true
	if !h.ent.stored {
		delete(c.droppedActive, h.ent)
		c.droppedCompleted++
		if h.ent.rec.Mutating && (hasDiff || h.ent.rec.Kind == KindSessionSave) && h.ent.rec.Target != "" {
			c.recordDroppedMutatedPathLocked(h.ent.rec.Target)
		}
		h.ent.rec = Receipt{}
		return
	}
	h.ent.rec.Status = StatusCompleted
	h.ent.rec.DurationMs = nonNegMillis(now.Sub(h.ent.startedAt))
	if sanitizedDiff != nil {
		h.ent.rec.Diff = sanitizedDiff
	}
	if sanitizedCmd != nil {
		h.ent.rec.Command = sanitizedCmd
	}
}

// MarkFailed records a confirmed operation failure.
func (h *Handle) MarkFailed(category, brief string, cmd *CommandMeta) {
	if h == nil || h.collector == nil || h.ent == nil {
		return
	}
	c := h.collector
	now := c.now()
	var cat, msg string
	var sanitizedCmd *CommandMeta
	if h.ent.stored {
		cat = sanitizeToken(category, 64)
		msg = sanitizeField(brief, c.redactor, DefaultMaxFieldBytes)
		sanitizedCmd = sanitizeCommandMeta(cmd, c.redactor)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finalized || h.ent.terminal {
		return
	}
	h.ent.terminal = true
	if !h.ent.stored {
		delete(c.droppedActive, h.ent)
		h.ent.rec = Receipt{}
		c.droppedFailed++
		return
	}
	h.ent.rec.Status = StatusFailed
	h.ent.rec.DurationMs = nonNegMillis(now.Sub(h.ent.startedAt))
	h.ent.rec.ErrorCategory = cat
	h.ent.rec.ErrorBrief = msg
	if sanitizedCmd != nil {
		h.ent.rec.Command = sanitizedCmd
	}
}

// Snapshot returns a point-in-time bounded copy of the turn's receipts without
// finalizing or transitioning in-flight operations.
func (c *Collector) Snapshot() TurnSummary {
	if c == nil {
		return TurnSummary{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buildSummaryLocked()
}

// Finalize freezes the collector at turn completion. Any operation still in
// StatusStarted transitions to StatusUnknown (marking HasUnknownWrite=true for
// mutating operations); if interrupted is true, any entry still in StatusAttempted
// transitions to StatusFailed with error_category="canceled".
//
// Finalize is idempotent: subsequent calls return the frozen summary.
func (c *Collector) Finalize(interrupted bool) TurnSummary {
	if c == nil {
		return TurnSummary{}
	}
	now := c.now()

	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.finalized {
		for _, e := range c.entries {
			if e.terminal {
				continue
			}
			switch e.rec.Status {
			case StatusStarted:
				e.rec.Status = StatusUnknown
				e.rec.DurationMs = nonNegMillis(now.Sub(e.startedAt))
				if interrupted && e.rec.ErrorCategory == "" {
					e.rec.ErrorCategory = "interrupted"
					e.rec.ErrorBrief = "operation outcome unknown after turn interruption"
				}
				e.terminal = true
			case StatusAttempted:
				if interrupted {
					e.rec.Status = StatusFailed
					e.rec.DurationMs = nonNegMillis(now.Sub(e.startedAt))
					e.rec.ErrorCategory = "canceled"
					e.rec.ErrorBrief = "canceled before execution started"
					e.terminal = true
				}
			}
		}
		for e := range c.droppedActive {
			if e.terminal {
				delete(c.droppedActive, e)
				continue
			}
			switch e.rec.Status {
			case StatusStarted:
				c.droppedUnknown++
				if e.rec.Mutating {
					c.droppedHasUnknownWrite = true
					if e.rec.Target != "" {
						c.recordDroppedUnknownPathLocked(e.rec.Target)
					}
				}
				e.terminal = true
				e.rec = Receipt{}
				delete(c.droppedActive, e)
			case StatusAttempted:
				if interrupted {
					c.droppedFailed++
					e.terminal = true
					e.rec = Receipt{}
					delete(c.droppedActive, e)
				}
			}
		}
		c.finalized = true
	}
	return c.buildSummaryLocked()
}

func (c *Collector) recordDroppedMutatedPathLocked(target string) {
	if c.droppedMutatedSet == nil {
		c.droppedMutatedSet = make(map[string]struct{})
	}
	if _, ok := c.droppedMutatedSet[target]; ok {
		return
	}
	if len(c.droppedMutatedPaths) < c.maxMutatedPaths {
		c.droppedMutatedSet[target] = struct{}{}
		c.droppedMutatedPaths = append(c.droppedMutatedPaths, target)
	} else {
		c.droppedMutatedOverflow = true
	}
}

func (c *Collector) recordDroppedUnknownPathLocked(target string) {
	if c.droppedUnknownSet == nil {
		c.droppedUnknownSet = make(map[string]struct{})
	}
	if _, ok := c.droppedUnknownSet[target]; ok {
		return
	}
	if len(c.droppedUnknownPaths) < c.maxMutatedPaths {
		c.droppedUnknownSet[target] = struct{}{}
		c.droppedUnknownPaths = append(c.droppedUnknownPaths, target)
	} else {
		c.droppedUnknownOverflow = true
	}
}

func (c *Collector) buildSummaryLocked() TurnSummary {
	s := TurnSummary{
		Total:           len(c.entries) + c.dropped,
		Dropped:         c.dropped,
		Truncated:       c.dropped > 0 || c.droppedMutatedOverflow || c.droppedUnknownOverflow,
		Completed:       c.droppedCompleted,
		Failed:          c.droppedFailed,
		Denied:          c.droppedDenied,
		Unknown:         c.droppedUnknown,
		HasUnknownWrite: c.droppedHasUnknownWrite,
	}
	if s.Total == 0 {
		return s
	}

	mutatedSeen := make(map[string]struct{})
	unknownSeen := make(map[string]struct{})
	addMutated := func(p string) {
		if p == "" {
			return
		}
		if _, ok := mutatedSeen[p]; ok {
			return
		}
		mutatedSeen[p] = struct{}{}
		if len(s.MutatedPaths) < c.maxMutatedPaths {
			s.MutatedPaths = append(s.MutatedPaths, p)
		} else {
			s.Truncated = true
		}
	}
	addUnknown := func(p string) {
		if p == "" {
			return
		}
		if _, ok := unknownSeen[p]; ok {
			return
		}
		unknownSeen[p] = struct{}{}
		if len(s.UnknownPaths) < c.maxMutatedPaths {
			s.UnknownPaths = append(s.UnknownPaths, p)
		} else {
			s.Truncated = true
		}
	}

	for _, e := range c.entries {
		r := cloneReceipt(e.rec)
		switch r.Status {
		case StatusAttempted:
			s.Attempted++
		case StatusStarted:
			s.Started++
		case StatusCompleted:
			s.Completed++
			if isFileMutation(r) {
				addMutated(r.Target)
			}
		case StatusFailed:
			s.Failed++
		case StatusDenied:
			s.Denied++
		case StatusUnknown:
			s.Unknown++
			if r.Mutating {
				s.HasUnknownWrite = true
				addUnknown(r.Target)
			}
		}

		if e.stored {
			s.Items = append(s.Items, r)
		}
	}

	for _, p := range c.droppedMutatedPaths {
		addMutated(p)
	}
	for _, p := range c.droppedUnknownPaths {
		addUnknown(p)
	}
	for e := range c.droppedActive {
		switch e.rec.Status {
		case StatusAttempted:
			s.Attempted++
		case StatusStarted:
			s.Started++
		}
	}

	return enforceJSONBudget(s, c.maxJSONBytes)
}

func isFileMutation(r Receipt) bool {
	return r.Mutating && (r.Diff != nil || r.Kind == KindSessionSave)
}

func isFileMutationKind(kind Kind) bool {
	switch kind {
	case KindFSWrite, KindFSEdit, KindFSRemove, KindSessionSave:
		return true
	default:
		return false
	}
}

func enforceJSONBudget(s TurnSummary, maxBytes int) TurnSummary {
	if maxBytes <= 0 {
		return s
	}
	raw, err := json.Marshal(s)
	if err == nil && len(raw) <= maxBytes {
		return s
	}

	// Trim detailed items from the end until serialized size fits maxBytes while
	// keeping aggregate counts and HasUnknownWrite intact.
	s.Truncated = true
	if len(s.Items) > 0 {
		lo, hi := 0, len(s.Items)
		best := 0
		origItems := s.Items
		origDropped := s.Dropped
		for lo <= hi {
			mid := (lo + hi) / 2
			cand := s
			cand.Items = origItems[:mid]
			cand.Dropped = origDropped + (len(origItems) - mid)
			b, mErr := json.Marshal(cand)
			if mErr == nil && len(b) <= maxBytes {
				best = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		s.Dropped = origDropped + (len(origItems) - best)
		if best == 0 {
			s.Items = nil
		} else {
			s.Items = origItems[:best]
		}
	}

	// If MutatedPaths / UnknownPaths alone still exceed a very small budget, trim them cleanly.
	for len(s.MutatedPaths) > 0 || len(s.UnknownPaths) > 0 {
		raw, err = json.Marshal(s)
		if err == nil && len(raw) <= maxBytes {
			return s
		}
		if len(s.MutatedPaths) >= len(s.UnknownPaths) && len(s.MutatedPaths) > 0 {
			s.MutatedPaths = s.MutatedPaths[:len(s.MutatedPaths)-1]
		} else if len(s.UnknownPaths) > 0 {
			s.UnknownPaths = s.UnknownPaths[:len(s.UnknownPaths)-1]
		}
	}
	return s
}

func cloneReceipt(in Receipt) Receipt {
	out := in
	if in.Diff != nil {
		d := *in.Diff
		out.Diff = &d
	}
	if in.Command != nil {
		cm := *in.Command
		if in.Command.ExitCode != nil {
			ec := *in.Command.ExitCode
			cm.ExitCode = &ec
		}
		out.Command = &cm
	}
	return out
}

func sanitizeDiffStat(in *DiffStat, redactor *secrets.SecretScrubber) *DiffStat {
	if in == nil {
		return nil
	}
	return &DiffStat{
		ChangeType: sanitizeToken(in.ChangeType, 32),
		Additions:  max(0, in.Additions),
		Deletions:  max(0, in.Deletions),
		Binary:     in.Binary,
		Reverted:   in.Reverted,
		Version:    sanitizeField(in.Version, redactor, 128),
		DiffID:     sanitizeToken(in.DiffID, 64),
	}
}

func sanitizeCommandMeta(in *CommandMeta, redactor *secrets.SecretScrubber) *CommandMeta {
	if in == nil {
		return nil
	}
	out := &CommandMeta{
		Command:   sanitizeCommandName(in.Command, redactor),
		ArgCount:  max(0, in.ArgCount),
		ProcessID: sanitizeTokenWithRedactor(in.ProcessID, redactor, 64),
		TimedOut:  in.TimedOut,
		Truncated: in.Truncated,
	}
	if in.ExitCode != nil {
		ec := *in.ExitCode
		out.ExitCode = &ec
	}
	return out
}

// sanitizeCommandName reduces a command path or invocation string to its
// basename only, guaranteeing raw flags/arguments/secrets are never recorded.
func sanitizeCommandName(raw string, redactor *secrets.SecretScrubber) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// If someone accidentally passed "cmd --token=secret", keep only first token.
	if idx := strings.IndexAny(s, " \t\r\n"); idx >= 0 {
		s = s[:idx]
	}
	// Extract basename across both POSIX and Windows separators.
	s = strings.ReplaceAll(s, "\\", "/")
	s = filepath.Base(s)
	if s == "." || s == "/" {
		return ""
	}
	return sanitizeField(s, redactor, DefaultMaxCommandBytes)
}

func sanitizeToken(raw string, maxBytes int) string {
	return sanitizeTokenWithRedactor(raw, nil, maxBytes)
}

func sanitizeTokenWithRedactor(raw string, redactor *secrets.SecretScrubber, maxBytes int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if redactor != nil {
		s = redactor.RedactOverlapping(s)
	}
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return secrets.TruncateUTF8Bytes(b.String(), maxBytes)
}

func sanitizeField(raw string, redactor *secrets.SecretScrubber, maxBytes int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if redactor != nil {
		s = redactor.RedactOverlapping(s)
	}
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	prevSpace := false
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	cleaned := strings.TrimSpace(b.String())
	if len(cleaned) <= maxBytes {
		return cleaned
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return secrets.TruncateUTF8Bytes(cleaned, maxBytes)
	}
	return secrets.TruncateUTF8Bytes(cleaned, maxBytes-len(ellipsis)) + ellipsis
}

func nonNegMillis(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return d.Milliseconds()
}
