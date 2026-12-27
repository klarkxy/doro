package moengine

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSampledPreviewFloatBoundary(t *testing.T) {
	for _, number := range []string{"1e-7", "-1e-8", "1.23e-6", "1234567.89", "1e20", "1.23e24"} {
		t.Run(number, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			// A preflight overestimate can also reject a later string in
			// the same array, before the final JSON size check.
			code := `[` + number + `,"tail"]`
			v := mustEval(t, r, code, nil)
			raw, err := json.Marshal(v.Value)
			if err != nil || v.Preview {
				t.Fatal(v, err)
			}
			for _, delta := range []int{-1, 0, 1} {
				r.maxResultBytes = len(raw) + delta
				got := mustEval(t, r, code, nil)
				if got.Truncated != (delta < 0) || got.Preview != got.Truncated {
					t.Errorf("value=%s budget=%d: %+v", raw, len(raw)+delta, got)
				}
			}
		})
	}
}

func TestStructuredPreviewBudget(t *testing.T) {
	const groups = `Array.from({length:500},(_,i)=>({
		id:"id-"+i, body:"\n😀<>&\"".repeat(800),path:"/file/"+i,
		hits:[{id:i,score:0.75}]
	}))`
	for _, limit := range []int{1, 2, 4, 16, 32, 64, 100, 256, 512, 2048, DefaultMaxResultBytes} {
		r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: limit})
		if err != nil {
			t.Fatal(err)
		}
		got := mustEval(t, r, groups, nil)
		r.Close()
		p, ok := got.Value.(string)
		raw, _ := json.Marshal(p)
		c := got.Coverage
		if !ok || !got.Truncated || !got.Preview || len(raw) > max(limit, 2) ||
			!utf8.ValidString(p) || c.Kind != "array" || c.Total != 500 {
			t.Fatalf("limit=%d size=%d coverage=%+v", limit, len(raw), c)
		}
		if limit < 4 {
			continue
		}
		var sample []any
		if err := json.Unmarshal([]byte(p), &sample); err != nil {
			t.Fatalf("limit=%d invalid JSON: %v", limit, err)
		}
		if limit < 256 {
			continue
		}
		if !strings.Contains(p, "id-0") || !strings.Contains(p, "id-499") || !strings.Contains(p, "/file/499") ||
			c.Head == 0 || c.Tail == 0 || int64(len(sample)) != c.Head+c.Tail+1 ||
			sample[c.Head].(map[string]any)["omitted"] != float64(c.Total-c.Head-c.Tail) {
			t.Fatalf("limit=%d sample=%s coverage=%+v", limit, p, c)
		}
	}
}

func TestStructuredPreviewWideDeepSparse(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	check := func(code string, contains ...string) {
		t.Helper()
		got := mustEval(t, r, code, nil)
		p, ok := got.Value.(string)
		b, _ := json.Marshal(p)
		if !ok || !got.Truncated || !json.Valid([]byte(p)) || len(b) > 512 {
			t.Fatalf("invalid preview: %+v", got)
		}
		for _, piece := range contains {
			if !strings.Contains(p, piece) {
				t.Errorf("missing %q in %s", piece, p)
			}
		}
	}
	check(`const wide={first:true}; for(let i=0;i<1000;i++){
		wide["group-"+i]=i; if(i===500){wide.id="abc";wide.path="/a.js"}
	};wide`, `"first":true`, `"id":"abc"`, `"path":"/a.js"`, `"group-999":999`, `"omitted":999`)
	check(`let deep=1; for(let i=0;i<80;i++)deep={v:deep}; deep`, "…")
	check(`const sparse=[]; sparse[4000000000]="last"; sparse`, "last", `"omitted":3999999999`)
	check(`const a=["x".repeat(800), {id:"ok"}]; a.push(a); a`, "ok", "…")
}

func TestStructuredPreviewDoesNotInvokeTailGetter(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 512})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `let calls=0; const a=["x".repeat(1000)];
		Object.defineProperty(a,"999",{get(){calls++; throw Error("unexpected")}}); a`, nil)
	if !got.Truncated || got.Coverage.Total != 1000 || got.Coverage.Tail == 0 || mustEval(t, r, "calls", nil).Value != int64(0) {
		t.Fatal(got)
	}
}

func TestStructuredPreviewMixedMembers(t *testing.T) {
	// A non-JSON member stops conversion before the formatter detects overflow.
	// Sampling must use the first masks and must not run the getter again.
	keyCalls, valueCalls := 0, 0
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 256, Redact: func(s string) string {
		switch s {
		case "privateKey":
			keyCalls++
			if keyCalls == 1 {
				return "keyMask"
			}
		case "privateValue":
			valueCalls++
			if valueCalls == 1 {
				return "valueMask"
			}
		}
		return s
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `let reads=0;
		({get id(){return ++reads}, privateKey:"privateValue", missing:undefined, tail:"x".repeat(1000)})`, nil)
	s, ok := got.Value.(string)
	reads := mustEval(t, r, "reads", nil).Value
	if !ok || !got.Truncated || !json.Valid([]byte(s)) || !strings.Contains(s, `"keyMask":"valueMask"`) ||
		strings.Contains(s, "private") || keyCalls != 1 || valueCalls != 1 || reads != int64(1) {
		t.Fatalf("key masks=%d value masks=%d getter reads=%v result=%+v", keyCalls, valueCalls, reads, got)
	}
}

func TestStructuredPreviewRedactionAndBoundaries(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 256, Redact: func(s string) string {
		return strings.NewReplacer("private-1", "***", "private-2", "***").Replace(s)
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `({"private-1":1,"private-2":2,["p".repeat(10000)]:3,body:"x".repeat(10000)+"private-1"})`, nil)
	s := got.Value.(string)
	if !got.Truncated || got.Coverage.Total != 4 || got.Coverage.Head != 2 || strings.Contains(s, "private") ||
		!strings.Contains(s, `"omitted":2`) || !strings.Contains(s, "***") {
		t.Fatal(got)
	}
	for _, code := range []string{`[]`, `({})`, `["x".repeat(252)]`, `({truncated:true,source:"script"})`} {
		if exact := mustEval(t, r, code, nil); exact.Truncated || exact.Preview || exact.Coverage.Kind != "" {
			t.Fatalf("false positive: %+v", exact)
		}
	}
}

// A compact JSON array needs at least two bytes per entry including its
// separator. An object needs the key, quotes, colon and at least one digit.
// Do not observe a getter when even that representation cannot fit.
func TestStructuredPreviewImpossibleFit(t *testing.T) {
	for _, tc := range []struct {
		name, code string
	}{
		{"array", `Object.defineProperty(Array(64).fill(0), "0", {get(){reads++; return 0}})`},
		{"object", `({get a(){reads++; return 0}, ["x".repeat(117)]:0})`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 128})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got := mustEval(t, r, `let reads = 0; const item=`+tc.code+`; item`, nil)
			if !got.Truncated || got.Coverage.Kind != tc.name || mustEval(t, r, "reads", nil).Value != int64(0) {
				t.Fatal("unnecessary getter read or missing coverage")
			}
			r.maxResultBytes++
			exact := mustEval(t, r, "item", nil)
			raw, err := json.Marshal(exact.Value)
			if err != nil || exact.Preview || len(raw) != 129 || mustEval(t, r, "reads", nil).Value != int64(1) {
				t.Fatalf("exact fit changed: bytes=%d preview=%t", len(raw), exact.Preview)
			}
		})
	}
}

func TestStructuredPreviewEscapedBudgets(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{
		SamplePreviews: true,
		Redact: func(s string) string {
			return strings.ReplaceAll(s, "sensitive", "<mask>\n\"\\")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mustEval(t, r, `const long = "sensitive" + "\x00<>&\u2028\u2029\n\"\\😀".repeat(500) + "sensitive";
		const mixed = [undefined, long, NaN, null, 1n, false, {id:7, path:long}, long];
		const wide = {sensitive:long, id:1, mixed, path:long, last:undefined};
		void 0`, nil)
	for _, expr := range []string{"mixed", "wide"} {
		for limit := 2; limit <= 520; limit++ {
			r.maxResultBytes = limit
			got := mustEval(t, r, expr, nil)
			s, ok := got.Value.(string)
			data, err := json.Marshal(got.Value)
			if !ok || err != nil || !got.Truncated || !got.Preview || !utf8.ValidString(s) ||
				len(data) > limit || strings.Contains(s, "sensitive") || (limit >= 4 && !json.Valid([]byte(s))) {
				t.Fatalf("expr=%s budget=%d encoded=%d coverage=%+v", expr, limit, len(data), got.Coverage)
			}
		}
	}
}

func TestSampledObjectIdentifierBudget(t *testing.T) {
	const want = `{"omitted":2,"sample":{"a":1,"id":"important","path":"/a","z":2}}`
	wire, _ := json.Marshal(want)
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: len(wire)})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `({a:1, body:"x".repeat(500),id:"important", path:"/a", x:0,z:2})`, nil)
	if got.Value != want || got.Coverage.Head != 4 || got.Coverage.Total != 6 {
		t.Fatalf("limit=%d want=%s got=%+v", len(wire), want, got)
	}
}
