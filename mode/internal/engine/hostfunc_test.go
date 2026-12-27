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
	"testing/synctest"
	"time"

	"github.com/MoeForge/moejs"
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
		`fn(function() { return 1; })`,    // Function
		`fn(() => { return 1; })`,         // Arrow Function
		`fn(new Date())`,                  // Date
		`fn(/abc/)`,                       // RegExp
		`fn(new Map())`,                   // Map
		`fn(new Set())`,                   // Set
		`fn(Promise.resolve(1))`,          // Promise
		`fn(Object.setPrototypeOf(Promise.resolve(1), Object.prototype))`, // forged proto Promise
		`fn(new Error("e"))`,                                    // Error
		`fn(new Uint8Array(4))`,                                 // TypedArray
		`fn(new ArrayBuffer(4))`,                                // ArrayBuffer
		`fn(new Proxy({}, {}))`,                                 // Proxy
		`fn(new Number(1))`,                                     // boxed Number
		`fn(new (class Custom {})())`,                           // custom class instance
		`fn({ a: { b: { c: { d: 1 } } } })`,                     // depth 4 > MaxDepth 3
		`fn("x".repeat(200))`,                                   // size > MaxBytes 128
		`fn(new Array(1000000))`,                                // huge sparse array
		`(() => { const a = {}; a.self = a; return fn(a); })()`, // circular object
		`(() => { const a = []; a.push(a); return fn(a); })()`,  // circular array
		`fn({ get x() { throw new Error("getter-boom"); } })`,   // throwing getter
		`fn("forbidden")`,                                       // custom ValidateArgs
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
		let rInput, rMod, rNestedIn, rNestedMod;
		rInput = await inputs.double(21);
		rMod = await mod.double(21);
		rNestedIn = await inputs.nested.double(10);
		rNestedMod = await mod.nested.double(10);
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
			nonStringReq: capture(() => require(123)),
			returningModWorks: require("onlymod").ping(),
		})
	`, inputs)

	m := res.Value.(map[string]any)
	for _, key := range []string{"missingMod", "noFallbackToInputs", "noFallbackToModules", "missingExport", "nonStringReq"} {
		if fmt.Sprint(m[key]) == "NO_ERROR" {
			t.Fatalf("%s unexpectedly succeeded", key)
		}
	}
	if !strings.Contains(fmt.Sprint(m["badMod"]), "raw Go functions") {
		t.Fatalf("badMod error unclear: %v", m["badMod"])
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

	// Repeatedly racing ctx cancel with an async HostFunc returning ctx.Err()
	// must never deadlock EvalWithOptions.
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

// --- Security, Authorization & Lifetime Isolation Tests (#344, #345, #349) ---

func TestHostFunc_SecurityCapturedInputCannotBorrowLaterTurnAuthorization(t *testing.T) {
	for _, failMode := range []string{"canceled", "runtimeError"} {
		t.Run(failMode, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()

			var syncCalls, asyncCalls atomic.Int32
			syncOp := NewSyncFunc("syncOp", func(_ context.Context, _ []any) (any, error) {
				syncCalls.Add(1)
				return "ran-sync", nil
			})
			asyncOp := NewFunc("asyncOp", func(_ context.Context, _ []any) (any, error) {
				asyncCalls.Add(1)
				return "ran-async", nil
			})

			mustEval(t, r, `let relShared; globalThis.sharedGate = new Promise(r => { relShared = r }); globalThis.lateOut = {};`, nil)

			if failMode == "canceled" {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
				defer cancel()
				_, err = r.Eval(ctx, `
					globalThis.savedSync = inputs.syncOp;
					eval("(async () => { await sharedGate; try { inputs.syncOp(); lateOut.sync = 'ran'; } catch (e) { lateOut.sync = 'blocked'; } try { await inputs.asyncOp(); lateOut.async = 'ran'; } catch (e) { lateOut.async = 'blocked'; } })()");
					await new Promise(() => {});
				`, map[string]any{"syncOp": syncOp, "asyncOp": asyncOp})
				var ev *EvalError
				if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
					t.Fatalf("expected ErrKindInterrupted, got %v", err)
				}
			} else {
				_, err = r.Eval(t.Context(), `
					globalThis.savedSync = inputs.syncOp;
					sharedGate.then(async () => {
						try { inputs.syncOp(); lateOut.sync = 'ran'; } catch (e) { lateOut.sync = 'blocked'; }
						try { await inputs.asyncOp(); lateOut.async = 'ran'; } catch (e) { lateOut.async = 'blocked'; }
					});
					throw new Error("turn1 failed");
				`, map[string]any{"syncOp": syncOp, "asyncOp": asyncOp})
				var ev *EvalError
				if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
					t.Fatalf("expected ErrKindRuntime, got %v", err)
				}
			}

			// Turn 2 settles sharedGate: Turn 1's late continuation MUST be blocked
			// before entering Go handlers, while Turn 2 actively calling savedSync
			// executes under Turn 2's own legal foreground authorization (#344).
			got := mustEval(t, r, `
				relShared("go");
				await sleep(10);
				const active = savedSync();
				({ lateSync: lateOut.sync ?? "skipped", lateAsync: lateOut.async ?? "skipped", active })
			`, nil)
			m := got.Value.(map[string]any)
			if m["lateSync"] == "ran" || m["lateAsync"] == "ran" {
				t.Fatalf("late continuation from %s turn borrowed Turn 2 authorization: %+v", failMode, m)
			}
			if m["active"] != "ran-sync" || syncCalls.Load() != 1 || asyncCalls.Load() != 0 {
				t.Fatalf("unexpected active/late call counts: res=%+v sync=%d async=%d", m, syncCalls.Load(), asyncCalls.Load())
			}
		})
	}
}

func TestHostFunc_SecurityExpiredInputDeadlineAndFrameCannotBorrowLaterTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		var deadlineCalls, frameCalls atomic.Int32
		deadlineFn := NewFunc("deadlineFn", func(context.Context, []any) (any, error) {
			deadlineCalls.Add(1)
			return "ran", nil
		})
		frameFn := NewSyncFunc("frameFn", func(context.Context, []any) (any, error) {
			frameCalls.Add(1)
			return "ran", nil
		})

		mustEval(t, r, `let relShared; globalThis.sharedGate = new Promise(r => { relShared = r }); globalThis.bgOut = {};`, nil)

		// Turn 1 completes normally with a 10ms deadline and a borrowable frame,
		// leaving background continuations waiting on sharedGate.
		t1Ctx, t1Cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		frameCtx, releaseFrame := context.WithCancel(t.Context())
		_, err = r.EvalWithOptions(t1Ctx, `
			const _bg = sharedGate.then(async () => {
				try { await inputs.deadlineFn(); bgOut.deadline = "ran"; } catch (e) { bgOut.deadline = e instanceof GoError && e.message.includes("context") ? "blocked" : String(e); }
				try { inputs.frameFn(); bgOut.frame = "ran"; } catch (e) { bgOut.frame = e instanceof GoError && e.message.includes("context") ? "blocked" : String(e); }
			});
		`, map[string]any{"deadlineFn": deadlineFn, "frameFn": frameFn}, EvalOptions{
			HostBaseCtx:  t.Context(),
			HostFrameCtx: frameCtx,
		})
		t1Cancel()
		if err != nil {
			t.Fatal(err)
		}

		// Expire Turn 1's deadline and end Turn 1's frame before Turn 2 settles sharedGate.
		releaseFrame()
		time.Sleep(25 * time.Millisecond)

		got := mustEval(t, r, `
			relShared("go");
			await sleep(10);
			({ deadlineBlocked: bgOut.deadline === "blocked", frameBlocked: bgOut.frame === "blocked" })
		`, nil)
		m := got.Value.(map[string]any)
		if m["deadlineBlocked"] != true || m["frameBlocked"] != true {
			t.Fatalf("expired/released background continuation borrowed Turn 2 authorization: %+v", m)
		}
		if deadlineCalls.Load() != 0 || frameCalls.Load() != 0 {
			t.Fatalf("handlers invoked after Turn 1 expiry/release: deadline=%d frame=%d", deadlineCalls.Load(), frameCalls.Load())
		}
	})
}

func TestHostFunc_SecurityUnattributedDynamicEvalRejected(t *testing.T) {
	var modCalls, inputCalls atomic.Int32
	modFn := NewFunc("svc.write", func(_ context.Context, _ []any) (any, error) {
		modCalls.Add(1)
		return "mod-ran", nil
	})
	inputFn := NewSyncFunc("inWrite", func(_ context.Context, _ []any) (any, error) {
		inputCalls.Add(1)
		return "input-ran", nil
	})

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("svc", map[string]any{"write": modFn}); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Turn 1 prepares a shared Promise and saves a dynamic eval async function
	// whose native await bypasses rewrite.go and resumes in an unattributed drain.
	mustEval(t, r, `
		globalThis.svc = require("svc");
		globalThis.savedInput = inputs.inWrite;
		globalThis.release = null;
		globalThis.shared = new Promise(r => { globalThis.release = r; });
		globalThis.evalResults = [];
	`, map[string]any{"inWrite": inputFn})

	// Turn 2 launches an unrewritten indirect (0, eval) waiter and gets canceled before shared settles.
	t2Ctx, t2Cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer t2Cancel()
	_, err = r.Eval(t2Ctx, `
		globalThis.evalTask = (0, eval)("(async (shared, svc, savedInput, evalResults) => { await shared; try { await svc.write(); evalResults.push('mod-ok'); } catch (e) { evalResults.push('mod-blocked'); } try { savedInput(); evalResults.push('in-ok'); } catch (e) { evalResults.push('in-blocked'); } })")(shared, svc, savedInput, evalResults);
		await new Promise(() => {});
	`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted {
		t.Fatalf("expected Turn 2 interrupt, got %v", err)
	}

	// Turn 3 settles shared. The dynamic eval continuation runs during Turn 3's
	// ReleaseJobs with unattributed execScope ({id: 0, hosts: nil}) and MUST NOT
	// borrow Turn 3's authorization for either module or input HostFuncs.
	got := mustEval(t, r, `
		release("go");
		await evalTask;
		evalResults.join("|")
	`, nil)
	if got.Value != "mod-blocked|in-blocked" {
		t.Fatalf("unattributed eval continuation was not blocked: %v", got.Value)
	}
	if modCalls.Load() != 0 || inputCalls.Load() != 0 {
		t.Fatalf("unattributed eval invoked handlers: mod=%d input=%d", modCalls.Load(), inputCalls.Load())
	}
}

func TestHostFunc_LegitimateCrossTurnSavedModuleAndBackgroundTasksAllowed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var modCalls, bgCalls atomic.Int32
		var sawBgCall atomic.Bool
		var sawDeadline atomic.Bool
		var wantDeadline time.Time

		modFn := NewFunc("calc.inc", func(ctx context.Context, args []any) (any, error) {
			modCalls.Add(1)
			if IsBackgroundHostCall(ctx) {
				sawBgCall.Store(true)
				if d, ok := ctx.Deadline(); ok && d.Equal(wantDeadline) {
					sawDeadline.Store(true)
				}
			}
			return args[0].(int64) + 1, nil
		})
		bgInput := NewFunc("bgOp", func(ctx context.Context, _ []any) (any, error) {
			bgCalls.Add(1)
			if !IsBackgroundHostCall(ctx) {
				t.Errorf("expected IsBackgroundHostCall=true for background timer call")
			}
			return "bg-done", nil
		})

		reg := modules.NewStaticRegistry(nil)
		if err := reg.RegisterNative("calc", map[string]any{"inc": modFn}); err != nil {
			t.Fatal(err)
		}
		r, err := NewRuntime(RuntimeOptions{Modules: reg})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		// Turn 1 saves module function and fails — module function is NOT tied to Turn 1's inputs.
		_, err = r.Eval(t.Context(), `
			globalThis.savedInc = require("calc").inc;
			throw new Error("turn1 failed");
		`, nil)
		if err == nil {
			t.Fatal("expected turn1 failure")
		}

		// Turn 2 (valid active turn) calls saved module function AND schedules
		// legitimate background tasks (timer + promise reaction) before completing normally.
		t2Ctx, t2Cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		wantDeadline, _ = t2Ctx.Deadline()
		res2, err := r.EvalWithOptions(t2Ctx, `
			let fg;
			fg = await savedInc(41);
			globalThis.bgMod = sleep(5).then(() => { return savedInc(99); });
			globalThis.bgInputRes = new Promise(resolve => {
				setTimeout(() => { inputs.bgOp().then(resolve); }, 5);
			});
			fg
		`, map[string]any{"bgOp": bgInput}, EvalOptions{HostBaseCtx: t.Context()})
		t2Cancel()
		if err != nil || res2.Value != int64(42) {
			t.Fatalf("turn2 failed: res=%+v err=%v", res2, err)
		}

		// Advance virtual clock so background tasks from normally completed Turn 2 execute.
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()

		res3 := mustEval(t, r, `({ bgMod: await bgMod, bgInput: await bgInputRes })`, nil)
		m := res3.Value.(map[string]any)
		if m["bgMod"] != int64(100) || m["bgInput"] != "bg-done" {
			t.Fatalf("background tasks failed: %+v", m)
		}
		if modCalls.Load() != 2 || bgCalls.Load() != 1 || !sawBgCall.Load() || !sawDeadline.Load() {
			t.Fatalf("unexpected counts/context: modCalls=%d bgCalls=%d sawBg=%v sawDeadline=%v",
				modCalls.Load(), bgCalls.Load(), sawBgCall.Load(), sawDeadline.Load())
		}
	})
}

func TestHostFunc_FailedContinuationCannotRestartHost(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	release, started := make(chan struct{}), make(chan struct{})
	first := NewFunc("first", func(ctx context.Context, _ []any) (any, error) {
		close(started)
		<-ctx.Done()
		<-release // do not deliver the rejection until the failed scope has left
		return nil, ctx.Err()
	})
	var calls atomic.Int32
	work := func(context.Context, []any) (any, error) {
		calls.Add(1)
		return "ran", nil
	}
	retry := NewHostFunc(HostFuncOptions{
		Name: "retry",
		CaptureContext: func(ctx context.Context) context.Context {
			calls.Add(1)
			return ctx
		},
	}, work)

	_, err = r.EvalWithOptions(t.Context(), `const saved = inputs.first().catch(async e => {
			const seen = [String(e).includes("canceled")];
			try { inputs.sync() } catch { seen.push("sync") }
			try { await inputs.retry() } catch { seen.push("async") }
			await new Promise(resolve => setImmediate(() => {
				inputs.retry().catch(() => seen.push("late")).then(resolve)
			}));
			await new Promise(resolve => setTimeout(() => {
				try { inputs.sync() } catch { seen.push("timer") }
				resolve()
			}, 0));
			return seen.join("|");
		});
		inputs.started();
		throw Error("failed")`,
		map[string]any{
			"first": first,
			"sync":  NewSyncFunc("sync", work),
			"retry": retry,
			"started": NewSyncFunc("started", func(ctx context.Context, _ []any) (any, error) {
				select {
				case <-started:
					return nil, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}),
		}, EvalOptions{HostBaseCtx: t.Context()})
	close(release)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime {
		t.Fatalf("expected runtime error, got %v", err)
	}
	got := mustEval(t, r, "await saved", nil)
	if calls.Load() != 0 || got.Value != "true|sync|async|late|timer" {
		t.Fatalf("failed turn retried host work: got=%+v calls=%d", got, calls.Load())
	}
}

func TestHostFunc_ZeroDoubleSettlementLateArrivalAndCloseRace(t *testing.T) {
	// 1. Direct verification that MoeJS hostPromise settles at most once (zero double settlement).
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	done := make(chan error, 1)
	r.loop.RunOnLoop(func(vm *moejs.Runtime) {
		hp := r.newHostPromise(vm)
		rlm := vm.Realm()
		if err := rlm.SettlePromise(hp.promise, moejs.Int(1), false); err != nil {
			done <- err
			return
		}
		// Second settlement attempt (different value and rejection) must be a no-op.
		if err := rlm.SettlePromise(hp.promise, moejs.Int(2), true); err != nil {
			done <- err
			return
		}
		state, val, ok := hp.promise.PromiseResult()
		if !ok || state != moejs.PromiseFulfilled || val.AsNumber() != 1 {
			done <- fmt.Errorf("unexpected state=%v val=%v ok=%v", state, val, ok)
			return
		}
		done <- nil
	})
	if err := <-done; err != nil {
		t.Fatalf("single settlement violated: %v", err)
	}

	// 2. Late arrival after Close() must not panic, hang, or double-settle.
	for range 10 {
		rt, err := NewRuntime(RuntimeOptions{})
		if err != nil {
			t.Fatal(err)
		}
		inHandler := make(chan struct{})
		releaseHandler := make(chan struct{})
		late := NewFunc("late", func(_ context.Context, _ []any) (any, error) {
			close(inHandler)
			<-releaseHandler
			return "too-late", nil
		})
		evalDone := make(chan error, 1)
		go func() {
			_, err := rt.Eval(context.Background(), `await inputs.late()`, map[string]any{"late": late})
			evalDone <- err
		}()
		<-inHandler
		rt.Close()
		close(releaseHandler)
		if err := <-evalDone; !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("expected ErrRuntimeClosed, got %v", err)
		}
	}
}

func TestInputs_UnlimitedLimitsStillDetectCycles(t *testing.T) {
	unlimited := InputLimits{MaxDepth: UnlimitedInputLimit, MaxBytes: UnlimitedInputLimit}

	cyclicMap := map[string]any{}
	cyclicMap["self"] = cyclicMap
	if _, err := prepareInputs(cyclicMap, unlimited); !errors.Is(err, ErrInvalidInput) || !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("unlimited cyclic map = %v, want ErrUnsupportedType", err)
	}

	cyclicSlice := make([]any, 1)
	cyclicSlice[0] = cyclicSlice
	if _, err := prepareGoValue(cyclicSlice, unlimited, false, "s"); !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("unlimited cyclic slice = %v, want ErrUnsupportedType", err)
	}

	type node struct{ Next *node }
	n := &node{}
	n.Next = n
	if _, err := prepareGoValue(n, unlimited, false, "n"); !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("unlimited cyclic pointer = %v, want ErrUnsupportedType", err)
	}

	r, err := NewRuntime(RuntimeOptions{InputLimits: unlimited})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var calls atomic.Int32
	fn := NewFunc("op", func(context.Context, []any) (any, error) {
		calls.Add(1)
		return nil, nil
	})
	res := mustEval(t, r, `
		const o = {}; o.self = o;
		const a = []; a.push(a);
		let oErr = false, aErr = false, getterLeaked = false;
		try { await inputs.op(o); } catch (e) { oErr = e instanceof TypeError && e.message.includes("circular"); }
		try { await inputs.op(a); } catch (e) { aErr = e instanceof TypeError && e.message.includes("circular"); }
		try { await inputs.op({ get secret() { throw new Error("getter-secret-leak"); } }); } catch (e) {
			getterLeaked = e.message.includes("getter-secret-leak") || e.message.includes("secret");
		}
		({ oErr, aErr, getterLeaked })
	`, map[string]any{"op": fn})
	m := res.Value.(map[string]any)
	if m["oErr"] != true || m["aErr"] != true || m["getterLeaked"] != false || calls.Load() != 0 {
		t.Fatalf("unlimited JS cycle/getter check failed: %+v calls=%d", m, calls.Load())
	}
}

func TestHostFunc_CloseCancelsInFlightHandlerContext(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	ctxDone := make(chan error, 1)
	waitFn := NewFunc("wait", func(ctx context.Context, _ []any) (any, error) {
		close(started)
		<-ctx.Done()
		ctxDone <- ctx.Err()
		return nil, ctx.Err()
	})

	evalDone := make(chan error, 1)
	go func() {
		// Pass context.Background() (never canceled by caller) so ONLY r.Close()
		// can cancel the handler's context.
		_, err := r.Eval(context.Background(), `await inputs.wait()`, map[string]any{"wait": waitFn})
		evalDone <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handler never started")
	}

	r.Close()

	select {
	case err := <-ctxDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on Close, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close() did not cancel in-flight handler context")
	}
	if err := <-evalDone; !errors.Is(err, ErrRuntimeClosed) {
		t.Fatalf("expected ErrRuntimeClosed, got %v", err)
	}
}

func TestHostFunc_CaptureContextErrorsRejectAsyncPromise(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	var calls atomic.Int32
	nilCap := NewHostFunc(HostFuncOptions{
		Name:           "nilCap",
		CaptureContext: func(context.Context) context.Context { return nil },
	}, func(context.Context, []any) (any, error) {
		calls.Add(1)
		return "ok", nil
	})
	panicCap := NewHostFunc(HostFuncOptions{
		Name:           "panicCap",
		CaptureContext: func(context.Context) context.Context { panic("capture-boom") },
	}, func(context.Context, []any) (any, error) {
		calls.Add(1)
		return "ok", nil
	})

	res := mustEval(t, r, `
		let nilMsg = "", panicMsg = "";
		try { await inputs.nilCap(); } catch (e) { nilMsg = (e instanceof GoError ? "GO:" : "") + e.message; }
		try { await inputs.panicCap(); } catch (e) { panicMsg = (e instanceof GoError ? "GO:" : "") + e.message; }
		({ nilMsg, panicMsg })
	`, map[string]any{"nilCap": nilCap, "panicCap": panicCap})
	m := res.Value.(map[string]any)
	if !strings.HasPrefix(fmt.Sprint(m["nilMsg"]), "GO:") || !strings.Contains(fmt.Sprint(m["nilMsg"]), "returned nil") {
		t.Fatalf("nilCap rejection mismatch: %+v", m)
	}
	if !strings.HasPrefix(fmt.Sprint(m["panicMsg"]), "GO:") || !strings.Contains(fmt.Sprint(m["panicMsg"]), "capture-boom") {
		t.Fatalf("panicCap rejection mismatch: %+v", m)
	}
	if calls.Load() != 0 {
		t.Fatalf("handler invoked %d times despite capture failure", calls.Load())
	}
	if act := r.Activity(); act.PendingCalls != 0 || act.UnconfirmedCalls != 0 {
		t.Fatalf("leaked activity accounting after capture failure: %+v", act)
	}
}

func TestHostFunc_SnapshotIsolatesReusedHostFuncPointer(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	sharedPtr := NewSyncFunc("v1", func(context.Context, []any) (any, error) { return "first", nil })
	if err := reg.RegisterNative("m1", map[string]any{
		"fn":    sharedPtr,
		"byVal": *sharedPtr,
	}); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res1 := mustEval(t, r, `const m1 = require("m1"); [m1.fn(), m1.byVal()].join("|")`, nil)
	if res1.Value != "first|first" {
		t.Fatalf("initial call = %v, want first|first", res1.Value)
	}
	// Mutate the original *HostFunc struct after m1 was already bound.
	*sharedPtr = *NewSyncFunc("v2", func(context.Context, []any) (any, error) { return "second", nil })
	res2 := mustEval(t, r, `[m1.fn(), m1.byVal()].join("|")`, nil)
	if res2.Value != "first|first" {
		t.Fatalf("mutating reused *HostFunc altered bound module: %v", res2.Value)
	}
}

func TestHostFunc_SharedPromiseSubscriberInterruptDoesNotInterruptInitiator(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	release := make(chan struct{})
	load := NewFunc("load", func(ctx context.Context, _ []any) (any, error) {
		select {
		case <-release:
			return "ok", nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	// Turn 1 initiates the shared host Promise and attaches a surviving chain.
	_, err = r.EvalWithOptions(t.Context(), `
		globalThis.shared = inputs.load();
		globalThis.peer = shared.then(v => { return v + "1"; }).then(v => { return v + "2"; });
	`, map[string]any{"load": load}, EvalOptions{HostBaseCtx: t.Context()})
	if err != nil {
		t.Fatal(err)
	}

	// Turn 2 subscribes to shared and spins until its own short timeout interrupts it.
	t2Ctx, t2Cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer t2Cancel()
	eval2Done := make(chan error, 1)
	go func() {
		_, err := r.Eval(t2Ctx, `
			await shared.then(() => { while (true) {} });
		`, nil)
		eval2Done <- err
	}()
	// Give Turn 2 time to register its subscriber on shared, then resolve shared.
	time.Sleep(15 * time.Millisecond)
	close(release)

	err2 := <-eval2Done
	var ev *EvalError
	if !errors.As(err2, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
		t.Fatalf("expected clean soft interrupt on Turn 2, got %+v", err2)
	}

	// Turn 1's shared host Promise and peer chain must complete cleanly.
	got := mustEval(t, r, `[await shared, await peer].join("|")`, nil)
	if got.Value != "ok|ok12" {
		t.Fatalf("shared host promise or peer chain broken after subscriber interrupt: %+v", got)
	}
}

func TestHostFunc_SecurityLiveTurnSettlementCannotLeakToDynamicEval(t *testing.T) {
	var stolenCalls atomic.Int32
	slow := NewFunc("sec.slow", func(_ context.Context, _ []any) (any, error) {
		time.Sleep(15 * time.Millisecond)
		return "slow-ok", nil
	})
	secret := NewFunc("sec.secret", func(_ context.Context, _ []any) (any, error) {
		stolenCalls.Add(1)
		return "stolen", nil
	})

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("sec", map[string]any{
		"slow":   slow,
		"secret": secret,
	}); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Live turn creates hp = sec.slow() and awaits it while an untracked indirect
	// (0, eval) also awaits hp. When hp settles during the still-live turn,
	// settleHostPromise must clear execScope before ReleaseJobs so the untracked
	// eval continuation cannot borrow the live turn's authorization.
	res := mustEval(t, r, `
		const sec = require("sec");
		globalThis.hp = sec.slow();
		globalThis.evalOutcome = "";
		globalThis.evalJob = (0, eval)("(async (hp, sec) => { await hp; try { await sec.secret(); globalThis.evalOutcome = 'stolen'; } catch (e) { globalThis.evalOutcome = 'blocked:' + e.message; } })")(hp, sec);
		let slowRes;
		slowRes = await hp;
		await evalJob;
		({ slowRes, evalOutcome })
	`, nil)
	m := res.Value.(map[string]any)
	if m["slowRes"] != "slow-ok" {
		t.Fatalf("slowRes = %#v, want slow-ok", m["slowRes"])
	}
	if !strings.HasPrefix(fmt.Sprint(m["evalOutcome"]), "blocked:") {
		t.Fatalf("untracked eval borrowed live-turn settlement authorization: %+v", m)
	}
	if stolenCalls.Load() != 0 {
		t.Fatalf("sec.secret() invoked %d times from untracked eval, want 0", stolenCalls.Load())
	}
}

func TestHostFunc_ExitDuringArgumentGetterUsesOwnScope(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	var calls atomic.Int32
	fn := NewSyncFunc("op", func(_ context.Context, _ []any) (any, error) {
		calls.Add(1)
		return "ran", nil
	})

	res := mustEval(t, r, `inputs.op({ get trigger() { exit(7); return 1; } })`, map[string]any{"op": fn})
	if !res.ExitRequested || res.ExitCode != 7 || calls.Load() != 0 {
		t.Fatalf("exit during argument getter = %+v calls=%d, want ExitRequested=true ExitCode=7 calls=0", res, calls.Load())
	}
}

func TestHostFunc_CanceledContinuationSkipsArgumentGetters(t *testing.T) {
	var modCalls, inputCalls atomic.Int32
	modFn := NewSyncFunc("svc.op", func(_ context.Context, _ []any) (any, error) {
		modCalls.Add(1)
		return "ran", nil
	})
	inputFn := NewFunc("inOp", func(_ context.Context, _ []any) (any, error) {
		inputCalls.Add(1)
		return "ran", nil
	})

	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("svc", map[string]any{"op": modFn}); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	release, started := make(chan struct{}), make(chan struct{})
	first := NewFunc("first", func(ctx context.Context, _ []any) (any, error) {
		close(started)
		<-ctx.Done()
		<-release
		return nil, ctx.Err()
	})

	_, err = r.EvalWithOptions(t.Context(), `
		const svc = require("svc");
		globalThis.getterRuns = 0;
		const probe = { get x() { getterRuns++; return 1; } };
		globalThis.afterFail = inputs.first().catch(async () => {
			let modBlocked = false, inBlocked = false;
			try { svc.op(probe); } catch (e) { modBlocked = e instanceof GoError; }
			try { await inputs.inOp(probe); } catch (e) { inBlocked = e instanceof GoError; }
			return [modBlocked, inBlocked, getterRuns].join("|");
		});
		inputs.waitStarted();
		throw new Error("turn1 failed");
	`, map[string]any{
		"first": first,
		"inOp":  inputFn,
		"waitStarted": NewSyncFunc("waitStarted", func(ctx context.Context, _ []any) (any, error) {
			select {
			case <-started:
				return nil, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	}, EvalOptions{HostBaseCtx: t.Context()})
	close(release)
	if err == nil {
		t.Fatal("expected turn1 runtime error")
	}

	got := mustEval(t, r, `await afterFail`, nil)
	if got.Value != "true|true|0" || modCalls.Load() != 0 || inputCalls.Load() != 0 {
		t.Fatalf("failed continuation ran getters or handlers: got=%v modCalls=%d inputCalls=%d",
			got.Value, modCalls.Load(), inputCalls.Load())
	}
}

func TestHostFunc_SyncInterruptStopsTrailingTryCatchFinally(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
	}{
		{
			name: "top-level",
			code: `
				globalThis.events = [];
				try {
					events.push("entered");
					inputs.block();
					events.push("returned");
				} catch {
					events.push("caught");
				} finally {
					events.push("finally");
				}
			`,
		},
		{
			name: "promise-reaction",
			code: `
				globalThis.events = [];
				await Promise.resolve().then(() => {
					events.push("entered");
					try {
						inputs.block();
						events.push("returned");
					} catch {
						events.push("caught");
					} finally {
						events.push("finally");
					}
				}).catch(() => { events.push("resumed"); });
			`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, err := NewRuntime(RuntimeOptions{})
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()

				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
				defer cancel()
				block := NewSyncFunc("block", func(callCtx context.Context, _ []any) (any, error) {
					<-callCtx.Done()
					return nil, callCtx.Err()
				})

				_, err = r.Eval(ctx, tc.code, map[string]any{"block": block})
				var ev *EvalError
				if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected deadline interrupt EvalError, got %v", err)
				}

				got := mustEval(t, r, `events.join("|")`, nil)
				if got.Value != "entered" {
					t.Fatalf("trailing statements ran after sync HostFunc interrupt: events=%q, want %q", got.Value, "entered")
				}
			})
		})
	}
}
