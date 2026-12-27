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
		// which reads plain.then once more, matching ECMAScript PromiseResolve.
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

func TestCrossTurnResolutionOrderAndIdentity(t *testing.T) {
	for _, tc := range []struct{ name, setup, check, want string }{
		{"race", `
			const plain = {};
			const a = source.then(() => plain), b = source.then(() => 2);
			const winner = Promise.race([a,b]);`, `String((await winner) === plain)`, "true"},
		{"thenable after sibling", `
			const seen = [];
			const a = source.then(() => {
				seen.push("first");
				return {then(resolve) {seen.push("adopt");resolve(1)}}
			});
			const b = source.then(() => {seen.push("second");return 2});
			const winner = Promise.race([a,b]);`, `[await winner,...seen].join("|")`, "2|first|second|adopt"},
		{"read before sibling", `
			const seen = [], plain = {get then(){seen.push("get")}};
			const a = source.then(() => plain);
			const edit = source.then(() => {seen.push("edit");Object.defineProperty(plain,"then",{value:r=>r(9)})});`,
			`[(await a) === plain,...seen].join("|")`, "true|get|edit"},
		{"subclass resolver", `
			const plain = {};
			class Custom extends Promise {
				constructor(f) { super((resolve,reject) => f(v => resolve(v === plain ? "original" : "other"), reject)) }
			}
			source.constructor = { [Symbol.species]: Custom };
			const a = source.then(() => plain);`, `[a instanceof Custom,await a].join("|")`, "true|original"},
		{"custom species", `
			const plain = {};
			let received;
			function Custom(f) { f(v => { received = v }, () => {}) }
			source.constructor = { [Symbol.species]: Custom };
			const a = source.then(() => plain);`, `await 0; [a instanceof Custom, received === plain].join("|")`, "true|true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			_, err = s.Submit(t.Context(), mode.Request{Code: `
				let release;
				const source = new Promise(r=>{release=r});
			` + tc.setup, Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.Submit(t.Context(), mode.Request{Code: "release();" + tc.check, Timeout: time.Second})
			if err != nil || got.Value != tc.want || len(got.BackgroundLogs) != 0 {
				t.Fatalf("value=%v, want %s, logs=%v, err=%v", got.Value, tc.want, got.BackgroundLogs, err)
			}
		})
	}
}

func TestFailedPassthroughCannotBorrowResolverTurn(t *testing.T) {
	for _, chain := range []string{"upstream.then()", "upstream.catch(() => 0)"} {
		t.Run(chain, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			check := mode.NewSyncFunc("work", func(context.Context, []any) (any, error) {
				t.Error("failed passthrough borrowed a live turn")
				return "ran", nil
			})
			_, err = s.Submit(t.Context(), mode.Request{Code: `
				let release;
				const upstream = new Promise(r => { release = r }).then(v => v);`})
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.Submit(t.Context(), mode.Request{Code: `
				const saved = ` + chain + `;
				const work = inputs.work;
				throw Error("failed")`, Inputs: map[string]any{"work": check}})
			if !errors.Is(err, mode.ErrRuntime) {
				t.Fatalf("setup: %v", err)
			}
			got, err := s.Submit(t.Context(), mode.Request{Code: `
				let reads = 0;
				release({get then() {
					if (++reads === 3) {
						try { work() } catch { return r => r("blocked") }
						return r => r("allowed")
					}
				}});
				await saved`, Timeout: time.Second})
			if err != nil || got.Value != "blocked" || len(got.BackgroundLogs) != 0 {
				t.Fatalf("value=%v, logs=%v err=%v", got.Value, got.BackgroundLogs, err)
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

func TestFailedCustomReactionCannotBorrowResolverTurn(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{`class Source extends Promise {}`, "blocked|blocked"},
		{`class Source extends Promise { static get [Symbol.species]() { return Promise } }`, "blocked|blocked"},
		{`class Source extends Promise { static get [Symbol.species]() {
			return class extends Promise { constructor(f) { super((r,j) => f(v => { check("resolve"); r(v) },j)) } }
		} }`, "blocked|blocked|blocked"},
	} {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		work := mode.NewSyncFunc("work", func(context.Context, []any) (any, error) { return "ran", nil })
		_, err = s.Submit(t.Context(), mode.Request{Code: `
			const seen = [];
			function check(name) { try { seen.push(name+":"+inputs.work()) } catch { seen.push("blocked") } }
			` + tc.source + `
			let release;
			const source = new Source(r=>{release=r});
			const saved = source.then(() => ({get then(){
				check("get");
				return resolve => {check("call");resolve(42)}
			}}));
			throw Error("failed")`, Inputs: map[string]any{"work": work}})
		if !errors.Is(err, mode.ErrRuntime) {
			t.Fatal(err)
		}
		got, err := s.Submit(t.Context(), mode.Request{Code: `
			release();
			await 0;
			seen.join("|")`, Timeout: time.Second})
		s.Close()
		if err != nil || got.Value != tc.want || len(got.BackgroundLogs) != 0 {
			t.Errorf("custom resolver %s: value=%v want=%s err=%v", tc.source, got.Value, tc.want, err)
		}
	}
}

func TestConcurrentReactionLifetimes(t *testing.T) {
	for _, kind := range []string{"Promise", "class extends Promise {}"} {
		t.Run(kind, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			deadline := time.Now().Add(time.Minute)
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			work := mode.NewSyncFunc("work", func(ctx context.Context, _ []any) (any, error) {
				if d, ok := ctx.Deadline(); ok && d.Equal(deadline) && engine.IsBackgroundHostCall(ctx) {
					return "original", nil
				}
				return "wrong", nil
			})
			_, err = s.Submit(t.Context(), mode.Request{Code: `
				let release;
				const source = new (` + kind + `)(r=>{release=r});
				function make(work) {
					return {then(r) {
						let outer;
						try {outer = work()} catch { outer = "blocked" }
						r({then(next) {
							let inner;
							try {inner = work()} catch { inner = "blocked" }
							next(outer + "," + inner)
						}})
					}}
				}
				const first = source.then(() => make(inputs.work));
				throw Error("failed")`, Inputs: map[string]any{"work": work}})
			if !errors.Is(err, mode.ErrRuntime) {
				t.Fatal(err)
			}
			_, err = s.Submit(ctx, mode.Request{Code: `const second = source.then(() => make(inputs.work));`, Inputs: map[string]any{"work": work}})
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.Submit(t.Context(), mode.Request{Code: `
				release();
				[await first, await second].join("|")`, Timeout: time.Second})
			if err != nil || got.Value != "blocked,blocked|original,original" || len(got.BackgroundLogs) != 0 {
				t.Fatalf("mixed reaction lifetimes: value=%v err=%v logs=%v", got.Value, err, got.BackgroundLogs)
			}
		})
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

func TestSettledSubscriberLeavesUnrelatedThenablesAlone(t *testing.T) {
	for _, out := range []string{"1", "{}", "{then(r) {r(1)}}"} {
		t.Run(out, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			_, err = s.Submit(t.Context(), mode.Request{Code: `
				let release;
				const saved = new Promise(r=>{release=r}).then(() => (` + out + `));
				throw Error("failed")`})
			if !errors.Is(err, mode.ErrRuntime) {
				t.Fatal(err)
			}
			work := mode.NewSyncFunc("work", func(ctx context.Context, _ []any) (any, error) { return !engine.IsBackgroundHostCall(ctx), nil })
			got, err := s.Submit(t.Context(), mode.Request{Code: `
				release();
				const current = Promise.resolve({then(resolve){resolve(inputs.work())}});
				await current`, Inputs: map[string]any{"work": work}, Timeout: time.Second})
			if err != nil || got.Value != true {
				t.Fatalf("unrelated thenable: value=%v err=%v", got.Value, err)
			}
		})
	}
}

func TestSilentThenablesDoNotKeepQueueAlive(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Submit(t.Context(), mode.Request{Code: `
		let release;
		const source = new Promise(r=>{release=r});
		const pending = source.then(() => ({then(){}}));`})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Submit(t.Context(), mode.Request{Code: `
		const other = source.then(() => ({then(){}}));
		release(); await sleep(1); 42`, Timeout: time.Second})
	if err != nil || got.Value != int64(42) {
		t.Fatalf("pending thenables starved a timer: %+v err=%v", got, err)
	}
}

func TestCrossTurnSubscriberQueueOrder(t *testing.T) {
	for _, tc := range []struct{ name, first, second, settle, want string }{
		{"adoption follows sibling",
			`return {get then() { seen.push("get"); return r => { seen.push("adopt"); r(1) } }}`,
			`const b = source.then(() => { seen.push("second"); return 2 });`,
			`release();`, "2|first|get|second|adopt"},
		{"later native job",
			`return 1`,
			`let finish; const b = new Promise(r => { finish = r });`,
			`release(); finish({then(r) { seen.push("native"); r(2) }});`, "1|first|native"},
		{"later custom constructor",
			`return 1`,
			`source.constructor = { [Symbol.species]: Promise };
			const b = source.then(() => { seen.push("custom"); return 2 });`,
			`release();`, "1|first|custom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := catalogSession(t, nil)
			for _, code := range []string{
				`let release; const seen = [], source = new Promise(r => { release = r });
				const a = source.then(() => { seen.push("first"); ` + tc.first + ` });`,
				tc.second + `const winner = Promise.race([a,b]);`,
			} {
				if _, err := s.Submit(t.Context(), mode.Request{Code: code, Timeout: time.Second}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.Submit(t.Context(), mode.Request{
				Code: tc.settle + `[await winner, ...seen].join("|")`, Timeout: time.Second,
			})
			if err != nil || got.Value != tc.want || len(got.BackgroundLogs) != 0 {
				t.Fatalf("got %v, want %s, logs=%v, err=%v", got.Value, tc.want, got.BackgroundLogs, err)
			}
		})
	}
}
