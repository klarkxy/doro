package mode_test

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/mode/internal/engine"
)

func TestFrameEndsDuringDispatch(t *testing.T) {
	for _, phase := range []string{"validate", "capture"} {
		t.Run(phase, func(t *testing.T) {
			r, err := engine.NewRuntime(engine.RuntimeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			frame, release := context.WithCancel(ctx)
			defer release()
			work := engine.NewHostFunc(engine.HostFuncOptions{
				Sync: phase == "validate",
				ValidateArgs: func([]any) error {
					if phase == "validate" {
						release()
					}
					return nil
				},
				CaptureContext: func(ctx context.Context) context.Context { release(); return ctx },
			}, func(context.Context, []any) (any, error) {
				t.Error("started after frame release")
				return nil, nil
			})
			_, err = r.EvalWithOptions(ctx, `
				let start;
				const saved = new Promise(r => { start = r })
					.then(() => inputs.work()).catch(e => String(e).includes("canceled"));`,
				map[string]any{"work": work}, engine.EvalOptions{HostFrameCtx: frame})
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.Eval(ctx, "start(); await saved", nil)
			if err != nil || got.Value != true || frame.Err() == nil {
				t.Fatalf("after frame release: %+v, err=%v", got, err)
			}
		})
	}
}

func TestExpiredContinuationCannotDispatch(t *testing.T) {
	for _, phase := range []string{"sync validation", "async validation", "capture", "canceled context"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				var calls, captures atomic.Int32
				work := mode.NewHostFunc(mode.HostFuncOptions{
					Name: "work", Sync: phase == "sync validation",
					ValidateArgs: func([]any) error {
						if phase == "sync validation" || phase == "async validation" {
							time.Sleep(25 * time.Millisecond)
						}
						return nil
					},
					CaptureContext: func(ctx context.Context) context.Context {
						captures.Add(1)
						if phase == "capture" {
							time.Sleep(25 * time.Millisecond)
						}
						if phase == "canceled context" {
							derived, cancel := context.WithCancel(ctx)
							cancel()
							return derived
						}
						return ctx
					},
				}, func(context.Context, []any) (any, error) { calls.Add(1); return "ran", nil })
				_, err = s.Submit(t.Context(), mode.Request{
					Code: `let release;
					const saved = new Promise(r => { release = r })
						.then(() => inputs.work()).catch(e => String(e).includes("context"));`,
					Inputs: map[string]any{"work": work}, Timeout: 10 * time.Millisecond,
				})
				if err != nil {
					t.Fatal(err)
				}
				got, err := s.Submit(t.Context(), mode.Request{Code: `release(); await saved`, Timeout: time.Second})
				wantCapture := int32(0)
				if phase == "capture" || phase == "canceled context" {
					wantCapture = 1
				}
				if err != nil || got.Value != true || calls.Load() != 0 || captures.Load() != wantCapture || len(got.BackgroundLogs) != 0 {
					t.Fatalf("expired dispatch: %+v err=%v calls=%d captures=%d", got, err, calls.Load(), captures.Load())
				}
			})
		})
	}
}
