package moengine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestResult_JSONAndPreviewConversions(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{
		MaxResultBytes: 256,
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	defer r.Close()

	// Losslessly JSON-serializable values must have Preview == false and Truncated == false.
	jsonCases := []struct {
		code string
		want string
	}{
		{`null`, `null`},
		{`false`, `false`},
		{`0`, `0`},
		{`""`, `""`},
		{`3.25`, `3.25`},
		{`({ a: 1, b: [true, null, "ok"], c: {} })`, `{"a":1,"b":[true,null,"ok"],"c":{}}`},
		{`(() => { const o = Object.create(null); o.k = "v"; return o; })()`, `{"k":"v"}`},
	}
	for _, tc := range jsonCases {
		res := mustEval(t, r, tc.code, nil)
		if !res.HasResult || res.Preview || res.Truncated {
			t.Fatalf("code %q expected clean JSON result, got %+v", tc.code, res)
		}
		raw, err := json.Marshal(res.Value)
		if err != nil {
			t.Fatalf("json.Marshal(%q) failed: %v", tc.code, err)
		}
		if string(raw) != tc.want {
			t.Fatalf("code %q json = %s, want %s", tc.code, string(raw), tc.want)
		}
	}

	// Non-JSON-serializable values must produce deterministic bounded previews with Preview == true.
	previewCases := []struct {
		name     string
		code     string
		contains string
	}{
		{"undefined", `undefined`, "undefined"},
		{"bigint", `9007199254740993n`, "9007199254740993n"},
		{"named_function", `function greet() { return 1 }; greet`, "[Function: greet]"},
		{"anon_function", `(() => 1)`, "[Function"},
		{"symbol", `Symbol("tok")`, "Symbol(tok)"},
		{"nan", `NaN`, "NaN"},
		{"pos_inf", `Infinity`, "Infinity"},
		{"neg_inf", `-Infinity`, "-Infinity"},
		{"circular_obj", `const c = { name: "loop" }; c.self = c; c`, "[Circular]"},
		{"circular_arr", `const a = [1]; a.push(a); a`, "[Circular]"},
		{"map", `new Map([["a", 1], ["b", 2]])`, `Map(2) { "a" => 1, "b" => 2 }`},
		{"set", `new Set([1, "two"])`, `Set(2) { 1, "two" }`},
		{"date", `new Date("2026-12-22T00:00:00.000Z")`, "2026-12-22T00:00:00.000Z"},
		{"regexp", `/abc/gi`, "/abc/gi"},
		{"error_obj", `new Error("oops")`, "Error: oops"},
		{"typed_array", `new Uint8Array([1, 2, 3])`, "Uint8Array { 0: 1, 1: 2, 2: 3 }"},
		{"bigint_typed_array", `new BigInt64Array([1n, -2n])`, "BigInt64Array { 0: 1n, 1: -2n }"},
		{"custom_class", `class Box { constructor() { this.v = 7; } }; new Box()`, "Box { v: 7 }"},
		{"nested_undefined_array", `[1, undefined, 3]`, "undefined"},
		{"nested_bigint_object", `({ id: 123n })`, "123n"},
		{"throwing_getter", `({ get bad() { throw new Error("boom-get"); } })`, "boom-get"},
	}
	for _, tc := range previewCases {
		t.Run(tc.name, func(t *testing.T) {
			res := mustEval(t, r, tc.code, nil)
			if !res.HasResult || !res.Preview {
				t.Fatalf("case %s expected HasResult=true Preview=true, got %+v", tc.name, res)
			}
			str, ok := res.Value.(string)
			if !ok {
				t.Fatalf("case %s expected preview string, got %T (%#v)", tc.name, res.Value, res.Value)
			}
			if !strings.Contains(str, tc.contains) {
				t.Fatalf("case %s preview %q does not contain %q", tc.name, str, tc.contains)
			}
			if len(str) > 256 || !utf8.ValidString(str) {
				t.Fatalf("case %s preview invalid or exceeds limit: len=%d valid=%v", tc.name, len(str), utf8.ValidString(str))
			}
			if _, err := json.Marshal(res.Value); err != nil {
				t.Fatalf("case %s preview failed json.Marshal: %v", tc.name, err)
			}
		})
	}

	// Oversized JSON string (including multi-byte UTF-8 runes) truncates cleanly within MaxResultBytes.
	resBigStr := mustEval(t, r, `"你好".repeat(200)`, nil)
	if !resBigStr.HasResult || !resBigStr.Preview || !resBigStr.Truncated {
		t.Fatalf("oversized string expected Preview=true Truncated=true, got %+v", resBigStr)
	}
	bigPreview := fmt.Sprint(resBigStr.Value)
	if len(bigPreview) > 256 || !utf8.ValidString(bigPreview) || !strings.HasSuffix(bigPreview, truncatedResultSuffix) {
		t.Fatalf("oversized string preview invalid: len=%d valid=%v val=%q", len(bigPreview), utf8.ValidString(bigPreview), bigPreview)
	}

	// Oversized JSON array truncates cleanly without allocating gigabytes.
	resBigArr := mustEval(t, r, `Array.from({ length: 500 }, (_, i) => i)`, nil)
	if !resBigArr.HasResult || !resBigArr.Preview || !resBigArr.Truncated {
		t.Fatalf("oversized array expected Preview=true Truncated=true, got %+v", resBigArr)
	}
	if s := fmt.Sprint(resBigArr.Value); len(s) > 256 || !utf8.ValidString(s) {
		t.Fatalf("oversized array preview exceeds limit: len=%d", len(s))
	}

	// Oversized TypedArray truncates cleanly and stays O(1) bounded.
	resBigTA := mustEval(t, r, `new Uint8Array(100000)`, nil)
	if !resBigTA.HasResult || !resBigTA.Preview || !resBigTA.Truncated {
		t.Fatalf("oversized TypedArray expected Preview=true Truncated=true, got %+v", resBigTA)
	}
	if s := fmt.Sprint(resBigTA.Value); len(s) > 256 || !utf8.ValidString(s) || !strings.Contains(s, "Uint8Array") {
		t.Fatalf("oversized TypedArray preview invalid: len=%d val=%q", len(s), s)
	}

	// Oversized Map and Set abort iteration early and truncate cleanly within MaxResultBytes.
	resBigMap := mustEval(t, r, `const m = new Map(); for (let i = 0; i < 5000; i++) m.set("k" + i, i); m`, nil)
	if !resBigMap.HasResult || !resBigMap.Preview || !resBigMap.Truncated {
		t.Fatalf("oversized Map expected Preview=true Truncated=true, got %+v", resBigMap)
	}
	if s := fmt.Sprint(resBigMap.Value); len(s) > 256 || !utf8.ValidString(s) {
		t.Fatalf("oversized Map preview invalid: len=%d", len(s))
	}
	resBigSet := mustEval(t, r, `const s = new Set(); for (let i = 0; i < 5000; i++) s.add(i); s`, nil)
	if !resBigSet.HasResult || !resBigSet.Preview || !resBigSet.Truncated {
		t.Fatalf("oversized Set expected Preview=true Truncated=true, got %+v", resBigSet)
	}
	if s := fmt.Sprint(resBigSet.Value); len(s) > 256 || !utf8.ValidString(s) {
		t.Fatalf("oversized Set preview invalid: len=%d", len(s))
	}

	// Distinct lone-surrogate keys must never silently collide into one JSON key
	// or read a hidden non-enumerable "\ufffd" property even with SamplePreviews=false.
	resLone := mustEval(t, r, `(() => {
		const o = { ["\ud800"]: 1, ["\udc00"]: 2 };
		Object.defineProperty(o, "\ufffd", { value: "hidden-secret", enumerable: false });
		return o;
	})()`, nil)
	if !resLone.HasResult || !resLone.Preview || strings.Contains(fmt.Sprint(resLone.Value), "hidden-secret") {
		t.Fatalf("lone surrogate key collision or hidden read: %+v", resLone)
	}

	// Control-character property names must respect exact JSON escape width in dir() (jsStringLiteral).
	resDir := mustEval(t, r, `JSON.stringify(dir({["\u0001".repeat(3000)]: 1})).length`, nil)
	if n, ok := resDir.Value.(int64); !ok || n > maxHelpBytes {
		t.Fatalf("dir() with control-char key exceeded maxHelpBytes: %v", resDir.Value)
	}

	// Window remains completely healthy after all non-JSON and oversized conversions.
	okRes := mustEval(t, r, `21 + 21`, nil)
	if !okRes.HasResult || okRes.Preview || okRes.Truncated || okRes.Value != int64(42) {
		t.Fatalf("runtime unhealthy after preview conversions: %+v", okRes)
	}
}
