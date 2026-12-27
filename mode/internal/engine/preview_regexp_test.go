package engine

import (
	"strconv"
	"strings"
	"testing"

	"github.com/dop251/goja"
)

func TestPreviewRegExpEscapedSecrets(t *testing.T) {
	for _, sample := range []bool{true, false} {
		for _, sep := range []string{"/", "\n", "\r", "\u2028", "\u2029"} {
			secret := "private" + sep + "token"
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: sample, Redact: func(s string) string {
				return strings.ReplaceAll(s, secret, "***")
			}})
			if err != nil {
				t.Fatal(err)
			}
			got := mustEval(t, r, `const re = new RegExp("prefix" + `+strconv.Quote(secret)+` + "end", "g"); [undefined, re, re, /ok/i]`, nil)
			top := mustEval(t, r, "re", nil)
			r.Close()
			for _, result := range []ExecResult{got, top} {
				s, ok := result.Value.(string)
				if !ok || strings.Contains(s, "private") || strings.Contains(s, "token") {
					t.Errorf("sample=%v separator=%q unsafe preview %q", sample, sep, s)
				}
			}
			if !strings.Contains(got.Value.(string), "/ok/i") {
				t.Errorf("lost unrelated pattern: %v", got.Value)
			}
		}
	}
}

func TestSampledRegExpExtractOnce(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 512,
		Redact: func(s string) string { return s }})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	parts := r.regexpParts
	calls := 0
	r.regexpParts = func(this goja.Value, args ...goja.Value) (goja.Value, error) {
		calls++
		return parts(this, args...)
	}
	got := mustEval(t, r, `const re = new RegExp("/".repeat(12000)); [undefined, ...Array(16).fill(re)]`, nil)
	if calls != 1 || !got.Truncated {
		t.Fatalf("source extractions=%d truncated=%v", calls, got.Truncated)
	}
}
