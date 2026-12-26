package mode_test

import (
	"errors"
	"github.com/klarkxy/doro/mode"
	"testing"
	"testing/synctest"
	"time"
)

func TestInterruptedAwaitInNestedSyntax(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"private receiver", `class Box {
			#value = 1;
			async read() { (await p, this).#value; seen.push("private") }
		}
		await new Box().read()`},
		{"yield", `function* gen() { yield (async () => { await p; seen.push("yield") })() }
			await gen().next().value`},
		{"function rest", `function run(...[job = (async () => { await p; seen.push("param") })()]) { return job }
			await run()`},
		{"arrow rest", `const run = (...[job = (async () => { await p; seen.push("param") })()]) => job;
			await run()`},
		{"for of", `for (const [job = (async () => { await p; seen.push("of") })()] of [[]]) await job`},
		{"for in", `for (const {job = (async () => { await p; seen.push("in") })()} in {a:1}) await job`},
		{"array rest receiver", `[...(await p).target] = [1,2]; seen.push("array")`},
		{"object rest key", `const box = {}; ({...box[await p]} = {a:1}); seen.push("object")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				_, err = s.Submit(t.Context(), mode.Request{Code: `
					const seen = [];
					let release;
					const p = new Promise(r => { release = r });`})
				if err != nil {
					t.Fatal(err)
				}
				got, err := s.Submit(t.Context(), mode.Request{Code: tc.code, Timeout: time.Millisecond})
				if !errors.Is(err, mode.ErrTimeout) || got.SessionClosed {
					t.Fatalf("expected soft timeout, got %+v err=%v", got, err)
				}
				got, err = s.Submit(t.Context(), mode.Request{Code: `release({}); await sleep(1); seen.join("|")`, Timeout: time.Second})
				if err != nil || got.Value != "" || len(got.BackgroundLogs) != 0 {
					t.Fatalf("late continuation: %+v err=%v", got, err)
				}
				// The same body must still run when its calling turn is live.
				got, err = s.Submit(t.Context(), mode.Request{Code: tc.code + "\n;seen.length", Timeout: time.Second})
				if err != nil || got.Value != int64(1) || len(got.BackgroundLogs) != 0 {
					t.Fatalf("live continuation: %+v err=%v", got, err)
				}
			})
		})
	}
}
