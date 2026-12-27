package mode_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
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
