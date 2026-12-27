package moengine

import (
	"strings"
	"testing"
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
		// Rope concatenation (chunk + chunk) is sliced via Substring without
		// flattening the entire 200k-unit rope, while preview stays bounded.
		got := mustEval(t, r, `const e=Error(), chunk="x".repeat(100000);
			e.message=chunk+chunk; [e]`, nil)
		msgLen := mustEval(t, r, `_1[0].message.length`, nil).Value
		r.Close()
		if !got.Truncated || msgLen != int64(200000) || len(got.Value.(string)) > 128 {
			t.Errorf("%s msgLen=%v truncated=%v preview=%q", mode, msgLen, got.Truncated, got.Value)
		}
	}
}
