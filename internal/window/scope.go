package window

import (
	"context"
	"sync/atomic"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/mode"
)

// Only the physical VM that admits the root owns the route. The host
// context decorator runs after admission and before JS can call a tool.
// Nested calls inherit the bound scope and cannot activate it again.
type submissionKey struct{}
type rootSubmission struct {
	id     console.SubmissionID
	active atomic.Bool
}
type pendingSubmission struct{ root *rootSubmission }

func bindSubmissionScope(opts *mode.Options) {
	var active atomic.Pointer[rootSubmission]
	decorate, notify := opts.WithHostContext, opts.OnTurnEvent
	opts.WithHostContext = func(ctx context.Context) context.Context {
		if pending, ok := ctx.Value(submissionKey{}).(pendingSubmission); ok {
			root := pending.root
			root.active.Store(true)
			active.Store(root)
			ctx = context.WithValue(ctx, submissionKey{}, root)
		}
		if decorate != nil {
			return decorate(ctx)
		}
		return ctx
	}
	opts.OnTurnEvent = func(ev mode.TurnEvent) {
		if ev.Kind == mode.TurnEventEnd && ev.FloorDepth == 0 {
			// Before the physical session can be reused or OnExit runs.
			if root := active.Swap(nil); root != nil {
				root.active.Store(false)
			}
		}
		if notify != nil {
			notify(ev)
		}
	}
}

func (w *Window) submitRoot(ctx context.Context, sess *mode.Session, req mode.Request) (mode.Result, error) {
	id, _ := ctx.Value(submissionKey{}).(console.SubmissionID)
	root := &rootSubmission{id: id}
	defer root.active.Store(false) // covers cancellation before turn start
	return sess.Submit(context.WithValue(ctx, submissionKey{}, pendingSubmission{root}), req)
}

func (w *Window) submission(ctx context.Context) console.SubmissionID {
	if root, ok := ctx.Value(submissionKey{}).(*rootSubmission); ok && root.id.Window == w.id && root.active.Load() {
		return root.id
	}
	return console.SubmissionID{Window: w.id}
}
