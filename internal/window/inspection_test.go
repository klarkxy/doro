package window

import (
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
