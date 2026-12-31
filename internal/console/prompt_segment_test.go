package console

import (
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/mode"
)

func TestActiveAndHistoryPromptFormatting(t *testing.T) {
	plain := DefaultTheme(false)
	colored := DefaultTheme(true)

	cases := []struct {
		name      string
		isAI      bool
		recipient string
		depth     int
		wantPlain string
	}{
		{"js_root", false, "", 0, "JS › "},
		{"ai_default_doro", true, "", 0, "问 doro › "},
		{"ai_explicit_doro", true, "doro", 0, "问 doro › "},
		{"ai_gemini", true, "Gemini", 0, "问 Gemini › "},
		{"js_nested_1", false, "", 1, "  JS › "},
		{"ai_nested_1", true, "Gemini", 1, "  问 Gemini › "},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPlain := FormatActivePrompt(tc.isAI, tc.recipient, tc.depth, plain)
			if gotPlain != tc.wantPlain {
				t.Fatalf("plain FormatActivePrompt = %q, want %q", gotPlain, tc.wantPlain)
			}
			gotColored := FormatActivePrompt(tc.isAI, tc.recipient, tc.depth, colored)
			if StripANSI(gotColored) != tc.wantPlain {
				t.Fatalf("colored StripANSI = %q, want %q", StripANSI(gotColored), tc.wantPlain)
			}
			contPlain := FormatActiveContPrompt(tc.isAI, tc.recipient, tc.depth, plain)
			if DisplayWidth(contPlain) != DisplayWidth(gotPlain) {
				t.Fatalf("continuation width mismatch: primary=%q (%d) cont=%q (%d)",
					gotPlain, DisplayWidth(gotPlain), contPlain, DisplayWidth(contPlain))
			}
			if !strings.HasSuffix(contPlain, ContinuationGlyph+" ") {
				t.Fatalf("continuation missing marker: %q", contPlain)
			}
			contColored := FormatActiveContPrompt(tc.isAI, tc.recipient, tc.depth, colored)
			if StripANSI(contColored) != contPlain {
				t.Fatalf("colored cont StripANSI = %q, want %q", StripANSI(contColored), contPlain)
			}
		})
	}

	// Lightweight historical glyphs (`› ` for JS, `? ` for AI questions).
	if got := FormatHistoryPrompt(false, 0, true, plain); got != "› " {
		t.Fatalf("history JS prompt = %q, want %q", got, "› ")
	}
	if got := FormatHistoryPrompt(true, 0, true, plain); got != "? " {
		t.Fatalf("history AI prompt = %q, want %q", got, "? ")
	}
	if got := FormatHistoryPrompt(false, 1, false, plain); got != "  › " {
		t.Fatalf("nested history agent JS prompt = %q, want %q", got, "  › ")
	}
	if got := FormatHistoryContPrompt(0, plain); got != "· " {
		t.Fatalf("history cont prompt = %q, want %q", got, "· ")
	}
	if DisplayWidth(FormatHistoryPrompt(false, 1, false, plain)) != DisplayWidth(FormatHistoryContPrompt(1, plain)) {
		t.Fatal("history primary vs cont width mismatch")
	}

	// Speaker headers (monochrome-readable + empty actor neutral degradation).
	if got := FormatSpeakerHeader("", 0, false, plain); got != "" {
		t.Fatalf("empty actor should degrade neutrally, got %q", got)
	}
	if got := FormatSpeakerHeader("doro", 1, false, plain); got != "  ◉ doro" {
		t.Fatalf("speaker header = %q, want %q", got, "  ◉ doro")
	}
	if got := FormatSpeakerHeader("Gemini", 1, true, plain); got != "  ◉ Gemini (延迟)" {
		t.Fatalf("late speaker header = %q, want %q", got, "  ◉ Gemini (延迟)")
	}
	if got := StripANSI(FormatSpeakerHeader("Gemini", 1, true, colored)); got != "  ◉ Gemini (延迟)" {
		t.Fatalf("colored late speaker header stripped = %q", got)
	}
}

func TestRenderHistoryCodeBlockSemantics(t *testing.T) {
	r := NewRenderer(nil, RenderConfig{Color: false, AgentCodeFoldLines: 2})

	qOut, folded := r.RenderHistoryCodeBlock(0, "// 帮我分析\n// 第二行", 0, true, true)
	if folded != 0 || qOut != "? 帮我分析\n· 第二行" {
		t.Fatalf("history question = %q (folded=%d)", qOut, folded)
	}

	jsOut, folded := r.RenderHistoryCodeBlock(0, "const a = 1\na + 2", 0, true, false)
	if folded != 0 || jsOut != "› const a = 1\n· a + 2" {
		t.Fatalf("history human JS = %q (folded=%d)", jsOut, folded)
	}

	agentOut, folded := r.RenderHistoryCodeBlock(1, "const a = 1\nconst b = 2\na + b", 0, false, false)
	if folded != 1 || !strings.Contains(agentOut, "  › const a = 1\n  · const b = 2\n  …已折叠 1 行") {
		t.Fatalf("history folded agent JS = %q (folded=%d)", agentOut, folded)
	}
}

func TestSpeakerSegmentTrackerParityWithTranscriptProjector(t *testing.T) {
	now := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
	sub := SubmissionID{Window: 1, Number: 1}
	proj := NewTranscriptProjector()

	events := []WindowEvent{
		// 1. Human root question -> ShowSpeaker=false
		{Submission: sub, Type: EventInput, SessionID: "s1", VMGeneration: 2, EventID: "e1", Actor: "user", ActorKind: ActorHuman, IsHuman: true, IsCommentOnly: true, FloorDepth: 0, Code: "// 帮我看下", Timestamp: now},
		// 2. doro speaks (start of segment) -> ShowSpeaker=true
		{Submission: sub, Type: EventTextDelta, SessionID: "s1", VMGeneration: 2, EventID: "e2", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Text: "我先看看。", Timestamp: now},
		// 3. doro runs tool (same segment) -> ShowSpeaker=false
		{Submission: sub, Type: EventToolCallStart, SessionID: "s1", VMGeneration: 2, EventID: "e3", CallID: "c1", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Code: "1+1", ToolCall: &agent.ToolCallStartEvent{CallID: "c1", Code: "1+1"}, Timestamp: now},
		// 4. doro asks nested question at depth 2 -> ShowSpeaker=true (floor depth changed)
		{Submission: sub, Type: EventAskPrompt, SessionID: "s1", VMGeneration: 2, EventID: "e4", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 2, AskPrompt: &AskPromptEvent{FromActor: "doro", Question: "确认吗？"}, Timestamp: now},
		// 5. Human replies at depth 2 -> ShowSpeaker=true (nested human)
		{Submission: sub, Type: EventInput, SessionID: "s1", VMGeneration: 2, EventID: "e5", Actor: "user", ActorKind: ActorHuman, IsHuman: true, IsCommentOnly: true, FloorDepth: 2, Code: "// 确认", Timestamp: now},
		// 6. doro resumes at depth 1 -> ShowSpeaker=true (nested ask returned!)
		{Submission: sub, Type: EventTextDelta, SessionID: "s1", VMGeneration: 2, EventID: "e6", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Text: "好的继续。", Timestamp: now},
		// 7. Speaker switches to Gemini -> ShowSpeaker=true
		{Submission: sub, Type: EventTextDelta, SessionID: "s1", VMGeneration: 2, EventID: "e7", Actor: "Gemini", ActorKind: ActorAgent, FloorDepth: 1, Text: "我补充一点。", Timestamp: now},
		// 8. Late packet from old VM generation -> Late=true, Detached=true, ShowSpeaker=true, breaks Gemini continuity
		{Submission: sub, Type: EventBackgroundLogs, SessionID: "s1", VMGeneration: 1, EventID: "e8", Actor: "doro", ActorKind: ActorAgent, FloorDepth: 1, Detached: true, BackgroundLogs: &agent.BackgroundLogsEvent{Entries: []mode.LogEntry{{Level: "log", Message: "late"}}}, Timestamp: now},
		// 9. Gemini resumes after detached/late segment -> ShowSpeaker=true
		{Submission: sub, Type: EventTextDelta, SessionID: "s1", VMGeneration: 2, EventID: "e9", Actor: "Gemini", ActorKind: ActorAgent, FloorDepth: 1, Text: "继续说明。", Timestamp: now},
		// 10. System notice breaks continuity -> ShowSpeaker=false on notice
		{Submission: sub, Type: EventSystemNotice, SessionID: "s1", VMGeneration: 2, EventID: "e10", ActorKind: ActorSystem, FloorDepth: 1, Notice: "checkpoint", Timestamp: now},
		// 11. Gemini resumes after notice -> ShowSpeaker=true
		{Submission: sub, Type: EventTextDelta, SessionID: "s1", VMGeneration: 2, EventID: "e11", Actor: "Gemini", ActorKind: ActorAgent, FloorDepth: 1, Text: "收尾。", Timestamp: now},
		// 12. Legacy empty-actor entry -> neutral ShowSpeaker=false
		{Type: EventTextDelta, EventID: "e12", FloorDepth: 1, Text: "legacy", Timestamp: now},
	}

	for _, ev := range events {
		proj.Apply(ev)
	}
	snap := proj.Snapshot()

	var tracker SpeakerSegmentTracker
	if len(snap.Entries) != len(events) {
		t.Fatalf("expected %d projected entries, got %d", len(events), len(snap.Entries))
	}
	for i, e := range snap.Entries {
		breakOnly := e.Kind == EntryTurnSummary || (e.Kind == EntryNotice && e.Attribution.ActorKind == ActorSystem)
		dec := tracker.Observe(SpeakerSegmentInput{
			Actor:        e.Attribution.Actor,
			ActorKind:    e.Attribution.ActorKind,
			SessionID:    e.Attribution.SessionID,
			VMGeneration: e.Attribution.VMGeneration,
			FloorDepth:   e.Attribution.FloorDepth,
			Detached:     e.Attribution.Detached,
			Late:         e.Attribution.Late,
			BreakOnly:    breakOnly,
		})
		if dec.ShowSpeaker != e.ShowSpeaker || dec.SegmentID != e.SegmentID {
			t.Errorf("entry[%d] (%s actor=%q): tracker=(show=%v seg=%q) != projector=(show=%v seg=%q)",
				i, e.ID, e.Attribution.Actor, dec.ShowSpeaker, dec.SegmentID, e.ShowSpeaker, e.SegmentID)
		}
	}
}
