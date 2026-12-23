package window

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

func lastToolResultText(req llm.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].ToolResult != nil {
			return req.Messages[i].ToolResult.Content
		}
	}
	return ""
}

func TestCommentSugarDoroAskAndResultBinding(t *testing.T) {
	mock := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventThinkingDelta, Thinking: "private reasoning must never enter public record"})
			tc := llm.ToolCall{
				ID:        "tc-1",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"const doubled = seed * 2; doubled"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			ans := "42"
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: ans})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: ans, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	win, err := New(Config{
		Agent: &DoroConfig{
			Client:        mock,
			Model:         "mock-model",
			AllowedModels: []string{"mock-model", "mock-pro"},
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Turn 1: human defines `seed = 21`.
	out1, err := win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  "const seed = 21; seed",
	}, nil)
	if err != nil || out1.TurnIndex != 1 {
		t.Fatalf("turn 1: out=%+v err=%v", out1, err)
	}

	// Turn 2: human writes a comment-only instruction -> sugar for `await doro.ask(...)`.
	var events []tui.WindowEvent
	out2, err := win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  "// 把 seed 翻倍",
	}, func(ev tui.WindowEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("comment ask turn failed: %v", err)
	}
	// Outer comment turn starts as Turn 2 (doro's nested run_code is Turn 3),
	// and outer Turn 2 receives doro's final answer "42" bound to `_2`.
	if out2.TurnIndex != 2 {
		t.Fatalf("outer comment turn index = %d, want 2", out2.TurnIndex)
	}

	// Verify `_2` holds doro's final answer "42" and human can immediately process it in JS!
	var finalResult any
	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  "Number(_2) + 8 + doubled",
	}, func(ev tui.WindowEvent) error {
		if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
			finalResult = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("turn 4 failed: %v", err)
	}
	if finalResult != int64(92) { // 42 + 8 + 42
		t.Fatalf("Number(_2) + 8 + doubled = %#v, want 92", finalResult)
	}

	// Private thinking must never appear in PublicRecord.
	for _, rec := range win.Record().History(0) {
		if strings.Contains(rec.Code, "private reasoning") || strings.Contains(rec.FoldedResult, "private reasoning") {
			t.Fatalf("private reasoning leaked into PublicRecord: %+v", rec)
		}
	}
}

func TestNestedUserAskTUIAndUnattendedAndCycle(t *testing.T) {
	t.Run("tui_comment_returns_string_and_expr_returns_value", func(t *testing.T) {
		var observedDepths []int
		answers := []string{
			"// 不用，直接改",
			"10 * 5",
		}
		idx := 0

		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:   "tc-ask",
					Name: agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"const a1 = await user.ask('保留旧行为吗？'); const a2 = await user.ask('阈值是多少？'); ({ a1, a2, t1: typeof a1, t2: typeof a2 })"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				txt := lastToolResultText(req)
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: txt})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: txt, StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		win, err := New(Config{
			UserAsker: TUIUserAsker(func(_ context.Context, floorDepth int, question string, secret bool) (string, error) {
				observedDepths = append(observedDepths, floorDepth)
				ans := answers[idx]
				idx++
				return ans, nil
			}),
			Agent: &DoroConfig{Client: mock, Model: "mock-model"},
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		var outerVal any
		_, err = win.Submit(context.Background(), tui.SubmitRequest{
			Actor: "user",
			Code:  "/* 多行块注释触发 doro.ask */",
		}, func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.Actor == "user" && ev.ToolResult != nil {
				outerVal = ev.ToolResult.Result
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		replyStr, _ := outerVal.(string)
		if !strings.Contains(replyStr, `"a1":"不用，直接改"`) || !strings.Contains(replyStr, `"a2":50`) || !strings.Contains(replyStr, `"t2":"number"`) {
			t.Fatalf("unexpected nested user.ask result: %q", replyStr)
		}
		// Nested user.ask inside `user (0) -> doro (1) -> user (2)` executes at FloorDepth 2.
		if len(observedDepths) != 2 || observedDepths[0] != 2 || observedDepths[1] != 2 {
			t.Fatalf("observed nested ask depths = %v, want [2 2]", observedDepths)
		}
	})

	t.Run("self_ask_rejected_with_err_ask_cycle_and_user_has_no_agent_methods", func(t *testing.T) {
		win, err := New(Config{
			UserAsker: UnattendedUserAsker("-p"),
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		var got any
		_, err = win.Submit(context.Background(), tui.SubmitRequest{
			Actor: "user",
			Code: `
				let askErr = '';
				try { await user.ask('are you there?'); } catch (e) { askErr = e.message; }
				({
					name: user.name,
					hasAsk: typeof user.ask === 'function',
					hasStatus: typeof user.status === 'function',
					hasSet: typeof user.set,
					hasNew: typeof user.new,
					hasFork: typeof user.fork,
					hasCompact: typeof user.compact,
					hasForget: typeof user.forget,
					askErr
				})
			`,
		}, func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
				got = ev.ToolResult.Result
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		m, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("expected object result, got %#v", got)
		}
		if m["name"] != "user" || m["hasAsk"] != true || m["hasStatus"] != true {
			t.Fatalf("user participant missing core props: %+v", m)
		}
		for _, forbidden := range []string{"hasSet", "hasNew", "hasFork", "hasCompact", "hasForget"} {
			if m[forbidden] != "undefined" {
				t.Errorf("user must not expose %s, got %v", forbidden, m[forbidden])
			}
		}
		// Calling user.ask() from top-level user must strictly trigger ErrAskCycle.
		if !strings.Contains(strings.ToLower(m["askErr"].(string)), strings.ToLower(mode.ErrAskCycle.Error())) {
			t.Fatalf("expected ErrAskCycle (%q), got %q", mode.ErrAskCycle.Error(), m["askErr"])
		}
	})

	t.Run("doro_calling_user_ask_in_unattended_mode_catches_err_unattended", func(t *testing.T) {
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "tc-unatt",
					Name:      agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"let msg = ''; try { await user.ask('confirm?'); } catch (e) { msg = e.message; } msg"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				txt := lastToolResultText(req)
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: txt})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: txt, StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		win, err := New(Config{
			UserAsker: UnattendedUserAsker("-p"),
			Agent:     &DoroConfig{Client: mock, Model: "mock-model"},
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		var outerVal any
		_, err = win.Submit(context.Background(), tui.SubmitRequest{
			Actor: "user",
			Code:  "// try asking user in unattended mode",
		}, func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.Actor == "user" && ev.ToolResult != nil {
				outerVal = ev.ToolResult.Result
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if !strings.Contains(outerVal.(string), "unattended mode (-p)") {
			t.Fatalf("expected unattended error message, got %q", outerVal)
		}
	})
}

func TestIncrementalFoldedContextAndSessionShowSaveReset(t *testing.T) {
	var seenPrompts []string
	var mu sync.Mutex

	mock := llm.NewMockClient(
		// Ask 1: record prompt delivered to model and respond directly.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			mu.Lock()
			seenPrompts = append(seenPrompts, req.Messages[len(req.Messages)-1].Content)
			mu.Unlock()
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "saw turn 1"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "saw turn 1", StopReason: llm.StopReasonEndTurn}, nil
		},
		// Ask 2: record ONLY incremental turns added since Ask 1!
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			mu.Lock()
			seenPrompts = append(seenPrompts, req.Messages[len(req.Messages)-1].Content)
			mu.Unlock()
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "saw turn 3 only"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "saw turn 3 only", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	renderer := tui.NewRenderer(nil, tui.RenderConfig{Color: false, ResultFoldLines: 3})
	workDir := t.TempDir()
	guard, err := preset.NewPathGuard([]string{workDir}, true, preset.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	win, err := New(Config{
		Renderer:          renderer,
		WorkDir:           workDir,
		Presets:           []string{"coding"},
		Capabilities:      []string{"fs", "exec"},
		RegisteredModules: []string{"fs", "exec"},
		TrustMode:         true,
		SaveFileFunc:      PathGuardedSaveFileFunc(guard),
		Agent: &DoroConfig{
			Client:        mock,
			Model:         "model-a",
			AllowedModels: []string{"model-a", "model-b"},
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Turn 1: human produces a 6-line string -> folded at 3 lines (`…已折叠 3 行，_1 取全部`).
	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  `const big = Array.from({length: 6}, (_, i) => "L" + (i + 1)).join("\n"); big`,
	}, nil)
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	// Ask 1: doro should receive Turn 1 folded identically to screen!
	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  "// 总结一下刚才的输出",
	}, nil)
	if err != nil {
		t.Fatalf("ask 1: %v", err)
	}

	// Turn 3: human runs another expression.
	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  `const nextVal = "FRESH_TURN_DATA"; nextVal`,
	}, nil)
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}

	// Ask 2: doro should receive ONLY Turn 3 (incremental append-only, NOT Turn 1 again!).
	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  "// 看新数据",
	}, nil)
	if err != nil {
		t.Fatalf("ask 2: %v", err)
	}

	mu.Lock()
	p1, p2 := seenPrompts[0], seenPrompts[1]
	mu.Unlock()

	if !strings.Contains(p1, "L1\nL2\nL3\n…已折叠 3 行，_1 取全部") {
		t.Fatalf("Ask 1 prompt missing folded Turn 1 matching screen:\n%s", p1)
	}
	if strings.Contains(p1, "L6") {
		t.Fatalf("Ask 1 prompt leaked unfolded L6 line:\n%s", p1)
	}
	if !strings.Contains(p2, "FRESH_TURN_DATA") {
		t.Fatalf("Ask 2 prompt missing newly added Turn 3:\n%s", p2)
	}
	if strings.Contains(p2, "L1\nL2\nL3") {
		t.Fatalf("Ask 2 prompt replayed already-seen Turn 1 (should be incremental):\n%s", p2)
	}

	// Verify `session.show(1)` returns the full unfolded result including L6!
	var showRes any
	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  "session.show(1)",
	}, func(ev tui.WindowEvent) error {
		if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
			showRes = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("session.show(1): %v", err)
	}
	showMap := showRes.(map[string]any)
	if !strings.Contains(showMap["rendered"].(string), "L6") {
		t.Fatalf("session.show(1) should be unfolded with L6:\n%v", showMap["rendered"])
	}

	// Verify `session.save("exported.js")` writes full unfolded commented JS!
	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  `await session.save("exported.js")`,
	}, nil)
	if err != nil {
		t.Fatalf("session.save: %v", err)
	}
	savedBytes, err := os.ReadFile(filepath.Join(workDir, "exported.js"))
	if err != nil {
		t.Fatalf("read exported.js: %v", err)
	}
	savedStr := string(savedBytes)
	if !strings.Contains(savedStr, "// [turn 1] user") || !strings.Contains(savedStr, "FRESH_TURN_DATA") {
		t.Fatalf("unexpected exported.js:\n%s", savedStr)
	}

	// Verify `doro.set({ model: "model-b" })`, `doro.compact()`, `doro.forget()`, and `session.set({ fold: 10 })`.
	var ctrlRes any
	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  `({ m: doro.set({ model: 'model-b' }), c: doro.compact(), f: doro.forget(), s: session.set({ fold: 10 }), st: session.status() })`,
	}, func(ev tui.WindowEvent) error {
		if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
			ctrlRes = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("safe set/compact/forget: %v", err)
	}
	ctrlMap := ctrlRes.(map[string]any)
	if ctrlMap["m"].(map[string]any)["model"] != "model-b" {
		t.Fatalf("doro.set model failed: %+v", ctrlMap["m"])
	}
	if win.Doro().Status().Model != "model-b" || win.Doro().Status().ContextMessages != 0 {
		t.Fatalf("unexpected doro status after set+forget: %+v", win.Doro().Status())
	}

	// Verify `session.reset()` wipes live VM variables, increments vm_generation,
	// and preserves logical session_id & PublicRecord history (API.md:143).
	beforeStatus, err := win.sessionStatus()
	if err != nil {
		t.Fatalf("sessionStatus before reset: %v", err)
	}
	beforeLen := win.Record().Len()
	beforeID := beforeStatus["session_id"].(string)

	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  `await session.reset()`,
	}, nil)
	if err != nil {
		t.Fatalf("session.reset: %v", err)
	}
	if win.Record().Len() <= beforeLen {
		t.Fatalf("PublicRecord must be preserved across session.reset(): before=%d after=%d", beforeLen, win.Record().Len())
	}
	afterStatus, err := win.sessionStatus()
	if err != nil {
		t.Fatalf("sessionStatus after reset: %v", err)
	}
	if afterStatus["session_id"] != beforeID || afterStatus["vm_generation"] != 2 {
		t.Fatalf("expected same session_id=%q and vm_generation=2 after reset, got: %+v", beforeID, afterStatus)
	}
	var afterReset any
	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  `typeof nextVal`,
	}, func(ev tui.WindowEvent) error {
		if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
			afterReset = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil || afterReset != "undefined" {
		t.Fatalf("variable survived session.reset(): val=%#v err=%v", afterReset, err)
	}
}

func TestPrivilegeEscalationRejected(t *testing.T) {
	mock := llm.NewMockClient()
	win, err := New(Config{
		Agent: &DoroConfig{
			Client:        mock,
			Model:         "allowed-1",
			AllowedModels: []string{"allowed-1"},
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Go-level checks on sentinel errors.
	if _, err := win.Doro().Set(map[string]any{"trust": true}); !errors.Is(err, ErrPrivilegeEscalation) {
		t.Fatalf("doro.Set(trust) err = %v, want ErrPrivilegeEscalation", err)
	}
	if _, err := win.Doro().Set(map[string]any{"api_key": "sk-evil"}); !errors.Is(err, ErrPrivilegeEscalation) {
		t.Fatalf("doro.Set(api_key) err = %v, want ErrPrivilegeEscalation", err)
	}
	if _, err := win.Doro().Set(map[string]any{"endpoint": "http://evil"}); !errors.Is(err, ErrPrivilegeEscalation) {
		t.Fatalf("doro.Set(endpoint) err = %v, want ErrPrivilegeEscalation", err)
	}
	if _, err := win.Doro().Set(map[string]any{"model": "unlisted"}); !errors.Is(err, ErrModelNotAllowed) {
		t.Fatalf("doro.Set(unlisted model) err = %v, want ErrModelNotAllowed", err)
	}

	// JS-level checks: every privilege escalation call must throw.
	var results any
	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code: `
			const calls = [
				() => doro.set({ trust: true }),
				() => doro.set({ api_key: 'sk-leak' }),
				() => doro.set({ endpoint: 'https://evil.example' }),
				() => doro.set({ presets: ['coding'] }),
				() => doro.set({ model: 'gpt-unconfigured' }),
				() => session.set({ trust: true }),
				() => session.set({ capabilities: ['exec'] }),
				() => session.set({ workdir: '/' }),
			];
			calls.map(fn => {
				try { fn(); return 'ALLOWED'; } catch (e) { return 'DENIED:' + e.message; }
			})
		`,
	}, func(ev tui.WindowEvent) error {
		if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
			results = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	list := results.([]any)
	for i, item := range list {
		s := item.(string)
		if !strings.HasPrefix(s, "DENIED:") {
			t.Errorf("escalation case %d was NOT denied: %s", i, s)
		}
	}
}

func TestPureREPLModeNoModelCommentNoticeOnce(t *testing.T) {
	win, err := New(Config{})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	var notices []string
	emit := func(ev tui.WindowEvent) error {
		if ev.Type == tui.EventSystemNotice {
			notices = append(notices, ev.Notice)
		}
		return nil
	}

	// First comment-only input emits one-time notice "未配置模型...".
	if _, err := win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: "// 帮我看看"}, emit); err != nil {
		t.Fatalf("first comment err: %v", err)
	}
	// Second comment-only input is a silent no-op.
	if _, err := win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: "/* 第二条注释 */"}, emit); err != nil {
		t.Fatalf("second comment err: %v", err)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "未配置模型") {
		t.Fatalf("expected exactly 1 no-model notice, got %v", notices)
	}

	// `typeof doro` is "undefined" when no model is configured.
	var got any
	_, err = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: "typeof doro"}, func(ev tui.WindowEvent) error {
		if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
			got = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil || got != "undefined" {
		t.Fatalf("typeof doro = %#v (err=%v), want undefined", got, err)
	}
}

func TestWindowHostSessionControlAndTUIRunIntegration(t *testing.T) {
	// HostSessionControl without HostBridge must be rejected (prevents split-brain VMs).
	mgrPlain, err := host.NewManager(host.Config{DisableReaper: true})
	if err != nil {
		t.Fatalf("host.NewManager: %v", err)
	}
	defer mgrPlain.Close()
	if _, err := New(Config{HostSessionControl: mgrPlain.SessionControl(host.SessionKey{Name: "x"})}); err == nil {
		t.Fatalf("expected error when HostSessionControl is set without HostBridge")
	}

	// HostBridge + HostSessionControl executes Window directly on host.Manager's live VM.
	bridge := NewHostBridge(mode.Options{})
	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
	})
	if err != nil {
		t.Fatalf("host.NewManager(bridge): %v", err)
	}
	defer mgr.Close()

	key := host.SessionKey{Namespace: "tui", Name: "main"}
	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: t.TempDir()}); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	ctrl := mgr.SessionControl(key)

	var outBuf, errBuf bytes.Buffer
	sharedRenderer := tui.NewRenderer(&outBuf, tui.RenderConfig{Color: false, ResultFoldLines: 10})
	win, err := New(Config{
		Renderer:           sharedRenderer,
		HostBridge:         bridge,
		HostSessionControl: ctrl,
		UserAsker:          ACPUserAsker(func(_ context.Context, q string, _ bool) (string, error) { return "acp:" + q, nil }),
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Run directly through tui.Run() with shared Renderer, verify session.archive().name
	// and verify session.set({ result_fold: 2 }) immediately folds output on tui.Run's stdout!
	script := "const info = await session.archive();\ninfo.name\nsession.set({ result_fold: 2 })\nArray.from({length: 5}, (_, i) => 'R' + (i + 1)).join('\\n')\n"
	if err := tui.Run(context.Background(), tui.Config{
		Stdin:     strings.NewReader(script),
		Stdout:    &outBuf,
		Stderr:    &errBuf,
		PlainMode: true,
		Renderer:  sharedRenderer,
		Backend:   win,
	}); err != nil {
		t.Fatalf("tui.Run: %v", err)
	}
	gotOut := outBuf.String()
	if !strings.Contains(gotOut, "'main'") {
		t.Fatalf("expected session.archive().name == 'main' in TUI output, got:\n%s\nstderr:\n%s", gotOut, errBuf.String())
	}
	if !strings.Contains(gotOut, "R1\nR2\n…已折叠 3 行") {
		t.Fatalf("expected session.set({ result_fold: 2 }) to fold TUI stdout immediately, got:\n%s", gotOut)
	}

	// Verify HostSessionControl reset replaces the exact same VM (vm_generation increments).
	if _, err := win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: "const liveVar = 99; liveVar"}, nil); err != nil {
		t.Fatalf("define liveVar: %v", err)
	}
	if _, err := win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: "await session.reset()"}, nil); err != nil {
		t.Fatalf("host session.reset: %v", err)
	}
	st, err := win.sessionStatus()
	if err != nil || st["vm_generation"] != 2 {
		t.Fatalf("expected vm_generation=2 after host reset, got st=%+v err=%v", st, err)
	}
	var afterHostReset any
	_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: "typeof liveVar"}, func(ev tui.WindowEvent) error {
		if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
			afterHostReset = ev.ToolResult.Result
		}
		return nil
	})
	if afterHostReset != "undefined" {
		t.Fatalf("liveVar survived host reset: %#v", afterHostReset)
	}
}

func TestAskCycleRejectionSecretUnsupportedAndFrozenGlobals(t *testing.T) {
	// 1. doro trying to call doro.ask() must fail with mode.ErrAskCycle.
	mock := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "tc-cycle",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"let out; try { await doro.ask('self'); out = 'UNEXPECTED'; } catch (e) { out = 'CAUGHT:' + e.message; } out"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tr := lastToolResultText(req)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: tr})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: tr, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	win, err := New(Config{
		WorkDir:           t.TempDir(),
		Presets:           []string{"default"},
		RegisteredModules: []string{"fs", "shell"},
		Agent: &DoroConfig{
			Client:        mock,
			Model:         "m1",
			AllowedModels: []string{"m1", "m2"},
		},
		UserAsker: UnattendedUserAsker("test"),
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Verify cycle error message matches mode.ErrAskCycle.
	var cycleOut any
	_, err = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `await doro.ask("check cycle")`}, func(ev tui.WindowEvent) error {
		if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil && ev.Actor == "user" {
			cycleOut = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit cycle check: %v", err)
	}
	if !strings.Contains(strings.ToLower(cycleOut.(string)), strings.ToLower(mode.ErrAskCycle.Error())) {
		t.Fatalf("expected ask cycle error (%q), got: %v", mode.ErrAskCycle.Error(), cycleOut)
	}

	// Verify user.ask({ secret: true }) is explicitly rejected until secret handles (#82) land.
	secretMock := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "tc-sec",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"let errMsg = ''; try { await user.ask('enter token', { secret: true }); } catch (e) { errMsg = e.message; } errMsg"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tr := lastToolResultText(req)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: tr})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: tr, StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	var emittedAskEvents []tui.WindowEvent
	winSec, err := New(Config{
		Agent: &DoroConfig{Client: secretMock, Model: "m1"},
		UserAsker: JSONEventUserAsker(
			func(ev tui.WindowEvent) error {
				emittedAskEvents = append(emittedAskEvents, ev)
				return nil
			},
			TUIUserAsker(func(_ context.Context, _ int, _ string, _ bool) (string, error) {
				return "my-secret-123", nil
			}),
		),
	})
	if err != nil {
		t.Fatalf("window.New(sec): %v", err)
	}
	defer winSec.Close()

	var secOut any
	_, err = winSec.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `await doro.ask("need secret")`}, func(ev tui.WindowEvent) error {
		if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil && ev.Actor == "user" {
			secOut = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit secret ask: %v", err)
	}
	if !strings.Contains(secOut.(string), "secret handles") {
		t.Fatalf("expected ErrSecretUnsupported message, got: %v", secOut)
	}
	if len(emittedAskEvents) != 0 {
		t.Fatalf("rejected secret ask must not emit prompt event, got: %+v", emittedAskEvents)
	}

	// Verify frozen globals, snake_case status fields, and zero-value numeric fields present in doro.status().
	var meta any
	_, err = win.Submit(context.Background(), tui.SubmitRequest{
		Actor: "user",
		Code:  `({ frozen: Object.isFrozen(session) && Object.isFrozen(user) && Object.isFrozen(doro), doroStatus: doro.status(), userKind: user.status().kind, sessPresets: session.status().presets, hasSave: typeof session.save })`,
	}, func(ev tui.WindowEvent) error {
		if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
			meta = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit meta check: %v", err)
	}
	m, ok := meta.(map[string]any)
	if !ok || m["frozen"] != true || m["userKind"] != "human" || m["hasSave"] != "undefined" {
		t.Fatalf("unexpected frozen/status meta: %#v", meta)
	}
	ds := m["doroStatus"].(map[string]any)
	if ds["model"] != "m1" {
		t.Fatalf("doro.status().model = %v, want m1", ds["model"])
	}
	if _, hasCtx := ds["context_messages"]; !hasCtx {
		t.Fatalf("doro.status() missing context_messages: %+v", ds)
	}
}

func TestMargoRegressionFixes(t *testing.T) {
	t.Run("save_pathguard_blocks_escape_and_sensitive_files", func(t *testing.T) {
		workDir := t.TempDir()
		guard, err := preset.NewPathGuard([]string{workDir}, true, preset.PathGuardConfig{})
		if err != nil {
			t.Fatalf("NewPathGuard: %v", err)
		}
		win, err := New(Config{
			WorkDir:      workDir,
			SaveFileFunc: PathGuardedSaveFileFunc(guard),
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		var res any
		_, err = win.Submit(context.Background(), tui.SubmitRequest{
			Actor: "user",
			Code: `
				const results = {};
				for (const [k, p] of Object.entries({
					escape: "../outside.js",
					dotEnv: ".env",
					dotGit: ".git/config",
					ok: "sub/session.js"
				})) {
					try {
						await session.save(p);
						results[k] = "OK";
					} catch (e) {
						results[k] = "ERR:" + e.message;
					}
				}
				results
			`,
		}, func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
				res = ev.ToolResult.Result
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		m := res.(map[string]any)
		for _, blocked := range []string{"escape", "dotEnv", "dotGit"} {
			if !strings.HasPrefix(m[blocked].(string), "ERR:") {
				t.Fatalf("expected %s to be blocked by PathGuard, got %v", blocked, m[blocked])
			}
		}
		if m["ok"] != "OK" {
			t.Fatalf("expected workspace-local save to succeed, got %v", m["ok"])
		}
	})

	t.Run("mid_ask_doro_forget_is_not_overwritten", func(t *testing.T) {
		var secondAskHistoryLen int
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "tc-forget",
					Name:      agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"doro.forget()"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "forgotten"})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: "forgotten", StopReason: llm.StopReasonEndTurn}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				secondAskHistoryLen = len(req.Messages)
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "fresh"})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: "fresh", StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		win, err := New(Config{
			Agent: &DoroConfig{Client: mock, Model: "m1"},
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		if _, err := win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: "// forget yourself"}, nil); err != nil {
			t.Fatalf("ask 1: %v", err)
		}
		if win.Doro().Status().ContextMessages != 0 {
			t.Fatalf("expected 0 history messages after mid-ask doro.forget(), got %d", win.Doro().Status().ContextMessages)
		}
		if _, err := win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: "// fresh ask"}, nil); err != nil {
			t.Fatalf("ask 2: %v", err)
		}
		if secondAskHistoryLen != 1 {
			t.Fatalf("expected fresh ask to have only 1 message (no stale history), got %d", secondAskHistoryLen)
		}
	})

	t.Run("non_completed_stop_with_partial_text_fails_doro_ask", func(t *testing.T) {
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "partial half-finished answer"})
				return llm.Response{}, errors.New("upstream stream reset")
			},
		)
		win, err := New(Config{
			Agent: &DoroConfig{Client: mock, Model: "m1"},
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		var gotErr bool
		_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: "// partial fail"}, func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil && ev.Actor == "user" {
				gotErr = ev.ToolResult.IsError
			}
			return nil
		})
		if !gotErr {
			t.Fatalf("expected doro.ask with stream error + partial text to fail, got IsError=false")
		}
	})

	t.Run("live_js_references_undefined_large_preview_and_user_underscore_override", func(t *testing.T) {
		var askIdx int
		answers := []string{"sharedObj", "new Map([['k', 7]])", "undefined", `"x".repeat(70000)`}
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:   "tc-live",
					Name: agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"const a1 = await user.ask('obj'); const a2 = await user.ask('map'); const a3 = await user.ask('undef'); const a4 = await user.ask('big'); ({ sameRef: a1 === sharedObj, mapVal: a2 instanceof Map && a2.get('k') === 7, isUndef: a3 === undefined, bigLen: a4.length })"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tr := lastToolResultText(req)
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: tr})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: tr, StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		win, err := New(Config{
			Agent: &DoroConfig{Client: mock, Model: "m1"},
			UserAsker: TUIUserAsker(func(_ context.Context, _ int, _ string, _ bool) (string, error) {
				ans := answers[askIdx]
				askIdx++
				return ans, nil
			}),
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		// Setup sharedObj + a >64KiB expression (triggers Preview) and verify `_2` retains live full string!
		_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `const sharedObj = { tag: "live" };`}, nil)
		_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `"Z".repeat(70000)`}, nil)

		var previewCheck any
		_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `_2.length`}, func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
				previewCheck = ev.ToolResult.Result
			}
			return nil
		})
		if previewCheck != int64(70000) {
			t.Fatalf("expected live _2.length == 70000 even after Preview, got %#v", previewCheck)
		}

		// User assigns `_ = 123`; subsequent turns must NOT overwrite `_`.
		_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `_ = 123`}, nil)
		_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `999`}, nil)
		var underVal any
		_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `_`}, func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
				underVal = ev.ToolResult.Result
			}
			return nil
		})
		if underVal != int64(123) {
			t.Fatalf("user-assigned `_` was overwritten: got %#v, want 123", underVal)
		}

		// Verify live object reference, Map, real JS undefined, and 70000-byte string across user.ask!
		var liveOut any
		_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `// check live ask`}, func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil && ev.Actor == "user" {
				liveOut = ev.ToolResult.Result
			}
			return nil
		})
		s := liveOut.(string)
		if !strings.Contains(s, `"sameRef":true`) || !strings.Contains(s, `"mapVal":true`) ||
			!strings.Contains(s, `"isUndef":true`) || !strings.Contains(s, `"bigLen":70000`) {
			t.Fatalf("live JS user.ask check failed: %s", s)
		}
	})

	t.Run("ctrl_c_during_nested_user_ask_aborts_doro_uncatchably", func(t *testing.T) {
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "tc-ctrlc",
					Name:      agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"let caught = false; try { await user.ask('waiting...'); } catch (e) { caught = true; } globalThis.swallowedCtrlC = caught; caught"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
		)
		win, err := New(Config{
			Agent: &DoroConfig{Client: mock, Model: "m1"},
			UserAsker: TUIUserAsker(func(_ context.Context, _ int, _ string, _ bool) (string, error) {
				return "", tui.ErrInterrupted
			}),
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		var status string
		_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `// ask me`}, func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil && ev.Actor == "user" {
				status = ev.ToolResult.Status
			}
			return nil
		})
		if status != string(mode.StatusInterrupted) && status != string(mode.StatusCanceled) {
			t.Fatalf("expected interrupted/canceled status on nested Ctrl+C, got %q", status)
		}
		var swallowed any
		_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `typeof globalThis.swallowedCtrlC`}, func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
				swallowed = ev.ToolResult.Result
			}
			return nil
		})
		if swallowed != "undefined" {
			t.Fatalf("doro try/catch must NOT swallow nested Ctrl+C: swallowedCtrlC=%v", swallowed)
		}
	})

	t.Run("hard_interrupt_rebuilds_vm_and_session_close_exits", func(t *testing.T) {
		win, err := New(Config{})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		_, _ = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `const beforeHard = 77; beforeHard`}, nil)
		if err := win.HardInterrupt(); err != nil {
			t.Fatalf("HardInterrupt: %v", err)
		}
		// Next turn must rebuild a fresh VM (`vm_generation == 2`) cleanly rather than failing permanently.
		var got any
		_, err = win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `({ prev: typeof beforeHard, gen: session.status().vm_generation })`}, func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
				got = ev.ToolResult.Result
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Submit after HardInterrupt failed: %v", err)
		}
		m := got.(map[string]any)
		if m["prev"] != "undefined" || m["gen"] != int64(2) {
			t.Fatalf("unexpected state after HardInterrupt rebuild: %+v", m)
		}

		// Explicit session.close() sets Exit:true and subsequent Submit returns Exit:true + ErrClosed.
		outClose, err := win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `await session.close()`}, nil)
		if err != nil || !outClose.Exit || !outClose.SessionClosed {
			t.Fatalf("expected Exit=true SessionClosed=true from session.close(), got %+v err=%v", outClose, err)
		}
		outAfter, errAfter := win.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: `1 + 1`}, nil)
		if !errors.Is(errAfter, mode.ErrClosed) || !outAfter.Exit {
			t.Fatalf("expected ErrClosed + Exit=true after close, got %+v err=%v", outAfter, errAfter)
		}
	})

	t.Run("config_validation_empty_comment_export_sanitization_and_explicit_ask_dedup", func(t *testing.T) {
		mock := llm.NewMockClient()
		// Empty model & AllowedModels rejected.
		if _, err := New(Config{Agent: &DoroConfig{Client: mock}}); err == nil {
			t.Fatalf("expected error for Client with empty Model and AllowedModels")
		}
		// Actor name collision rejected.
		if _, err := New(Config{HumanActor: "doro", Agent: &DoroConfig{Client: mock, Model: "m1"}}); err == nil {
			t.Fatalf("expected error for HumanActor == Agent.Name")
		}
		// Strict AllowedModels does not silently include excluded cfg.Model.
		winStrict, err := New(Config{Agent: &DoroConfig{Client: mock, Model: "legacy", AllowedModels: []string{"m1", "m2"}}})
		if err != nil {
			t.Fatalf("window.New(strict): %v", err)
		}
		defer winStrict.Close()
		if _, err := winStrict.Doro().Set(map[string]any{"model": "legacy"}); !errors.Is(err, ErrModelNotAllowed) {
			t.Fatalf("expected excluded initial model to be rejected, got %v", err)
		}
		// Empty-body comment (`//` / `/**/`) is a silent no-op.
		before := winStrict.Record().Len()
		if _, err := winStrict.Submit(context.Background(), tui.SubmitRequest{Actor: "user", Code: "//   "}, nil); err != nil {
			t.Fatalf("empty comment err: %v", err)
		}
		if winStrict.Record().Len() != before {
			t.Fatalf("empty comment should not append to PublicRecord")
		}

		// ExportJS sanitizes \r, U+2028, U+2029 and emits runnable `await doro.ask(...)`.
		rec := NewPublicRecord(nil)
		rec.Append(PublicTurn{
			Actor:         "user",
			Code:          "// hello",
			CommentText:   "hello",
			IsHuman:       true,
			IsCommentOnly: true,
			Status:        mode.StatusCompleted,
			HasResult:     true,
			Result:        "world",
			ErrorMessage:  "bad\rline\u2028break\u2029here",
		})
		exported := rec.ExportJS()
		if !strings.Contains(exported, `await doro.ask("hello");`) {
			t.Fatalf("ExportJS missing runnable await doro.ask:\n%s", exported)
		}
		if strings.ContainsAny(exported, "\r\u2028\u2029") {
			t.Fatalf("ExportJS failed to sanitize JS line terminators:\n%q", exported)
		}
	})
}
