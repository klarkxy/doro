package moengine

import (
	"encoding/json"
	"strings"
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

func TestSampledNestedKeyKeepsSnapshot(t *testing.T) {
	for _, tc := range []struct{ name, expr, want, live string }{
		{"object", `({id:"before", get next(){this.id="after"; return large()}})`, `"id":"before"`, "row.id"},
		{"array", `Object.defineProperty(["before",0],"1",{get(){this[0]="after"; return large()}})`, `"before"`, "row[0]"},
		{"nested", `({data:[{id:"before"}], get next(){this.data[0].id="after"; return large()}})`, `"id":"before"`, "row.data[0].id"},
		{"deleted key", `({get id(){return "before"}, get next(){delete this.id; this.live="after"; return large()}})`, `"id":"before"`, "row.live"},
		{"deep stop", `({id:"before", groups:[{get next(){row.id="after"; return large()}}]})`, `"id":"before"`, "row.id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const limit = 192
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: limit})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got := mustEval(t, r, `let reads=0, skipped=0;
				function large(){reads++; return {get ["&".repeat(40)](){skipped++;return 0}}}
				const row=`+tc.expr+`; row`, nil)
			state := mustEval(t, r, `[reads,skipped,`+tc.live+`].join(",")`, nil)
			raw, _ := got.Value.(string)
			wire, _ := json.Marshal(raw)
			if !got.Truncated || !json.Valid([]byte(raw)) || len(wire) > limit || !strings.Contains(raw, tc.want) ||
				strings.Contains(raw, "after") || state.Value != "1,0,after" {
				t.Fatalf("preview=%q live=%v", raw, state.Value)
			}
		})
	}
}

func TestSampledMixedArrayAfterReservation(t *testing.T) {
	const limit = 64
	for _, tc := range []struct{ member, want string }{
		{"undefined", "undefined"},
		{"1n", "1n"},
		{"/ok/i", "/ok/i"},
		{"[undefined]", "[ undefined ]"},
		{"{a:1n}", "{ a: 1n }"},
	} {
		t.Run(tc.member, func(t *testing.T) {
			calls := 0
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: limit, Redact: func(s string) string {
				if s == strings.Repeat("x", 56) {
					calls++
					if calls == 1 {
						return "*"
					}
				}
				return s
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got := mustEval(t, r, `["x".repeat(56),`+tc.member+`,2,3,"end"]`, nil)
			if calls != 1 || !got.Preview || got.Truncated || got.Coverage.Kind != "" ||
				got.Value != `[ "*", `+tc.want+`, 2, 3, "end" ]` {
				t.Fatalf("masks=%d result=%+v", calls, got)
			}
		})
	}
}

func TestSampledReservationStillSkipsGetters(t *testing.T) {
	for _, tail := range []string{"2,3", "2,undefined"} {
		calls := 0
		r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 64, Redact: func(s string) string {
			if s == strings.Repeat("x", 56) {
				calls++
			}
			return s
		}})
		if err != nil {
			t.Fatal(err)
		}
		got := mustEval(t, r, `let reads=0; const rows=["x".repeat(56),0,`+tail+`,"end"];
			Object.defineProperty(rows,"1",{get(){reads++;return 7}}); rows`, nil)
		reads := mustEval(t, r, "reads", nil).Value
		r.Close()
		if calls != 1 || reads != int64(0) || !got.Truncated || got.Coverage.Total != 5 {
			t.Fatalf("tail=%s calls=%d reads=%v result=%+v", tail, calls, reads, got)
		}
	}
}

func TestSampledReservationKeepsJSONCoverage(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 64, Redact: func(s string) string {
		if s == strings.Repeat("x", 56) {
			return "*"
		}
		return s
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `["x".repeat(56),1,2,3,"end"]`, nil)
	if !got.Truncated || got.Coverage.Total != 5 || got.Value != `["*",{"omitted":3},"end"]` {
		t.Fatalf("oversized JSON lost structured coverage: %+v", got)
	}
}
