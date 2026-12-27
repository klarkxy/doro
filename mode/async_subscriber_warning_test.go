package mode_test

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
)

// The timer wakes the first turn's Promise while the third turn waits.
// Only the second turn owns the subscriber and its host receipt.
func TestSubscriberThenableBackgroundSourceWarning(t *testing.T) {
	for _, tc := range []struct{ name, result string }{
		{"resolve", "Promise.resolve(thenable)"},
		{"constructor", "new Promise(resolve => resolve(thenable))"},
		{"direct", "thenable"},
	} {
		for _, host := range []struct {
			name string
			sync bool
		}{
			{"async", false},
			{"sync", true},
		} {
			t.Run(tc.name+"/"+host.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					checkSubscriberWarning(t, tc.result, host.sync)
				})
			})
		}
	}
}

func checkSubscriberWarning(t *testing.T, result string, syncHost bool) {
	t.Helper()
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	warning := mode.SourceWarning{Source: "work", Reason: "limit", Truncated: true, NextOffset: 1}
	var calls atomic.Int32
	pending := 1
	if syncHost {
		pending = 0
	}
	work := mode.NewHostFunc(mode.HostFuncOptions{Name: "work", Sync: syncHost}, func(context.Context, []any) (any, error) {
		calls.Add(1)
		if a := s.BackgroundActivity(); a.PendingCalls != pending {
			t.Errorf("during host call: %+v, want %d pending", a, pending)
		}
		return mode.HostResult{Value: 42, SourceWarning: &warning}, nil
	})
	submit := func(turn int64, code string, inputs map[string]any) mode.Result {
		t.Helper()
		res, err := s.Submit(t.Context(), mode.Request{Code: code, Inputs: inputs, Timeout: time.Second})
		if err != nil || res.TurnSeq != turn || len(res.SourceWarnings) != 0 ||
			res.SourceWarningsDropped != 0 || res.BackgroundSourceWarningsDropped != 0 {
			t.Fatalf("turn %d: %+v, err=%v", turn, res, err)
		}
		return res
	}

	first := submit(1, "const source = sleep(10);", nil)
	second := submit(2, `const saved = source.then(() => {
		const thenable = { then(resolve) { resolve(inputs.work()) } };
		return `+result+`;
	});`, map[string]any{"work": work})
	checkActivity(t, s, mode.BackgroundActivity{State: "running", Timers: 1})
	if calls.Load() != 0 || len(first.BackgroundSourceWarnings) != 0 || len(second.BackgroundSourceWarnings) != 0 {
		t.Fatalf("premature delivery: calls=%d first=%+v second=%+v", calls.Load(), first, second)
	}
	third := submit(3, "await saved", nil)
	want := mode.BackgroundSourceWarning{TurnSeq: second.TurnSeq, SourceWarning: warning}
	if third.Value != int64(42) || calls.Load() != 1 ||
		len(third.BackgroundSourceWarnings) != 1 || third.BackgroundSourceWarnings[0] != want {
		t.Fatalf("collector: %+v, calls=%d, want %+v", third, calls.Load(), want)
	}
	checkActivity(t, s, mode.BackgroundActivity{State: "idle"})
}

func TestPromiseTrackingDoesNotInvokeInheritedDescriptorSetters(t *testing.T) {
	for _, key := range []string{"value", "get", "set", "writable", "configurable", "enumerable"} {
		t.Run(key, func(t *testing.T) {
			s := catalogSession(t, nil)
			got, err := s.Submit(t.Context(), mode.Request{
				Inputs: map[string]any{"key": key},
				Code: `
					let writes = 0
					Object.defineProperty(Object.prototype, inputs.key, {
						configurable: true, set() { writes++ }
					})
					const result = await Promise.resolve(41).then(n => n+1)
					delete Object.prototype[inputs.key]
					result === 42 && writes === 0
				`,
			})
			if err != nil || got.Value != true {
				t.Fatalf("unexpected inherited setter during Promise resolution: %v, %v", got.Value, err)
			}
		})
	}
}
