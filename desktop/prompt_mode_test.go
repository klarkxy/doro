package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestGUIPromptActiveLabelsAndAccessibleNames(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	p.setAvailableRecipients([]string{"doro", "Gemini"})
	tt.Frame()

	// Default AI mode shows explicit recipient `问 doro ›` (not legacy `user  AI ›`).
	if !tt.HasText("问 doro ›") {
		t.Fatalf("expected active prompt '问 doro ›', got texts: %v", tt.Texts())
	}
	if tt.HasText("user  AI ›") || tt.HasText("user  JS ›") {
		t.Fatalf("legacy prompt label still rendered: %v", tt.Texts())
	}
	if st := p.editors[p.draft]; st == nil || st.Label != "向 doro 提问输入框" {
		t.Fatalf("AI editor accessible label = %q", st.Label)
	}

	// Switch recipient to Gemini -> explicit `问 Gemini ›` and accessible label update.
	if err := p.selectRecipient("Gemini"); err != nil {
		t.Fatalf("selectRecipient(Gemini): %v", err)
	}
	tt.Frame()
	if !tt.HasText("问 Gemini ›") {
		t.Fatalf("expected active prompt '问 Gemini ›', got texts: %v", tt.Texts())
	}
	if st := p.editors[p.draft]; st == nil || st.Label != "向 Gemini 提问输入框" {
		t.Fatalf("Gemini editor accessible label = %q", st.Label)
	}

	// Switch to JS via Ctrl+/ -> explicit `JS ›` and accessible label update.
	switchMode(t, tt, p, false)
	if !tt.HasText("JS ›") {
		t.Fatalf("expected active prompt 'JS ›', got texts: %v", tt.Texts())
	}
	if st := p.editors[p.draft]; st == nil || st.Label != "JavaScript 输入框" {
		t.Fatalf("JS editor accessible label = %q", st.Label)
	}

	// Historical lightweight glyphs match spec (`›` for JS/tool, `?` for AI question).
	if historicalPromptGlyph("input") != "›" || historicalPromptGlyph("tool") != "›" || historicalPromptGlyph("question") != "?" {
		t.Fatalf("unexpected historical glyphs: input=%q tool=%q question=%q",
			historicalPromptGlyph("input"), historicalPromptGlyph("tool"), historicalPromptGlyph("question"))
	}
}

func TestGUISeparatedDraftHistoryCursorSelectionAcrossModeAndRecipient(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	p.setAvailableRecipients([]string{"doro", "Gemini"})
	tt.Frame()

	// 1. Type AI draft for doro with specific selection (bytes 2..6).
	p.draft.Set("hello doro")
	doroState := p.editors[p.draft]
	doroState.Select(2, 6)
	p.history = []string{"doro-h1"}
	p.pos = 1

	// 2. Switch recipient to Gemini -> NEVER submits, isolated draft/history/cursor/selection!
	if err := p.selectRecipient("Gemini"); err != nil {
		t.Fatalf("selectRecipient(Gemini): %v", err)
	}
	tt.Frame()
	if p.run.Peek() != nil {
		t.Fatal("switching recipient unexpectedly submitted")
	}
	if p.draft.String() != "" || len(p.history) != 0 {
		t.Fatalf("Gemini inherited doro state: draft=%q history=%v", p.draft.String(), p.history)
	}
	p.draft.Set("ask gemini")
	gemState := p.editors[p.draft]
	gemState.Select(4, 10)
	p.history = []string{"gemini-h1"}
	p.pos = 1

	// 3. Switch to JS -> NEVER submits, isolated JS draft/history/cursor/selection!
	switchMode(t, tt, p, false)
	if p.run.Peek() != nil {
		t.Fatal("switching mode unexpectedly submitted")
	}
	p.draft.Set("const x = 42")
	jsState := p.editors[p.draft]
	jsState.Select(6, 7)
	p.history = []string{"js-h1"}
	p.pos = 1

	// 4. Switch back to AI (still Gemini) -> restores exact Gemini draft, history, cursor, selection!
	switchMode(t, tt, p, true)
	if p.activeRecipient() != "Gemini" || p.draft.String() != "ask gemini" || len(p.history) != 1 || p.history[0] != "gemini-h1" {
		t.Fatalf("Gemini state corrupted: rec=%q draft=%q hist=%v", p.activeRecipient(), p.draft.String(), p.history)
	}
	if got := p.editors[p.draft].SelectedText(); got != "gemini" {
		t.Fatalf("Gemini selection lost: got %q, want %q", got, "gemini")
	}

	// 5. Switch back to doro -> restores exact doro draft, history, cursor, selection!
	if err := p.selectRecipient("doro"); err != nil {
		t.Fatalf("selectRecipient(doro): %v", err)
	}
	tt.Frame()
	if p.draft.String() != "hello doro" || len(p.history) != 1 || p.history[0] != "doro-h1" {
		t.Fatalf("doro state corrupted: draft=%q hist=%v", p.draft.String(), p.history)
	}
	if got := p.editors[p.draft].SelectedText(); got != "llo " {
		t.Fatalf("doro selection lost: got %q, want %q", got, "llo ")
	}

	// 6. Switch back to JS -> restores exact JS draft, history, cursor, selection!
	switchMode(t, tt, p, false)
	if p.draft.String() != "const x = 42" || len(p.history) != 1 || p.history[0] != "js-h1" {
		t.Fatalf("JS state corrupted: draft=%q hist=%v", p.draft.String(), p.history)
	}
	if got := p.editors[p.draft].SelectedText(); got != "x" {
		t.Fatalf("JS selection lost: got %q, want %q", got, "x")
	}
}

func TestGUIUnavailableRecipientNeverSilentlyReroutesAndPreservesDraft(t *testing.T) {
	calls := 0
	client := llm.NewMockClient(func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
		calls++
		return llm.Response{Content: "should-not-run", StopReason: llm.StopReasonEndTurn}, nil
	})
	a, tt := agentFixture(t, "mock", client)
	p := a.active()
	p.setAvailableRecipients([]string{"doro", "Gemini"})
	tt.Frame()

	// Switch to Gemini and type a draft.
	if err := p.selectRecipient("Gemini"); err != nil {
		t.Fatalf("selectRecipient(Gemini): %v", err)
	}
	tt.Frame()
	p.draft.Set("发给 Gemini 的重要问题")
	p.editors[p.draft].Select(0, len("发给"))

	// Invalid recipient attempt must fail without rerouting or touching draft.
	if err := p.selectRecipient("UnknownAgent"); err == nil {
		t.Fatal("expected error when selecting invalid recipient")
	}
	if p.activeRecipient() != "Gemini" || p.draft.String() != "发给 Gemini 的重要问题" {
		t.Fatalf("invalid switch mutated state: rec=%q draft=%q", p.activeRecipient(), p.draft.String())
	}

	// Now Gemini becomes unavailable (removed from available recipients).
	// Must NOT silently reroute to doro!
	p.setAvailableRecipients([]string{"doro"})
	tt.Frame()
	if p.activeRecipient() != "Gemini" {
		t.Fatalf("recipient silently rerouted to %q", p.activeRecipient())
	}

	// Attempting to submit must fail cleanly, notify user, keep draft + selection, and never call LLM.
	a.submit(p)
	tt.Frame()
	if calls != 0 || p.run.Peek() != nil {
		t.Fatalf("unavailable recipient submitted anyway: calls=%d run=%v", calls, p.run.Peek())
	}
	if p.draft.String() != "发给 Gemini 的重要问题" || p.editors[p.draft].SelectedText() != "发给" {
		t.Fatalf("draft/selection lost on unavailable submit: draft=%q sel=%q", p.draft.String(), p.editors[p.draft].SelectedText())
	}
	if !strings.Contains(p.promptNotice.Peek(), "收件人 Gemini 当前不可用") || !strings.Contains(p.promptNotice.Peek(), "未自动改投其他收件人") {
		t.Fatalf("expected clear unavailable recipient notice, got %q", p.promptNotice.Peek())
	}

	// User can still switch back to JS without losing their preserved Gemini draft.
	p.togglePromptMode()
	tt.Frame()
	if p.ai.Peek() {
		t.Fatal("expected switch back to JS to succeed even while AI recipient is unavailable")
	}
	if p.alternate.String() != "发给 Gemini 的重要问题" {
		t.Fatalf("AI draft lost when switching back to JS: %q", p.alternate.String())
	}

	// Custom recipient validator failure must also refuse switching to AI without losing JS draft.
	p.draft.Set("const keep = 1")
	p.setRecipientValidator(func(name string) (bool, string) {
		return false, "后端已断开"
	})
	p.togglePromptMode()
	tt.Frame()
	if p.ai.Peek() || p.draft.String() != "const keep = 1" || !strings.Contains(p.promptNotice.Peek(), "后端已断开") {
		t.Fatalf("custom validator did not guard mode switch: ai=%v draft=%q notice=%q", p.ai.Peek(), p.draft.String(), p.promptNotice.Peek())
	}
}

func TestGUIIMEConfirmationAndMultilinePasteDoNotSubmit(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	tt.Frame()

	st := p.editors[p.draft]
	if st == nil {
		t.Fatal("missing editor state")
	}

	// 1. IME composition confirmation Enter must NOT submit.
	tt.Compose("zhongwen", 8)
	if !st.Composing() {
		t.Fatal("expected active IME composition")
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if p.run.Peek() != nil {
		t.Fatal("Enter during IME composition triggered submission")
	}
	tt.Key(ui.Cmd, ui.KeyEnter)
	tt.Frame()
	if p.run.Peek() != nil {
		t.Fatal("Cmd+Enter during IME composition triggered submission")
	}
	tt.Compose("", 0)
	tt.Type("中文")
	tt.Frame()
	if p.run.Peek() != nil {
		t.Fatal("IME commit triggered submission")
	}

	// 2. Multi-line paste (InputText / InputCommand containing newlines) must NOT submit.
	if handled := st.OnInput(editor.InputEvent{Kind: editor.InputText, Text: "第一行\n第二行\n第三行"}); handled {
		t.Fatal("multiline text event should not be hijacked as submit")
	}
	p.draft.Set("第一行\n第二行\n第三行")
	tt.Frame()
	if p.run.Peek() != nil {
		t.Fatal("multiline paste triggered accidental submission")
	}
	if p.draft.String() != "第一行\n第二行\n第三行" {
		t.Fatalf("multiline draft altered: %q", p.draft.String())
	}
}

func TestGUISegmentGroupedSpeakerAttribution(t *testing.T) {
	a, tt := agentFixture(t, "mock", mockAgent())
	p := a.active()
	tt.Frame()

	now := time.Date(2026, 12, 30, 15, 30, 0, 0, time.UTC)
	sub := console.SubmissionID{Window: 1, Number: 1}

	// 1. Continuous doro segment: markdown text + tool 1 + tool 2 -> ONLY first row gets ShowSpeaker=true!
	p.consume(console.WindowEvent{
		Submission: sub, Type: console.EventTextDelta, SessionID: "s1", VMGeneration: 2,
		Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Text: "开始检查。", Timestamp: now,
	})
	p.consume(console.WindowEvent{
		Submission: sub, Type: console.EventToolCallStart, SessionID: "s1", VMGeneration: 2,
		CallID: "c1", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Code: "const x = 1", Timestamp: now,
		ToolCall: &agent.ToolCallStartEvent{CallID: "c1", Code: "const x = 1"},
	})
	p.consume(console.WindowEvent{
		Submission: sub, Type: console.EventToolCallStart, SessionID: "s1", VMGeneration: 2,
		CallID: "c2", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Code: "x + 2", Timestamp: now,
		ToolCall: &agent.ToolCallStartEvent{CallID: "c2", Code: "x + 2"},
	})

	// 2. Nested ask prompt at depth 2 + human reply -> then doro resumes at depth 1 -> re-displays speaker!
	p.consume(console.WindowEvent{
		Submission: sub, Type: console.EventAskPrompt, SessionID: "s1", VMGeneration: 2,
		Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 2,
		AskPrompt: &console.AskPromptEvent{FromActor: "doro", Question: "继续吗？"}, Timestamp: now,
	})
	p.consume(console.WindowEvent{
		Submission: sub, Type: console.EventInput, SessionID: "s1", VMGeneration: 2,
		Actor: "user", ActorKind: console.ActorHuman, IsHuman: true, FloorDepth: 2, Code: "继续", Timestamp: now,
	})
	p.consume(console.WindowEvent{
		Submission: sub, Type: console.EventTextDelta, SessionID: "s1", VMGeneration: 2,
		Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Text: "嵌套返回后继续。", Timestamp: now,
	})

	// 3. Speaker switches to Gemini -> must NOT merge into doro's stream, shows `◉ Gemini`!
	p.consume(console.WindowEvent{
		Submission: sub, Type: console.EventTextDelta, SessionID: "s1", VMGeneration: 2,
		Actor: "Gemini", ActorKind: console.ActorAgent, FloorDepth: 1, Text: "Gemini 的观点。", Timestamp: now,
	})

	// 4. Late packet from older VM generation (doro) -> `◉ doro (延迟)` and breaks Gemini continuity!
	p.consume(console.WindowEvent{
		Submission: sub, Type: console.EventBackgroundLogs, SessionID: "s1", VMGeneration: 1,
		Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Detached: true,
		BackgroundLogs: &agent.BackgroundLogsEvent{Entries: []mode.LogEntry{{Level: "log", Message: "stale-bg"}}}, Timestamp: now,
	})

	// 5. Gemini resumes after late packet -> re-displays `◉ Gemini`!
	p.consume(console.WindowEvent{
		Submission: sub, Type: console.EventTextDelta, SessionID: "s1", VMGeneration: 2,
		Actor: "Gemini", ActorKind: console.ActorAgent, FloorDepth: 1, Text: "继续补充。", Timestamp: now,
	})
	p.consume(console.WindowEvent{
		Submission: sub, Type: console.EventTurnEnd, SessionID: "s1", VMGeneration: 2,
		Actor: "Gemini", ActorKind: console.ActorAgent, FloorDepth: 1,
		TurnEnd: &agent.TurnEndEvent{StopReason: agent.StopCompleted}, Timestamp: now,
	})
	tt.Frame()

	var headers []string
	for _, r := range p.rows.Peek() {
		if h := speakerHeaderText(r); h != "" {
			headers = append(headers, h)
		}
	}
	// Expected speaker header sequence:
	// 1. ◉ doro (initial segment; tool c1 & c2 share segment with ShowSpeaker=false!)
	// 2. ◉ doro (nested ask at depth 2)
	// 3. ◉ user (nested human reply at depth 2)
	// 4. ◉ doro (resumed at depth 1 after nested ask)
	// 5. ◉ Gemini (speaker changed)
	// 6. ◉ doro (延迟) (late detached packet from old VM gen)
	// 7. ◉ Gemini (resumed after late packet)
	want := []string{"◉ doro", "◉ doro", "◉ user", "◉ doro", "◉ Gemini", "◉ doro (延迟)", "◉ Gemini"}
	if len(headers) != len(want) {
		t.Fatalf("speaker headers = %q, want %q", headers, want)
	}
	for i := range want {
		if headers[i] != want[i] {
			t.Fatalf("speaker header[%d] = %q, want %q (all=%q)", i, headers[i], want[i], headers)
		}
	}
	// Verify rendered UI shows the headers and never repeats legacy "doro ›" on markdown rows.
	if !tt.HasText("◉ doro") || !tt.HasText("◉ Gemini") || !tt.HasText("◉ doro (延迟)") {
		t.Fatalf("rendered GUI missing segment speaker headers: %v", tt.Texts())
	}
	if tt.HasExactText("doro ›") {
		t.Fatalf("legacy per-row 'doro ›' leaked into GUI markdown row: %v", tt.Texts())
	}
}

func TestGUIRunningStatusAndSoftInterruptPromptHandoff(t *testing.T) {
	started := make(chan struct{})
	client := llm.NewMockClient(func(ctx context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
		close(started)
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	})
	a, tt := agentFixture(t, "mock", client)
	p := a.active()
	tt.Frame()

	// Active prompt is the last row before submit.
	rowsBefore := p.rows.Peek()
	if len(rowsBefore) == 0 || rowsBefore[len(rowsBefore)-1].kind != "prompt" {
		t.Fatalf("expected in-place active prompt at tail")
	}

	tt.Type("长任务")
	tt.Key(0, ui.KeyEnter)
	<-started
	tt.Frame()

	// While running: active prompt yielded to inline busy status showing active recipient!
	rowsBusy := p.rows.Peek()
	if rowsBusy[len(rowsBusy)-1].kind != "busy" {
		t.Fatalf("expected active prompt to yield to inline busy row, got %q", rowsBusy[len(rowsBusy)-1].kind)
	}
	if !tt.HasText("正在向 doro 提问…") {
		t.Fatalf("expected inline running status for recipient doro, got: %v", tt.Texts())
	}

	// Soft interrupt -> shows stopping, then restores active prompt cleanly!
	p.stop()
	waitIdle(t, tt, p)
	rowsAfter := p.rows.Peek()
	if rowsAfter[len(rowsAfter)-1].kind != "prompt" {
		t.Fatalf("active prompt did not restore after soft interrupt, tail=%q", rowsAfter[len(rowsAfter)-1].kind)
	}
	if !tt.HasText("问 doro ›") {
		t.Fatalf("restored active prompt missing '问 doro ›': %v", tt.Texts())
	}
}
