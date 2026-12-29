package window

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

func lastToolResultText(req llm.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if tr := req.Messages[i].ToolResult(); tr != nil {
			return tr.Content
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

	// Turn 1: human defines `seed = 21` (PublicRecord TurnSeq 1, VM TurnSeq 2).
	out1, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  "const seed = 21; seed",
	}, nil)
	if err != nil || out1.TurnIndex != 1 {
		t.Fatalf("turn 1: out=%+v err=%v", out1, err)
	}

	// Turn 2: human writes a comment-only instruction -> sugar for `await doro.ask(...)`.
	var events []console.WindowEvent
	out2, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  "// 把 seed 翻倍",
	}, func(ev console.WindowEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("comment ask turn failed: %v", err)
	}
	// PublicRecord TurnSeq is 2; VM TurnSeq is 3 (after bootstrap=1, seed=2), so `_3` holds "42".
	if out2.TurnIndex != 2 {
		t.Fatalf("outer comment turn index = %d, want 2", out2.TurnIndex)
	}

	// Verify `_3` holds doro's final answer "42" and human can immediately process it in JS!
	var finalResult any
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  "Number(_3) + 8 + doubled",
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			finalResult = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("turn 4 failed: %v", err)
	}
	if finalResult != int64(92) { // 42 + 8 + 42
		t.Fatalf("Number(_3) + 8 + doubled = %#v, want 92", finalResult)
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
					ID:        "tc-ask",
					Name:      agent.DefaultToolName,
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

		var streamedReply strings.Builder
		var dupUserResult bool
		out, err := win.Submit(context.Background(), console.SubmitRequest{
			Actor: "user",
			Code:  "/* 多行块注释触发 doro.ask */",
		}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventTextDelta {
				streamedReply.WriteString(ev.Text)
			}
			if ev.Type == console.EventToolCallResult && ev.Actor == "user" && ev.FloorDepth == 0 {
				dupUserResult = true
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if dupUserResult {
			t.Fatalf("comment-only doro.ask should suppress duplicate outer EventToolCallResult")
		}
		rec, ok := win.Record().Get(int64(out.TurnIndex))
		if !ok || !rec.HasResult {
			t.Fatalf("outer comment turn missing recorded result: ok=%v rec=%+v", ok, rec)
		}
		replyStr, _ := rec.Result.(string)
		if replyStr != streamedReply.String() || !strings.Contains(replyStr, `"a1":"不用，直接改"`) || !strings.Contains(replyStr, `"a2":50`) || !strings.Contains(replyStr, `"t2":"number"`) {
			t.Fatalf("unexpected nested user.ask result: record=%q streamed=%q", replyStr, streamedReply.String())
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
		_, err = win.Submit(context.Background(), console.SubmitRequest{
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
		}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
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

		var streamedReply strings.Builder
		out, err := win.Submit(context.Background(), console.SubmitRequest{
			Actor: "user",
			Code:  "// try asking user in unattended mode",
		}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventTextDelta {
				streamedReply.WriteString(ev.Text)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		rec, ok := win.Record().Get(int64(out.TurnIndex))
		if !ok || !rec.HasResult {
			t.Fatalf("missing recorded outer turn: ok=%v rec=%+v", ok, rec)
		}
		outerStr, _ := rec.Result.(string)
		if !strings.Contains(outerStr, "unattended mode (-p)") || !strings.Contains(streamedReply.String(), "unattended mode (-p)") {
			t.Fatalf("expected unattended error message, record=%q streamed=%q", outerStr, streamedReply.String())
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
			seenPrompts = append(seenPrompts, req.Messages[len(req.Messages)-1].TextContent())
			mu.Unlock()
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "saw turn 1"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "saw turn 1", StopReason: llm.StopReasonEndTurn}, nil
		},
		// Ask 2: record ONLY incremental turns added since Ask 1!
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			mu.Lock()
			seenPrompts = append(seenPrompts, req.Messages[len(req.Messages)-1].TextContent())
			mu.Unlock()
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "saw turn 3 only"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "saw turn 3 only", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	renderer := console.NewRenderer(nil, console.RenderConfig{Color: false, ResultFoldLines: 3})
	workDir := t.TempDir()
	guard, err := pathguard.NewPathGuard([]string{workDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	win, err := New(Config{
		Renderer:          renderer,
		WorkDir:           workDir,
		HostCaps:          []string{"fs", "exec", "env"},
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
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `const big = Array.from({length: 6}, (_, i) => "L" + (i + 1)).join("\n"); big`,
	}, nil)
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	// Ask 1: doro should receive Turn 1 folded identically to screen!
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  "// 总结一下刚才的输出",
	}, nil)
	if err != nil {
		t.Fatalf("ask 1: %v", err)
	}

	// Turn 3: human runs another expression.
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `const nextVal = "FRESH_TURN_DATA"; nextVal`,
	}, nil)
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}

	// Ask 2: doro should receive ONLY Turn 3 (incremental append-only, NOT Turn 1 again!).
	_, err = win.Submit(context.Background(), console.SubmitRequest{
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
	if strings.Contains(p1, "session.show(1)）") {
		t.Fatalf("Ask 1 prompt should not show turn offset suffix when _1 == Turn 1:\n%s", p1)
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
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  "session.show(1)",
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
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
	_, err = win.Submit(context.Background(), console.SubmitRequest{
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
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `({ m: doro.set({ model: 'model-b' }), c: doro.compact(), f: doro.forget(), s: session.set({ fold: 10 }), st: session.status() })`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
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

	_, err = win.Submit(context.Background(), console.SubmitRequest{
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
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `typeof nextVal`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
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
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code: `
			const calls = [
				() => doro.set({ trust: true }),
				() => doro.set({ api_key: 'sk-leak' }),
				() => doro.set({ endpoint: 'https://evil.example' }),
				() => doro.set({ presets: ['coding'] }),
				() => doro.set({ host_caps: ['fs'] }),
				() => doro.set({ model: 'gpt-unconfigured' }),
				() => session.set({ trust: true }),
				() => session.set({ capabilities: ['exec'] }),
				() => session.set({ host_caps: ['fs'] }),
				() => session.set({ workdir: '/' }),
			];
			calls.map(fn => {
				try { fn(); return 'ALLOWED'; } catch (e) { return 'DENIED:' + e.message; }
			})
		`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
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
	emit := func(ev console.WindowEvent) error {
		if ev.Type == console.EventSystemNotice {
			notices = append(notices, ev.Notice)
		}
		return nil
	}

	// First comment-only input emits one-time notice "未配置模型...".
	if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "// 帮我看看"}, emit); err != nil {
		t.Fatalf("first comment err: %v", err)
	}
	// Second comment-only input is a silent no-op.
	if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "/* 第二条注释 */"}, emit); err != nil {
		t.Fatalf("second comment err: %v", err)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "未配置模型") {
		t.Fatalf("expected exactly 1 no-model notice, got %v", notices)
	}

	// `typeof doro` is "undefined" when no model is configured.
	var got any
	_, err = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "typeof doro"}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			got = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil || got != "undefined" {
		t.Fatalf("typeof doro = %#v (err=%v), want undefined", got, err)
	}
}

func TestWindowHostSessionControlAndTUIRunIntegration(t *testing.T) {
	// HostSessionControl without HostBridge OR HostBridge without HostSessionControl must be rejected.
	mgrPlain, err := host.NewManager(host.Config{DisableReaper: true})
	if err != nil {
		t.Fatalf("host.NewManager: %v", err)
	}
	defer mgrPlain.Close()
	if _, err := New(Config{HostSessionControl: mgrPlain.SessionControl(host.SessionKey{Name: "x"})}); err == nil {
		t.Fatalf("expected error when HostSessionControl is set without HostBridge")
	}
	if _, err := New(Config{HostBridge: NewHostBridge(host.SessionKey{Name: "x"}, mode.Options{})}); err == nil {
		t.Fatalf("expected error when HostBridge is set without HostSessionControl")
	}

	// HostBridge + HostSessionControl executes Window directly on host.Manager's live VM.
	key := host.SessionKey{Namespace: "tui", Name: "main"}
	bridge := NewHostBridge(key, mode.Options{})
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}
	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
		ArchiveStore:  store,
	})
	if err != nil {
		t.Fatalf("host.NewManager(bridge): %v", err)
	}
	defer mgr.Close()

	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: t.TempDir()}); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	ctrl := mgr.SessionControl(key)

	// Acquire an unrelated session and run an ephemeral VM on the SAME manager:
	// neither may overwrite or clear `bridge.CurrentSession()`!
	beforeSess := bridge.CurrentSession()
	otherKey := host.SessionKey{Namespace: "mcp", Name: "other"}
	if _, err := mgr.Acquire(context.Background(), otherKey, host.AcquireOptions{CWD: t.TempDir()}); err != nil {
		t.Fatalf("Acquire(other): %v", err)
	}
	if _, err := mgr.RunEphemeral(context.Background(), mode.Request{Code: "1 + 1"}, host.EphemeralOptions{}); err != nil {
		t.Fatalf("RunEphemeral: %v", err)
	}
	if err := mgr.CloseSession(context.Background(), otherKey); err != nil {
		t.Fatalf("CloseSession(other): %v", err)
	}
	if bridge.CurrentSession() != beforeSess || beforeSess.Closed() {
		t.Fatalf("other session / ephemeral VM clobbered HostBridge session slot")
	}

	var outBuf, errBuf bytes.Buffer
	sharedRenderer := console.NewRenderer(&outBuf, console.RenderConfig{Color: false, ResultFoldLines: 10})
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
	if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "const liveVar = 99; liveVar"}, nil); err != nil {
		t.Fatalf("define liveVar: %v", err)
	}
	if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "await session.reset()"}, nil); err != nil {
		t.Fatalf("host session.reset: %v", err)
	}
	st, err := win.sessionStatus()
	if err != nil || st["vm_generation"] != 2 {
		t.Fatalf("expected vm_generation=2 after host reset, got st=%+v err=%v", st, err)
	}
	var afterHostReset any
	_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "typeof liveVar"}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			afterHostReset = ev.ToolResult.Result
		}
		return nil
	})
	if afterHostReset != "undefined" {
		t.Fatalf("liveVar survived host reset: %#v", afterHostReset)
	}

	// Verify HostBridge / HostSessionControl key mismatch is rejected.
	mismatchKey := host.SessionKey{Namespace: "tui", Name: "different"}
	if _, err := mgr.Acquire(context.Background(), mismatchKey, host.AcquireOptions{CWD: t.TempDir()}); err != nil {
		t.Fatalf("Acquire(mismatch): %v", err)
	}
	if _, err := New(Config{
		HostBridge:         bridge,
		HostSessionControl: mgr.SessionControl(mismatchKey),
	}); err == nil {
		t.Fatalf("expected error when HostBridge.Key() != HostSessionControl key")
	}
	_ = mgr.CloseSession(context.Background(), mismatchKey)

	// Verify real end-to-end host.Manager.Archive -> Acquire -> session.restore()
	// captures true `is_const`, handles >64 KiB bindings (no MaxResultBytes loss),
	// and restores user-defined top-level bindings directly into the new live VM!
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `const savedNum = 42; let savedObj = { ok: true }; const hugeSaved = "H".repeat(80000);`,
	}, nil); err != nil {
		t.Fatalf("define vars before archive: %v", err)
	}
	if _, err := mgr.Archive(context.Background(), key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("mgr.Archive: %v", err)
	}
	if _, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{}); err != nil {
		t.Fatalf("mgr.Acquire after archive: %v", err)
	}
	var restoredVal any
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `const arch = await session.archive(); const rep = await session.restore(["savedNum", "savedObj", "hugeSaved"]); const constBinding = (arch.bindings || []).find(b => b.name === "savedNum"); const letBinding = (arch.bindings || []).find(b => b.name === "savedObj"); ({ restored: rep.restored, sum: savedNum + 8, ok: savedObj.ok, hugeLen: hugeSaved.length, numConst: !!(constBinding && constBinding.is_const), objConst: !!(letBinding && letBinding.is_const) })`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			restoredVal = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("session.restore end-to-end: %v", err)
	}
	rm, ok := restoredVal.(map[string]any)
	if !ok || rm["sum"] != int64(50) || rm["ok"] != true || rm["hugeLen"] != int64(80000) ||
		rm["numConst"] != true || rm["objConst"] != false {
		t.Fatalf("expected restored top-level bindings (sum=50, ok=true, hugeLen=80000, numConst=true, objConst=false), got %#v", restoredVal)
	}

	// Verify exit(7) under HostBridge detaches win1 without closing/deleting the Host
	// logical session (SessionClosed=false), calling win.Close() on the exited win1
	// does NOT kill win2's live VM, and concurrent second attach while win2 is open fails!
	outExit, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `exit(7)`}, nil)
	if err != nil || !outExit.Exit || outExit.ExitCode != 7 || outExit.SessionClosed {
		t.Fatalf("HostBridge exit(7) failed: out=%+v err=%v", outExit, err)
	}
	checkHelp := func(attached bool) {
		t.Helper()
		s := bridge.CurrentSession()
		if s == nil {
			t.Fatal("missing live VM")
		}
		got, err := s.Submit(t.Context(), mode.Request{Code: `
			dir().includes("session") === inputs.attached &&
			help("session").includes("session.show(n)") === inputs.attached &&
			help(session).includes("session.show(n)") === inputs.attached &&
			help(session.show).includes("logs_dropped") === inputs.attached
		`, Inputs: map[string]any{"attached": attached}})
		if err != nil || got.Value != true {
			t.Fatalf("session help attached=%t: %+v, %v", attached, got, err)
		}
	}
	checkHelp(false)
	win2, err := New(Config{
		HostBridge:         bridge,
		HostSessionControl: ctrl,
	})
	if err != nil {
		t.Fatalf("re-attach win2 after exit(7) failed: %v", err)
	}
	defer win2.Close()
	checkHelp(true)

	// Closing already-exited win1 must NOT kill win2's shared live VM.
	_ = win.Close()
	// Attempting to attach a third active window while win2 is open must fail with ErrBusy.
	if _, err := New(Config{HostBridge: bridge, HostSessionControl: ctrl}); !errors.Is(err, mode.ErrBusy) {
		t.Fatalf("expected ErrBusy attaching second concurrent window to HostBridge, got %v", err)
	}

	var reattachVal any
	_, err = win2.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `({ num: savedNum, state: session.status().state, userName: user.name })`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			reattachVal = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("win2.Submit after re-attach failed: %v", err)
	}
	r2, ok := reattachVal.(map[string]any)
	if !ok || r2["num"] != int64(42) || r2["state"] != "hot" || r2["userName"] != "user" {
		t.Fatalf("unexpected win2 re-attach state: %#v", reattachVal)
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
		HostCaps:          []string{"fs", "exec", "env"},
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
	_, err = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `await doro.ask("check cycle")`}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.Actor == "user" {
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
	var emittedAskEvents []console.WindowEvent
	winSec, err := New(Config{
		Agent: &DoroConfig{Client: secretMock, Model: "m1"},
		UserAsker: JSONEventUserAsker(
			func(ev console.WindowEvent) error {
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
	_, err = winSec.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `await doro.ask("need secret")`}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.Actor == "user" {
			secOut = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit secret ask: %v", err)
	}
	if !strings.Contains(secOut.(string), "protected secret input is unavailable") {
		t.Fatalf("expected ErrSecretInputUnavailable message, got: %v", secOut)
	}
	if len(emittedAskEvents) != 0 {
		t.Fatalf("rejected secret ask must not emit prompt event, got: %+v", emittedAskEvents)
	}

	// Verify frozen globals, snake_case status fields, and zero-value numeric fields present in doro.status().
	var meta any
	_, err = win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `({ frozen: Object.isFrozen(session) && Object.isFrozen(user) && Object.isFrozen(doro), doroStatus: doro.status(), userKind: user.status().kind, sessStatus: session.status(), hasSave: typeof session.save })`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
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
	ss := m["sessStatus"].(map[string]any)
	if _, hasLegacyPresets := ss["presets"]; hasLegacyPresets {
		t.Fatalf("session.status() should not expose legacy presets: %+v", ss)
	}
	if _, hasDupCaps := ss["capabilities"]; hasDupCaps {
		t.Fatalf("session.status() should not expose duplicate capabilities: %+v", ss)
	}
	if gotCaps, ok := ss["host_caps"].([]any); !ok || len(gotCaps) != 3 {
		t.Fatalf("session.status().host_caps = %#v, want [fs exec env]", ss["host_caps"])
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
		guard, err := pathguard.NewPathGuard([]string{workDir}, true, pathguard.PathGuardConfig{})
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
		_, err = win.Submit(context.Background(), console.SubmitRequest{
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
		}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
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
		var secondAskPrompt string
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
				secondAskPrompt = req.Messages[len(req.Messages)-1].TextContent()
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

		if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "// forget yourself"}, nil); err != nil {
			t.Fatalf("ask 1: %v", err)
		}
		if win.Doro().Status().ContextMessages != 0 {
			t.Fatalf("expected 0 history messages after mid-ask doro.forget(), got %d", win.Doro().Status().ContextMessages)
		}
		if _, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "// fresh ask"}, nil); err != nil {
			t.Fatalf("ask 2: %v", err)
		}
		if secondAskHistoryLen != 1 {
			t.Fatalf("expected fresh ask to have only 1 message (no stale history), got %d", secondAskHistoryLen)
		}
		if strings.Contains(secondAskPrompt, "doro.forget()") {
			t.Fatalf("mid-ask doro.forget() turn must NOT be replayed into next ask:\n%s", secondAskPrompt)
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
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "// partial fail"}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.Actor == "user" {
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
		// Includes multi-statement Map & >64KiB replies to verify native #76 live `_n` handling!
		answers := []string{"sharedObj", "const mm = new Map([['k', 7]]); mm", "undefined", `const ss = "x".repeat(70000); ss`}
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "tc-live",
					Name:      agent.DefaultToolName,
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

		// Setup sharedObj + a multi-statement >64KiB expression (triggers Preview)
		// and verify native `_<VMSeq>` retains the full live 70,000-byte string!
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `const sharedObj = { tag: "live" };`}, nil)
		var bigVMIdx int
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `const bigMulti = "Z".repeat(70000); bigMulti`}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.TurnIndex > 0 {
				bigVMIdx = ev.TurnIndex
			}
			return nil
		})

		var previewCheck any
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: fmt.Sprintf("_%d.length", bigVMIdx)}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
				previewCheck = ev.ToolResult.Result
			}
			return nil
		})
		if previewCheck != int64(70000) {
			t.Fatalf("expected live _%d.length == 70000 even for multi-statement Preview, got %#v", bigVMIdx, previewCheck)
		}

		// User assigns `_ = 123`; subsequent turns must NOT overwrite `_`.
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `_ = 123`}, nil)
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `999`}, nil)
		var underVal any
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `_`}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
				underVal = ev.ToolResult.Result
			}
			return nil
		})
		if underVal != int64(123) {
			t.Fatalf("user-assigned `_` was overwritten: got %#v, want 123", underVal)
		}

		// Verify live object reference, Map, real JS undefined, and 70000-byte string across user.ask!
		var liveStream strings.Builder
		liveSubmit, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `// check live ask`}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventTextDelta {
				liveStream.WriteString(ev.Text)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("live ask Submit failed: %v", err)
		}
		liveRec, ok := win.Record().Get(int64(liveSubmit.TurnIndex))
		if !ok || !liveRec.HasResult {
			t.Fatalf("missing recorded live ask turn: ok=%v rec=%+v", ok, liveRec)
		}
		s, _ := liveRec.Result.(string)
		if s != liveStream.String() || !strings.Contains(s, `"sameRef":true`) || !strings.Contains(s, `"mapVal":true`) ||
			!strings.Contains(s, `"isUndef":true`) || !strings.Contains(s, `"bigLen":70000`) {
			t.Fatalf("live JS user.ask check failed: record=%q streamed=%q", s, liveStream.String())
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
				return "", console.ErrInterrupted
			}),
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		var status string
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `// ask me`}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.Actor == "user" {
				status = ev.ToolResult.Status
			}
			return nil
		})
		if status != string(mode.StatusInterrupted) && status != string(mode.StatusCanceled) {
			t.Fatalf("expected interrupted/canceled status on nested Ctrl+C, got %q", status)
		}
		var swallowed any
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `typeof globalThis.swallowedCtrlC`}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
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

		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `const beforeHard = 77; beforeHard`}, nil)
		if err := win.HardInterrupt(); err != nil {
			t.Fatalf("HardInterrupt: %v", err)
		}
		// Next turn must rebuild a fresh VM (`vm_generation == 2`) cleanly rather than failing permanently.
		var got any
		_, err = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `({ prev: typeof beforeHard, gen: session.status().vm_generation })`}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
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
		outClose, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `await session.close()`}, nil)
		if err != nil || !outClose.Exit || !outClose.SessionClosed {
			t.Fatalf("expected Exit=true SessionClosed=true from session.close(), got %+v err=%v", outClose, err)
		}
		outAfter, errAfter := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `1 + 1`}, nil)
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
		if _, err := winStrict.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "//   "}, nil); err != nil {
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

		// Verify explicit JS `await doro.ask(...)` outer turn is NOT replayed in next ask.
		var explicitPrompts []string
		explicitMock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				explicitPrompts = append(explicitPrompts, req.Messages[len(req.Messages)-1].TextContent())
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "FIRST_ANS"})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: "FIRST_ANS", StopReason: llm.StopReasonEndTurn}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				explicitPrompts = append(explicitPrompts, req.Messages[len(req.Messages)-1].TextContent())
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "SECOND_ANS"})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: "SECOND_ANS", StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		winDedup, err := New(Config{Agent: &DoroConfig{Client: explicitMock, Model: "m1"}})
		if err != nil {
			t.Fatalf("window.New(dedup): %v", err)
		}
		defer winDedup.Close()
		_, _ = winDedup.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `await doro.ask("EXPLICIT_FIRST_Q")`}, nil)
		_, _ = winDedup.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `await doro.ask("EXPLICIT_SECOND_Q")`}, nil)
		if len(explicitPrompts) != 2 {
			t.Fatalf("expected 2 prompts, got %d", len(explicitPrompts))
		}
		if strings.Contains(explicitPrompts[1], "EXPLICIT_FIRST_Q") || strings.Contains(explicitPrompts[1], "FIRST_ANS") {
			t.Fatalf("explicit JS doro.ask outer turn was replayed in 2nd ask:\n%s", explicitPrompts[1])
		}
	})

	t.Run("public_record_strict_ascending_order_and_user_ask_eval_error_propagates", func(t *testing.T) {
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "tc-err-ask",
					Name:      agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"let caught = ''; try { await user.ask('bad expr?'); } catch (e) { caught = 'ERR:' + e.message; } caught"}`),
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
				return "nonExistentVar.boom", nil
			}),
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		var streamedReply strings.Builder
		out, err := win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "// trigger bad reply"}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventTextDelta {
				streamedReply.WriteString(ev.Text)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		rec, ok := win.Record().Get(int64(out.TurnIndex))
		if !ok || !rec.HasResult {
			t.Fatalf("missing outer turn result in PublicRecord: ok=%v rec=%+v", ok, rec)
		}
		ans, _ := rec.Result.(string)
		if !strings.Contains(ans, "ERR:") || !strings.Contains(streamedReply.String(), "ERR:") {
			t.Fatalf("expected user.ask reply ReferenceError to reject promise instead of undefined, got record=%q streamed=%q", ans, streamedReply.String())
		}

		// PublicRecord must be strictly sorted by ascending TurnSeq (outer turn 1 BEFORE nested turn 2 & 3).
		hist := win.Record().History(0)
		if len(hist) < 3 {
			t.Fatalf("expected >=3 recorded turns, got %d", len(hist))
		}
		for i := 1; i < len(hist); i++ {
			if hist[i].TurnSeq <= hist[i-1].TurnSeq {
				t.Fatalf("PublicRecord out of order: %+v", hist)
			}
		}
		if hist[0].Actor != "user" || !hist[0].IsCommentOnly {
			t.Fatalf("expected outer human comment turn first in sorted history, got %+v", hist[0])
		}
	})

	t.Run("const_and_let_underscore_regex_leading_comment_and_direct_go_ask_large_reply", func(t *testing.T) {
		bigReply := strings.Repeat("A", 70000)
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: bigReply})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: bigReply, StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		win, err := New(Config{Agent: &DoroConfig{Client: mock, Model: "m1"}})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		// 1. User declares `const _ = 55`: subsequent single expressions must NOT throw TypeError!
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `const _ = 55;`}, nil)
		var v1 any
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `1 + 2`}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
				if ev.ToolResult.IsError {
					t.Errorf("unexpected error after const _: %+v", ev.ToolResult.Error)
				}
				v1 = ev.ToolResult.Result
			}
			return nil
		})
		if v1 != int64(3) {
			t.Fatalf("1 + 2 after const _ = %#v, want 3", v1)
		}
		var underVal any
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `_`}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
				underVal = ev.ToolResult.Result
			}
			return nil
		})
		if underVal != int64(55) {
			t.Fatalf("const _ was modified: got %#v, want 55", underVal)
		}

		// 2. Leading block comment before declaration and regex with `//` execute cleanly.
		var reVal any
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `/* c */ const rx = /a\/\/b/; rx.test("a//b")`}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
				reVal = ev.ToolResult.Result
			}
			return nil
		})
		if reVal != true {
			t.Fatalf("leading comment + regex failed: %#v", reVal)
		}

		// 3. Direct Go win.Doro().Ask works after HardInterrupt AND returns full >64KiB reply untruncated.
		_ = win.HardInterrupt()
		gotReply, err := win.Doro().Ask(context.Background(), "send big text")
		if err != nil {
			t.Fatalf("Go Doro().Ask after HardInterrupt failed: %v", err)
		}
		if s, ok := gotReply.(string); !ok || len(s) != 70000 {
			t.Fatalf("expected full 70000-byte reply from Go Ask, got len=%d ok=%v", len(s), ok)
		}
	})

	t.Run("max_steps_stop_with_partial_text_fails_and_direct_session_reset_does_not_leak", func(t *testing.T) {
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "tc-step1",
					Name:      agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"1 + 1"}`),
				}
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "partial step 1 text"})
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{Content: "partial step 1 text", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
		)
		win, err := New(Config{
			Agent: &DoroConfig{Client: mock, Model: "m1", MaxSteps: 1},
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		var isErr bool
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "// exceed max steps"}, func(ev console.WindowEvent) error {
			if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.Actor == "user" {
				isErr = ev.ToolResult.IsError
			}
			return nil
		})
		if !isErr {
			t.Fatalf("expected MaxSteps stop with partial FinalText to fail doro.ask")
		}

		// Direct win.Session().Submit calling session.reset() must execute immediately
		// via OnTurnEvent rather than leaking into the next unrelated Window.Submit.
		_, err = win.Session().Submit(context.Background(), mode.Request{Actor: "user", Code: `await session.reset()`})
		if err != nil {
			t.Fatalf("direct Session().Submit(reset): %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			st, _ := win.sessionStatus()
			if st["vm_generation"] == 2 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		st, _ := win.sessionStatus()
		if st["vm_generation"] != 2 {
			t.Fatalf("direct Session().Submit(reset) did not trigger post-turn reset: %+v", st)
		}

		// Also verify injected colored Renderer respects NO_COLOR=1 and stays locked off even after session.set({ color: true }).
		r := console.NewRenderer(nil, console.RenderConfig{Color: true})
		ui := tui.New(tui.Config{
			Renderer:  r,
			LookupEnv: func(k string) (string, bool) { return "1", k == "NO_COLOR" },
		})
		if ui.ColorEnabled() || r.ColorEnabled() {
			t.Fatalf("expected NO_COLOR=1 to disable color even with injected Renderer")
		}
		r.SetColor(true)
		if ui.ColorEnabled() || r.ColorEnabled() {
			t.Fatalf("expected NO_COLOR lock to prevent re-enabling color via session.set({ color: true })")
		}
	})

	t.Run("exit_builtin_sync_reset_deterministic_fold_and_unique_comment_reply_seq", func(t *testing.T) {
		// 1. Nested comment reply TurnSeq never collides with outer/nested turns.
		mock := llm.NewMockClient(
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "tc-cseq",
					Name:      agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"await user.ask('ok?')"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
				return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "done"})
				_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
				return llm.Response{Content: "done", StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		win, err := New(Config{
			Agent: &DoroConfig{Client: mock, Model: "m1"},
			UserAsker: TUIUserAsker(func(_ context.Context, _ int, _ string, _ bool) (string, error) {
				return "// 是的", nil
			}),
		})
		if err != nil {
			t.Fatalf("window.New: %v", err)
		}
		defer win.Close()

		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `1 + 1`}, nil)
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `// check`}, nil)
		hist := win.Record().History(0)
		seen := make(map[int64]bool)
		for i, h := range hist {
			if seen[h.TurnSeq] {
				t.Fatalf("duplicate TurnSeq %d in PublicRecord: %+v", h.TurnSeq, hist)
			}
			seen[h.TurnSeq] = true
			if i > 0 && h.TurnSeq <= hist[i-1].TurnSeq {
				t.Fatalf("non-ascending TurnSeq in PublicRecord: %+v", hist)
			}
		}

		// 2. Deterministic session.set({ fold, result_fold }) precedence.
		for i := 0; i < 10; i++ {
			outMap, err := win.setSessionDisplaySettings(map[string]any{"fold": 10, "result_fold": 3})
			if err != nil || outMap["agent_code_fold"] != 10 || outMap["result_fold"] != 3 {
				t.Fatalf("non-deterministic session.set({fold, result_fold}): %+v err=%v", outMap, err)
			}
		}

		// 3. Un-awaited session.reset() schedules synchronously before turn ends.
		_, _ = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: `const tempBeforeSyncReset = 1; session.reset();`}, nil)
		st, _ := win.sessionStatus()
		if st["vm_generation"] != 2 {
			t.Fatalf("un-awaited session.reset() did not increment vm_generation: %+v", st)
		}

		// 4. Built-in `exit(7)` exits tui.Run cleanly with Exited()==true and LastExitCode()==7.
		var exitOutBuf, exitErrBuf bytes.Buffer
		uiExit := tui.New(tui.Config{
			Stdin:     strings.NewReader("exit(7)\n1 + 1\n"),
			Stdout:    &exitOutBuf,
			Stderr:    &exitErrBuf,
			PlainMode: true,
			Backend:   win,
		})
		if err := uiExit.Run(context.Background()); err != nil {
			t.Fatalf("uiExit.Run: %v", err)
		}
		if !uiExit.Exited() || uiExit.LastExitCode() != 7 {
			t.Fatalf("expected TUI Exited()=true LastExitCode()=7, got exited=%v code=%d", uiExit.Exited(), uiExit.LastExitCode())
		}
	})
}

func TestWindowExecuteAgentTool_IndexAndVMGenerationAcrossReset(t *testing.T) {
	win, err := New(Config{
		ModeOptions: mode.Options{MaxResultBytes: 128},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// Turn 1: live VM gen 1, positive Index.
	r1, err := win.ExecuteAgentTool(context.Background(), agent.ExecRequest{
		CallID:   "c1",
		ToolName: agent.DefaultToolName,
		Code:     "'x'.repeat(200)",
	})
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if r1.Index <= 0 || r1.VMGeneration != 1 || !r1.Truncated || r1.SessionRebuilt {
		t.Fatalf("turn 1 unexpected metadata: %+v", r1)
	}

	// Turn 2: session.reset() rebuilds VM -> SessionRebuilt=true, Index cleared to 0, VMGeneration=2.
	r2, err := win.ExecuteAgentTool(context.Background(), agent.ExecRequest{
		CallID:   "c2",
		ToolName: agent.DefaultToolName,
		Code:     "session.reset(); 'y'.repeat(200)",
	})
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if !r2.SessionRebuilt || r2.Index != 0 || r2.VMGeneration != 2 {
		t.Fatalf("turn 2 after reset unexpected metadata: %+v", r2)
	}

	// Turn 3: the new VM must not reuse _1 from before the reset.
	r3, err := win.ExecuteAgentTool(context.Background(), agent.ExecRequest{
		CallID:   "c3",
		ToolName: agent.DefaultToolName,
		Code:     "123",
	})
	if err != nil {
		t.Fatalf("turn 3 failed: %v", err)
	}
	if r3.Index != 3 || r3.VMGeneration != 2 || r3.SessionRebuilt {
		t.Fatalf("turn 3 unexpected metadata: %+v", r3)
	}
	r4, err := win.ExecuteAgentTool(t.Context(), agent.ExecRequest{
		CallID: "c4", ToolName: agent.DefaultToolName,
		Code: `[typeof _1,typeof _2,_3].join("|")`,
	})
	if err != nil || r4.Value != "undefined|undefined|123" || r4.Index != 4 {
		t.Fatalf("live bindings after reset: %+v, %v", r4, err)
	}
}

func TestNestedDoroAsk_PendingResetSuppressesTurnRefHint(t *testing.T) {
	var seenFeedback string
	mock := llm.NewMockClient(
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "nested-reset",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"const big = Array.from({length: 200}, (_, i) => i); session.reset(); big"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			if tr := last.ToolResult(); tr != nil {
				seenFeedback = tr.Content
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "reset scheduled"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "reset scheduled", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	win, err := New(Config{
		ModeOptions: mode.Options{MaxResultBytes: 64},
		Agent:       &DoroConfig{Client: mock, Model: "m1"},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	var toolEv *agent.ToolCallResultEvent
	_, err = win.Submit(context.Background(), console.SubmitRequest{Actor: "user", Code: "// run reset"}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.ToolResult.CallID == "nested-reset" {
			cp := *ev.ToolResult
			toolEv = &cp
		}
		return nil
	})
	if err != nil {
		t.Fatalf("win.Submit: %v", err)
	}
	if toolEv == nil {
		t.Fatalf("missing tool_call_result event for nested-reset")
	}
	if toolEv.Index != 0 || !toolEv.SessionRebuilt || toolEv.VMGeneration != 0 {
		t.Fatalf("expected Index=0 SessionRebuilt=true VMGeneration=0 when session.reset() scheduled inside nested ask, got %+v", toolEv)
	}
	if strings.Contains(seenFeedback, "Slice or filter") || strings.Contains(seenFeedback, "retained in _") {
		t.Fatalf("feedback must not emit _n slicing hint when session.reset() is pending, got %s", seenFeedback)
	}
}

func TestCommentOnlyDoroAsk_SuppressesDuplicateResultAndEmitsErrors(t *testing.T) {
	mock := llm.NewMockClient(
		// 1. Successful comment-only ask: streams answer via EventTextDelta.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "UNIQUE_FINAL_ANSWER_42"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "UNIQUE_FINAL_ANSWER_42", StopReason: llm.StopReasonEndTurn}, nil
		},
		// 2. Failing comment-only ask: returns a stream error.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			return llm.Response{}, errors.New("upstream model failure")
		},
		// 3. Explicit JS `await doro.ask(...)` (not comment-only): still emits EventToolCallResult.
		func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "EXPLICIT_JS_REPLY"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "EXPLICIT_JS_REPLY", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	win, err := New(Config{
		Agent: &DoroConfig{Client: mock, Model: "mock-model"},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	// 1. Successful comment-only ask must render the final answer ONCE in both TUI and Plain consumers,
	//    while still recording the result in PublicRecord and binding `_` in the VM.
	var tuiBuf, plainOut, plainErr bytes.Buffer
	tuiCons := tui.NewTUIConsumer(console.NewRenderer(&tuiBuf, console.RenderConfig{Color: false}))
	plainCons := tui.NewPlainConsumer(&plainOut, &plainErr, console.RenderConfig{Color: false})

	var outerResultEvents int
	out1, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  "// tell me the answer",
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.Actor == "user" && ev.FloorDepth == 0 {
			outerResultEvents++
		}
		_ = tuiCons.Consume(ev)
		_ = plainCons.Consume(ev)
		return nil
	})
	if err != nil {
		t.Fatalf("comment-only Submit failed: %v", err)
	}
	if outerResultEvents != 0 {
		t.Fatalf("expected 0 outer EventToolCallResult events on successful comment-only ask, got %d", outerResultEvents)
	}
	if got := strings.Count(tuiBuf.String(), "UNIQUE_FINAL_ANSWER_42"); got != 1 {
		t.Fatalf("TUIConsumer printed final answer %d times (want 1):\n%s", got, tuiBuf.String())
	}
	if got := strings.Count(plainOut.String(), "UNIQUE_FINAL_ANSWER_42"); got != 1 {
		t.Fatalf("PlainConsumer printed final answer %d times (want 1):\n%s", got, plainOut.String())
	}

	rec1, ok := win.Record().Get(int64(out1.TurnIndex))
	if !ok || !rec1.HasResult || rec1.Result != "UNIQUE_FINAL_ANSWER_42" || !rec1.IsCommentOnly {
		t.Fatalf("PublicRecord missing comment-only turn result: ok=%v rec=%+v", ok, rec1)
	}

	var underscoreVal any
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  "_",
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			underscoreVal = ev.ToolResult.Result
		}
		return nil
	}); err != nil {
		t.Fatalf("check _ failed: %v", err)
	}
	if underscoreVal != "UNIQUE_FINAL_ANSWER_42" {
		t.Fatalf("expected _ to hold %q, got %#v", "UNIQUE_FINAL_ANSWER_42", underscoreVal)
	}

	// 2. Failing comment-only ask MUST still emit EventToolCallResult with error details.
	var sawErrorEvent bool
	var errMsg string
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  "// trigger error",
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.Actor == "user" && ev.FloorDepth == 0 && ev.ToolResult != nil {
			sawErrorEvent = ev.ToolResult.IsError
			if ev.ToolResult.Error != nil {
				errMsg = ev.ToolResult.Error.Message
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("failing comment-only Submit returned unexpected transport error: %v", err)
	}
	if !sawErrorEvent || !strings.Contains(errMsg, "upstream model failure") {
		t.Fatalf("expected failing comment-only ask to emit error EventToolCallResult, got saw=%v msg=%q", sawErrorEvent, errMsg)
	}

	// 3. Explicit JS `await doro.ask(...)` (non-comment-only) still emits EventToolCallResult.
	var explicitVal any
	if _, err := win.Submit(context.Background(), console.SubmitRequest{
		Actor: "user",
		Code:  `await doro.ask("explicit call")`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.Actor == "user" && ev.FloorDepth == 0 && ev.ToolResult != nil && ev.ToolResult.HasResult {
			explicitVal = ev.ToolResult.Result
		}
		return nil
	}); err != nil {
		t.Fatalf("explicit doro.ask Submit failed: %v", err)
	}
	if explicitVal != "EXPLICIT_JS_REPLY" {
		t.Fatalf("explicit JS doro.ask EventToolCallResult = %#v, want %q", explicitVal, "EXPLICIT_JS_REPLY")
	}
}

func TestExportJS_NestedTurnsCommentedAuditAndReplayable(t *testing.T) {
	rec := NewPublicRecord(nil)
	rec.Append(PublicTurn{
		TurnSeq:    1,
		Actor:      "user",
		FloorDepth: 0,
		Code:       "const base = 10;",
		IsHuman:    true,
		Status:     mode.StatusCompleted,
	})
	rec.Append(PublicTurn{
		TurnSeq:       2,
		Actor:         "user",
		FloorDepth:    0,
		Code:          "// double base and confirm",
		CommentText:   "double base and confirm",
		IsHuman:       true,
		IsCommentOnly: true,
		Status:        mode.StatusCompleted,
		HasResult:     true,
		Result:        "done",
	})
	rec.Append(PublicTurn{
		TurnSeq:    3,
		Actor:      "doro",
		FloorDepth: 1,
		Code:       "const doubled = base * 2;\nawait user.ask('ok?');\rlineWithCR\u2028andLS\nreturn doubled;",
		IsHuman:    false,
		Status:     mode.StatusCompleted,
		HasResult:  true,
		Result:     20,
	})
	rec.Append(PublicTurn{
		TurnSeq:       4,
		Actor:         "user",
		FloorDepth:    2,
		Code:          "// yes proceed",
		CommentText:   "yes proceed",
		IsHuman:       true,
		IsCommentOnly: true,
		Status:        mode.StatusCompleted,
		HasResult:     true,
		Result:        "yes proceed",
	})
	rec.Append(PublicTurn{
		TurnSeq:    5,
		Actor:      "user",
		FloorDepth: 0,
		Code:       "const after = base + 5;\nafter",
		IsHuman:    true,
		Status:     mode.StatusCompleted,
		HasResult:  true,
		Result:     15,
	})

	exported := rec.ExportJS()

	// Top-level human turns remain executable.
	for _, want := range []string{
		"\nconst base = 10;\n",
		"\nawait doro.ask(\"double base and confirm\");\n",
		"\nconst after = base + 5;\nafter\n",
	} {
		if !strings.Contains(exported, want) {
			t.Fatalf("ExportJS missing top-level executable code %q:\n%s", want, exported)
		}
	}

	// Nested Agent code is commented out (never emitted as bare executable top-level `return`).
	for _, want := range []string{
		"// const doubled = base * 2;\n",
		"// return doubled;\n",
		"// // yes proceed\n",
	} {
		if !strings.Contains(exported, want) {
			t.Fatalf("ExportJS missing commented nested audit line %q:\n%s", want, exported)
		}
	}
	if strings.Contains(exported, "\nreturn doubled;") {
		t.Fatalf("ExportJS emitted nested Agent return as executable top-level JS:\n%s", exported)
	}
	if strings.Contains(exported, `await doro.ask("yes proceed");`) {
		t.Fatalf("ExportJS erroneously rewrote nested user.ask comment reply into await doro.ask:\n%s", exported)
	}
	if strings.ContainsAny(exported, "\r\u2028\u2029") {
		t.Fatalf("ExportJS failed to sanitize line terminators in nested block:\n%q", exported)
	}

	// Replay the exported script end-to-end in a fresh mode.Session with a stubbed doro.ask:
	// it must NOT abort at the commented-out nested `return doubled;` and must evaluate `after === 15`.
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	var asked []string
	if _, err := sess.Submit(context.Background(), mode.Request{
		Code: `globalThis.doro = { ask: async (q) => { globalThis.__asked = (globalThis.__asked || []).concat([q]); return "stubbed"; } };`,
	}); err != nil {
		t.Fatalf("setup stub doro: %v", err)
	}
	res, err := sess.Submit(context.Background(), mode.Request{
		Code: exported,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("replay ExportJS failed: res=%+v err=%v\nexported:\n%s", res, err, exported)
	}
	if !res.HasResult || res.Value != int64(15) {
		t.Fatalf("replay ExportJS final value = %#v (hasResult=%v), want 15\nexported:\n%s", res.Value, res.HasResult, exported)
	}
	askedRes, err := sess.Submit(context.Background(), mode.Request{Code: `globalThis.__asked`})
	if err != nil {
		t.Fatalf("check __asked: %v", err)
	}
	if rawList, ok := askedRes.Value.([]any); ok {
		for _, item := range rawList {
			if s, ok := item.(string); ok {
				asked = append(asked, s)
			}
		}
	}
	if len(asked) != 1 || asked[0] != "double base and confirm" {
		t.Fatalf("replay asked = %v, want [\"double base and confirm\"]", asked)
	}
}

func TestHostBridgeRestoreSlotsPreservesConstMutability(t *testing.T) {
	key := host.SessionKey{Namespace: "test", Name: "const-restore"}
	bridge := NewHostBridge(key, mode.Options{})
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}
	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
		ArchiveStore:  store,
	})
	if err != nil {
		t.Fatalf("host.NewManager: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()
	if _, err := mgr.Acquire(ctx, key, host.AcquireOptions{CWD: t.TempDir()}); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	ctrl := mgr.SessionControl(key)
	win, err := New(Config{
		HostBridge:         bridge,
		HostSessionControl: ctrl,
		UserAsker:          UnattendedUserAsker("test"),
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer win.Close()

	if _, err := win.Submit(ctx, console.SubmitRequest{
		Actor: "user",
		Code:  `const fixedVal = 42; let mutableVal = 10; ({ fixedVal, mutableVal })`,
	}, nil); err != nil {
		t.Fatalf("define bindings: %v", err)
	}

	if _, err := mgr.Archive(ctx, key, host.ArchiveReasonManual); err != nil {
		t.Fatalf("mgr.Archive: %v", err)
	}
	if _, err := mgr.Acquire(ctx, key, host.AcquireOptions{}); err != nil {
		t.Fatalf("mgr.Acquire after archive: %v", err)
	}
	if _, err := win.Submit(ctx, console.SubmitRequest{
		Actor: "user",
		Code:  `await session.restore(["fixedVal", "mutableVal"])`,
	}, nil); err != nil {
		t.Fatalf("restore: %v", err)
	}

	var got map[string]any
	if _, err := win.Submit(ctx, console.SubmitRequest{
		Actor: "user",
		Code: `
let constReassignErr = "";
try {
  fixedVal = 99;
} catch (e) {
  constReassignErr = e && e.name ? e.name + ": " + e.message : String(e);
}
mutableVal = 20;
({ fixedVal, mutableVal, constReassignErr })
`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			if m, ok := ev.ToolResult.Result.(map[string]any); ok {
				got = m
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("verify restored mutability: %v", err)
	}

	if got == nil {
		t.Fatalf("expected object result from mutability check")
	}
	if got["fixedVal"] != int64(42) || got["mutableVal"] != int64(20) {
		t.Fatalf("unexpected values after restore: %+v", got)
	}
	errStr, _ := got["constReassignErr"].(string)
	if !strings.Contains(errStr, "TypeError") {
		t.Fatalf("expected TypeError when reassigning restored const binding, got %q (result=%+v)", errStr, got)
	}
}
