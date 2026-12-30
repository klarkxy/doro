package approval

import (
	"context"
	"strings"
)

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

type writeGuardCtxKey struct{}

type writeGuardBinding struct {
	guard *WriteGuard
	owner string
}

// WithWriteGuard binds a shared host-level WriteGuard and actor/task owner ID
// to ctx so parent turns and concurrent subagents detect same-file write
// conflicts cleanly (#457).
func WithWriteGuard(ctx context.Context, guard *WriteGuard, owner string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if guard == nil {
		return ctx
	}
	owner = strings.TrimSpace(owner)
	if owner == "" {
		owner = "parent"
	}
	return context.WithValue(ctx, writeGuardCtxKey{}, writeGuardBinding{
		guard: guard,
		owner: owner,
	})
}

// WriteGuardFromContext extracts the shared host-level WriteGuard and owner ID
// bound to ctx, or (nil, "") when absent.
func WriteGuardFromContext(ctx context.Context) (*WriteGuard, string) {
	if ctx == nil {
		return nil, ""
	}
	b, ok := ctx.Value(writeGuardCtxKey{}).(writeGuardBinding)
	if !ok || b.guard == nil {
		return nil, ""
	}
	return b.guard, b.owner
}
