package mode_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestQueuedAwaitStopsWithSubscriber(t *testing.T) {
	for _, signal := range []string{"exit(7)", "inputs.stop()"} {
		for _, tc := range []struct{ name, code string }{
			// Put stop ahead of the native continuation, after the gate's check.
			{"pending", `const p = Promise.resolve().then(() => {
				queueStop();
				return 1;
			});
			await p; seen.push("top")`},
			{"nested", `await Promise.resolve().then(() => {
				(async () => { await 1; seen.push("nested") })();
				stop();
			})`},
			{"rejected", `queueStop(); await Promise.reject("error")`},
			{"nested rejection", `await Promise.resolve().then(async () => {
				queueStop();
				try { await Promise.reject("error") } catch { seen.push("nested catch") }
			})`},
		} {
			t.Run(signal+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, err := mode.New(mode.Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer s.Close()
					_, err = s.Submit(t.Context(), mode.Request{Code: `
						const seen = [];
						let release;
						const peer = new Promise(r => { release = r })
							.then(v => v + "1").then(v => v + "2");`})
					if err != nil {
						t.Fatal(err)
					}
					stop := mode.NewSyncFunc("stop", func(ctx context.Context, _ []any) (any, error) {
						s.InterruptTop()
						<-ctx.Done()
						return nil, ctx.Err()
					})
					got, err := s.Submit(t.Context(), mode.Request{
						Code: `function stop() { seen.push("stop"); release("p"); ` + signal + ` }
							function queueStop() { Promise.resolve().then(() => { Promise.resolve().then(stop) }) }
							try { ` + tc.code + ` } catch { seen.push("catch") } finally { seen.push("finally") }`,
						Inputs: map[string]any{"stop": stop}, Timeout: time.Second,
					})
					if got.SessionClosed {
						t.Fatalf("unexpected shutdown: %+v", got)
					}
					if signal == "exit(7)" {
						if err != nil || !got.ExitRequested || got.ExitCode != 7 {
							t.Fatalf("expected exit: %+v, err=%v", got, err)
						}
					} else if !errors.Is(err, mode.ErrInterrupted) {
						t.Fatalf("expected soft interrupt: %+v, err=%v", got, err)
					}
					got, err = s.Submit(t.Context(), mode.Request{
						Code: `[await peer, ...seen].join("|")`, Timeout: time.Second,
					})
					if err != nil || got.Value != "p12|stop" || len(got.BackgroundLogs) != 0 {
						t.Fatalf("pending peer or late continuation: %+v, err=%v", got, err)
					}
				})
			})
		}
	}
}

// No pending subscriptions from other turns: exercise the inline path.
func TestStoppedAwaitCannotReachUserCode(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"overridden constructor", `const p = Promise.resolve(1);
			p.constructor = null;
			p.then = (_, reject) => { Promise.resolve().then(stop); reject("error") };
			try { await p } catch { seen.push("catch") } finally { seen.push("finally") }`},
		{"array binding", `Promise.resolve().then(stop); const [x = await 1] = []`},
		{"object binding", `Promise.resolve().then(stop); const {x = await 1} = {}`},
		{"reject", `Promise.resolve().then(() => { Promise.resolve().then(stop) });
			try { await Promise.reject(1) } catch { seen.push("catch") } finally { seen.push("finally") }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			got, err := s.Submit(t.Context(), mode.Request{
				Code: `const seen = []; function stop() { seen.push("stop"); exit(7) }
				` + tc.code + `; seen.push("late")`, Timeout: time.Second})
			if err != nil || !got.ExitRequested || got.ExitCode != 7 || got.SessionClosed {
				t.Fatalf("expected exit: %+v err=%v", got, err)
			}
			got, err = s.Submit(t.Context(), mode.Request{Code: `seen.join("|")`, Timeout: time.Second})
			if err != nil || got.Value != "stop" || len(got.BackgroundLogs) != 0 {
				t.Fatalf("late continuation: %+v err=%v", got, err)
			}
		})
	}
}

func TestAwaitDoesNotConsultSpeciesOrRepeatConstructorLookup(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Submit(t.Context(), mode.Request{Code: `
		// Let the host subscribe to the submission before instrumenting its inner awaits.
		await sleep(1);
		let reads = 0;
		const results = [], error = {};
		const species = Object.getOwnPropertyDescriptor(Promise, Symbol.species);
		Object.defineProperty(Promise, Symbol.species, {get() { throw Error("species") }});
		for (const p of [Promise.resolve(42), Promise.reject(error), sleep(1)]) {
			Object.defineProperty(p, "constructor", {get() { reads++; return Promise }});
			try { results.push(await p) } catch (e) { results.push(e === error) }
		}
		Object.defineProperty(Promise, Symbol.species, species);
		[reads, ...results].join("|")`, Timeout: time.Second})
	if err != nil || got.Value != "3|42|true|" || len(got.BackgroundLogs) != 0 {
		t.Fatalf("await constructor or species: %+v, err=%v", got, err)
	}
}

func TestAwaitCompletionPreservesValuesAndOrder(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Submit(t.Context(), mode.Request{Code: `
		const events = [], reason = {get then() { throw Error("read rejection.then") }};
		Promise.resolve().then(() => events.push("a")).then(() => events.push("b"))
			.then(() => events.push("c"));
		try { await Promise.reject(reason) } catch (e) { events.push(e === reason) }
		let reads = 0;
		const value = {get then() { reads++ }};
		const v = await Promise.resolve().then(() => value);
		[...events, v === value, reads].join("|")`, Timeout: time.Second})
	if err != nil || got.Value != "a|b|true|c|true|1" || len(got.BackgroundLogs) != 0 {
		t.Fatalf("changed completion: %+v, err=%v", got, err)
	}
}

func TestPrivateAwaitPromisesIgnorePrototypeConstructor(t *testing.T) {
	for _, name := range []string{"inline", "cross turn"} {
		t.Run(name, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if name == "cross turn" {
				if _, err := s.Submit(t.Context(), mode.Request{Code: `const peer = new Promise(() => {}).then(() => 1)`}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.Submit(t.Context(), mode.Request{Code: `
				await sleep(1);
				const custom = Promise.resolve(1);
				custom.constructor = null;
				custom.then = resolve => resolve(42);
				const proto = Object.getOwnPropertyDescriptor(Promise.prototype, "constructor");
				const species = Object.getOwnPropertyDescriptor(Promise, Symbol.species);
				class Sub extends Promise { then(resolve) { resolve(7) } }
				const sub = Sub.resolve(0);
				const out = [];
				try {
					Object.defineProperty(Promise.prototype, "constructor", {get() { throw Error("internal constructor") }});
					Object.defineProperty(Promise, Symbol.species, {get() { throw Error("internal species") }});
					out.push(await 1, await custom, await sub, await {then(resolve) { resolve(8) }});
				} finally {
					Object.defineProperty(Promise.prototype, "constructor", proto);
					Object.defineProperty(Promise, Symbol.species, species);
				}
				out.join("|")`, Timeout: time.Second})
			if err != nil || got.Value != "1|42|7|8" || len(got.BackgroundLogs) != 0 {
				t.Fatalf("private promise exposed: %+v err=%v", got, err)
			}
		})
	}
}

func TestInterruptedSubscriberStopsQueuedThenable(t *testing.T) {
	for _, shared := range []bool{false, true} {
		modeName := "single"
		if shared {
			modeName = "shared"
		}
		for _, signal := range []string{"exit(7)", "inputs.stop()"} {
			cases := []struct{ name, code string }{
				{"await thenable", `Promise.resolve().then(() => stop());
					await {then(resolve) { seen.push("late"); resolve(1) }}`},
				{"Promise.resolve thenable", `Promise.resolve().then(() => stop());
					Promise.resolve({then(resolve) { seen.push("late"); resolve(1) }});
					await new Promise(() => {})`},
				{"reaction returning thenable", `Promise.resolve().then(() => ({then(resolve) { seen.push("late"); resolve(1) }}));
					Promise.resolve().then(() => stop());
					await new Promise(() => {})`},
			}
			if !shared {
				cases = append(cases, struct{ name, code string }{
					"raw new Promise thenable", `Promise.resolve().then(() => stop());
						new Promise(r => r({then(resolve) { seen.push("late"); resolve(1) }}));
						await new Promise(() => {})`,
				})
			}
			for _, tc := range cases {
				t.Run(modeName+"/"+signal+"/"+tc.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						s, err := mode.New(mode.Options{})
						if err != nil {
							t.Fatal(err)
						}
						defer s.Close()
						setup := `const seen = []; let release = () => {};`
						if shared {
							setup = `const seen = []; let release;
								const peer = new Promise(r => { release = r }).then(v => v + "1").then(v => v + "2");`
						}
						if _, err := s.Submit(t.Context(), mode.Request{Code: setup}); err != nil {
							t.Fatal(err)
						}
						stop := mode.NewSyncFunc("stop", func(ctx context.Context, _ []any) (any, error) {
							s.InterruptTop()
							<-ctx.Done()
							return nil, ctx.Err()
						})
						got, err := s.Submit(t.Context(), mode.Request{
							Code:   `function stop() { seen.push("stop"); release("p"); ` + signal + ` }; ` + tc.code,
							Inputs: map[string]any{"stop": stop}, Timeout: time.Second,
						})
						if got.SessionClosed {
							t.Fatalf("unexpected shutdown: %+v", got)
						}
						if signal == "exit(7)" {
							if err != nil || !got.ExitRequested || got.ExitCode != 7 {
								t.Fatalf("expected exit: %+v err=%v", got, err)
							}
						} else if !errors.Is(err, mode.ErrInterrupted) {
							t.Fatalf("expected soft interrupt: %+v err=%v", got, err)
						}
						checkCode := `seen.join("|")`
						want := "stop"
						if shared {
							checkCode = `[await Promise.race([peer, sleep(50).then(() => "lost")]), ...seen].join("|")`
							want = "p12|stop"
						}
						got, err = s.Submit(t.Context(), mode.Request{Code: checkCode, Timeout: time.Second})
						if err != nil || got.Value != want || len(got.BackgroundLogs) != 0 {
							t.Fatalf("late thenable or lost peer: got=%v want=%s logs=%v err=%v", got.Value, want, got.BackgroundLogs, err)
						}
					})
				})
			}
		}
	}
}

func TestAwaitRespectsPromiseSubclassThenAndInterrupt(t *testing.T) {
	t.Run("pending subclass single turn", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			got, err := s.Submit(t.Context(), mode.Request{
				Code: `class DelayedSub extends Promise { then(ok) { setTimeout(() => ok(99), 20) } }
					let rel;
					const p = new DelayedSub(r => { rel = r });
					setTimeout(() => rel(21), 5);
					await p`,
				Timeout: time.Second,
			})
			if err != nil || got.Value != int64(99) || len(got.BackgroundLogs) != 0 {
				t.Fatalf("subclass then bypassed: got=%v logs=%v err=%v", got.Value, got.BackgroundLogs, err)
			}
		})
	})

	t.Run("fulfilled subclass shared batch and for-await", func(t *testing.T) {
		for _, tc := range []struct{ name, code string }{
			{"await", `try { await RejectSub.resolve("leaked-internal"); return "bypassed" } catch (e) { return e.message }`},
			{"for-await", `try { for await (const x of [RejectSub.resolve("leaked-internal")]) return x; return "empty" } catch (e) { return e.message }`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, err := mode.New(mode.Options{})
					if err != nil {
						t.Fatal(err)
					}
					defer s.Close()
					if _, err := s.Submit(t.Context(), mode.Request{Code: `
						const peer = new Promise(() => {}).then(() => 1);
						class RejectSub extends Promise {
							then(ok, bad) { setTimeout(() => bad(new Error("denied")), 20) }
						}`}); err != nil {
						t.Fatal(err)
					}
					got, err := s.Submit(t.Context(), mode.Request{Code: tc.code, Timeout: time.Second})
					if err != nil || got.Value != "denied" || len(got.BackgroundLogs) != 0 {
						t.Fatalf("subclass rejection bypassed: got=%v logs=%v err=%v", got.Value, got.BackgroundLogs, err)
					}
				})
			})
		}
	})

	t.Run("shared batch subclass interrupt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err := s.Submit(t.Context(), mode.Request{Code: `
				const seen = [];
				let release;
				const peer = new Promise(r => { release = r }).then(v => v + "1");
				class LateSub extends Promise { then(ok) { seen.push("late"); ok(1) } }`}); err != nil {
				t.Fatal(err)
			}
			stop := mode.NewSyncFunc("stop", func(ctx context.Context, _ []any) (any, error) {
				s.InterruptTop()
				<-ctx.Done()
				return nil, ctx.Err()
			})
			got, err := s.Submit(t.Context(), mode.Request{
				Code: `Promise.resolve().then(() => { seen.push("stop"); release("p"); inputs.stop() });
					await LateSub.resolve(0)`,
				Inputs:  map[string]any{"stop": stop},
				Timeout: time.Second,
			})
			if !errors.Is(err, mode.ErrInterrupted) || got.SessionClosed {
				t.Fatalf("expected soft interrupt: %+v err=%v", got, err)
			}
			got, err = s.Submit(t.Context(), mode.Request{
				Code:    `[await Promise.race([peer, sleep(50).then(() => "lost")]), ...seen].join("|")`,
				Timeout: time.Second,
			})
			if err != nil || got.Value != "p1|stop" || len(got.BackgroundLogs) != 0 {
				t.Fatalf("late subclass then or lost peer: got=%v logs=%v err=%v", got.Value, got.BackgroundLogs, err)
			}
		})
	})

	t.Run("constructor getter returning subclass", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			got, err := s.Submit(t.Context(), mode.Request{
				Code: `class Sub extends Promise {}
					let rel;
					const p = new Promise(r => { rel = r });
					Object.defineProperty(p, "constructor", { get() { return Sub } });
					p.then = ok => { setTimeout(() => ok(77), 20) };
					setTimeout(() => rel(11), 5);
					await p`,
				Timeout: time.Second,
			})
			if err != nil || got.Value != int64(77) || len(got.BackgroundLogs) != 0 {
				t.Fatalf("constructor getter subclass then bypassed: got=%v logs=%v err=%v", got.Value, got.BackgroundLogs, err)
			}
		})
	})
}
