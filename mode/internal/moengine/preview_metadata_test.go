package moengine

import (
	"strings"
	"testing"
)

func TestSampledImitationCollections(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `let reads=0;
		function fake(proto,target={id:7}) {
			Object.setPrototypeOf(target,proto);
			for(const key of [Symbol.toStringTag,"size"]) {
				Object.defineProperty(target,key,{get(){reads++; return 0}});
			}
			return target
		}
		const a=fake(Map.prototype), b=fake(Set.prototype), c=fake(Set.prototype,[1]);
		[undefined,a,b,c]`, nil)
	s, _ := got.Value.(string)
	if reads := mustEval(t, r, "reads", nil).Value; reads != int64(0) || strings.Count(s, "[Object]") != 3 || got.Truncated {
		t.Fatalf("reads=%v preview=%q", reads, s)
	}
	for _, expr := range []string{"a", "b", "c"} {
		got = mustEval(t, r, expr, nil)
		if reads := mustEval(t, r, "reads", nil).Value; reads != int64(0) {
			t.Fatalf("%s read %v getters: %+v", expr, reads, got)
		}
	}
}

func TestSampledMixedDescriptorHooks(t *testing.T) {
	for _, key := range []string{"value", "writable", "get", "set", "enumerable", "configurable"} {
		t.Run(key, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, MaxResultBytes: 256})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			// Keep automatic "_" registration out of the sampling probe.
			got := mustEval(t, r, `_ = null; let writes=0;
				const rows=[undefined,{id:7,missing:undefined},"x".repeat(1000),42];
				Object.defineProperty(Object.prototype,"`+key+`",{configurable:true,set(){writes++;rows.length=0}});
				rows`, nil)
			state := mustEval(t, r, `delete Object.prototype.`+key+`; [writes,rows.length,rows[1]?.id].join(",")`, nil)
			if state.Value != "0,4,7" || !got.Truncated || got.Coverage.Total != 4 {
				t.Fatalf("live=%v result=%+v", state.Value, got)
			}
		})
	}
}

func TestSampledIntrinsicCollectionSize(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `let reads=0;
		const m=new Map([["k",1]]), s=new Set([2]);
		for(const proto of [Map.prototype,Set.prototype]){
			for(const key of ["size","entries","forEach",Symbol.toStringTag]){
				Object.defineProperty(proto,key,{get(){reads++; return 0}});
			}
		}
		m`, nil)
	if got.Value != `Map(1) { "k" => 1 }` || got.Truncated {
		t.Fatal(got)
	}
	if got = mustEval(t, r, "s", nil); got.Value != "Set(1) { 2 }" || got.Truncated {
		t.Fatal(got)
	}
	if got = mustEval(t, r, "[m,s]", nil); got.Value != `[ Map(1) { "k" => 1 }, Set(1) { 2 } ]` || got.Truncated {
		t.Fatal(got)
	}
	if reads := mustEval(t, r, "reads", nil).Value; reads != int64(0) {
		t.Fatalf("read %v getters", reads)
	}
}

func TestSampledSmallMixedDetails(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `class Box { constructor(){this.v=7} }
		[undefined, new TypeError("oops"),/a\//gim,new Box()]`, nil)
	if !got.Preview || got.Truncated || got.Value != `[ undefined, TypeError: oops, /a\//gim, Box { v: 7 } ]` {
		t.Fatalf("small mixed preview=%+v", got)
	}
}

func TestSampledDetailsSkipUserHooks(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `let reads=0;
		function trap(o,k){Object.defineProperty(o,k,{get(){reads++;return "unexpected"}})}
		const re=/abc/gimsuy, e=new Error("hidden");
		for(const key of ["source","flags","global","ignoreCase","multiline","dotAll","unicode","sticky","toString",Symbol.toPrimitive]) {
			trap(re,key); trap(RegExp.prototype,key)
		}
		for(const key of ["message","name","toString",Symbol.toPrimitive]) trap(e,key);
		class X {}
		trap(X,"name");
		const inherited=Object.create(new Proxy({},{get(){reads++},getOwnPropertyDescriptor(){reads++}}));
		const invalid=new Date(NaN);
		trap(invalid,"toString");
		[undefined,e,re,new X(),inherited,invalid]`, nil)
	s, _ := got.Value.(string)
	if got.Truncated || !strings.Contains(s, "/abc/gimsuy") || strings.Contains(s, "unexpected") {
		t.Fatalf("unsafe metadata: %+v", got)
	}
	for _, expr := range []string{"e", "re", "invalid", "new X()"} {
		mustEval(t, r, expr, nil)
	}
	if reads := mustEval(t, r, "reads", nil).Value; reads != int64(0) {
		t.Fatalf("read %v getters", reads)
	}
}

func TestSampledDetailsRedactBeforeFormatting(t *testing.T) {
	calls := 0
	r, err := NewRuntime(RuntimeOptions{SamplePreviews: true, Redact: func(s string) string {
		if s == "secret" {
			calls++
			return "***"
		}
		return s
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got := mustEval(t, r, `class secret {}; const e=Error("secret"), re=/secret/i;
		[undefined,e,re,new secret(),e,re]`, nil)
	raw, _ := got.Value.(string)
	if got.Truncated || strings.Contains(raw, "secret") || strings.Count(raw, "***") != 5 || calls != 3 {
		t.Fatalf("masks=%d preview=%q", calls, raw)
	}
}

func TestEmptyAccessorWithDescriptorNames(t *testing.T) {
	for _, key := range []string{"get", "set", "value", "writable", "enumerable", "configurable"} {
		t.Run(key, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got := mustEval(t, r, `const record=Object.defineProperty({},"empty",{enumerable:true,get:undefined,set:undefined});
				record.data=undefined; Object.prototype["`+key+`"]=17; [undefined, record]`, nil)
			raw, _ := got.Value.(string)
			if !strings.Contains(raw, "empty: [Getter]") || !strings.Contains(raw, "data: undefined") {
				t.Errorf("preview=%q", raw)
			}
			bindings, err := r.InspectBindings(SnapshotOptions{})
			if err != nil || len(bindings) != 1 || bindings[0].UnarchivedReason != "accessor_property" {
				t.Fatalf("bindings=%+v err=%v", bindings, err)
			}
		})
	}
}

func TestSampledImitationCollectionsSkipStackHooks(t *testing.T) {
	for _, expr := range []string{"Object.create(Map.prototype)", "Object.create(Set.prototype)", "Object.setPrototypeOf([undefined], Set.prototype)"} {
		r, err := NewRuntime(RuntimeOptions{SamplePreviews: true})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		got := mustEval(t, r, `let reads=0;
			const fake = `+expr+`, orig=Promise.prototype.then;
			Promise.prototype.then = function(done) {
				Promise.prototype.then = orig;
				Object.defineProperty(done, "name", {get(){reads++; fake.changed=true; return "hook"}});
				done(fake);
			}; 1`, nil)
		state := mustEval(t, r, `[reads, !!fake.changed].join(",")`, nil)
		if state.Value != "0,false" || got.Value != "[Object]" {
			t.Errorf("%s live=%v preview=%v", expr, state.Value, got.Value)
		}
	}
}

func TestPreviewBootstrapSmallStack(t *testing.T) {
	for _, sample := range []bool{false, true} {
		r, err := NewRuntime(RuntimeOptions{SamplePreviews: sample, MaxCallStackSize: 2})
		if err != nil {
			t.Errorf("sample=%v: %v", sample, err)
			continue
		}
		r.Close()
	}
}
