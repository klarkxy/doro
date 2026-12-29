package receipts

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/secrets"
)

func TestCollectorLifecycleAllSixStatuses(t *testing.T) {
	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	cur := base
	nowFn := func() time.Time {
		cur = cur.Add(15 * time.Millisecond)
		return cur
	}

	ctx, c := Start(context.Background(), Options{Now: nowFn})
	if FromContext(ctx) != c {
		t.Fatal("FromContext did not return bound Collector")
	}

	// 1. Completed file edit
	hEdit := c.Attempt(KindFSEdit, true, "pkg/billing/calc.go")
	hEdit.MarkStarted(nil)
	hEdit.MarkCompleted(&DiffStat{
		ChangeType: "modified",
		Additions:  3,
		Deletions:  1,
		Version:    "v1:abcd1234",
		DiffID:     "diff_1",
	}, nil)

	// 2. Denied delete (0 side effects)
	hDeny := c.Attempt(KindFSRemove, true, "USER_NOTES.md")
	hDeny.MarkDenied("permission_denied", "user rejected delete")

	// 3. Failed command
	exitOne := 1
	hFail := c.Attempt(KindExecRun, true, "go")
	hFail.MarkStarted(&CommandMeta{Command: "/usr/local/bin/go test ./...", ArgCount: 2})
	hFail.MarkFailed("non_zero_exit", "exit status 1", &CommandMeta{
		Command:  "/usr/local/bin/go",
		ArgCount: 2,
		ExitCode: &exitOne,
	})

	// 4. Started (still in flight at snapshot time -> becomes unknown on finalize)
	hInFlight := c.Attempt(KindFSWrite, true, "pkg/billing/invoice.go")
	hInFlight.MarkStarted(nil)

	// 5. Attempted (not yet started at snapshot time)
	_ = c.Attempt(KindFSRead, false, "README.md")

	snap := c.Snapshot()
	if snap.Total != 5 || snap.Completed != 1 || snap.Denied != 1 || snap.Failed != 1 || snap.Started != 1 || snap.Attempted != 1 || snap.Unknown != 0 {
		t.Fatalf("unexpected mid-turn snapshot counts: %+v", snap)
	}
	if snap.HasUnknownWrite {
		t.Fatal("mid-turn snapshot should not mark HasUnknownWrite before Finalize")
	}

	// Finalize with interrupted=true:
	// - Started mutating entry -> StatusUnknown + HasUnknownWrite=true + UnknownPaths
	// - Attempted entry -> StatusFailed(canceled)
	final := c.Finalize(true)
	if final.Total != 5 || final.Completed != 1 || final.Denied != 1 || final.Failed != 2 || final.Unknown != 1 || final.Started != 0 || final.Attempted != 0 {
		t.Fatalf("unexpected finalized counts: %+v", final)
	}
	if !final.HasUnknownWrite {
		t.Fatal("expected HasUnknownWrite=true for interrupted in-flight write")
	}
	if len(final.MutatedPaths) != 1 || final.MutatedPaths[0] != "pkg/billing/calc.go" {
		t.Fatalf("unexpected MutatedPaths: %v (denied/unknown must not appear here)", final.MutatedPaths)
	}
	if len(final.UnknownPaths) != 1 || final.UnknownPaths[0] != "pkg/billing/invoice.go" {
		t.Fatalf("unexpected UnknownPaths: %v", final.UnknownPaths)
	}

	// Verify command basename sanitization (stripped directory & args).
	cmdItem := final.Items[2]
	if cmdItem.Command == nil || cmdItem.Command.Command != "go" || cmdItem.Command.ArgCount != 2 || cmdItem.Command.ExitCode == nil || *cmdItem.Command.ExitCode != 1 {
		t.Fatalf("unexpected sanitized command meta: %+v", cmdItem.Command)
	}

	// Late completion on already-finalized handle must be ignored.
	hInFlight.MarkCompleted(nil, nil)
	if again := c.Finalize(false); again.Unknown != 1 || !again.HasUnknownWrite {
		t.Fatalf("late transition mutated finalized summary: %+v", again)
	}
}

func TestCollectorNonMutatingUnknownDoesNotSetHasUnknownWrite(t *testing.T) {
	c := NewCollector(Options{})
	hRead := c.Attempt(KindFSRead, false, "big.log")
	hRead.MarkStarted(nil)

	final := c.Finalize(true)
	if final.Unknown != 1 {
		t.Fatalf("expected 1 unknown receipt, got %+v", final)
	}
	if final.HasUnknownWrite {
		t.Fatal("in-flight read must not set HasUnknownWrite")
	}
	if len(final.UnknownPaths) != 0 {
		t.Fatalf("non-mutating unknown should not populate UnknownPaths: %v", final.UnknownPaths)
	}
}

func TestCollectorRedactionAndCascadingMask(t *testing.T) {
	// Include a cascading secret that contains "***" as well as a standard synthetic token.
	synthToken := "doro-synth-secret-token-42"
	cascading := "pre***post-secret-99"
	scrubber := secrets.NewSecretScrubber(synthToken, cascading)

	c := NewCollector(Options{Redactor: scrubber})
	h := c.Attempt(KindExecRun, true, "deploy/"+synthToken+"/cfg")
	h.MarkStarted(&CommandMeta{Command: `C:\tools\curl.exe --header ` + synthToken, ArgCount: 2})
	h.MarkFailed("exec_error", "auth failed for "+synthToken+" and "+cascading+"\nsecond line", &CommandMeta{
		Command:  `C:\tools\curl.exe`,
		ArgCount: 2,
	})

	final := c.Finalize(false)
	raw, err := json.Marshal(final)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	s := string(raw)
	if strings.Contains(s, synthToken) || strings.Contains(s, cascading) {
		t.Fatalf("secret leaked into receipt JSON: %s", s)
	}
	if final.Items[0].Command.Command != "curl.exe" {
		t.Fatalf("expected normalized basename curl.exe, got %q", final.Items[0].Command.Command)
	}
	if strings.Contains(final.Items[0].ErrorBrief, "\n") {
		t.Fatalf("ErrorBrief should normalize newlines: %q", final.Items[0].ErrorBrief)
	}
}

func TestCollectorBoundsItemsAndJSONBytes(t *testing.T) {
	c := NewCollector(Options{
		MaxItems:     20,
		MaxJSONBytes: 1024,
	})
	for i := 0; i < 40; i++ {
		h := c.Attempt(KindFSWrite, true, fmt.Sprintf("dir/subdir/file_%03d_%s.go", i, strings.Repeat("x", 40)))
		h.MarkStarted(nil)
		h.MarkCompleted(&DiffStat{ChangeType: "modified", Additions: i + 1}, nil)
	}

	final := c.Finalize(false)
	if final.Total != 40 || final.Completed != 40 {
		t.Fatalf("aggregate totals lost under bounds: %+v", final)
	}
	if !final.Truncated || final.Dropped == 0 {
		t.Fatalf("expected Truncated=true and Dropped>0: %+v", final)
	}
	if len(final.Items) > 20 {
		t.Fatalf("items exceeded MaxItems: %d", len(final.Items))
	}
	raw, err := json.Marshal(final)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if len(raw) > 1024 {
		t.Fatalf("serialized TurnSummary exceeded MaxJSONBytes (1024): got %d bytes", len(raw))
	}
}

func TestCollectorConcurrentBatchSafety(t *testing.T) {
	c := NewCollector(Options{MaxItems: 64})
	const workers = 32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			h := c.Attempt(KindFSRead, false, fmt.Sprintf("file_%d.go", i))
			h.MarkStarted(nil)
			if i%5 == 0 {
				h.MarkFailed("io_error", "permission denied", nil)
			} else {
				h.MarkCompleted(nil, nil)
			}
		}()
	}
	wg.Wait()

	final := c.Finalize(false)
	if final.Total != workers {
		t.Fatalf("expected Total=%d, got %d", workers, final.Total)
	}
	if final.Completed+final.Failed != workers {
		t.Fatalf("completed+failed=%d, want %d", final.Completed+final.Failed, workers)
	}
}

func TestNilCollectorAndHandleAreNoOps(t *testing.T) {
	var c *Collector
	h := c.Attempt(KindFSRead, false, "a.txt")
	h.MarkDenied("denied", "nope")
	h.MarkStarted(nil)
	h.MarkCompleted(nil, nil)
	h.MarkFailed("err", "boom", nil)
	if got := c.Snapshot(); got.Total != 0 {
		t.Fatalf("nil Snapshot = %+v", got)
	}
	if got := c.Finalize(true); got.Total != 0 {
		t.Fatalf("nil Finalize = %+v", got)
	}
	if FromContext(context.Background()) != nil {
		t.Fatal("expected nil FromContext on plain context")
	}
}

func TestTerminalStateIsImmutable(t *testing.T) {
	c := NewCollector(Options{})
	h := c.Attempt(KindFSRemove, true, "important.go")
	h.MarkDenied("permission_denied", "user denied")
	// Subsequent calls must not overwrite Denied.
	h.MarkStarted(nil)
	h.MarkCompleted(&DiffStat{ChangeType: "deleted"}, nil)

	final := c.Finalize(false)
	if final.Denied != 1 || final.Completed != 0 || len(final.MutatedPaths) != 0 {
		t.Fatalf("denied receipt was overwritten: %+v", final)
	}
}

func TestCollectorOverflowStillTracksHasUnknownWriteAndUTF8Fields(t *testing.T) {
	c := NewCollector(Options{MaxItems: 2})
	for i := 0; i < 3; i++ {
		h := c.Attempt(KindFSRead, false, strings.Repeat("中文路径/", 40))
		h.MarkStarted(nil)
		h.MarkCompleted(nil, nil)
	}
	// 4th entry overflows MaxItems=2, yet remains in-flight mutating when finalized.
	hWrite := c.Attempt(KindFSWrite, true, "overflow/target.go")
	hWrite.MarkStarted(nil)

	final := c.Finalize(true)
	if final.Total != 4 || final.Dropped != 2 || !final.Truncated {
		t.Fatalf("unexpected overflow counters: %+v", final)
	}
	if !final.HasUnknownWrite || final.Unknown != 1 {
		t.Fatalf("overflowed in-flight write lost HasUnknownWrite: %+v", final)
	}
	if len(final.UnknownPaths) != 1 || final.UnknownPaths[0] != "overflow/target.go" {
		t.Fatalf("overflowed UnknownPaths = %v", final.UnknownPaths)
	}
	if len(final.Items[0].Target) > DefaultMaxFieldBytes {
		t.Fatalf("Target exceeded DefaultMaxFieldBytes: %d", len(final.Items[0].Target))
	}
}

func TestCollectorDroppedBurstBoundsMemoryAndPreservesCounts(t *testing.T) {
	c := NewCollector(Options{MaxItems: 8, MaxMutatedPaths: 4})
	for i := 0; i < 500; i++ {
		h := c.Attempt(KindFSWrite, true, "pkg/file_"+string(rune('a'+(i%10)))+".go")
		h.MarkStarted(&CommandMeta{Command: "ignored-when-dropped"})
		h.MarkCompleted(&DiffStat{ChangeType: "modified", Additions: 10}, nil)
	}
	for i := 0; i < 200; i++ {
		h := c.Attempt(KindExecRun, true, "go")
		h.MarkDenied("permission_denied", "user denied")
	}
	for i := 0; i < 100; i++ {
		h := c.Attempt(KindFSRead, false, "missing.go")
		h.MarkStarted(nil)
		h.MarkFailed("io_error", "not found", nil)
	}

	c.mu.Lock()
	storedCount := len(c.entries)
	activeDropped := len(c.droppedActive)
	c.mu.Unlock()
	if storedCount != 8 {
		t.Fatalf("c.entries grew past MaxItems=8: got %d", storedCount)
	}
	if activeDropped != 0 {
		t.Fatalf("completed dropped entries were not released from droppedActive: %d", activeDropped)
	}

	final := c.Finalize(false)
	if final.Total != 800 || final.Dropped != 792 || final.Completed != 500 || final.Denied != 200 || final.Failed != 100 {
		t.Fatalf("unexpected burst summary counts: %+v", final)
	}
	if len(final.Items) != 8 || len(final.MutatedPaths) != 4 || !final.Truncated {
		t.Fatalf("unexpected bounded slices: items=%d mutated=%d truncated=%v", len(final.Items), len(final.MutatedPaths), final.Truncated)
	}
}

func TestCollectorRedactsCommandProcessIDAndFiltersNonMutatingPaths(t *testing.T) {
	const secretID = "sample-secret-12345"
	sc := secrets.NewSecretScrubber(secretID)
	c := NewCollector(Options{MaxItems: 4, Redactor: sc})

	// eb5c25c2d9c7: failed exec.stop/restart with arbitrary string containing a secret must scrub ProcessID.
	hStop := c.Attempt(KindExecStop, true, secretID)
	hStop.MarkStarted(&CommandMeta{Command: "exec.stop", ProcessID: secretID})
	hStop.MarkFailed("not_found", "unknown process "+secretID, &CommandMeta{Command: "exec.stop", ProcessID: secretID})

	// Dry-run write (Mutating=false, Diff=nil) and non-existent remove (Mutating=true, Diff=nil)
	// must NOT pollute MutatedPaths.
	hDry := c.Attempt(KindFSWrite, false, "dry-run.txt")
	hDry.MarkStarted(nil)
	hDry.MarkCompleted(nil, nil)

	hMissingRm := c.Attempt(KindFSRemove, true, "does-not-exist.txt")
	hMissingRm.MarkStarted(nil)
	hMissingRm.MarkCompleted(nil, nil)

	// Session save with Mutating=true DOES count as mutated path.
	hSave := c.Attempt(KindSessionSave, true, "saved.json")
	hSave.MarkStarted(nil)
	hSave.MarkCompleted(nil, nil)

	// Overflow non-existent remove must also NOT pollute droppedMutatedPaths.
	hOverflowMissing := c.Attempt(KindFSRemove, true, "overflow-missing.txt")
	hOverflowMissing.MarkStarted(nil)
	hOverflowMissing.MarkCompleted(nil, nil)

	final := c.Finalize(false)
	rawJSON, err := json.Marshal(final)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	if strings.Contains(string(rawJSON), secretID) {
		t.Fatalf("receipt summary leaked secret in CommandMeta.ProcessID: %s", string(rawJSON))
	}
	if len(final.Items) == 0 || final.Items[0].Command == nil || final.Items[0].Command.ProcessID != secrets.SecretMask {
		t.Fatalf("expected redacted ProcessID ***, got %+v", final.Items)
	}
	if len(final.MutatedPaths) != 1 || final.MutatedPaths[0] != "saved.json" {
		t.Fatalf("MutatedPaths = %v, want [saved.json] only", final.MutatedPaths)
	}
}
