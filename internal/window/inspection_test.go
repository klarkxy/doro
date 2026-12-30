package window

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/mode"
)

func TestInspectNeverEvaluates(t *testing.T) {
	w, err := New(Config{ModeOptions: mode.Options{Redact: func(s string) string { return strings.ReplaceAll(s, "test-secret", "***") }}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: `
        let invoked = 0;
        const ordinary = {age: 20, ids:[1,2]};
        const hidden = {"key":"test-secret"};
        const getter = {get value(){ invoked++; return 1; }};
        const proxy = new Proxy({}, {ownKeys(){ invoked++; return []; }});
        const cycle={}; cycle.self=cycle;
        42
    `}, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := w.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if w.Record().Len() != 1 {
		t.Fatal("inspection added a turn")
	}
	if len(snap.Variables) < 6 {
		t.Fatalf("%+v", snap.Variables)
	}
	byName := map[string]Variable{}
	for _, v := range snap.Variables {
		byName[v.Name] = v
	}
	for _, n := range []string{"getter", "proxy", "cycle", "hidden"} {
		v, ok := byName[n]
		if !ok || v.Unavailable == "" || v.Value != nil {
			t.Errorf("unsafe binding %s: %#v", n, v)
		}
	}
	if byName["ordinary"].Value == nil {
		t.Fatalf("ordinary: %#v", byName["ordinary"])
	}
	res, err := w.Session().Submit(t.Context(), mode.Request{Code: "[invoked,_].join(' / ')"})
	if err != nil || res.Value != "0 / 42" {
		t.Fatalf("inspection side effects: %+v %v", res, err)
	}
}

func TestInspectBusyAndReload(t *testing.T) {
	w, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	old, err := w.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: "session.reset()"}, func(ev console.WindowEvent) error {
		if _, err := w.Inspect(t.Context()); !errors.Is(err, mode.ErrBusy) {
			t.Errorf("inside submit: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := w.Inspect(t.Context())
	if err != nil || current.VM == old.VM {
		t.Fatalf("reset: %+v %v", current, err)
	}
}
func TestInspectionRedactsAllDisplayForms(t *testing.T) {
	redact := strings.NewReplacer("12345678", "<hidden>", "console.log", "<hidden>", "builtin::console.info", "<hidden>", "user.status", "<hidden>", "function:session:reset", "<hidden>", "0.00000012", "<hidden>")
	w, err := New(Config{ModeOptions: mode.Options{Redact: redact.Replace}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: `const pin=12345678; const nested={a:[12345678]}; const tiny=[1.2e-7]; const large=new Array(12345678); 0`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	info, err := w.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Variables) != 4 {
		t.Fatalf("got %d variables", len(info.Variables))
	}
	for _, v := range info.Variables {
		if v.Value != nil || v.Unavailable == "" || strings.Contains(v.Type, "12345678") {
			t.Errorf("unmasked %s", v.Name)
		}
	}
	for obj, items := range info.Members {
		for _, item := range items {
			if (obj == "console" && (item.Name == "log" || item.Name == "info")) || (obj == "user" && item.Name == "status") || (obj == "session" && item.Name == "reset") {
				t.Errorf("hidden member %s.%s", obj, item.Name)
			}
		}
	}
}

func TestInspectionTracksOnlyCurrentSlotsAndHistory(t *testing.T) {
	w, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	run := func(code string) Inspection {
		t.Helper()
		_, err := w.Submit(t.Context(), console.SubmitRequest{Code: code}, nil)
		if err != nil {
			t.Fatal(err)
		}
		info, err := w.Inspect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	before := run(`let reads=0; let sample={oldField:1}; let removed=9; 42`)
	if len(before.Results) != 1 || before.Results[0].Name != "_1" || !before.AutoUnderscore {
		t.Fatalf("initial refs %#v", before.Results)
	}
	after := run(`delete globalThis.removed; Object.defineProperty(globalThis,"sample",{get(){reads++; return {}}}); delete globalThis._1; _="mine"; 777`)
	if len(after.Results) != 1 || after.Results[0].Name != "_2" || after.AutoUnderscore {
		t.Fatalf("after delete %#v", after.Results)
	}
	if len(after.Variables) != 1 || after.Variables[0].Name != "reads" {
		t.Fatalf("stale slots %#v", after.Variables)
	}
	last := run(`Object.defineProperty(globalThis,"_2",{get(){reads++;return 1}}); reads`)
	if len(last.Results) != 1 || last.Results[0].Name != "_3" || last.Results[0].Description != "0" {
		t.Fatalf("unsafe refs %#v", last.Results)
	}
	fresh := run("session.reset()")
	if last.Current(w) || len(fresh.Results) != 0 || fresh.AutoUnderscore {
		t.Fatal("old references survived reset")
	}
	// Host identities may repeat even when the physical VM was replaced.
	last.VM = fresh.VM
	if last.Current(w) {
		t.Fatal("same logical identity accepted old VM")
	}
}
func TestLiveSamplesAreDetachedAndNotArchives(t *testing.T) {
	w, err := New(Config{ModeOptions: mode.Options{Redact: strings.NewReplacer("hide-me", "***").Replace}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: `
		let calls=0;
		const loop={ok:42}; loop.self=loop;
		const boom=new TypeError("input failed");
		const bytes=new Uint8ClampedArray([10,20,30]);
		const view=new DataView(bytes.buffer,1);
		const secret=new Uint8ClampedArray([104,105,100,101,45,109,101]);
		const masked=new Error("hide-me");
		const guarded=new Error("unavailable");
		Object.defineProperty(guarded,"message",{get(){calls++;return 5}});
		1`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	info, err := w.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	samples := map[string]any{}
	for _, v := range info.Variables {
		if v.Sample != nil && (v.Value != nil || v.Unavailable == "") {
			t.Errorf("sample of %s is restorable", v.Name)
		}
		samples[v.Name] = v.Sample
	}
	for k, want := range map[string]string{"loop": "[Circular]", "boom": "input failed", "bytes": "10 20 30", "view": "20 30"} {
		if !strings.Contains(fmt.Sprint(samples[k]), want) {
			t.Errorf("unexpected %s sample %v", k, samples[k])
		}
	}
	if samples["masked"] != nil || samples["secret"] != nil {
		t.Fatal("protected preview exposed")
	}
	archive, err := w.Session().InspectBindings(mode.SnapshotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range archive {
		if v.Name != "calls" && (v.Restorable || len(v.ValueJSON) > 0) {
			t.Errorf("display sample entered archive: %s", v.Name)
		}
	}
	res, err := w.Session().Submit(t.Context(), mode.Request{Code: "String(calls)"})
	if err != nil || res.Value != "0" {
		t.Fatal("preview executed a getter")
	}
}
func TestInspectionHonorsHolesRedactionAndOverwrite(t *testing.T) {
	redactor := strings.NewReplacer("badge\\x1b", "***", "profile.privateToken", "***")
	w, err := New(Config{ModeOptions: mode.Options{Redact: redactor.Replace}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, code := range []string{`let reads=0;const sparse=[,null];const escaped={v:"badge\u001b"}; const profile={privateToken:42};42`, `globalThis._1=99;Object.defineProperty(globalThis,"_2",{value:"mine"});12`} {
		if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: code}, nil); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := w.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Results) != 0 || !snap.AutoUnderscore {
		t.Errorf("stale or unbound results: %v", snap.Results)
	}
	turn, ok := w.Record().Get(2)
	if !ok || turn.ValueAvailable {
		t.Fatal("failed numbered binding was recorded as available")
	}
	for _, v := range snap.Variables {
		if (v.Name == "escaped" || v.Name == "profile") && (v.Value != nil || v.Sample != nil) {
			t.Fatal("escaped secret disclosed")
		}
		if v.Name == "sparse" && fmt.Sprint(v.Sample) != "[[Empty] <nil>]" {
			t.Fatalf("hole: %#v", v)
		}
	}
}

func TestInspectionWithdrawnModuleAndStableSignature(t *testing.T) {
	reg := &revocableWindowRegistry{StaticRegistry: mode.NewStaticRegistry(nil)}
	register := func(desc string) {
		t.Helper()
		read := mode.NewHostFunc(mode.HostFuncOptions{Name: "fs.read", Description: desc, Sync: true}, func(context.Context, []any) (any, error) { return "ok", nil })
		if err := reg.RegisterNativeWithDescription("fs", "read", map[string]any{"read": read}); err != nil {
			t.Fatal(err)
		}
	}
	register("fs.read(path)")
	w, err := New(Config{ModeOptions: mode.Options{Modules: reg}, OnSessionReady: func(ctx context.Context, s *mode.Session) error {
		return s.Bootstrap(ctx, `globalThis.fs = require("fs")`)
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	register("fs.read(path, options)")
	snap, err := w.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if list := snap.Members["fs"]; len(list) != 1 || list[0].Description != "fs.read(path)" {
		t.Fatalf("current signature: %v", list)
	}
	reg.withdrawn = true
	snap, err = w.Inspect(t.Context())
	if err != nil || len(snap.Modules) != 0 || len(snap.Members["fs"]) != 0 {
		t.Fatal("withdrawn module remained in suggestions", snap.Modules, err)
	}
}

func TestInspectionKeyBudgetPreservesOtherBindings(t *testing.T) {
	w, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: `const item={}; for(let i=0;i<500;i++)Object.defineProperty(item,"x"+i,{value:i}); const rows=Array(4000).fill(item);const z=42;1`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := w.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Partial || len(snap.Variables) != 3 || snap.Variables[1].Unavailable != "inspection_budget" || snap.Variables[2].Value != float64(42) {
		t.Fatal("large binding prevented independent values from being inspected")
	}
}
func TestProtectedNumbersStayOutOfRecordsAndEvents(t *testing.T) {
	for _, sample := range []bool{false, true} {
		w, err := New(Config{ModeOptions: mode.Options{SamplePreviews: sample, Redact: strings.NewReplacer("0.00000012", "***").Replace}})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		for _, code := range []string{"const tiny=1.2e-7; tiny", "({tiny,nested:[tiny]})", "[tiny,()=>42]"} {
			seen := false
			_, err := w.Submit(t.Context(), console.SubmitRequest{Code: code}, func(ev console.WindowEvent) error {
				if v := ev.ToolResult; v != nil && v.HasResult {
					seen = true
					text := fmt.Sprint(v.Result)
					if strings.Contains(text, "1.2e") || strings.Contains(text, "0.00000012") {
						t.Errorf("unmasked event in %q (sample=%v)", code, sample)
					}
				}
				return nil
			})
			if err != nil || !seen {
				t.Fatalf("submit %q: %v", code, err)
			}
		}
		info, err := w.Inspect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, ref := range info.Results {
			if strings.Contains(ref.Description, "1.2e") {
				t.Error("unmasked reference")
			}
		}
		for _, turn := range w.Record().History(0) {
			if strings.Contains(fmt.Sprint(turn.Result, turn.FoldedResult), "1.2e") {
				t.Error("unmasked public record")
			}
		}
		res, err := w.Session().Submit(t.Context(), mode.Request{Code: "tiny===1.2e-7 && _1===tiny"})
		if err != nil || res.Value != true {
			t.Fatal("redaction mutated the live JS binding")
		}
	}
}
func TestDisplayLimitsDoNotBypassRedaction(t *testing.T) {
	w, err := New(Config{ModeOptions: mode.Options{MaxResultBytes: 18, SamplePreviews: true, Redact: strings.NewReplacer("0.000000123456789012345", "***", "1234", "***").Replace}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: "const rows=Array(1234).fill(0);1.23456789012345e-7"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := w.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Variables) != 1 || snap.Variables[0].Value != nil {
		t.Fatal("private container length visible")
	}
	turn, _ := w.Record().Get(1)
	if strings.Contains(turn.FoldedResult, "1.23456") {
		t.Fatal("protected number prefix leaked")
	}
}
func TestFirstLineSummaryUsesDisplayPolicy(t *testing.T) {
	w, err := New(Config{ModeOptions: mode.Options{Redact: func(s string) string {
		if s == "sensitive" {
			return "***"
		}
		return s
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: `"sensitive\nrest"`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := w.Inspect(t.Context())
	if err != nil || len(snap.Results) != 1 || snap.Results[0].Description != "" {
		t.Fatalf("summary: %v %v", snap.Results, err)
	}
}
func TestOverlappingNumbersAndBytePrefixes(t *testing.T) {
	const prefix = "0123456789abcdefghijklmnopqrstuv"
	mask := strings.NewReplacer("50000000000000000", "***", "1234567890123450", "***")
	w, err := New(Config{ModeOptions: mode.Options{Redact: func(s string) string {
		if s == prefix {
			return "***"
		}
		return mask.Replace(s)
	}}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: `const bytes=new Uint8ClampedArray(Array.from("0123456789abcdefghijklmnopqrstuv!",c=>c.charCodeAt(0)));1.23456789012345e+30`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := w.Inspect(t.Context())
	if err != nil || len(snap.Variables) != 1 || snap.Variables[0].Sample != nil {
		t.Fatal("sensitive byte prefix")
	}
	turn, _ := w.Record().Get(1)
	if turn.Result != "***" {
		t.Fatal("partially redacted numeric literal")
	}
}

func TestInspectGetterSideEffectsExhaustive(t *testing.T) {
	w, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: `
		let getterHits = 0;
		const ownGetter = { get danger() { getterHits++; return "owned"; } };
		const nestedGetter = { ok: 1, child: { get trap() { getterHits++; return "nested"; } } };
		const protoBase = {};
		Object.defineProperty(protoBase, "protoTrap", { get() { getterHits++; return "proto"; }, enumerable: true });
		const withProto = Object.create(protoBase);
		withProto.safe = 7;
		const arrGetter = [1];
		Object.defineProperty(arrGetter, 1, { get() { getterHits++; return 2; }, enumerable: true });
		const proxyTrap = new Proxy({ a: 1 }, {
			get() { getterHits++; return 1; },
			ownKeys() { getterHits++; return ["a"]; },
			getOwnPropertyDescriptor() { getterHits++; return { value: 1, enumerable: true, configurable: true }; },
		});
		Object.defineProperty(globalThis, "globalTrap", {
			get() { getterHits++; return "global"; },
			enumerable: true,
			configurable: true,
		});
		const safeSibling = { name: "ok", count: 42 };
		safeSibling
	`}, nil)
	if err != nil {
		t.Fatal(err)
	}

	turnsBefore := w.Record().Len()
	snap, err := w.Inspect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if w.Record().Len() != turnsBefore {
		t.Fatalf("Inspect mutated PublicRecord turn count: %d -> %d", turnsBefore, w.Record().Len())
	}

	byName := make(map[string]Variable, len(snap.Variables))
	for _, v := range snap.Variables {
		byName[v.Name] = v
	}
	// Getter-bearing and proxy bindings must never expose evaluated getter values.
	for _, unsafeName := range []string{"ownGetter", "nestedGetter", "arrGetter", "proxyTrap"} {
		v, ok := byName[unsafeName]
		if !ok {
			t.Fatalf("expected variable %q present in snapshot metadata", unsafeName)
		}
		if v.Value != nil {
			t.Fatalf("unsafe binding %q exposed live restorable value: %#v", unsafeName, v)
		}
	}
	if _, leaked := byName["globalTrap"]; leaked {
		t.Fatalf("accessor on globalThis should not be evaluated or exposed as plain binding: %#v", byName["globalTrap"])
	}
	if sib, ok := byName["safeSibling"]; !ok || sib.Value == nil {
		t.Fatalf("safe sibling binding should remain inspectable: %#v", sib)
	}

	// Verify zero getter/proxy traps fired in the live VM!
	check, err := w.Session().Submit(t.Context(), mode.Request{Code: "getterHits"})
	if err != nil {
		t.Fatal(err)
	}
	if check.Value != int64(0) && fmt.Sprint(check.Value) != "0" {
		t.Fatalf("Inspect triggered JS getter/proxy side effect: getterHits=%v", check.Value)
	}
}
