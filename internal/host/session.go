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

const maxTurnSummaryBytes = 256

var logicalIDCounter atomic.Uint64

func newLogicalSessionID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return fmt.Sprintf("sess_%x_%d", buf, logicalIDCounter.Add(1))
	}
	return fmt.Sprintf("sess_%d_%d", time.Now().UnixNano(), logicalIDCounter.Add(1))
}

// logicalSession is the internal L4 state machine owned by Manager.
// All fields are guarded by Manager.mu.
type logicalSession struct {
	id            string
	key           SessionKey
	state         SessionState
	vm            VM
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

	busy   bool
	opKind sessionOpKind
	opDone chan struct{}
}

func (s *logicalSession) isInitializedLocked() bool {
	return s.state != ""
}

func (s *logicalSession) isEvictableIdleLocked() bool {
	return s.state == StateHot && !s.busy && s.opKind == opNone && s.vm != nil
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
	var vmID string
	if s.vm != nil {
		vmID = s.vm.ID()
	}
	return SessionSnapshot{
		SessionID:    s.id,
		Key:          s.key,
		State:        s.state,
		VMID:         vmID,
		VMGeneration: s.vmGen,
		TurnCount:    s.turnCount,
		Busy:         s.busy,
		CWD:          s.cwd,
		Env:          cloneStringMap(s.env),
		History:      cloneHistory(s.history),
		CreatedAt:    s.createdAt,
		LastActiveAt: s.lastActiveAt,
		LastArchive:  cloneArchiveRecord(s.lastArchive),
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
	s.history = append(s.history, rec)
	if maxHistory > 0 && len(s.history) > maxHistory {
		trimmed := make([]TurnRecord, maxHistory)
		copy(trimmed, s.history[len(s.history)-maxHistory:])
		s.history = trimmed
	}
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
		// Single rune exceeds limit; fall back cleanly.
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
		fmt.Fprintf(&b, ". Your code was not executed on this turn; a fresh VM (generation %d) is now attached to the same logical session with CWD, environment, and history preserved. Send your next turn to continue.", newGen)
	} else {
		fmt.Fprintf(&b, ". A fresh VM (generation %d) was attached to the same logical session with CWD, environment, and history preserved.", newGen)
	}
	if prev != nil && len(prev.Bindings) > 0 {
		names := make([]string, 0, len(prev.Bindings))
		for _, binding := range prev.Bindings {
			names = append(names, binding.Name)
		}
		fmt.Fprintf(&b, " Previous top-level bindings: %s.", strings.Join(names, ", "))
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
