package mode_test

import (
	"context"
	"fmt"
	"github.com/klarkxy/doro/mode"
	"strings"
	"testing"
)

func TestSearchCapabilities(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	calls := 0
	var ops []mode.Operation
	for i := range 30 {
		ops = append(ops, mode.Operation{Source: "mcp", Name: fmt.Sprintf("op_%02d", i), Summary: "Chapter search", Keywords: []string{"小说", "查询章节"}})
	}
	ops[29].Name = "chapter"
	ops[29].Detail = "schema is only in help"
	for _, svc := range []string{"two", "one"} {
		if err := reg.RegisterModule(mode.NativeModule{Name: svc, Exports: map[string]any{"call": mode.NewSyncFunc("call", func(context.Context, []any) (any, error) { calls++; return "ok", nil })}, Discover: func() []mode.Operation { return ops }}); err != nil {
			t.Fatal(err)
		}
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	check := func(code string, expected any) {
		t.Helper()
		r, e := sess.Submit(context.Background(), mode.Request{Code: code})
		if e != nil || r.Value != expected {
			t.Fatalf("%s: %+v %v", code, r, e)
		}
	}
	check(`const first = help.search("ChApTer"); first.matches[0].id`, "mcp:one:chapter")
	check(`first.total === 60 && first.truncated && first.nextOffset===12 && !first.partial`, true)
	check(`JSON.stringify(first).includes("schema")`, false)
	check(`help(first.matches[0].id).includes("schema is only in help")`, true)
	check(`help.search("小说 CHAPTER").total`, int64(60))
	check(`help.search("查询章节",48).truncated`, false)
	check(`help.search("小说",999).matches.length`, int64(0))
	check(`help.search("not-here").total`, int64(0))
	check(`help.search("two.op_02").matches[0].module`, "two")
	check(`help.search("chapter", first.nextOffset).matches[0].id !== first.matches[0].id`, true)
	check(`require.list().length`, int64(0))
	check(`Object.defineProperty(Object.prototype,"matches",{set(){throw Error("setter")},configurable:true}); const result = help.search("chapter").total; delete Object.prototype.matches; result`, int64(60))
	if calls != 0 {
		t.Fatal("discovery called an operation")
	}
	check(`require(first.matches[0].module).call(first.matches[0].name)`, "ok")
	if calls != 1 {
		t.Fatal("wrong call count")
	}
	ops = []mode.Operation{{Source: "mcp", Name: "offline", Status: "offline"}}
	check(`help.search("小说").partial && help.search("小说").total===0`, true)
	check(`help(first.matches[0].id).includes("schema")`, false)
	for _, invalid := range []string{"{}", "null", "'q', NaN", "'q', -1", "'q', 0.5", "'q', Infinity", "'" + strings.Repeat("界", 180) + "'"} {
		if _, err := sess.Submit(context.Background(), mode.Request{Code: "help.search(" + invalid + ")"}); err == nil {
			t.Fatalf("accepted %q", invalid)
		}
	}
}
