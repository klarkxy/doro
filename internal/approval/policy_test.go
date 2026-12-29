package approval

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
)

func TestParseMode(t *testing.T) {
	valid := map[string]Mode{
		"yolo":       ModeYOLO,
		"MUTATING":   ModeMutating,
		" all ":      ModeAll,
		"readonly":   ModeReadOnly,
		"ReadOnly\n": ModeReadOnly,
	}
	for in, want := range valid {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Fatalf("ParseMode(%q) = (%q, %v), want (%q, nil)", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "allow", "strict", "none"} {
		if _, err := ParseMode(bad); !errors.Is(err, ErrInvalidMode) {
			t.Fatalf("ParseMode(%q) err = %v, want ErrInvalidMode", bad, err)
		}
	}
}

func TestPolicyMatrixAcrossModesAndActionKinds(t *testing.T) {
	allKinds := []ActionKind{
		ActionFSRead, ActionFSWrite, ActionFSEdit, ActionFSDelete,
		ActionExecRun, ActionExecStart, ActionExecStop, ActionExecRestart,
		ActionMCPCall, ActionSessionSave,
	}

	type testCase struct {
		mode           Mode
		kind           ActionKind
		outOfWorkspace bool
		secretEnv      []string
		wantPrompt     bool
		wantAutoDeny   bool
	}

	var cases []testCase
	for _, mode := range []Mode{ModeYOLO, ModeMutating, ModeAll, ModeReadOnly} {
		for _, kind := range allKinds {
			for _, oow := range []bool{false, true} {
				if kind != ActionFSRead && oow {
					continue
				}
				safeRead := kind == ActionFSRead && !oow
				tc := testCase{mode: mode, kind: kind, outOfWorkspace: oow}
				switch mode {
				case ModeYOLO:
					tc.wantPrompt = false
				case ModeMutating:
					tc.wantPrompt = !safeRead
				case ModeAll:
					tc.wantPrompt = true
				case ModeReadOnly:
					tc.wantAutoDeny = !safeRead
				}
				cases = append(cases, tc)
			}
		}
	}
	// SecretEnv passing must require prompt even if misclassified.
	cases = append(cases, testCase{
		mode:       ModeMutating,
		kind:       ActionFSRead,
		secretEnv:  []string{"DEPLOY_TOKEN"},
		wantPrompt: true,
	})

	for _, tc := range cases {
		var prompts atomic.Int32
		var seenReqID string
		var seenBoundary string
		eng := &Engine{
			Mode: tc.mode,
			Decider: DeciderFunc(func(_ context.Context, act Action) (Reply, error) {
				prompts.Add(1)
				seenReqID = act.RequestID
				seenBoundary = act.BoundaryNote
				return Reply{Decision: AllowOnce}, nil
			}),
		}

		ctx, col := receipts.Start(context.Background(), receipts.Options{})
		rh := col.Attempt(receipts.Kind(tc.kind), tc.kind.IsMutating(), "demo/target")
		err := eng.Check(ctx, Action{
			Kind:           tc.kind,
			OutOfWorkspace: tc.outOfWorkspace,
			Target:         "demo/target",
			SecretEnvNames: tc.secretEnv,
		}, rh)

		if tc.wantAutoDeny {
			if !errors.Is(err, ErrDenied) {
				t.Fatalf("mode=%s kind=%s oow=%v: got err=%v, want ErrDenied", tc.mode, tc.kind, tc.outOfWorkspace, err)
			}
			if prompts.Load() != 0 {
				t.Fatalf("readonly mode must not prompt: prompts=%d", prompts.Load())
			}
			sum := col.Finalize(false)
			if sum.Denied != 1 {
				t.Fatalf("expected Denied receipt, got %+v", sum)
			}
			continue
		}

		if err != nil {
			t.Fatalf("mode=%s kind=%s oow=%v: unexpected err=%v", tc.mode, tc.kind, tc.outOfWorkspace, err)
		}
		if tc.wantPrompt && prompts.Load() != 1 {
			t.Fatalf("mode=%s kind=%s oow=%v: expected 1 prompt, got %d", tc.mode, tc.kind, tc.outOfWorkspace, prompts.Load())
		}
		if !tc.wantPrompt && prompts.Load() != 0 {
			t.Fatalf("mode=%s kind=%s oow=%v: expected 0 prompts, got %d", tc.mode, tc.kind, tc.outOfWorkspace, prompts.Load())
		}
		if tc.wantPrompt && !strings.HasPrefix(seenReqID, "act_") {
			t.Fatalf("expected monotonic RequestID, got %q", seenReqID)
		}
		if tc.wantPrompt && tc.kind.IsExec() && !strings.Contains(seenBoundary, "not an OS sandbox") {
			t.Fatalf("exec prompt missing sandbox boundary note: %q", seenBoundary)
		}
	}
}

func TestCheckDenyNilChannelCancelAndZeroSideEffects(t *testing.T) {
	// 1. Nil Decider fails closed with ErrNoChannel and marks receipt Denied.
	ctx, col := receipts.Start(context.Background(), receipts.Options{})
	engNoChan := &Engine{Mode: ModeMutating}
	rh := col.Attempt(receipts.KindFSWrite, true, "a.go")
	sideEffects := 0
	if err := engNoChan.Check(ctx, Action{Kind: ActionFSWrite, Target: "a.go"}, rh); !errors.Is(err, ErrNoChannel) {
		t.Fatalf("expected ErrNoChannel, got %v", err)
	} else {
		// Side effect not executed.
	}
	if sideEffects != 0 || col.Finalize(false).Denied != 1 {
		t.Fatalf("expected 0 side effects and 1 denied receipt")
	}

	// 2. Explicit DenyOnce returns ErrDenied and marks receipt Denied.
	ctx2, col2 := receipts.Start(context.Background(), receipts.Options{})
	engDeny := &Engine{
		Mode: ModeMutating,
		Decider: DeciderFunc(func(_ context.Context, _ Action) (Reply, error) {
			return Reply{Decision: DenyOnce, Reason: "not authorized"}, nil
		}),
	}
	rh2 := col2.Attempt(receipts.KindFSRemove, true, "USER_NOTES.md")
	if err := engDeny.Check(ctx2, Action{Kind: ActionFSDelete, Target: "USER_NOTES.md"}, rh2); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied, got %v", err)
	}
	if sum := col2.Finalize(false); sum.Denied != 1 || len(sum.MutatedPaths) != 0 {
		t.Fatalf("unexpected receipt summary on deny: %+v", sum)
	}

	// 3. Context timeout while waiting on Decider fails closed and marks receipt Denied.
	ctx3, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	ctx3, col3 := receipts.Start(ctx3, receipts.Options{})
	unblock := make(chan struct{})
	defer close(unblock)
	engSlow := &Engine{
		Mode: ModeMutating,
		Decider: DeciderFunc(func(_ context.Context, _ Action) (Reply, error) {
			<-unblock
			return Reply{Decision: AllowOnce}, nil
		}),
	}
	rh3 := col3.Attempt(receipts.KindExecRun, true, "rm")
	err := engSlow.Check(ctx3, Action{Kind: ActionExecRun, Target: "rm"}, rh3)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if sum := col3.Finalize(true); sum.Denied != 1 {
		t.Fatalf("expected 1 denied receipt on timeout, got %+v", sum)
	}
}

func TestPromptGateSingleUseAndStaleReplyRejection(t *testing.T) {
	gate := NewPromptGate(Action{RequestID: "act_1", Kind: ActionFSWrite, Target: "x.go"})

	if err := gate.Resolve(Reply{Decision: AllowOnce}); err != nil {
		t.Fatalf("first Resolve failed: %v", err)
	}
	if err := gate.Resolve(Reply{Decision: DenyOnce}); !errors.Is(err, ErrDuplicateReply) {
		t.Fatalf("second Resolve err = %v, want ErrDuplicateReply", err)
	}

	reply, err := gate.Wait(context.Background())
	if err != nil || reply.Decision != AllowOnce {
		t.Fatalf("Wait = (%+v, %v), want AllowOnce", reply, err)
	}

	// Canceled gate must reject late Resolve.
	gate2 := NewPromptGate(Action{RequestID: "act_2", Kind: ActionExecRun, Target: "go"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := gate2.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Wait err = %v", err)
	}
	if err := gate2.Resolve(Reply{Decision: AllowOnce}); !errors.Is(err, ErrDuplicateReply) {
		t.Fatalf("stale Resolve after cancel err = %v, want ErrDuplicateReply", err)
	}
}

func TestEngineRedactsSecretsAndUniqueConcurrentIDs(t *testing.T) {
	synth := "doro-synth-approval-secret-9988"
	scrubber := secrets.NewSecretScrubber(synth)

	var mu sync.Mutex
	seenIDs := make(map[string]struct{})
	eng := &Engine{
		Mode:     ModeAll,
		Redactor: scrubber,
		Decider: DeciderFunc(func(_ context.Context, act Action) (Reply, error) {
			if strings.Contains(act.Target, synth) || strings.Contains(act.Detail, synth) {
				return Reply{Decision: DenyOnce}, fmt.Errorf("secret leaked to confirmation prompt")
			}
			mu.Lock()
			if _, dup := seenIDs[act.RequestID]; dup {
				mu.Unlock()
				return Reply{Decision: DenyOnce}, fmt.Errorf("duplicate RequestID %s", act.RequestID)
			}
			seenIDs[act.RequestID] = struct{}{}
			mu.Unlock()
			return Reply{Decision: AllowOnce}, nil
		}),
	}

	ctx := WithEngine(context.Background(), eng)
	if FromContext(ctx) != eng {
		t.Fatal("FromContext did not return bound Engine")
	}

	const workers = 24
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			err := eng.Check(ctx, Action{
				Kind:   ActionExecRun,
				Target: fmt.Sprintf("deploy/%s/%d", synth, i),
				Detail: "args with " + synth,
			}, nil)
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Check error: %v", err)
	}
	if len(seenIDs) != workers {
		t.Fatalf("expected %d unique RequestIDs, got %d", workers, len(seenIDs))
	}
}
