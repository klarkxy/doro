package moengine

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPreviewSkipsGetterWhenKeyExceedsBudget(t *testing.T) {
	for _, sample := range []bool{false, true} {
		r, err := NewRuntime(RuntimeOptions{SamplePreviews: sample, MaxResultBytes: 64})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		got := mustEval(t, r, `let reads=0; const key="k".repeat(256);
			({get [key]() { return ++reads }})`, nil)
		if !got.Preview || !got.Truncated || got.ResultRef != "_1" {
			t.Fatalf("sample=%v: %+v", sample, got)
		}
		if v := mustEval(t, r, `[reads, _1[key], reads].join("|")`, nil); v.Value != "0|1|1" {
			t.Fatalf("sample=%v: only the explicit read should run the getter: %+v", sample, v)
		}
	}
}

func TestPreviewUsesFirstEncodedSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, code string
	}{
		{"object", `({get item(){return read()}})`},
		{"array", `Object.defineProperty([], "0", {get: read})`},
		{"proxy", `new Proxy({item:0}, {get(target,key){return key==="item" ? read() : target[key]}})`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const budget = 48
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: budget})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got := mustEval(t, r, `let calls=0; function read(){
				if (++calls>1) throw Error("second read");
				return "FIRST"+"&".repeat(14)
			}; `+tc.code, nil)
			p, ok := got.Value.(string)
			data, err := json.Marshal(p)
			if !ok || err != nil || !got.Preview || !got.Truncated || len(data) > budget ||
				!strings.Contains(p, "FIRST") || !strings.Contains(p, `\u0026`) {
				t.Fatalf("expected the escaped first snapshot, got %+v (%v)", got, err)
			}
			if count := mustEval(t, r, "calls", nil).Value; count != int64(1) {
				t.Fatalf("getter calls = %v, want 1", count)
			}
		})
	}
}

func TestPreviewFloatOverflowKeepsFirstRead(t *testing.T) {
	const budget = 32
	for _, tc := range []struct {
		name, code, key string
	}{
		{"object", `({get a(){return read()}, b:1e20})`, "a"},
		{"array", `Object.defineProperty([0, 1e20, "tail"], "0", {get:read})`, "0"},
		{"proxy", `new Proxy({a:0, b:1e20}, {get(t,k){return k==="a" ? read() : t[k]}})`, "a"},
		// The float fits but the following field exceeds the exact size.
		{"later", `({get a(){return read()}, b:1e-6, c:true})`, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: budget})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got := mustEval(t, r, `let calls=0; function read(){
				return ++calls === 1 ? "FIRST" : "AGAIN"
			}; `+tc.code, nil)
			p, ok := got.Value.(string)
			raw, err := json.Marshal(p)
			if !ok || err != nil || len(raw) > budget || !got.Preview || !got.Truncated ||
				!strings.Contains(p, "FIRST") || strings.Contains(p, "AGAIN") || got.ResultRef != "_1" {
				t.Errorf("expected first snapshot within budget: %+v (%v)", got, err)
			}
			check := mustEval(t, r, `[calls, _1[inputs.key], calls].join("|")`, map[string]any{"key": tc.key})
			if check.Value != "1|AGAIN|2" {
				t.Fatalf("only explicit readback may call the getter again: %+v", check)
			}
		})
	}
}

func TestSampledSnapshotOriginalKeys(t *testing.T) {
	for _, rename := range []bool{false, true} {
		r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 192, Redact: func(s string) string {
			if rename && s == "A" {
				return "id"
			}
			return s
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		got := mustEval(t, r, `let reads=0; ({first:1,A:100,a:7,id:42,path:"/real",z:5,get body(){reads++;return "<".repeat(64)},last:9})`, nil)
		var payload struct {
			Sample  map[string]any
			Omitted int
		}
		raw, _ := got.Value.(string)
		id := "id"
		if rename {
			id = "id [2]"
		}
		if json.Unmarshal([]byte(raw), &payload) != nil || payload.Omitted != 4 ||
			payload.Sample["first"] != float64(1) || payload.Sample["last"] != float64(9) ||
			payload.Sample["path"] != "/real" || payload.Sample[id] != float64(42) ||
			mustEval(t, r, "reads", nil).Value != int64(1) {
			t.Fatalf("rename=%v got=%+v", rename, got)
		}
	}
}
