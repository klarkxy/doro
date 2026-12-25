package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestInputs_NullFalsyEmptyAndValidTypes(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	type sampleStruct struct {
		ID      string `json:"id"`
		Count   int    `json:"count"`
		Skipped string `json:"-"`
		Empty   string `json:"empty,omitempty"`
		unexp   string
	}

	var gotArgs []any
	echo := NewFunc("echo", func(_ context.Context, args []any) (any, error) {
		gotArgs = args
		return map[string]any{
			"received": args,
			"nilVal":   nil,
			"falseVal": false,
			"zeroVal":  0,
			"emptyStr": "",
			"emptyObj": map[string]any{},
			"emptyArr": []any{},
			"maxSafe":  MaxSafeInteger,
			"minSafe":  MinSafeInteger,
		}, nil
	})

	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	inputs := map[string]any{
		"nilVal":    nil,
		"falseVal":  false,
		"zeroVal":   0,
		"emptyStr":  "",
		"emptyObj":  map[string]any{},
		"emptyArr":  []any{},
		"maxSafe":   MaxSafeInteger,
		"minSafe":   MinSafeInteger,
		"jsonNum":   json.Number("9007199254740991"),
		"jsonFloat": json.Number("3.14"),
		"rawJSON":   json.RawMessage(`{"bigAsString":"9007199254740993","ok":true}`),
		"structVal": sampleStruct{ID: "s1", Count: 42, Skipped: "secret", unexp: "hidden"},
		"timestamp": now,
		"__proto__": map[string]any{"polluted": true},
		"echo":      echo,
	}

	res := mustEval(t, r, `
		const checks = {
			isNull: inputs.nilVal === null,
			isFalse: inputs.falseVal === false,
			isZero: inputs.zeroVal === 0,
			isEmptyStr: inputs.emptyStr === "",
			isEmptyObj: typeof inputs.emptyObj === "object" && inputs.emptyObj !== null && Object.keys(inputs.emptyObj).length === 0,
			isEmptyArr: Array.isArray(inputs.emptyArr) && inputs.emptyArr.length === 0,
			maxSafeOk: inputs.maxSafe === Number.MAX_SAFE_INTEGER,
			minSafeOk: inputs.minSafe === Number.MIN_SAFE_INTEGER,
			jsonNumOk: inputs.jsonNum === Number.MAX_SAFE_INTEGER,
			jsonFloatOk: inputs.jsonFloat === 3.14,
			rawOk: inputs.rawJSON.bigAsString === "9007199254740993" && inputs.rawJSON.ok === true,
			structOk: inputs.structVal.id === "s1" && inputs.structVal.count === 42 && !("Skipped" in inputs.structVal) && !("empty" in inputs.structVal) && !("unexp" in inputs.structVal),
			tsOk: inputs.timestamp === "2026-12-22T15:00:00Z",
			noProtoPollution: ({}).polluted === undefined && Object.prototype.hasOwnProperty.call(inputs, "__proto__"),
		};
		const nullProto = Object.create(null);
		nullProto.k = "v";
		const echoed = await inputs.echo(null, false, 0, "", {}, [], Number.MAX_SAFE_INTEGER, Number.MIN_SAFE_INTEGER, 2.5, nullProto);
		({ checks, echoed })
	`, inputs)

	m, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type: %T (%#v)", res.Value, res.Value)
	}
	checks := m["checks"].(map[string]any)
	for k, v := range checks {
		if v != true {
			t.Errorf("check %q = %#v, want true", k, v)
		}
	}

	if len(gotArgs) != 10 {
		t.Fatalf("len(gotArgs) = %d, want 10", len(gotArgs))
	}
	if gotArgs[0] != nil {
		t.Errorf("arg[0] = %#v, want nil", gotArgs[0])
	}
	if gotArgs[1] != false {
		t.Errorf("arg[1] = %#v, want false", gotArgs[1])
	}
	if gotArgs[2] != int64(0) {
		t.Errorf("arg[2] = %#v (%T), want int64(0)", gotArgs[2], gotArgs[2])
	}
	if gotArgs[3] != "" {
		t.Errorf("arg[3] = %#v, want empty string", gotArgs[3])
	}
	if obj, ok := gotArgs[4].(map[string]any); !ok || obj == nil || len(obj) != 0 {
		t.Errorf("arg[4] = %#v, want non-nil empty map", gotArgs[4])
	}
	if arr, ok := gotArgs[5].([]any); !ok || arr == nil || len(arr) != 0 {
		t.Errorf("arg[5] = %#v, want non-nil empty slice", gotArgs[5])
	}
	if gotArgs[6] != MaxSafeInteger {
		t.Errorf("arg[6] = %#v, want MaxSafeInteger", gotArgs[6])
	}
	if gotArgs[7] != MinSafeInteger {
		t.Errorf("arg[7] = %#v, want MinSafeInteger", gotArgs[7])
	}
	if gotArgs[8] != float64(2.5) {
		t.Errorf("arg[8] = %#v, want 2.5", gotArgs[8])
	}
	if !reflect.DeepEqual(gotArgs[9], map[string]any{"k": "v"}) {
		t.Errorf("arg[9] (null-proto object) = %#v, want {k:v}", gotArgs[9])
	}
}

func TestInputs_RejectUnsafeIntegersNaNInfLimitsAndTypes(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{
		InputLimits: InputLimits{
			MaxDepth: 4,
			MaxBytes: 256,
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Build a deeply nested map (depth 5 > MaxDepth 4).
	deep := map[string]any{"v": 1}
	for range 4 {
		deep = map[string]any{"nest": deep}
	}

	// Build a circular map.
	cyclicMap := map[string]any{}
	cyclicMap["self"] = cyclicMap

	// Build a circular slice.
	cyclicSlice := make([]any, 1)
	cyclicSlice[0] = cyclicSlice

	cases := []struct {
		name     string
		inputs   map[string]any
		wantErr  error
		contains string
	}{
		{
			name:     "int64 above max safe integer",
			inputs:   map[string]any{"id": MaxSafeInteger + 1},
			wantErr:  ErrUnsafeInteger,
			contains: "strings",
		},
		{
			name:     "int64 below min safe integer",
			inputs:   map[string]any{"id": MinSafeInteger - 1},
			wantErr:  ErrUnsafeInteger,
			contains: "strings",
		},
		{
			name:     "max int64",
			inputs:   map[string]any{"id": int64(math.MaxInt64)},
			wantErr:  ErrUnsafeInteger,
			contains: "safe integer",
		},
		{
			name:     "uint64 above max safe integer",
			inputs:   map[string]any{"id": uint64(MaxSafeInteger) + 1},
			wantErr:  ErrUnsafeInteger,
			contains: "strings",
		},
		{
			name:     "float64 unsafe integer 2^53",
			inputs:   map[string]any{"id": float64(MaxSafeInteger + 1)},
			wantErr:  ErrUnsafeInteger,
			contains: "strings",
		},
		{
			name:     "json.Number above max safe integer",
			inputs:   map[string]any{"id": json.Number("9007199254740992")},
			wantErr:  ErrUnsafeInteger,
			contains: "strings",
		},
		{
			name:     "json.Number huge integer",
			inputs:   map[string]any{"id": json.Number("999999999999999999999999999")},
			wantErr:  ErrUnsafeInteger,
			contains: "strings",
		},
		{
			name:     "json.Number scientific integer overflow",
			inputs:   map[string]any{"id": json.Number("1e20")},
			wantErr:  ErrUnsafeInteger,
			contains: "strings",
		},
		{
			name:     "json.RawMessage with unsafe big integer",
			inputs:   map[string]any{"raw": json.RawMessage(`{"id":9007199254740993}`)},
			wantErr:  ErrUnsafeInteger,
			contains: "strings",
		},
		{
			name:     "big.Int rejected",
			inputs:   map[string]any{"id": big.NewInt(42)},
			wantErr:  ErrUnsafeInteger,
			contains: "strings",
		},
		{
			name:     "NaN rejected",
			inputs:   map[string]any{"n": math.NaN()},
			wantErr:  ErrUnsupportedType,
			contains: "non-finite",
		},
		{
			name:     "+Inf rejected",
			inputs:   map[string]any{"n": math.Inf(1)},
			wantErr:  ErrUnsupportedType,
			contains: "non-finite",
		},
		{
			name:     "-Inf rejected",
			inputs:   map[string]any{"n": math.Inf(-1)},
			wantErr:  ErrUnsupportedType,
			contains: "non-finite",
		},
		{
			name:     "depth exceeded",
			inputs:   deep,
			wantErr:  ErrInputDepthExceeded,
			contains: "depth",
		},
		{
			name:     "size exceeded",
			inputs:   map[string]any{"big": strings.Repeat("a", 300)},
			wantErr:  ErrInputSizeExceeded,
			contains: "size",
		},
		{
			name:     "raw Go func rejected",
			inputs:   map[string]any{"fn": func() int { return 1 }},
			wantErr:  ErrUnsupportedType,
			contains: "NewFunc",
		},
		{
			name:     "nil handler HostFunc rejected",
			inputs:   map[string]any{"fn": &HostFunc{name: "broken"}},
			wantErr:  ErrUnsupportedType,
			contains: "nil handler",
		},
		{
			name:     "channel rejected",
			inputs:   map[string]any{"ch": make(chan int)},
			wantErr:  ErrUnsupportedType,
			contains: "unsupported Go type",
		},
		{
			name:     "non-string map key rejected",
			inputs:   map[string]any{"m": map[int]string{1: "a"}},
			wantErr:  ErrUnsupportedType,
			contains: "string-keyed",
		},
		{
			name:     "circular map rejected",
			inputs:   cyclicMap,
			wantErr:  ErrUnsupportedType,
			contains: "circular",
		},
		{
			name:     "circular slice rejected",
			inputs:   map[string]any{"s": cyclicSlice},
			wantErr:  ErrUnsupportedType,
			contains: "circular",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.Eval(context.Background(), `globalThis.ran = true; 1`, tc.inputs)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("expected ErrInvalidInput, got %v", err)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v, got %v", tc.wantErr, err)
			}
			if tc.contains != "" && !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.contains)
			}
		})
	}

	// Confirm none of the rejected turns executed JS.
	ran := mustEval(t, r, `typeof globalThis.ran`, nil)
	if ran.Value != "undefined" {
		t.Fatalf("JS executed despite invalid inputs: globalThis.ran = %v", ran.Value)
	}
}

func TestHostFunc_InvalidArgumentsNeverInvokeBusinessHandler(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{
		InputLimits: InputLimits{
			MaxDepth: 3,
			MaxBytes: 128,
		},
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	var asyncCalls atomic.Int32
	var syncCalls atomic.Int32

	opts := HostFuncOptions{
		Name:    "strictOp",
		MinArgs: 1,
		MaxArgs: 2,
		ValidateArgs: func(args []any) error {
			if s, ok := args[0].(string); ok && s == "forbidden" {
				return errors.New("custom validator rejected 'forbidden'")
			}
			return nil
		},
	}

	asyncFn := NewHostFunc(opts, func(_ context.Context, args []any) (any, error) {
		asyncCalls.Add(1)
		return args[0], nil
	})
	syncOpts := opts
	syncOpts.Name = "strictSyncOp"
	syncOpts.Sync = true
	syncFn := NewHostFunc(syncOpts, func(_ context.Context, args []any) (any, error) {
		syncCalls.Add(1)
		return args[0], nil
	})

	zeroArgFn := NewHostFunc(HostFuncOptions{Name: "zeroArg", NoArgs: true}, func(_ context.Context, _ []any) (any, error) {
		asyncCalls.Add(1)
		return "ok", nil
	})

	invalidCases := []string{
		`fn()`,                            // too few args (MinArgs=1)
		`fn(1, 2, 3)`,                     // too many args (MaxArgs=2)
		`fn(undefined)`,                   // undefined
		`fn([1, undefined])`,              // nested undefined
		`fn({ a: undefined })`,            // property undefined
		`fn(Number.MAX_SAFE_INTEGER + 1)`, // unsafe +big int
		`fn(Number.MIN_SAFE_INTEGER - 1)`, // unsafe -big int
		`fn(1e20)`,                        // scientific big int
		`fn(9007199254740992n)`,           // BigInt
		`fn(NaN)`,                         // NaN
		`fn(Infinity)`,                    // +Infinity
		`fn(-Infinity)`,                   // -Infinity
		`fn(Symbol("s"))`,                 // Symbol
		`fn(() => 1)`,                     // Function
		`fn(new Date())`,                  // Date
		`fn(/abc/)`,                       // RegExp
		`fn(new Map())`,                   // Map
		`fn(new Set())`,                   // Set
		`fn(Promise.resolve(1))`,          // Promise
		`fn(Object.setPrototypeOf(Promise.resolve(1), Object.prototype))`, // forged proto Promise
		`fn(new Error("e"))`,                // Error
		`fn(new Uint8Array(4))`,             // TypedArray
		`fn(new Number(1))`,                 // boxed Number
		`fn(new (class Custom {})())`,       // custom class instance
		`fn({ a: { b: { c: { d: 1 } } } })`, // depth 4 > MaxDepth 3
		`fn("x".repeat(200))`,               // size > MaxBytes 128
		`fn(new Array(1000000))`,            // huge sparse array
		`(() => { const a = {}; a.self = a; return fn(a); })()`,
		`(() => { const a = []; a.push(a); return fn(a); })()`,
		`fn({ get x() { throw new Error("getter-boom"); } })`,
		`fn("forbidden")`, // custom ValidateArgs
	}

	inputs := map[string]any{
		"asyncFn":   asyncFn,
		"syncFn":    syncFn,
		"zeroArgFn": zeroArgFn,
	}

	// Test every invalid case against async host function (must reject Promise, catchable in try/catch).
	for i, expr := range invalidCases {
		code := fmt.Sprintf(`
			const fn = inputs.asyncFn;
			let caught = null;
			try {
				await (%s);
			} catch (e) {
				caught = { isErr: e instanceof Error, isTypeErr: e instanceof TypeError, msg: e.message };
			}
			caught
		`, expr)
		res := mustEval(t, r, code, inputs)
		m, ok := res.Value.(map[string]any)
		if !ok || m["isErr"] != true || m["isTypeErr"] != true {
			t.Fatalf("async case[%d] %q did not reject with TypeError: got %#v", i, expr, res.Value)
		}
	}

	// Test NoArgs violation.
	resNoArgs := mustEval(t, r, `
		let msg = "";
		try { await inputs.zeroArgFn(1); } catch (e) { msg = e.message; }
		msg
	`, inputs)
	if !strings.Contains(fmt.Sprint(resNoArgs.Value), "expected 0 arguments") {
		t.Fatalf("NoArgs rejection message mismatch: %v", resNoArgs.Value)
	}

	// Test every invalid case against sync host function (must throw TypeError, catchable in try/catch).
	for i, expr := range invalidCases {
		code := fmt.Sprintf(`
			const fn = inputs.syncFn;
			let caught = null;
			try {
				%s;
			} catch (e) {
				caught = { isErr: e instanceof Error, isTypeErr: e instanceof TypeError, msg: e.message };
			}
			caught
		`, expr)
		res := mustEval(t, r, code, inputs)
		m, ok := res.Value.(map[string]any)
		if !ok || m["isErr"] != true || m["isTypeErr"] != true {
			t.Fatalf("sync case[%d] %q did not throw TypeError: got %#v", i, expr, res.Value)
		}
	}

	if asyncCalls.Load() != 0 {
		t.Fatalf("business async handler invoked %d times on invalid args, want 0", asyncCalls.Load())
	}
	if syncCalls.Load() != 0 {
		t.Fatalf("business sync handler invoked %d times on invalid args, want 0", syncCalls.Load())
	}

	// Tampering with globalThis.Object cannot bypass intrinsic plain-object validation.
	resTamper := mustEval(t, r, `
		const origObject = globalThis.Object;
		let rejected = false;
		try {
			globalThis.Object = { prototype: Map.prototype };
			try {
				await inputs.asyncFn(new Map());
			} catch (e) {
				rejected = e instanceof TypeError;
			}
		} finally {
			globalThis.Object = origObject;
		}
		rejected
	`, inputs)
	if resTamper.Value != true {
		t.Fatalf("tampering with globalThis.Object bypassed Map rejection: got %#v", resTamper.Value)
	}
	if asyncCalls.Load() != 0 {
		t.Fatalf("business async handler invoked after globalThis.Object tampering")
	}
}

func TestHostFunc_PromiseAllConcurrencyAndErrorCatching(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Barrier verifies multiple async calls actually execute concurrently in parallel goroutines.
	const total = 6
	var arrived atomic.Int32
	allArrived := make(chan struct{})

	fetch := NewFunc("fetch", func(ctx context.Context, args []any) (any, error) {
		id := args[0].(int64)
		if arrived.Add(1) == total {
			close(allArrived)
		}
		select {
		case <-allArrived:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
			return nil, errors.New("concurrent barrier timed out (async calls did not overlap)")
		}
		// Stagger completion in reverse order to prove 1:1 result correlation.
		time.Sleep(time.Duration(total-id) * 5 * time.Millisecond)
		return map[string]any{"id": id, "label": fmt.Sprintf("item-%d", id)}, nil
	})

	maybeFail := NewFunc("maybeFail", func(_ context.Context, args []any) (any, error) {
		id := args[0].(int64)
		if id == 2 {
			return nil, errors.New("boom-from-go-2")
		}
		return fmt.Sprintf("ok-%d", id), nil
	})

	inputs := map[string]any{
		"fetch":     fetch,
		"maybeFail": maybeFail,
	}

	res := mustEval(t, r, `
		const p = inputs.fetch(0);
		const isPromise = p instanceof Promise;
		const rest = [1, 2, 3, 4, 5].map(i => inputs.fetch(i));
		const results = await Promise.all([p, ...rest]);

		let allRejectedMsg = "";
		try {
			await Promise.all([inputs.maybeFail(1), inputs.maybeFail(2), inputs.maybeFail(3)]);
		} catch (e) {
			allRejectedMsg = e.message;
		}

		const settled = await Promise.allSettled([inputs.maybeFail(1), inputs.maybeFail(2), inputs.maybeFail(3)]);
		({
			isPromise,
			ids: results.map(x => x.id),
			labels: results.map(x => x.label),
			allRejectedMsg,
			settledStatuses: settled.map(s => s.status),
			settledValues: settled.map(s => s.status === "fulfilled" ? s.value : s.reason.message),
		})
	`, inputs)

	m := res.Value.(map[string]any)
	if m["isPromise"] != true {
		t.Fatalf("default host func did not return Promise: %#v", m["isPromise"])
	}
	wantIDs := []any{int64(0), int64(1), int64(2), int64(3), int64(4), int64(5)}
	if !reflect.DeepEqual(m["ids"], wantIDs) {
		t.Fatalf("Promise.all ids = %#v, want %#v", m["ids"], wantIDs)
	}
	wantLabels := []any{"item-0", "item-1", "item-2", "item-3", "item-4", "item-5"}
	if !reflect.DeepEqual(m["labels"], wantLabels) {
		t.Fatalf("Promise.all labels = %#v, want %#v", m["labels"], wantLabels)
	}
	if !strings.Contains(fmt.Sprint(m["allRejectedMsg"]), "boom-from-go-2") {
		t.Fatalf("Promise.all rejection not caught properly: %v", m["allRejectedMsg"])
	}
	wantStatuses := []any{"fulfilled", "rejected", "fulfilled"}
	if !reflect.DeepEqual(m["settledStatuses"], wantStatuses) {
		t.Fatalf("Promise.allSettled statuses = %#v, want %#v", m["settledStatuses"], wantStatuses)
	}
}

func TestHostFunc_UnifiedPathBetweenInputsAndModuleExports(t *testing.T) {
	var calls atomic.Int32
	sharedAsync := NewHostFunc(HostFuncOptions{
		Name:    "shared.double",
		MinArgs: 1,
		MaxArgs: 1,
		ValidateArgs: func(args []any) error {
			if _, ok := args[0].(int64); !ok {
				return errors.New("expected integer")
			}
			return nil
		},
	}, func(_ context.Context, args []any) (any, error) {
		calls.Add(1)
		n := args[0].(int64)
		if n < 0 {
			return nil, errors.New("negative not allowed")
		}
		return n * 2, nil
	})

	sharedSync := NewSyncFunc("shared.tag", func(_ context.Context, args []any) (any, error) {
		return "tag:" + fmt.Sprint(args[0]), nil
	})

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("mathmod", map[string]any{
		"double": sharedAsync,
		"tag":    sharedSync,
		"nested": map[string]any{
			"double": sharedAsync,
		},
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	inputs := map[string]any{
		"double": sharedAsync,
		"tag":    sharedSync,
		"nested": map[string]any{
			"double": sharedAsync,
		},
	}

	res := mustEval(t, r, `
		const mod = require("mathmod");
		const rInput = await inputs.double(21);
		const rMod = await mod.double(21);
		const rNestedIn = await inputs.nested.double(10);
		const rNestedMod = await mod.nested.double(10);
		const sInput = inputs.tag("a");
		const sMod = mod.tag("a");

		let errInputArg = "";
		try { await inputs.double("bad"); } catch (e) { errInputArg = e.message; }
		let errModArg = "";
		try { await mod.double("bad"); } catch (e) { errModArg = e.message; }

		let errInputGo = "";
		try { await inputs.double(-1); } catch (e) { errInputGo = e.message; }
		let errModGo = "";
		try { await mod.double(-1); } catch (e) { errModGo = e.message; }

		({ rInput, rMod, rNestedIn, rNestedMod, sInput, sMod, errInputArg, errModArg, errInputGo, errModGo })
	`, inputs)

	m := res.Value.(map[string]any)
	if m["rInput"] != int64(42) || m["rMod"] != int64(42) {
		t.Fatalf("results mismatch: %#v", m)
	}
	if m["rNestedIn"] != int64(20) || m["rNestedMod"] != int64(20) {
		t.Fatalf("nested results mismatch: %#v", m)
	}
	if m["sInput"] != "tag:a" || m["sMod"] != "tag:a" {
		t.Fatalf("sync results mismatch: %#v", m)
	}
	// Identical validation and Go error messages through both paths.
	if m["errInputArg"] == "" || m["errInputArg"] != m["errModArg"] {
		t.Fatalf("validation error diverged between inputs and module: %q vs %q", m["errInputArg"], m["errModArg"])
	}
	if m["errInputGo"] == "" || m["errInputGo"] != m["errModGo"] {
		t.Fatalf("Go error diverged between inputs and module: %q vs %q", m["errInputGo"], m["errModGo"])
	}
	// 4 successful calls + 2 negative calls = 6; the 2 invalid string arg calls must NOT invoke handler.
	if calls.Load() != 6 {
		t.Fatalf("handler calls = %d, want 6", calls.Load())
	}
}

func TestHostFunc_TryCatchAllErrorKindsAndReturnValidation(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	inputs := map[string]any{
		"asyncErr": NewFunc("asyncErr", func(context.Context, []any) (any, error) {
			return nil, errors.New("async-go-failure")
		}),
		"syncErr": NewSyncFunc("syncErr", func(context.Context, []any) (any, error) {
			return nil, errors.New("sync-go-failure")
		}),
		"asyncPanic": NewFunc("asyncPanic", func(context.Context, []any) (any, error) {
			panic("async-go-panic")
		}),
		"syncPanic": NewSyncFunc("syncPanic", func(context.Context, []any) (any, error) {
			panic("sync-go-panic")
		}),
		"badReturnAsync": NewFunc("badReturnAsync", func(context.Context, []any) (any, error) {
			return MaxSafeInteger + 1, nil
		}),
		"badReturnSync": NewSyncFunc("badReturnSync", func(context.Context, []any) (any, error) {
			return math.NaN(), nil
		}),
	}

	res := mustEval(t, r, `
		async function capture(fn) {
			try {
				await fn();
				return "NO_ERROR";
			} catch (e) {
				return (e instanceof Error ? "ERR:" : "NONERR:") + (e && e.message ? e.message : String(e));
			}
		}
		({
			jsSync: await capture(() => { throw new Error("js-sync-throw"); }),
			jsRej: await capture(() => Promise.reject(new Error("js-promise-reject"))),
			asyncErr: await capture(() => inputs.asyncErr()),
			syncErr: await capture(() => inputs.syncErr()),
			asyncPanic: await capture(() => inputs.asyncPanic()),
			syncPanic: await capture(() => inputs.syncPanic()),
			badReturnAsync: await capture(() => inputs.badReturnAsync()),
			badReturnSync: await capture(() => inputs.badReturnSync()),
		})
	`, inputs)

	m := res.Value.(map[string]any)
	expectContains := map[string]string{
		"jsSync":         "ERR:js-sync-throw",
		"jsRej":          "ERR:js-promise-reject",
		"asyncErr":       "async-go-failure",
		"syncErr":        "sync-go-failure",
		"asyncPanic":     "async-go-panic",
		"syncPanic":      "sync-go-panic",
		"badReturnAsync": "safe integer",
		"badReturnSync":  "non-finite",
	}
	for k, want := range expectContains {
		got := fmt.Sprint(m[k])
		if !strings.HasPrefix(got, "ERR:") || !strings.Contains(got, want) {
			t.Errorf("case %q: got %q, want prefix ERR: containing %q", k, got, want)
		}
	}
}

func TestHostFunc_PlainJSONCannotForgeFunctionsAndSnapshotIsolation(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	origModSlice := []string{"a", "b"}
	_ = reg.RegisterNative("sharedcfg", map[string]any{
		"items": origModSlice,
	})

	r1, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime r1: %v", err)
	}
	defer r1.Close()

	r2, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime r2: %v", err)
	}
	defer r2.Close()

	var forged map[string]any
	if err := json.Unmarshal([]byte(`{
		"fakeFunc": {"__host_func__": true, "name": "exec", "sync": true, "permissions": ["admin"]},
		"nested": {"name": "Alice", "tags": ["x", "y"]}
	}`), &forged); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	res := mustEval(t, r1, `
		const fakeType = typeof inputs.fakeFunc;
		let callFailed = false;
		try { inputs.fakeFunc(); } catch (e) { callFailed = e instanceof TypeError; }

		// Mutate inputs and module exports heavily in JS.
		inputs.nested.name = "Mallory";
		inputs.nested.tags.push("z");
		inputs.addedByJS = true;
		require("sharedcfg").items.push("mutated");

		({ fakeType, callFailed })
	`, forged)

	m := res.Value.(map[string]any)
	if m["fakeType"] != "object" || m["callFailed"] != true {
		t.Fatalf("plain JSON forged function behavior: %#v", m)
	}

	// Host's original Go maps/slices must be untouched.
	nested := forged["nested"].(map[string]any)
	if nested["name"] != "Alice" {
		t.Fatalf("host input map mutated by JS: got %v", nested["name"])
	}
	if tags := nested["tags"].([]any); len(tags) != 2 {
		t.Fatalf("host input slice mutated by JS: got %v", tags)
	}
	if _, exists := forged["addedByJS"]; exists {
		t.Fatalf("JS added key to host input map")
	}
	if len(origModSlice) != 2 {
		t.Fatalf("host native module slice mutated by JS: got %v", origModSlice)
	}

	// Independent runtime sees unmutated native module snapshot.
	res2 := mustEval(t, r2, `require("sharedcfg").items`, nil)
	if !reflect.DeepEqual(res2.Value, []any{"a", "b"}) {
		t.Fatalf("second runtime saw mutated module export: %#v", res2.Value)
	}
}

func TestHostFunc_UnregisteredCapabilityDiagnosticsNoFallback(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("onlymod", map[string]any{
		"ping": NewSyncFunc("onlymod.ping", func(context.Context, []any) (any, error) {
			return "pong", nil
		}),
	})
	_ = reg.RegisterNative("badmod", map[string]any{
		"raw": func() int { return 1 },
	})

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	inputs := map[string]any{
		"onlyinput": NewFunc("onlyinput", func(context.Context, []any) (any, error) {
			return "from-input", nil
		}),
	}

	res := mustEval(t, r, `
		function capture(fn) {
			try { fn(); return "NO_ERROR"; } catch (e) { return e.message || String(e); }
		}
		({
			missingMod: capture(() => require("nonexistent")),
			noFallbackToInputs: capture(() => require("onlyinput")),
			noFallbackToModules: capture(() => inputs.onlymod()),
			missingExport: capture(() => require("onlymod").missingFn()),
			badMod: capture(() => require("badmod")),
			emptyReq: capture(() => require("")),
			nonStringReq: capture(() => require(123)),
			returningModWorks: require("onlymod").ping(),
		})
	`, inputs)

	m := res.Value.(map[string]any)
	if !strings.Contains(fmt.Sprint(m["missingMod"]), "capability not found") || !strings.Contains(fmt.Sprint(m["missingMod"]), "nonexistent") {
		t.Fatalf("missingMod diagnostic unclear: %v", m["missingMod"])
	}
	if !strings.Contains(fmt.Sprint(m["noFallbackToInputs"]), "capability not found") || !strings.Contains(fmt.Sprint(m["noFallbackToInputs"]), "onlyinput") {
		t.Fatalf("require() fell back or gave unclear error for inputs-only key: %v", m["noFallbackToInputs"])
	}
	if fmt.Sprint(m["noFallbackToModules"]) == "NO_ERROR" {
		t.Fatalf("inputs.onlymod() unexpectedly succeeded by falling back to module")
	}
	if fmt.Sprint(m["missingExport"]) == "NO_ERROR" {
		t.Fatalf("calling missing export unexpectedly succeeded")
	}
	if !strings.Contains(fmt.Sprint(m["badMod"]), "raw Go functions") {
		t.Fatalf("badMod error unclear: %v", m["badMod"])
	}
	if !strings.Contains(fmt.Sprint(m["emptyReq"]), "non-empty") {
		t.Fatalf("emptyReq error unclear: %v", m["emptyReq"])
	}
	if !strings.Contains(fmt.Sprint(m["nonStringReq"]), "non-empty") {
		t.Fatalf("nonStringReq error unclear: %v", m["nonStringReq"])
	}
	if m["returningModWorks"] != "pong" {
		t.Fatalf("onlymod.ping() = %#v, want pong", m["returningModWorks"])
	}

	// Returning a native module object directly from a turn must not break async thenable probing.
	modRes := mustEval(t, r, `require("onlymod")`, nil)
	if !modRes.HasResult {
		t.Fatalf("returning require('onlymod') produced HasResult=false")
	}
}

func TestHostFunc_AsyncContextCanceledOnTimeoutAndClose(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	started := make(chan struct{})
	canceled := make(chan error, 1)
	var once sync.Once

	waitFn := NewFunc("waitForever", func(ctx context.Context, _ []any) (any, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		canceled <- ctx.Err()
		return nil, ctx.Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	evalDone := make(chan struct{})
	go func() {
		select {
		case <-started:
			cancel()
		case <-evalDone:
		}
	}()

	_, err = r.Eval(ctx, `await inputs.waitForever()`, map[string]any{"waitForever": waitFn})
	close(evalDone)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
		t.Fatalf("expected ErrKindInterrupted, got %v", err)
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("async host function never started")
	}
	select {
	case cErr := <-canceled:
		if !errors.Is(cErr, context.DeadlineExceeded) && !errors.Is(cErr, context.Canceled) {
			t.Fatalf("expected deadline/cancel error in async handler, got %v", cErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("async host function context was not canceled on timeout")
	}

	// Regression check for UAT #12: repeatedly racing ctx cancel with an async HostFunc
	// returning ctx.Err() must never deadlock EvalWithOptions when doneCh already has
	// the rejected error outcome while completed == true.
	for i := range 30 {
		iterStarted := make(chan struct{})
		var iterOnce sync.Once
		iterWait := NewFunc("iterWait", func(ctx context.Context, _ []any) (any, error) {
			iterOnce.Do(func() { close(iterStarted) })
			<-ctx.Done()
			return nil, ctx.Err()
		})
		iCtx, iCancel := context.WithCancel(context.Background())
		iDone := make(chan struct{})
		go func() {
			select {
			case <-iterStarted:
				iCancel()
			case <-iDone:
			}
		}()
		_, iErr := r.Eval(iCtx, `await inputs.iterWait()`, map[string]any{"iterWait": iterWait})
		close(iDone)
		iCancel()
		var iEv *EvalError
		if !errors.As(iErr, &iEv) || iEv.Kind != ErrKindInterrupted {
			t.Fatalf("iter %d: expected ErrKindInterrupted, got %v", i, iErr)
		}
	}
}
