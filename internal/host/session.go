package host

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	maxTurnSummaryBytes     = 256
	maxNoticeBindingNames   = 16
	maxNoticeBindingsBytes  = 1024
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
	id            string
	key           SessionKey
	state         SessionState
	vm            *managedVM
	vmGen         int
	hasHotSlot    bool
	turnCount     int
	cwd           string
	env           map[string]string
	history       []TurnRecord
	createdAt     time.Time
	lastActiveAt  time.Time
	lastActiveSeq uint64
	lastArchive   *ArchiveRecord

	// Two-beat wake continuity: if Beat 1 already warned the caller and the fresh VM
	// is evicted again by LRU/IdleTTL before Beat 2 arrives (turnCount unchanged),
	// Beat 2 executes directly instead of looping on StatusSessionArchived.
	twoBeatPending     bool
	twoBeatTurn        int
	twoBeatPrevArchive *ArchiveRecord

	busy           bool
	busyDone       chan struct{}
	submitCancel   func()
	postTurn       postTurnAction
	closing        bool
	pendingDelete  bool // true if ArchiveStore.Delete failed during CloseSession; blocks resurrection until retried
	needsPersist   bool // true if ArchiveStore.Save failed during archiving; retried on Manager.Close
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

func (s *logicalSession) vmSpecLocked(nextGen int) VMSpec {
	return VMSpec{
		SessionID:    s.id,
		Key:          s.key,
		VMGeneration: nextGen,
		Ephemeral:    false,
		CWD:          s.cwd,
		Env:          cloneStringMap(s.env),
	}
}

func (s *logicalSession) snapshotLocked() SessionSnapshot {
	return SessionSnapshot{
		SessionID:    s.id,
		Key:          s.key,
		State:        s.state,
		VMID:         s.vmIDLocked(),
		VMGeneration: s.vmGen,
		TurnCount:    s.turnCount,
		Busy:         s.busy,
		CWD:          s.cwd,
		Env:          cloneStringMap(s.env),
		History:      cloneHistory(s.history),
		CreatedAt:    s.createdAt,
		LastActiveAt: s.lastActiveAt,
		LastArchive:  cloneArchiveMetadata(s.lastArchive),
	}
}

func (s *logicalSession) persistedLocked(rec ArchiveRecord) PersistedSession {
	return PersistedSession{
		SessionID:    s.id,
		Key:          s.key,
		VMGeneration: s.vmGen,
		TurnCount:    s.turnCount,
		CWD:          s.cwd,
		Env:          cloneStringMap(s.env),
		History:      cloneHistory(s.history),
		CreatedAt:    s.createdAt,
		LastActiveAt: s.lastActiveAt,
		Archive:      *cloneArchiveRecord(&rec),
	}
}

func (s *logicalSession) recordTurnLocked(rec TurnRecord, maxHistory int) {
	if maxHistory > 0 && len(s.history) >= maxHistory {
		// Shift in-place when at capacity to avoid O(maxHistory) reallocation every turn.
		if len(s.history) > maxHistory {
			trim := len(s.history) - maxHistory + 1
			copy(s.history, s.history[trim:])
			clear(s.history[len(s.history)-trim:])
			s.history = s.history[:maxHistory-1]
			s.history = append(s.history, rec)
			return
		}
		copy(s.history, s.history[1:])
		s.history[len(s.history)-1] = rec
		return
	}
	s.history = append(s.history, rec)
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
	if s, ok := res.Value.(string); ok && res.Preview {
		return truncateUTF8(s, maxTurnSummaryBytes), errMsg
	}
	raw, err := json.Marshal(res.Value)
	if err != nil {
		return truncateUTF8(fmt.Sprint(res.Value), maxTurnSummaryBytes), errMsg
	}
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
