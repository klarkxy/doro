package mode_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestMode_HostFunctionsInputsAndZeroGojaBoundary(t *testing.T) {
	var handlerCalls atomic.Int32
	asyncAdd := mode.NewHostFunc(mode.HostFuncOptions{
		Name:    "add",
		MinArgs: 2,
		MaxArgs: 2,
		ValidateArgs: func(args []any) error {
			for i, a := range args {
				if _, ok := a.(int64); !ok {
					return errors.New("arg must be safe integer: " + reflect.TypeOf(a).String() + string(rune('0'+i)))
				}
			}
			return nil
		},
	}, func(_ context.Context, args []any) (any, error) {
		handlerCalls.Add(1)
		return args[0].(int64) + args[1].(int64), nil
	})

	syncConst := mode.NewSyncFunc("syncPing", func(_ context.Context, _ []any) (any, error) {
		return "sync-ok", nil
	})

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("calc", map[string]any{
		"add":      asyncAdd,
		"syncPing": syncConst,
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{
		Modules: reg,
		InputLimits: mode.InputLimits{
			MaxDepth: 8,
			MaxBytes: 4096,
		},
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()

	// Verify both inputs and native module exports share identical async/sync HostFunc path.
	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const calc = require("calc");
			const sums = await Promise.all([
				inputs.add(10, 20),
				calc.add(30, 40),
			]);
			let rejected = false;
			try {
				await inputs.add(Number.MAX_SAFE_INTEGER + 1, 1);
			} catch (e) {
				rejected = e instanceof TypeError;
			}
			({ sums, pingIn: inputs.syncPing(), pingMod: calc.syncPing(), rejected })
		`,
		Inputs: map[string]any{
			"add":      asyncAdd,
			"syncPing": syncConst,
		},
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	m := res.Value.(map[string]any)
	if !reflect.DeepEqual(m["sums"], []any{int64(30), int64(70)}) {
		t.Fatalf("sums = %#v, want [30 70]", m["sums"])
	}
	if m["pingIn"] != "sync-ok" || m["pingMod"] != "sync-ok" || m["rejected"] != true {
		t.Fatalf("unexpected result: %#v", m)
	}
	if handlerCalls.Load() != 2 {
		t.Fatalf("handlerCalls = %d, want 2 (invalid unsafe int must not invoke handler)", handlerCalls.Load())
	}

	// Verify unsafe big integer in Inputs fails with mode.ErrInvalidInput and mode.ErrUnsafeInteger.
	if _, err := sess.Submit(ctx, mode.Request{
		Code:   "inputs.big",
		Inputs: map[string]any{"big": mode.MaxSafeInteger + 1},
	}); !errors.Is(err, mode.ErrInvalidInput) || !errors.Is(err, mode.ErrUnsafeInteger) {
		t.Fatalf("expected ErrInvalidInput + ErrUnsafeInteger, got %v", err)
	}

	// Verify uncaught unregistered capability error unwraps to both ErrRuntime and ErrCapabilityNotFound.
	if _, err := sess.Submit(ctx, mode.Request{
		Code: `require("missing-cap")`,
	}); !errors.Is(err, mode.ErrRuntime) || !errors.Is(err, mode.ErrCapabilityNotFound) {
		t.Fatalf("expected ErrRuntime + ErrCapabilityNotFound, got %v", err)
	}

	// Ensure newly exported functions/types expose zero JS engine types.
	for _, fn := range []any{
		mode.New,
		mode.NewFunc,
		mode.NewSyncFunc,
		mode.NewHostFunc,
		(*mode.HostFunc).Name,
		(*mode.HostFunc).IsSync,
	} {
		ft := reflect.TypeOf(fn).String()
		if strings.Contains(ft, "goja") || strings.Contains(ft, "moejs") || strings.Contains(ft, "moego") {
			t.Fatalf("exported API exposes JS engine type: %s", ft)
		}
	}
}
