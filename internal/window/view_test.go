package window_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/window"
)

func TestViewHostAbsentByDefault(t *testing.T) {
	w, err := window.New(window.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	var res any
	_, err = w.Submit(context.Background(), console.SubmitRequest{
		Code: `({ show: typeof show_view, ask: typeof ask_view })`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			res = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m, ok := res.(map[string]any)
	if !ok || m["show"] != "undefined" || m["ask"] != "undefined" {
		t.Fatalf("expected globals absent without ViewHost, got %#v", res)
	}
}

func TestShowViewAndAskViewHumanJS(t *testing.T) {
	asks := make(chan *window.ViewPrompt, 2)
	var shown []window.ViewRequest
	host := window.PromptViewHost(func(_ context.Context, req window.ViewRequest) (any, error) {
		shown = append(shown, req)
		return map[string]any{"id": req.RequestID, "title": req.Title, "shown": true}, nil
	}, asks)

	w, err := window.New(window.Config{ViewHost: host})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Answer ask_view asynchronously; verify double reply and wrong submission fail.
	go func() {
		p := <-asks
		if p.Request.Title != "部署配置" || !p.Request.Blocking || p.Request.FromActor != "user" {
			t.Errorf("unexpected ask_view request: %+v", p.Request)
		}
		wrongSub := p.Request.Submission
		wrongSub.Number++
		if p.Reply(wrongSub, map[string]any{"bad": true}) {
			t.Errorf("wrong submission should be rejected")
		}
		if !p.Reply(p.Request.Submission, map[string]any{
			"id":     p.Request.RequestID,
			"action": "submit",
			"values": map[string]any{"env": "prod", "replicas": 3, "dryRun": false},
		}) {
			t.Errorf("first reply should succeed")
		}
		if p.Reply(p.Request.Submission, map[string]any{"dup": true}) {
			t.Errorf("second reply should be rejected")
		}
		if p.Cancel(p.Request.Submission, window.ErrViewCancelled) {
			t.Errorf("cancel after reply should be rejected")
		}
	}()

	var got any
	_, err = w.Submit(context.Background(), console.SubmitRequest{
		Code: `
			const card = show_view({ title: "状态", view: { type: "metric", label: "QPS", value: 120 } });
			const ans = await ask_view({ title: "部署配置", view: { type: "submit", id: "submit" } });
			({ shown: card.shown, env: ans.values.env, doubled: ans.values.replicas * 2, dryRun: ans.values.dryRun })
		`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.FloorDepth == 0 {
			got = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(shown) != 1 || shown[0].Title != "状态" || shown[0].Blocking {
		t.Fatalf("unexpected show_view calls: %+v", shown)
	}
	m, ok := got.(map[string]any)
	if !ok || m["shown"] != true || m["env"] != "prod" || (m["doubled"] != int64(6) && m["doubled"] != float64(6)) || m["dryRun"] != false {
		t.Fatalf("unexpected JS result: %#v", got)
	}
}

func TestAskViewCancelAndTimeout(t *testing.T) {
	asks := make(chan *window.ViewPrompt, 4)
	host := window.PromptViewHost(func(_ context.Context, req window.ViewRequest) (any, error) {
		return map[string]any{"id": req.RequestID, "shown": true}, nil
	}, asks)

	w, err := window.New(window.Config{ViewHost: host})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Cancel path: catchable JS error, then next turn works.
	go func() {
		p := <-asks
		if !p.Cancel(p.Request.Submission, window.ErrViewCancelled) {
			t.Errorf("cancel failed")
		}
		if p.Reply(p.Request.Submission, map[string]any{"late": true}) {
			t.Errorf("late reply after cancel should fail")
		}
	}()

	var cancelMsg any
	_, err = w.Submit(context.Background(), console.SubmitRequest{
		Code: `let cancelRes = ""; try { await ask_view("取消测试", { type: "submit", id: "s" }); cancelRes = "ok"; } catch (e) { cancelRes = String(e); } cancelRes`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			cancelMsg = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil || !strings.Contains(cancelMsg.(string), "cancelled") {
		t.Fatalf("cancel result=%#v err=%v", cancelMsg, err)
	}

	// Timeout path: deadline expires, prompt closes, late reply rejected.
	timeoutDone := make(chan *window.ViewPrompt, 1)
	go func() {
		p := <-asks
		<-p.Done()
		timeoutDone <- p
	}()

	var timeoutMsg any
	_, err = w.Submit(context.Background(), console.SubmitRequest{
		Code: `let timeoutRes = ""; try { await ask_view({ title: "超时测试", view: { type: "submit", id: "s" }, timeoutMs: 40 }); timeoutRes = "ok"; } catch (e) { timeoutRes = String(e); } timeoutRes`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			timeoutMsg = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil || !strings.Contains(timeoutMsg.(string), "timed out") {
		t.Fatalf("timeout result=%#v err=%v", timeoutMsg, err)
	}
	p := <-timeoutDone
	if !errors.Is(p.Err(), context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on prompt, got %v", p.Err())
	}
	if p.Reply(p.Request.Submission, map[string]any{"late": true}) {
		t.Fatal("late reply after timeout should fail")
	}
}

func TestAskViewFromAgentRunCode(t *testing.T) {
	asks := make(chan *window.ViewPrompt, 2)
	host := window.PromptViewHost(func(_ context.Context, req window.ViewRequest) (any, error) {
		return map[string]any{"id": req.RequestID, "shown": true}, nil
	}, asks)

	code := `const ans = await ask_view({ title: "Agent 追问", view: { type: "submit", id: "ok" } }); ans.values.count + 10`
	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{"code": code})
			call := llm.ToolCall{ID: "call-form", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "result=15"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "result=15", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	w, err := window.New(window.Config{
		ViewHost: host,
		Agent: &window.DoroConfig{
			Client: client,
			Model:  "mock",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	go func() {
		p := <-asks
		if p.Request.FromActor != "doro" || p.Request.ToolCallID != "call-form" {
			t.Errorf("unexpected agent ask_view metadata: %+v", p.Request)
		}
		p.Reply(p.Request.Submission, map[string]any{
			"id":     p.Request.RequestID,
			"action": "ok",
			"values": map[string]any{"count": 5},
		})
	}()

	var toolResult any
	_, err = w.Submit(context.Background(), console.SubmitRequest{
		Code: `// ask user via form`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.Actor == "doro" && ev.ToolResult != nil {
			toolResult = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if toolResult != int64(15) && toolResult != float64(15) {
		t.Fatalf("expected agent JS computation 15, got %#v", toolResult)
	}
}

func TestViewHostSurvivesSessionReset(t *testing.T) {
	asks := make(chan *window.ViewPrompt, 1)
	host := window.PromptViewHost(func(_ context.Context, req window.ViewRequest) (any, error) {
		return map[string]any{"id": req.RequestID, "shown": true}, nil
	}, asks)

	w, err := window.New(window.Config{ViewHost: host})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	if _, err := w.Submit(context.Background(), console.SubmitRequest{Code: `session.reset()`}, nil); err != nil {
		t.Fatal(err)
	}

	var got any
	_, err = w.Submit(context.Background(), console.SubmitRequest{
		Code: `typeof show_view === "function" && typeof ask_view === "function"`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			got = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil || got != true {
		t.Fatalf("globals lost after reset: got=%#v err=%v", got, err)
	}

	// Background timer calling ask_view after the foreground turn ends must fail cleanly.
	_, err = w.Submit(context.Background(), console.SubmitRequest{
		Code: `globalThis.bgErr = ""; setTimeout(async () => { try { await ask_view("bg", {type:"submit",id:"s"}); } catch (e) { globalThis.bgErr = String(e); } }, 15); void 0`,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	var bgErr any
	_, err = w.Submit(context.Background(), console.SubmitRequest{
		Code: `globalThis.bgErr`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			bgErr = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := bgErr.(string); !strings.Contains(s, "background") && !strings.Contains(s, "busy") && !strings.Contains(s, "floor") {
		t.Fatalf("expected background ask_view rejection, got %#v", bgErr)
	}
}

func TestTerminalViewHostFallbackAndFormSecurityBoundary(t *testing.T) {
	var out bytes.Buffer
	answers := []string{"2", "4", "y", ""} // choice=#2 (prod), number=4, toggle=y, submit=Enter
	ansIdx := 0
	host := window.NewTerminalViewHost(window.TerminalViewHostConfig{
		Out: &out,
		PromptLine: func(_ context.Context, _ string) (string, error) {
			if ansIdx >= len(answers) {
				return "", nil
			}
			s := answers[ansIdx]
			ansIdx++
			return s, nil
		},
	})

	approvalCalled := false
	w, err := window.New(window.Config{
		ViewHost: host,
		Approval: &approval.Engine{
			Mode: approval.ModeMutating,
			Decider: approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
				approvalCalled = true
				return approval.Reply{Decision: approval.DenyOnce, Reason: "blocked"}, nil
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// 1. show_view with a chart and an unsupported diagram renders readable summary + explicit notice.
	var got any
	_, err = w.Submit(context.Background(), console.SubmitRequest{
		Code: `
			const r1 = show_view({ title: "访问统计", view: { type: "chart", kind: "bar", categories: ["周一","周二"], series: [{ name: "访问", values: [12, 30] }], unit: "次" } });
			const r2 = show_view({ title: "架构图", view: { type: "diagram", label: "服务依赖", nodes: ["A","B"], edges: ["A->B"] } });
			const ans = await ask_view({
				title: "部署参数",
				view: {
					type: "stack",
					children: [
						{ type: "choice", id: "env", label: "环境", options: [{ label: "测试", value: "staging" }, { label: "生产", value: "prod" }] },
						{ type: "number", id: "replicas", label: "副本数", value: 2 },
						{ type: "toggle", id: "approve", label: "允许高风险操作", value: false },
						{ type: "submit", id: "go", label: "确认提交" }
					]
				}
			});
			({ fallback: r1.fallback, unsupported: r2.unsupported, env: ans.values.env, replicas: ans.values.replicas, approve: ans.values.approve })
		`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			got = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m, ok := got.(map[string]any)
	if !ok || m["fallback"] != "terminal" || m["env"] != "prod" || m["approve"] != true {
		t.Fatalf("unexpected terminal view host result: %#v", got)
	}
	if approvalCalled {
		t.Fatal("ordinary ask_view form must not invoke or bypass dedicated Approval handler")
	}
	rendered := out.String()
	for _, want := range []string{"访问统计", "12 次", "30 次", "终端不支持的视觉类型: diagram", "1. 测试", "2. 生产", "普通交互表单仅用于收集数据，不会授予系统或高风险操作权限"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("terminal output missing %q:\n%s", want, rendered)
		}
	}

	// 2. Non-interactive terminal host explicitly informs user when ask_view cannot prompt.
	var nonInteractiveBuf bytes.Buffer
	nonInteractive := window.NewTerminalViewHost(window.TerminalViewHostConfig{Out: &nonInteractiveBuf})
	w2, err := window.New(window.Config{ViewHost: nonInteractive})
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()

	var askErr any
	_, err = w2.Submit(context.Background(), console.SubmitRequest{
		Code: `let msg = ""; try { await ask_view({ title: "确认", view: { type: "options", id: "o", options: [{ label: "A" }, { label: "B" }] } }); } catch (e) { msg = String(e); } msg`,
	}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
			askErr = ev.ToolResult.Result
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := askErr.(string); !strings.Contains(s, "unavailable") {
		t.Fatalf("expected interactive unsupported error, got %#v", askErr)
	}
	if !strings.Contains(nonInteractiveBuf.String(), "非交互模式") || !strings.Contains(nonInteractiveBuf.String(), "1. A") {
		t.Fatalf("expected explicit non-interactive notice + text choices, got:\n%s", nonInteractiveBuf.String())
	}
}
