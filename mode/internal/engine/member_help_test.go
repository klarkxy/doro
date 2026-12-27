package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestHostFunctionHelpIsLazyBoundedAndScoped(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	fn := NewHostFunc(HostFuncOptions{
		Name: "demo.read", Description: "read(path)", Detail: "on demand " + strings.Repeat("文", maxHelpBytes),
	}, func(context.Context, []any) (any, error) {
		t.Error("inspection called handler")
		return nil, nil
	})
	if err := reg.RegisterNative("demo", map[string]any{"read": *fn}); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	summary := mustEval(t, r, `
		const hit = help.search("demo.read").matches[0];
		[help(), help("demo"), hit.summary].every(s => !s.includes("on demand")) && require.list().length === 0
	`, nil)
	if summary.Value != true {
		t.Fatal(summary.Value)
	}
	for _, code := range []string{`help(hit.id)`, `const copy = require("demo").read; help(copy)`} {
		got := mustEval(t, r, code, nil).Value.(string)
		if !strings.Contains(got, "on demand") || !strings.HasSuffix(got, "[help truncated]") || len(got) > maxHelpBytes || strings.ContainsRune(got, '\uFFFD') {
			t.Fatalf("unexpected help for %s (%d bytes)", code, len(got))
		}
	}

	// A retained value still describes itself. A saved ID consults the live
	// registry and must not revive a removed export.
	if err := reg.RegisterNative("demo", nil); err != nil {
		t.Fatal(err)
	}
	if got := mustEval(t, r, `!help(hit.id).includes("on demand") && help(copy).includes("on demand")`, nil); got.Value != true {
		t.Fatal(got.Value)
	}
}
