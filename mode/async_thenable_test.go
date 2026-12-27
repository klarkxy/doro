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
