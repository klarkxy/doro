package window

import (
	"errors"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/mode"
	"strings"
	"testing"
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
	snap, err := w.Inspect()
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
	old, err := w.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: "session.reset()"}, func(ev console.WindowEvent) error {
		if _, err := w.Inspect(); !errors.Is(err, mode.ErrBusy) {
			t.Errorf("inside submit: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := w.Inspect()
	if err != nil || current.VM == old.VM {
		t.Fatalf("reset: %+v %v", current, err)
	}
}
