package engine

import (
	"sync"
	"sync/atomic"

	"github.com/MoeForge/moejs"
	moejsnode "github.com/MoeForge/moejs/node"
)

// nodeLoopAdapter bridges mode's single-goroutine EventLoop to moejs/node.Loop
// so moejs/node can install node:buffer (strictly with FS: nil) directly onto
// Doro's runtime without spawning a second event loop.
type nodeLoopAdapter struct {
	loop *EventLoop
}

var _ moejsnode.Loop = (*nodeLoopAdapter)(nil)

func newNodeLoopAdapter(loop *EventLoop) *nodeLoopAdapter {
	return &nodeLoopAdapter{loop: loop}
}

func (a *nodeLoopAdapter) Runtime() *moejs.Runtime {
	if a == nil || a.loop == nil {
		return nil
	}
	return a.loop.vm
}

func (a *nodeLoopAdapter) Post(task func(*moejs.Runtime) error) bool {
	if a == nil || a.loop == nil || task == nil {
		return false
	}
	return a.loop.RunOnLoop(func(vm *moejs.Runtime) {
		if err := task(vm); err != nil {
			if _, isInt := err.(*moejs.InterruptedError); !isInt && a.loop.onTimerError != nil && !a.loop.IsClosing() {
				a.loop.onTimerError(a.loop.mapError(err))
			}
		}
	})
}

func (a *nodeLoopAdapter) Hold() func() {
	if a == nil || a.loop == nil {
		return func() {}
	}
	a.loop.nodeHolds.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			a.loop.nodeHolds.Add(-1)
		})
	}
}

// nodeHoldCount reports outstanding moejs/node asynchronous holds (test/diagnostics).
func (l *EventLoop) nodeHoldCount() int64 {
	if l == nil {
		return 0
	}
	return l.nodeHolds.Load()
}

var _ atomic.Int64
