package engine

import (
	"encoding/json"
	"testing"
)

// With one byte missing, charging only the current container lets a getter
// consume space needed by a sibling. At the exact limit JSON still wins.
func TestSampledGetterBudget(t *testing.T) {
	for _, tc := range []struct{ name, code, exact string }{
		{"array in array", `[a,0,0]`, `[[0,0,0],0,0]`},
		{"object in array", `[o,0,0]`, `[{"k":0},0,0]`},
		{"array in object", `({a,rest:0})`, `{"a":[0,0,0],"rest":0}`},
		{"deep object", `({a:[{o},0],rest:0})`, `{"a":[{"o":{"k":0}},0],"rest":0}`},
		{"escaped key", `({get k(){return read()},["<&>\n\"\\\u2028"]:0})`, `{"\u003c\u0026\u003e\n\"\\\u2028":0,"k":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: len(tc.exact) - 1})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got := mustEval(t, r, `let reads=0; function read(){reads++;return 0}
				const a=Object.defineProperty([0,0,0],"0",{get:read});
				const o={get k(){return read()}};
				const item=`+tc.code+`; item`, nil)
			if reads := mustEval(t, r, "reads", nil).Value; !got.Truncated || reads != int64(0) {
				t.Fatalf("impossible fit read %v getters, preview=%+v", reads, got)
			}
			r.maxResultBytes++
			exact := mustEval(t, r, "item", nil)
			b, err := json.Marshal(exact.Value)
			if reads := mustEval(t, r, "reads", nil).Value; err != nil || exact.Preview || string(b) != tc.exact || reads != int64(1) {
				t.Fatalf("exact fit read %v getters, encoded=%s, err=%v", reads, b, err)
			}
		})
	}
}

func TestSampledEscapedKeyCanShrink(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 12, Redact: func(s string) string {
		if s == "&&&&" {
			return "k"
		}
		return s
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `({"&&&&":0})`, nil)
	b, err := json.Marshal(got.Value)
	if err != nil || got.Preview || string(b) != `{"k":0}` {
		t.Fatalf("renamed result=%+v err=%v", got, err)
	}
}

func TestSampledArrayEndpointBudgets(t *testing.T) {
	for _, tc := range []struct {
		name, code, want string
		limit            int
	}{
		// The inner array gets a slot but cannot fit three ellipses.
		{"nested snapshot", `[["<<","<<","<<"],0,0,9]`, `["…",{"omitted":2},9]`, 40},
		{"long head", `[123456,"x".repeat(64),0,9]`, `[123456,{"omitted":2},9]`, 28},
		{"long tail", `[9,"x".repeat(64),0,123456]`, `[9,{"omitted":2},123456]`, 28},
		{"borrow", `[123456789012,"x".repeat(64),0,9]`, `[123456789012,{"omitted":2},9]`, 34},
		{"escaped snapshot", `[9,"<<<<",0,123456]`, `[9,{"omitted":2},123456]`, 28},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: tc.limit})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got := mustEval(t, r, tc.code, nil)
			wire, _ := json.Marshal(got.Value)
			if len(wire) > tc.limit || got.Value != tc.want || got.Coverage.Head != 1 || got.Coverage.Tail != 1 || got.Coverage.Total != 4 || !got.Truncated {
				t.Fatalf("limit=%d want=%s got=%+v", tc.limit, tc.want, got)
			}
		})
	}
}
