package mode_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestCompletedPassthroughDoesNotDelayLaterAwaits(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Submit(t.Context(), mode.Request{
		Code: `class Derived extends Promise {}
			const reason = {}, value = {};
			const chain = Derived.resolve(value).then().catch(() => false);
			const rejected = Promise.reject(reason).then(null, 1).catch(e => e === reason);
			[chain instanceof Derived, (await chain) === value, await rejected].join("|")`, Timeout: time.Second,
	})
	if err != nil || got.Value != "true|true|true" || len(got.BackgroundLogs) != 0 {
		t.Fatalf("changed pass-through: %+v err=%v", got, err)
	}
	got, err = s.Submit(t.Context(), mode.Request{
		Code: `const order = [];
			Promise.resolve().then(() => order.push("first")).then(() => order.push("chain"));
			await 0;
			order.push("await");
			await sleep(0);
			order.join("|")`, Timeout: time.Second,
	})
	if err != nil || got.Value != "first|await|chain" {
		t.Fatalf("stale subscription: %+v err=%v", got, err)
	}
}

func TestIsolatedAwaitCanHandleRejectionBeforeReporting(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Submit(t.Context(), mode.Request{Code: `
		let release;
		const peer = new Promise(r => { release = r }).then(() => 1);`})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Submit(t.Context(), mode.Request{Code: `
		const caught = Promise.reject("caught later");
		await 0;
		const value = await caught.catch(() => 41);
		release();
		Promise.reject("unobserved");
		value + await peer`, Timeout: time.Second})
	if err != nil || got.Value != int64(42) {
		t.Fatalf("foreground: %+v err=%v", got, err)
	}
	next, err := s.Submit(t.Context(), mode.Request{Code: "123", Timeout: time.Second})
	logs := append(got.BackgroundLogs, next.BackgroundLogs...)
	if err != nil || next.Value != int64(123) || len(logs) != 1 || !strings.Contains(logs[0].Message, "unobserved") {
		t.Fatalf("unexpected rejection report: %+v logs=%v err=%v", next, logs, err)
	}
}

func TestIsolatedAwaitPrecedesTimers(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Submit(t.Context(), mode.Request{Code: `
		let release;
		const shared = new Promise(r => { release = r });
		const peer = shared.then(v => v + 1).then(v => v + 2);`})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Submit(t.Context(), mode.Request{Code: `
		const order = [];
		setImmediate(() => order.push("timer"));
		const ready = Promise.resolve("ready");
		let reads = 0;
		Object.defineProperty(ready, "constructor", { get() { reads++; return Promise } });
		release(1);
		order.push(await ready, reads);
		await sleep(5);
		[await peer, ...order].join("|")`, Timeout: time.Second})
	if err != nil || got.Value != "4|ready|1|timer" {
		t.Fatalf("isolated await: %+v err=%v", got, err)
	}
}

func TestReadyAwaitPreservesOtherTurns(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"plain", `release("ok"); await 0; stop()`},
		{"fulfilled", `release("ok"); await Promise.resolve(1); stop()`},
		{"inside subscriber", `await Promise.resolve().then(async () => {
			release("ok"); await 1; stop()
		})`},
		{"queued first", `const work = (async () => { await 1; stop() })(); release("ok"); await work`},
		{"pending", `const work = (async () => { await shared; stop() })(); release("ok"); await work`},
		{"rejected", `release("ok"); try { await Promise.reject(1) } catch { stop() }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				_, err = s.Submit(t.Context(), mode.Request{Code: `
					let release;
					const shared = new Promise(r => { release = r }), seen = [];
					const chain = shared.then(v => { seen.push(1); return v + "1" })
						.then(v => { seen.push(2); return v + "2" })
						.then(v => { seen.push(3); return v + "3" });`})
				if err != nil {
					t.Fatal(err)
				}
				stop := mode.NewSyncFunc("stop", func(ctx context.Context, _ []any) (any, error) {
					s.InterruptTop()
					<-ctx.Done()
					return nil, ctx.Err()
				})
				got, err := s.Submit(t.Context(), mode.Request{
					Code:   `function stop() { inputs.stop(); seen.push("late") }; ` + tc.code,
					Inputs: map[string]any{"stop": stop}, Timeout: time.Second,
				})
				if !errors.Is(err, mode.ErrInterrupted) || got.SessionClosed {
					t.Fatalf("soft interrupt: %+v err=%v", got, err)
				}
				got, err = s.Submit(t.Context(), mode.Request{
					Code: `[await chain, await shared, ...seen].join("|")`, Timeout: time.Second,
				})
				if err != nil || got.Value != "ok123|ok|1|2|3" || len(got.BackgroundLogs) != 0 {
					t.Fatalf("lost peer or replayed work: %+v err=%v", got, err)
				}
			})
		})
	}
}

func TestLastAwaitReportsOnlyUnhandledRejections(t *testing.T) {
	for _, start := range []string{`await 0;`, `for await (const x of [1]) break;`, `const [x] = [1];`} {
		for _, finish := range []string{"return 42", "throw Error('foreground')"} {
			t.Run(start+"/"+finish, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				_, err = s.Submit(t.Context(), mode.Request{Code: `const peer = new Promise(() => {}).then(() => 1)`})
				if err != nil {
					t.Fatal(err)
				}
				got, err := s.Submit(t.Context(), mode.Request{Code: start + `
					const caught = Promise.reject("caught in same drain");
					Promise.reject("detached");
					Promise.resolve().then(() => {}).then(() => caught.catch(() => {}));
					` + finish, Timeout: time.Second})
				if finish == "return 42" && (err != nil || got.Value != int64(42)) || finish != "return 42" && !errors.Is(err, mode.ErrRuntime) {
					t.Fatalf("foreground: %+v err=%v", got, err)
				}
				next, err := s.Submit(t.Context(), mode.Request{Code: "1", Timeout: time.Second})
				if err != nil || len(next.BackgroundLogs) != 1 || !strings.Contains(next.BackgroundLogs[0].Message, "detached") {
					t.Fatalf("rejection reports: %+v err=%v", next.BackgroundLogs, err)
				}
			})
		}
	}
}
