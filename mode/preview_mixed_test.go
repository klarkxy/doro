package mode_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode"
)

// Check actual positions and the twice-encoded wire cost independently of
// the sampler. The same JS object is visible at both ends.
func TestOutputBudgetMixedEdges(t *testing.T) {
	const limit = 2306
	for _, first := range []string{"undefined", "large"} {
		t.Run(first, func(t *testing.T) {
			keyCalls, valueCalls := 0, 0
			s, err := mode.New(mode.Options{
				MaxResultBytes: limit, SamplePreviews: true,
				Redact: func(text string) string {
					switch text {
					case "hiddenKey":
						keyCalls++
						if keyCalls == 1 {
							return "maskedKey"
						}
					case "hiddenValue":
						valueCalls++
						if valueCalls == 1 {
							return "maskedValue"
						}
					}
					return text
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			// Either a non-JSON value or a large string stops conversion.
			got, err := s.Submit(t.Context(), mode.Request{Code: `
				let reads = 0;
				const large = "left" + "\n😀<>&\"".repeat(1200) + "right";
				const rows = [{hiddenKey:"hiddenValue"}, ` + first + `, false, null, 0, 1n, large];
				Object.defineProperty(rows, "74", {get(){return ++reads}});
				rows[75] = Symbol("symbol");
				rows[76] = NaN;
				rows[77] = large;
				rows[78] = rows[0];
				rows[79] = {id:79, path:"/last", get body(){return ++reads}};
				rows`})
			if err != nil {
				t.Fatal(err)
			}
			raw, ok := got.Value.(string)
			wire, err := json.Marshal(got.Value)
			c := got.Coverage
			var items []any
			if !ok || err != nil || !utf8.ValidString(raw) || len(wire) > limit ||
				!got.Truncated || !got.Preview || got.ResultRef != "_1" ||
				c.Kind != "array" || c.Total != 80 || c.Head != 6 || c.Tail != 6 ||
				json.Unmarshal([]byte(raw), &items) != nil || len(items) != 13 {
				t.Fatalf("bytes=%d coverage=%+v", len(wire), c)
			}
			masked := map[string]any{"maskedKey": "maskedValue"}
			if keyCalls != 1 || valueCalls != 1 || strings.Contains(raw, "hidden") ||
				!reflect.DeepEqual(items[0], masked) || !reflect.DeepEqual(items[11], masked) {
				t.Fatalf("expected a single mask for aliased fields, got %d/%d", keyCalls, valueCalls)
			}
			text, ok := items[10].(string)
			if !ok || !strings.HasPrefix(text, "left") || !strings.HasSuffix(text, "right") ||
				(first == "large" && items[1] != text) || (first == "undefined" && items[1] != "…") {
				t.Fatal("lost a string edge or misplaced a non-JSON member")
			}
			want := []any{false, nil, float64(0), "…", map[string]any{"omitted": float64(68)}, "…", "…", "…"}
			last := map[string]any{"id": float64(79), "path": "/last", "body": "…"}
			if !reflect.DeepEqual(items[2:10], want) || !reflect.DeepEqual(items[12], last) {
				t.Fatal("mixed members moved or changed type")
			}
			live, err := s.Submit(t.Context(), mode.Request{Code: `[reads, _1[74], _1[79].body, _1[0]===_1[78], _1[77]===large].join("|")`})
			if err != nil || live.Value != "0|1|2|true|true" {
				t.Fatalf("unexpected side effects or lost live reference: %v", err)
			}
		})
	}
}

func TestOutputBudgetMixedGetterSideEffects(t *testing.T) {
	s, err := mode.New(mode.Options{MaxResultBytes: 2048, SamplePreviews: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// undefined stops JSON conversion before any of these properties.
	// The fallback formatter must not run JS in order to label a value.
	got, err := s.Submit(t.Context(), mode.Request{Code: `
		const calls = [];
		function trap(obj, key, label) {
			return Object.defineProperty(obj, key, {get(){calls.push(label); return 1}});
		}
		const odd = Object.create(trap({}, "constructor", "constructor"));
		[undefined, trap(function f(){}, "name", "name"), odd,
		 trap(new Map(), "size", "map"), trap(new Set(), "size", "set"),
		 trap(Error(), "message", "error"), trap(/x/, "source", "regexp"),
		 trap(new Date(NaN), "toString", "date"),
		 "x".repeat(5000), {id:"last"}]`})
	if err != nil || !got.Truncated || got.Coverage.Total != 10 || got.Coverage.Tail == 0 {
		t.Fatalf("missing structured sample: %+v, %v", got.Coverage, err)
	}
	live, err := s.Submit(t.Context(), mode.Request{Code: `calls.join("|")`})
	if err != nil || live.Value != "" {
		t.Fatalf("fallback ran getters: %v, %v", live.Value, err)
	}
}

func TestOutputBudgetMixedCollectionSize(t *testing.T) {
	s, err := mode.New(mode.Options{MaxResultBytes: 2048, SamplePreviews: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Own and inherited size accessors are mutable. An ordinary small
	// collection should retain its content and intrinsic entry count.
	got, err := s.Submit(t.Context(), mode.Request{Code: `
		let reads = 0;
		const m = new Map([["k", 7]]), values = new Set([1,2]);
		for (const obj of [m, Set.prototype]) {
			Object.defineProperty(obj, "size", {get(){reads++; return 0}});
		}
		[m, values]`})
	if err != nil || !got.Preview || got.Truncated || got.Value != `[ Map(1) { "k" => 7 }, Set(2) { 1, 2 } ]` {
		t.Fatal("small collection preview lost its entries or size")
	}
	large, err := s.Submit(t.Context(), mode.Request{Code: `
		for (let i=0; i<250; i++) values.add(i);
		[values, "last"]`})
	if err != nil || !large.Truncated || large.Value != `["…","last"]` {
		t.Fatal("a partial collection count escaped into the sample")
	}
	if check, err := s.Submit(t.Context(), mode.Request{Code: `reads`}); err != nil || check.Value != int64(0) {
		t.Fatal("nested collection preview ran a size getter")
	}
}
