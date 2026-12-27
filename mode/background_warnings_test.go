package mode_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode"
)

func TestAsyncHostResultRequiresOriginalFulfillment(t *testing.T) {
	page := mode.NewFunc("page", func(context.Context, []any) (any, error) {
		return mode.HostResult{Value: []any{42}, SourceWarning: &mode.SourceWarning{Source: "page"}}, nil
	})
	for _, tc := range []struct {
		name, getter, want string
		warnings           int
	}{
		{"throw", `throw Error("getter")`, "Error: getter", 0},
		{"reject", `return (_, reject) => reject("rejected")`, "rejected", 0},
		{"substitute", `return resolve => resolve("replacement")`, "replacement", 0},
		{"later", `return resolve => setTimeout(() => resolve("later"), 0)`, "later", 0},
		{"ordinary", `return 123`, "42", 1},
		{"freeze", `if (Object.hasOwn(this, "then")) throw Error("visible guard"); Object.freeze(this)`, "42", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := mode.Run(t.Context(), mode.Options{}, mode.Request{
				Inputs: map[string]any{"page": page}, Timeout: 2 * time.Second,
				Code: `
					let reads = 0;
					Object.defineProperty(Array.prototype, "then", { configurable: true,
						get() { reads++; ` + tc.getter + ` }
					});
					const value = await inputs.page().then(
						v => Array.isArray(v) ? String(v[0]) : v, e => String(e));
					delete Array.prototype.then;
					return reads + "/" + value;
				`,
			})
			if err != nil || res.Value != "1/"+tc.want || len(res.SourceWarnings) != tc.warnings || len(res.BackgroundSourceWarnings) != 0 {
				t.Fatalf("delivery: %+v, err=%v", res, err)
			}
		})
	}
}

func TestAsyncSourceWarningPreservesGetterStack(t *testing.T) {
	for _, wantWarnings := range []int{0, 1} {
		synctest.Test(t, func(t *testing.T) {
			page := mode.NewFunc("page", func(context.Context, []any) (any, error) {
				v := mode.HostResult{Value: []any{42}}
				if wantWarnings == 1 {
					v.SourceWarning = &mode.SourceWarning{Source: "page"}
				}
				return v, nil
			})
			res, err := mode.Run(t.Context(), mode.Options{MaxCallStackSize: 16}, mode.Request{
				Inputs: map[string]any{"page": page}, Timeout: time.Second,
				Code: `
					let reads = 0;
					function dive(n) { return n ? dive(n-1) : 0 }
					Object.defineProperty(Array.prototype, "then", {
						get() { reads++; return dive(15) }
					});
					const page = await inputs.page();
					return reads + "/" + page[0];
				`,
			})
			if err != nil || res.Value != "1/42" || len(res.SourceWarnings) != wantWarnings || len(res.BackgroundSourceWarnings) != 0 {
				t.Fatalf("want %d warnings: %+v, err=%v", wantWarnings, res, err)
			}
		})
	}
}

func TestAsyncHostGetterStackOverflowEndsTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{MaxCallStackSize: 16})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		page := mode.NewFunc("page", func(context.Context, []any) (any, error) {
			return mode.HostResult{Value: []any{1}, SourceWarning: &mode.SourceWarning{Source: "page"}}, nil
		})
		got, err := s.Submit(t.Context(), mode.Request{
			Inputs: map[string]any{"page": page}, Timeout: time.Second,
			Code: `let reads = 0;
			function overflow() { return overflow() }
			Object.defineProperty(Array.prototype, "then", { configurable: true,
				get() { reads++; return overflow() }
			});
			await inputs.page();`,
		})
		if !errors.Is(err, mode.ErrRuntime) || !strings.Contains(err.Error(), "RangeError") ||
			got.SessionClosed || len(got.SourceWarnings) != 0 || len(got.BackgroundSourceWarnings) != 0 {
			t.Fatalf("overflow: %+v, err=%v", got, err)
		}
		checkActivity(t, s, mode.BackgroundActivity{State: "idle", UnconfirmedCalls: 1})
		next, err := s.Submit(t.Context(), mode.Request{Code: `delete Array.prototype.then; reads`, Timeout: time.Second})
		if err != nil || next.Value != int64(1) || len(next.BackgroundLogs) != 0 || len(next.BackgroundSourceWarnings) != 0 {
			t.Fatalf("after overflow: %+v, err=%v", next, err)
		}
	})
}

func TestBackgroundHostGetterStackOverflowDoesNotEndAnotherTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{MaxCallStackSize: 16})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		page := mode.NewFunc("page", func(context.Context, []any) (any, error) {
			time.Sleep(time.Millisecond)
			return []any{1}, nil
		})
		_, err = s.Submit(t.Context(), mode.Request{Inputs: map[string]any{"page": page}, Code: `
			function overflow() { return overflow() }
			Object.defineProperty(Array.prototype, "then", { get() { return overflow() } });
			const saved = inputs.page();`})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Submit(t.Context(), mode.Request{Code: "await sleep(10); 42", Timeout: time.Second})
		if err != nil || got.Value != int64(42) || len(got.Logs) != 0 {
			t.Fatalf("unrelated turn: %+v, err=%v", got, err)
		}
		checkActivity(t, s, mode.BackgroundActivity{State: "idle", UnconfirmedCalls: 1})
		next, err := s.Submit(t.Context(), mode.Request{Code: "42"})
		if err != nil || len(next.BackgroundLogs) != 1 || !strings.Contains(next.BackgroundLogs[0].Message, "RangeError") {
			t.Fatalf("background delivery error: %+v, err=%v", next, err)
		}
	})
}

func TestSavedHostOverflowRejectsSubscribers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{MaxCallStackSize: 16})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		page := mode.NewFunc("page", func(context.Context, []any) (any, error) {
			time.Sleep(time.Millisecond)
			return mode.HostResult{Value: []any{1}, SourceWarning: &mode.SourceWarning{Source: "page"}}, nil
		})
		_, err = s.Submit(t.Context(), mode.Request{Inputs: map[string]any{"page": page}, Code: `
			let reads = 0;
			function overflow() { return overflow() }
			Object.defineProperty(Array.prototype, "then", { configurable: true,
				get() { reads++; return overflow() }
			});
			const saved = inputs.page(), derived = saved.then(v => v);
		`})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Submit(t.Context(), mode.Request{Timeout: time.Second, Code: `
			const sibling = saved.catch(e => e);
			const chained = derived.catch(e => e);
			let reason;
			try { await saved } catch (e) { reason = e }
			delete Array.prototype.then;
			return reason instanceof RangeError && await sibling === reason &&
				await chained === reason && reads === 1;
		`})
		if err != nil || got.Value != true || got.SessionClosed || len(got.SourceWarnings)+len(got.BackgroundSourceWarnings) != 0 {
			t.Fatalf("subscribers: %+v, err=%v", got, err)
		}
		checkActivity(t, s, mode.BackgroundActivity{State: "idle", UnconfirmedCalls: 1})
		late, err := s.Submit(t.Context(), mode.Request{Code: "await saved.catch(e => e === reason)", Timeout: time.Second})
		if err != nil || late.Value != true || len(late.BackgroundSourceWarnings) != 0 ||
			len(late.BackgroundLogs) != 1 || !strings.Contains(late.BackgroundLogs[0].Message, "RangeError") {
			t.Fatalf("late subscriber: %+v, err=%v", late, err)
		}
	})
}

func TestAsyncSourceWarningSoftInterrupt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		page := mode.NewFunc("page", func(ctx context.Context, args []any) (any, error) {
			name := args[0].(string)
			if name == "late" {
				<-ctx.Done() // Ignore cancellation and try to deliver anyway.
			}
			return mode.HostResult{Value: 1, SourceWarning: &mode.SourceWarning{Source: name}}, nil
		})
		res, err := s.Submit(t.Context(), mode.Request{
			Inputs: map[string]any{"page": page}, Timeout: time.Second,
			Code: `await inputs.page("delivered"); await inputs.page("late")`,
		})
		if !errors.Is(err, mode.ErrTimeout) || !res.StatePartial || res.SessionClosed ||
			len(res.SourceWarnings) != 1 || res.SourceWarnings[0].Source != "delivered" || len(res.BackgroundSourceWarnings) != 0 {
			t.Fatalf("soft interrupt: %+v, err=%v", res, err)
		}
		synctest.Wait()
		next, err := s.Submit(t.Context(), mode.Request{Code: "42"})
		if err != nil || next.Value != int64(42) || len(next.SourceWarnings) != 0 || len(next.BackgroundSourceWarnings) != 0 {
			t.Fatalf("abandoned call leaked: %+v, err=%v", next, err)
		}
	})
}

func TestBackgroundSourceWarningsBoundedByOrigin(t *testing.T) {
	s, err := mode.New(mode.Options{
		MaxBackgroundLogBytes: 1, MaxLogBytes: 1, MaxResultBytes: 16,
		Redact: func(v string) string { return strings.ReplaceAll(v, "private", strings.Repeat("界", 600)) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	page := func(_ context.Context, args []any) (any, error) {
		return mode.HostResult{Value: 1, SourceWarning: &mode.SourceWarning{
			Source: "private", Reason: "private", Hint: "private", NextOffset: int(args[0].(int64)),
		}}, nil
	}
	run := func(req mode.Request) mode.Result {
		t.Helper()
		req.Timeout = 2 * time.Second
		res, err := s.Submit(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// Disjoint internal scopes and a jump in the public sequence model
	// bootstrap and a VM rebuilt with existing history.
	run(mode.Request{Internal: true, Code: "void 0"})
	first := run(mode.Request{MinTurnSeq: 40, Inputs: map[string]any{"page": mode.NewFunc("page", page)}, Code: `
		let release;
		const gate = new Promise(r => { release = r });
		const first = gate.then(() => inputs.page(1));
	`})
	second := run(mode.Request{Inputs: map[string]any{"page": mode.NewSyncFunc("page", page)}, Code: `
		const second = first.then(() => new Promise(done => setTimeout(() => {
			for (const i of [1,1,2,3,4,5,6,7,8,8]) inputs.page(i);
			done();
		}, 0)));
	`})
	setup := run(mode.Request{Internal: true, Code: "release(); await second"})
	if first.TurnSeq != 40 || second.TurnSeq != 41 || len(setup.BackgroundSourceWarnings) != 0 || len(setup.SourceWarnings) != 0 {
		t.Fatalf("setup consumed background receipts: %+v", setup)
	}
	res, err := s.Submit(t.Context(), mode.Request{Code: `throw Error("unrelated")`})
	if !errors.Is(err, mode.ErrRuntime) || len(res.SourceWarnings) != 0 || res.SourceWarningsDropped != 0 ||
		len(res.BackgroundSourceWarnings) != 8 || res.BackgroundSourceWarningsDropped != 2 || res.Truncated {
		t.Fatalf("unrelated error: %+v, err=%v", res, err)
	}
	for i, w := range res.BackgroundSourceWarnings {
		turn, offset := second.TurnSeq, i
		if i == 0 {
			turn, offset = first.TurnSeq, 1
		}
		if w.TurnSeq != turn || w.NextOffset != offset || w.Truncated ||
			w.Source != strings.Repeat("界", 21) || w.Reason != w.Source || len(w.Hint) != 510 || !utf8.ValidString(w.Hint) {
			t.Fatalf("receipt %d: %+v", i, w)
		}
	}
	next := run(mode.Request{Code: "await first"})
	if next.Value != int64(1) || len(next.SourceWarnings) != 0 || len(next.BackgroundSourceWarnings) != 0 || next.BackgroundSourceWarningsDropped != 0 {
		t.Fatalf("warnings delivered twice: %+v", next)
	}
}

// Queue results behind one synchronous loop job. The same warning belongs
// to two completed turns and the current turn, never the canceled subscriber.
func TestBackgroundSourceWarningsConcurrentSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := mode.NewStaticRegistry(nil)
		if err := reg.RegisterSource("/node_modules/watch/index.js", []byte(`
			module.exports = async (p, seen, label) => {
				try { return await p }
				catch { return "rejected" }
				finally { seen.push(label) }
			};`)); err != nil {
			t.Fatal(err)
		}
		s, err := mode.New(mode.Options{Modules: reg})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		gate := make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		defer release()
		warning := mode.SourceWarning{Source: "page", Truncated: true, NextOffset: 1}
		page := mode.NewFunc("page", func(_ context.Context, args []any) (any, error) {
			<-gate // even the canceled call attempts delivery
			if args[0] == "bad" {
				return nil, errors.New("failed")
			}
			return mode.HostResult{Value: args[0], SourceWarning: &warning}, nil
		})
		inputs := map[string]any{"page": page}
		first, err := s.Submit(t.Context(), mode.Request{Inputs: inputs, Code: `
			const watch = require("watch"), seen = [];
			const a = inputs.page("A"), bad = inputs.page("bad");
		`})
		if err != nil {
			t.Fatal(err)
		}
		second, err := s.Submit(t.Context(), mode.Request{Inputs: inputs, Code: `const b = inputs.page("B")`})
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Submit(t.Context(), mode.Request{Inputs: inputs, Timeout: time.Second, Code: `
			const abandoned = inputs.page("discard");
			setImmediate(async () => { seen.push("started"); await a; seen.push("late") });
			await watch(bad, seen, "canceled");
		`})
		if !errors.Is(err, mode.ErrTimeout) {
			t.Fatalf("subscriber: %v", err)
		}
		queued := mode.BackgroundActivity{State: "running", PendingCalls: 3, UnconfirmedCalls: 1}
		checkActivity(t, s, queued)
		deliver := mode.NewSyncFunc("deliver", func(context.Context, []any) (any, error) {
			release()
			synctest.Wait()
			if got := s.BackgroundActivity(); got != queued {
				t.Errorf("settlements queued behind current job: %+v, want %+v", got, queued)
			}
			return nil, nil
		})
		got, err := s.Submit(t.Context(), mode.Request{
			Inputs: map[string]any{"page": page, "deliver": deliver}, Timeout: time.Second, Code: `
				const fresh = watch(bad, seen, "fresh");
				const current = inputs.page("C");
				inputs.deliver();
				const values = await Promise.all([a, b, current, fresh]);
				[...values, ...seen].join("|")
			`,
		})
		if err != nil || got.Value != "A|B|C|rejected|started|fresh" || len(got.SourceWarnings) != 1 ||
			got.SourceWarnings[0] != warning || len(got.BackgroundSourceWarnings) != 2 || got.BackgroundSourceWarningsDropped != 0 {
			t.Fatalf("settlement: %+v, err=%v", got, err)
		}
		want := map[int64]bool{first.TurnSeq: true, second.TurnSeq: true}
		for _, w := range got.BackgroundSourceWarnings {
			if !want[w.TurnSeq] || w.SourceWarning != warning {
				t.Fatalf("wrong or duplicate origin: %+v", got.BackgroundSourceWarnings)
			}
			delete(want, w.TurnSeq)
		}
		checkActivity(t, s, mode.BackgroundActivity{State: "idle", UnconfirmedCalls: 1})
		next, err := s.Submit(t.Context(), mode.Request{Code: `seen.join("|")`})
		if err != nil || next.Value != "started|fresh" || len(next.BackgroundLogs) != 0 ||
			len(next.BackgroundSourceWarnings) != 0 || next.BackgroundSourceWarningsDropped != 0 {
			t.Fatalf("late continuation or receipt: %+v, err=%v", next, err)
		}
	})
}
