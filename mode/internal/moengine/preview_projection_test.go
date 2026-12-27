package moengine

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSampledProjection(t *testing.T) {
	const secret = "765432109876"
	for _, tc := range []struct {
		name, code, kind string
		limit            int
		present          []string
	}{
		{"numeric", `[765432109876, "x".repeat(700), {id:765432109876}]`, "array", 256, []string{"***"}},
		{"escaped", `[{id:"front", text:"<".repeat(120)}, {id:"last"}]`, "array", 256, []string{"front", "last"}},
		{"expanded", `({id:"id", text:"expand", path:"/sample"})`, "object", 180, []string{"id", "/sample"}},
		{"compact", `[1,"a".repeat(200), "b", "c",9]`, "array", 28, []string{"[1,", "omitted", ",9]"}},
		{"key budget", `({id:"42", path:"/path", ["k".repeat(1200)]:1, body:"long".repeat(200)})`, "object", 110, []string{"42", "/path", "omitted"}},
		{"key identity", `(() => {
			const obj={id:"keep", ["\ud800"]:"A", body:"x".repeat(3000)};
			Object.defineProperty(obj,"\ufffd",{value:"hidden-contents"});
			return obj
		})()`, "object", 512, []string{"keep"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: tc.limit, Redact: func(s string) string {
				if s == "expand" {
					return strings.Repeat("y", 800)
				}
				return strings.ReplaceAll(s, secret, "***")
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got := mustEval(t, r, tc.code, nil)
			payload, ok := got.Value.(string)
			wire, err := json.Marshal(got.Value)
			if !ok || err != nil || len(wire) > tc.limit || !json.Valid([]byte(payload)) || got.Coverage.Kind != tc.kind || !got.Truncated || !got.Preview {
				t.Fatalf("preview = %q, coverage=%+v, bytes=%d", payload, got.Coverage, len(wire))
			}
			if strings.Contains(payload, secret) || strings.Contains(payload, "hidden-contents") {
				t.Error("unsafe field in sample")
			}
			for _, v := range tc.present {
				if !strings.Contains(payload, v) {
					t.Errorf("missing %q in %q", v, payload)
				}
			}
		})
	}
}

func TestSampledSnapshotStaysDetached(t *testing.T) {
	redactions := 0
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 200, Redact: func(s string) string {
		if s == "sensitive-field" {
			redactions++
			if redactions == 1 {
				return "masked"
			}
		}
		return s
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	res := mustEval(t, r, `let reads=0; const record={get id(){reads++;return "sensitive-field"}, body:"<".repeat(110)}; record`, nil)
	text, _ := res.Value.(string)
	if !json.Valid([]byte(text)) || redactions != 1 || !strings.Contains(text, "masked") || strings.Contains(text, "sensitive-field") || mustEval(t, r, "reads", nil).Value != int64(1) {
		t.Fatalf("snapshot was not reused: redactions=%d coverage=%+v sample=%q", redactions, res.Coverage, text)
	}
}

func TestSampledProjectionAvoidsDescriptorHooks(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 128})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `let writes=0; const rows=Array(200).fill(3);
		Object.defineProperty(Object.prototype,"value",{configurable:true,set(){writes++;rows.length=0}});
		rows`, nil)
	if v := mustEval(t, r, `delete Object.prototype.value; [writes,rows.length].join(",")`, nil).Value; v != "0,200" || got.Coverage.Total != 200 {
		t.Fatalf("descriptor side effect: %v coverage=%+v", v, got.Coverage)
	}
}

func TestSampledProjectionKeepsCompleteMaskOnce(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 128, Redact: func(s string) string {
		if strings.HasPrefix(s, "private") {
			return "public"
		}
		return s
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `["private"+"x".repeat(2000),"tail"]`, nil)
	if s, _ := got.Value.(string); strings.Count(s, "public") != 1 {
		t.Fatalf("mask appeared more than once: %q", s)
	}
}

func TestSampledNumberAliases(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		preview    bool
	}{
		{"object", `const row={id:765432109876}; [row,"<".repeat(80),row,row]`, true},
		{"array", `const row=[765432109876]; [row,"<".repeat(80),row,row]`, true},
		{"complete", `const row={id:765432109876}; [row,row]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 192, Redact: func(s string) string {
				if s == "765432109876" {
					calls++
					if calls == 1 {
						return "mask"
					}
				}
				return s
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got := mustEval(t, r, tc.code, nil)
			wire, err := json.Marshal(got.Value)
			if err != nil || got.Preview != tc.preview || len(wire) > 192 || calls != 1 || strings.Contains(string(wire), "765432109876") || strings.Count(string(wire), "mask") != 2 {
				t.Fatalf("calls=%d result=%+v err=%v", calls, got, err)
			}
		})
	}
}

func TestSampledNumberIdentity(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, Redact: func(s string) string {
		if s == "12" {
			return "mask"
		}
		return s
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `let reads=11; const row={get n(){return ++reads}}; [row,row]`, nil)
	wire, _ := json.Marshal(got.Value)
	if string(wire) != `[{"n":"mask"},{"n":13}]` {
		t.Fatalf("changed getter value: %s", wire)
	}
	topNum := mustEval(t, r, `12`, nil)
	if topNum.Preview || topNum.Value != "mask" {
		t.Fatalf("top-level number in full JSON with SamplePreviews not redacted: %+v", topNum)
	}
}

func TestSampledMixedCollectionNumbers(t *testing.T) {
	calls := map[string]int{}
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 192, Redact: func(s string) string {
		switch s {
		case "765432109876", "123456789012", "234567890123", "345678901234":
			calls[s]++
			if calls[s] == 1 {
				return "*"
			}
		}
		return s
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `const m=new Map([[123456789012,234567890123]]);
		const s=new Set([345678901234,7]); [765432109876,m,s,m,s]`, nil)
	raw, _ := got.Value.(string)
	if !got.Preview || got.Truncated || strings.Count(raw, `Map(1) { "*" => "*" }`) != 2 || strings.Count(raw, `Set(2) { "*", 7 }`) != 2 || len(calls) != 4 {
		t.Fatalf("calls=%v result=%+v", calls, got)
	}
	for literal, n := range calls {
		if n != 1 || strings.Contains(raw, literal) {
			t.Fatalf("calls=%v text=%q", calls, raw)
		}
	}
}

func TestSampledWideReplacementKey(t *testing.T) {
	for _, enumerable := range []string{"true", "false"} {
		r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		got := mustEval(t, r, `const o={}; for(let i=0;i<220;i++)Object.defineProperty(o,"k"+i,{value:i,enumerable:`+enumerable+`});
			o["\ufffd"]=7; o`, nil)
		m, _ := got.Value.(map[string]any)
		if got.Preview || m["\ufffd"] != int64(7) || (enumerable == "true" && len(m) != 221) {
			t.Fatalf("enumerable=%s preview=%v coverage=%+v fields=%d", enumerable, got.Preview, got.Coverage, len(m))
		}
	}
}

func TestSampledReplacementKeyCollision(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `let reads=0;
		({["\ud800"]:1, get ["\ufffd"](){reads++;return "hidden"},id:7})`, nil)
	raw, _ := got.Value.(string)
	if !got.Truncated || strings.Contains(raw, "hidden") || !strings.Contains(raw, `"id":7`) || mustEval(t, r, "reads", nil).Value != int64(0) {
		t.Fatal(got)
	}
}
