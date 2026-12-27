package moengine

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
)

func BenchmarkResultPreview(b *testing.B) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	realm := vm.Realm()
	r := &Runtime{objectProto: realm.ObjectPrototype, maxResultBytes: DefaultMaxResultBytes,
		redact: func(s string) string { return strings.ReplaceAll(s, "test-secret-content", "***") }}
	large := strings.Repeat("数据😀\n", 350000)
	local := moejsengine.StringValue(moejsengine.FromUTF16(utf16.Encode([]rune(large))))
	obj := realm.NewObject()
	if err := setProp(realm, obj, "data", local); err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		value moejs.Value
	}{
		{"UTF16", local},
		{"NearLimit", moejsengine.StringValue(moejsengine.FromUTF16(utf16.Encode([]rune(strings.Repeat("中", 59000)))))},
		{"Nested", objVal(obj)},
		{"Imported", moejs.String(large)},
		{"Small", moejs.String("a small imported string")},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				got := r.buildResult(vm, tc.value)
				if !got.HasResult || got.Truncated != (tc.name != "Small") {
					b.Fatal("unexpected result")
				}
			}
		})
	}
}

func BenchmarkShortResultStrings(b *testing.B) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	realm := vm.Realm()
	r := &Runtime{objectProto: realm.ObjectPrototype}
	for _, tc := range []struct {
		name string
		make func(string) moejs.Value
	}{
		{"Imported", func(s string) moejs.Value { return moejs.String(s) }},
		{"Inspected", func(s string) moejs.Value {
			v := moejs.String(s)
			_ = v.AsString().Len()
			return v
		}},
		{"UTF16", func(s string) moejs.Value {
			return moejsengine.StringValue(moejsengine.FromUTF16(utf16.Encode([]rune(s))))
		}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			items := make([]moejs.Value, 512)
			for i := range items {
				items[i] = tc.make(fmt.Sprintf("文件目录/第%04d行.json", i))
			}
			values := objVal(realm.NewArrayFromSlice(items))
			b.ReportAllocs()
			for b.Loop() {
				got := r.buildResult(vm, values)
				if got.Preview || !got.HasResult || len(got.Value.([]any)) != len(items) {
					b.Fatal("unexpected result")
				}
			}
		})
	}
}

func TestPreviewStringLongSurrogatesAndConcatenation(t *testing.T) {
	chars := []uint16{0xd83d, 0xde00, '中', 0xd800, 'x', 0xdc00}
	for range 8 {
		chars = append(chars, chars...)
	}
	js := moejsengine.FromUTF16(chars)
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	realm := vm.Realm()
	concat, err := realm.Concat(js, js)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []*moejsengine.String{js, concat, moejs.String(strings.Repeat("a", 2048)).AsString()} {
		want := value.GoString()
		for _, limit := range []int{0, 1, 3, 4, 9, 19, 120, 511, 2048, math.MaxInt} {
			got := previewString(value, limit)
			if trimToUTF8Bytes(got, limit) != trimToUTF8Bytes(want, limit) || (len(want) > limit) != (len(got) > limit) || !utf8.ValidString(got) {
				t.Fatalf("limit=%d got len=%d, want len=%d", limit, len(got), len(want))
			}
		}
	}
	r := &Runtime{objectProto: realm.ObjectPrototype, maxResultBytes: math.MaxInt}
	if got := r.buildResult(vm, moejs.Undefined()); got.Truncated || got.Value != "undefined" {
		t.Fatalf("large limit: %+v", got)
	}
	obj := mustRunScript(t, vm, `({x:undefined, text:"🌳"})`)
	if got := r.buildResult(vm, obj); !got.Preview || got.Truncated || !strings.Contains(got.Value.(string), "🌳") {
		t.Fatalf("overflow with large limit: %+v", got)
	}
}

func TestStringPreviewBoundaries(t *testing.T) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	realm := vm.Realm()
	const secret = "fixture-秘密-😀-value"
	masked := func(s string) string { return strings.ReplaceAll(s, secret, "***") }
	for _, maxBytes := range []int{1, 13, 15, 16, 43, 98, 255, 8192} {
		for _, prefix := range []string{"", "单😀", strings.Repeat("a", max(0, maxBytes-13))} {
			input := prefix + secret + strings.Repeat("中🛠\n", 6000)
			js := moejsengine.StringValue(moejsengine.FromUTF16(utf16.Encode([]rune(input))))
			r := &Runtime{objectProto: realm.ObjectPrototype, maxResultBytes: maxBytes, redact: masked}
			for _, nested := range []bool{false, true} {
				wrap := func(v moejs.Value) moejs.Value {
					if !nested {
						return v
					}
					obj := realm.NewObject()
					if err := setProp(realm, obj, "data", v); err != nil {
						t.Fatal(err)
					}
					return objVal(obj)
				}
				got := r.buildResult(vm, wrap(js))
				baseline := r.buildResult(vm, wrap(moejs.String(input)))
				value, ok := got.Value.(string)
				if !ok || !got.Preview || !got.Truncated || len(value) > maxBytes || !utf8.ValidString(value) ||
					value != baseline.Value || strings.Contains(value, "fixture-") {
					t.Fatalf("budget=%d nested=%v prefix size=%d unexpected preview %q", maxBytes, nested, len(prefix), value)
				}
				if !nested && value != forceTruncateUTF8(masked(input), maxBytes) {
					t.Fatalf("top-level prefix changed at %d", maxBytes)
				}
			}
		}
	}
	for _, codes := range [][]uint16{{0xd800}, {0xdc00}, {'a', 0xd800, '中', 0xdc00}} {
		jsStr := moejsengine.FromUTF16(codes)
		v := moejsengine.StringValue(jsStr)
		goStr := jsStr.GoString()
		for limit := 1; limit <= len(goStr)+3; limit++ {
			r := &Runtime{objectProto: realm.ObjectPrototype, maxResultBytes: limit}
			want := r.buildResult(vm, moejs.String(goStr))
			got := r.buildResult(vm, v)
			if got.Value != want.Value || got.Truncated != want.Truncated || got.Preview != want.Preview {
				t.Fatalf("surrogate %s @%d: %+v want %+v", fmt.Sprint(codes), limit, got, want)
			}
		}
	}
}
