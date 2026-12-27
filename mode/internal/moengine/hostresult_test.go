package moengine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moejs"
)

func TestHostResultDefinitionFailureReturnsError(t *testing.T) {
	// Force a collision past validation. Neither a panic nor a recorded
	// warning is acceptable when JS never received the array.
	pv := preparedValue{kind: kindArray, objVal: []preparedEntry{
		{key: "same", val: preparedValue{kind: kindInt, iVal: 1}},
		{key: "same", val: preparedValue{kind: kindInt, iVal: 2}},
	}}
	scope := new(evalScope)
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	_, err := new(Runtime).deliverHostResult(vm, scope, pv, &SourceWarning{Source: "invalid"})
	if err == nil || len(scope.sourceWarnings) != 0 {
		t.Fatalf("error=%v warnings=%v", err, scope.sourceWarnings)
	}
}

func TestHostResultConcurrentWarningHandoff(t *testing.T) {
	// Model a forced return racing the last delivery on the event loop.
	// The transferred slice belongs exclusively to the caller, including
	// during redaction, even if the detached handler eventually returns.
	for range 100 {
		scope := new(evalScope)
		scope.recordSourceWarning(SourceWarning{Source: "first"})
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			for i := 1; i <= 12; i++ {
				scope.recordSourceWarning(SourceWarning{Source: "later", NextOffset: i})
			}
		})
		close(start)
		var res ExecResult
		scope.takeSourceWarnings(&res)
		res.SourceWarnings[0].Source = "redacted"
		wg.Wait()
		if len(res.SourceWarnings) > maxSourceWarnings || len(scope.sourceWarnings) != 0 ||
			res.SourceWarnings[0].Source != "redacted" || res.SourceWarningsDropped != scope.sourceWarningsDropped {
			t.Fatalf("unstable receipt: %+v", res)
		}
	}
}

func TestHostResult_ArrayPropertiesAndSourceWarnings(t *testing.T) {
	page := func(_ context.Context, _ []any) (any, error) {
		return HostResult{
			Value:           []any{2, 1},
			ArrayProperties: map[string]any{"truncated": true, "nextOffset": 2},
			SourceWarning:   &SourceWarning{Source: "lookup", Reason: "limit", Truncated: true, NextOffset: 2, Hint: "retry"},
		}, nil
	}
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		const rows = await inputs.async();
		const descriptor = Object.getOwnPropertyDescriptor(rows, "truncated");
		if (!Array.isArray(rows) || !rows.truncated || rows.nextOffset !== 2 ||
			!inputs.sync().truncated || descriptor.writable || descriptor.enumerable ||
			descriptor.configurable || Object.keys(rows).join() !== "0,1" ||
			JSON.stringify(rows) !== "[2,1]") throw Error("not a plain array with metadata");
		return await inputs.echo(rows.sort());
	`, map[string]any{
		"sync":  NewSyncFunc("sync", page),
		"async": NewFunc("async", page),
		"echo":  NewFunc("echo", func(_ context.Context, args []any) (any, error) { return args[0], nil }),
	})
	if !reflect.DeepEqual(res.Value, []any{int64(1), int64(2)}) || res.Truncated {
		t.Fatalf("result = %+v", res)
	}
	want := []SourceWarning{{Source: "lookup", Reason: "limit", Truncated: true, NextOffset: 2, Hint: "retry"}}
	if !reflect.DeepEqual(res.SourceWarnings, want) || res.SourceWarningsDropped != 0 {
		t.Fatalf("warnings = %+v dropped=%d", res.SourceWarnings, res.SourceWarningsDropped)
	}
	bgWarnings, bgDropped := r.DrainBackgroundSourceWarnings()
	if len(bgWarnings) != 0 || bgDropped != 0 {
		t.Fatalf("unexpected background warnings: %+v dropped=%d", bgWarnings, bgDropped)
	}

	// Next turn cannot forge warnings via plain objects, and non-enumerable metadata persists.
	res2 := mustEval(t, r, `return {source_warnings: [{source:"lookup"}], truncated: true, offset: rows.nextOffset}`, nil)
	if len(res2.SourceWarnings) != 0 || res2.Value.(map[string]any)["offset"] != int64(2) {
		t.Fatalf("stale or forged warning: %+v", res2)
	}
}

func TestHostResult_ArrayNamesAndPointers(t *testing.T) {
	for _, syncCall := range []bool{false, true} {
		for _, tc := range []struct {
			name    string
			props   map[string]any
			pointer bool
			want    string
		}{
			{"invalid UTF-8", map[string]any{"\xff": 1, "\xfe": 2}, false, "rejected"},
			{"index zero", map[string]any{"0": 1}, true, "rejected"},
			{"length", map[string]any{"length": 42}, false, "rejected"},
			{"map", map[string]any{"map": 1}, false, "rejected"},
			{"extension", map[string]any{"myMethod": 1}, true, "rejected"},
			{"getter", map[string]any{"myGetter": 1}, false, "rejected"},
			{"sort", map[string]any{"sort": false}, true, "rejected"},
			{"constructor", map[string]any{"constructor": 1}, false, "rejected"},
			{"inherited", map[string]any{"hasOwnProperty": nil}, false, "rejected"},
			{"prototype", map[string]any{"__proto__": 1}, true, "rejected"},
			{"then", map[string]any{"then": 1}, false, "rejected"},
			{"serialization", map[string]any{"toJSON": 1}, false, "rejected"},
			{"last index", map[string]any{"4294967294": 1}, false, "rejected"},
			{"non-index", map[string]any{"01": 1, "4294967295": 2, "-0": 3, "1e0": 4}, false, "array"},
			{"pointer", map[string]any{"label": "ok"}, true, "array"},
			{"nil pointer", nil, true, "null"},
		} {
			path := "async/"
			if syncCall {
				path = "sync/"
			}
			t.Run(path+tc.name, func(t *testing.T) {
				r, err := NewRuntime(RuntimeOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				w := SourceWarning{Source: "lookup", Reason: "limit", Truncated: true, Hint: "retry"}
				fn := NewHostFunc(HostFuncOptions{Name: "page", Sync: syncCall}, func(context.Context, []any) (any, error) {
					result := HostResult{Value: []any{"item"}, ArrayProperties: tc.props, SourceWarning: &w}
					if tc.props == nil {
						return (*HostResult)(nil), nil
					}
					if tc.pointer {
						return &result, nil
					}
					return result, nil
				})
				res := mustEval(t, r, `
					Array.prototype.myMethod = function() {};
					let reads = 0;
					Object.defineProperty(Array.prototype, "myGetter", {get() { reads++; }});
					let rows;
					try {
						rows = inputs.sync ? inputs.page() : await inputs.page();
					} catch(e) { return reads ? "called getter" : "rejected" }
					if (rows === null) return "null";
					if (!Array.isArray(rows) || rows.length !== 1 || rows[0] !== "item" ||
						"SourceWarning" in rows || Object.keys(rows).join() !== "0") return "bad envelope";
					if (rows.label !== "ok" && [rows["01"], rows["4294967295"], rows["-0"], rows["1e0"]].join() !== "1,2,3,4") return "bad names";
					return "array";
				`, map[string]any{"page": fn, "sync": syncCall})
				var want []SourceWarning
				if tc.want == "array" {
					want = []SourceWarning{w}
				}
				bg, _ := r.DrainBackgroundSourceWarnings()
				if res.Value != tc.want || !reflect.DeepEqual(res.SourceWarnings, want) || len(bg) != 0 {
					t.Fatalf("want %s, got value=%v warnings=%+v bg=%+v", tc.want, res.Value, res.SourceWarnings, bg)
				}
			})
		}
	}
}

func TestHostResult_ArrayPropertyCheckDoesNotReadLazyStack(t *testing.T) {
	for _, syncCall := range []bool{false, true} {
		r, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		fn := NewHostFunc(HostFuncOptions{Name: "page", Sync: syncCall}, func(context.Context, []any) (any, error) {
			return HostResult{
				Value:           []any{},
				ArrayProperties: map[string]any{"stack": "ok"},
				SourceWarning:   &SourceWarning{Source: "page"},
			}, nil
		})
		res := mustEval(t, r, `
			let reads = 0, rejected = 0;
			const original = Object.getPrototypeOf(Array.prototype);
			const lazy = new Error();
			for (const key of ["name", "message"]) {
				Object.defineProperty(lazy, key, { get() { reads++; return key } });
			}
			const proxy = new Proxy({}, {
				getOwnPropertyDescriptor() { reads++ },
				getPrototypeOf() { reads++; return null }
			});
			Object.prototype.hasOwnProperty = () => { reads++; return false };
			for (const proto of [lazy, proxy]) {
				Object.setPrototypeOf(Array.prototype, proto);
				try { await inputs.page() } catch { rejected++ }
			}
			Object.setPrototypeOf(Array.prototype, original);
			return [rejected, reads, (await inputs.page()).stack].join("|");
		`, map[string]any{"page": fn})
		if res.Value != "2|0|ok" || len(res.SourceWarnings) != 1 {
			t.Fatalf("sync=%t: %+v", syncCall, res)
		}
	}
}

func TestHostResult_ArrayPropertiesValidateTogether(t *testing.T) {
	for name, props := range map[string]map[string]any{
		"index":        {"0": 1},
		"length":       {"length": 42},
		"unsafe":       {"total": MaxSafeInteger + 1},
		"function":     {"fn": NewFunc("fn", nil)},
		"sharedBudget": {"info": strings.Repeat("x", 60)},
	} {
		t.Run(name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{InputLimits: InputLimits{MaxBytes: 128}})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			fn := NewFunc("page", func(context.Context, []any) (any, error) {
				return HostResult{
					Value:           []any{strings.Repeat("y", 60)},
					ArrayProperties: props,
					SourceWarning:   &SourceWarning{Source: "rejected"},
				}, nil
			})
			res := mustEval(t, r, `try { await inputs.page(); return "accepted" } catch (e) { return "rejected" }`,
				map[string]any{"page": fn})
			if res.Value != "rejected" || len(res.SourceWarnings) != 0 {
				t.Fatalf("res=%+v", res)
			}
		})
	}
}

func TestHostResult_SourceWarningBoundsAndBackgroundRouting(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Foreground: max 8 warnings, remaining dropped.
	page := NewFunc("page", func(_ context.Context, args []any) (any, error) {
		return HostResult{
			Value:         1,
			SourceWarning: &SourceWarning{Source: "lookup", Reason: "limit", Truncated: true, NextOffset: int(args[0].(int64))},
		}, nil
	})
	res := mustEval(t, r, `await Promise.all(Array.from({length:12}, (_,i)=>inputs.page(i+1))); 1`,
		map[string]any{"page": page})
	if len(res.SourceWarnings) != maxSourceWarnings || res.SourceWarningsDropped != 4 {
		t.Fatalf("foreground warnings=%d dropped=%d, want 8/4", len(res.SourceWarnings), res.SourceWarningsDropped)
	}

	// Background: late async settlement after foreground turn completes routes to backgroundWarnings.
	release := make(chan struct{})
	late := NewFunc("late", func(_ context.Context, _ []any) (any, error) {
		<-release
		return HostResult{
			Value:         "bg-ok",
			SourceWarning: &SourceWarning{Source: "bg", Reason: "limit", Truncated: true, NextOffset: 99},
		}, nil
	})
	res1, err := r.EvalWithOptions(t.Context(), `const savedLate = inputs.late(); 1`,
		map[string]any{"late": late}, EvalOptions{HostBaseCtx: t.Context()})
	if err != nil || len(res1.SourceWarnings) != 0 {
		t.Fatalf("turn 1: %+v err=%v", res1, err)
	}
	close(release)
	res2 := mustEval(t, r, `await savedLate`, nil)
	if res2.Value != "bg-ok" {
		t.Fatalf("turn 2: %+v", res2)
	}
	bg, dropped := r.DrainBackgroundSourceWarnings()
	if dropped != 0 || len(bg) != 1 || bg[0].Source != "bg" || bg[0].NextOffset != 99 || bg[0].TurnSeq != res1.TurnSeq {
		t.Fatalf("background warnings = %+v dropped=%d (want TurnSeq=%d)", bg, dropped, res1.TurnSeq)
	}
}

func TestHostResult_SavedHostErrorBypassesInheritedValueSetter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{MaxCallStackSize: 16})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		fail := NewFunc("fail", func(context.Context, []any) (any, error) {
			time.Sleep(time.Millisecond)
			return nil, errors.New("upstream")
		})
		_, err = r.EvalWithOptions(t.Context(), `
			let writes = 0;
			function overflow() { return overflow() }
			Object.defineProperty(Object.prototype, "value", { configurable: true,
				set() { writes++; overflow() }
			});
			const saved = inputs.fail().catch(e => e);
		`, map[string]any{"fail": fail}, EvalOptions{HostBaseCtx: t.Context()})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		if act := r.Activity(); act.State != "idle" || act.PendingCalls != 0 {
			t.Fatalf("expected idle after background host failure, got %+v", act)
		}
		got := mustEval(t, r, `
			delete Object.prototype.value;
			const e = await saved;
			return writes === 0 && e instanceof GoError && e.message.includes("upstream");
		`, nil)
		if got.Value != true {
			t.Fatalf("host rejection: %+v", got)
		}
	})
}

func TestHostResult_GetterKeepsOriginalLifetime(t *testing.T) {
	for _, start := range []string{`inputs.source()`, `sleep(1).then(() => inputs.source())`} {
		t.Run(start, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, err := NewRuntime(RuntimeOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				t1Ctx, t1Cancel := context.WithTimeout(t.Context(), time.Minute)
				deadline, _ := t1Ctx.Deadline()
				check := NewSyncFunc("check", func(ctx context.Context, _ []any) (any, error) {
					if d, ok := ctx.Deadline(); !ok || !d.Equal(deadline) || !IsBackgroundHostCall(ctx) {
						t.Errorf("result getter: deadline=%v, want %v, background=%v", d, deadline, IsBackgroundHostCall(ctx))
					}
					return "seen", nil
				})
				source := NewFunc("source", func(ctx context.Context, _ []any) (any, error) {
					time.Sleep(10 * time.Millisecond)
					return map[string]any{"marker": true}, nil
				})
				_, err = r.EvalWithOptions(t1Ctx, `const seen = [];
					Object.defineProperty(Object.prototype, "then", {configurable:true, get() {
						if (this.marker === true) { delete Object.prototype.then; seen.push(inputs.check()) }
					}});
					const saved = `+start+`;`,
					map[string]any{"check": check, "source": source}, EvalOptions{HostBaseCtx: t.Context()})
				t1Cancel()
				if err != nil {
					t.Fatal(err)
				}
				got := mustEval(t, r, `await saved; seen.join("|")`, nil)
				if got.Value != "seen" {
					t.Fatalf("host result: %+v", got)
				}
			})
		})
	}
}
