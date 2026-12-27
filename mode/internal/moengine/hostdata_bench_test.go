package moengine

import (
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moejs"
)

// Exercise the Go/JS boundary separately from filesystem I/O and JS parsing.
// A script may inspect only one field even when the host returned a large list.
func BenchmarkHostData(b *testing.B) {
	list := make([]any, 512)
	for i := range list {
		name := fmt.Sprintf("entry-%04d.txt", i)
		list[i] = map[string]any{"path": "reports/" + name, "name": name, "isDir": false, "size": int64(i + 1234)}
	}
	numbers := make([]any, 8192)
	for i := range numbers {
		numbers[i] = i
	}
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"Stat", list[0]},
		{"List", list},
		{"Numbers", numbers},
	} {
		b.Run(tc.name, func(b *testing.B) {
			const label = "fixture return"
			limits := InputLimits{}.normalize()
			b.Run("Prepare", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := prepareGoValue(tc.value, limits, false, label); err != nil {
						b.Fatal(err)
					}
				}
			})
			node, err := prepareGoValue(tc.value, limits, false, label)
			if err != nil {
				b.Fatal(err)
			}
			vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
			r := &Runtime{
				objectProto: vm.Realm().ObjectPrototype,
				redact:      func(s string) string { return strings.ReplaceAll(s, "private", "***") },
			}
			b.Run("Materialize", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					r.materializeValue(vm, node, nil, false, nil)
				}
			})
			js := r.materializeValue(vm, node, nil, false, nil)
			b.Run("Result", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if result := r.buildResult(vm, js); result.Preview || !result.HasResult {
						b.Fatal("unexpected preview or missing result")
					}
				}
			})
		})
	}
}
