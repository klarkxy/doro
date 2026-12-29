package approval

import "context"

type engineCtxKey struct{}

// WithEngine binds an approval Engine to ctx so foreground HostFuncs inherit
// the active turn/session confirmation policy.
func WithEngine(ctx context.Context, eng *Engine) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if eng == nil {
		return ctx
	}
	return context.WithValue(ctx, engineCtxKey{}, eng)
}

// FromContext extracts the approval Engine bound to ctx, or nil if absent.
func FromContext(ctx context.Context) *Engine {
	if ctx == nil {
		return nil
	}
	eng, _ := ctx.Value(engineCtxKey{}).(*Engine)
	return eng
}
