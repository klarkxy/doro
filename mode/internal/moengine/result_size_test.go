package moengine

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
)

func mustRunScript(t testing.TB, vm *moejs.Runtime, src string) moejs.Value {
	t.Helper()
	sc, err := moejs.CompileScript("<test>", src)
	if err != nil {
		t.Fatalf("CompileScript(%q): %v", src, err)
	}
	v, err := vm.RunScript(sc)
	if err != nil {
		t.Fatalf("RunScript(%q): %v", src, err)
	}
	return v
}

func TestResultExactEncodedLimit(t *testing.T) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	r := &Runtime{objectProto: vm.Realm().ObjectPrototype}
	texts := []string{"simple", "中文😀", "<>&", "a\"\\b", "\u2028\u2029", "\n\t\r\b\f", string(utf8.RuneError)}
	for i := 0; i < 32; i++ {
		texts = append(texts, string(rune(i)))
	}
	for _, text := range texts {
		key, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		// Use the same text both in a key and a value. Include numbers
		// whose encoding/json format can differ from strconv 'g'.
		for _, number := range []string{"123", "1e-5", "1e20", "1e-8", "-0.03251"} {
			src := fmt.Sprintf(`({data:[{[%s]:%s},true,false,null,%s]})`, key, key, number)
			js := mustRunScript(t, vm, src)
			r.maxResultBytes = 2048
			full := r.buildResult(vm, js)
			raw, err := json.Marshal(full.Value)
			if err != nil || full.Preview {
				t.Fatalf("%q: %v %+v", src, err, full)
			}
			// The existing preflight can be conservative for floats. A clean
			// result must always fit the actual JSON byte budget.
			for _, maxBytes := range []int{len(raw) - 1, len(raw), len(raw) + 1} {
				r.maxResultBytes = maxBytes
				got := r.buildResult(vm, js)
				if len(raw) > maxBytes {
					if !got.Preview || !got.Truncated || len(got.Value.(string)) > maxBytes || !utf8.ValidString(got.Value.(string)) {
						t.Fatalf("%s cap=%d %+v", raw, maxBytes, got)
					}
				} else if number == "123" && (got.Preview || !reflect.DeepEqual(got.Value, full.Value)) {
					t.Fatalf("exact cap %d: %s %+v", maxBytes, raw, got)
				}
			}
		}
	}
}

func TestResultRedactionPartialRename(t *testing.T) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	value := mustRunScript(t, vm, `({a:["s1"],"a [2]":2, nested:{s1:"s1",s2:"ok"},s1:3,s2:4,s3:5})`)
	r := &Runtime{objectProto: vm.Realm().ObjectPrototype}
	r.redact = func(s string) string {
		if strings.HasPrefix(s, "s") {
			return "a"
		}
		return s
	}
	got := r.buildResult(vm, value)
	raw, err := json.Marshal(got.Value)
	want := `{"a":["a"],"a [2]":2,"a [3]":3,"a [4]":4,"a [5]":5,"nested":{"a":"a","a [2]":"ok"}}`
	if err != nil || got.Preview || string(raw) != want {
		t.Fatalf("redacted result: %s, %v", raw, err)
	}
	r.redact = nil
	raw, _ = json.Marshal(r.buildResult(vm, value).Value)
	if !strings.Contains(string(raw), `"s1":3`) || !strings.Contains(string(raw), `["s1"]`) {
		t.Fatalf("live JS value mutated: %s", raw)
	}
}

func TestResultRedactionExpandsBeyondLimit(t *testing.T) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	for _, code := range []string{`["v"]`, `({v:1})`, `({foo:["v"]})`} {
		js := mustRunScript(t, vm, code)
		r := &Runtime{objectProto: vm.Realm().ObjectPrototype, maxResultBytes: 24,
			redact: func(s string) string {
				if s == "v" {
					return strings.Repeat("汉", 20)
				}
				return s
			}}
		got := r.buildResult(vm, js)
		if !got.Preview || !got.Truncated || len(got.Value.(string)) > 24 || !utf8.ValidString(got.Value.(string)) {
			t.Fatalf("code %s: %+v", code, got)
		}
	}
}

func TestNumberBudgetWidths(t *testing.T) {
	for _, v := range []int64{0, -1, 10, -1234, MaxSafeInteger, MinSafeInteger, -1 << 63, 1<<63 - 1} {
		if integerBytes(v) != len(strconv.FormatInt(v, 10)) {
			t.Fatal(v)
		}
	}
	for _, v := range []float64{0, 1, 1e-5, 1e20, 1e-306, 1.7976931348623157e308} {
		if floatBytes(v) != len(strconv.FormatFloat(v, 'g', -1, 64)) {
			t.Fatal(v)
		}
	}
}
