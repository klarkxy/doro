package tui

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/subagent"
)

func TestTUISubagentCommandsAppendOnlyInspectAndCancel(t *testing.T) {
	mgr := subagent.NewManager(subagent.ManagerConfig{
		ParentSessionID: "tui-win-1",
		Budget:          subagent.Budget{MaxConcurrent: 3, MaxDuration: 10 * time.Second},
		Getenv:          func(string) string { return "" },
	})
	t.Cleanup(func() { _ = mgr.Close() })

	// Spawn two concurrent subagents: one finishes quickly, one stays running for `.task cancel`.
	tFast, err := mgr.Spawn(t.Context(), subagent.SpawnRequest{
		Title: "fast-audit",
		Code:  `console.log("sub-tui-private-log"); ({ ok: true, count: 7 })`,
	})
	if err != nil {
		t.Fatalf("spawn fast: %v", err)
	}
	if _, err := mgr.Wait(t.Context(), tFast.ID, 5*time.Second); err != nil {
		t.Fatalf("wait fast: %v", err)
	}
	tSlow, err := mgr.Spawn(t.Context(), subagent.SpawnRequest{
		Title: "slow-scan",
		Code:  `await new Promise(r => setTimeout(r, 5000)); "never"`,
	})
	if err != nil {
		t.Fatalf("spawn slow: %v", err)
	}

	var termBuf, outBuf, errBuf bytes.Buffer
	var submitted []string
	var prefixAfterTurn1 string

	pilot := &auto.Pilot{Text: []string{
		"1 + 2", keys.Enter,
		".tasks", keys.Enter,
		".task " + tFast.ID, keys.Enter,
		".task result " + tFast.ID, keys.Enter,
		".task cancel " + tSlow.ID + " user stop", keys.Enter,
		"exit(0)", keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &termBuf, Tty: pilot, Color: false})
	defer ed.Close()

	ui := New(Config{
		Editor:    ed,
		Stdout:    &outBuf,
		Stderr:    &errBuf,
		LookupEnv: func(k string) (string, bool) { return "1", k == "NO_COLOR" },
		Backend: console.WindowBackendFunc{
			SubmitFunc: func(_ context.Context, req console.SubmitRequest, emit func(console.WindowEvent) error) (console.SubmitOutcome, error) {
				submitted = append(submitted, req.Code)
				if req.Code == "1 + 2" {
					_ = emit(console.WindowEvent{Type: console.EventInput, Actor: "user", Code: req.Code})
					_ = emit(console.WindowEvent{
						Type:       console.EventToolCallResult,
						Actor:      "user",
						TurnIndex:  1,
						ToolResult: &agent.ToolCallResultEvent{Status: "completed", HasResult: true, Result: "3"},
					})
					prefixAfterTurn1 = outBuf.String()
					return console.SubmitOutcome{}, nil
				}
				if req.Code == "exit(0)" {
					return console.SubmitOutcome{Exit: true}, nil
				}
				return console.SubmitOutcome{}, nil
			},
		},
	})
	ui.SetSubagentManager(mgr)
	defer func() {
		ui.SetSubagentManager(nil)
		_ = ui.Close()
	}()

	if err := ui.Run(t.Context()); err != nil {
		t.Fatalf("ui.Run: %v", err)
	}

	// Subagent dot-commands MUST NOT invoke Backend.Submit (no VM execution, no `_`/`_n` mutation)!
	if len(submitted) != 2 || submitted[0] != "1 + 2" || submitted[1] != "exit(0)" {
		t.Fatalf("subagent dot-commands unexpectedly invoked Backend.Submit: %v", submitted)
	}

	finalOut := outBuf.String()
	// Append-only guarantee: prior scrollback is untouched.
	if prefixAfterTurn1 == "" || !strings.HasPrefix(finalOut, prefixAfterTurn1) {
		t.Fatalf("TUI rewrote prior scrollback!\nprefix=%q\nfinal=%q", prefixAfterTurn1, finalOut)
	}
	// Zero ANSI escapes under NO_COLOR.
	if strings.ContainsRune(finalOut, '\x1b') {
		t.Fatalf("NO_COLOR output contained ANSI escapes: %q", finalOut)
	}

	appended := finalOut[len(prefixAfterTurn1):]
	for _, want := range []string{
		"subagent tasks (2):",
		tFast.ID,
		"fast-audit",
		tSlow.ID,
		"slow-scan",
		"sub-tui-private-log",
		"subagent " + tFast.ID + " result (completed",
		"subagent " + tSlow.ID + " canceled",
	} {
		if !strings.Contains(appended, want) {
			t.Errorf("appended TUI output missing %q:\n%s", want, appended)
		}
	}

	// Verify tSlow was canceled while tFast remained completed!
	stSlow, _ := mgr.Status(tSlow.ID)
	stFast, _ := mgr.Status(tFast.ID)
	if stSlow.Status != subagent.StatusCanceled {
		t.Fatalf("expected %s canceled, got %s", tSlow.ID, stSlow.Status)
	}
	if stFast.Status != subagent.StatusCompleted {
		t.Fatalf("expected %s still completed, got %s", tFast.ID, stFast.Status)
	}
}
