package engine

import (
	"reflect"
	"strings"
	"testing"

	"github.com/dop251/goja"
)

func TestSampledInheritedErrorNameMask(t *testing.T) {
	for _, order := range []string{"a,b,proto", "proto,a,b"} {
		calls := 0
		r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, Redact: func(s string) string {
			if s == "private" {
				calls++
				if calls == 1 {
					return "masked"
				}
			}
			return s
		}})
		if err != nil {
			t.Fatal(err)
		}
		got := mustEval(t, r, `const proto={name:"private"}, a=Error(), b=Error();
			Object.setPrototypeOf(a,proto); Object.setPrototypeOf(b,proto);
			[undefined,`+order+`]`, nil)
		r.Close()
		text, _ := got.Value.(string)
		if calls != 1 || strings.Contains(text, "private") || strings.Count(text, "masked") != 3 {
			t.Errorf("order=%s calls=%d preview=%q", order, calls, text)
		}
	}
}

func TestSampledRepeatedErrorEdge(t *testing.T) {
	const size = 240
	calls := 0
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 768,
		Redact: func(s string) string { return s },
		RedactPreviewEdge: func(s string, tail bool) (string, bool) {
			calls++
			return s[:size], true
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `const e=Error("x".repeat(20000)); new Map([[e,e]])`, nil)
	prefix := "Error: " + strings.Repeat("x", size)
	if !got.Truncated || got.Value != "Map(1) { "+prefix+" => "+prefix+" }" || calls != 2 {
		t.Fatalf("edge calls=%d preview=%v", calls, got.Value)
	}
}

func TestSampledLazyErrorMessage(t *testing.T) {
	for _, mode := range []string{"plain", "opaque", "edge"} {
		opts := RuntimeOptions{SamplePreviews: true, MaxResultBytes: 128}
		if mode != "plain" {
			opts.Redact = func(s string) string { return s }
		}
		if mode == "edge" {
			opts.RedactPreviewEdge = func(s string, tail bool) (string, bool) { return s, false }
		}
		r, err := NewRuntime(opts)
		if err != nil {
			t.Fatal(err)
		}
		got := mustEval(t, r, `const e=Error(), chunk="x".repeat(100000);
			e.message=chunk+chunk; [e]`, nil)
		// Goja's lazy concatenation returns itself from ToString until
		// flattened. Check the actual message in history without converting it.
		lazy := make(chan bool, 1)
		if !r.loop.RunOnLoop(func(vm *goja.Runtime) {
			msg := vm.Get("_1").(*goja.Object).Get("0").(*goja.Object).Get("message")
			lazy <- reflect.TypeOf(msg).Kind() == reflect.Pointer && msg.ToString() == msg
		}) {
			t.Fatal("loop closed")
		}
		stillLazy := <-lazy
		r.Close()
		if !stillLazy || !got.Truncated {
			t.Errorf("%s lazy=%v truncated=%v", mode, stillLazy, got.Truncated)
		}
	}
}
