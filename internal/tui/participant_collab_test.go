package tui

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/console"
)

type mockCollabBackend struct {
	mu           sync.Mutex
	participants map[string]bool
	left         map[string]bool
	defaultRec   string
	submitted    []string

	takeoverBusy        bool
	takeoverReleased    bool
	takeoverPreservedVM bool
	takeoverRevoked     int
	takeoverHolders     []string
	takeoverSideEffects []string
}

func newMockCollabBackend() *mockCollabBackend {
	return &mockCollabBackend{
		participants: map[string]bool{"doro": true},
		left:         map[string]bool{},
		defaultRec:   "doro",
	}
}

func (m *mockCollabBackend) Submit(_ context.Context, req console.SubmitRequest, _ func(console.WindowEvent) error) (console.SubmitOutcome, error) {
	m.mu.Lock()
	m.submitted = append(m.submitted, req.Code)
	m.mu.Unlock()
	return console.SubmitOutcome{}, nil
}

func (m *mockCollabBackend) HardInterrupt() error { return nil }

func (m *mockCollabBackend) InviteParticipantSummary(name, model, provider, scope string, recentTurns int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.participants[name] {
		return "", fmt.Errorf("participant %q already exists", name)
	}
	if model == "" {
		model = "mock-model"
	}
	if provider == "" {
		provider = "mock-provider"
	}
	if scope == "" {
		scope = "from_join"
	}
	m.participants[name] = true
	delete(m.left, name)
	return fmt.Sprintf(
		"已邀请会话内参与者 %s：\n  · 可见历史范围：scope=%s (recent=%d)\n  · 授予能力：pure-js\n  · 模型去向：%s @ %s\n  · 共享 VM 警告：共享 VM 不是保密边界。\n  · 独立上下文：不会自动复制其他参与者的私有模型上下文，也不会克隆 VM。",
		name, scope, recentTurns, model, provider,
	), nil
}

func (m *mockCollabBackend) LeaveParticipant(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if name == "doro" || name == "user" {
		return fmt.Errorf("cannot remove primary participant %q", name)
	}
	if !m.participants[name] {
		return fmt.Errorf("participant %q not found", name)
	}
	delete(m.participants, name)
	m.left[name] = true
	return nil
}

func (m *mockCollabBackend) ParticipantsSummary() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var names []string
	for n := range m.participants {
		names = append(names, n)
	}
	slices.Sort(names)
	var b strings.Builder
	b.WriteString("当前会话参与者：")
	for _, n := range names {
		marker := "  "
		if n == m.defaultRec {
			marker = "* "
		}
		fmt.Fprintf(&b, "\n%s%s [agent]", marker, n)
	}
	return b.String()
}

func (m *mockCollabBackend) SetDefaultRecipient(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.participants[name] {
		return fmt.Errorf("recipient %q unavailable", name)
	}
	m.defaultRec = name
	return nil
}

func (m *mockCollabBackend) AvailableRecipients() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var names []string
	for n := range m.participants {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

func (m *mockCollabBackend) ValidateRecipient(name string) (bool, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.participants[name] {
		return true, ""
	}
	if m.left[name] {
		return false, "已退出会话"
	}
	return false, "未邀请该参与者"
}

func (m *mockCollabBackend) TakeoverStatus(_ context.Context) (bool, bool, bool, bool, int, []string, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.takeoverBusy, m.takeoverReleased, m.takeoverBusy && !m.takeoverReleased,
		m.takeoverPreservedVM, m.takeoverRevoked, slices.Clone(m.takeoverHolders), slices.Clone(m.takeoverSideEffects)
}

func TestTUIParticipantCommandsInviteSingleTurnAtSwitchAndLeave(t *testing.T) {
	backend := newMockCollabBackend()
	var terminal, stdout, stderr bytes.Buffer

	pilot := &auto.Pilot{Text: []string{
		// 1. Invite gemini with explicit options -> prints Onboarding Disclosure.
		".invite gemini model=gemini-2.5-pro provider=google scope=recent recent=5", keys.Enter,
		// 2. List participants.
		".participants", keys.Enter,
		// 3. Switch to AI mode (default recipient is still doro) and send single-turn @gemini message!
		keys.CtrlUnderbar,
		"@gemini 请帮我复核变量", keys.Enter,
		// 4. Switch default recipient to gemini via `.to gemini`.
		".to gemini", keys.Enter,
		"继续分析", keys.Enter,
		// 5. Remove active recipient gemini via `.leave gemini` -> MUST NOT silently reroute to doro!
		".leave gemini", keys.Enter,
		// 6. Attempt submitting a draft while active recipient gemini has left -> rejected, draft kept!
		"不要丢草稿", keys.Enter,
		// Switch back to doro to finish cleanly.
		keys.CtrlU, ".to doro", keys.Enter,
		"最后问 doro", keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
	defer ed.Close()

	ui := New(Config{
		Backend:  backend,
		Editor:   ed,
		HasModel: true,
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	defer ui.Close()

	// Submission 1: single-turn `@gemini` while default recipient stays `doro`!
	code1, cls1, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("readSubmission 1: %v", err)
	}
	if ui.ActiveRecipient() != "doro" {
		t.Fatalf("single-turn @gemini mutated default recipient to %q, want doro", ui.ActiveRecipient())
	}
	if cls1.Kind != console.InputCommentOnly || cls1.CommentText != "@gemini 请帮我复核变量" || code1 != "// @gemini 请帮我复核变量" {
		t.Fatalf("unexpected single-turn @gemini submission: code=%q cls=%+v", code1, cls1)
	}

	// Submission 2: after `.to gemini`, default recipient is `gemini`.
	code2, cls2, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("readSubmission 2: %v", err)
	}
	if ui.ActiveRecipient() != "gemini" || cls2.CommentText != "继续分析" || code2 != "// 继续分析" {
		t.Fatalf("unexpected .to gemini submission: rec=%q code=%q cls=%+v", ui.ActiveRecipient(), code2, cls2)
	}

	// Submission 3: `.leave gemini` + rejected draft (preserved!) + `.to doro` + final submit.
	code3, cls3, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("readSubmission 3: %v", err)
	}
	if ui.ActiveRecipient() != "doro" || cls3.CommentText != "最后问 doro" || code3 != "// 最后问 doro" {
		t.Fatalf("unexpected recovery submission: rec=%q code=%q cls=%+v", ui.ActiveRecipient(), code3, cls3)
	}

	out := console.StripANSI(stdout.String())
	for _, want := range []string{
		"已邀请会话内参与者 gemini",
		"scope=recent (recent=5)",
		"gemini-2.5-pro @ google",
		"共享 VM 不是保密边界",
		"不会自动复制其他参与者的私有模型上下文",
		"当前会话参与者",
		"参与者 gemini 已退出会话；当前收件人仍为 gemini（已不可用），未自动改投其他收件人",
		"收件人 gemini 当前不可用（已退出会话），未自动改投其他收件人，草稿已保留。",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("TUI output missing %q:\n%s", want, out)
		}
	}

	termOut := console.StripANSI(terminal.String())
	if !strings.Contains(termOut, "问 gemini › ") {
		t.Errorf("TUI prompt did not switch to '问 gemini › ':\n%q", termOut)
	}
}

func TestTUISafeTakeoverPreservesDraftAndNeverForceUnlocks(t *testing.T) {
	backend := newMockCollabBackend()
	var stdout, stderr bytes.Buffer
	ed := NewReadlineEditor(ReadlineConfig{Writer: &stdout, Tty: &auto.Pilot{}, Color: false})
	defer ed.Close()

	ui := New(Config{
		Backend:  backend,
		Editor:   ed,
		HasModel: true,
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	defer ui.Close()

	// Seed a user draft that MUST NEVER be overwritten by takeover!
	ui.SetQueuedDraft("用户正在写的草稿")

	// Case 1: VM still busy on timeout -> reports StillBusy without force unlock, draft untouched.
	backend.takeoverBusy = true
	backend.takeoverReleased = false
	backend.takeoverPreservedVM = true
	backend.takeoverHolders = []string{"user", "doro", "gemini"}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	out1 := ui.Takeover(ctx)
	if !out1.WasBusy || out1.Released || !out1.StillBusy || !out1.PreservedVM {
		t.Fatalf("unexpected still-busy takeover outcome: %+v", out1)
	}
	if ui.QueuedDraft() != "用户正在写的草稿" {
		t.Fatalf("takeover overwrote user draft: %q", ui.QueuedDraft())
	}

	// Case 2: VM releases cleanly -> reports revoked approvals, preserved VM, and external side effects!
	backend.takeoverReleased = true
	backend.takeoverRevoked = 2
	backend.takeoverSideEffects = []string{"file modified: report.md (+4/-1)"}
	out2 := ui.Takeover(t.Context())
	if !out2.WasBusy || !out2.Released || out2.StillBusy || out2.RevokedApprovals != 2 {
		t.Fatalf("unexpected released takeover outcome: %+v", out2)
	}
	if ui.QueuedDraft() != "用户正在写的草稿" {
		t.Fatalf("released takeover overwrote user draft: %q", ui.QueuedDraft())
	}

	rendered := console.StripANSI(stdout.String())
	for _, want := range []string{
		"仍在等待执行环境安全释放发言权（当前持有：user -> doro -> gemini），未强制解锁 VM",
		"已安全接管，执行环境与已有变量已保留，草稿未覆写",
		"已撤销 2 项待审批",
		"中断前已发生外部影响：file modified: report.md (+4/-1)",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("takeover notice missing %q:\n%s", want, rendered)
		}
	}
}

func TestTUIAtMentionPR463Disambiguation(t *testing.T) {
	backend := newMockCollabBackend()
	var terminal, stdout, stderr bytes.Buffer

	pilot := &auto.Pilot{Text: []string{
		// Switch to AI mode while only doro is present (single-agent session).
		keys.CtrlUnderbar,
		// 1. Unknown @token and JSDoc @param pass through as ordinary AI prompts.
		"@unknown hello", keys.Enter,
		"@param x number", keys.Enter,
		// 2. Invite participant named after JSDoc tag `note` -> @note resolves to `note`.
		".invite note model=other-model provider=mock", keys.Enter,
		"@note check this", keys.Enter,
		// 3. Unknown @missing in multi-participant session is rejected without misrouting; draft kept.
		"@missing hello", keys.Enter,
		// Clear draft, remove `note`, and verify departed @note is still rejected (not ignored as JSDoc tag).
		keys.CtrlU, ".leave note", keys.Enter,
		"@note after leave", keys.Enter,
		// Clear draft and send normal prompt to doro to finish cleanly.
		keys.CtrlU, "final doro prompt", keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
	defer ed.Close()

	ui := New(Config{
		Backend:  backend,
		Editor:   ed,
		HasModel: true,
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	defer ui.Close()

	code1, cls1, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("readSubmission 1 (@unknown single-agent): %v", err)
	}
	if cls1.CommentText != "@unknown hello" || code1 != "// @unknown hello" {
		t.Fatalf("single-agent @unknown = (%q, %+v), want passthrough", code1, cls1)
	}

	code2, cls2, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("readSubmission 2 (@param single-agent): %v", err)
	}
	if cls2.CommentText != "@param x number" || code2 != "// @param x number" {
		t.Fatalf("single-agent @param = (%q, %+v), want passthrough", code2, cls2)
	}

	code3, cls3, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("readSubmission 3 (@note invited): %v", err)
	}
	if ui.ActiveRecipient() != "doro" {
		t.Fatalf("single-turn @note mutated default recipient to %q, want doro", ui.ActiveRecipient())
	}
	if cls3.CommentText != "@note check this" || code3 != "// @note check this" {
		t.Fatalf("invited @note = (%q, %+v), want @note check this", code3, cls3)
	}

	code4, cls4, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("readSubmission 4 (final doro prompt): %v", err)
	}
	if cls4.CommentText != "final doro prompt" || code4 != "// final doro prompt" {
		t.Fatalf("final submission = (%q, %+v), want final doro prompt", code4, cls4)
	}

	out := console.StripANSI(stdout.String())
	for _, want := range []string{
		"收件人 missing 当前不可用（未邀请该参与者），未自动改投其他收件人，草稿已保留。",
		"收件人 note 当前不可用（已退出会话），未自动改投其他收件人，草稿已保留。",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("TUI output missing %q:\n%s", want, out)
		}
	}
}
