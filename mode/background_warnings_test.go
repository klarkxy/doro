package mode_test

import (
	"context"
	"errors"
	"strings"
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
