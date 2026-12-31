package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/tui"
)

func TestFix462_InteractiveCLIWiresTerminalViewHost(t *testing.T) {
	var termBuf, stdout, stderr bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		`const s = show_view({ title: "指标", view: { type: "metric", label: "QPS", value: 42 } }); s.fallback`, keys.Enter,
		`const a = await ask_view({ title: "确认", view: { type: "submit", id: "ok", label: "同意" } }); a.action`, keys.Enter,
		keys.Enter, // Confirm ask_view submit prompt
		`exit(0)`, keys.Enter,
	}}
	ed := tui.NewReadlineEditor(tui.ReadlineConfig{Writer: &termBuf, Tty: pilot, Color: false})
	defer ed.Close()

	app := &App{
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: func(k string) string {
			if k == "NO_COLOR" {
				return "1"
			}
			return ""
		},
		WorkDir: t.TempDir(),
	}

	eff := EffectiveConfig{WorkDir: app.WorkDir}
	code := app.runInteractiveWindow(context.Background(), interactiveWindowOptions{
		Mode:      ModeREPL,
		Effective: eff,
		Editor:    ed,
	})
	if code != ExitOK {
		t.Fatalf("runInteractiveWindow exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"[Deep View · 指标]",
		"QPS: 42",
		"'terminal'",
		"[Deep View · 确认]",
		"'ok'",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("interactive CLI output missing %q:\n%s", want, out)
		}
	}
}
