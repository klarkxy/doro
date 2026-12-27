package moengine

import (
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moejs"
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
	calls := 0
	if err := r.loop.RunSync(func(vm *moejs.Runtime) {
		orig := r.regexpParts
		r.regexpParts = makeHostFunc(vm.Realm(), "regexpPartsWrap", 1, func(rlm *moejs.Realm, this moejs.Value, args []moejs.Value) (moejs.Value, error) {
			calls++
			return callObj(rlm, orig, this, args...)
		})
	}); err != nil {
		t.Fatal(err)
	}
	// MoeJS follows ES2015+ EscapeRegExpPattern ("\/", 2 chars per slash), so 35,000
	// slashes produce a 70,000-unit escaped source exceeding DefaultMaxResultBytes (65,536).
	got := mustEval(t, r, `const re = new RegExp("/".repeat(35000)); [undefined, ...Array(16).fill(re)]`, nil)
	if calls != 1 || !got.Truncated {
		t.Fatalf("source extractions=%d truncated=%v", calls, got.Truncated)
	}
}
