package host

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode"
)

type sessionOpKind int

const (
	opNone sessionOpKind = iota
	opLoading
	opCreatingVM
	opArchiving
	opResetting
	opClosing
)

const (
	maxTurnSummaryBytes    = 256
	maxNoticeBindingNames  = 16
	maxNoticeBindingsBytes = 1024
)

var logicalIDCounter atomic.Uint64

func newLogicalSessionID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return fmt.Sprintf("sess_%x_%d", buf, logicalIDCounter.Add(1))
	}
	return fmt.Sprintf("sess_%d_%d", time.Now().UnixNano(), logicalIDCounter.Add(1))
}

type postTurnAction int

const (
	postTurnNone postTurnAction = iota
	postTurnReset
	postTurnClose
)

// logicalSession is the internal L4 state machine owned by Manager.
// All fields are guarded by Manager.mu.
type logicalSession struct {
	id             string
	key            SessionKey
	state          SessionState
	vm             *managedVM
	window         *vmWindow
	vmGen          int
	hasHotSlot     bool
	slotTarget     *logicalSession // LRU successor, reserved until the physical close finishes
	turnCount      int
	initialCWD     string
	cwd            string
	env            map[string]string
	unsetEnv       []string
	envCaseFold    bool
	history        []TurnRecord
	historyStart   int // oldest entry once MaxHistoryEntries is full
	createdAt      time.Time
	lastActiveAt   time.Time
	lastActiveSeq  uint64
	lastArchive    *ArchiveRecord
	lastResumeMeta ResumeMetadata
	lastReconcile  *ReconcileReport

	// Two-beat wake continuity: if Beat 1 already warned the caller and the fresh VM
	// is evicted again by LRU/IdleTTL before Beat 2 arrives (turnCount unchanged),
	// Beat 2 executes directly instead of looping on StatusSessionArchived.
	twoBeatPending     bool
	twoBeatTurn        int
	twoBeatPrevArchive *ArchiveRecord
	twoBeatReconcile   *ReconcileReport

	// One-shot restore/reset directory fallback notice queued for the next Submit.
	pendingNotice string

	busy           bool
	busyDone       chan struct{}
	submitCancel   context.CancelCauseFunc
	postTurn       postTurnAction
	closing        bool
	pendingDelete  bool              // true if ArchiveStore.Delete failed during CloseSession; blocks resurrection until retried
	pendingPersist *PersistedSession // detached retry, never paired with a later VM's shutdown record
	opKind         sessionOpKind
	opDone         chan struct{}
}

func (s *logicalSession) isInitializedLocked() bool {
	return s.state != ""
}

func (s *logicalSession) isEvictableIdleLocked() bool {
	return s.state == StateHot && !s.busy && !s.closing && s.opKind == opNone && s.vm != nil
}

func (s *logicalSession) startOpLocked(kind sessionOpKind) chan struct{} {
	ch := make(chan struct{})
	s.opKind = kind
	s.opDone = ch
	return ch
}

func (s *logicalSession) finishOpLocked() {
	if s.vm == nil {
		s.window = nil
	} else if s.window != nil {
		// A failed physical close left the same live generation attached.
		s.applyPendingWindowChangesLocked()
	}
	s.slotTarget = nil
	s.opKind = opNone
	if s.opDone != nil {
		close(s.opDone)
		s.opDone = nil
	}
}

func (s *logicalSession) beginBusyLocked() {
	s.busy = true
	if s.busyDone == nil {
		s.busyDone = make(chan struct{})
	}
}

func (s *logicalSession) endBusyLocked() {
	s.busy = false
	s.submitCancel = nil
	if s.busyDone != nil {
		close(s.busyDone)
		s.busyDone = nil
	}
}

func (s *logicalSession) vmIDLocked() string {
	if s.vm == nil {
		return ""
	}
	return s.vm.id
}

func (m *Manager) vmSpecLocked(s *logicalSession) VMSpec {
	s.window = m.newWindowLocked(s.key)
	return VMSpec{
		SessionID:      s.id,
		Key:            s.key,
		VMGeneration:   s.vmGen + 1,
		onWindowChange: s.window.observe,
		onWindowBound:  s.window.bindState,
		Ephemeral:      false,
		InitialCWD:     s.initialCWD,
		CWD:            s.cwd,
		Env:            cloneStringMap(s.env),
		UnsetEnv:       slices.Clone(s.unsetEnv),
	}
}

// identityLocked omits the potentially large history, environment and archive.
func (s *logicalSession) identityLocked() SessionSnapshot {
	return SessionSnapshot{
		SessionID:    s.id,
		Key:          s.key,
		State:        s.state,
		VMID:         s.vmIDLocked(),
		VMGeneration: s.vmGen,
		TurnCount:    s.turnCount,
		Busy:         s.busy,
		CWD:          s.cwd,
		CreatedAt:    s.createdAt,
		LastActiveAt: s.lastActiveAt,
	}
}

func (s *logicalSession) snapshotLocked() SessionSnapshot {
	snap := s.identityLocked()
	snap.Env = cloneStringMap(s.env)
	snap.UnsetEnv = slices.Clone(s.unsetEnv)
	snap.History = s.historyLocked(0)
	snap.LastArchive = cloneArchiveMetadata(s.lastArchive)
	snap.LastReconcile = s.lastReconcile.Clone()
	return snap
}

func (s *logicalSession) persistedLocked(rec ArchiveRecord) PersistedSession {
	initial := s.initialCWD
	if initial == s.cwd {
		initial = ""
	}
	meta := cloneResumeMetadata(s.lastResumeMeta)
	return PersistedSession{
		SessionID:          s.id,
		Key:                s.key,
		VMGeneration:       s.vmGen,
		TurnCount:          s.turnCount,
		InitialCWD:         initial,
		CWD:                s.cwd,
		Env:                cloneStringMap(s.env),
		UnsetEnv:           slices.Clone(s.unsetEnv),
		History:            s.historyLocked(0),
		CreatedAt:          s.createdAt,
		LastActiveAt:       s.lastActiveAt,
		Archive:            *cloneArchiveRecord(&rec),
		TouchedFiles:       meta.TouchedFiles,
		HadRunningBGProcs:  meta.HadRunningBGProcs,
		HadUnknownReceipts: meta.HadUnknownReceipts,
	}
}

// Keep the payload and metadata from the same generation. A wake followed
// by a busy shutdown can replace lastArchive without capturing live slots.
func (s *logicalSession) queuePersistLocked() {
	if s.lastArchive != nil {
		snap := s.persistedLocked(*s.lastArchive)
		s.pendingPersist = &snap
	}
}

func (s *logicalSession) recordTurnLocked(rec TurnRecord, maxHistory int) {
	// The cap is fixed for the manager lifetime. Disk hydration trims to
	// that cap before the first append, so only a full ring wraps.
	if maxHistory > 0 && len(s.history) == maxHistory {
		s.history[s.historyStart] = rec
		s.historyStart = (s.historyStart + 1) % maxHistory
		return
	}
	s.history = append(s.history, rec)
}

// historyLocked copies only the requested tail, in chronological order.
// Neither snapshots nor archives may alias the ring overwritten by Submit.
func (s *logicalSession) historyLocked(limit int) []TurnRecord {
	n := len(s.history)
	if n == 0 {
		return nil
	}
	if limit <= 0 || limit > n {
		limit = n
	}
	start := (s.historyStart + n - limit) % n
	out := make([]TurnRecord, limit)
	copied := copy(out, s.history[start:])
	copy(out[copied:], s.history)
	return out
}

func summarizeModeResult(res mode.Result) (summary string, errMsg string) {
	if res.Error != nil {
		errMsg = truncateUTF8(res.Error.Message, maxTurnSummaryBytes)
	}
	if !res.HasResult {
		return "", errMsg
	}
	switch {
	case res.IsUndefined:
		return "undefined", errMsg
	case res.IsNull:
		return "null", errMsg
	}
	value := res.Value
	if s, ok := value.(string); ok {
		if res.Preview {
			return truncateUTF8(s, maxTurnSummaryBytes), errMsg
		}
		// JSON escaping never shortens the prefix of a string. Keep enough
		// extra bytes to finish a UTF-8 rune spanning the summary boundary.
		if len(s) > maxTurnSummaryBytes+utf8.UTFMax {
			value = s[:maxTurnSummaryBytes+utf8.UTFMax]
		}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return truncateUTF8(fmt.Sprint(res.Value), maxTurnSummaryBytes), errMsg
	}
	// One extra byte is sufficient to distinguish a clipped result.
	raw = raw[:min(len(raw), maxTurnSummaryBytes+1)]
	return truncateUTF8(string(raw), maxTurnSummaryBytes), errMsg
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return s[:maxBytes]
	}
	limit := maxBytes - len(ellipsis)
	cut := 0
	for i := range s {
		if i > limit {
			break
		}
		cut = i
	}
	if cut == 0 {
		_, size := utf8.DecodeRuneInString(s)
		if size <= maxBytes {
			return s[:size]
		}
		return ellipsis
	}
	return s[:cut] + ellipsis
}

func formatWakeNotice(key SessionKey, prev *ArchiveRecord, newGen int, codeExecuted bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Session %q was previously archived", key.String())
	if prev != nil {
		if prev.Reason != "" {
			fmt.Fprintf(&b, " (reason: %s", prev.Reason)
			if !prev.ArchivedAt.IsZero() {
				fmt.Fprintf(&b, " at %s", prev.ArchivedAt.UTC().Format(time.RFC3339))
			}
			b.WriteByte(')')
		} else if !prev.ArchivedAt.IsZero() {
			fmt.Fprintf(&b, " at %s", prev.ArchivedAt.UTC().Format(time.RFC3339))
		}
	}
	if !codeExecuted {
		fmt.Fprintf(&b, ". Your code was not executed on this turn; a fresh empty VM (generation %d) is now attached to the same logical session with CWD, environment, and public history preserved (previous top-level variables are not preloaded). Inspect prior turns via session.history() or restore saved bindings on demand via session.restore(), then send your next turn to continue.", newGen)
	} else {
		fmt.Fprintf(&b, ". A fresh empty VM (generation %d) was attached to the same logical session with CWD, environment, and public history preserved (previous top-level variables are not preloaded; inspect prior turns via session.history() or restore via session.restore()).", newGen)
	}

	if prev != nil && len(prev.Bindings) > 0 {
		var restorable, dropped []string
		for _, binding := range prev.Bindings {
			if binding.Restorable {
				restorable = append(restorable, binding.Name)
			} else if binding.DroppedReason != "" {
				dropped = append(dropped, fmt.Sprintf("%s (%s)", binding.Name, binding.DroppedReason))
			} else {
				dropped = append(dropped, binding.Name)
			}
		}
		if len(restorable) > 0 {
			fmt.Fprintf(&b, " Restorable previous bindings: %s.", formatBoundedList(restorable))
		}
		if len(dropped) > 0 {
			fmt.Fprintf(&b, " Non-restorable previous bindings: %s.", formatBoundedList(dropped))
		}
	}
	return b.String()
}

func appendNotice(base, extra string) string {
	extra = strings.TrimSpace(extra)
	if extra == "" {
		return base
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return extra
	}
	return base + " " + extra
}

func formatBoundedList(items []string) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	shown := 0
	for i, item := range items {
		if shown >= maxNoticeBindingNames {
			break
		}
		sep := ""
		if i > 0 {
			sep = ", "
		}
		if b.Len()+len(sep)+len(item) > maxNoticeBindingsBytes {
			if shown == 0 {
				b.WriteString(truncateUTF8(item, maxNoticeBindingsBytes))
				shown = 1
			}
			break
		}
		b.WriteString(sep)
		b.WriteString(item)
		shown++
	}
	if remaining := len(items) - shown; remaining > 0 {
		fmt.Fprintf(&b, " (+%d more)", remaining)
	}
	return b.String()
}

func randomHexSuffix(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
