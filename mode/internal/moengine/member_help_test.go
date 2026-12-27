package moengine

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestHostFunctionHelpIsLazyBoundedAndScoped(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	fn := NewHostFunc(HostFuncOptions{
		Name: "fs.read", Description: "read(path)", Detail: "on demand " + strings.Repeat("文", maxHelpBytes),
	}, func(context.Context, []any) (any, error) {
		t.Error("inspection called handler")
		return nil, nil
	})
	if err := reg.RegisterNative("fs", map[string]any{"read": *fn}); err != nil {
		t.Fatal(err)
	}
	r, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	summary := mustEval(t, r, `
		const hit = help.search("fs.read").matches[0];
		[help(), help("fs"), hit.summary].every(s => !s.includes("on demand")) && require.list().length === 0
	`, nil)
	if summary.Value != true {
		t.Fatal(summary.Value)
	}
	for _, code := range []string{`help(hit.id)`, `const copy = require("fs").read; help(copy)`} {
		got := mustEval(t, r, code, nil).Value.(string)
		if !strings.Contains(got, "on demand") || !strings.HasSuffix(got, "[help truncated]") || len(got) > maxHelpBytes || strings.ContainsRune(got, '\uFFFD') {
			t.Fatalf("unexpected help for %s (%d bytes)", code, len(got))
		}
	}

	// Only the window that required fs is bound to the original function.
	cold, err := NewRuntime(RuntimeOptions{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	mustEval(t, cold, `const hit = help.search("fs.read").matches[0]`, nil)
	next := *fn
	next.detail, next.sync = "new notes", true
	if err := reg.RegisterNative("fs", map[string]any{"read": &next}); err != nil {
		t.Fatal(err)
	}
	if mustEval(t, r, `help(hit.id).includes("on demand")`, nil).Value != true ||
		mustEval(t, cold, `help(hit.id).includes("new notes")`, nil).Value != true {
		t.Error("function notes do not match the window")
	}
	if _, err := r.Eval(t.Context(), `require("fs").readFileSync("file")`, nil); err == nil || !strings.Contains(err.Error(), "await fs.read(") {
		t.Errorf("expected hint for the loaded async function: %v", err)
	}
	if err := reg.RegisterNative("fs", nil); err != nil {
		t.Fatal(err)
	}
	if got := mustEval(t, cold, `!help(hit.id).includes("new notes") && !help(hit.id).includes("on demand") && !help.search("fs.read").total`, nil); got.Value != true {
		t.Fatal(got.Value)
	}
	if got := mustEval(t, r, `help(hit.id).includes("on demand") && help(copy).includes("on demand")`, nil); got.Value != true {
		t.Fatal(got.Value)
	}
}
