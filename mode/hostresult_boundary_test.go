package mode_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode"
)

func TestHostResultArrayNamesAndPointers(t *testing.T) {
	for _, syncCall := range []bool{false, true} {
		for _, tc := range []struct {
			name    string
			props   map[string]any
			pointer bool
			want    string
		}{
			{"invalid UTF-8", map[string]any{"\xff": 1, "\xfe": 2}, false, "rejected"},
			{"index zero", map[string]any{"0": 1}, true, "rejected"},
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
				w := mode.SourceWarning{Source: "lookup", Reason: "limit", Truncated: true, Hint: "retry"}
				fn := mode.NewHostFunc(mode.HostFuncOptions{Name: "page", Sync: syncCall}, func(context.Context, []any) (any, error) {
					result := mode.HostResult{Value: []any{"item"}, ArrayProperties: tc.props, SourceWarning: &w}
					if tc.props == nil {
						return (*mode.HostResult)(nil), nil
					}
					if tc.pointer {
						return &result, nil
					}
					return result, nil
				})
				// Keep a watchdog even on the rejection path: a failed
				// definition must not leave the asynchronous call pending.
				res, err := mode.Run(t.Context(), mode.Options{}, mode.Request{
					Timeout: time.Second,
					Inputs:  map[string]any{"page": fn, "sync": syncCall},
					Code: `
                        Array.prototype.myMethod = function() {};
                        let reads = 0;
                        Object.defineProperty(Array.prototype, "myGetter", {get() { reads++; }});
                        let rows;
                        try {
                            rows=inputs.sync ? inputs.page() : await inputs.page();
                        }catch(e){return reads ? "called getter" : "rejected"}
                        if(rows===null) return "null";
                        if(!Array.isArray(rows) || rows.length!==1 || rows[0]!=="item" ||
                           "SourceWarning" in rows || Object.keys(rows).join()!=="0") return "bad envelope";
                        if(rows.label!=="ok" && [rows["01"],rows["4294967295"],rows["-0"],rows["1e0"]].join()!=="1,2,3,4") return "bad names";
                        return "array";
                    `,
				})
				var want []mode.SourceWarning
				if tc.want == "array" {
					want = []mode.SourceWarning{w}
				}
				if err != nil || res.Value != tc.want || !reflect.DeepEqual(res.SourceWarnings, want) || len(res.BackgroundSourceWarnings) != 0 {
					t.Fatalf("want %s, got status=%s value=%v warnings=%+v err=%v", tc.want, res.Status, res.Value, res.SourceWarnings, err)
				}
			})
		}
	}
}

func TestHostArrayPropertyCheckDoesNotReadLazyStack(t *testing.T) {
	for _, syncCall := range []bool{false, true} {
		fn := mode.NewHostFunc(mode.HostFuncOptions{Name: "page", Sync: syncCall}, func(context.Context, []any) (any, error) {
			return mode.HostResult{Value: []any{}, ArrayProperties: map[string]any{"stack": "ok"},
				SourceWarning: &mode.SourceWarning{Source: "page"}}, nil
		})
		res, err := mode.Run(t.Context(), mode.Options{}, mode.Request{
			Timeout: time.Second, Inputs: map[string]any{"page": fn},
			Code: `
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
			`,
		})
		if err != nil || res.Value != "2|0|ok" || len(res.SourceWarnings) != 1 {
			t.Fatalf("sync=%t: %+v, err=%v", syncCall, res, err)
		}
	}
}

func TestHostResultRedactionRespectsFieldBudgets(t *testing.T) {
	fn := mode.NewSyncFunc("page", func(context.Context, []any) (any, error) {
		return mode.HostResult{Value: 1, SourceWarning: &mode.SourceWarning{
			Source: "private", Reason: "private", Hint: "private", Truncated: true, NextOffset: 42,
		}}, nil
	})
	res, err := mode.Run(t.Context(), mode.Options{Redact: func(s string) string {
		return strings.ReplaceAll(s, "private", strings.Repeat("界", 1000))
	}}, mode.Request{Inputs: map[string]any{"page": fn}, Code: "inputs.page()"})
	if err != nil || len(res.SourceWarnings) != 1 {
		t.Fatalf("result: %+v, %v", res, err)
	}
	w := res.SourceWarnings[0]
	if !w.Truncated || w.NextOffset != 42 {
		t.Fatal("lost continuation")
	}
	for i, field := range []string{w.Source, w.Reason, w.Hint} {
		limit := []int{64, 64, 512}[i]
		if field != strings.Repeat("界", limit/3) || !utf8.ValidString(field) {
			t.Errorf("redacted field %d: %d bytes, valid UTF-8=%v", i, len(field), utf8.ValidString(field))
		}
	}
}

func TestHostResultWarningDeliveryAndInterruption(t *testing.T) {
	for _, tc := range []struct {
		name, tail string
		wantErr    error
	}{
		{"completed", "return 1", nil},
		{"runtime error", "throw Error('failed')", mode.ErrRuntime},
		{"timeout", "await new Promise(()=>{})", mode.ErrTimeout},
		{"cancel", "while(true) { inputs.page(1) }", mode.ErrInterrupted},
		{"close", "await new Promise(()=>{})", mode.ErrClosed},
		{"stuck", "inputs.block()", mode.ErrCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, err := mode.New(mode.Options{InterruptGrace: 100 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ready := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			page := mode.NewSyncFunc("page", func(_ context.Context, args []any) (any, error) {
				return mode.HostResult{Value: 1, SourceWarning: &mode.SourceWarning{
					Source: "lookup", Reason: "limit", Truncated: true, NextOffset: int(args[0].(int64)),
				}}, nil
			})
			gate := mode.NewSyncFunc("gate", func(context.Context, []any) (any, error) {
				close(ready)
				if tc.name == "stuck" {
					<-release
					return mode.HostResult{Value: 1, SourceWarning: &mode.SourceWarning{Source: "late"}}, nil
				}
				return nil, nil
			})
			req := mode.Request{
				Inputs: map[string]any{"page": page, "gate": gate, "block": gate},
				Code: `
                    for (const n of [1,1,2,3,4,5,6,7,8,1,9,9]) inputs.page(n);
                    const kept=42;
                `,
			}
			if tc.name != "stuck" {
				req.Code += "inputs.gate();"
			}
			req.Code += tc.tail
			if tc.name == "timeout" {
				req.Timeout = 400 * time.Millisecond
			}
			done := make(chan struct{})
			var res mode.Result
			var submitErr error
			go func() {
				defer close(done)
				res, submitErr = sess.Submit(ctx, req)
			}()
			select {
			case <-ready:
			case <-time.After(3 * time.Second):
				t.Fatal("host calls did not finish")
			}
			switch tc.name {
			case "close":
				if err := sess.Close(); err != nil {
					t.Fatal(err)
				}
			case "cancel", "stuck":
				cancel()
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("submit did not return")
			}
			if !errors.Is(submitErr, tc.wantErr) || len(res.SourceWarnings) != 8 || res.SourceWarningsDropped != 2 {
				t.Fatalf("status=%s warnings=%d dropped=%d err=%v", res.Status, len(res.SourceWarnings), res.SourceWarningsDropped, submitErr)
			}
			for i, w := range res.SourceWarnings {
				if w.NextOffset != i+1 {
					t.Fatalf("warning %d: %+v", i, w)
				}
			}
			if tc.name == "timeout" || tc.name == "cancel" {
				if !res.StatePartial || res.SessionClosed {
					t.Fatal("expected soft interruption")
				}
				next, err := sess.Submit(t.Context(), mode.Request{Code: "kept"})
				if err != nil || next.Value != int64(42) || len(next.SourceWarnings) != 0 || next.SourceWarningsDropped != 0 || len(next.BackgroundSourceWarnings) != 0 {
					t.Fatalf("next: %+v, %v", next, err)
				}
			}
		})
	}
}
