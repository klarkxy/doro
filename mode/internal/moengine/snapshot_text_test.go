package moengine

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestSnapshotJSStringsAndBudgets(t *testing.T) {
	for _, tc := range []struct {
		expr         string
		cap, total   int
		reason, want string
	}{
		{`"A😀中"`, 10, 10, "", `"A😀中"`},
		{`"A😀中"`, 9, 15, "var_size_exceeded", ""},
		{`"A😀中"`, 10, 9, "total_size_exceeded", ""},
		{`"A😀中"`, 8, 5, "var_size_exceeded", ""},
		{`"中文".repeat(3000)`, 1024, 512, "var_size_exceeded", ""},
		{`"中".repeat(3000)`, 18000, 1024, "total_size_exceeded", ""},
		{`"x\ud800\udc00\ufffd"`, 64, 64, "", "\"x𐀀\ufffd\""},
		{`"\ud800"`, 64, 64, "lone_surrogate", ""},
		{`"\udc01"`, 64, 64, "lone_surrogate", ""},
		{`"\ud800" + "a"`, 64, 64, "lone_surrogate", ""},
		{`["ok","\ud800"]`, 64, 64, "lone_surrogate", ""},
		{`"\ud800"`, 4, 64, "var_size_exceeded", ""},
		{`"\ud800"`, 64, 4, "total_size_exceeded", ""},
		{`"A".repeat(300)+"\ud800"`, 2048, 2048, "lone_surrogate", ""},
		{`({["\udc01"]:5})`, 128, 128, "lone_surrogate", ""},
		{`({["\ufffd"]:5})`, 128, 128, "", "{\"\ufffd\":5}"},
		{`["\ud83d"+"\ude00", "数据"]`, 128, 128, "", `["😀","数据"]`},
	} {
		t.Run(tc.expr, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			mustEval(t, r, "const sample = "+tc.expr+"; 1", nil)
			s, err := r.InspectBindings(SnapshotOptions{MaxVarBytes: tc.cap, MaxTotalBytes: tc.total})
			if err != nil || len(s) != 1 {
				t.Fatalf("snapshots = %v, err=%v", s, err)
			}
			if s[0].UnarchivedReason != tc.reason || s[0].Restorable != (tc.reason == "") || string(s[0].ValueJSON) != tc.want {
				t.Fatalf("cap=%d total=%d status=%q bytes=%d want reason=%q value=%q", tc.cap, tc.total, s[0].UnarchivedReason, len(s[0].ValueJSON), tc.reason, tc.want)
			}
		})
	}
}

func TestSnapshotLongNestedStringPreservesLiveData(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{MaxResultBytes: 256})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data := strings.Repeat("中文🌳", 300)
	mustEval(t, r, `const example = {data: "中文🌳".repeat(300), imported:inputs.text}; 1`, map[string]any{"text": data})
	got := mustEval(t, r, "example", nil)
	if !got.HasResult || !got.Preview || !got.Truncated {
		t.Fatalf("expected truncated preview for long nested object, got %+v", got)
	}
	s, err := r.InspectBindings(SnapshotOptions{})
	if err != nil || len(s) != 1 || !s[0].Restorable {
		t.Fatalf("snapshot failed: %+v err=%v", s, err)
	}
	want, _ := json.Marshal(map[string]string{"data": data, "imported": data})
	if string(s[0].ValueJSON) != string(want) {
		t.Fatal("preview or inspection altered live data")
	}
}

// TestSnapshot_NoSideEffectsCapsAndLiveIdentity verifies strictly read-only
// snapshot inspection, exact UnarchivedReason markers for unpersistable values,
// per-binding and total size caps, live object identity preservation, and
// RestoreBinding validation.
func TestSnapshot_NoSideEffectsCapsAndLiveIdentity(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	if err := reg.RegisterNative("m", map[string]any{
		"ping": NewFunc("m.ping", func(context.Context, []any) (any, error) { return "pong", nil }),
	}); err != nil {
		t.Fatal(err)
	}

	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mustEval(t, r, `
		let getterRuns = 0;
		let proxyRuns = 0;

		const numConst = 42;
		let objLet = { a: 1, nested: [true, "hi", null] };
		const liveRef = objLet;
		const bigStr = "X".repeat(600);

		const fnVal = () => 1;
		const hostFn = require("m").ping;
		const promVal = new Promise(() => {});
		const dateVal = new Date(0);
		const nanVal = NaN;
		const undefVal = undefined;
		const bigIntVal = 123n;
		const symVal = Symbol("s");

		const circVal = { k: 1 };
		circVal.self = circVal;

		const getterObj = {
			ok: 1,
			get trap() { getterRuns++; throw new Error("boom"); }
		};
		const getterArr = Object.defineProperty([1], "0", {
			get() { getterRuns++; throw new Error("arr-boom"); },
			enumerable: true
		});
		const proxyVal = new Proxy({ a: 1 }, {
			get() { proxyRuns++; throw new Error("get"); },
			ownKeys() { proxyRuns++; throw new Error("keys"); },
			getOwnPropertyDescriptor() { proxyRuns++; throw new Error("desc"); }
		});
		const nestedProxyObj = { p: proxyVal };
	`, nil)

	snaps, err := r.InspectBindings(SnapshotOptions{
		MaxVarBytes:   400,
		MaxTotalBytes: 2048,
	})
	if err != nil {
		t.Fatalf("InspectBindings: %v", err)
	}

	// Verify ZERO getter or Proxy trap side effects occurred AND live object identity is intact!
	chk := mustEval(t, r, `[getterRuns, proxyRuns, liveRef === objLet]`, nil)
	if !reflect.DeepEqual(chk.Value, []any{int64(0), int64(0), true}) {
		t.Fatalf("InspectBindings triggered side effects or broke live identity: %+v", chk.Value)
	}

	byName := make(map[string]BindingSnapshot, len(snaps))
	for _, s := range snaps {
		byName[s.Name] = s
	}

	if _, exists := byName["_"]; exists {
		t.Fatalf("auto _ should not appear in user slots snapshot")
	}

	if s := byName["numConst"]; !s.Restorable || !s.IsConst || string(s.ValueJSON) != "42" || s.TypeSummary != "number" {
		t.Fatalf("numConst snap = %+v", s)
	}
	if s := byName["objLet"]; !s.Restorable || s.IsConst || !json.Valid(s.ValueJSON) || s.TypeSummary != "object(2 keys)" {
		t.Fatalf("objLet snap = %+v", s)
	}

	wantReasons := map[string]struct {
		reason  string
		summary string
	}{
		"bigStr":         {"var_size_exceeded", "string"},
		"fnVal":          {"function", "function"},
		"hostFn":         {"host_handle", "host_function"},
		"promVal":        {"promise", "promise"},
		"dateVal":        {"non_json_object", "date"},
		"nanVal":         {"non_finite_number", "number"},
		"undefVal":       {"undefined", "undefined"},
		"bigIntVal":      {"bigint", "bigint"},
		"symVal":         {"symbol", "symbol"},
		"circVal":        {"circular_reference", "object(2 keys)"},
		"getterObj":      {"accessor_property", "object(2 keys)"},
		"getterArr":      {"accessor_property", "array(1)"},
		"proxyVal":       {"proxy", "proxy"},
		"nestedProxyObj": {"proxy", "object(1 keys)"},
	}
	for name, want := range wantReasons {
		s, ok := byName[name]
		if !ok {
			t.Fatalf("missing snapshot entry for %q", name)
		}
		if s.Restorable || s.UnarchivedReason != want.reason || s.TypeSummary != want.summary {
			t.Fatalf("binding %q: got restorable=%v reason=%q summary=%q, want false / %q / %q",
				name, s.Restorable, s.UnarchivedReason, s.TypeSummary, want.reason, want.summary)
		}
	}

	// Mutating objLet after InspectBindings must remain observable via liveRef (never JSON-substituted).
	if got := mustEval(t, r, `objLet.a = 777; liveRef.a`, nil); got.Value != int64(777) {
		t.Fatalf("live window object identity broken: %+v", got)
	}

	// Verify RestoreBinding validation of invalid identifiers, malformed JSON, depth & size caps.
	r2, err := NewRuntime(RuntimeOptions{InputLimits: InputLimits{MaxDepth: 3, MaxBytes: 128}})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()

	// InspectBindings respects InputLimits.MaxDepth and cumulative MaxTotalBytes across bindings.
	mustEval(t, r2, `const okDepth = [[[1]]]; const tooDeep = [[[[1]]]]; const s1 = "a".repeat(80); const s2 = "b".repeat(80);`, nil)
	limitSnaps, err := r2.InspectBindings(SnapshotOptions{MaxVarBytes: 200, MaxTotalBytes: 130})
	if err != nil {
		t.Fatalf("InspectBindings with limits: %v", err)
	}
	limitMap := make(map[string]BindingSnapshot, len(limitSnaps))
	for _, ls := range limitSnaps {
		limitMap[ls.Name] = ls
	}
	if !limitMap["okDepth"].Restorable {
		t.Fatalf("okDepth should be restorable: %+v", limitMap["okDepth"])
	}
	if limitMap["tooDeep"].Restorable || limitMap["tooDeep"].UnarchivedReason != "max_depth_exceeded" {
		t.Fatalf("tooDeep snap = %+v, want max_depth_exceeded", limitMap["tooDeep"])
	}
	if !limitMap["s1"].Restorable || limitMap["s2"].Restorable || limitMap["s2"].UnarchivedReason != "total_size_exceeded" {
		t.Fatalf("total cap mismatch: s1=%+v s2=%+v", limitMap["s1"], limitMap["s2"])
	}

	for _, badName := range []string{"", "1abc", "bad name", "__proto__", "const", "await", "_error", "_1", "inputs", "__doro_def"} {
		if err := r2.RestoreBinding(badName, []byte(`1`), false); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("RestoreBinding(%q) = %v, want ErrInvalidInput", badName, err)
		}
	}
	if err := r2.RestoreBinding("okName", []byte(`{bad json`), false); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("malformed JSON err = %v, want ErrInvalidInput", err)
	}
	if err := r2.RestoreBinding("big", []byte(`"`+strings.Repeat("a", 200)+`"`), false); !errors.Is(err, ErrInvalidInput) || !errors.Is(err, ErrInputSizeExceeded) {
		t.Fatalf("oversized RestoreBinding err = %v, want ErrInvalidInput + ErrInputSizeExceeded", err)
	}
	if err := r2.RestoreBinding("deep", []byte(`[[[[]]]]`), false); !errors.Is(err, ErrInvalidInput) || !errors.Is(err, ErrInputDepthExceeded) {
		t.Fatalf("overdeep RestoreBinding err = %v, want ErrInvalidInput + ErrInputDepthExceeded", err)
	}

	// Non-configurable global cannot be overwritten by RestoreBinding.
	mustEval(t, r2, `Object.defineProperty(globalThis, "lockedGlobal", { value: 1, configurable: false, writable: false });`, nil)
	if err := r2.RestoreBinding("lockedGlobal", []byte(`2`), true); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("RestoreBinding on non-configurable global = %v, want ErrInvalidInput", err)
	}

	// RestoreBindingWithGuard honors preWriteCheck failure without mutating slots.
	guardErr := errors.New("guard rejected")
	if err := r2.RestoreBindingWithGuard(context.Background(), "guarded", []byte(`123`), false, func() error { return guardErr }); !errors.Is(err, guardErr) {
		t.Fatalf("preWriteCheck err = %v, want %v", err, guardErr)
	}
	if got := mustEval(t, r2, `typeof guarded`, nil); got.Value != "undefined" {
		t.Fatalf("preWriteCheck rejection mutated slot: %+v", got)
	}

	// RestoreBindingWithGuard stops without writing when ctx is already canceled.
	canceledCtx, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	if err := r2.RestoreBindingWithGuard(canceledCtx, "canceledBind", []byte(`123`), false, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RestoreBindingWithGuard err = %v, want context.Canceled", err)
	}
	if got := mustEval(t, r2, `typeof canceledBind`, nil); got.Value != "undefined" {
		t.Fatalf("canceled RestoreBindingWithGuard mutated slot: %+v", got)
	}
}

// TestSnapshot_GojaBackwardCompatibleFixture verifies that archive snapshots
// generated by the legacy Goja engine decode cleanly and restore faithfully
// into a MoeJS runtime (including const/let enforcement, UTF-8/emoji/U+FFFD,
// own "__proto__" properties without prototype pollution, and unpersistable markers).
func TestSnapshot_GojaBackwardCompatibleFixture(t *testing.T) {
	// Sanitized fixture matching the exact JSON encoding emitted by engine.InspectBindings (Goja).
	const gojaArchiveFixture = `[
		{
			"name": "config",
			"is_const": true,
			"type_summary": "object(3 keys)",
			"size_bytes": 62,
			"restorable": true,
			"value_json": "eyJlbnYiOiJwcm9kIiwibGltaXQiOjEwMCwidGFncyI6WyJhIiwi5Lit5paH8J+YgCJdfQ=="
		},
		{
			"name": "counter",
			"is_const": false,
			"type_summary": "number",
			"size_bytes": 2,
			"restorable": true,
			"value_json": "NDI="
		},
		{
			"name": "protoPayload",
			"is_const": true,
			"type_summary": "object(2 keys)",
			"size_bytes": 37,
			"restorable": true,
			"value_json": "eyJfX3Byb3RvX18iOnsicG9sbHV0ZWQiOnRydWV9LCJvayI6MX0="
		},
		{
			"name": "replacementChar",
			"is_const": true,
			"type_summary": "string",
			"size_bytes": 9,
			"restorable": true,
			"value_json": "Im9rLe+/vSI="
		},
		{
			"name": "closureFn",
			"is_const": true,
			"type_summary": "function",
			"restorable": false,
			"unarchived_reason": "function"
		},
		{
			"name": "pendingJob",
			"is_const": true,
			"type_summary": "promise",
			"restorable": false,
			"unarchived_reason": "promise"
		},
		{
			"name": "tagSym",
			"is_const": true,
			"type_summary": "symbol",
			"restorable": false,
			"unarchived_reason": "symbol"
		},
		{
			"name": "hostTool",
			"is_const": true,
			"type_summary": "host_function",
			"restorable": false,
			"unarchived_reason": "host_handle"
		}
	]`

	var archived []BindingSnapshot
	if err := json.Unmarshal([]byte(gojaArchiveFixture), &archived); err != nil {
		t.Fatalf("unmarshal Goja fixture: %v", err)
	}
	if len(archived) != 8 {
		t.Fatalf("fixture len = %d, want 8", len(archived))
	}

	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	restoredCount := 0
	unarchived := make(map[string]string)
	for _, snap := range archived {
		if !snap.Restorable {
			unarchived[snap.Name] = snap.UnarchivedReason
			continue
		}
		if err := r.RestoreBinding(snap.Name, snap.ValueJSON, snap.IsConst); err != nil {
			t.Fatalf("RestoreBinding(%q) from Goja fixture failed: %v", snap.Name, err)
		}
		restoredCount++
	}
	if restoredCount != 4 {
		t.Fatalf("restoredCount = %d, want 4", restoredCount)
	}
	wantUnarchived := map[string]string{
		"closureFn":  "function",
		"pendingJob": "promise",
		"tagSym":     "symbol",
		"hostTool":   "host_handle",
	}
	if !reflect.DeepEqual(unarchived, wantUnarchived) {
		t.Fatalf("unarchived markers = %+v, want %+v", unarchived, wantUnarchived)
	}

	// Verify restored values, const/let mutability, UTF-8/U+FFFD fidelity, and zero prototype pollution.
	res := mustEval(t, r, `
		counter = counter + 8;
		let constRejected = false;
		try { config = {}; } catch (e) { constRejected = e instanceof TypeError; }
		({
			env: config.env,
			limit: config.limit,
			tag1: config.tags[1],
			counter,
			constRejected,
			replacementChar,
			protoOwn: Object.prototype.hasOwnProperty.call(protoPayload, "__proto__"),
			polluted: ({}).polluted === true
		})
	`, nil)
	m := res.Value.(map[string]any)
	if m["env"] != "prod" || m["limit"] != int64(100) || m["tag1"] != "中文😀" ||
		m["counter"] != int64(50) || m["constRejected"] != true ||
		m["replacementChar"] != "ok-\ufffd" || m["protoOwn"] != true || m["polluted"] != false {
		t.Fatalf("Goja fixture restore mismatch: %+v", m)
	}

	// Re-inspecting from MoeJS must emit the same backward-compatible wire schema.
	resnaps, err := r.InspectBindings(SnapshotOptions{})
	if err != nil {
		t.Fatalf("re-InspectBindings: %v", err)
	}
	byName := make(map[string]BindingSnapshot, len(resnaps))
	for _, s := range resnaps {
		byName[s.Name] = s
	}
	if s := byName["counter"]; !s.Restorable || s.IsConst || string(s.ValueJSON) != "50" {
		t.Fatalf("re-snapshotted counter = %+v", s)
	}
	if s := byName["replacementChar"]; !s.Restorable || !s.IsConst || string(s.ValueJSON) != "\"ok-\ufffd\"" {
		t.Fatalf("re-snapshotted replacementChar = %+v", s)
	}
}

func BenchmarkSnapshotText(b *testing.B) {
	for _, tc := range []struct{ name, expr string }{
		{"ASCII", `"abcdef".repeat(40000)`},
		{"Unicode", `"样本🌳".repeat(30000)`},
		{"Over", `"样本🌳".repeat(350000)`},
		{"Rows", `Array.from({length:512},(_,i)=>({i,note:"可信🌳",ok:true}))`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			r, err := NewRuntime(RuntimeOptions{})
			if err != nil {
				b.Fatal(err)
			}
			defer r.Close()
			if _, err = r.Eval(b.Context(), "const example = "+tc.expr+"; 1", nil); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				items, err := r.InspectBindings(SnapshotOptions{})
				if err != nil || len(items) != 1 || items[0].Restorable != (tc.name != "Over") {
					b.Fatal("snapshot", err)
				}
			}
		})
	}
}
