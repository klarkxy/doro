package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

type guiDynamicMockClient struct {
	fn func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error)
}

func (c guiDynamicMockClient) Stream(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
	return c.fn(ctx, req, emit)
}

func TestGUIParticipantInviteDisclosureSingleTurnAtAndLeave(t *testing.T) {
	var doroCalls, geminiCalls atomic.Int32

	doroClient := guiDynamicMockClient{fn: func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		doroCalls.Add(1)
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "reply from doro"})
		return llm.Response{Content: "reply from doro", StopReason: llm.StopReasonEndTurn}, nil
	}}
	geminiClient := guiDynamicMockClient{fn: func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		geminiCalls.Add(1)
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "reply from gemini"})
		return llm.Response{Content: "reply from gemini", StopReason: llm.StopReasonEndTurn}, nil
	}}

	a, tt := agentFixture(t, "mock", doroClient)
	p := a.active()
	tt.Frame()

	// Pure-JS mode must render ZERO participant management chrome!
	switchMode(t, tt, p, false)
	if tt.HasText("邀请参与者") || tt.HasText("会话内参与者") {
		t.Fatalf("JS mode leaked participant management chrome: %v", tt.Texts())
	}

	// Switch back to AI mode and open the participant invite panel.
	switchMode(t, tt, p, true)
	p.openInviteParticipantPanel()
	tt.Frame()

	// Verify explicit Onboarding Disclosure preview is visible BEFORE confirming invite.
	preview := p.inviteDisclosurePreviewText()
	for _, want := range []string{
		"可见历史范围",
		"授予能力",
		"目标模型与去向",
		"共享 VM 不是保密边界",
		"不会自动复制其他参与者的私有模型上下文",
	} {
		if !strings.Contains(preview, want) {
			t.Errorf("GUI onboarding disclosure preview missing %q:\n%s", want, preview)
		}
	}

	// Preserve an existing AI draft before inviting -> invite MUST NOT overwrite draft!
	p.draft.Set("待保留的 doro 草稿")

	disc, err := a.inviteParticipant(p, window.InviteParticipantOptions{
		Name:         "gemini",
		Model:        "gemini-2.5-pro",
		Provider:     "google",
		Client:       geminiClient,
		HistoryScope: window.HistoryScopeFromJoin,
	})
	if err != nil {
		t.Fatalf("inviteParticipant(gemini): %v", err)
	}
	p.closeInviteParticipantPanel()
	tt.Frame()

	if p.draft.String() != "待保留的 doro 草稿" {
		t.Fatalf("invite overwrote user draft: %q", p.draft.String())
	}
	if !strings.Contains(disc.Format(), "共享 VM 不是保密边界") {
		t.Fatalf("missing shared VM disclosure: %s", disc.Format())
	}
	if !tt.HasText("gemini") || !tt.HasText("doro") {
		t.Fatalf("recipient selector pills missing doro/gemini: %v", tt.Texts())
	}

	// Single-turn `@gemini` addressing while default recipient remains `doro`!
	p.draft.Set("@gemini 帮我检查一下")
	a.submit(p)
	waitIdle(t, tt, p)
	if geminiCalls.Load() != 1 || doroCalls.Load() != 0 {
		t.Fatalf("single-turn @gemini misrouted: gemini=%d doro=%d", geminiCalls.Load(), doroCalls.Load())
	}
	if p.activeRecipient() != "doro" {
		t.Fatalf("single-turn @gemini changed default recipient to %q, want doro", p.activeRecipient())
	}

	// Switch default recipient to `gemini` and submit normal question -> routes to gemini!
	if err := p.selectRecipient("gemini"); err != nil {
		t.Fatalf("selectRecipient(gemini): %v", err)
	}
	tt.Frame()
	if !tt.HasText("问 gemini ›") {
		t.Fatalf("active prompt did not update to '问 gemini ›': %v", tt.Texts())
	}
	p.draft.Set("默认发给 gemini")
	a.submit(p)
	waitIdle(t, tt, p)
	if geminiCalls.Load() != 2 || doroCalls.Load() != 0 {
		t.Fatalf("default recipient gemini misrouted: gemini=%d doro=%d", geminiCalls.Load(), doroCalls.Load())
	}

	// Type a draft for gemini, then remove gemini via Leave action ->
	// MUST warn cleanly, NEVER silently reroute to doro, preserve draft, and refuse submit!
	p.draft.Set("不要改投给 doro 的草稿")
	if err := a.leaveParticipant(p, "gemini"); err != nil {
		t.Fatalf("leaveParticipant(gemini): %v", err)
	}
	tt.Frame()
	if p.activeRecipient() != "gemini" {
		t.Fatalf("leaveParticipant silently rerouted active recipient to %q", p.activeRecipient())
	}
	if p.draft.String() != "不要改投给 doro 的草稿" {
		t.Fatalf("leaveParticipant lost draft: %q", p.draft.String())
	}
	if !strings.Contains(p.promptNotice.Peek(), "未自动改投其他收件人") {
		t.Fatalf("expected non-rerouting warning notice, got %q", p.promptNotice.Peek())
	}

	a.submit(p)
	tt.Frame()
	if doroCalls.Load() != 0 || geminiCalls.Load() != 2 || p.run.Peek() != nil {
		t.Fatalf("submit after active recipient left misrouted: doro=%d gemini=%d run=%v", doroCalls.Load(), geminiCalls.Load(), p.run.Peek())
	}
	if p.draft.String() != "不要改投给 doro 的草稿" {
		t.Fatalf("rejected submit lost draft: %q", p.draft.String())
	}
}

func TestGUISafeHumanTakeoverRevokesApprovalsKeepsDraftAndNeverAutoDestroysVM(t *testing.T) {
	step2Entered := make(chan struct{})
	releaseStep2 := make(chan struct{})
	var step atomic.Int32

	// Step 1 defines `globalThis.kept = 777` via run_code.
	// Step 2 deliberately lingers >300ms (>2x mode.DefaultInterruptGrace=150ms)
	// before cooperatively unwinding so we prove 1st p.stop() NEVER auto-destroys
	// the VM on a 150ms timer!
	client := guiDynamicMockClient{fn: func(ctx context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		switch step.Add(1) {
		case 1:
			call := llm.ToolCall{
				ID:        "gui_step_1",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"globalThis.kept = 777; 777"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		default:
			close(step2Entered)
			<-ctx.Done()
			<-releaseStep2
			return llm.Response{}, ctx.Err()
		}
	}}

	a, tt := agentFixture(t, "mock", client)
	p := a.active()
	tt.Frame()

	// Seed a JS draft in p.alternate that MUST survive takeover completely untouched!
	p.alternate.Set("const userDraftSafe = true")

	// Start AI run; approve step 1 when permission prompt appears.
	tt.Type("计算 kept 然后慢退出")
	tt.Key(0, ui.KeyEnter)
	awaitUI(t, tt, p, func() bool { return p.waiting.Peek() != nil })
	confirm := p.waiting.Peek()
	if confirm == nil || confirm.confirm == nil {
		t.Fatal("expected step 1 permission confirmation")
	}
	confirm.decide(true)

	select {
	case <-step2Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for step 2")
	}

	// Trigger 1st stop (Safe Human Takeover) while step 2 is still unwinding.
	p.stop()
	tt.Frame()

	// While still unwinding (< InterruptGrace), run MUST stay in safe stopping state
	// showing explicit safe-release message without closing the VM!
	if p.run.Peek() == nil || !p.run.Peek().stopping.Peek() {
		t.Fatalf("expected run to remain in safe stopping state immediately after 1st stop")
	}
	if !tt.HasText("正在停止…等待执行环境安全释放发言权（再次点击强制重置）") {
		t.Fatalf("expected explicit safe-release stopping status, got texts: %v", tt.Texts())
	}

	// Wait 250ms (> mode.DefaultInterruptGrace = 150ms) while step 2 has NOT released yet!
	// Even after DefaultInterruptGrace passes, 1st stop MUST NEVER forcibly destroy the VM!
	time.Sleep(250 * time.Millisecond)
	tt.Frame()
	if p.win.Session().Closed() {
		t.Fatal("1st p.stop() forcibly destroyed the still-busy VM after 150ms!")
	}

	// Now let step 2 finish unwinding cleanly -> VM & computed variables MUST survive!
	close(releaseStep2)
	waitIdle(t, tt, p)

	if !p.live.Peek() || p.win.Session().Closed() {
		t.Fatal("VM was closed despite cooperative safe release")
	}
	if p.alternate.String() != "const userDraftSafe = true" {
		t.Fatalf("user JS draft overwritten by takeover: %q", p.alternate.String())
	}
	check, err := p.win.Session().Submit(t.Context(), mode.Request{Actor: "user", Code: "kept"})
	if err != nil || check.Value != int64(777) {
		t.Fatalf("already-computed JS variable `kept` lost after takeover: (%+v, %v)", check, err)
	}
}

func TestGUIAtMentionPR463Disambiguation(t *testing.T) {
	var doroCalls, noteCalls atomic.Int32

	doroClient := guiDynamicMockClient{fn: func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		doroCalls.Add(1)
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "reply from doro"})
		return llm.Response{Content: "reply from doro", StopReason: llm.StopReasonEndTurn}, nil
	}}
	noteClient := guiDynamicMockClient{fn: func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		noteCalls.Add(1)
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "reply from note"})
		return llm.Response{Content: "reply from note", StopReason: llm.StopReasonEndTurn}, nil
	}}

	a, tt := agentFixture(t, "mock", doroClient)
	p := a.active()
	tt.Frame()
	if !p.ai.Peek() {
		switchMode(t, tt, p, true)
	}

	// 1. Single-agent window: unknown @token and JSDoc @param pass through to doro.
	p.draft.Set("@unknown hello")
	a.submit(p)
	waitIdle(t, tt, p)
	if doroCalls.Load() != 1 || p.promptNotice.Peek() != "" {
		t.Fatalf("single-agent @unknown did not pass through: doroCalls=%d notice=%q", doroCalls.Load(), p.promptNotice.Peek())
	}

	p.draft.Set("@param x number")
	a.submit(p)
	waitIdle(t, tt, p)
	if doroCalls.Load() != 2 || p.promptNotice.Peek() != "" {
		t.Fatalf("single-agent @param did not pass through: doroCalls=%d notice=%q", doroCalls.Load(), p.promptNotice.Peek())
	}

	// 2. Invite participant named after JSDoc tag `note` -> @note MUST route to `note` (#463).
	if _, err := a.inviteParticipant(p, window.InviteParticipantOptions{
		Name:         "note",
		Model:        "other-model",
		Provider:     "mock",
		Client:       noteClient,
		HistoryScope: window.HistoryScopeFromJoin,
	}); err != nil {
		t.Fatalf("inviteParticipant(note): %v", err)
	}
	tt.Frame()

	p.draft.Set("@note check this")
	a.submit(p)
	waitIdle(t, tt, p)
	if noteCalls.Load() != 1 || doroCalls.Load() != 2 {
		t.Fatalf("invited @note misrouted: noteCalls=%d doroCalls=%d", noteCalls.Load(), doroCalls.Load())
	}
	if p.activeRecipient() != "doro" {
		t.Fatalf("single-turn @note mutated default recipient to %q, want doro", p.activeRecipient())
	}

	// 3. Multi-participant window: unknown @missing MUST be blocked with draft preserved.
	p.draft.Set("@missing hello")
	a.submit(p)
	tt.Frame()
	if noteCalls.Load() != 1 || doroCalls.Load() != 2 || p.run.Peek() != nil {
		t.Fatalf("unknown @missing was not blocked: noteCalls=%d doroCalls=%d run=%v", noteCalls.Load(), doroCalls.Load(), p.run.Peek())
	}
	if p.draft.String() != "@missing hello" {
		t.Fatalf("blocked @missing lost draft: %q", p.draft.String())
	}
	if !strings.Contains(p.promptNotice.Peek(), "收件人 missing 当前不可用") || !strings.Contains(p.promptNotice.Peek(), "未自动改投其他收件人") {
		t.Fatalf("unexpected notice for @missing: %q", p.promptNotice.Peek())
	}

	// 4. Departed participant named `note`: @note MUST still be blocked (not treated as ignored JSDoc tag).
	if err := a.leaveParticipant(p, "note"); err != nil {
		t.Fatalf("leaveParticipant(note): %v", err)
	}
	tt.Frame()

	p.draft.Set("@note check after leave")
	a.submit(p)
	tt.Frame()
	if noteCalls.Load() != 1 || doroCalls.Load() != 2 || p.run.Peek() != nil {
		t.Fatalf("departed @note was not blocked: noteCalls=%d doroCalls=%d run=%v", noteCalls.Load(), doroCalls.Load(), p.run.Peek())
	}
	if p.draft.String() != "@note check after leave" {
		t.Fatalf("blocked departed @note lost draft: %q", p.draft.String())
	}
	if !strings.Contains(p.promptNotice.Peek(), "收件人 note 当前不可用") || !strings.Contains(p.promptNotice.Peek(), "未自动改投其他收件人") {
		t.Fatalf("unexpected notice for departed @note: %q", p.promptNotice.Peek())
	}
}
