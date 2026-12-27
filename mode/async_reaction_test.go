package mode_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/mode/internal/engine"
)

func TestInterruptRunningSubscriberPreservesSharedReactions(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"host deadline", mode.ErrTimeout},
		{"explicit interrupt", mode.ErrInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				load := mode.NewFunc("load", func(ctx context.Context, _ []any) (any, error) {
					time.Sleep(10 * time.Millisecond)
					return "ok", ctx.Err()
				})
				// The first handler queues a second reaction. The timer registers
				// another subscriber after the interruptible one, in the same batch.
				_, err = s.Submit(t.Context(), mode.Request{
					Code: `const shared = inputs.load(), events = [];
						const first = shared.then(v => { events.push("first"); return v })
							.then(v => { events.push("chain"); return v + "1" });
						const last = sleep(5).then(() => shared.then(v => {
							events.push("last"); return v + "2"
						}));`,
					Inputs: map[string]any{"load": load},
				})
				if err != nil {
					t.Fatal(err)
				}

				parent, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				ctx := delayedDeadline{parent, time.Now().Add(time.Second)}
				block := mode.NewSyncFunc("block", func(ctx context.Context, _ []any) (any, error) {
					if tc.want == mode.ErrInterrupted {
						s.InterruptTop()
					}
					<-ctx.Done()
					return nil, ctx.Err()
				})
				got, err := s.Submit(ctx, mode.Request{
					Code: `await shared.then(() => {
						events.push("entered");
						try { inputs.block(); events.push("returned") }
						catch { events.push("caught") }
						finally { events.push("finally") }
					}).catch(() => events.push("resumed"))`,
					Inputs: map[string]any{"block": block},
				})
				if !errors.Is(err, tc.want) || got.SessionClosed || parent.Err() != nil {
					t.Fatalf("expected soft %v before parent cancellation: %+v, err=%v", tc.want, got, err)
				}
				got, err = s.Submit(t.Context(), mode.Request{
					Code:    `[await first, await last, await shared, ...events].join("|")`,
					Timeout: time.Second,
				})
				if err != nil || got.Value != "ok1|ok2|ok|first|entered|last|chain" || len(got.BackgroundLogs) != 0 {
					t.Fatalf("pending or misordered subscribers: %+v, err=%v", got, err)
				}
			})
		})
	}
}

func TestPromiseSubscriberCompatibility(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Submit(t.Context(), mode.Request{
		Code: `class Derived extends Promise {}
			const thrown = {}, order = [];
			const handler = new Proxy(v => { order.push(v); throw thrown }, {});
			const chain = Derived.resolve("first").then(handler)
				.catch(e => { order.push("caught"); return e === thrown })
				.finally(() => order.push("finally"));
			Promise.resolve().then(() => order.push("second"));
			const identity = await chain;
			[chain instanceof Derived, identity, ...order].join("|")`,
		Timeout: time.Second,
	})
	if err != nil || got.Value != "true|true|first|second|caught|finally" || len(got.BackgroundLogs) != 0 {
		t.Fatalf("chained subscriber: %+v, err=%v", got, err)
	}
}

func TestInterruptAfterAwaitKeepsSharedChain(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"top level", `await shared; inputs.stop();`},
		{"async subscriber", `await shared.then(async () => { await 1; inputs.stop() });`},
		{"nested await", `await (async () => { await shared; inputs.stop() })();`},
		{"method", `class Reader { async read() { await shared; inputs.stop() } }; await new Reader().read()`},
		{"shadow", `await (async (__doro_await) => { await shared; inputs.stop() })(0)`},
		{"async chain", `await shared.then(() => 1).then(() => inputs.stop())`},
		{"await outside eval", `await eval("shared"); inputs.stop()`},
		{"eval then", `await eval("shared.then(() => inputs.stop())")`},
		{"indirect eval then", `await (0, eval)("(p, stop) => p.then(stop)")(shared, inputs.stop)`},
		{"CommonJS", `await require("waiter")(shared, inputs.stop)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reg := mode.NewStaticRegistry(nil)
				if err := reg.RegisterSource("/node_modules/waiter/index.js", []byte(`
					"use strict";
					if (arguments.length !== 5 || this !== exports) throw Error("invalid wrapper");
					module.exports = async (p, stop) => { await p; stop() };
				`)); err != nil {
					t.Fatal(err)
				}
				s, err := mode.New(mode.Options{Modules: reg})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				load := mode.NewFunc("load", func(ctx context.Context, _ []any) (any, error) {
					select {
					case <-time.After(time.Millisecond):
						return "ok", nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				})
				_, err = s.Submit(t.Context(), mode.Request{
					Code: `const shared = inputs.load();
						const pending = shared.then(v => v+"1").then(v => v+"2").then(v => v+"3");`,
					Inputs: map[string]any{"load": load},
				})
				if err != nil {
					t.Fatal(err)
				}
				stop := mode.NewSyncFunc("stop", func(ctx context.Context, _ []any) (any, error) {
					s.InterruptTop()
					<-ctx.Done()
					return nil, ctx.Err()
				})
				got, err := s.Submit(t.Context(), mode.Request{
					Code: tc.code, Inputs: map[string]any{"stop": stop}, Timeout: time.Second,
				})
				if !errors.Is(err, mode.ErrInterrupted) || got.SessionClosed {
					t.Fatalf("expected soft interrupt: %+v, err=%v", got, err)
				}
				got, err = s.Submit(t.Context(), mode.Request{Code: "await pending", Timeout: time.Second})
				if err != nil || got.Value != "ok123" {
					t.Fatalf("chain did not settle: %+v, err=%v", got, err)
				}
			})
		})
	}
}

func TestSavedAsyncFunctionUsesCallingTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		_, err = s.Submit(t.Context(), mode.Request{
			Code: `const events = [];
				async function later(p) {
					try { await p; events.push("resumed") }
					catch { events.push("caught") }
					finally { events.push("finally") }
				}
				const source = sleep(50);`,
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Submit(t.Context(), mode.Request{Code: "await later(source)", Timeout: time.Millisecond})
		if !errors.Is(err, mode.ErrTimeout) || got.SessionClosed {
			t.Fatalf("expected soft timeout: %+v, err=%v", got, err)
		}
		got, err = s.Submit(t.Context(), mode.Request{
			Code:    `await source; await sleep(1); events.join("|")`,
			Timeout: time.Second,
		})
		if err != nil || got.Value != "" || len(got.BackgroundLogs) != 0 {
			t.Fatalf("resumed function from interrupted call: %+v, err=%v", got, err)
		}
	})
}

func TestReadyAwaitPreservesNativeOrder(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Submit(t.Context(), mode.Request{
		Code: `const order = [];
			Promise.resolve().then(() => order.push("first")).then(() => order.push("chain"));
			(async () => { await 0; order.push("await") })();
			(async () => { await Promise.resolve(); order.push("ready") })();
			await sleep(0);
			order.join("|")`,
		Timeout: time.Second,
	})
	if err != nil || got.Value != "first|await|ready|chain" {
		t.Fatalf("ready awaits: %+v, err=%v", got, err)
	}
}

func TestReadyAwaitCannotResumeAfterSubscriberInterrupt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		stop := mode.NewSyncFunc("stop", func(ctx context.Context, _ []any) (any, error) {
			s.InterruptTop()
			<-ctx.Done()
			return nil, ctx.Err()
		})
		got, err := s.Submit(t.Context(), mode.Request{
			Code: `let touched = false;
				Promise.resolve().then(() => inputs.stop());
				(async () => { await 1; touched = true })();
				await 1;
				touched = true;`,
			Inputs: map[string]any{"stop": stop}, Timeout: time.Second,
		})
		if !errors.Is(err, mode.ErrInterrupted) || got.SessionClosed {
			t.Fatalf("expected soft interrupt: %+v, err=%v", got, err)
		}
		got, err = s.Submit(t.Context(), mode.Request{Code: "touched"})
		if err != nil || got.Value != false {
			t.Fatalf("late ready await: %+v, err=%v", got, err)
		}
	})
}

func TestAwaitValuesAndExceptions(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Submit(t.Context(), mode.Request{
		Code: `const fail = {}, bad = Promise.resolve();
			Object.defineProperty(bad, "constructor", { get() { throw fail } });
			const f = function() { "use strict"; return this };
			let reads = 0;
			const ready = Promise.resolve(42);
			Object.defineProperty(ready, "constructor", { get() { reads++; return Promise } });
			const plain = { get then() { reads++; return undefined } };
			const values = [await ready, (await plain) === plain, reads,
				await 0, await false, (await null) === null,
				(await undefined) === undefined, (await f)() === undefined];
			try { await bad } catch (e) { values.push(e === fail) }
			try { await Promise.reject(fail) } catch (e) { values.push(e === fail) }
			values.join("|")`,
		Timeout: time.Second,
	})
	if err != nil || got.Value != "42|true|2|0|false|true|true|true|true|true" || len(got.BackgroundLogs) != 0 {
		t.Fatalf("await result or exception changed: %+v, err=%v", got, err)
	}
}

func cancelTurnB(t *testing.T, s *mode.Session, cancelMode string, req mode.Request) {
	t.Helper()
	switch cancelMode {
	case "timeout":
		req.Timeout = 10 * time.Millisecond
		got, err := s.Submit(t.Context(), req)
		if !errors.Is(err, mode.ErrTimeout) || got.SessionClosed {
			t.Fatalf("turn B expected soft timeout: got=%+v err=%v", got, err)
		}
	case "interruptTop":
		// Keep Timeout unset so rejection cannot depend on a deadline fallback.
		req.Timeout = 0
		done := make(chan struct{})
		var (
			got mode.Result
			err error
		)
		go func() {
			defer close(done)
			got, err = s.Submit(t.Context(), req)
		}()
		synctest.Wait()
		if !s.InterruptTop() {
			t.Fatal("InterruptTop returned false while turn B was waiting")
		}
		<-done
		if !errors.Is(err, mode.ErrInterrupted) || got.SessionClosed {
			t.Fatalf("turn B expected soft interrupt: got=%+v err=%v", got, err)
		}
	default:
		t.Fatalf("unknown cancel mode %q", cancelMode)
	}
}

func countAndFilterSeen(raw string) (filtered string, lateCount int, hasArgGetter bool) {
	if raw == "" {
		return "", 0, false
	}
	parts := strings.Split(raw, ",")
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		switch p {
		case "late":
			lateCount++
		case "arg-getter":
			hasArgGetter = true
		default:
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, ","), lateCount, hasArgGetter
}

func TestCrossTurnCancelBlocksLateHostCalls(t *testing.T) {
	cases := []struct {
		name       string
		code       string
		asyncMark  bool
		forbidLate bool
		checkLogs  bool
	}{
		{
			name: "direct eval sync mark",
			code: `await eval("(async () => { await shared; seen.push('late'); inputs.mark() })()")`,
		},
		{
			name: "indirect eval sync mark",
			code: `await (0, eval)("(async (p, seen, mark) => { await p; seen.push('late'); mark() })")(shared, seen, inputs.mark)`,
		},
		{
			name:       "eval explicit then",
			code:       `await eval("shared.then(() => { seen.push('late'); inputs.mark() })")`,
			forbidLate: true,
		},
		{
			name:       "indirect eval explicit then",
			code:       `await (0, eval)("(p, seen, mark) => p.then(() => { seen.push('late'); mark() })")(shared, seen, inputs.mark)`,
			forbidLate: true,
		},
		{
			name:      "direct eval async mark",
			code:      `await eval("(async () => { await shared; seen.push('late'); await inputs.mark() })()")`,
			asyncMark: true,
		},
		{
			name: "direct eval await thenable sync mark",
			code: `await eval("(async () => { await shared; seen.push('late'); await { then(r) { inputs.mark(); r() } } })()")`,
		},
		{
			name:      "direct eval await thenable async mark",
			code:      `await eval("(async () => { await shared; seen.push('late'); await { then(r) { inputs.mark(); r() } } })()")`,
			asyncMark: true,
		},
		{
			name: "direct eval return thenable sync mark",
			code: `await eval("(async () => { await shared; seen.push('late'); return { then(r) { inputs.mark(); r() } } })()")`,
		},
		{
			name: "direct eval raw promise thenable sync mark",
			code: `await eval("(async () => { await shared; seen.push('late'); new Promise(r => r({ then(res) { inputs.mark(); res() } })) })()")`,
		},
		{
			name: "direct eval nested 2-level thenable sync mark",
			code: `await eval("(async () => { await shared; seen.push('late'); await { then(r1) { r1({ then(r2) { inputs.mark(); r2() } }) } } })()")`,
		},
		{
			name: "direct eval mark arg getter blocked",
			code: `await eval("(async () => { await shared; seen.push('late'); inputs.mark({ get x() { seen.push('arg-getter'); return 1 } }) })()")`,
		},
		{
			name:      "direct eval thenable exit timer and log isolation",
			code:      `await eval("(async () => { await shared; seen.push('late'); await { then(r) { setTimeout(() => inputs.mark(), 0); setImmediate(() => inputs.mark()); sleep(0).then(() => inputs.mark()); exit(99); console.log('leaked-log'); r() } } })()")`,
			checkLogs: true,
		},
		{
			name: "new Function async await sync mark",
			code: `await new Function("shared", "seen", "mark", "return (async () => { await shared; seen.push('late'); mark() })()")(shared, seen, inputs.mark)`,
		},
	}

	for _, cancelMode := range []string{"timeout", "interruptTop"} {
		for _, tc := range cases {
			t.Run(cancelMode+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, err := mode.New(mode.Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer s.Close()

					// Turn A: create controllable shared Promise and 3-stage chain.
					_, err = s.Submit(t.Context(), mode.Request{
						Code: `let resolve;
							const seen = [];
							const shared = new Promise(r => { resolve = r });
							const first = shared.then(v => { seen.push(1); return v + "1" });
							const tail = first.then(v => { seen.push(2); return v + "2" })
								.then(v => { seen.push(3); return v + "3" });`,
						Timeout: time.Second,
					})
					if err != nil {
						t.Fatalf("turn A: %v", err)
					}

					var markCalls, validateCalls, captureCalls atomic.Int32
					opts := mode.HostFuncOptions{
						Name: "mark",
						Sync: !tc.asyncMark,
						ValidateArgs: func([]any) error {
							validateCalls.Add(1)
							return nil
						},
					}
					if tc.asyncMark {
						opts.CaptureContext = func(ctx context.Context) context.Context {
							captureCalls.Add(1)
							return ctx
						}
					}
					mark := mode.NewHostFunc(opts, func(context.Context, []any) (any, error) {
						markCalls.Add(1)
						return "marked", nil
					})

					// Turn B: subscribe via dynamic eval / then, then cancel before settlement.
					cancelTurnB(t, s, cancelMode, mode.Request{
						Code:   tc.code,
						Inputs: map[string]any{"mark": mark},
					})

					// Turn C: settle shared, await original chain, add a new subscription,
					// and verify no callback replay on repeated await.
					gotC, err := s.Submit(t.Context(), mode.Request{
						Code: `resolve("ok");
							Promise.resolve().then(() => {});
							const res = await tail;
							const replay = await tail;
							const extra = await shared.then(v => v + "!");
							await sleep(5);
							[await shared, await first, res, replay, extra, seen.join(",")].join("|")`,
						Timeout: time.Second,
					})
					if err != nil || gotC.SessionClosed || gotC.ExitRequested {
						t.Fatalf("turn C failed or exited unexpectedly: got=%+v err=%v", gotC, err)
					}
					// Wait for the event loop goroutine to finish execTimer cleanup for
					// turn C's sleep(5) before snapshotting BackgroundActivity.
					synctest.Wait()
					if tc.checkLogs {
						for _, entry := range gotC.Logs {
							if strings.Contains(entry.Message, "leaked-log") {
								t.Fatalf("canceled turn leaked foreground log into turn C: %+v", gotC.Logs)
							}
						}
					}

					parts := strings.Split(gotC.Value.(string), "|")
					if len(parts) != 6 {
						t.Fatalf("unexpected turn C output: %q", gotC.Value)
					}
					if parts[0] != "ok" || parts[1] != "ok1" || parts[2] != "ok123" || parts[3] != "ok123" || parts[4] != "ok!" {
						t.Fatalf("shared chain or new subscription broken: %q", gotC.Value)
					}
					filteredSeen, lateCount, hasArgGetter := countAndFilterSeen(parts[5])
					if filteredSeen != "1,2,3" {
						t.Fatalf("stage callbacks missing or replayed: seen=%q (filtered=%q)", parts[5], filteredSeen)
					}
					if hasArgGetter {
						t.Fatalf("canceled host call evaluated argument getter before rejection: seen=%q", parts[5])
					}
					if markCalls.Load() != 0 || validateCalls.Load() != 0 || captureCalls.Load() != 0 {
						t.Fatalf("canceled turn invoked late host op: mark=%d validate=%d capture=%d",
							markCalls.Load(), validateCalls.Load(), captureCalls.Load())
					}
					if act := s.BackgroundActivity(); act.UnconfirmedCalls != 0 || act.PendingCalls != 0 || act.Timers != 0 {
						t.Fatalf("never-started late host call polluted background activity: %+v", act)
					}
					if tc.forbidLate && lateCount != 0 {
						t.Fatalf("explicit then ran late JS write: seen=%q", parts[5])
					}
					if lateCount > 1 {
						t.Fatalf("unexpected repeated late JS writes: seen=%q", parts[5])
					}
					// Separately record pure-JS late write vs blocked host calls
					// (remains valid if a future engine eliminates pure-JS late writes too).
					t.Logf("cancel=%s case=%s: lateWrites=%d markCalls=%d seen=%s",
						cancelMode, tc.name, lateCount, markCalls.Load(), parts[5])
				})
			})
		}
	}
}

func TestCrossTurnCancelSeparatesStartedAndLateHostOps(t *testing.T) {
	for _, cancelMode := range []string{"timeout", "interruptTop"} {
		t.Run(cancelMode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()

				_, err = s.Submit(t.Context(), mode.Request{
					Code: `let resolve;
						const seen = [];
						const shared = new Promise(r => { resolve = r });
						const tail = shared.then(v => { seen.push(1); return v + "1" })
							.then(v => { seen.push(2); return v + "2" })
							.then(v => { seen.push(3); return v + "3" });`,
					Timeout: time.Second,
				})
				if err != nil {
					t.Fatalf("turn A: %v", err)
				}

				started := make(chan struct{})
				var startedCalls, lateMarkCalls atomic.Int32
				inflight := mode.NewFunc("inflight", func(ctx context.Context, _ []any) (any, error) {
					startedCalls.Add(1)
					close(started)
					<-ctx.Done()
					return nil, ctx.Err()
				})
				waitStarted := mode.NewSyncFunc("waitStarted", func(ctx context.Context, _ []any) (any, error) {
					select {
					case <-started:
						return nil, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				})
				mark := mode.NewSyncFunc("mark", func(context.Context, []any) (any, error) {
					lateMarkCalls.Add(1)
					return "marked", nil
				})

				// Turn B starts one real in-flight host call before awaiting shared in eval.
				cancelTurnB(t, s, cancelMode, mode.Request{
					Code: `const pending = inputs.inflight();
						inputs.waitStarted();
						await eval("(async () => { await shared; seen.push('late'); inputs.mark() })()")`,
					Inputs: map[string]any{
						"inflight":    inflight,
						"waitStarted": waitStarted,
						"mark":        mark,
					},
				})
				synctest.Wait()

				if startedCalls.Load() != 1 {
					t.Fatalf("expected 1 started in-flight host call, got %d", startedCalls.Load())
				}
				if act := s.BackgroundActivity(); act.UnconfirmedCalls != 1 {
					t.Fatalf("expected 1 unconfirmed call for started op, got %+v", act)
				}

				// Turn C settles shared: never-started late mark() must stay 0 and not add to unconfirmed_calls.
				gotC, err := s.Submit(t.Context(), mode.Request{
					Code:    `resolve("ok"); [await tail, await shared.then(v => v + "!"), seen.join(",")].join("|")`,
					Timeout: time.Second,
				})
				if err != nil || gotC.SessionClosed {
					t.Fatalf("turn C: got=%+v err=%v", gotC, err)
				}
				synctest.Wait()
				parts := strings.Split(gotC.Value.(string), "|")
				filteredSeen, lateCount, _ := countAndFilterSeen(parts[2])
				if parts[0] != "ok123" || parts[1] != "ok!" || filteredSeen != "1,2,3" {
					t.Fatalf("turn C output mismatch: %q", gotC.Value)
				}
				if lateMarkCalls.Load() != 0 {
					t.Fatalf("late never-started host call ran %d times, want 0", lateMarkCalls.Load())
				}
				if act := s.BackgroundActivity(); act.UnconfirmedCalls != 1 {
					t.Fatalf("never-started late call altered unconfirmed_calls: %+v", act)
				}
				t.Logf("cancel=%s: startedCalls=%d lateMarkCalls=%d lateWrites=%d unconfirmed=%d",
					cancelMode, startedCalls.Load(), lateMarkCalls.Load(), lateCount, s.BackgroundActivity().UnconfirmedCalls)
			})
		})
	}
}

func TestCrossTurnCancelPreservesSavedFunctionsAndCompletedBackground(t *testing.T) {
	for _, cancelMode := range []string{"timeout", "interruptTop"} {
		t.Run(cancelMode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()

				var savedCalls, bgCalls, lateCalls, turnCCalls atomic.Int32
				savedMark := mode.NewSyncFunc("savedMark", func(_ context.Context, args []any) (any, error) {
					savedCalls.Add(1)
					return "saved:" + args[0].(string), nil
				})
				bgMark := mode.NewSyncFunc("bgMark", func(_ context.Context, args []any) (any, error) {
					bgCalls.Add(1)
					return "bg:" + args[0].(string), nil
				})
				lateMark := mode.NewSyncFunc("lateMark", func(context.Context, []any) (any, error) {
					lateCalls.Add(1)
					return "late", nil
				})
				turnCMark := mode.NewSyncFunc("turnCMark", func(_ context.Context, args []any) (any, error) {
					turnCCalls.Add(1)
					return "c:" + args[0].(string), nil
				})

				// Turn A completes normally with background continuations, timer, and saved helpers.
				_, err = s.Submit(t.Context(), mode.Request{
					Code: `let resolve;
						const seen = [], bgResults = [];
						const shared = new Promise(r => { resolve = r });
						const tail = shared.then(v => { seen.push(1); return v + "1" })
							.then(v => { seen.push(2); return v + "2" })
							.then(v => { seen.push(3); return v + "3" });
						const bgChain = shared.then(() => { bgResults.push(inputs.bgMark("chain")) });
						setTimeout(() => { bgResults.push(inputs.bgMark("timer")) }, 5);
						const savedSync = v => inputs.savedMark(v);
						const savedAsync = async v => { await Promise.resolve(); return inputs.savedMark(v) };
						const savedEval = eval("(async v => { await Promise.resolve(); return inputs.savedMark(v) })");`,
					Inputs:  map[string]any{"savedMark": savedMark, "bgMark": bgMark},
					Timeout: time.Minute,
				})
				if err != nil {
					t.Fatalf("turn A: %v", err)
				}

				// Turn B saves a helper before canceling while waiting on shared inside eval.
				cancelTurnB(t, s, cancelMode, mode.Request{
					Code: `globalThis.savedFromCanceled = v => inputs.savedMark(v);
						await eval("(async () => { await shared; seen.push('late'); inputs.lateMark() })()")`,
					Inputs: map[string]any{"savedMark": savedMark, "lateMark": lateMark},
				})

				// Turn C settles shared, invokes saved functions actively, runs its own thenables,
				// and observes Turn A's completed background tasks.
				gotC, err := s.Submit(t.Context(), mode.Request{
					Code: `resolve("ok");
						const pr = Promise.resolve({ then(r) { r(inputs.turnCMark("pr")) } });
						const np = new Promise(r => r({ then(res) { res(inputs.turnCMark("np")) } }));
						const aw = await { then(r) { r(inputs.turnCMark("aw")) } };
						const calls = [
							savedSync("sync"),
							await savedAsync("async"),
							await savedEval("eval"),
							savedFromCanceled("from-canceled"),
						];
						await bgChain;
						await sleep(10);
						[await tail, await shared.then(v => v + "!"), await pr, await np, aw, ...calls, bgResults.slice().sort().join(",")].join("|")`,
					Inputs:  map[string]any{"turnCMark": turnCMark},
					Timeout: time.Second,
				})
				if err != nil || gotC.SessionClosed {
					t.Fatalf("turn C: got=%+v err=%v", gotC, err)
				}
				synctest.Wait()
				want := "ok123|ok!|c:pr|c:np|c:aw|saved:sync|saved:async|saved:eval|saved:from-canceled|bg:chain,bg:timer"
				if gotC.Value != want {
					t.Fatalf("turn C value=%v, want %s", gotC.Value, want)
				}
				if lateCalls.Load() != 0 {
					t.Fatalf("canceled turn lateMark invoked %d times, want 0", lateCalls.Load())
				}
				if bgCalls.Load() != 2 || savedCalls.Load() != 4 || turnCCalls.Load() != 3 {
					t.Fatalf("unexpected call counts: bg=%d saved=%d turnC=%d", bgCalls.Load(), savedCalls.Load(), turnCCalls.Load())
				}
			})
		})
	}
}

func TestCrossTurnEvalInterruptKeepsSharedChain(t *testing.T) {
	// Verifies that interrupting a running dynamic eval continuation after shared
	// settles still recovers Turn A's surviving .then chain via recoverDroppedReactions.
	cases := []struct {
		name  string
		setup string
		code  string
	}{
		{
			name: "timer settle direct eval",
			setup: `const seen = [];
				let start;
				const trigger = new Promise(r => { start = r });
				const shared = new Promise(r => trigger.then(() => setTimeout(() => r("ok"), 0)));
				const first = shared.then(v => { seen.push(1); return v + "1" });
				const tail = first.then(v => { seen.push(2); return v + "2" })
					.then(v => { seen.push(3); return v + "3" });`,
			code: `start(); await eval("(async () => { await shared; spin() })()")`,
		},
		{
			name: "timer settle indirect eval",
			setup: `const seen = [];
				let start;
				const trigger = new Promise(r => { start = r });
				const shared = new Promise(r => trigger.then(() => setTimeout(() => r("ok"), 0)));
				const first = shared.then(v => { seen.push(1); return v + "1" });
				const tail = first.then(v => { seen.push(2); return v + "2" })
					.then(v => { seen.push(3); return v + "3" });`,
			code: `start(); await (0, eval)("(async (p, f) => { await p; f() })")(shared, spin)`,
		},
		{
			name: "sync settle direct eval",
			setup: `const seen = [];
				let start;
				const shared = new Promise(r => { start = () => r("ok") });
				const first = shared.then(v => { seen.push(1); return v + "1" });
				const tail = first.then(v => { seen.push(2); return v + "2" })
					.then(v => { seen.push(3); return v + "3" });`,
			code: `const task = eval("(async () => { await shared; spin() })()"); start(); await task`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()

				if _, err := s.Submit(t.Context(), mode.Request{Code: tc.setup, Timeout: time.Second}); err != nil {
					t.Fatalf("turn A: %v", err)
				}
				spin := mode.NewSyncFunc("spin", func(ctx context.Context, _ []any) (any, error) {
					s.InterruptTop()
					<-ctx.Done()
					return nil, ctx.Err()
				})
				gotB, errB := s.Submit(t.Context(), mode.Request{
					Code:    `function spin() { seen.push("entered"); inputs.spin() }; ` + tc.code,
					Inputs:  map[string]any{"spin": spin},
					Timeout: time.Second,
				})
				if !errors.Is(errB, mode.ErrInterrupted) || gotB.SessionClosed {
					t.Fatalf("turn B expected soft interrupt: got=%+v err=%v", gotB, errB)
				}
				gotC, errC := s.Submit(t.Context(), mode.Request{
					Code: `const result = await Promise.race([tail, sleep(50).then(() => "pending")]);
						const replay = await tail;
						[await shared, await first, result, replay, seen.join(","), await shared.then(v => v + "!")].join("|")`,
					Timeout: time.Second,
				})
				// Direct eval is AST-rewritten at the call site to route through the
				// isolated await guard (so Turn A's chain finishes 1,2,3 before spin
				// enters), while indirect (0, eval) stays unrewritten and runs mid-drain
				// after stage 2, triggering dropJobs and testing recoverDroppedReactions
				// replaying stage 3 cleanly without duplication.
				wantSeen := "1,2,3,entered"
				if tc.name == "timer settle indirect eval" {
					wantSeen = "1,2,entered,3"
				}
				want := "ok|ok1|ok123|ok123|" + wantSeen + "|ok!"
				if errC != nil || gotC.Value != want || len(gotC.BackgroundLogs) != 0 {
					t.Fatalf("turn C dropped or replayed chain: got=%+v want=%s err=%v", gotC, want, errC)
				}
			})
		})
	}
}

func TestCrossTurnCancelHostPromiseBetweenTurnsAndSubclassNestedThenable(t *testing.T) {
	t.Run("host promise settles between turns", func(t *testing.T) {
		for _, cancelMode := range []string{"timeout", "interruptTop"} {
			t.Run(cancelMode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, err := mode.New(mode.Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer s.Close()

					release := make(chan struct{})
					load := mode.NewFunc("load", func(ctx context.Context, _ []any) (any, error) {
						select {
						case <-release:
							return "ok", nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					})
					_, err = s.Submit(t.Context(), mode.Request{
						Code: `const seen = [];
							const shared = inputs.load();
							const tail = shared.then(v => { seen.push(1); return v + "1" })
								.then(v => { seen.push(2); return v + "2" })
								.then(v => { seen.push(3); return v + "3" });`,
						Inputs:  map[string]any{"load": load},
						Timeout: time.Minute,
					})
					if err != nil {
						t.Fatalf("turn A: %v", err)
					}

					var markCalls atomic.Int32
					mark := mode.NewSyncFunc("mark", func(context.Context, []any) (any, error) {
						markCalls.Add(1)
						return "marked", nil
					})
					cancelTurnB(t, s, cancelMode, mode.Request{
						Code:   `await eval("(async () => { await shared; seen.push('late'); await { then(r) { inputs.mark(); r() } } })()")`,
						Inputs: map[string]any{"mark": mark},
					})

					// Settle the host Promise while no foreground turn is active.
					close(release)
					synctest.Wait()

					gotC, err := s.Submit(t.Context(), mode.Request{
						Code:    `[await tail, await shared.then(v => v + "!"), seen.join(",")].join("|")`,
						Timeout: time.Second,
					})
					if err != nil || gotC.SessionClosed {
						t.Fatalf("turn C: got=%+v err=%v", gotC, err)
					}
					parts := strings.Split(gotC.Value.(string), "|")
					filteredSeen, lateCount, _ := countAndFilterSeen(parts[2])
					if parts[0] != "ok123" || parts[1] != "ok!" || filteredSeen != "1,2,3" {
						t.Fatalf("unexpected turn C result: %q", gotC.Value)
					}
					if markCalls.Load() != 0 {
						t.Fatalf("between-turns settlement allowed late host call: %d", markCalls.Load())
					}
					t.Logf("between-turns cancel=%s: lateWrites=%d markCalls=%d seen=%s",
						cancelMode, lateCount, markCalls.Load(), parts[2])
				})
			})
		}
	})

	t.Run("failed subclass nested thenable without eval", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()

			var markCalls atomic.Int32
			mark := mode.NewSyncFunc("mark", func(context.Context, []any) (any, error) {
				markCalls.Add(1)
				return "stolen", nil
			})
			_, err = s.Submit(t.Context(), mode.Request{
				Code: `let release;
					class Sub extends Promise {}
					const src = new Sub(r => { release = r });
					const p1 = src.then(() => ({ then(r1) { r1({ then(r2) { inputs.mark(); r2("bad") } }) } }));
					throw Error("failed")`,
				Inputs: map[string]any{"mark": mark},
			})
			if !errors.Is(err, mode.ErrRuntime) {
				t.Fatalf("turn 1: %v", err)
			}
			if _, err := s.Submit(t.Context(), mode.Request{Code: `const p2 = src.then(() => "good");`}); err != nil {
				t.Fatalf("turn 2: %v", err)
			}
			gotC, err := s.Submit(t.Context(), mode.Request{
				Code:    `release(); [await p1.catch(e => String(e).includes("canceled")), await p2].join("|")`,
				Timeout: time.Second,
			})
			if err != nil || gotC.Value != "true|good" || markCalls.Load() != 0 || len(gotC.BackgroundLogs) != 0 {
				t.Fatalf("failed subclass nested thenable borrowed scope: got=%+v err=%v calls=%d", gotC, err, markCalls.Load())
			}
		})
	})
}

func TestCrossTurnCancelDeepNestedThenableCannotBorrowLiveScope(t *testing.T) {
	// Finding #1 regression: a canceled eval continuation with 3+ levels of
	// native thenables must never borrow Turn C's scope even when Turn C also
	// runs multi-level raw `new Promise` (or `eval`) thenables calling host
	// functions on each wave, in either execution order.
	cases := []struct {
		name      string
		turnBCode string
		turnCCode string
		wantPings int32
	}{
		{
			name:      "3-level eval vs Turn C 2-level new Promise (release first)",
			turnBCode: `await eval("(async () => { await shared; await {then(a){a({then(b){b({then(c){inputs.mark({ get x() { seen.push('arg-getter'); return 1 } }); c()}})}})}} })()")`,
			turnCCode: `release(); new Promise(r => r({then(a){inputs.ping(); a({then(b){inputs.ping(); b()}})}})); 42`,
			wantPings: 2,
		},
		{
			name:      "3-level eval vs Turn C 2-level new Promise (new Promise first)",
			turnBCode: `await eval("(async () => { await shared; await {then(a){a({then(b){b({then(c){inputs.mark({ get x() { seen.push('arg-getter'); return 1 } }); c()}})}})}} })()")`,
			turnCCode: `new Promise(r => r({then(a){inputs.ping(); a({then(b){inputs.ping(); b()}})}})); release(); 42`,
			wantPings: 2,
		},
		{
			name:      "4-level eval vs Turn C 3-level new Promise",
			turnBCode: `await eval("(async () => { await shared; await {then(a){a({then(b){b({then(c){c({then(d){inputs.mark({ get x() { seen.push('arg-getter'); return 1 } }); d()}})}})}})}} })()")`,
			turnCCode: `release(); new Promise(r => r({then(a){inputs.ping(); a({then(b){inputs.ping(); b({then(c){inputs.ping(); c()}})}})}})); 42`,
			wantPings: 3,
		},
		{
			name:      "3-level eval vs Turn C 2-level eval thenable",
			turnBCode: `await eval("(async () => { await shared; await {then(a){a({then(b){b({then(c){inputs.mark(); c()}})}})}} })()")`,
			turnCCode: `release(); eval("(async () => { await {then(a){inputs.ping(); a({then(b){inputs.ping(); b()}})}} })()"); 42`,
			wantPings: 2,
		},
	}

	for _, cancelMode := range []string{"timeout", "interruptTop"} {
		for _, tc := range cases {
			t.Run(cancelMode+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, err := mode.New(mode.Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer s.Close()

					if _, err := s.Submit(t.Context(), mode.Request{
						Code:    `let release; const seen = []; const shared = new Promise(r => { release = r });`,
						Timeout: time.Second,
					}); err != nil {
						t.Fatalf("turn A: %v", err)
					}

					var markCalls, pingCalls atomic.Int32
					mark := mode.NewSyncFunc("mark", func(context.Context, []any) (any, error) {
						markCalls.Add(1)
						return "stolen", nil
					})
					ping := mode.NewSyncFunc("ping", func(ctx context.Context, _ []any) (any, error) {
						if engine.IsBackgroundHostCall(ctx) {
							t.Errorf("Turn C ping ran as background host call")
						}
						pingCalls.Add(1)
						return "pong", nil
					})

					cancelTurnB(t, s, cancelMode, mode.Request{
						Code:   tc.turnBCode,
						Inputs: map[string]any{"mark": mark},
					})

					gotC, err := s.Submit(t.Context(), mode.Request{
						Code:    tc.turnCCode,
						Inputs:  map[string]any{"ping": ping},
						Timeout: time.Second,
					})
					if err != nil || gotC.SessionClosed || gotC.ExitRequested || gotC.Value != int64(42) {
						t.Fatalf("turn C failed: got=%+v err=%v", gotC, err)
					}
					gotSeen, err := s.Submit(t.Context(), mode.Request{Code: `seen.join(",")`, Timeout: time.Second})
					if err != nil {
						t.Fatalf("check seen: %v", err)
					}
					if strings.Contains(gotSeen.Value.(string), "arg-getter") {
						t.Fatalf("canceled deep thenable evaluated arg getter: seen=%q", gotSeen.Value)
					}
					if markCalls.Load() != 0 {
						t.Fatalf("canceled deep thenable invoked mark %d times, want 0", markCalls.Load())
					}
					if pingCalls.Load() != tc.wantPings {
						t.Fatalf("Turn C ping calls=%d, want %d", pingCalls.Load(), tc.wantPings)
					}
				})
			})
		}
	}
}

func TestCrossTurnSubclassAndSilentOuterThenableIsolation(t *testing.T) {
	// Finding #2a: completed turn's Promise subclass returning a 2-level
	// thenable without any host call in the outer layer must keep Turn A's
	// background scope & deadline, and must never invoke exit() on Turn C.
	for _, decl := range []struct {
		name string
		code string
	}{
		{"plain subclass", `class Sub extends Promise {}`},
		{"custom species subclass", `class Sub extends Promise { static get [Symbol.species]() { return Sub } }`},
	} {
		t.Run("completed "+decl.name+" nested thenable cannot exit Turn C", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()

				deadline := time.Now().Add(time.Minute)
				ctxA, cancelA := context.WithDeadline(t.Context(), deadline)
				defer cancelA()
				var bgCalls atomic.Int32
				bgCheck := mode.NewSyncFunc("bgCheck", func(ctx context.Context, _ []any) (any, error) {
					bgCalls.Add(1)
					d, ok := ctx.Deadline()
					if !engine.IsBackgroundHostCall(ctx) || !ok || !d.Equal(deadline) {
						t.Errorf("inner thenable lost Turn A background scope/deadline: bg=%v ok=%v d=%v want=%v",
							engine.IsBackgroundHostCall(ctx), ok, d, deadline)
					}
					return int64(42), nil
				})

				_, err = s.Submit(ctxA, mode.Request{
					Code: `let release; ` + decl.code + `;
						const src = new Sub(r => { release = r });
						const saved = src.then(() => ({ then(r) { r({ then(next) { exit(99); next(inputs.bgCheck()) } }) } }));`,
					Inputs: map[string]any{"bgCheck": bgCheck},
				})
				if err != nil {
					t.Fatalf("turn A: %v", err)
				}

				gotC, err := s.Submit(t.Context(), mode.Request{
					Code:    `release(); await sleep(5); [42, await saved].join("|")`,
					Timeout: time.Second,
				})
				if err != nil || gotC.SessionClosed || gotC.ExitRequested || gotC.Value != "42|42" {
					t.Fatalf("turn C affected by completed subclass nested thenable: got=%+v err=%v", gotC, err)
				}
				if bgCalls.Load() != 1 {
					t.Fatalf("bgCheck calls=%d, want 1", bgCalls.Load())
				}
			})
		})
	}

	// Finding #2b: Turn C's own 2-level raw `new Promise` thenable with no host
	// call in level 1 must still succeed in Turn C's foreground scope when a
	// canceled Turn B eval continuation runs in the same drain.
	for _, cancelMode := range []string{"timeout", "interruptTop"} {
		t.Run("Turn C silent-outer new Promise alongside canceled eval/"+cancelMode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()

				if _, err := s.Submit(t.Context(), mode.Request{
					Code:    `let release; const shared = new Promise(r => { release = r });`,
					Timeout: time.Second,
				}); err != nil {
					t.Fatalf("turn A: %v", err)
				}

				var markCalls, workCalls atomic.Int32
				mark := mode.NewSyncFunc("mark", func(context.Context, []any) (any, error) {
					markCalls.Add(1)
					return "stolen", nil
				})
				work := mode.NewSyncFunc("work", func(ctx context.Context, _ []any) (any, error) {
					if engine.IsBackgroundHostCall(ctx) {
						t.Errorf("Turn C work ran in background scope")
					}
					workCalls.Add(1)
					return "ok", nil
				})

				cancelTurnB(t, s, cancelMode, mode.Request{
					Code:   `await eval("(async () => { await shared; await { then(r) { inputs.mark(); r() } } })()")`,
					Inputs: map[string]any{"mark": mark},
				})

				gotC, err := s.Submit(t.Context(), mode.Request{
					Code: `release();
						const p = new Promise(r => r({ then(r1) { r1({ then(r2) { r2(inputs.work()) } }) } }));
						await p`,
					Inputs:  map[string]any{"work": work},
					Timeout: time.Second,
				})
				if err != nil || gotC.SessionClosed || gotC.Value != "ok" {
					t.Fatalf("turn C silent-outer new Promise failed: got=%+v err=%v", gotC, err)
				}
				if markCalls.Load() != 0 || workCalls.Load() != 1 {
					t.Fatalf("markCalls=%d (want 0) workCalls=%d (want 1)", markCalls.Load(), workCalls.Load())
				}
			})
		})
	}

	// Finding #2c: completed Turn A's `shared.then(() => new Promise(2-level thenable))`
	// must keep Turn A's background scope even when canceled Turn B's eval runs in
	// the same drain (in both A-before-B and B-before-A registration orders).
	for _, cancelMode := range []string{"timeout", "interruptTop"} {
		for _, aFirst := range []bool{true, false} {
			order := "A_before_B"
			if !aFirst {
				order = "B_before_A"
			}
			t.Run("completed Turn A raw new Promise alongside canceled eval/"+order+"/"+cancelMode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, err := mode.New(mode.Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer s.Close()

					if _, err := s.Submit(t.Context(), mode.Request{
						Code:    `let release; const shared = new Promise(r => { release = r });`,
						Timeout: time.Second,
					}); err != nil {
						t.Fatalf("setup: %v", err)
					}

					deadline := time.Now().Add(time.Minute)
					ctxA, cancelA := context.WithDeadline(t.Context(), deadline)
					defer cancelA()
					var bgCalls, markCalls atomic.Int32
					bgWork := mode.NewSyncFunc("bgWork", func(ctx context.Context, _ []any) (any, error) {
						bgCalls.Add(1)
						d, ok := ctx.Deadline()
						if !engine.IsBackgroundHostCall(ctx) || !ok || !d.Equal(deadline) {
							t.Errorf("Turn A raw new Promise lost background scope/deadline: bg=%v ok=%v d=%v want=%v",
								engine.IsBackgroundHostCall(ctx), ok, d, deadline)
						}
						return "bg-ok", nil
					})
					mark := mode.NewSyncFunc("mark", func(context.Context, []any) (any, error) {
						markCalls.Add(1)
						return "stolen", nil
					})

					registerA := func() {
						_, err := s.Submit(ctxA, mode.Request{
							Code: `globalThis.pA = shared.then(() => new Promise(r => r({
								then(r1) {
									r1({ then(r2) { exit(99); r2(Promise.resolve().then(() => inputs.bgWork())) } });
								}
							})));`,
							Inputs: map[string]any{"bgWork": bgWork},
						})
						if err != nil {
							t.Fatalf("register A: %v", err)
						}
					}
					registerB := func() {
						cancelTurnB(t, s, cancelMode, mode.Request{
							Code:   `await eval("(async () => { await shared; await { then(r1) { r1({ then(r2) { inputs.mark(); r2() } }) } } })()")`,
							Inputs: map[string]any{"mark": mark},
						})
					}
					if aFirst {
						registerA()
						registerB()
					} else {
						registerB()
						registerA()
					}

					gotC, err := s.Submit(t.Context(), mode.Request{
						Code:    `release(); await pA`,
						Timeout: time.Second,
					})
					if err != nil || gotC.SessionClosed || gotC.ExitRequested || gotC.Value != "bg-ok" {
						t.Fatalf("turn C failed: got=%+v err=%v", gotC, err)
					}
					if markCalls.Load() != 0 || bgCalls.Load() != 1 {
						t.Fatalf("markCalls=%d (want 0) bgCalls=%d (want 1)", markCalls.Load(), bgCalls.Load())
					}
				})
			})
		}
	}
}

func TestCrossTurnForegroundSubclassBeforeFailedSubclass(t *testing.T) {
	// Finding #4 regression: a foreground turn's Promise subclass callback
	// running ahead of a failed turn's subclass callback in the same batch must
	// not inherit the failed turn's stopped scope.
	for _, decl := range []struct {
		name string
		code string
	}{
		{"plain subclass", `class Sub extends Promise {}`},
		{"custom species subclass", `class Sub extends Promise { static get [Symbol.species]() { return Sub } }`},
	} {
		t.Run(decl.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()

				_, err = s.Submit(t.Context(), mode.Request{
					Code: `let release; ` + decl.code + `;
						const old = new Sub(r => { release = r });
						const oldResult = old.then(() => 1);
						throw Error("failed")`,
				})
				if !errors.Is(err, mode.ErrRuntime) {
					t.Fatalf("turn A expected runtime error: %v", err)
				}

				var workCalls atomic.Int32
				work := mode.NewSyncFunc("work", func(ctx context.Context, _ []any) (any, error) {
					if engine.IsBackgroundHostCall(ctx) {
						t.Errorf("foreground subclass work ran as background")
					}
					workCalls.Add(1)
					return "ok", nil
				})

				gotC, err := s.Submit(t.Context(), mode.Request{
					Code: `const seen = [];
						const local = new Sub(r => r()).then(() => ({
							then(r) {
								try { seen.push(inputs.work()) } catch { seen.push("blocked") }
								r();
							}
						}));
						release();
						await sleep(5);
						seen.join(",")`,
					Inputs:  map[string]any{"work": work},
					Timeout: time.Second,
				})
				if err != nil || gotC.SessionClosed || gotC.Value != "ok" || workCalls.Load() != 1 {
					t.Fatalf("foreground subclass blocked by failed turn: got=%+v err=%v calls=%d", gotC, err, workCalls.Load())
				}
			})
		})
	}
}
