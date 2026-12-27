package engine

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/dop251/goja"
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
				r.loop.RunWithScope(s.scopeID, func(vm *goja.Runtime) {
					call, _ := goja.AssertFunction(r.wrapHostFunc(vm, work, "work", false))
					if _, err := call(goja.Undefined()); err != nil {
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
