package tui

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/mode"
)

func TestActivePromptLabelsAndNoColorDistinguishability(t *testing.T) {
	var terminal bytes.Buffer
	var stdout, stderr bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		"1 + 2", keys.Enter,
		keys.CtrlUnderbar,
		"帮我分析", keys.Enter,
		".to Gemini", keys.Enter,
		"评审一下", keys.Enter,
		".mode js", keys.Enter,
		"3 + 4", keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
	defer ed.Close()

	ui := New(Config{
		Editor:   ed,
		HasModel: true,
		Stdout:   &stdout,
		Stderr:   &stderr,
		LookupEnv: func(k string) (string, bool) {
			return "1", k == "NO_COLOR"
		},
		AvailableRecipients: func() []string { return []string{"doro", "Gemini"} },
	})
	defer ui.Close()

	if ui.ColorEnabled() {
		t.Fatal("expected NO_COLOR to disable ANSI colors")
	}

	got1, cls1, err := ui.readSubmission(t.Context(), 0)
	if err != nil || got1 != "1 + 2" || cls1.Kind != console.InputCode {
		t.Fatalf("js turn = (%q, %+v, %v)", got1, cls1, err)
	}
	got2, cls2, err := ui.readSubmission(t.Context(), 0)
	if err != nil || cls2.Kind != console.InputCommentOnly || cls2.CommentText != "帮我分析" || ui.ActiveRecipient() != "doro" {
		t.Fatalf("doro turn = (%q, %+v, %v) recipient=%q", got2, cls2, err, ui.ActiveRecipient())
	}
	got3, cls3, err := ui.readSubmission(t.Context(), 0)
	if err != nil || cls3.Kind != console.InputCommentOnly || cls3.CommentText != "评审一下" || ui.ActiveRecipient() != "Gemini" {
		t.Fatalf("gemini turn = (%q, %+v, %v) recipient=%q", got3, cls3, err, ui.ActiveRecipient())
	}
	got4, cls4, err := ui.readSubmission(t.Context(), 0)
	if err != nil || got4 != "3 + 4" || cls4.Kind != console.InputCode {
		t.Fatalf("js return turn = (%q, %+v, %v)", got4, cls4, err)
	}

	raw := terminal.String()
	for _, want := range []string{"JS › ", "问 doro › ", "问 Gemini › "} {
		if !strings.Contains(raw, want) {
			t.Errorf("NO_COLOR terminal output missing explicit prompt %q:\n%q", want, raw)
		}
	}
	if strings.Contains(raw, "user [JS]") || strings.Contains(raw, "user [AI]") {
		t.Errorf("legacy bracketed prompt leaked into output:\n%q", raw)
	}
}

func TestSeparatedDraftsHistoryAndCursorAcrossModeAndRecipientSwitch(t *testing.T) {
	var terminal, stdout, stderr bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		// 1. Submit one JS entry, one doro entry, one Gemini entry to seed isolated histories.
		"js_hist_1", keys.Enter,
		keys.CtrlUnderbar,
		"doro_hist_1", keys.Enter,
		".to Gemini", keys.Enter,
		"gemini_hist_1", keys.Enter,
		// 2. Verify Gemini Up recalls only Gemini history (not doro or JS), then clear & type draft.
		keys.Up, keys.CtrlU,
		"ask gemini", keys.Left, keys.Left, // cursor before "ni"
		// Switch to JS with Ctrl+/ — must NOT submit "ask gemini"!
		keys.CtrlUnderbar,
		"const a = 1", keys.Left, // cursor before "1"
		// Switch back to AI (still Gemini) — restores "ask gemini" + cursor before "ni"!
		keys.CtrlUnderbar,
		"!", // inserts before "ni" -> "ask gemi!ni"
		keys.Enter,
		// 3. Switch back to JS — restores "const a = 1" + cursor before "1"!
		keys.CtrlUnderbar,
		"2", // inserts before "1" -> "const a = 21"
		keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
	defer ed.Close()

	ui := New(Config{
		Editor:              ed,
		HasModel:            true,
		Stdout:              &stdout,
		Stderr:              &stderr,
		AvailableRecipients: func() []string { return []string{"doro", "Gemini"} },
	})
	defer ui.Close()

	expect := func(wantCode string, wantKind console.InputKind, wantComment string) {
		t.Helper()
		code, cls, err := ui.readSubmission(t.Context(), 0)
		if err != nil {
			t.Fatalf("readSubmission err: %v", err)
		}
		if cls.Kind != wantKind || code != wantCode || (wantComment != "" && cls.CommentText != wantComment) {
			t.Fatalf("got (code=%q, cls=%+v), want (code=%q, kind=%v, comment=%q)", code, cls, wantCode, wantKind, wantComment)
		}
	}

	expect("js_hist_1", console.InputCode, "")
	expect("// doro_hist_1", console.InputCommentOnly, "doro_hist_1")
	expect("// gemini_hist_1", console.InputCommentOnly, "gemini_hist_1")
	// Draft + cursor preserved across mode toggles without accidental submission!
	expect("// ask gemi!ni", console.InputCommentOnly, "ask gemi!ni")
	expect("const a = 21", console.InputCode, "")

	if got := ed.History(); !slices.Equal(got, []string{"js_hist_1", "const a = 21"}) {
		t.Fatalf("JS history contaminated: %q", got)
	}
	if got := ed.AIHistory("doro"); !slices.Equal(got, []string{"doro_hist_1"}) {
		t.Fatalf("doro AI history contaminated: %q", got)
	}
	if got := ed.AIHistory("Gemini"); !slices.Equal(got, []string{"gemini_hist_1", "ask gemi!ni"}) {
		t.Fatalf("Gemini AI history contaminated: %q", got)
	}
}

func TestUnavailableRecipientNeverSilentlyReroutesAndKeepsDraft(t *testing.T) {
	var geminiOnline atomic.Bool
	geminiOnline.Store(true)

	var terminal, stdout, stderr bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		// 1. Try switching to an invalid recipient -> rejected, stays in JS, draft kept.
		".to NonExistent", keys.Enter,
		// 2. Switch to valid Gemini, then Gemini goes offline right before submit!
		".to Gemini", keys.Enter,
		"重要草稿不要丢", keys.Enter,
		// After rejection, draft "重要草稿不要丢" is prefilled back! Re-enable Gemini & submit with suffix.
		"!", keys.Enter,
	}}
	pilot.OnGetKey = func(p *auto.Pilot) error {
		// Right as user presses Enter to submit "重要草稿不要丢", Gemini becomes unavailable.
		if len(p.Text) == 3 && p.Text[0] == keys.Enter && p.Text[1] == "!" {
			geminiOnline.Store(false)
		}
		// After the rejection notice restores the prompt, Gemini comes back online for "!".
		if len(p.Text) == 2 && p.Text[0] == "!" {
			geminiOnline.Store(true)
		}
		return nil
	}

	ed := NewReadlineEditor(ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
	defer ed.Close()

	ui := New(Config{
		Editor:   ed,
		HasModel: true,
		Stdout:   &stdout,
		Stderr:   &stderr,
		RecipientValidator: func(name string) (bool, string) {
			if name == "doro" {
				return true, ""
			}
			if name == "Gemini" {
				if geminiOnline.Load() {
					return true, ""
				}
				return false, "已离线"
			}
			return false, "未注册"
		},
	})
	defer ui.Close()

	code, cls, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("readSubmission err: %v", err)
	}
	if ui.ActiveRecipient() != "Gemini" {
		t.Fatalf("recipient silently rerouted to %q, want Gemini", ui.ActiveRecipient())
	}
	if cls.Kind != console.InputCommentOnly || cls.CommentText != "重要草稿不要丢!" || code != "// 重要草稿不要丢!" {
		t.Fatalf("draft lost or corrupted: code=%q cls=%+v", code, cls)
	}
	out := stdout.String()
	if !strings.Contains(out, "收件人 NonExistent 不可用") {
		t.Errorf("missing invalid recipient notice:\n%s", out)
	}
	if !strings.Contains(out, "收件人 Gemini 当前不可用（已离线），未自动改投其他收件人，草稿已保留。") {
		t.Errorf("missing unavailable recipient rejection notice:\n%s", out)
	}
}

func TestMultilinePasteDoesNotAutoSubmitInJSOrAIMode(t *testing.T) {
	var terminal, stdout, stderr bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		// JS mode: multiline bracketed paste must wait for explicit Enter, allowing edits before submit.
		"\x1b[200~const x = 1\nconst y = 2\x1b[201~",
		"; x + y", keys.Enter,
		// AI mode: multiline bracketed paste with CJK and literal ".mode js" must not auto-submit or switch mode.
		keys.CtrlUnderbar,
		"\x1b[200~第一行中文\n.mode js\n第二行\x1b[201~",
		"结尾", keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
	defer ed.Close()

	ui := New(Config{Editor: ed, HasModel: true, Stdout: &stdout, Stderr: &stderr})
	defer ui.Close()

	code1, cls1, err := ui.readSubmission(t.Context(), 0)
	if err != nil || cls1.Kind != console.InputCode || code1 != "const x = 1\nconst y = 2; x + y" {
		t.Fatalf("JS paste = (%q, %+v, %v)", code1, cls1, err)
	}
	_, cls2, err := ui.readSubmission(t.Context(), 0)
	if err != nil || ui.InputMode() != "AI" || cls2.Kind != console.InputCommentOnly || cls2.CommentText != "第一行中文\n.mode js\n第二行结尾" {
		t.Fatalf("AI paste = (mode=%q, cls=%+v, err=%v)", ui.InputMode(), cls2, err)
	}
}

func TestBackgroundNoticePreservesActivePromptDraftAndScrollback(t *testing.T) {
	var termBuf bytes.Buffer
	ready := make(chan struct{})
	resumed := make(chan struct{})
	pilot := &auto.Pilot{
		Text: []string{"const a = ", "42", keys.Enter},
	}
	pilot.OnGetKey = func(p *auto.Pilot) error {
		if len(p.Text) == 2 && p.Text[0] == "42" {
			close(ready)
			<-resumed
		}
		return nil
	}

	ed := NewReadlineEditor(ReadlineConfig{Writer: &termBuf, Tty: pilot, Color: false})
	defer ed.Close()

	r := console.NewRenderer(&termBuf, console.RenderConfig{Color: false})
	consumer := NewTUIConsumer(r)
	consumer.SetDraftPreserver(ed)

	ui := New(Config{
		Editor:   ed,
		Renderer: r,
		HasModel: true,
		Stdout:   &termBuf,
		Stderr:   &termBuf,
	})
	defer ui.Close()
	ui.consumer = consumer

	type res struct {
		code string
		err  error
	}
	done := make(chan res, 1)
	go func() {
		code, _, err := ui.readSubmission(t.Context(), 0)
		done <- res{code: code, err: err}
	}()

	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for active prompt")
	}

	// Emit a detached background log & system notice while user is mid-draft.
	if err := consumer.Consume(console.WindowEvent{
		Type:       console.EventBackgroundLogs,
		Actor:      "doro",
		ActorKind:  console.ActorAgent,
		FloorDepth: 1,
		Detached:   true,
		BackgroundLogs: &agent.BackgroundLogsEvent{
			Entries: []mode.LogEntry{{Level: "log", Message: "async-bg-notice"}},
		},
	}); err != nil {
		t.Fatalf("background consume failed: %v", err)
	}
	close(resumed)

	got := <-done
	if got.err != nil || got.code != "const a = 42" {
		t.Fatalf("draft corrupted by background notice: code=%q err=%v", got.code, got.err)
	}
	screen := console.StripANSI(termBuf.String())
	if !strings.Contains(screen, "◉ doro") || !strings.Contains(screen, "async-bg-notice") || !strings.Contains(screen, "JS › ") {
		t.Fatalf("expected speaker header, background notice, and repainted active prompt:\n%q", screen)
	}
}

func TestSegmentGroupedAttributionInTUIAndPlain(t *testing.T) {
	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	sub := console.SubmissionID{Window: 1, Number: 1}
	events := []console.WindowEvent{
		// Human question
		{Submission: sub, Type: console.EventInput, SessionID: "s1", VMGeneration: 2, Actor: "user", ActorKind: console.ActorHuman, IsHuman: true, IsCommentOnly: true, FloorDepth: 0, Code: "// 检查模块", Timestamp: now},
		// doro continuous segment: text + tool 1 + tool 2 -> ONE `◉ doro` header!
		{Submission: sub, Type: console.EventTextDelta, SessionID: "s1", VMGeneration: 2, Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Text: "我先看看。\n", Timestamp: now},
		{Submission: sub, Type: console.EventToolCallStart, SessionID: "s1", VMGeneration: 2, CallID: "c1", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Code: "const a = 1", ToolCall: &agent.ToolCallStartEvent{CallID: "c1", Code: "const a = 1"}, Timestamp: now},
		{Submission: sub, Type: console.EventToolCallResult, SessionID: "s1", VMGeneration: 2, CallID: "c1", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "c1", Status: "completed", HasResult: true, Result: 1}, Timestamp: now},
		{Submission: sub, Type: console.EventToolCallStart, SessionID: "s1", VMGeneration: 2, CallID: "c2", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Code: "a + 2", ToolCall: &agent.ToolCallStartEvent{CallID: "c2", Code: "a + 2"}, Timestamp: now},
		{Submission: sub, Type: console.EventToolCallResult, SessionID: "s1", VMGeneration: 2, CallID: "c2", Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, ToolResult: &agent.ToolCallResultEvent{CallID: "c2", Status: "completed", HasResult: true, Result: 3}, Timestamp: now},
		// Speaker changes to Gemini -> `◉ Gemini`
		{Submission: sub, Type: console.EventTextDelta, SessionID: "s1", VMGeneration: 2, Actor: "Gemini", ActorKind: console.ActorAgent, FloorDepth: 1, Text: "我来评审。\n", Timestamp: now},
		// Late async packet from old VM gen (doro) -> `◉ doro (延迟)` and breaks Gemini continuity!
		{Submission: sub, Type: console.EventBackgroundLogs, SessionID: "s1", VMGeneration: 1, Actor: "doro", ActorKind: console.ActorAgent, FloorDepth: 1, Detached: true, BackgroundLogs: &agent.BackgroundLogsEvent{Entries: []mode.LogEntry{{Level: "log", Message: "old-gen-tick"}}}, Timestamp: now},
		// Gemini resumes -> `◉ Gemini` re-displayed!
		{Submission: sub, Type: console.EventTextDelta, SessionID: "s1", VMGeneration: 2, Actor: "Gemini", ActorKind: console.ActorAgent, FloorDepth: 1, Text: "评审完成。\n", Timestamp: now},
	}

	var tuiBuf bytes.Buffer
	tc := NewTUIConsumer(console.NewRenderer(&tuiBuf, console.RenderConfig{Color: true}))
	var plainOut, plainErr bytes.Buffer
	pc := NewPlainConsumer(&plainOut, &plainErr, console.RenderConfig{Color: false})

	for _, ev := range events {
		if err := tc.Consume(ev); err != nil {
			t.Fatal(err)
		}
		if err := pc.Consume(ev); err != nil {
			t.Fatal(err)
		}
	}

	if strings.ContainsRune(plainOut.String()+plainErr.String(), '\x1b') {
		t.Fatal("PlainConsumer emitted ANSI escapes")
	}

	for name, out := range map[string]string{
		"tui":   console.StripANSI(tuiBuf.String()),
		"plain": plainOut.String() + "\n" + plainErr.String(),
	} {
		if !strings.Contains(out, "? 检查模块") {
			t.Errorf("%s missing lightweight AI question glyph:\n%s", name, out)
		}
		if !strings.Contains(out, "  › const a = 1") || !strings.Contains(out, "  › a + 2") {
			t.Errorf("%s missing lightweight historical JS glyphs:\n%s", name, out)
		}
		// doro normal segment header appears once (plus once with `(延迟)` for the late packet).
		if got := strings.Count(out, "  ◉ doro\n"); got != 1 {
			t.Errorf("%s continuous doro segment header count = %d, want 1:\n%s", name, got, out)
		}
		if got := strings.Count(out, "  ◉ doro (延迟)\n"); got != 1 {
			t.Errorf("%s late doro segment header count = %d, want 1:\n%s", name, got, out)
		}
		// Gemini appears twice: initial switch + resume after late detached packet.
		if got := strings.Count(out, "  ◉ Gemini\n"); got != 2 {
			t.Errorf("%s Gemini header count = %d, want 2:\n%s", name, got, out)
		}
	}
}

func TestInitialModeStartupPreferencePreserved(t *testing.T) {
	ed := NewReadlineEditor(ReadlineConfig{Writer: io.Discard, Tty: &auto.Pilot{}})
	defer ed.Close()

	// Configured AI startup preference activates AI when model is available.
	uiAI := New(Config{Editor: ed, HasModel: true, InitialMode: "ai", Recipient: "doro", Stdout: io.Discard, Stderr: io.Discard})
	defer uiAI.Close()
	if uiAI.InputMode() != "AI" || uiAI.ActiveRecipient() != "doro" {
		t.Fatalf("expected AI startup preference: mode=%q recipient=%q", uiAI.InputMode(), uiAI.ActiveRecipient())
	}

	// Without a model, AI startup preference safely falls back to JS.
	uiNoModel := New(Config{Editor: ed, HasModel: false, InitialMode: "ai", Stdout: io.Discard, Stderr: io.Discard})
	defer uiNoModel.Close()
	if uiNoModel.InputMode() != "JS" {
		t.Fatalf("expected JS fallback when no model: mode=%q", uiNoModel.InputMode())
	}
}
