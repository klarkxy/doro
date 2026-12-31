package window_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

func TestFix462_TerminalAskViewAllowsQAndCancelValues(t *testing.T) {
	var out bytes.Buffer
	// 1. Typing "q" in a free-text input and "取消" for an option literally labeled "取消" MUST succeed!
	answers := []string{"q", "取消"}
	idx := 0
	host := window.NewTerminalViewHost(window.TerminalViewHostConfig{
		Out: &out,
		PromptLine: func(_ context.Context, _ string) (string, error) {
			v := answers[idx]
			idx++
			return v, nil
		},
	})

	form := map[string]any{
		"type": "stack",
		"children": []any{
			map[string]any{"type": "input", "id": "env", "label": "环境代号", "required": true},
			map[string]any{
				"type": "options", "id": "act", "label": "操作",
				"options": []any{
					map[string]any{"label": "继续"},
					map[string]any{"label": "取消"},
				},
			},
		},
	}
	res, err := host.AskView(context.Background(), window.ViewRequest{
		RequestID: "ask-1",
		Title:     "测试",
		View:      form,
		Blocking:  true,
	})
	if err != nil {
		t.Fatalf("AskView unexpectedly failed when submitting literal 'q' and option '取消': %v", err)
	}
	m := res.(map[string]any)
	vals := m["values"].(map[string]any)
	if vals["env"] != "q" {
		t.Fatalf("expected values.env='q', got %#v", vals["env"])
	}
	if m["value"] != "取消" {
		t.Fatalf("expected selected option '取消', got %#v", m["value"])
	}

	// 2. Explicit ".cancel" cancels a free-text input cleanly.
	cancelHost := window.NewTerminalViewHost(window.TerminalViewHostConfig{
		Out: &out,
		PromptLine: func(_ context.Context, _ string) (string, error) {
			return ".cancel", nil
		},
	})
	_, err = cancelHost.AskView(context.Background(), window.ViewRequest{
		RequestID: "ask-2",
		Title:     "取消测试",
		View:      form,
		Blocking:  true,
	})
	if !errors.Is(err, window.ErrViewCancelled) {
		t.Fatalf("expected ErrViewCancelled for .cancel, got %v", err)
	}
}

func TestFix462_TerminalAskViewEnforcesConstraints(t *testing.T) {
	runAsk := func(view map[string]any, inputs []string) (any, error) {
		var out bytes.Buffer
		i := 0
		host := window.NewTerminalViewHost(window.TerminalViewHostConfig{
			Out: &out,
			PromptLine: func(_ context.Context, _ string) (string, error) {
				if i >= len(inputs) {
					return "", nil
				}
				v := inputs[i]
				i++
				return v, nil
			},
		})
		return host.AskView(context.Background(), window.ViewRequest{
			RequestID: "ask-val",
			Title:     "校验测试",
			View:      view,
			Blocking:  true,
		})
	}

	numForm := map[string]any{
		"type": "stack",
		"children": []any{
			map[string]any{"type": "number", "id": "factor", "label": "倍率", "min": 1.0, "max": 10.0, "required": true},
			map[string]any{"type": "submit", "id": "ok", "label": "提交"},
		},
	}
	// Empty required number must fail.
	if _, err := runAsk(numForm, []string{"", ""}); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for empty required number, got %v", err)
	}
	// Out-of-range number (999 > max 10) must fail.
	if _, err := runAsk(numForm, []string{"999", ""}); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for out-of-range number 999, got %v", err)
	}
	// Below-min number (0 < min 1) must fail.
	if _, err := runAsk(numForm, []string{"0", ""}); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for below-min number 0, got %v", err)
	}
	// Valid in-range number (5) must succeed.
	if res, err := runAsk(numForm, []string{"5", ""}); err != nil {
		t.Fatalf("expected valid number 5 to succeed, got %v", err)
	} else if vals := res.(map[string]any)["values"].(map[string]any); vals["factor"] != 5.0 {
		t.Fatalf("expected factor=5, got %#v", vals["factor"])
	}

	textForm := map[string]any{
		"type": "stack",
		"children": []any{
			map[string]any{"type": "input", "id": "code", "label": "代号", "required": true, "maxLength": 4},
			map[string]any{"type": "submit", "id": "ok"},
		},
	}
	// Empty required input must fail.
	if _, err := runAsk(textForm, []string{"   ", ""}); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for empty required input, got %v", err)
	}
	// Exceeding maxLength must fail.
	if _, err := runAsk(textForm, []string{"12345", ""}); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for maxLength violation, got %v", err)
	}
	// Control characters (\x1b) must fail.
	if _, err := runAsk(textForm, []string{"a\x1bb", ""}); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for control char in input, got %v", err)
	}

	// Duplicate node IDs must be rejected before prompting.
	dupForm := map[string]any{
		"type": "stack",
		"children": []any{
			map[string]any{"type": "input", "id": "same"},
			map[string]any{"type": "submit", "id": "same"},
		},
	}
	if _, err := runAsk(dupForm, nil); !errors.Is(err, mode.ErrInvalidArgument) || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate id rejection, got %v", err)
	}

	// Exceeding 64 nodes must be rejected.
	tooMany := make([]any, 70)
	for i := range tooMany {
		tooMany[i] = map[string]any{"type": "text", "text": "x"}
	}
	tooMany[69] = map[string]any{"type": "submit", "id": "ok"}
	if _, err := runAsk(map[string]any{"type": "stack", "children": tooMany}, nil); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("expected node budget rejection, got %v", err)
	}
}
