package main

import (
	"context"
	"errors"

	"github.com/klarkxy/doro/examples/articles/sample"
	"github.com/klarkxy/doro/mode"
)

// The host chooses the active article before each turn. The only operation
// is a bounded synchronous lookup so the counters belong to this event loop.
type library struct {
	active              sample.Article
	calls, delivered    int
	unreadable          int64
	revokeAfter, budget int
}

func (l *library) read(_ context.Context, args []any) (any, error) {
	l.calls++
	id, validID := args[0].(string)
	n, validNumber := args[1].(int64)
	if !validID || id != l.active.ID || !validNumber || n < 1 || n > int64(len(l.active.Paragraphs)) {
		return nil, errors.New("paragraph outside current grant")
	}
	switch {
	case l.revokeAfter > 0 && l.delivered >= l.revokeAfter:
		return map[string]any{"reason": "revoked"}, nil
	case l.budget == 0:
		return map[string]any{"reason": "budget"}, nil
	case n == l.unreadable:
		return map[string]any{"reason": "unreadable"}, nil
	}
	l.delivered++
	l.budget--
	return map[string]any{"text": l.active.Paragraphs[n-1]}, nil
}

func (l *library) window(src *sample.Source) (*mode.Session, error) {
	reg := mode.NewStaticRegistry(src)
	err := reg.RegisterNativeWithDescription("library", "Read the current article", map[string]any{
		"read": mode.NewHostFunc(mode.HostFuncOptions{
			Name: "read", Description: "read(id, paragraph), 1-based",
			Sync: true, MinArgs: 2, MaxArgs: 2,
		}, l.read),
	})
	if err != nil {
		return nil, err
	}
	return mode.New(mode.Options{Modules: reg})
}
