package mode_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/mode/internal/engine"
)

func TestReturnedThenableKeepsRegisteringTurn(t *testing.T) {
	for _, failed := range []bool{true, false} {
		name := "completed"
		if failed {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var calls atomic.Int32
			deadline := time.Now().Add(time.Minute)
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			work := mode.NewSyncFunc("work", func(ctx context.Context, _ []any) (any, error) {
				calls.Add(1)
				d, ok := ctx.Deadline()
				if !engine.IsBackgroundHostCall(ctx) || !ok || !d.Equal(deadline) {
					t.Errorf("borrowed foreground or deadline: background=%v deadline=%v", engine.IsBackgroundHostCall(ctx), d)
				}
				return "ok", nil
			})
			code := `let release;
				const seen = [];
				function check(where) {
					try { seen.push(where + ":" + inputs.work()) } catch { seen.push(where + ":blocked") }
				}
				const obj = {get then() {
					check("get");
					return function(resolve,reject) {
						check("then");
						seen.push(this === obj);
						resolve({then(next) { check("nested"); next(42) }});
						reject("ignored");
					}
				}};
				const saved = new Promise(r => { release = r }).then(() => obj);`
			if failed {
				code += `throw Error("failed")`
			}
			_, err = s.Submit(ctx, mode.Request{Code: code, Inputs: map[string]any{"work": work}})
			if failed && !errors.Is(err, mode.ErrRuntime) || !failed && err != nil {
				t.Fatalf("setup: %v", err)
			}
			got, err := s.Submit(t.Context(), mode.Request{Code: `release();[await saved,...seen].join("|")`, Timeout: time.Second})
			want, n := "42|get:ok|then:ok|true|nested:ok", int32(3)
			if failed {
				want, n = "42|get:blocked|then:blocked|true|nested:blocked", 0
			}
			if err != nil || got.Value != want || calls.Load() != n || len(got.BackgroundLogs) != 0 {
				t.Fatalf("thenable: %+v, err=%v calls=%d", got, err, calls.Load())
			}
		})
	}
}

func TestCrossTurnReactionResolution(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Submit(t.Context(), mode.Request{Code: `
		let release, reads = 0;
		class Derived extends Promise {}
		const src = new Derived(r => { release = r });
		const plain = {get then() { reads++ }};
		const reason = {};
		const value = src.then(() => plain);
		const initial = value.then(v => v === plain && reads === 1);
		const bad = src.then(() => ({get then() { throw reason }})).catch(e => e === reason);
		const rejected = src.then(() => ({then() { throw reason }})).catch(e => e === reason);
		const cycle = src.then(() => cycle);
		const checked = cycle.catch(e => e instanceof TypeError);
		const nested = src.then(() => Promise.resolve(42));`})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Submit(t.Context(), mode.Request{Code: `
		release();
		// Awaiting a subclass adopts its value into a native Promise,
		// which reads plain.then once more, just as in unmodified goja.
		[value instanceof Derived, await initial, (await value) === plain, reads, await bad, await rejected,
			await checked, await nested].join("|")`, Timeout: time.Second})
	if err != nil || got.Value != "true|true|true|2|true|true|true|42" || len(got.BackgroundLogs) != 0 {
		t.Fatalf("resolution: %+v err=%v", got, err)
	}
}

func TestDetachedAwaitThenableKeepsDeadline(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Submit(t.Context(), mode.Request{Code: `const peer = new Promise(() => {}).then(() => 1)`}); err != nil {
		t.Fatal(err)
	}
	resume := make(chan struct{})
	block := mode.NewSyncFunc("block", func(ctx context.Context, _ []any) (any, error) {
		select {
		case <-resume:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	deadline := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	check := mode.NewSyncFunc("check", func(ctx context.Context, _ []any) (any, error) {
		d, ok := ctx.Deadline()
		return ok && d.Equal(deadline) && engine.IsBackgroundHostCall(ctx), nil
	})
	_, err = s.Submit(ctx, mode.Request{Code: `
		(async () => {await 0; inputs.block()})();
		const saved = (async () => {await 0; return {then(resolve){resolve(inputs.check())}}})();`,
		Inputs: map[string]any{"block": block, "check": check}})
	close(resume) // The second isolated await cannot start until LeaveScope.
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Submit(t.Context(), mode.Request{Code: "await saved", Timeout: time.Second})
	if err != nil || got.Value != true || len(got.BackgroundLogs) != 0 {
		t.Fatalf("lost detached deadline: %+v err=%v", got, err)
	}
}

func TestExitCannotDiscardPendingAdoption(t *testing.T) {
	for _, chain := range []string{`source.then()`, `source.catch(() => 0)`, `source.then(() => Promise.resolve(42))`} {
		t.Run(chain, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			_, err = s.Submit(t.Context(), mode.Request{Code: `
				let release;
				const source = new Promise(resolve => {release = resolve});
				const saved = ` + chain + `;`})
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.Submit(t.Context(), mode.Request{Code: `
				let reads = 0;
				release({get then(){
					if (++reads > 1) return resolve => resolve({then(next){next(42)}})
				}});
				Promise.resolve().then(async () => { await 0; exit(7) });
				await new Promise(() => {})`, Timeout: time.Second})
			if err != nil || got.SessionClosed || !got.ExitRequested || got.ExitCode != 7 {
				t.Fatalf("exit: %+v err=%v", got, err)
			}
			got, err = s.Submit(t.Context(), mode.Request{
				Code: `await Promise.race([saved, sleep(25).then(() => "lost")])`, Timeout: time.Second})
			if err != nil || got.Value != int64(42) || len(got.BackgroundLogs) != 0 {
				t.Fatalf("lost adoption: %+v err=%v", got, err)
			}
		})
	}
}

func TestSleepReactionAdoptionKeepsDeadline(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	deadline := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	work := mode.NewSyncFunc("work", func(ctx context.Context, _ []any) (any, error) {
		d, ok := ctx.Deadline()
		return ok && d.Equal(deadline) && engine.IsBackgroundHostCall(ctx), nil
	})
	_, err = s.Submit(ctx, mode.Request{Code: `
		const saved = sleep(5).then(() => ({then(resolve){resolve(inputs.work())}}));`,
		Inputs: map[string]any{"work": work}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Submit(t.Context(), mode.Request{Code: "await saved", Timeout: time.Second})
	if err != nil || got.Value != true || len(got.BackgroundLogs) != 0 {
		t.Fatalf("lost timer deadline: %+v err=%v", got, err)
	}
}

func TestBackgroundAwaitCannotBorrowSettlingTurn(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	work := mode.NewSyncFunc("work", func(context.Context, []any) (any, error) {
		t.Error("failed turn started work after a background await")
		return "ran", nil
	})
	_, err = s.Submit(t.Context(), mode.Request{Code: `
		let start, finish, ready;
		const wait = new Promise(r=>{finish=r});
		const started = new Promise(r=>{ready=r});
		const saved = new Promise(r=>{start=r}).then(async () => {
			ready();
			await wait;
			return {then(r) { try {r(inputs.work())} catch {r("blocked")} }}
		});
		throw Error("failed")`, Inputs: map[string]any{"work": work}})
	if !errors.Is(err, mode.ErrRuntime) {
		t.Fatal(err)
	}
	got, err := s.Submit(t.Context(), mode.Request{Code: `start(); await started; finish(); await saved`, Timeout: time.Second})
	if err != nil || got.Value != "blocked" || len(got.BackgroundLogs) != 0 {
		t.Fatalf("background await: value=%v err=%v logs=%v", got.Value, err, got.BackgroundLogs)
	}
}
