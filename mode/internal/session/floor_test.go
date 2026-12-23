package session_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode/internal/modules"
	"github.com/klarkxy/doro/mode/internal/session"
)

func TestFloor_OuterAskWithMultiTurnNestedExecutionAndEvents(t *testing.T) {
	var (
		sess      *session.Session
		doroRes1  session.Result
		doroRes2  session.Result
		eventsMu  sync.Mutex
		turnEvts  []session.TurnEvent
	)

	askFn := session.NewFunc("ask", func(ctx context.Context, args []any) (any, error) {
		target := fmt.Sprint(args[0])
		return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: target}, func(childCtx context.Context) (any, error) {
			top, ok := sess.FloorTop()
			if !ok || top.Actor != target || top.Depth != 1 || !top.Borrowed || top.ActiveTurn {
				return nil, fmt.Errorf("unexpected idle borrowed top: %+v ok=%v", top, ok)
			}
			var err error
			doroRes1, err = sess.Submit(childCtx, session.Request{
				Actor: target,
				Code:  `const y = x * 2`,
			})
			if err != nil {
				return nil, err
			}
			doroRes2, err = sess.Submit(childCtx, session.Request{
				Actor: target,
				Code:  `y`,
			})
			if err != nil {
				return nil, err
			}
			return doroRes2.Value, nil
		})
	})

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("floor", map[string]any{"ask": askFn}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	var err error
	sess, err = session.New(session.Options{
		Modules: reg,
		OnTurnEvent: func(ev session.TurnEvent) {
			eventsMu.Lock()
			turnEvts = append(turnEvts, ev)
			eventsMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	outerRes, err := sess.Submit(context.Background(), session.Request{
		Actor: "user",
		Code: `
			const { ask } = require("floor");
			const x = 1;
			const ans = await ask("doro", "double x");
			x + ans
		`,
	})
	if err != nil {
		t.Fatalf("outer Submit failed: %v", err)
	}

	if outerRes.Status != session.StatusCompleted || !outerRes.HasResult || outerRes.Value != int64(3) {
		t.Fatalf("outerRes = %+v, want Value=3", outerRes)
	}
	if outerRes.TurnSeq != 1 || outerRes.Actor != "user" || outerRes.FloorDepth != 0 {
		t.Fatalf("outer metadata = seq:%d actor:%q depth:%d", outerRes.TurnSeq, outerRes.Actor, outerRes.FloorDepth)
	}
	if doroRes1.TurnSeq != 2 || doroRes1.Actor != "doro" || doroRes1.FloorDepth != 1 || doroRes1.HasResult {
		t.Fatalf("doroRes1 = %+v, want seq=2 actor=doro depth=1 HasResult=false", doroRes1)
	}
	if doroRes2.TurnSeq != 3 || doroRes2.Actor != "doro" || doroRes2.FloorDepth != 1 || doroRes2.Value != int64(2) {
		t.Fatalf("doroRes2 = %+v, want seq=3 actor=doro depth=1 Value=2", doroRes2)
	}
	if sess.FloorDepth() != 0 {
		t.Fatalf("FloorDepth after completion = %d, want 0", sess.FloorDepth())
	}

	// Verify OnTurnEvent recorded all 3 turns (start + end) with exact actor, TurnSeq, and FloorDepth.
	eventsMu.Lock()
	gotEvts := append([]session.TurnEvent(nil), turnEvts...)
	eventsMu.Unlock()
	if len(gotEvts) != 6 {
		t.Fatalf("expected 6 turn events, got %d: %+v", len(gotEvts), gotEvts)
	}
	type evtKey struct {
		kind  session.TurnEventKind
		seq   int64
		actor string
		depth int
	}
	var gotKeys []evtKey
	for _, ev := range gotEvts {
		gotKeys = append(gotKeys, evtKey{ev.Kind, ev.TurnSeq, ev.Actor, ev.FloorDepth})
	}
	wantKeys := []evtKey{
		{session.TurnEventStart, 1, "user", 0},
		{session.TurnEventStart, 2, "doro", 1},
		{session.TurnEventEnd, 2, "doro", 1},
		{session.TurnEventStart, 3, "doro", 1},
		{session.TurnEventEnd, 3, "doro", 1},
		{session.TurnEventEnd, 1, "user", 0},
	}
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("turn events = %+v\nwant:         %+v", gotKeys, wantKeys)
	}

	// Shared variables persist after nested ask unwinds.
	check, err := sess.Submit(context.Background(), session.Request{
		Actor: "user",
		Code:  `[x, y, ans]`,
	})
	if err != nil {
		t.Fatalf("check Submit failed: %v", err)
	}
	if !reflect.DeepEqual(check.Value, []any{int64(1), int64(2), int64(2)}) || check.TurnSeq != 4 {
		t.Fatalf("post-ask check = (%+v, %v)", check, err)
	}
}

func TestFloor_TwoLevelNestingUserDoroUser(t *testing.T) {
	var (
		sess   *session.Session
		depths []int
		actors []string
		seqs   []int64
	)
	record := func(r session.Result) {
		depths = append(depths, r.FloorDepth)
		actors = append(actors, r.Actor)
		seqs = append(seqs, r.TurnSeq)
	}

	userAsk := session.NewFunc("user.ask", func(ctx context.Context, _ []any) (any, error) {
		return sess.BorrowFloor(ctx, session.BorrowOptions{
			TargetActor:  "user",
			AllowReentry: true,
		}, func(childCtx context.Context) (any, error) {
			r, err := sess.Submit(childCtx, session.Request{
				Actor: "user",
				Code:  `const approved = (sharedBase === 10 && doroDraft === 20); sharedNote = "ok-from-user"; approved ? "yes" : "no"`,
			})
			if err != nil {
				return nil, err
			}
			record(r)
			return r.Value, nil
		})
	})

	doroAsk := session.NewFunc("doro.ask", func(ctx context.Context, _ []any) (any, error) {
		return sess.BorrowFloor(ctx, session.BorrowOptions{
			TargetActor: "doro",
		}, func(childCtx context.Context) (any, error) {
			r1, err := sess.Submit(childCtx, session.Request{
				Actor: "doro",
				Code: `
					const doroDraft = sharedBase * 2;
					const ok = await require("actors").userAsk("keep legacy?");
					ok
				`,
			})
			if err != nil {
				return nil, err
			}
			record(r1)

			r2, err := sess.Submit(childCtx, session.Request{
				Actor: "doro",
				Code:  `const finalVal = doroDraft + (approved ? 5 : 0); finalVal + ":" + sharedNote`,
			})
			if err != nil {
				return nil, err
			}
			record(r2)
			return r2.Value, nil
		})
	})

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("actors", map[string]any{
		"doroAsk": doroAsk,
		"userAsk": userAsk,
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	var err error
	sess, err = session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	outerRes, err := sess.Submit(context.Background(), session.Request{
		Actor: "user",
		Code: `
			let sharedNote = "";
			const sharedBase = 10;
			const reply = await require("actors").doroAsk("fix parser");
			({ reply, finalVal, approved, sharedNote })
		`,
	})
	if err != nil {
		t.Fatalf("outer Submit failed: %v", err)
	}
	record(outerRes)

	wantVal := map[string]any{
		"reply":      "25:ok-from-user",
		"finalVal":   int64(25),
		"approved":   true,
		"sharedNote": "ok-from-user",
	}
	if !reflect.DeepEqual(outerRes.Value, wantVal) {
		t.Fatalf("outerRes.Value = %#v, want %#v", outerRes.Value, wantVal)
	}
	if sess.FloorDepth() != 0 {
		t.Fatalf("FloorDepth = %d, want 0", sess.FloorDepth())
	}

	wantDepths := []int{2, 1, 1, 0}
	wantActors := []string{"user", "doro", "doro", "user"}
	wantSeqs := []int64{3, 2, 4, 1}
	if !reflect.DeepEqual(depths, wantDepths) || !reflect.DeepEqual(actors, wantActors) || !reflect.DeepEqual(seqs, wantSeqs) {
		t.Fatalf("unwind trace mismatch:\n depths=%v (want %v)\n actors=%v (want %v)\n seqs=%v (want %v)",
			depths, wantDepths, actors, wantActors, seqs, wantSeqs)
	}
}

func TestFloor_BusyCycleMaxDepthInputsAndLogIsolation(t *testing.T) {
	var (
		sess                 *session.Session
		doroTurn1, doroTurn2 session.Result
		nonTopBusyErr        error
		otherActorBusyErr    error
		concurrentTopBusyErr error
		selfCycleErr         error
		indirectCycleErr     error
		deepCycleErr         error
		emptyTargetErr       error
		nilFnErr             error
	)

	doroStarted := make(chan struct{})
	doroRelease := make(chan struct{})

	gateHold := session.NewFunc("gateHold", func(ctx context.Context, _ []any) (any, error) {
		close(doroStarted)
		select {
		case <-doroRelease:
			return "go", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	var runAsk func(ctx context.Context, target string, allowReentry bool) (any, error)
	runAsk = func(ctx context.Context, target string, allowReentry bool) (any, error) {
		top, _ := sess.FloorTop()
		res, err := sess.BorrowFloor(ctx, session.BorrowOptions{
			TargetActor:  target,
			AllowReentry: allowReentry,
		}, func(childCtx context.Context) (any, error) {
			switch target {
			case "doro":
				_, nonTopBusyErr = sess.Submit(context.Background(), session.Request{Actor: "user", Code: `1+1`})
				_, otherActorBusyErr = sess.Submit(context.Background(), session.Request{Actor: "rogue", Code: `1+1`})

				var wg sync.WaitGroup
				var err1 error
				wg.Add(1)
				go func() {
					defer wg.Done()
					doroTurn1, err1 = sess.Submit(childCtx, session.Request{
						Actor:  "doro",
						Inputs: map[string]any{"tag": "doro-in-1"},
						Code: `
							console.log("doro-1-before", inputs.tag);
							await require("sys").gateHold();
							console.log("doro-1-after", inputs.tag);
							"doro-r1"
						`,
					})
				}()

				waitCh(t, doroStarted, "doroStarted")
				_, concurrentTopBusyErr = sess.Submit(context.Background(), session.Request{Actor: "doro", Code: `999`})
				close(doroRelease)
				wg.Wait()
				if err1 != nil {
					return nil, err1
				}

				var err2 error
				doroTurn2, err2 = sess.Submit(childCtx, session.Request{
					Actor:  "doro",
					Inputs: map[string]any{"tag": "doro-in-2"},
					Code: `
						console.log("doro-2", inputs.tag);
						let selfMsg = "";
						try { await require("sys").askActor("doro"); } catch (e) { selfMsg = e.message; }
						const dsRes = await require("sys").askActor("ds");
						const reenterUser = await require("sys").askActor("user", true);
						({ selfMsg, dsRes, reenterUser })
					`,
				})
				if err2 != nil {
					return nil, err2
				}
				return doroTurn2.Value, nil

			case "ds":
				r, err := sess.Submit(childCtx, session.Request{
					Actor: "ds",
					Code: `
						let cyc = "";
						try { await require("sys").askActor("doro"); } catch (e) { cyc = e.message; }
						cyc
					`,
				})
				if err != nil {
					return nil, err
				}
				return r.Value, nil

			case "user":
				r, err := sess.Submit(childCtx, session.Request{
					Actor: "user",
					Code: `
						let cyc2 = "";
						try { await require("sys").askActor("doro"); } catch (e) { cyc2 = e.message; }
						cyc2
					`,
				})
				if err != nil {
					return nil, err
				}
				return r.Value, nil
			}
			return nil, fmt.Errorf("unknown target %q", target)
		})
		if errors.Is(err, session.ErrAskCycle) {
			switch {
			case top.Actor == "doro" && target == "doro":
				selfCycleErr = err
			case top.Actor == "ds" && target == "doro":
				indirectCycleErr = err
			case top.Actor == "user" && target == "doro" && top.Depth == 2:
				deepCycleErr = err
			}
		}
		return res, err
	}

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("sys", map[string]any{
		"gateHold": gateHold,
		"askActor": session.NewFunc("sys.askActor", func(ctx context.Context, args []any) (any, error) {
			return runAsk(ctx, fmt.Sprint(args[0]), len(args) > 1 && args[1] == true)
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	var err error
	sess, err = session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	// Borrowing when idle fails cleanly; empty TargetActor and nil fn fail with ErrInvalidInput.
	if _, idleErr := sess.BorrowFloor(context.Background(), session.BorrowOptions{TargetActor: "doro"}, func(context.Context) (any, error) {
		return nil, nil
	}); !errors.Is(idleErr, session.ErrBusy) {
		t.Fatalf("idle BorrowFloor err = %v, want ErrBusy", idleErr)
	}
	_, emptyTargetErr = sess.BorrowFloor(context.Background(), session.BorrowOptions{TargetActor: "   "}, func(context.Context) (any, error) {
		return nil, nil
	})
	_, nilFnErr = sess.BorrowFloor(context.Background(), session.BorrowOptions{TargetActor: "doro"}, nil)
	if !errors.Is(emptyTargetErr, session.ErrInvalidInput) || !errors.Is(nilFnErr, session.ErrInvalidInput) {
		t.Fatalf("invalid BorrowFloor errs: empty=%v nilFn=%v", emptyTargetErr, nilFnErr)
	}

	outerRes, err := sess.Submit(context.Background(), session.Request{
		Actor:  "user",
		Inputs: map[string]any{"tag": "outer-user-in"},
		Code: `
			console.log("outer-before", inputs.tag);
			const nested = await require("sys").askActor("doro");
			console.log("outer-after", inputs.tag);
			({ outerTag: inputs.tag, nested })
		`,
	})
	if err != nil {
		t.Fatalf("outer Submit failed: %v", err)
	}

	if !errors.Is(nonTopBusyErr, session.ErrBusy) || !errors.Is(otherActorBusyErr, session.ErrBusy) || !errors.Is(concurrentTopBusyErr, session.ErrBusy) {
		t.Fatalf("busy errors mismatch: nonTop=%v other=%v concurrentTop=%v", nonTopBusyErr, otherActorBusyErr, concurrentTopBusyErr)
	}
	if !errors.Is(selfCycleErr, session.ErrAskCycle) || !errors.Is(indirectCycleErr, session.ErrAskCycle) || !errors.Is(deepCycleErr, session.ErrAskCycle) {
		t.Fatalf("cycle errors mismatch: self=%v indirect=%v deep=%v", selfCycleErr, indirectCycleErr, deepCycleErr)
	}

	m := outerRes.Value.(map[string]any)
	if m["outerTag"] != "outer-user-in" {
		t.Fatalf("outerTag = %#v, want outer-user-in", m["outerTag"])
	}
	if outerRes.TurnSeq != 1 || doroTurn1.TurnSeq != 2 || doroTurn2.TurnSeq != 3 {
		t.Fatalf("monotonic seqs mismatch: outer=%d doro1=%d doro2=%d", outerRes.TurnSeq, doroTurn1.TurnSeq, doroTurn2.TurnSeq)
	}

	wantOuterLogs := []session.LogEntry{
		{Level: "log", Message: "outer-before outer-user-in"},
		{Level: "log", Message: "outer-after outer-user-in"},
	}
	wantDoro1Logs := []session.LogEntry{
		{Level: "log", Message: "doro-1-before doro-in-1"},
		{Level: "log", Message: "doro-1-after doro-in-1"},
	}
	wantDoro2Logs := []session.LogEntry{
		{Level: "log", Message: "doro-2 doro-in-2"},
	}
	if !reflect.DeepEqual(outerRes.Logs, wantOuterLogs) ||
		!reflect.DeepEqual(doroTurn1.Logs, wantDoro1Logs) ||
		!reflect.DeepEqual(doroTurn2.Logs, wantDoro2Logs) {
		t.Fatalf("console log attribution mismatch:\n outer=%+v\n doro1=%+v\n doro2=%+v",
			outerRes.Logs, doroTurn1.Logs, doroTurn2.Logs)
	}

	// Verify MaxFloorDepth cap returns ErrMaxFloorDepth.
	var sessCap *session.Session
	var depthCapErr error
	capReg := modules.NewStaticRegistry(nil)
	_ = capReg.RegisterNative("d", map[string]any{
		"ask": session.NewFunc("d.ask", func(ctx context.Context, args []any) (any, error) {
			nextActor := fmt.Sprint(args[0])
			res, bErr := sessCap.BorrowFloor(ctx, session.BorrowOptions{TargetActor: nextActor}, func(c context.Context) (any, error) {
				r, sErr := sessCap.Submit(c, session.Request{
					Actor: nextActor,
					Code:  `await require("d").ask("c")`,
				})
				if sErr != nil {
					return nil, sErr
				}
				return r.Value, nil
			})
			if errors.Is(bErr, session.ErrMaxFloorDepth) {
				depthCapErr = bErr
			}
			return res, bErr
		}),
	})
	sessCap, err = session.New(session.Options{Modules: capReg, MaxFloorDepth: 2})
	if err != nil {
		t.Fatalf("session.New cap: %v", err)
	}
	defer sessCap.Close()

	_, _ = sessCap.Submit(context.Background(), session.Request{
		Actor: "a",
		Code:  `await require("d").ask("b")`,
	})
	if !errors.Is(depthCapErr, session.ErrMaxFloorDepth) {
		t.Fatalf("expected ErrMaxFloorDepth at cap=2, got %v", depthCapErr)
	}
}

func TestFloor_InterruptRulesTopCascadeHardDestroyAndUnawaited(t *testing.T) {
	t.Run("InterruptTopSoftInterruptsInnerAndOuterCatches", func(t *testing.T) {
		var sess *session.Session
		innerStarted := make(chan struct{})
		var innerErr error

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"mark": session.NewSyncFunc("p.mark", func(context.Context, []any) (any, error) {
				close(innerStarted)
				return nil, nil
			}),
			"doroAsk": session.NewFunc("doro.ask", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
					_, innerErr = sess.Submit(c, session.Request{
						Actor: "doro",
						Code:  `const doroWrote = "saved"; require("p").mark(); while (true) {}`,
					})
					return nil, innerErr
				})
			}),
		})

		var err error
		sess, err = session.New(session.Options{Modules: reg, InterruptGrace: 100 * time.Millisecond})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		doneCh := make(chan session.Result, 1)
		errCh := make(chan error, 1)
		go func() {
			r, e := sess.Submit(context.Background(), session.Request{
				Actor: "user",
				Code: `
					let caught = "";
					try {
						await require("p").doroAsk("infinite");
					} catch (e) {
						caught = e.message;
					}
					({ caught, doroWrote })
				`,
			})
			doneCh <- r
			errCh <- e
		}()

		waitCh(t, innerStarted, "innerStarted")
		if !sess.InterruptTop() {
			t.Fatalf("InterruptTop returned false")
		}
		if e := <-errCh; e != nil {
			t.Fatalf("outer Submit should have caught rejection: %v", e)
		}
		outerRes := <-doneCh
		if !errors.Is(innerErr, session.ErrInterrupted) {
			t.Fatalf("innerErr = %v, want ErrInterrupted", innerErr)
		}
		m := outerRes.Value.(map[string]any)
		if !strings.Contains(fmt.Sprint(m["caught"]), "interrupted") || m["doroWrote"] != "saved" {
			t.Fatalf("outer catch result mismatch: %#v", m)
		}
		if sess.Closed() || sess.FloorDepth() != 0 {
			t.Fatalf("after InterruptTop: closed=%v depth=%d", sess.Closed(), sess.FloorDepth())
		}
	})

	t.Run("InterruptTopCancelsIdleBorrowedFrame", func(t *testing.T) {
		var sess *session.Session
		borrowed := make(chan struct{})
		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"ask": session.NewFunc("p.ask", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
					close(borrowed)
					<-c.Done()
					return nil, c.Err()
				})
			}),
		})

		var err error
		sess, err = session.New(session.Options{Modules: reg})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		resCh := make(chan session.Result, 1)
		errCh := make(chan error, 1)
		go func() {
			r, e := sess.Submit(context.Background(), session.Request{
				Actor: "user",
				Code: `
					let msg = "";
					try { await require("p").ask(); } catch (e) { msg = e.message; }
					msg
				`,
			})
			resCh <- r
			errCh <- e
		}()

		waitCh(t, borrowed, "idle borrowed frame")
		if !sess.InterruptTop() {
			t.Fatalf("InterruptTop on idle borrowed frame returned false")
		}
		if e := <-errCh; e != nil {
			t.Fatalf("outer Submit failed: %v", e)
		}
		r := <-resCh
		if !strings.Contains(fmt.Sprint(r.Value), "canceled") || sess.Closed() || sess.FloorDepth() != 0 {
			t.Fatalf("idle borrowed interrupt mismatch: res=%+v closed=%v depth=%d", r, sess.Closed(), sess.FloorDepth())
		}
	})

	t.Run("InterruptAllUnwindsTwoLevelStackAndPreservesSession", func(t *testing.T) {
		var sess *session.Session
		deepestEntered := make(chan struct{})
		var depth1Err, depth2Err error

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"mark": session.NewSyncFunc("p.mark", func(context.Context, []any) (any, error) {
				close(deepestEntered)
				return nil, nil
			}),
			"userAsk": session.NewFunc("user.ask", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "user", AllowReentry: true}, func(c context.Context) (any, error) {
					_, depth2Err = sess.Submit(c, session.Request{
						Actor: "user",
						Code:  `const deepest = "reached"; require("p").mark(); while (true) {}`,
					})
					return nil, depth2Err
				})
			}),
			"doroAsk": session.NewFunc("doro.ask", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
					_, depth1Err = sess.Submit(c, session.Request{
						Actor: "doro",
						Code:  `const middle = "mid"; await require("p").userAsk("confirm")`,
					})
					return nil, depth1Err
				})
			}),
		})

		var err error
		sess, err = session.New(session.Options{Modules: reg, InterruptGrace: 150 * time.Millisecond})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		outerErrCh := make(chan error, 1)
		go func() {
			_, e := sess.Submit(context.Background(), session.Request{
				Actor: "user",
				Code:  `const rootVar = "root"; await require("p").doroAsk("go")`,
			})
			outerErrCh <- e
		}()

		waitCh(t, deepestEntered, "deepestEntered")
		if sess.FloorDepth() != 3 {
			t.Fatalf("FloorDepth = %d, want 3", sess.FloorDepth())
		}
		if !sess.InterruptAll() {
			t.Fatalf("InterruptAll returned false")
		}

		outerErr := <-outerErrCh
		if !errors.Is(outerErr, session.ErrInterrupted) || !errors.Is(depth1Err, session.ErrInterrupted) || !errors.Is(depth2Err, session.ErrInterrupted) {
			t.Fatalf("unwind errors: outer=%v d1=%v d2=%v", outerErr, depth1Err, depth2Err)
		}
		if sess.Closed() || sess.FloorDepth() != 0 {
			t.Fatalf("after InterruptAll: closed=%v depth=%d", sess.Closed(), sess.FloorDepth())
		}

		check, err := sess.Submit(context.Background(), session.Request{
			Actor: "user",
			Code:  `[rootVar, middle, deepest]`,
		})
		if err != nil || !reflect.DeepEqual(check.Value, []any{"root", "mid", "reached"}) {
			t.Fatalf("post-unwind vars = (%+v, %v)", check, err)
		}
	})

	t.Run("HardDestroyUnblocksAllNestedFramesWithErrClosed", func(t *testing.T) {
		var sess *session.Session
		stuckEntered := make(chan struct{})
		stuckRelease := make(chan struct{})
		stuckFinished := make(chan struct{})
		var depth1Err error

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"hang": session.NewSyncFunc("p.hang", func(context.Context, []any) (any, error) {
				close(stuckEntered)
				defer close(stuckFinished)
				<-stuckRelease
				return nil, nil
			}),
			"doroAsk": session.NewFunc("doro.ask", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
					_, depth1Err = sess.Submit(c, session.Request{
						Actor: "doro",
						Code:  `require("p").hang()`,
					})
					return nil, depth1Err
				})
			}),
		})

		var err error
		sess, err = session.New(session.Options{Modules: reg, InterruptGrace: 50 * time.Millisecond})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		outerResCh := make(chan session.Result, 1)
		outerErrCh := make(chan error, 1)
		go func() {
			r, e := sess.Submit(context.Background(), session.Request{
				Actor: "user",
				Code:  `await require("p").doroAsk()`,
			})
			outerResCh <- r
			outerErrCh <- e
		}()

		waitCh(t, stuckEntered, "stuckEntered")
		sess.InterruptAll()

		outerErr := <-outerErrCh
		outerRes := <-outerResCh
		// Whichever frame's InterruptGrace timer expires first closes the session with ErrCanceled;
		// the other frame immediately unblocks with ErrClosed. Both observe SessionClosed: true.
		if (!errors.Is(outerErr, session.ErrClosed) && !errors.Is(outerErr, session.ErrCanceled)) || !outerRes.SessionClosed || !sess.Closed() {
			t.Fatalf("expected outer frame to unblock with ErrClosed/ErrCanceled + SessionClosed=true: res=%+v err=%v", outerRes, outerErr)
		}
		if !errors.Is(depth1Err, session.ErrCanceled) && !errors.Is(depth1Err, session.ErrClosed) {
			t.Fatalf("expected inner stuck frame ErrCanceled/ErrClosed, got %v", depth1Err)
		}
		if sess.FloorDepth() != 0 {
			t.Fatalf("FloorDepth = %d, want 0", sess.FloorDepth())
		}

		close(stuckRelease)
		waitCh(t, stuckFinished, "stuckFinished")
	})

	t.Run("UnawaitedAskStillUnwindsLIFO", func(t *testing.T) {
		var sess *session.Session
		childEntered := make(chan struct{})
		childExited := make(chan struct{})

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"doroAsk": session.NewFunc("doro.ask", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
					close(childEntered)
					defer close(childExited)
					<-c.Done()
					return nil, c.Err()
				})
			}),
		})

		var err error
		sess, err = session.New(session.Options{Modules: reg})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		res, err := sess.Submit(context.Background(), session.Request{
			Actor: "user",
			Code: `
				require("p").doroAsk("fire-and-forget");
				await new Promise(r => setTimeout(r, 20));
				"outer-done"
			`,
		})
		if err != nil || res.Value != "outer-done" {
			t.Fatalf("outer Submit = (%+v, %v), want outer-done", res, err)
		}
		waitCh(t, childEntered, "childEntered")
		waitCh(t, childExited, "childExited")
		if sess.FloorDepth() != 0 {
			t.Fatalf("FloorDepth = %d, want 0", sess.FloorDepth())
		}
	})
}

func TestFloor_ZeroGoroutineLeaks(t *testing.T) {
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for range 3 {
		var sess *session.Session
		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("f", map[string]any{
			"ask": session.NewFunc("f.ask", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
					r, err := sess.Submit(c, session.Request{
						Actor: "doro",
						Code:  `setTimeout(() => {}, 5000); counter_v = 2; counter_v`,
					})
					if err != nil {
						return nil, err
					}
					return r.Value, nil
				})
			}),
		})

		var err error
		sess, err = session.New(session.Options{Modules: reg, InterruptGrace: 80 * time.Millisecond})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}

		if _, err := sess.Submit(context.Background(), session.Request{
			Actor: "user",
			Code:  `var counter_v = 0; await require("f").ask()`,
		}); err != nil {
			t.Fatalf("nested Submit: %v", err)
		}
		_ = sess.Close()
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutine leak detected: baseline=%d current=%d", baseline, runtime.NumGoroutine())
}
