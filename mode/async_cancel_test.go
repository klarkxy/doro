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
