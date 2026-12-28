package verify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/verify/evidence"
)

func iRecordEvidence(t *testing.T, id, entry, expected string, actualFn func() string, sessionIDFn func() string, vmGenFn func() int) {
	t.Helper()
	t.Cleanup(func() {
		st := evidence.StatusPass
		if t.Failed() {
			st = evidence.StatusFail
		}
		var sid string
		if sessionIDFn != nil {
			sid = sessionIDFn()
		}
		var vmGen int
		if vmGenFn != nil {
			vmGen = vmGenFn()
		}
		evidence.Default().Record(evidence.Record{
			ID:           id,
			Layer:        evidence.LayerL0,
			Status:       st,
			Env:          evidence.EnvSnapshot{Entry: entry},
			SessionID:    sid,
			VMGeneration: vmGen,
			Expected:     expected,
			Actual:       actualFn(),
			ReproCommand: fmt.Sprintf("go test -race -count=1 ./verify -run '^TestVerify_%s$'", id),
		})
	})
}

func iWaitCh(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

// TestVerify_I01 verifies streaming cancel preserves window & variables
// using an in-process agent loop with deterministic channel barrier during model stream.
func TestVerify_I01(t *testing.T) {
	var (
		actual string
		sid    string
	)
	iRecordEvidence(t, "I01", "agent",
		"Canceling an in-flight model stream stops the turn cleanly (StopCanceled) while preserving the live window and JS variables",
		func() string { return actual },
		func() string { return sid },
		nil,
	)

	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()

	if _, err := sess.Submit(context.Background(), mode.Request{
		Code: `const keepVar = "survived-stream-cancel"; let counter = 7;`,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	streamEntered := make(chan struct{})
	var enterOnce sync.Once

	mockLLM := llm.NewMockClient(
		// Turn 1: emits partial stream delta, signals barrier, and blocks until ctx is canceled.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "partial-stream-output..."})
			enterOnce.Do(func() { close(streamEntered) })
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		},
		// Turn 2 (post-cancel): confirms loop & session remain completely usable.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "recovered"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "recovered", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	loop, err := agent.NewLoop(agent.Config{
		Client: mockLLM,
		Runner: agent.NewSessionRunner(sess),
	})
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	turnCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	type turnOut struct {
		res agent.TurnResult
		err error
	}
	done := make(chan turnOut, 1)
	go func() {
		r, e := loop.RunTurn(turnCtx, agent.TurnInput{UserMessage: "stream then cancel"}, nil)
		done <- turnOut{r, e}
	}()

	iWaitCh(t, streamEntered, "model stream barrier")
	cancel()

	out := <-done
	if out.err != nil {
		t.Fatalf("RunTurn returned unexpected hard err: %v", out.err)
	}
	if out.res.StopReason != agent.StopCanceled || out.res.SessionClosed || sess.Closed() {
		actual = fmt.Sprintf("stream cancel mismatch: res=%+v closed=%v", out.res, sess.Closed())
		t.Fatalf("stream cancel mismatch: res=%+v closed=%v", out.res, sess.Closed())
	}

	// Verify window & variables survived intact.
	rCheck, err := sess.Submit(context.Background(), mode.Request{Code: `[keepVar, counter]`})
	if err != nil || !reflect.DeepEqual(rCheck.Value, []any{"survived-stream-cancel", int64(7)}) {
		actual = fmt.Sprintf("variables lost after stream cancel: res=%+v err=%v", rCheck, err)
		t.Fatalf("variables lost: res=%+v err=%v", rCheck, err)
	}

	// Verify subsequent turn on the same loop succeeds.
	res2, err := loop.RunTurn(context.Background(), agent.TurnInput{UserMessage: "follow-up"}, nil)
	if err != nil || res2.StopReason != agent.StopCompleted || res2.FinalText != "recovered" {
		t.Fatalf("post-cancel RunTurn failed: res=%+v err=%v", res2, err)
	}

	actual = "stream canceled cleanly (StopCanceled, SessionClosed=false); keepVar & counter preserved; follow-up turn completed"
}

// TestVerify_I02 verifies infinite loop inside try { while(true){} } catch(e){} finally{}
// soft-interrupts without being swallowed and preserves live VM & variables.
func TestVerify_I02(t *testing.T) {
	var (
		actual string
		sid    string
	)
	iRecordEvidence(t, "I02", "mode",
		"try { while(true){} } catch{} finally{} soft-interrupts without being swallowed and preserves live VM & variables",
		func() string { return actual },
		func() string { return sid },
		nil,
	)

	enteredLoop := make(chan struct{})
	var once sync.Once
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"ready": mode.NewSyncFunc("probe.ready", func(context.Context, []any) (any, error) {
			once.Do(func() { close(enteredLoop) })
			return nil, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{
		Modules:        reg,
		InterruptGrace: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()

	if _, err := sess.Submit(context.Background(), mode.Request{
		Code: `const keep = "alive-i02"; let catchRan = false; let finallyRan = false;`,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-enteredLoop
		cancel()
	}()

	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			try {
				require("probe").ready();
				while (true) {}
			} catch (e) {
				catchRan = true;
			} finally {
				finallyRan = true;
			}
		`,
	})
	if !errors.Is(err, mode.ErrInterrupted) || !errors.Is(err, mode.ErrCanceled) {
		actual = fmt.Sprintf("expected ErrInterrupted+ErrCanceled, got %v", err)
		t.Fatalf("infinite loop err = %v", err)
	}
	if res.Status != mode.StatusInterrupted || res.SessionClosed || !res.StatePartial || sess.Closed() {
		actual = fmt.Sprintf("expected soft interrupt preserving VM, got res=%+v closed=%v", res, sess.Closed())
		t.Fatalf("soft interrupt mismatch: res=%+v closed=%v", res, sess.Closed())
	}

	// Verify catch and finally did NOT run, and live VM + variables survived!
	rCheck, err := sess.Submit(context.Background(), mode.Request{
		Code: `({ keep, catchRan, finallyRan })`,
	})
	if err != nil || !reflect.DeepEqual(rCheck.Value, map[string]any{"keep": "alive-i02", "catchRan": false, "finallyRan": false}) {
		actual = fmt.Sprintf("post-interrupt state mismatch: res=%+v err=%v", rCheck, err)
		t.Fatalf("post-interrupt check: res=%+v err=%v", rCheck, err)
	}

	actual = "StatusInterrupted (SessionClosed=false, StatePartial=true); catchRan=false, finallyRan=false, keep='alive-i02' preserved"
}

// TestVerify_I03 verifies soft-interrupt during top-level await cancels turn-scoped timers cleanly
// and never wakes late, while prior completed turn's legitimate timer survives.
func TestVerify_I03(t *testing.T) {
	var (
		actual string
		sid    string
	)
	iRecordEvidence(t, "I03", "mode",
		"Soft-interrupt during top-level await cancels turn-scoped setTimeout/setInterval cleanly without late wakeups while preserving prior turn timers",
		func() string { return actual },
		func() string { return sid },
		nil,
	)

	enteredAwait := make(chan struct{})
	priorFiredCh := make(chan struct{})
	var awaitOnce, priorOnce sync.Once
	var abortedHostHits atomic.Int32

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"awaitReady": mode.NewSyncFunc("probe.awaitReady", func(context.Context, []any) (any, error) {
			awaitOnce.Do(func() { close(enteredAwait) })
			return nil, nil
		}),
		"priorDone": mode.NewSyncFunc("probe.priorDone", func(context.Context, []any) (any, error) {
			priorOnce.Do(func() { close(priorFiredCh) })
			return nil, nil
		}),
		"abortedHit": mode.NewSyncFunc("probe.abortedHit", func(context.Context, []any) (any, error) {
			return abortedHostHits.Add(1), nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{
		Modules:        reg,
		InterruptGrace: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()

	// Turn 1: legitimate background timer that must survive Turn 2's soft interrupt.
	if _, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			var priorCount = 0;
			var abortedCount = 0;
			var afterAwaitRan = false;
			setTimeout(() => { priorCount++; require("probe").priorDone(); }, 25);
		`,
	}); err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	// Turn 2: arms turn-scoped setTimeout + setInterval, enters top-level await, and is soft-interrupted.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go func() {
		<-enteredAwait
		cancel2()
	}()

	res2, err := sess.Submit(ctx2, mode.Request{
		Code: `
			setTimeout(() => { abortedCount += 1; require("probe").abortedHit(); console.log("bad-to"); }, 20);
			setInterval(() => { abortedCount += 10; require("probe").abortedHit(); console.log("bad-iv"); }, 20);
			require("probe").awaitReady();
			await new Promise(() => {});
			afterAwaitRan = true;
		`,
	})
	if !errors.Is(err, mode.ErrInterrupted) || res2.SessionClosed || sess.Closed() {
		actual = fmt.Sprintf("turn 2 expected soft interrupt, got res=%+v err=%v", res2, err)
		t.Fatalf("turn 2: res=%+v err=%v", res2, err)
	}

	// Deterministically wait for Turn 1's legitimate timer to fire.
	iWaitCh(t, priorFiredCh, "Turn 1 legitimate timer")

	// Turn 3: wait one clean 50ms event-loop turn (> 20ms canceled timer delay) and inspect counters.
	res3, err := sess.Submit(context.Background(), mode.Request{
		Code: `await new Promise(r => setTimeout(r, 50)); ({ priorCount, abortedCount, afterAwaitRan })`,
	})
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	want := map[string]any{"priorCount": int64(1), "abortedCount": int64(0), "afterAwaitRan": false}
	if !reflect.DeepEqual(res3.Value, want) || abortedHostHits.Load() != 0 || len(res3.BackgroundLogs) != 0 {
		actual = fmt.Sprintf("timer cleanup failed: val=%#v hostHits=%d bgLogs=%+v", res3.Value, abortedHostHits.Load(), res3.BackgroundLogs)
		t.Fatalf("timer cleanup failed: val=%#v hostHits=%d bgLogs=%+v", res3.Value, abortedHostHits.Load(), res3.BackgroundLogs)
	}

	actual = "turn-scoped setTimeout/setInterval canceled cleanly (abortedCount=0, hostHits=0, bgLogs=0); prior turn timer survived (priorCount=1)"
}

// TestVerify_I04 verifies ordinary host errors and rejected promises ARE catchable in JS try/catch,
// contrasting with uncatchable soft interrupt.
func TestVerify_I04(t *testing.T) {
	var (
		actual string
		sid    string
	)
	iRecordEvidence(t, "I04", "mode",
		"Ordinary sync/async host errors are catchable in JS try/catch, whereas soft interrupts are NOT catchable",
		func() string { return actual },
		func() string { return sid },
		nil,
	)

	entered := make(chan struct{})
	var once sync.Once
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("faults", map[string]any{
		"syncErr": mode.NewSyncFunc("faults.syncErr", func(context.Context, []any) (any, error) {
			return nil, errors.New("ordinary-sync-failure")
		}),
		"asyncErr": mode.NewFunc("faults.asyncErr", func(context.Context, []any) (any, error) {
			return nil, errors.New("ordinary-async-failure")
		}),
		"ready": mode.NewSyncFunc("faults.ready", func(context.Context, []any) (any, error) {
			once.Do(func() { close(entered) })
			return nil, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()

	// 1. Ordinary sync host error and async rejected Promise ARE caught in JS try/catch.
	rCatch, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const f = require("faults");
			let syncCaught = "";
			let asyncCaught = "";
			try { f.syncErr(); } catch (e) { syncCaught = e.message; }
			try { await f.asyncErr(); } catch (e) { asyncCaught = e.message; }
			({ syncCaught, asyncCaught })
		`,
	})
	if err != nil || rCatch.Status != mode.StatusCompleted {
		t.Fatalf("ordinary catch turn failed: res=%+v err=%v", rCatch, err)
	}
	cm := rCatch.Value.(map[string]any)
	if !strings.Contains(fmt.Sprint(cm["syncCaught"]), "ordinary-sync-failure") ||
		!strings.Contains(fmt.Sprint(cm["asyncCaught"]), "ordinary-async-failure") {
		actual = fmt.Sprintf("ordinary host errors not caught: %#v", cm)
		t.Fatalf("ordinary catch mismatch: %#v", cm)
	}

	// 2. Contrast: soft interrupt inside try/catch is NOT catchable.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-entered
		cancel()
	}()
	_, err = sess.Submit(ctx, mode.Request{
		Code: `
			var intCaught = false;
			try {
				require("faults").ready();
				while (true) {}
			} catch (e) {
				intCaught = true;
			}
		`,
	})
	if !errors.Is(err, mode.ErrInterrupted) {
		t.Fatalf("expected ErrInterrupted, got %v", err)
	}
	rVerify, err := sess.Submit(context.Background(), mode.Request{Code: `intCaught`})
	if err != nil || rVerify.Value != false {
		actual = fmt.Sprintf("soft interrupt was caught! intCaught=%#v err=%v", rVerify.Value, err)
		t.Fatalf("soft interrupt caught: res=%+v err=%v", rVerify, err)
	}

	actual = "sync/async host errors caught in JS try/catch; contrast soft interrupt NOT caught (intCaught=false)"
}

// TestVerify_I05 verifies BOTH:
//
//	A. Blocked uninterruptible sync host call exceeding InterruptGrace triggers hard VM destroy,
//	   clears old heap, and rebuilds fresh VM generation preserving logical session history.
//	B. Second forced interrupt (Window.HardInterrupt) triggers hard VM destroy, clears old heap,
//	   and rebuilds fresh VM generation preserving logical session identity & public history.
func TestVerify_I05(t *testing.T) {
	var (
		actual string
		sid    string
		vmGen  int
	)
	iRecordEvidence(t, "I05", "host+window",
		"Stuck uninterruptible host call past InterruptGrace AND explicit HardInterrupt both destroy VM, clear old heap, and rebuild vm_generation+1 preserving logical session history",
		func() string { return actual },
		func() string { return sid },
		func() int { return vmGen },
	)

	// Part A: Stuck uninterruptible sync host call exceeding grace period under host.Manager.
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	releaseStuck := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseStuck)

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("stuck", map[string]any{
		"hang": mode.NewSyncFunc("stuck.hang", func(context.Context, []any) (any, error) {
			startOnce.Do(func() { close(started) })
			defer close(finished)
			<-release
			return "late", nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:     4,
		DisableReaper: true,
		ModeOptions: mode.Options{
			Modules:        reg,
			InterruptGrace: 60 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	key := host.SessionKey{Namespace: "i05", Name: "stuck-grace"}
	r1, err := mgr.Submit(context.Background(), key, mode.Request{Code: `const gen1Only = "secret-v1"; gen1Only`}, host.SubmitOptions{Participant: "user"})
	if err != nil || r1.VMGeneration != 1 {
		t.Fatalf("part A turn 1: res=%+v err=%v", r1, err)
	}
	sid = r1.SessionID

	ctxStuck, cancelStuck := context.WithCancel(context.Background())
	defer cancelStuck()
	go func() {
		<-started
		cancelStuck()
	}()

	rStuck, errStuck := mgr.Submit(ctxStuck, key, mode.Request{Code: `require("stuck").hang()`}, host.SubmitOptions{Participant: "user"})
	if !errors.Is(errStuck, mode.ErrCanceled) && !errors.Is(errStuck, mode.ErrClosed) {
		t.Fatalf("expected ErrCanceled/ErrClosed on stuck host call, got res=%+v err=%v", rStuck, errStuck)
	}
	if !rStuck.Result.SessionClosed || rStuck.State != host.StateArchived {
		t.Fatalf("expected hard VM destroy + StateArchived, got %+v", rStuck)
	}

	releaseStuck()
	iWaitCh(t, finished, "detached stuck sync goroutine exit")

	// Next turn wakes fresh VM generation 2, old heap cleared, logical session ID & history preserved!
	rRebuild, err := mgr.Submit(context.Background(), key, mode.Request{Code: `typeof gen1Only`}, host.SubmitOptions{
		WakePolicy:  host.WakeDirect,
		Participant: "user",
	})
	if err != nil || rRebuild.SessionID != sid || rRebuild.VMGeneration != 2 || rRebuild.Result.Value != "undefined" {
		actual = fmt.Sprintf("part A rebuild mismatch: res=%+v err=%v", rRebuild, err)
		t.Fatalf("part A rebuild: res=%+v err=%v", rRebuild, err)
	}
	vmGen = rRebuild.VMGeneration
	snapA, ok := mgr.Get(key)
	if !ok || len(snapA.History) < 2 {
		t.Fatalf("part A history lost after hard destroy: ok=%v len=%d", ok, len(snapA.History))
	}

	// Part B: Second forced interrupt (Window.HardInterrupt) with HostBridge rebuilds vm_generation+1 preserving history.
	loopEntered := make(chan struct{})
	var loopOnce sync.Once
	regB := mode.NewStaticRegistry(nil)
	_ = regB.RegisterNative("probe", map[string]any{
		"entered": mode.NewSyncFunc("probe.entered", func(context.Context, []any) (any, error) {
			loopOnce.Do(func() { close(loopEntered) })
			return nil, nil
		}),
	})

	keyB := host.SessionKey{Namespace: "i05", Name: "hard-interrupt"}
	bridge := window.NewHostBridge(keyB, mode.Options{Modules: regB})
	mgrB, err := host.NewManager(host.Config{
		MaxHotVMs:     4,
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
	})
	if err != nil {
		t.Fatalf("NewManager B: %v", err)
	}
	defer mgrB.Close()

	if _, err := mgrB.Acquire(context.Background(), keyB, host.AcquireOptions{}); err != nil {
		t.Fatalf("Acquire B: %v", err)
	}
	win, err := window.New(window.Config{
		HostBridge:         bridge,
		HostSessionControl: mgrB.SessionControl(keyB),
	})
	if err != nil {
		t.Fatalf("window.New B: %v", err)
	}
	defer win.Close()

	if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `const beforeHard = 123; beforeHard`}, nil); err != nil {
		t.Fatalf("win seed: %v", err)
	}

	hardDone := make(chan struct{})
	go func() {
		defer close(hardDone)
		_, _ = win.Submit(context.Background(), console.SubmitRequest{
			Actor: "user",
			Code:  `require("probe").entered(); while (true) {}`,
		}, nil)
	}()
	iWaitCh(t, loopEntered, "Part B infinite loop entered")
	if err := win.HardInterrupt(); err != nil {
		t.Fatalf("HardInterrupt: %v", err)
	}
	iWaitCh(t, hardDone, "Part B Submit exit after HardInterrupt")

	var postHard any
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `({ prev: typeof beforeHard, gen: session.status().vm_generation, histLen: session.history().length })`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			postHard = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("post HardInterrupt submit: %v", err)
	}
	pm := postHard.(map[string]any)
	if pm["prev"] != "undefined" || pm["gen"] != int64(2) || pm["histLen"].(int64) < 2 {
		actual = fmt.Sprintf("Part B rebuild mismatch: %#v", pm)
		t.Fatalf("Part B rebuild mismatch: %#v", pm)
	}

	actual = fmt.Sprintf("Part A(grace): vm_gen=2, gen1Only=undefined, histLen=%d; Part B(HardInterrupt): vm_gen=2, beforeHard=undefined, histLen=%v",
		len(snapA.History), pm["histLen"])
}

// TestVerify_I06 verifies nested ask child-frame independent cancel (outer frame catches rejected Promise)
// vs top-level cancel cascading LIFO across floor stack without swallowing.
func TestVerify_I06(t *testing.T) {
	var (
		actual string
		sid    string
	)
	iRecordEvidence(t, "I06", "mode",
		"InterruptTop cancels only child frame so outer catches rejection; InterruptAll cascades LIFO across 3-level floor stack without any try/catch swallowing",
		func() string { return actual },
		func() string { return sid },
		nil,
	)

	// Part A: Child-frame independent cancel via InterruptTop -> outer catches rejected Promise.
	t.Run("ChildIndependentCancelOuterCatches", func(t *testing.T) {
		var sess *mode.Session
		innerStarted := make(chan struct{})
		var innerOnce sync.Once
		var innerErr error

		reg := mode.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"mark": mode.NewSyncFunc("p.mark", func(context.Context, []any) (any, error) {
				innerOnce.Do(func() { close(innerStarted) })
				return nil, nil
			}),
			"doroAsk": mode.NewFunc("doro.ask", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
					_, innerErr = sess.Submit(c, mode.Request{
						Actor: "doro",
						Code:  `const doroSaved = "kept"; require("p").mark(); while (true) {}`,
					})
					return nil, innerErr
				})
			}),
		})

		var err error
		sess, err = mode.New(mode.Options{Modules: reg, InterruptGrace: 150 * time.Millisecond})
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()
		sid = sess.ID()

		resCh := make(chan mode.Result, 1)
		errCh := make(chan error, 1)
		go func() {
			r, e := sess.Submit(context.Background(), mode.Request{
				Actor: "user",
				Code: `
					let caught = "";
					try { await require("p").doroAsk(); } catch (e) { caught = e.message; }
					({ caught, doroSaved })
				`,
			})
			resCh <- r
			errCh <- e
		}()

		iWaitCh(t, innerStarted, "Part A innerStarted")
		if !sess.InterruptTop() {
			t.Fatalf("InterruptTop returned false")
		}
		if e := <-errCh; e != nil {
			t.Fatalf("outer should have caught child rejection: %v", e)
		}
		outerRes := <-resCh
		if !errors.Is(innerErr, mode.ErrInterrupted) {
			t.Fatalf("innerErr = %v, want ErrInterrupted", innerErr)
		}
		m := outerRes.Value.(map[string]any)
		if !strings.Contains(fmt.Sprint(m["caught"]), "interrupted") || m["doroSaved"] != "kept" || sess.FloorDepth() != 0 {
			t.Fatalf("Part A mismatch: %#v depth=%d", m, sess.FloorDepth())
		}
	})

	// Part B: Top-level cancel cascading LIFO across 3-level stack (user -> doro -> user) without swallowing!
	var sess *mode.Session
	deepestEntered := make(chan struct{})
	var deepOnce sync.Once
	var (
		unwindMu    sync.Mutex
		unwindOrder []int
		depth1Err   error
		depth2Err   error
	)
	recordUnwind := func(d int) {
		unwindMu.Lock()
		unwindOrder = append(unwindOrder, d)
		unwindMu.Unlock()
	}

	reg := mode.NewStaticRegistry(nil)
	_ = reg.RegisterNative("p", map[string]any{
		"mark": mode.NewSyncFunc("p.mark", func(context.Context, []any) (any, error) {
			deepOnce.Do(func() { close(deepestEntered) })
			return nil, nil
		}),
		"userAsk": mode.NewFunc("user.ask", func(ctx context.Context, _ []any) (any, error) {
			return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "user"}, func(c context.Context) (any, error) {
				defer recordUnwind(2)
				_, depth2Err = sess.Submit(c, mode.Request{
					Actor: "user",
					Code:  `try { require("p").mark(); while (true) {} } catch (e) { swallowed[2] = true; }`,
				})
				return nil, depth2Err
			})
		}),
		"doroAsk": mode.NewFunc("doro.ask", func(ctx context.Context, _ []any) (any, error) {
			return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
				defer recordUnwind(1)
				_, depth1Err = sess.Submit(c, mode.Request{
					Actor: "doro",
					Code:  `try { await require("p").userAsk(); } catch (e) { swallowed[1] = true; }`,
				})
				return nil, depth1Err
			})
		}),
	})

	var err error
	sess, err = mode.New(mode.Options{
		Modules:         reg,
		ReentrantActors: []string{"user"},
		InterruptGrace:  150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("mode.New cascade: %v", err)
	}
	defer sess.Close()
	if sid == "" {
		sid = sess.ID()
	}

	if _, err := sess.Submit(context.Background(), mode.Request{
		Actor: "user",
		Code:  `var swallowed = [false, false, false];`,
	}); err != nil {
		t.Fatalf("seed swallowed: %v", err)
	}

	outerErrCh := make(chan error, 1)
	go func() {
		_, e := sess.Submit(context.Background(), mode.Request{
			Actor: "user",
			Code:  `try { await require("p").doroAsk(); } catch (e) { swallowed[0] = true; }`,
		})
		recordUnwind(0)
		outerErrCh <- e
	}()

	iWaitCh(t, deepestEntered, "Part B deepestEntered")
	if sess.FloorDepth() != 3 {
		t.Fatalf("FloorDepth = %d, want 3", sess.FloorDepth())
	}
	if !sess.InterruptAll() {
		t.Fatalf("InterruptAll returned false")
	}

	outerErr := <-outerErrCh
	if !errors.Is(outerErr, mode.ErrInterrupted) || !errors.Is(depth1Err, mode.ErrInterrupted) || !errors.Is(depth2Err, mode.ErrInterrupted) {
		actual = fmt.Sprintf("cascade errors mismatch: outer=%v d1=%v d2=%v", outerErr, depth1Err, depth2Err)
		t.Fatalf("cascade errors: outer=%v d1=%v d2=%v", outerErr, depth1Err, depth2Err)
	}

	unwindMu.Lock()
	gotOrder := append([]int(nil), unwindOrder...)
	unwindMu.Unlock()
	if !reflect.DeepEqual(gotOrder, []int{2, 1, 0}) {
		actual = fmt.Sprintf("unwind order = %v, want LIFO [2 1 0]", gotOrder)
		t.Fatalf("unwind order = %v, want [2 1 0]", gotOrder)
	}

	rSwallowed, err := sess.Submit(context.Background(), mode.Request{Actor: "user", Code: `swallowed`})
	if err != nil || !reflect.DeepEqual(rSwallowed.Value, []any{false, false, false}) {
		actual = fmt.Sprintf("cascade interrupt swallowed: %#v (err=%v)", rSwallowed.Value, err)
		t.Fatalf("cascade swallowed: res=%+v err=%v", rSwallowed, err)
	}

	actual = "InterruptTop allowed outer catch; InterruptAll unwound LIFO [2,1,0] with zero swallowing [false,false,false] and preserved session"
}

// TestVerify_I07 verifies:
//
//	A. Abandoned Promise from interrupted turn never resurrects in next turn.
//	B. Interrupting $/exec terminates the entire process tree including grandchild.
func TestVerify_I07(t *testing.T) {
	var (
		actual string
		sid    string
	)
	iRecordEvidence(t, "I07", "mode+preset",
		"Abandoned Promise from interrupted turn cannot resurrect in next turn; interrupting $/exec terminates entire OS process tree including grandchild",
		func() string { return actual },
		func() string { return sid },
		nil,
	)

	// Part A: Abandoned Promise isolation.
	entered := make(chan struct{})
	var once sync.Once
	reg := mode.NewStaticRegistry(nil)
	_ = reg.RegisterNative("probe", map[string]any{
		"ready": mode.NewSyncFunc("probe.ready", func(context.Context, []any) (any, error) {
			once.Do(func() { close(entered) })
			return nil, nil
		}),
	})

	sess, err := mode.New(mode.Options{Modules: reg, InterruptGrace: 150 * time.Millisecond})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	go func() {
		<-entered
		cancel1()
	}()
	_, err = sess.Submit(ctx1, mode.Request{
		Code: `
			var zombieRan = false;
			const p = new Promise(r => { globalThis.zombieRes = r; });
			require("probe").ready();
			await p;
			zombieRan = true;
		`,
	})
	if !errors.Is(err, mode.ErrInterrupted) || sess.Closed() {
		t.Fatalf("Part A expected soft interrupt, got %v (closed=%v)", err, sess.Closed())
	}

	rNext, err := sess.Submit(context.Background(), mode.Request{
		Code: `globalThis.zombieRes("wake"); await Promise.resolve(); await Promise.resolve(); zombieRan`,
	})
	if err != nil || rNext.Value != false {
		actual = fmt.Sprintf("abandoned Promise resurrected! val=%#v err=%v", rNext.Value, err)
		t.Fatalf("abandoned Promise resurrected: res=%+v err=%v", rNext, err)
	}

	// Part B: Interrupting $/exec terminates entire process tree including grandchild.
	wsDir := t.TempDir()
	helperExe := iBuildGrandchildHelper(t, wsDir)
	pidFile := filepath.Join(wsDir, "grandchild.pid")

	pReg := preset.NewRegistry()
	if err := pReg.Register(preset.NewCodingPreset()); err != nil {
		t.Fatalf("register coding preset: %v", err)
	}
	buildRes, err := pReg.Build(context.Background(), []string{preset.CodingPresetName}, preset.ApplyOptions{
		WorkDir:   wsDir,
		TrustMode: true,
	}, nil)
	if err != nil {
		t.Fatalf("preset.Build: %v", err)
	}
	defer buildRes.Close()

	execSess, err := mode.New(mode.Options{Modules: buildRes.Registry})
	if err != nil {
		t.Fatalf("mode.New execSess: %v", err)
	}
	defer execSess.Close()
	if err := preset.BootstrapCodingSession(context.Background(), execSess); err != nil {
		t.Fatalf("BootstrapCodingSession: %v", err)
	}

	execCtx, cancelExec := context.WithCancel(context.Background())
	defer cancelExec()
	execDone := make(chan error, 1)
	go func() {
		_, e := execSess.Submit(execCtx, mode.Request{
			Code: "await $`${inputs.exe} spawn ${inputs.pidFile}`",
			Inputs: map[string]any{
				"exe":     helperExe,
				"pidFile": pidFile,
			},
		})
		execDone <- e
	}()

	// Wait for child process to spawn grandchild and write its PID file.
	var grandchildPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, rerr := os.ReadFile(pidFile); rerr == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 0 {
				grandchildPID = pid
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if grandchildPID <= 0 {
		cancelExec()
		err := <-execDone
		_ = err
		actual = "grandchild PID file was never written"
		t.Fatalf("grandchild PID file was never written")
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(grandchildPID); err == nil && p != nil {
			_ = p.Kill()
		}
	})

	// Confirm grandchild is alive before cancellation.
	if !iIsProcessAlive(grandchildPID) {
		cancelExec()
		err := <-execDone
		_ = err
		actual = fmt.Sprintf("grandchild pid %d not alive before cancel", grandchildPID)
		t.Fatalf("grandchild pid %d not alive before cancel", grandchildPID)
	}

	// Cancel execution context -> must terminate BOTH child and grandchild!
	cancelExec()
	select {
	case err := <-execDone:
		_ = err
	case <-time.After(5 * time.Second):
		actual = "$/exec did not exit promptly after cancel"
		t.Fatalf("$/exec did not exit promptly after cancel")
	}

	// Verify grandchild is terminated.
	dead := false
	deadDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadDeadline) {
		if !iIsProcessAlive(grandchildPID) {
			dead = true
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !dead {
		actual = fmt.Sprintf("grandchild pid %d survived $/exec cancellation", grandchildPID)
		t.Fatalf("grandchild pid %d survived $/exec cancellation!", grandchildPID)
	}

	actual = fmt.Sprintf("abandoned Promise isolated (zombieRan=false); $/exec cancel terminated process tree including grandchild pid=%d", grandchildPID)
}

func iBuildGrandchildHelper(t *testing.T, dir string) string {
	t.Helper()
	src := `package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "spawn":
		if len(os.Args) < 3 {
			os.Exit(2)
		}
		exe, err := os.Executable()
		if err != nil {
			os.Exit(1)
		}
		child := exec.Command(exe, "grandchild")
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		tmp := os.Args[2] + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
			_ = child.Process.Kill()
			os.Exit(1)
		}
		if err := os.Rename(tmp, os.Args[2]); err != nil {
			_ = child.Process.Kill()
			os.Exit(1)
		}
		_ = child.Wait()
	case "grandchild":
		time.Sleep(60 * time.Second)
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/i07helper\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	binName := "i07helper"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(dir, binName)
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build helper failed: %v\n%s", err, string(out))
	}
	return binPath
}

func iIsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH", "/FO", "CSV").Output()
		if err != nil {
			return false
		}
		return strings.Contains(string(out), fmt.Sprintf(`"%d"`, pid))
	}
	err := exec.Command("sh", "-c", fmt.Sprintf("kill -0 %d 2>/dev/null", pid)).Run()
	return err == nil
}

// TestVerify_I08 verifies concurrent non-floor-top submission to same window returns ErrBusy
// (coordinated via deterministic barrier, testing both mode.Session floor stack and window.Window).
func TestVerify_I08(t *testing.T) {
	var (
		actual string
		sid    string
	)
	iRecordEvidence(t, "I08", "mode+window",
		"Concurrent non-floor-top submissions on both mode.Session (flat & nested floor stack) and window.Window immediately return ErrBusy while original turn completes cleanly",
		func() string { return actual },
		func() string { return sid },
		nil,
	)

	// Part A: mode.Session nested floor stack (user -> doro) rejects non-floor-top user, rogue actor, and concurrent doro with ErrBusy.
	var (
		sess                 *mode.Session
		nonTopUserBusyErr    error
		rogueActorBusyErr    error
		concurrentTopBusyErr error
	)
	doroStarted := make(chan struct{})
	doroRelease := make(chan struct{})
	var doroOnce sync.Once

	reg := mode.NewStaticRegistry(nil)
	_ = reg.RegisterNative("sys", map[string]any{
		"hold": mode.NewFunc("sys.hold", func(ctx context.Context, _ []any) (any, error) {
			doroOnce.Do(func() { close(doroStarted) })
			select {
			case <-doroRelease:
				return "doro-finished", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
		"askDoro": mode.NewFunc("sys.askDoro", func(ctx context.Context, _ []any) (any, error) {
			return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "doro"}, func(childCtx context.Context) (any, error) {
				// While doro is idle floor-top, non-floor-top actors must get ErrBusy.
				_, nonTopUserBusyErr = sess.Submit(context.Background(), mode.Request{Actor: "user", Code: `1+1`})
				_, rogueActorBusyErr = sess.Submit(context.Background(), mode.Request{Actor: "rogue", Code: `1+1`})

				var doroRes mode.Result
				var doroErr error
				var wg sync.WaitGroup
				wg.Add(1)
				go func() {
					defer wg.Done()
					doroRes, doroErr = sess.Submit(childCtx, mode.Request{
						Actor: "doro",
						Code:  `await require("sys").hold()`,
					})
				}()

				iWaitCh(t, doroStarted, "doro hold entered")
				// Concurrent submit even from floor-top actor must get ErrBusy.
				_, concurrentTopBusyErr = sess.Submit(context.Background(), mode.Request{Actor: "doro", Code: `999`})
				close(doroRelease)
				wg.Wait()
				if doroErr != nil {
					return nil, doroErr
				}
				return doroRes.Value, nil
			})
		}),
	})

	var err error
	sess, err = mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	sid = sess.ID()

	res, err := sess.Submit(context.Background(), mode.Request{
		Actor: "user",
		Code:  `await require("sys").askDoro()`,
	})
	if err != nil || res.Value != "doro-finished" {
		t.Fatalf("Part A outer submit: res=%+v err=%v", res, err)
	}
	if !errors.Is(nonTopUserBusyErr, mode.ErrBusy) || !errors.Is(rogueActorBusyErr, mode.ErrBusy) || !errors.Is(concurrentTopBusyErr, mode.ErrBusy) {
		actual = fmt.Sprintf("Part A busy errors mismatch: nonTop=%v rogue=%v concTop=%v", nonTopUserBusyErr, rogueActorBusyErr, concurrentTopBusyErr)
		t.Fatalf("Part A busy errors: nonTop=%v rogue=%v concTop=%v", nonTopUserBusyErr, rogueActorBusyErr, concurrentTopBusyErr)
	}

	// Part B: window.Window concurrent top-level Submit returns mode.ErrBusy while active turn is blocked at barrier.
	winStarted := make(chan struct{})
	winRelease := make(chan struct{})
	var winOnce sync.Once
	regWin := mode.NewStaticRegistry(nil)
	_ = regWin.RegisterNative("gate", map[string]any{
		"hold": mode.NewFunc("gate.hold", func(ctx context.Context, _ []any) (any, error) {
			winOnce.Do(func() { close(winStarted) })
			select {
			case <-winRelease:
				return "win-ok", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	})

	win, err := window.New(window.Config{
		ModeOptions: mode.Options{Modules: regWin},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	firstDone := make(chan error, 1)
	go func() {
		_, e := win.Submit(context.Background(), console.SubmitRequest{
			Actor: "user",
			Code:  `await require("gate").hold()`,
		}, nil)
		firstDone <- e
	}()
	iWaitCh(t, winStarted, "window barrier entered")

	_, winBusyErr := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `1 + 1`}, nil)
	close(winRelease)
	if err := <-firstDone; err != nil {
		t.Fatalf("window first turn failed: %v", err)
	}
	if !errors.Is(winBusyErr, mode.ErrBusy) {
		actual = fmt.Sprintf("window concurrent submit expected ErrBusy, got %v", winBusyErr)
		t.Fatalf("window concurrent submit: err=%v", winBusyErr)
	}

	actual = "mode.Session rejected non-top user, rogue actor, and concurrent top with ErrBusy; window.Window rejected concurrent Submit with ErrBusy while active turns completed cleanly"
}
