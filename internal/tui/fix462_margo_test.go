package tui

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/console"
)

func TestFix462_NestedPromptIsolatesTopLevelDraftsAndGuardsToCommand(t *testing.T) {
	var termBuf, outBuf, errBuf bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		// 1. Top-level JS draft saved via Ctrl+/, then submit AI question.
		"const topDraft = 1", keys.CtrlUnderbar,
		"ask agent", keys.Enter,
		// 2. Nested prompt #1: typing `.to Gemini` at depth 1 MUST be returned as
		//    the literal answer (NOT intercepted, does NOT mutate recipient).
		".to Gemini", keys.Enter,
		// 3. Nested prompt #2: toggling Ctrl+/ at depth 1 MUST NOT pull top-level
		//    `const topDraft = 1` into the nested prompt!
		keys.CtrlUnderbar,
		"nestedJS()", keys.Enter,
		// 4. Back at top-level JS: original `const topDraft = 1` MUST still be intact!
		"; topDraft", keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &termBuf, Tty: pilot, Color: false})
	defer ed.Close()

	ui := New(Config{
		Editor:              ed,
		HasModel:            true,
		Stdout:              &outBuf,
		Stderr:              &errBuf,
		AvailableRecipients: func() []string { return []string{"doro", "Gemini"} },
	})
	defer ui.Close()

	// Step 1: top-level AI submission after saving JS draft.
	code1, cls1, err := ui.readSubmission(t.Context(), 0)
	if err != nil || cls1.Kind != console.InputCommentOnly || cls1.CommentText != "ask agent" || code1 != "// ask agent" {
		t.Fatalf("step 1 = (%q, %+v, %v)", code1, cls1, err)
	}

	// Step 2: nested prompt receives `.to Gemini` as literal answer, global recipient stays "doro".
	ans1, clsA1, err := ui.PromptAnswer(t.Context(), "doro", 1, "Q1?", false)
	if err != nil || clsA1.CommentText != ".to Gemini" || ans1 != "// .to Gemini" {
		t.Fatalf("nested .to answer = (%q, %+v, %v)", ans1, clsA1, err)
	}
	if ui.ActiveRecipient() != "doro" {
		t.Fatalf("nested .to mutated global recipient to %q", ui.ActiveRecipient())
	}

	// Step 3: nested Ctrl+/ toggles to JS without leaking `const topDraft = 1`.
	ans2, clsA2, err := ui.PromptAnswer(t.Context(), "doro", 1, "Q2?", false)
	if err != nil || clsA2.Kind != console.InputCode || ans2 != "nestedJS()" {
		t.Fatalf("nested JS answer leaked top-level draft: (%q, %+v, %v)", ans2, clsA2, err)
	}

	// Step 4: top-level JS still has exact preserved draft `const topDraft = 1`.
	code4, cls4, err := ui.readSubmission(t.Context(), 0)
	if err != nil || cls4.Kind != console.InputCode || code4 != "const topDraft = 1; topDraft" {
		t.Fatalf("top-level JS draft corrupted after nested prompt: (%q, %+v, %v)", code4, cls4, err)
	}
}

func TestFix462_RejectedAIRecipientPreservesCursorPosition(t *testing.T) {
	var geminiOnline atomic.Bool
	geminiOnline.Store(true)

	var termBuf, outBuf, errBuf bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		".to Gemini", keys.Enter,
		"重要草稿", keys.Left, keys.Left, // cursor between "重要" and "草稿"
		keys.Enter, // rejected while Gemini is offline
		"!",        // inserted at preserved middle cursor -> "重要!草稿"
		keys.Enter,
	}}
	pilot.OnGetKey = func(p *auto.Pilot) error {
		if len(p.Text) == 3 && p.Text[0] == keys.Enter && p.Text[1] == "!" {
			geminiOnline.Store(false)
		}
		if len(p.Text) == 2 && p.Text[0] == "!" {
			geminiOnline.Store(true)
		}
		return nil
	}

	ed := NewReadlineEditor(ReadlineConfig{Writer: &termBuf, Tty: pilot, Color: false})
	defer ed.Close()

	ui := New(Config{
		Editor:   ed,
		HasModel: true,
		Stdout:   &outBuf,
		Stderr:   &errBuf,
		RecipientValidator: func(name string) (bool, string) {
			if name == "doro" || (name == "Gemini" && geminiOnline.Load()) {
				return true, ""
			}
			return false, "已离线"
		},
	})
	defer ui.Close()

	_, cls, err := ui.readSubmission(t.Context(), 0)
	if err != nil {
		t.Fatalf("readSubmission: %v", err)
	}
	if cls.CommentText != "重要!草稿" {
		t.Fatalf("cursor position was lost on rejected AI submit: got %q, want %q", cls.CommentText, "重要!草稿")
	}
}

func TestFix462_DetailRecallDoesNotInterceptAIModeOrCommentsOrPaste(t *testing.T) {
	var termBuf, outBuf, errBuf bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		// 1. Pure JS comment `// .trace` must be submitted to backend, NOT intercepted!
		"// .trace", keys.Enter,
		// 2. Pasted `.trace` in JS mode must be submitted to backend, NOT intercepted!
		"\x1b[200~.trace\x1b[201~", keys.Enter,
		// 3. AI mode `.receipts` must be submitted to backend as AI question, NOT intercepted!
		keys.CtrlUnderbar,
		".receipts", keys.Enter,
		// 4. Switch back to JS and invoke bare `.trace` -> intercepted locally (NOT submitted)!
		keys.CtrlUnderbar,
		".trace", keys.Enter,
		"exit(0)", keys.Enter,
	}}
	ed := NewReadlineEditor(ReadlineConfig{Writer: &termBuf, Tty: pilot, Color: false})
	defer ed.Close()

	var submitted []string
	ui := New(Config{
		Editor:    ed,
		HasModel:  true,
		Stdout:    &outBuf,
		Stderr:    &errBuf,
		LookupEnv: func(k string) (string, bool) { return "1", k == "NO_COLOR" },
		Backend: console.WindowBackendFunc{
			SubmitFunc: func(_ context.Context, req console.SubmitRequest, _ func(console.WindowEvent) error) (console.SubmitOutcome, error) {
				submitted = append(submitted, req.Code)
				if req.Code == "exit(0)" {
					return console.SubmitOutcome{Exit: true}, nil
				}
				return console.SubmitOutcome{}, nil
			},
		},
	})
	defer ui.Close()

	if err := ui.Run(t.Context()); err != nil {
		t.Fatalf("ui.Run: %v", err)
	}
	want := []string{"// .trace", ".trace", "// .receipts", "exit(0)"}
	if !slices.Equal(submitted, want) {
		t.Fatalf("submitted mismatch:\ngot:  %q\nwant: %q", submitted, want)
	}
	if !strings.Contains(outBuf.String(), "no execution trace recorded") {
		t.Fatalf("expected bare JS .trace to invoke local recall, out:\n%s", outBuf.String())
	}
}
