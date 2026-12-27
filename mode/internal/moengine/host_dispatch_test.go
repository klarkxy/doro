package moengine

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moejs"
)

type checkedContext struct {
	context.Context
	onCheck func()
}

func (c checkedContext) Err() error {
	c.onCheck()
	return c.Context.Err()
}

func TestAsyncHostDispatchAndSettlementScope(t *testing.T) {
	for _, abort := range []bool{true, false} {
		name := "settlement"
		if abort {
			name = "abort before handler"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, err := NewRuntime(RuntimeOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				var dispatched, settled atomic.Bool
				s := &evalScope{scopeID: 1, hosts: &hostLifetime{}, hostCtx: t.Context()}
				s.ctx = checkedContext{t.Context(), func() {
					if dispatched.Load() {
						settled.Store(true)
						if r.loop.execScope.id != s.scopeID {
							t.Error("checked the outcome before entering the interruptible scope")
						}
					}
				}}
				r.registerScope(s)
				r.loop.EnterScope(s.scopeID, s.hosts)
				work := NewHostFunc(HostFuncOptions{
					Name: "work", CaptureContext: func(ctx context.Context) context.Context {
						return checkedContext{ctx, func() {
							if !r.loop.OnLoopGoroutine() && abort {
								// The watcher sets aborted before it cancels the host contexts.
								s.aborted.Store(true)
							}
						}}
					},
				}, func(context.Context, []any) (any, error) {
					dispatched.Store(true)
					return 1, nil
				})
				r.loop.RunWithScope(s.scopeID, func(vm *moejs.Runtime) {
					fnVal := r.wrapHostFunc(vm, work, "work", false, s)
					if _, err := vm.CallFunction(fnVal, moejs.Undefined()); err != nil {
						t.Error(err)
					}
				})
				synctest.Wait()
				if s.aborted.Load() != abort || dispatched.Load() != !abort || settled.Load() != !abort {
					t.Fatalf("aborted=%t dispatched=%t settled=%t", s.aborted.Load(), dispatched.Load(), settled.Load())
				}
			})
		})
	}
}

func TestFrameEndsDuringDispatch(t *testing.T) {
	for _, phase := range []string{"validate", "capture"} {
		t.Run(phase, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			frame, release := context.WithCancel(ctx)
			defer release()
			var calls atomic.Int32
			work := NewHostFunc(HostFuncOptions{
				Sync: phase == "validate",
				ValidateArgs: func([]any) error {
					if phase == "validate" {
						release()
					}
					return nil
				},
				CaptureContext: func(ctx context.Context) context.Context { release(); return ctx },
			}, func(context.Context, []any) (any, error) {
				calls.Add(1)
				return nil, nil
			})
			_, err = r.EvalWithOptions(ctx, `
				let start;
				const saved = new Promise(r => { start = r })
					.then(() => inputs.work()).catch(e => String(e).includes("canceled"));`,
				map[string]any{"work": work}, EvalOptions{HostFrameCtx: frame})
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.Eval(ctx, "start(); await saved", nil)
			if err != nil || got.Value != true || frame.Err() == nil || calls.Load() != 0 {
				t.Fatalf("after frame release: %+v, err=%v, calls=%d", got, err, calls.Load())
			}
		})
	}
}

func TestExpiredContinuationCannotDispatch(t *testing.T) {
	for _, phase := range []string{"sync validation", "async validation", "capture", "canceled context"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, err := NewRuntime(RuntimeOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				var calls, captures atomic.Int32
				work := NewHostFunc(HostFuncOptions{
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
				}, func(context.Context, []any) (any, error) {
					calls.Add(1)
					return "ran", nil
				})
				t1Ctx, t1Cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
				_, err = r.EvalWithOptions(t1Ctx, `let release;
					const saved = new Promise(r => { release = r })
						.then(() => inputs.work()).catch(e => String(e).includes("context"));`,
					map[string]any{"work": work}, EvalOptions{HostBaseCtx: t.Context()})
				t1Cancel()
				if err != nil {
					t.Fatal(err)
				}
				t2Ctx, t2Cancel := context.WithTimeout(t.Context(), time.Second)
				defer t2Cancel()
				got, err := r.Eval(t2Ctx, `release(); await saved`, nil)
				wantCapture := int32(0)
				if phase == "capture" || phase == "canceled context" {
					wantCapture = 1
				}
				if err != nil || got.Value != true || calls.Load() != 0 || captures.Load() != wantCapture {
					t.Fatalf("expired dispatch: %+v err=%v calls=%d captures=%d", got, err, calls.Load(), captures.Load())
				}
			})
		})
	}
}
