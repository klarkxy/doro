package moengine

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

// A shared field is visited with little room inside the first group, then
// with most of a top-level slot. Mask the same input once for both visits.
func TestSampledAliasedTextEdges(t *testing.T) {
	calls := 0
	r, err := NewRuntime(RuntimeOptions{
		SamplePreviews: true, MaxResultBytes: 1024,
		Redact: func(s string) string { return s },
		RedactPreviewEdge: func(s string, tail bool) (string, bool) {
			calls++
			const guard = previewRedactSlackBytes + 100
			if len(s) <= guard {
				return "", true
			}
			if tail {
				return s[guard:], true
			}
			return s[:len(s)-guard], true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `const shared = {body:"front" + "x".repeat(20000) + "tail"};
		[[[[shared,0],0],0],shared]`, nil)
	var sample []json.RawMessage
	var last struct{ Body string }
	raw, _ := got.Value.(string)
	if !got.Truncated || json.Unmarshal([]byte(raw), &sample) != nil || len(sample) != 2 ||
		json.Unmarshal(sample[1], &last) != nil || !strings.HasPrefix(last.Body, "front") ||
		!strings.HasSuffix(last.Body, "tail") || calls != 2 {
		t.Fatalf("edge calls=%d sample=%q", calls, raw)
	}
}

func TestSampledTextCacheBound(t *testing.T) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	obj := vm.Realm().NewObject()
	js := moejsengine.FromUTF16(utf16.Encode([]rune("首" + strings.Repeat("界", 60000) + "尾")))
	calls := 0
	p := resultSampler{rt: &Runtime{redact: func(s string) string {
		calls++
		return s
	}}}
	const fields = 32
	for i := range fields {
		field := previewField{obj, strconv.Itoa(i)}
		if got := p.text(field, js, 7); got != "…" {
			t.Fatalf("small slot = %q", got)
		}
		if got := p.text(field, js, 512); !strings.HasPrefix(got, "首") || !strings.HasSuffix(got, "尾") {
			t.Fatalf("larger slot lost edges: %q", got)
		}
	}
	retained := 0
	for _, m := range p.texts {
		retained += len(m.first)
		if !m.whole {
			retained += len(m.last)
		}
	}
	t.Logf("%d distinct fields retained %d bytes of masked text", fields, retained)
	if calls != fields || retained > fields*512 {
		t.Fatalf("%d fields retained %d bytes after %d masks", fields, retained, calls)
	}
}

func TestSampledNativeTextMasksStayPerField(t *testing.T) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	obj := vm.Realm().NewObject()
	calls := 0
	p := resultSampler{rt: &Runtime{redact: func(s string) string {
		calls++
		return s[len(s)-3:] + strconv.Itoa(calls)
	}}}
	native := func(tail string) *moejsengine.String {
		return moejsengine.FromUTF16(utf16.Encode([]rune(strings.Repeat("界", 1000) + tail)))
	}
	a, b := native("one"), native("two")
	for i, tc := range []struct {
		key  string
		js   *moejsengine.String
		want string
	}{
		{"a", a, "one1"}, {"b", a, "one2"}, {"c", b, "two3"}, {"a", a, "one1"},
	} {
		if got := p.text(previewField{obj, tc.key}, tc.js, 64); got != tc.want {
			t.Fatalf("visit %d = %q, want %q", i, got, tc.want)
		}
	}
}

func TestSampledMixedWholeAliasedText(t *testing.T) {
	calls := 0
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 2048, Redact: func(s string) string {
		if strings.HasPrefix(s, "whole-") {
			calls++
		}
		return s
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `const o={s:"whole-"+"a".repeat(700)}; [undefined,o,o]`, nil)
	raw, _ := got.Value.(string)
	if got.Truncated || strings.Count(raw, "whole-"+strings.Repeat("a", 700)) != 2 || calls != 1 {
		t.Fatalf("truncated=%v calls=%d length=%d", got.Truncated, calls, len(raw))
	}
}
