package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/mode"
)

func TestBackgroundWarningsInTextOutput(t *testing.T) {
	result := mode.Result{
		HasResult: true, Value: 42,
		BackgroundSourceWarnings: []mode.BackgroundSourceWarning{{
			TurnSeq: 12, SourceWarning: mode.SourceWarning{
				Source: "probe", Reason: "limit", Truncated: true, NextOffset: 7, Hint: "continue\n\x1b[31m",
			},
		}},
		BackgroundSourceWarningsDropped: 3,
	}
	check := func(text string) {
		t.Helper()
		for _, part := range []string{"turn 12", "probe", "limit", "incomplete", "Next offset 7", "continue", "omitted (3)"} {
			if strings.Count(text, part) != 1 || strings.ContainsAny(strings.TrimSpace(text), "\x1b\r\n") {
				t.Fatalf("missing %q or unsafe text in %q", part, text)
			}
		}
	}
	var stdout, stderr bytes.Buffer
	writeHumanTurnOutputWithOptions(&stdout, &stderr, "run", result, nil, false, true)
	if stdout.String() != "42\n" {
		t.Fatalf("stdout: %q", stdout.String())
	}
	check(stderr.String())
	stdout.Reset()
	stderr.Reset()
	renderer := lineEventRenderer{stdout: &stdout, stderr: &stderr}
	if err := renderer.Handle(agent.Event{
		Type: agent.EventToolCallResult,
		ToolResult: &agent.ToolCallResultEvent{
			BackgroundWarnings: agent.BackgroundWarningsFrom(result),
			Notice:             "Window closed.",
		},
	}); err != nil {
		t.Fatal(err)
	}
	check(stderr.String())
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "Window closed.") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}
