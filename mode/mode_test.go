package mode_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestMode_TwoTurnAndBoundary(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("tests", map[string]any{
		"rows": mode.NewSyncFunc("tests.rows", func(context.Context, []any) (any, error) {
			return []map[string]any{
				{"name": "parser", "ok": false},
				{"name": "queue", "ok": true},
			}, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{
		DefaultTimeout: 5 * time.Second,
		Modules:        reg,
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()
	r1, err := sess.Submit(ctx, mode.Request{
		Code: `const failures = require("tests").rows().filter(r => !r.ok); failures.length`,
	})
	if err != nil || r1.Status != mode.StatusCompleted || !r1.HasResult || r1.Value != int64(1) {
		t.Fatalf("turn 1 mismatch: res=%+v err=%v", r1, err)
	}

	r2, err := sess.Submit(ctx, mode.Request{
		Code: `failures.map(r => r.name)`,
	})
	if err != nil || !reflect.DeepEqual(r2.Value, []any{"parser"}) {
		t.Fatalf("turn 2 mismatch: res=%+v err=%v", r2, err)
	}

	// Verify syntax/runtime/close error sentinels match mode.* exports.
	if _, err := sess.Submit(ctx, mode.Request{Code: "const x = ;"}); !errors.Is(err, mode.ErrSyntax) {
		t.Fatalf("expected mode.ErrSyntax, got %v", err)
	}
	if _, err := sess.Submit(ctx, mode.Request{Code: "nope.x"}); !errors.Is(err, mode.ErrRuntime) {
		t.Fatalf("expected mode.ErrRuntime, got %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !sess.Closed() {
		t.Fatalf("expected Closed() == true")
	}
	if _, err := sess.Submit(ctx, mode.Request{Code: "1"}); !errors.Is(err, mode.ErrClosed) {
		t.Fatalf("expected mode.ErrClosed, got %v", err)
	}

	// Ensure exported Session methods expose no goja types.
	st := reflect.TypeOf(sess)
	for i := range st.NumMethod() {
		m := st.Method(i)
		for j := range m.Type.NumIn() {
			if strings.Contains(m.Type.In(j).String(), "goja") {
				t.Fatalf("method %s input %d exposes goja type: %s", m.Name, j, m.Type.In(j))
			}
		}
		for j := range m.Type.NumOut() {
			if strings.Contains(m.Type.Out(j).String(), "goja") {
				t.Fatalf("method %s output %d exposes goja type: %s", m.Name, j, m.Type.Out(j))
			}
		}
	}
}

func TestMode_ErrorLineMappingAndSingleEvalSurface(t *testing.T) {
	sess, err := mode.New(mode.Options{DefaultTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()

	// Bare object literal fails single-parse without retry; parenthesized works.
	if _, err := sess.Submit(ctx, mode.Request{Code: `{ a: 1, b: 2 }`}); !errors.Is(err, mode.ErrSyntax) {
		t.Fatalf("bare object literal: expected mode.ErrSyntax, got %v", err)
	}
	resObj, err := sess.Submit(ctx, mode.Request{Code: `({ a: 1, b: 2 })`})
	if err != nil || !resObj.HasResult || !reflect.DeepEqual(resObj.Value, map[string]any{"a": int64(1), "b": int64(2)}) {
		t.Fatalf("parenthesized object literal: res=%+v err=%v", resObj, err)
	}

	// Cross-turn stack trace line numbers map back to user source through public mode.* Error.
	if _, err := sess.Submit(ctx, mode.Request{Code: "function failHere() {\n  throw new Error('mapped')\n}"}); err != nil {
		t.Fatalf("define failHere: %v", err)
	}
	_, err = sess.Submit(ctx, mode.Request{Code: "const pad = 1\nfailHere()"})
	var me *mode.Error
	if !errors.Is(err, mode.ErrRuntime) || !errors.As(err, &me) {
		t.Fatalf("expected mode.Error(ErrRuntime), got %v", err)
	}
	if len(me.Stack) < 2 || me.Stack[0].Line != 2 || me.Stack[1].Line != 2 {
		t.Fatalf("mode.Error cross-turn stack lines mismatch: %+v", me.Stack)
	}
}
