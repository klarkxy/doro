package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode/internal/modules"
	"github.com/klarkxy/doro/mode/internal/session"
)

func TestFloor_OuterAskWithMultiTurnNestedExecutionAndEvents(t *testing.T) {
	var (
		sess     *session.Session
		doroRes1 session.Result
		doroRes2 session.Result
		eventsMu sync.Mutex
		turnEvts []session.TurnEvent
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
			TargetActor: "user",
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
	sess, err = session.New(session.Options{
		Modules:         reg,
		ReentrantActors: []string{"user"},
	})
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

	runAsk := func(ctx context.Context, target string) (any, error) {
		top, _ := sess.FloorTop()
		res, err := sess.BorrowFloor(ctx, session.BorrowOptions{
			TargetActor: target,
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
						const reenterUser = await require("sys").askActor("user");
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
			return runAsk(ctx, fmt.Sprint(args[0]))
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	var err error
	sess, err = session.New(session.Options{
		Modules:         reg,
		ReentrantActors: []string{"user"},
	})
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
				return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "user"}, func(c context.Context) (any, error) {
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
		sess, err = session.New(session.Options{
			Modules:         reg,
			ReentrantActors: []string{"user"},
			InterruptGrace:  150 * time.Millisecond,
		})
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
		depth1Done := make(chan struct{})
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
					defer close(depth1Done)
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
		waitCh(t, depth1Done, "depth1Done")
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

func TestFloor_ConcurrentSiblingAsksReturnBusy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second string
	}{
		{name: "DifferentActors", second: "ds"},
		{name: "SameActor", second: "doro"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sess *session.Session
			doroRunning := make(chan struct{})
			doroRelease := make(chan struct{})
			secondTried := make(chan struct{})
			var secondErr error

			reg := modules.NewStaticRegistry(nil)
			_ = reg.RegisterNative("p", map[string]any{
				"hold": session.NewFunc("p.hold", func(ctx context.Context, _ []any) (any, error) {
					close(doroRunning)
					select {
					case <-doroRelease:
						return "doro-ok", nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}),
				"askFirst": session.NewFunc("p.askFirst", func(ctx context.Context, _ []any) (any, error) {
					return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
						r, err := sess.Submit(c, session.Request{
							Actor: "doro",
							Code:  `await require("p").hold()`,
						})
						if err != nil {
							return nil, err
						}
						return r.Value, nil
					})
				}),
				"askSecond": session.NewFunc("p.askSecond", func(ctx context.Context, _ []any) (any, error) {
					<-doroRunning
					defer close(secondTried)
					_, secondErr = sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: tc.second}, func(c context.Context) (any, error) {
						return "should-never-run", nil
					})
					return nil, secondErr
				}),
			})

			var err error
			sess, err = session.New(session.Options{Modules: reg})
			if err != nil {
				t.Fatalf("session.New: %v", err)
			}
			defer sess.Close()

			go func() {
				<-secondTried
				close(doroRelease)
			}()

			res, err := sess.Submit(context.Background(), session.Request{
				Actor: "user",
				Code: `
					const p1 = require("p").askFirst();
					const p2 = require("p").askSecond().then(v => ({ ok: v }), e => ({ err: e.message }));
					const [r1, r2] = await Promise.all([p1, p2]);
					({ r1, r2 })
				`,
			})
			if err != nil {
				t.Fatalf("outer Submit failed: %v", err)
			}
			if !errors.Is(secondErr, session.ErrBusy) || errors.Is(secondErr, session.ErrAskCycle) {
				t.Fatalf("second sibling ask err = %v, want ErrBusy (not ErrAskCycle)", secondErr)
			}
			m := res.Value.(map[string]any)
			if m["r1"] != "doro-ok" {
				t.Fatalf("first sibling result = %#v, want doro-ok", m["r1"])
			}
		})
	}
}

func TestFloor_StuckBorrowCallbackBoundedByGraceAndCloseWakes(t *testing.T) {
	var sess *session.Session
	entered := make(chan struct{})
	release := make(chan struct{})
	callbackDone := make(chan struct{})

	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("p", map[string]any{
		"stuckAsk": session.NewFunc("p.stuckAsk", func(ctx context.Context, _ []any) (any, error) {
			return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
				defer close(callbackDone)
				close(entered)
				<-release
				return nil, c.Err()
			})
		}),
	})

	var err error
	sess, err = session.New(session.Options{
		Modules:        reg,
		InterruptGrace: 60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	outerErrCh := make(chan error, 1)
	go func() {
		_, e := sess.Submit(context.Background(), session.Request{
			Actor: "user",
			Code:  `await require("p").stuckAsk()`,
		})
		outerErrCh <- e
	}()

	waitCh(t, entered, "stuck callback entered")
	sess.InterruptAll()

	select {
	case outerErr := <-outerErrCh:
		if !errors.Is(outerErr, session.ErrInterrupted) {
			t.Fatalf("outerErr = %v, want ErrInterrupted", outerErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("outer Submit hung on stuck BorrowFloor callback")
	}

	if sess.FloorDepth() != 0 {
		t.Fatalf("FloorDepth = %d, want 0 after grace detach", sess.FloorDepth())
	}
	if _, ok := sess.FloorTop(); ok {
		t.Fatalf("FloorTop should be empty after detach")
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Late return of the detached callback must be a clean, idempotent no-op.
	close(release)
	waitCh(t, callbackDone, "late stuck callback exit")
	if sess.FloorDepth() != 0 {
		t.Fatalf("FloorDepth after late callback exit = %d, want 0", sess.FloorDepth())
	}
}

func TestFloor_ActorNormalizationSyncHostRejectionAndClosingFrame(t *testing.T) {
	t.Run("TrimSpaceNormalization", func(t *testing.T) {
		var sess *session.Session
		var selfCycleErr error

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"ask": session.NewFunc("p.ask", func(ctx context.Context, args []any) (any, error) {
				target := fmt.Sprint(args[0])
				res, err := sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: target}, func(c context.Context) (any, error) {
					r, sErr := sess.Submit(c, session.Request{
						Actor: target,
						Code:  `10 + 5`,
					})
					if sErr != nil {
						return nil, sErr
					}
					return r.Value, nil
				})
				if errors.Is(err, session.ErrAskCycle) {
					selfCycleErr = err
				}
				return res, err
			}),
		})

		var err error
		sess, err = session.New(session.Options{Modules: reg})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		res, err := sess.Submit(context.Background(), session.Request{
			Actor: " user ",
			Code: `
				const v = await require("p").ask(" doro ");
				let selfErr = "";
				try { await require("p").ask("user"); } catch (e) { selfErr = e.message; }
				({ v, selfErr })
			`,
		})
		if err != nil {
			t.Fatalf("Submit failed: %v", err)
		}
		if res.Actor != "user" {
			t.Fatalf("normalized res.Actor = %q, want user", res.Actor)
		}
		if !errors.Is(selfCycleErr, session.ErrAskCycle) {
			t.Fatalf("expected normalized self-ask cycle error, got %v", selfCycleErr)
		}
		m := res.Value.(map[string]any)
		if m["v"] != int64(15) {
			t.Fatalf("nested trimmed actor result = %#v, want 15", m["v"])
		}
	})

	t.Run("SyncHostFuncRejectedWithoutDeadlock", func(t *testing.T) {
		var sess *session.Session
		var borrowErr, submitErr error
		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"syncBorrow": session.NewSyncFunc("p.syncBorrow", func(ctx context.Context, _ []any) (any, error) {
				_, borrowErr = sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
					return nil, nil
				})
				_, submitErr = sess.Submit(ctx, session.Request{Actor: "doro", Code: `1`})
				return "done", nil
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
			Code:  `require("p").syncBorrow()`,
		})
		if err != nil || res.Value != "done" {
			t.Fatalf("sync host rejection test = (%+v, %v)", res, err)
		}
		if !errors.Is(borrowErr, session.ErrInvalidInput) || !errors.Is(submitErr, session.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput from Sync HostFunc: borrow=%v submit=%v", borrowErr, submitErr)
		}
	})

	t.Run("ClosingBorrowedFrameRejectsSubmit", func(t *testing.T) {
		var sess *session.Session
		borrowed := make(chan struct{})
		sawCancel := make(chan struct{})
		allowReturn := make(chan struct{})

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"ask": session.NewFunc("p.ask", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
					close(borrowed)
					<-c.Done()
					close(sawCancel)
					<-allowReturn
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

		outerDone := make(chan error, 1)
		go func() {
			_, e := sess.Submit(context.Background(), session.Request{
				Actor: "user",
				Code:  `try { await require("p").ask(); } catch (e) {} "ok"`,
			})
			outerDone <- e
		}()

		waitCh(t, borrowed, "borrowed")
		if !sess.InterruptTop() {
			t.Fatalf("InterruptTop returned false")
		}
		waitCh(t, sawCancel, "sawCancel")

		_, lateErr := sess.Submit(context.Background(), session.Request{
			Actor: "doro",
			Code:  `globalThis.ranAfterInterrupt = true; 42`,
		})
		if !errors.Is(lateErr, session.ErrBusy) {
			t.Fatalf("Submit on canceled closing borrowed frame = %v, want ErrBusy", lateErr)
		}
		close(allowReturn)
		if e := <-outerDone; e != nil {
			t.Fatalf("outer Submit failed: %v", e)
		}

		check, err := sess.Submit(context.Background(), session.Request{Code: `typeof globalThis.ranAfterInterrupt`})
		if err != nil || check.Value != "undefined" {
			t.Fatalf("JS ran on closing frame: (%+v, %v)", check, err)
		}
	})
}

func TestFloor_NoTimeoutKeepsBackgroundHostFuncAndCrossScopeThenSoftInterrupt(t *testing.T) {
	t.Run("NoTimeoutNormalCompletionPreservesBackgroundHostFunc", func(t *testing.T) {
		warmDone := make(chan struct{})
		thenDone := make(chan struct{})
		bgWarm := session.NewFunc("bgWarm", func(ctx context.Context, _ []any) (any, error) {
			defer close(warmDone)
			select {
			case <-time.After(25 * time.Millisecond):
				return "ready", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		markThen := session.NewSyncFunc("markThen", func(context.Context, []any) (any, error) {
			close(thenDone)
			return nil, nil
		})

		sess, err := session.New(session.Options{})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		res, err := sess.Submit(context.Background(), session.Request{
			Actor:  "user",
			Inputs: map[string]any{"bgWarm": bgWarm, "markThen": markThen},
			Code:   `var warmResult = "pending"; inputs.bgWarm().then(v => { warmResult = v; inputs.markThen(); }); "started"`,
		})
		if err != nil || res.Value != "started" {
			t.Fatalf("turn 1 = (%+v, %v)", res, err)
		}
		waitCh(t, warmDone, "bgWarm")
		waitCh(t, thenDone, "thenDone")

		res2, err := sess.Submit(context.Background(), session.Request{
			Actor: "user",
			Code:  `warmResult`,
		})
		if err != nil || res2.Value != "ready" {
			t.Fatalf("turn 2 = (%+v, %v), want warmResult=ready", res2, err)
		}
		if len(res2.BackgroundLogs) != 0 {
			t.Fatalf("unexpected background logs (unhandled rejection?): %+v", res2.BackgroundLogs)
		}
	})

	t.Run("CrossScopeSharedPromiseThenSoftInterruptPreservesSession", func(t *testing.T) {
		var sess *session.Session
		slowGate := make(chan struct{})
		innerReady := make(chan struct{})
		cbEntered := make(chan struct{})
		var innerErr error

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("m", map[string]any{
			"slowHost": session.NewFunc("m.slowHost", func(ctx context.Context, _ []any) (any, error) {
				select {
				case <-slowGate:
					return "ok", nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}),
			"innerReady": session.NewSyncFunc("m.innerReady", func(context.Context, []any) (any, error) {
				close(innerReady)
				return nil, nil
			}),
			"markCb": session.NewSyncFunc("m.markCb", func(context.Context, []any) (any, error) {
				close(cbEntered)
				return nil, nil
			}),
			"doroAsk": session.NewFunc("m.doroAsk", func(ctx context.Context, _ []any) (any, error) {
				return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
					_, innerErr = sess.Submit(c, session.Request{
						Actor: "doro",
						Code:  `const p = globalThis.hp.then(() => { require("m").markCb(); while (true) {} }); require("m").innerReady(); await p;`,
					})
					return nil, innerErr
				})
			}),
		})

		var err error
		sess, err = session.New(session.Options{Modules: reg, InterruptGrace: 150 * time.Millisecond})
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
					const kept = "alive";
					globalThis.hp = require("m").slowHost();
					let caught = "";
					try { await require("m").doroAsk(); } catch (e) { caught = e.message; }
					({ kept, caught })
				`,
			})
			resCh <- r
			errCh <- e
		}()

		waitCh(t, innerReady, "innerReady")
		close(slowGate)
		waitCh(t, cbEntered, "cbEntered")
		if !sess.InterruptTop() {
			t.Fatalf("InterruptTop returned false")
		}

		if e := <-errCh; e != nil {
			t.Fatalf("outer Submit should have caught inner interruption cleanly: %v", e)
		}
		res := <-resCh
		if !errors.Is(innerErr, session.ErrInterrupted) {
			t.Fatalf("innerErr = %v, want ErrInterrupted", innerErr)
		}
		if sess.Closed() || res.SessionClosed {
			t.Fatalf("session was hard-destroyed instead of soft-interrupted: res=%+v", res)
		}
		m := res.Value.(map[string]any)
		if m["kept"] != "alive" || !strings.Contains(fmt.Sprint(m["caught"]), "interrupted") {
			t.Fatalf("outer result mismatch: %#v", m)
		}
	})
}

func TestFloor_TurnEventOrderingJSONDepthTurnSeqInterruptVsTimeoutAndUncaughtErrors(t *testing.T) {
	// 1. TurnEventEnd strictly precedes next TurnEventStart and callbacks never run concurrently.
	var (
		inCb       atomic.Int32
		concurrent atomic.Bool
		evMu       sync.Mutex
		evSeq      []string
	)
	sess, err := session.New(session.Options{
		OnTurnEvent: func(ev session.TurnEvent) {
			if inCb.Add(1) > 1 {
				concurrent.Store(true)
			}
			time.Sleep(5 * time.Millisecond)
			evMu.Lock()
			evSeq = append(evSeq, fmt.Sprintf("%s:%d", ev.Kind, ev.TurnSeq))
			evMu.Unlock()
			inCb.Add(-1)
		},
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	// Root Result JSON includes "floor_depth":0.
	res1, err := sess.Submit(context.Background(), session.Request{Actor: "user", Code: `1 + 1`})
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	rawJSON, err := json.Marshal(res1)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if !strings.Contains(string(rawJSON), `"floor_depth":0`) {
		t.Fatalf("root Result JSON missing floor_depth:0: %s", rawJSON)
	}

	// Syntax error carries TurnSeq matching turn-2.js.
	resSyn, errSyn := sess.Submit(context.Background(), session.Request{Actor: "user", Code: `const = ;`})
	if !errors.Is(errSyn, session.ErrSyntax) || resSyn.TurnSeq != 2 || resSyn.Error == nil || resSyn.Error.Filename != "turn-2.js" {
		t.Fatalf("syntax error TurnSeq mismatch: res=%+v err=%v", resSyn, errSyn)
	}

	// Turn 3 after syntax error has TurnSeq=3; verify serialized start/end events (syntax error didn't emit orphan end).
	res3, err := sess.Submit(context.Background(), session.Request{Actor: "user", Code: `3`})
	if err != nil || res3.TurnSeq != 3 {
		t.Fatalf("turn 3 = (%+v, %v)", res3, err)
	}
	if concurrent.Load() {
		t.Fatalf("OnTurnEvent was invoked concurrently")
	}
	wantEv := []string{"turn_start:1", "turn_end:1", "turn_start:3", "turn_end:3"}
	evMu.Lock()
	gotEv := append([]string(nil), evSeq...)
	evMu.Unlock()
	if !reflect.DeepEqual(gotEv, wantEv) {
		t.Fatalf("event order = %v, want %v", gotEv, wantEv)
	}

	// 2. InterruptTop before Request.Timeout expires is classified as StatusInterrupted (not StatusTimeout).
	entered := make(chan struct{})
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("p", map[string]any{
		"ready": session.NewSyncFunc("p.ready", func(context.Context, []any) (any, error) {
			close(entered)
			return nil, nil
		}),
	})
	sess2, err := session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New 2: %v", err)
	}
	defer sess2.Close()

	resCh := make(chan session.Result, 1)
	errCh := make(chan error, 1)
	go func() {
		r, e := sess2.Submit(context.Background(), session.Request{
			Actor:   "user",
			Timeout: 5 * time.Second,
			Code:    `require("p").ready(); await new Promise(() => {})`,
		})
		resCh <- r
		errCh <- e
	}()
	waitCh(t, entered, "timeout vs interrupt ready")
	if !sess2.InterruptTop() {
		t.Fatalf("InterruptTop returned false")
	}
	rInt := <-resCh
	eInt := <-errCh
	if rInt.Status != session.StatusInterrupted || !errors.Is(eInt, session.ErrInterrupted) || errors.Is(eInt, session.ErrTimeout) {
		t.Fatalf("manual InterruptTop with Timeout set = (status:%s err:%v), want StatusInterrupted (not ErrTimeout)", rInt.Status, eInt)
	}

	// 3. Uncaught inner *session.Error (ErrBusy) preserves StatusBusy and does NOT match ErrRuntime;
	//    uncaught BorrowFloor ErrAskCycle matches errors.Is(err, ErrAskCycle).
	var sess3 *session.Session
	reg3 := modules.NewStaticRegistry(nil)
	_ = reg3.RegisterNative("p", map[string]any{
		"askBusy": session.NewFunc("p.askBusy", func(ctx context.Context, _ []any) (any, error) {
			return sess3.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
				_, e := sess3.Submit(c, session.Request{Actor: "wrong-actor", Code: `1`})
				return nil, e
			})
		}),
		"askSelf": session.NewFunc("p.askSelf", func(ctx context.Context, _ []any) (any, error) {
			return sess3.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "user"}, func(c context.Context) (any, error) {
				return nil, nil
			})
		}),
	})
	sess3, err = session.New(session.Options{Modules: reg3})
	if err != nil {
		t.Fatalf("session.New 3: %v", err)
	}
	defer sess3.Close()

	resBusy, errBusy := sess3.Submit(context.Background(), session.Request{
		Actor: "user",
		Code:  `await require("p").askBusy()`,
	})
	if resBusy.Status != session.StatusBusy || !errors.Is(errBusy, session.ErrBusy) || errors.Is(errBusy, session.ErrRuntime) {
		t.Fatalf("uncaught inner ErrBusy = (status:%s err:%v), want StatusBusy + ErrBusy (not ErrRuntime)", resBusy.Status, errBusy)
	}

	_, errCyc := sess3.Submit(context.Background(), session.Request{
		Actor: "user",
		Code:  `await require("p").askSelf()`,
	})
	if !errors.Is(errCyc, session.ErrAskCycle) {
		t.Fatalf("uncaught BorrowFloor ErrAskCycle = %v, want errors.Is(ErrAskCycle)", errCyc)
	}

	// 4. Nested Submit drains background logs instead of deferring them to a future root turn.
	var sess4 *session.Session
	var nestedRes session.Result
	turn2Started := make(chan struct{})
	bgLogged := make(chan struct{})
	reg4 := modules.NewStaticRegistry(nil)
	_ = reg4.RegisterNative("p", map[string]any{
		"waitTurn2": session.NewFunc("p.waitTurn2", func(ctx context.Context, _ []any) (any, error) {
			select {
			case <-turn2Started:
				return "go", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
		"markTurn2": session.NewSyncFunc("p.markTurn2", func(context.Context, []any) (any, error) {
			close(turn2Started)
			return nil, nil
		}),
		"markBgLogged": session.NewSyncFunc("p.markBgLogged", func(context.Context, []any) (any, error) {
			close(bgLogged)
			return nil, nil
		}),
		"waitBgLogged": session.NewFunc("p.waitBgLogged", func(ctx context.Context, _ []any) (any, error) {
			select {
			case <-bgLogged:
				return "logged", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
		"ask": session.NewFunc("p.ask", func(ctx context.Context, _ []any) (any, error) {
			return sess4.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
				var e error
				nestedRes, e = sess4.Submit(c, session.Request{Actor: "doro", Code: `"nested"`})
				return nestedRes.Value, e
			})
		}),
	})
	sess4, err = session.New(session.Options{Modules: reg4})
	if err != nil {
		t.Fatalf("session.New 4: %v", err)
	}
	defer sess4.Close()

	if _, err := sess4.Submit(context.Background(), session.Request{
		Actor: "user",
		Code:  `require("p").waitTurn2().then(() => { console.log("bg-from-turn-1"); require("p").markBgLogged(); }); "ok"`,
	}); err != nil {
		t.Fatalf("seed bg continuation: %v", err)
	}
	// Root turn 2 signals turn 1's background continuation AFTER root turn 2 has already drained
	// bgLogs, waits until the background log is emitted, then borrows floor for nested Submit.
	if _, err := sess4.Submit(context.Background(), session.Request{
		Actor: "user",
		Code:  `require("p").markTurn2(); await require("p").waitBgLogged(); await require("p").ask()`,
	}); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if len(nestedRes.BackgroundLogs) != 1 || nestedRes.BackgroundLogs[0].Message != "bg-from-turn-1" {
		t.Fatalf("nested Submit BackgroundLogs = %+v, want [bg-from-turn-1]", nestedRes.BackgroundLogs)
	}
}

func TestFloor_OnTurnEventInterruptPreventsExecution(t *testing.T) {
	var sess *session.Session
	var err error
	sess, err = session.New(session.Options{
		OnTurnEvent: func(ev session.TurnEvent) {
			if ev.Kind == session.TurnEventStart && ev.TurnSeq == 1 {
				sess.InterruptTop()
			}
		},
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	res, err := sess.Submit(context.Background(), session.Request{
		Actor: "user",
		Code:  `globalThis.ranDuringStartCancel = true; 99`,
	})
	if !errors.Is(err, session.ErrInterrupted) || res.StatePartial || res.TurnSeq != 1 {
		t.Fatalf("start-hook cancel = (res:%+v, err:%v), want ErrInterrupted StatePartial=false TurnSeq=1", res, err)
	}
	check, err := sess.Submit(context.Background(), session.Request{
		Actor: "user",
		Code:  `typeof globalThis.ranDuringStartCancel`,
	})
	if err != nil || check.Value != "undefined" {
		t.Fatalf("JS ran despite TurnEventStart cancel: (%+v, %v)", check, err)
	}
}

func TestFloor_Round2P2GuardsBackgroundBorrowStaleTurnAndFinishingWindow(t *testing.T) {
	// 1. Background timer HostFunc cannot borrow floor on top of another active foreground turn.
	var sess *session.Session
	bgBorrowErrCh := make(chan error, 1)
	fgReady := make(chan struct{})
	fgRelease := make(chan struct{})

	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("p", map[string]any{
		"bgBorrow": session.NewFunc("p.bgBorrow", func(ctx context.Context, _ []any) (any, error) {
			_, err := sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
				return "should-not-borrow", nil
			})
			bgBorrowErrCh <- err
			return nil, err
		}),
		"hold": session.NewFunc("p.hold", func(ctx context.Context, _ []any) (any, error) {
			close(fgReady)
			select {
			case <-fgRelease:
				return "held", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	})

	var err error
	sess, err = session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	// Schedule a background timer from turn 1 that will call bgBorrow() while turn 2 is active.
	if _, err := sess.Submit(context.Background(), session.Request{
		Actor: "user",
		Code:  `setTimeout(() => { require("p").bgBorrow().catch(() => {}); }, 25); "armed"`,
	}); err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	fgDone := make(chan error, 1)
	go func() {
		_, e := sess.Submit(context.Background(), session.Request{
			Actor: "user",
			Code:  `await require("p").hold()`,
		})
		fgDone <- e
	}()
	waitCh(t, fgReady, "fgReady")

	select {
	case bgErr := <-bgBorrowErrCh:
		if !errors.Is(bgErr, session.ErrBusy) {
			t.Fatalf("background BorrowFloor err = %v, want ErrBusy", bgErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("background BorrowFloor never ran")
	}
	close(fgRelease)
	if e := <-fgDone; e != nil {
		t.Fatalf("fg turn failed: %v", e)
	}

	// 2. Stale turn ctx (non-zero turnID) cannot Submit on an idle borrowed frame;
	//    pre-canceled BorrowFloor returns structured *session.Error;
	//    BorrowFloor during TurnEventEnd (frame.finishing == true) returns ErrBusy.
	var (
		sess2           *session.Session
		capturedTurnCtx context.Context
		staleSubmitErr  error
		endBorrowErr    error
	)
	reg2 := modules.NewStaticRegistry(nil)
	_ = reg2.RegisterNative("p", map[string]any{
		"captureCtx": session.NewFunc("p.captureCtx", func(ctx context.Context, _ []any) (any, error) {
			capturedTurnCtx = ctx
			return "ok", nil
		}),
		"ask": session.NewFunc("p.ask", func(ctx context.Context, _ []any) (any, error) {
			return sess2.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
				if _, err := sess2.Submit(c, session.Request{
					Actor: "doro",
					Code:  `await require("p").captureCtx()`,
				}); err != nil {
					return nil, err
				}
				// Now borrowed frame is idle again; submitting with the previous turn's ctx must fail with ErrBusy.
				_, staleSubmitErr = sess2.Submit(capturedTurnCtx, session.Request{
					Actor: "doro",
					Code:  `123`,
				})
				return "done", nil
			})
		}),
	})
	sess2, err = session.New(session.Options{
		Modules: reg2,
		OnTurnEvent: func(ev session.TurnEvent) {
			if ev.Kind == session.TurnEventEnd && ev.TurnSeq == 1 {
				_, endBorrowErr = sess2.BorrowFloor(context.Background(), session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
					return nil, nil
				})
			}
		},
	})
	if err != nil {
		t.Fatalf("session.New 2: %v", err)
	}
	defer sess2.Close()

	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	_, preBorrowErr := sess2.BorrowFloor(preCtx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
		return nil, nil
	})
	var preSE *session.Error
	if !errors.As(preBorrowErr, &preSE) || !errors.Is(preBorrowErr, session.ErrInterrupted) || !errors.Is(preBorrowErr, context.Canceled) {
		t.Fatalf("pre-canceled BorrowFloor err = %v, want structured *session.Error wrapping ErrInterrupted+Canceled", preBorrowErr)
	}

	if _, err := sess2.Submit(context.Background(), session.Request{
		Actor: "user",
		Code:  `await require("p").ask()`,
	}); err != nil {
		t.Fatalf("sess2 outer Submit failed: %v", err)
	}
	if !errors.Is(staleSubmitErr, session.ErrBusy) {
		t.Fatalf("stale turn ctx Submit on idle borrowed frame = %v, want ErrBusy", staleSubmitErr)
	}
	if !errors.Is(endBorrowErr, session.ErrBusy) {
		t.Fatalf("BorrowFloor during TurnEventEnd (finishing window) = %v, want ErrBusy", endBorrowErr)
	}
}

func TestFloor_StackSnapshotAndParentAttribution(t *testing.T) {
	var (
		sess          *session.Session
		nestedStack   []session.FloorFrameInfo
		eventsMu      sync.Mutex
		turnEvents    []session.TurnEvent
		consoleEvents []session.ConsoleEvent
	)

	userAsk := session.NewFunc("user.ask", func(ctx context.Context, _ []any) (any, error) {
		return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "user"}, func(childCtx context.Context) (any, error) {
			nestedStack = sess.FloorStack()
			// Mutate our copy to ensure FloorStack returns a defensive snapshot.
			if len(nestedStack) > 0 {
				nestedStack[0].Actor = "mutated-outside"
			}
			nestedStack = sess.FloorStack()
			r, err := sess.Submit(childCtx, session.Request{
				Actor: "user",
				Code:  `console.log("nested-user-log"); 42`,
			})
			if err != nil {
				return nil, err
			}
			return r.Value, nil
		})
	})

	doroAsk := session.NewFunc("doro.ask", func(ctx context.Context, _ []any) (any, error) {
		return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(childCtx context.Context) (any, error) {
			r, err := sess.Submit(childCtx, session.Request{
				Actor: "doro",
				Code:  `console.log("doro-log"); await require("bridge").userAsk()`,
			})
			if err != nil {
				return nil, err
			}
			return r.Value, nil
		})
	})

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("bridge", map[string]any{
		"doroAsk": doroAsk,
		"userAsk": userAsk,
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	var err error
	sess, err = session.New(session.Options{
		Modules:         reg,
		ReentrantActors: []string{"user"},
		OnTurnEvent: func(ev session.TurnEvent) {
			eventsMu.Lock()
			turnEvents = append(turnEvents, ev)
			eventsMu.Unlock()
		},
		OnConsole: func(ev session.ConsoleEvent) {
			eventsMu.Lock()
			consoleEvents = append(consoleEvents, ev)
			eventsMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	if stack := sess.FloorStack(); stack != nil {
		t.Fatalf("idle FloorStack() = %+v, want nil", stack)
	}

	res, err := sess.Submit(context.Background(), session.Request{
		Actor: "user",
		Code:  `await require("bridge").doroAsk()`,
	})
	if err != nil || res.Value != int64(42) {
		t.Fatalf("outer Submit = (%+v, %v), want 42", res, err)
	}
	if stack := sess.FloorStack(); stack != nil {
		t.Fatalf("post-unwind FloorStack() = %+v, want nil", stack)
	}

	if len(nestedStack) != 3 {
		t.Fatalf("nested FloorStack len = %d, want 3: %+v", len(nestedStack), nestedStack)
	}
	rootF, doroF, userF := nestedStack[0], nestedStack[1], nestedStack[2]
	if rootF.Actor != "user" || rootF.Depth != 0 || rootF.FrameID == 0 || rootF.ParentFrameID != 0 || rootF.ActiveTurnSeq != 1 {
		t.Fatalf("unexpected root frame: %+v", rootF)
	}
	if doroF.Actor != "doro" || doroF.Depth != 1 || doroF.FrameID == 0 ||
		doroF.ParentFrameID != rootF.FrameID || doroF.ParentTurnSeq != 1 || doroF.ParentActor != "user" || doroF.ActiveTurnSeq != 2 {
		t.Fatalf("unexpected doro frame: %+v (root=%+v)", doroF, rootF)
	}
	if userF.Actor != "user" || userF.Depth != 2 || userF.FrameID == 0 ||
		userF.ParentFrameID != doroF.FrameID || userF.ParentTurnSeq != 2 || userF.ParentActor != "doro" {
		t.Fatalf("unexpected nested user frame: %+v (doro=%+v)", userF, doroF)
	}

	eventsMu.Lock()
	gotTurns := append([]session.TurnEvent(nil), turnEvents...)
	gotLogs := append([]session.ConsoleEvent(nil), consoleEvents...)
	eventsMu.Unlock()

	var foundNestedTurn bool
	for _, ev := range gotTurns {
		if ev.Kind == session.TurnEventStart && ev.TurnSeq == 3 {
			foundNestedTurn = true
			if ev.Actor != "user" || ev.FloorDepth != 2 || ev.FrameID != userF.FrameID ||
				ev.ParentFrameID != doroF.FrameID || ev.ParentTurnSeq != 2 || ev.ParentActor != "doro" {
				t.Fatalf("nested TurnEvent mismatch: %+v", ev)
			}
		}
	}
	if !foundNestedTurn {
		t.Fatalf("missing nested turn_start seq=3 in %+v", gotTurns)
	}

	if len(gotLogs) != 2 {
		t.Fatalf("expected 2 console events, got %d: %+v", len(gotLogs), gotLogs)
	}
	if gotLogs[0].Actor != "doro" || gotLogs[0].FrameID != doroF.FrameID || gotLogs[0].ParentFrameID != rootF.FrameID || gotLogs[0].ParentTurnSeq != 1 {
		t.Fatalf("doro ConsoleEvent mismatch: %+v", gotLogs[0])
	}
	if gotLogs[1].Actor != "user" || gotLogs[1].FrameID != userF.FrameID || gotLogs[1].ParentFrameID != doroF.FrameID || gotLogs[1].ParentTurnSeq != 2 {
		t.Fatalf("nested user ConsoleEvent mismatch: %+v", gotLogs[1])
	}
}

func TestFloor_WaitFloorIdleAndNoForceUnlockOnTimeout(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})

	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("gate", map[string]any{
		"hold": session.NewFunc("gate.hold", func(_ context.Context, _ []any) (any, error) {
			close(entered)
			<-release
			return "released", nil
		}),
	})

	sess, err := session.New(session.Options{
		Modules:         reg,
		ReentrantActors: []string{"user"},
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	// Idle session returns immediately.
	if err := sess.WaitFloorIdle(context.Background()); err != nil {
		t.Fatalf("WaitFloorIdle on idle session = %v, want nil", err)
	}

	done := make(chan error, 1)
	go func() {
		_, e := sess.Submit(context.Background(), session.Request{
			Actor: "user",
			Code:  `const preserved = 123; await require("gate").hold()`,
		})
		done <- e
	}()
	waitCh(t, entered, "entered")

	// Timeout waiting for floor release MUST return context.DeadlineExceeded
	// without forcibly unlocking or closing the busy VM!
	shortCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := sess.WaitFloorIdle(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitFloorIdle timeout = %v, want DeadlineExceeded", err)
	}
	if sess.Closed() || sess.FloorDepth() == 0 {
		t.Fatalf("WaitFloorIdle timeout forcibly unlocked or closed busy VM: closed=%v depth=%d", sess.Closed(), sess.FloorDepth())
	}
	if _, busyErr := sess.Submit(context.Background(), session.Request{Actor: "user", Code: "1"}); !errors.Is(busyErr, session.ErrBusy) {
		t.Fatalf("concurrent Submit while still busy = %v, want ErrBusy", busyErr)
	}

	// Once the holder actually releases, WaitFloorIdle returns nil and VM variables survive.
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- sess.WaitFloorIdle(context.Background())
	}()
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("held turn failed: %v", err)
	}
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("WaitFloorIdle after release = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitFloorIdle did not wake after floor released")
	}
	check, err := sess.Submit(context.Background(), session.Request{Actor: "user", Code: "preserved"})
	if err != nil || check.Value != int64(123) {
		t.Fatalf("preserved variable lost after safe floor release: (%+v, %v)", check, err)
	}
}

func TestFloor_MultiAgentCycleMetadata(t *testing.T) {
	var sess *session.Session
	var cycleErr error

	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("collab", map[string]any{
		"askDoro": session.NewFunc("collab.askDoro", func(ctx context.Context, _ []any) (any, error) {
			return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
				res, err := sess.Submit(c, session.Request{
					Actor: "doro",
					Code:  `await require("collab").askGemini()`,
				})
				if err != nil {
					return nil, err
				}
				return res.Value, nil
			})
		}),
		"askGemini": session.NewFunc("collab.askGemini", func(ctx context.Context, _ []any) (any, error) {
			return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "gemini"}, func(c context.Context) (any, error) {
				res, err := sess.Submit(c, session.Request{
					Actor: "gemini",
					Code:  `await require("collab").geminiStep()`,
				})
				if err != nil {
					return nil, err
				}
				return res.Value, nil
			})
		}),
		"geminiStep": session.NewFunc("collab.geminiStep", func(ctx context.Context, _ []any) (any, error) {
			// Indirect cycle doro -> gemini -> doro MUST be rejected with ErrAskCycle + chain!
			_, err := sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "doro"}, func(context.Context) (any, error) {
				return "should-not-run", nil
			})
			cycleErr = err
			// Reentrant user inside doro -> gemini -> user MUST succeed.
			return sess.BorrowFloor(ctx, session.BorrowOptions{TargetActor: "user"}, func(uCtx context.Context) (any, error) {
				r, sErr := sess.Submit(uCtx, session.Request{Actor: "user", Code: "40 + 2"})
				if sErr != nil {
					return nil, sErr
				}
				return r.Value, nil
			})
		}),
	})

	var err error
	sess, err = session.New(session.Options{
		Modules:         reg,
		ReentrantActors: []string{"user"},
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	res, err := sess.Submit(context.Background(), session.Request{
		Actor: "user",
		Code:  `await require("collab").askDoro()`,
	})
	if err != nil || res.Value != int64(42) {
		t.Fatalf("nested multi-agent submit = (%+v, %v), want 42", res, err)
	}
	if !errors.Is(cycleErr, session.ErrAskCycle) {
		t.Fatalf("doro -> gemini -> doro err = %v, want ErrAskCycle", cycleErr)
	}
	if !strings.Contains(cycleErr.Error(), "user -> doro -> gemini -> doro") {
		t.Fatalf("cycle error missing floor chain metadata: %v", cycleErr)
	}
}
