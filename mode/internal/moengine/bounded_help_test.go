package moengine

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestHelpPreservesNextStepsWithinBudget(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	exports := make(map[string]any)
	for i := range maxHelpItems + 5 {
		name := fmt.Sprintf("demo%03d", i)
		if err := reg.RegisterNative(name, nil); err != nil {
			t.Fatal(err)
		}
		exports[name] = true
	}
	if err := reg.RegisterNative("wide", exports); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNativeWithDescription("verbose", strings.Repeat("文", maxHelpBytes), exports); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg, UnavailableCapabilities: []UnavailableCapability{
		{Name: "disabled", Reason: strings.Repeat("界", maxHelpBytes)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, tc := range []struct{ code, hint string }{
		{`help()`, "more modules"},
		{`help()`, "require.resolve(name)"},
		{`help("wide")`, "help.search"},
		{`help("verbose")`, "help.search"},
		{`help("disabled")`, "[help truncated]"},
		{`help(require("wide"))`, "dir(value)"},
		{`help({a:{b:{c:{d:1}}}})`, "dir(value)"},
		{`help("文".repeat(30000))`, "preview"},
		{`help(Symbol("字".repeat(30000)))`, "[help truncated]"},
		{`help(Array(500).fill(1))`, "slice"},
		{`help(Array(50).fill(Array(10).fill("文".repeat(1000))))`, "dir(value)"},
		{`help(new Proxy({}, {ownKeys(){throw Error("trap")}}))`, "help(name)"},
		{`dir({["字".repeat(30000)]:1, good:2}).join("")`, "good... (1 more)"},
		{`dir(Array(500).fill(1)).join("")`, "help(value)"},
		{`JSON.stringify(dir({["\n".repeat(7000)]: 1, short: 2}))`, "short"},
		{`JSON.stringify(dir({["\n".repeat(9000)]: 1, short: 2}))`, "1 more"},
	} {
		got := mustEval(t, r, tc.code, nil).Value.(string)
		if len(got) > maxHelpBytes || !utf8.ValidString(got) || strings.ContainsRune(got, '\uFFFD') || !strings.Contains(got, tc.hint) {
			t.Errorf("%s returned %d bytes, expected %q: %.180s", tc.code, len(got), tc.hint, got)
		}
	}
	if got := mustEval(t, r, `
		const id = require.resolve("wide");
		require.available().includes("wide") && help(id).includes('help("wide")') &&
		!require.list().includes("verbose") && require.resolve("disabled") === null
	`, nil); got.Value != true {
		t.Fatal("bounded overview changed actual module visibility")
	}
}

func TestInspectLongKeysAndOpaqueValuesWithoutSideEffects(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `
		let reads=0;
		const opaque = new Proxy({}, {get(){reads++},ownKeys(){reads++},getOwnPropertyDescriptor(){reads++}});
		const wide = {["字".repeat(30000)]:1, ["\ud800"]:2, ["\ufffd"]:3, get getter(){reads++}, opaque};
		const keys = dir(wide);
		const preview = help(wide);
		keys.filter(k=>k==="\ufffd").length===1 && keys.includes("getter") && keys.at(-1).includes("2 more") &&
		preview.includes("[Getter]") && preview.includes("[Proxy]") && preview.includes("1 more keys") &&
		preview.includes(": 2") && preview.includes(": 3") &&
		!preview.includes("字") && !reads
	`, nil)
	if got.Value != true {
		t.Fatal("inspecting keys invoked a trap, split a key or looked up a different property")
	}
}

func TestHelpInspectsLargeTypedArrayWithoutUnboundedKeys(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `({
		large: help(new Uint8Array(1024 * 1024)),
		small: help(new Int32Array([10, 20, 30])),
		empty: help(new Uint8Array(0)),
	})`, nil).Value.(map[string]any)
	large, _ := got["large"].(string)
	if len(large) > maxHelpBytes || !strings.Contains(large, "Uint8Array") || !strings.Contains(large, "more items") {
		t.Fatalf("large TypedArray help = %q (len=%d)", large, len(large))
	}
	small, _ := got["small"].(string)
	if !strings.Contains(small, "Int32Array") || !strings.Contains(small, "10, 20, 30") {
		t.Fatalf("small TypedArray help = %q", small)
	}
	empty, _ := got["empty"].(string)
	if !strings.Contains(empty, "Uint8Array []") {
		t.Fatalf("empty TypedArray help = %q", empty)
	}
}
