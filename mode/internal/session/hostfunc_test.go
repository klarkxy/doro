package session_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode/internal/modules"
	"github.com/klarkxy/doro/mode/internal/session"
)

func TestSession_InvalidInputsPreserveSessionHealth(t *testing.T) {
	sess, err := session.New(session.Options{
		InputLimits: session.InputLimits{
			MaxDepth: 3,
			MaxBytes: 128,
		},
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()

	// Unsafe big integer -> StatusInvalidInput, ErrInvalidInput, ErrUnsafeInteger; session stays alive.
	resBig, err := sess.Submit(ctx, session.Request{
		Code:   "inputs.id",
		Inputs: map[string]any{"id": session.MaxSafeInteger + 1},
	})
	if !errors.Is(err, session.ErrInvalidInput) || !errors.Is(err, session.ErrUnsafeInteger) {
		t.Fatalf("expected ErrInvalidInput + ErrUnsafeInteger, got %v", err)
	}
	if resBig.Status != session.StatusInvalidInput || resBig.SessionClosed || sess.Closed() {
		t.Fatalf("unexpected invalid input result: %+v", resBig)
	}

	// NaN -> StatusInvalidInput + ErrUnsupportedType.
	resNaN, err := sess.Submit(ctx, session.Request{
		Code:   "inputs.x",
		Inputs: map[string]any{"x": math.NaN()},
	})
	if !errors.Is(err, session.ErrInvalidInput) || !errors.Is(err, session.ErrUnsupportedType) {
		t.Fatalf("expected ErrInvalidInput + ErrUnsupportedType, got %v", err)
	}
	if resNaN.Status != session.StatusInvalidInput {
		t.Fatalf("unexpected NaN result: %+v", resNaN)
	}

	// Depth overflow -> StatusInvalidInput + ErrInputDepthExceeded.
	resDepth, err := sess.Submit(ctx, session.Request{
		Code:   "inputs",
		Inputs: map[string]any{"a": map[string]any{"b": map[string]any{"c": map[string]any{"d": 1}}}},
	})
	if !errors.Is(err, session.ErrInvalidInput) || !errors.Is(err, session.ErrInputDepthExceeded) {
		t.Fatalf("expected ErrInvalidInput + ErrInputDepthExceeded, got %v", err)
	}
	if resDepth.Status != session.StatusInvalidInput {
		t.Fatalf("unexpected depth result: %+v", resDepth)
	}

	// Size overflow -> StatusInvalidInput + ErrInputSizeExceeded.
	resSize, err := sess.Submit(ctx, session.Request{
		Code:   "inputs.s",
		Inputs: map[string]any{"s": strings.Repeat("z", 200)},
	})
	if !errors.Is(err, session.ErrInvalidInput) || !errors.Is(err, session.ErrInputSizeExceeded) {
		t.Fatalf("expected ErrInvalidInput + ErrInputSizeExceeded, got %v", err)
	}
	if resSize.Status != session.StatusInvalidInput {
		t.Fatalf("unexpected size result: %+v", resSize)
	}

	// Session remains completely usable after rejected inputs.
	okRes, err := sess.Submit(ctx, session.Request{
		Code:   "inputs.id",
		Inputs: map[string]any{"id": "9007199254740993"},
	})
	if err != nil || okRes.Status != session.StatusCompleted || okRes.Value != "9007199254740993" {
		t.Fatalf("session unhealthy after invalid inputs: res=%+v err=%v", okRes, err)
	}
}

func TestSession_AsyncHostFuncsPromiseAllAndModulePath(t *testing.T) {
	var calls atomic.Int32
	lookup := session.NewHostFunc(session.HostFuncOptions{
		Name:    "kv.get",
		MinArgs: 1,
		MaxArgs: 1,
		ValidateArgs: func(args []any) error {
			key, ok := args[0].(string)
			if !ok || key == "" {
				return errors.New("key must be a non-empty string")
			}
			return nil
		},
	}, func(ctx context.Context, args []any) (any, error) {
		calls.Add(1)
		key := args[0].(string)
		if key == "fail" {
			return nil, errors.New("storage backend unavailable")
		}
		select {
		case <-time.After(15 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return "val:" + key, nil
	})

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("kv", map[string]any{
		"get": lookup,
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := session.New(session.Options{
		DefaultTimeout: 5 * time.Second,
		Modules:        reg,
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	res, err := sess.Submit(context.Background(), session.Request{
		Code: `
			const kvMod = require("kv");
			const vals = await Promise.all([
				inputs.get("alpha"),
				kvMod.get("beta"),
				inputs.get("gamma"),
			]);

			let invalidMsg = "";
			try {
				await kvMod.get("");
			} catch (e) {
				invalidMsg = e.message;
			}

			let goErrMsg = "";
			try {
				await inputs.get("fail");
			} catch (e) {
				goErrMsg = e.message;
			}

			let missingCapMsg = "";
			try {
				require("unregistered-cap");
			} catch (e) {
				missingCapMsg = e.message;
			}

			({ vals, invalidMsg, goErrMsg, missingCapMsg })
		`,
		Inputs: map[string]any{"get": lookup},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	m := res.Value.(map[string]any)
	wantVals := []any{"val:alpha", "val:beta", "val:gamma"}
	if !reflect.DeepEqual(m["vals"], wantVals) {
		t.Fatalf("vals = %#v, want %#v", m["vals"], wantVals)
	}
	if !strings.Contains(fmt.Sprint(m["invalidMsg"]), "non-empty string") {
		t.Fatalf("invalidMsg = %v", m["invalidMsg"])
	}
	if !strings.Contains(fmt.Sprint(m["goErrMsg"]), "storage backend unavailable") {
		t.Fatalf("goErrMsg = %v", m["goErrMsg"])
	}
	if !strings.Contains(fmt.Sprint(m["missingCapMsg"]), "capability not found") {
		t.Fatalf("missingCapMsg = %v", m["missingCapMsg"])
	}
	// 3 successful + 1 "fail" = 4; invalid "" must not enter business handler.
	if calls.Load() != 4 {
		t.Fatalf("business handler calls = %d, want 4", calls.Load())
	}
}
