package mode_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/mode/internal/engine"
)

func TestBackgroundSleepKeepsHostLifetime(t *testing.T) {
	for _, tc := range []struct {
		name, tail string
		timeout    time.Duration
		wantErr    error
	}{
		{"failed", `throw Error("failed")`, time.Minute, mode.ErrRuntime},
		{"expired", `void 0`, 5 * time.Millisecond, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				work := mode.NewSyncFunc("work", func(context.Context, []any) (any, error) {
					t.Error("background sleep restarted host work")
					return nil, nil
				})
				_, err = s.Submit(t.Context(), mode.Request{
					Timeout: tc.timeout, Inputs: map[string]any{"work": work},
					Code: `const seen = [];
					setImmediate(() => {
						sleep(10).then(() => ({
							get then() {
								try { inputs.work() } catch { seen.push("getter") }
								return resolve => {
									try { inputs.work() } catch { seen.push("method") }
									resolve();
								};
							}
						}));
					});
					` + tc.tail,
				})
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("first turn: %v", err)
				}
				time.Sleep(20 * time.Millisecond)
				checkActivity(t, s, mode.BackgroundActivity{State: "idle"})
				got, err := s.Submit(t.Context(), mode.Request{Code: `seen.join("|")`, Timeout: time.Second})
				if err != nil || got.Value != "getter|method" || len(got.BackgroundLogs) != 0 {
					t.Fatalf("background sleep: %+v, err=%v", got, err)
				}
			})
		})
	}
}

func TestHostResultGetterKeepsOriginalLifetime(t *testing.T) {
	for _, start := range []string{`inputs.source()`, `sleep(1).then(() => inputs.source())`} {
		t.Run(start, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				deadline := time.Now().Add(time.Minute)
				check := mode.NewSyncFunc("check", func(ctx context.Context, _ []any) (any, error) {
					if d, ok := ctx.Deadline(); !ok || !d.Equal(deadline) || !engine.IsBackgroundHostCall(ctx) {
						t.Errorf("result getter: deadline=%v, want %v, background=%v", d, deadline, engine.IsBackgroundHostCall(ctx))
					}
					return "seen", nil
				})
				source := mode.NewFunc("source", func(ctx context.Context, _ []any) (any, error) {
					time.Sleep(10 * time.Millisecond)
					return map[string]any{"marker": true}, nil
				})
				_, err = s.Submit(t.Context(), mode.Request{
					Code: `const seen = [];
					Object.defineProperty(Object.prototype, "then", {configurable:true, get() {
						if (this.marker === true) { delete Object.prototype.then; seen.push(inputs.check()) }
					}});
					const saved = ` + start + `;`,
					Inputs: map[string]any{"check": check, "source": source}, Timeout: time.Minute,
				})
				if err != nil {
					t.Fatal(err)
				}
				got, err := s.Submit(t.Context(), mode.Request{Code: `await saved; seen.join("|")`, Timeout: time.Second})
				if err != nil || got.Value != "seen" || len(got.BackgroundLogs) != 0 {
					t.Fatalf("host result: %+v err=%v", got, err)
				}
			})
		})
	}
}
