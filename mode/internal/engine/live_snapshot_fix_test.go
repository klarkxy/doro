package engine

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestLiveSnapshotAliasedBigObjectAndNonEnumKeyBudget(t *testing.T) {
	t.Run("aliased_big_object_respects_key_budget", func(t *testing.T) {
		rt, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		_, err = rt.Eval(context.Background(), `
			const big = {};
			for (let i = 0; i < 40000; i++) big["k" + i] = i;
			const a1 = big, a2 = big, a3 = big, a4 = big, a5 = big;
			const small = 42;
			void 0;
		`, nil)
		if err != nil {
			t.Fatalf("setup failed: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		snap, err := rt.InspectLive(ctx, SnapshotOptions{MaxVarBytes: 64 << 10, MaxTotalBytes: 256 << 10})
		if err != nil {
			t.Fatalf("InspectLive failed or timed out: %v", err)
		}
		var foundSmall bool
		for _, b := range snap.Bindings {
			if b.Name == "small" && b.Restorable && string(b.ValueJSON) == "42" {
				foundSmall = true
			}
		}
		if !foundSmall || !snap.Partial {
			t.Fatalf("expected small=42 and partial=true under aliased key budget, got small=%v partial=%v", foundSmall, snap.Partial)
		}
	})

	t.Run("single_large_object_under_budget_not_double_charged", func(t *testing.T) {
		rt, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		_, err = rt.Eval(context.Background(), `
			const big = {};
			for (let i = 0; i < 40000; i++) big["k" + i] = i;
			void 0;
		`, nil)
		if err != nil {
			t.Fatalf("setup failed: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		// MaxVarBytes/MaxTotalBytes are intentionally small so big exceeds byte size
		// (too_large) rather than hitting inspection_budget from double-charging keys.
		snap, err := rt.InspectLive(ctx, SnapshotOptions{MaxVarBytes: 64 << 10, MaxTotalBytes: 256 << 10})
		if err != nil {
			t.Fatalf("InspectLive failed: %v", err)
		}
		if snap.Partial {
			t.Fatalf("expected single 40k-key object (<65536 budget) not to trip inspection_budget (partial=true): %+v", snap.Bindings)
		}
		var foundBig bool
		for _, b := range snap.Bindings {
			if b.Name == "big" {
				foundBig = true
				if b.UnarchivedReason == "inspection_budget" {
					t.Fatalf("single 40k-key object double-charged key budget: %+v", b)
				}
			}
		}
		if !foundBig {
			t.Fatalf("expected binding for big, got %+v", snap.Bindings)
		}
	})

	t.Run("non_enumerable_huge_non_ascii_key_not_eagerly_decoded", func(t *testing.T) {
		rt, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		_, err = rt.Eval(context.Background(), `
			const hidden = { ok: 1 };
			Object.defineProperty(hidden, "密".repeat(200000), { value: 99, enumerable: false });
			void 0;
		`, nil)
		if err != nil {
			t.Fatalf("setup failed: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		snap, err := rt.InspectLive(ctx, SnapshotOptions{MaxVarBytes: 64 << 10, MaxTotalBytes: 256 << 10})
		if err != nil {
			t.Fatalf("InspectLive failed: %v", err)
		}
		var foundHidden bool
		for _, b := range snap.Bindings {
			if b.Name == "hidden" && b.Restorable && strings.Contains(string(b.ValueJSON), `"ok":1`) {
				foundHidden = true
			}
		}
		if !foundHidden {
			t.Fatalf("expected hidden={ok:1} to survive live snapshot despite huge non-enumerable key: %+v", snap.Bindings)
		}
	})
}

func TestRedactNumberWhileStopsImmediatelyOnCancel(t *testing.T) {
	calls := 0
	canceled := false
	redact := func(s string) string {
		calls++
		if s == "1000000" {
			canceled = true
		}
		return s
	}
	_ = redactNumberWhile(float64(1000000), redact, func() bool { return canceled })
	if calls != 1 {
		t.Fatalf("expected redactor to stop immediately after cancellation on first spelling, got %d calls", calls)
	}
}
