package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

// Drive the real readline, CLI window, Agent loop and JS session. Only the
// terminal keystrokes, interrupt source and model are scripted (no live IME).
func TestWindowInputModes(t *testing.T) {
	app, stdout, stderr := newTestApp("", mapEnv(map[string]string{"NO_COLOR": "1"}))
	app.WorkDir = t.TempDir()
	interrupt := make(chan struct{}, 1)
	if err := app.Presets.Register(preset.FuncPreset{
		PresetName: "probe",
		ApplyFunc: func(_ context.Context, _ preset.ApplyOptions, reg *mode.StaticRegistry) error {
			return reg.RegisterNative("probe", map[string]any{
				"interrupt": mode.NewSyncFunc("probe.interrupt", func(context.Context, []any) (any, error) {
					interrupt <- struct{}{}
					return nil, nil
				}),
			})
		},
	}); err != nil {
		t.Fatal(err)
	}
	answer := func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "收到问题。"})
		return llm.Response{Model: req.Model, Content: "收到问题。", StopReason: llm.StopReasonEndTurn}, nil
	}
	client := llm.NewMockClient(
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			call := llm.ToolCall{ID: "cn", Name: "run_code", Arguments: json.RawMessage(`{"code":"const 答复 = await user.ask('请确认'); 答复"}`)}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{Model: req.Model, ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		answer, answer,
		func(ctx context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			interrupt <- struct{}{}
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		},
		answer,
	)
	app.LLMClient = client
	var terminal bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		"const 基数 = 40", keys.Enter, "\x1f",
		"请先确认", keys.Enter,
		"y", keys.Enter, // --confirm must still see a literal y
		"确认 */ exit(7)", keys.Enter, // nested user.ask is text
		"第二轮\\", keys.Enter, "\\", keys.Enter, "*/ exit(8)", keys.Enter,
		"临时草稿", keys.CtrlC, keys.Enter,
		"中断这一轮", keys.Enter,
		"还能继续吗？", keys.Enter,
		".mode js", keys.Enter,
		`require("probe").interrupt(); await sleep(60000)`, keys.Enter,
		`答复 + ":" + (基数 + 2)`, keys.Enter,
		`const 记录 = session.history().filter(t => t.code.startsWith("// 第二轮"))`, keys.Enter,
		`exit(记录.length === 1 && 记录[0].code === "// 第二轮\n// \n// */ exit(8)" ? 3 : 4)`, keys.Enter,
	}}
	ed := tui.NewReadlineEditor(tui.ReadlineConfig{Writer: &terminal, Tty: pilot})
	defer ed.Close()
	flags := DefaultCommonFlagsForMode(ModeAgent)
	flags.Presets = []string{"probe"}
	eff, err := app.EffectiveConfig(t.Context(), ModeAgent, flags)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	code := app.runInteractiveWindow(ctx, interactiveWindowOptions{
		Mode: ModeAgent, Common: flags, Effective: eff, HasModel: true,
		Confirm: true, Editor: ed, InterruptCh: interrupt,
	})
	if code != 3 || len(pilot.Text) != 0 || ctx.Err() != nil {
		t.Fatalf("exit=%d remaining=%q err=%v\nstdout=%s\nstderr=%s", code, pilot.Text, ctx.Err(), stdout, stderr)
	}
	if history := ed.History(); slices.Contains(history, "y") {
		t.Errorf("tool approval entered JS history: %q", history)
	}
	out := stdout.String()
	for _, want := range []string{"Allow run_code?", "请确认", "input cleared", "确认 */ exit(7):42"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "interrupted (Ctrl+C): window and variables preserved"); n != 2 {
		t.Errorf("got %d soft interrupts, want 2:\n%s", n, out)
	}
	reqs := client.Requests()
	if len(reqs) != 5 {
		t.Fatalf("got %d model requests, want 5:\n%s", len(reqs), out)
	}
	for i, want := range map[int]string{0: "请先确认", 2: "第二轮\n\n*/ exit(8)", 3: "中断这一轮", 4: "还能继续吗？"} {
		msgs := reqs[i].Messages
		if got := msgs[len(msgs)-1].TextContent(); !strings.HasSuffix(got, want) {
			t.Errorf("request %d ends in %q, want %q", i, got, want)
		}
	}
	prompts := terminal.String()
	if !strings.HasPrefix(prompts, "user [JS] › ") || !strings.Contains(prompts, "  user [AI] › ") ||
		!strings.Contains(prompts, "          · ") || strings.LastIndex(prompts, "[JS]") < strings.LastIndex(prompts, "[AI]") {
		t.Errorf("unexpected prompt sequence: %q", prompts)
	}
}

// Advance virtual time past run_code's deadline while the nested readline
// still owns the terminal. The outer Agent must not request another step.
func TestWindowInputModesNestedInterruptAfterToolTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, stdout, stderr := newTestApp("", emptyEnv)
		app.WorkDir = t.TempDir()
		client := llm.NewMockClient(func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			call := llm.ToolCall{ID: "timeout", Name: "run_code", Arguments: json.RawMessage(`{"code":"await user.ask('continue?')"}`)}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{Model: req.Model, ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		})
		app.LLMClient = client
		pilot := &auto.Pilot{Text: []string{
			"const keep = 40", keys.Enter,
			"// ask me", keys.Enter,
			"partial", keys.CtrlC,
			"exit(keep + 2)", keys.Enter,
		}}
		pilot.OnGetKey = func(p *auto.Pilot) error {
			if p.Text[0] == keys.CtrlC {
				time.Sleep(time.Second + time.Millisecond)
			}
			return nil
		}
		var terminal bytes.Buffer
		ed := tui.NewReadlineEditor(tui.ReadlineConfig{Writer: &terminal, Tty: pilot})
		defer ed.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		code := app.runInteractiveWindow(ctx, interactiveWindowOptions{
			Mode: ModeAgent, Common: DefaultCommonFlagsForMode(ModeAgent),
			Effective: EffectiveConfig{WorkDir: app.WorkDir}, HasModel: true,
			ToolTimeout: time.Second, Editor: ed,
		})
		if code != 42 || len(client.Requests()) != 1 || !strings.Contains(stdout.String(), "continue?") ||
			!strings.Contains(stdout.String(), "interrupted (Ctrl+C): window and variables preserved") {
			t.Fatalf("exit=%d requests=%d stdout=%s stderr=%s terminal=%q", code, len(client.Requests()), stdout, stderr, terminal.String())
		}
	})
}

// Notify a blocked GetKey only when the next prompt reaches the editor.
// An unbuffered send ignores reads before the first tool starts waiting.
type retryLineEditor struct {
	tui.LineEditor
	retry chan struct{}
}

func (e retryLineEditor) ReadLine(ctx context.Context, prompt string) (string, error) {
	select {
	case e.retry <- struct{}{}:
	default:
	}
	return e.LineEditor.ReadLine(ctx, prompt)
}

func TestWindowInputModesRetryAfterToolTimeout(t *testing.T) {
	for _, tc := range []struct {
		name     string
		keys     []string
		requests int
	}{
		{"interrupt", []string{keys.CtrlC, "exit(keep + 2)", keys.Enter}, 2},
		{"toggle", []string{keys.CtrlUnderbar, "exit(7)", keys.Enter, ".mode js", keys.Enter,
			`exit(reply === "exit(7)" ? keep + 2 : 1)`, keys.Enter}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				app, stdout, stderr := newTestApp("", emptyEnv)
				app.WorkDir = t.TempDir()
				ask := func(id, args string) func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
					return func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
						call := llm.ToolCall{ID: id, Name: "run_code", Arguments: json.RawMessage(args)}
						_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
						return llm.Response{Model: req.Model, ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
					}
				}
				client := llm.NewMockClient(
					ask("first", `{"code":"await user.ask('first?')"}`),
					ask("retry", `{"code":"const reply = await user.ask('again?'); reply"}`),
					func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
						return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
					},
				)
				app.LLMClient = client
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				retry := make(chan struct{})
				pilot := &auto.Pilot{Text: append([]string{
					"const keep = 40", keys.Enter, "// ask me", keys.Enter, "old draft",
				}, tc.keys...)}
				pilot.OnGetKey = func(p *auto.Pilot) error {
					if len(p.Text) == len(tc.keys) {
						select {
						case <-retry:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return nil
				}
				var terminal bytes.Buffer
				ed := tui.NewReadlineEditor(tui.ReadlineConfig{Writer: &terminal, Tty: pilot})
				defer ed.Close()
				code := app.runInteractiveWindow(ctx, interactiveWindowOptions{
					Mode: ModeAgent, Common: DefaultCommonFlagsForMode(ModeAgent),
					Effective: EffectiveConfig{WorkDir: app.WorkDir}, HasModel: true,
					ToolTimeout: time.Second, Editor: retryLineEditor{ed, retry},
				})
				out, reqs := stdout.String(), client.Requests()
				interrupted := strings.Contains(out, "interrupted (Ctrl+C): window and variables preserved")
				if code != 42 || len(pilot.Text) != 0 || len(reqs) != tc.requests || ctx.Err() != nil ||
					!strings.Contains(out, "again?") || interrupted != (tc.keys[0] == keys.CtrlC) {
					t.Fatalf("exit=%d requests=%d remaining=%q err=%v stdout=%s stderr=%s terminal=%q", code, len(reqs), pilot.Text, ctx.Err(), out, stderr, terminal.String())
				}
				msgs := reqs[1].Messages
				if result := msgs[len(msgs)-1].ToolResult(); result == nil || !strings.Contains(result.Content, `"status":"timeout"`) {
					t.Fatalf("first tool did not time out: %+v", result)
				}
			})
		})
	}
}

func TestWindowInputModesNoModel(t *testing.T) {
	app, stdout, stderr := newTestApp("", emptyEnv)
	app.WorkDir = t.TempDir()
	var terminal bytes.Buffer
	ed := tui.NewReadlineEditor(tui.ReadlineConfig{Writer: &terminal, Tty: &auto.Pilot{Text: []string{
		keys.CtrlUnderbar, ".mode ai", keys.Enter, "exit(6)", keys.Enter,
	}}})
	defer ed.Close()
	code := app.runInteractiveWindow(t.Context(), interactiveWindowOptions{
		Mode: ModeREPL, Common: DefaultCommonFlagsForMode(ModeREPL),
		Effective: EffectiveConfig{WorkDir: app.WorkDir}, Editor: ed,
	})
	if code != 6 || strings.Count(stdout.String(), "未配置模型") != 2 || strings.Contains(terminal.String(), "[AI]") {
		t.Fatalf("exit=%d stdout=%s stderr=%s terminal=%q", code, stdout, stderr, terminal.String())
	}
}

func TestWindowInputModesDoNotInterceptPipes(t *testing.T) {
	app, stdout, stderr := newTestApp(".mode ai\nexit(5)\n", emptyEnv)
	app.WorkDir = t.TempDir()
	client := llm.NewMockClient()
	app.LLMClient = client
	app.AgentPrompt = true // showing prompts alone must not enable editing commands
	code := app.Run([]string{"--no-setup"})
	if code != 5 || len(client.Requests()) != 0 || !strings.Contains(stderr.String(), "user › ") ||
		strings.Contains(stderr.String()+stdout.String(), "[AI]") {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
}
