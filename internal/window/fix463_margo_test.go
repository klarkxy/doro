package window

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

// TestFix463TakeoverTurnScopedSideEffectsAndDeltaRevoked verifies Findings #13 and #23:
// - Takeover reports ONLY side effects from the interrupted turn (not earlier finished turns).
// - Repeated Takeover in the same turn reports delta revoked approvals (0 on 2nd call).
func TestFix463TakeoverTurnScopedSideEffectsAndDeltaRevoked(t *testing.T) {
	dir := t.TempDir()
	buildRes, err := hostcap.Build(t.Context(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		TrustMode:      true,
		WorkDir:        dir,
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	t.Cleanup(func() { _ = buildRes.Close() })

	wg := approval.NewWriteGuard()
	w, err := New(Config{
		WorkDir:    dir,
		WorkDirs:   []string{dir},
		HostCaps:   []string{"fs"},
		WriteGuard: wg,
		ModeOptions: mode.Options{
			Modules: buildRes.Registry,
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	// Turn 1: writes earlier.txt and finishes cleanly.
	if _, err := w.Submit(t.Context(), console.SubmitRequest{
		Actor: "user",
		Code:  `await require("node:fs/promises").writeFile("earlier.txt", "turn1")`,
	}, nil); err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "earlier.txt")); err != nil || string(data) != "turn1" {
		t.Fatalf("expected earlier.txt written, got %q err=%v", string(data), err)
	}

	// Turn 2: does NO writes, sleeps while holding floor, then gets taken over twice.
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_, _ = w.Submit(t.Context(), console.SubmitRequest{
			Actor: "user",
			Code:  `await sleep(5000)`,
		}, nil)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if w.Session() != nil && w.Session().FloorDepth() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	res1 := w.Takeover(t.Context())
	if len(res1.SideEffects) != 0 {
		t.Fatalf("Takeover leaked prior turn's side effects: %+v", res1.SideEffects)
	}
	// Second Takeover reports 0 delta revoked approvals.
	res2 := w.Takeover(t.Context())
	if res2.RevokedApprovals != 0 {
		t.Fatalf("expected 0 delta revoked approvals on 2nd takeover, got %d", res2.RevokedApprovals)
	}
	<-doneCh
}

// TestFix463JSDocCommentsPendingMountUTF8AutoNameAndExportJS verifies Findings #14, #15, #16, and #17.
func TestFix463JSDocCommentsPendingMountUTF8AutoNameAndExportJS(t *testing.T) {
	client := dynamicMockClient{
		fn: func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			reply := "reply:" + req.Model
			if emit != nil {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: reply})
			}
			return llm.Response{Model: req.Model, Content: reply, StopReason: llm.StopReasonEndTurn}, nil
		},
	}
	w, err := New(Config{
		Agent: &DoroConfig{
			Client:        client,
			Model:         "main-model",
			AllowedModels: []string{"main-model", "aαααααααααααα", "other-model"},
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	// Finding #14: JSDoc tags like @author, @since, @eslint-disable forward cleanly to default recipient!
	for _, comment := range []string{"// @author Alice", "// @since 1.0", "// @eslint-disable no-console"} {
		if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: comment}, nil); err != nil {
			t.Fatalf("JSDoc comment %q failed unexpectedly: %v", comment, err)
		}
	}

	// Finding #16: doro.new({model}) with multi-byte UTF-8 > 24 bytes must NEVER infinite-loop!
	ctxShort, cancelShort := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancelShort()
	if _, err := w.Submit(ctxShort, console.SubmitRequest{
		Code: `doro.new({ model: "aαααααααααααα" }).name`,
	}, nil); err != nil {
		t.Fatalf("UTF-8 auto-named doro.new failed or hung: %v", err)
	}

	// Finding #15: Participant invited while a turn is running gets its JS global
	// mounted automatically before the next eval (no VM rebuild needed).
	turnStarted := make(chan struct{})
	turnDone := make(chan error, 1)
	go func() {
		_, sErr := w.Submit(t.Context(), console.SubmitRequest{
			Code: `await sleep(120); "slept"`,
		}, func(ev console.WindowEvent) error {
			select {
			case <-turnStarted:
			default:
				close(turnStarted)
			}
			return nil
		})
		turnDone <- sErr
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if w.Session() != nil && w.Session().FloorDepth() > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, _, err := w.InviteParticipant(InviteParticipantOptions{
		Name:  "latejoin",
		Model: "other-model",
	}); err != nil {
		t.Fatalf("InviteParticipant during active turn: %v", err)
	}
	if err := <-turnDone; err != nil {
		t.Fatalf("active turn failed: %v", err)
	}
	var typeofEvs []console.WindowEvent
	if _, err := w.Submit(t.Context(), console.SubmitRequest{
		Code: `typeof latejoin.ask`,
	}, func(ev console.WindowEvent) error {
		typeofEvs = append(typeofEvs, ev)
		return nil
	}); err != nil {
		t.Fatalf("checking latejoin global failed: %v", err)
	}
	rawTypeof, _ := json.Marshal(typeofEvs)
	if !strings.Contains(string(rawTypeof), "function") {
		t.Fatalf("expected latejoin.ask to be mounted as a function without VM rebuild, got %s", string(rawTypeof))
	}

	// Finding #17: ExportJS NEVER silently rewrites non-JS-identifier TargetActor to doro.ask()!
	if _, _, err := w.InviteParticipant(InviteParticipantOptions{
		Name:  "my-agent",
		Model: "other-model",
	}); err != nil {
		t.Fatalf("InviteParticipant my-agent: %v", err)
	}
	if _, err := w.Submit(t.Context(), console.SubmitRequest{
		Code: `// @my-agent 2+2`,
	}, nil); err != nil {
		t.Fatalf("ask @my-agent failed: %v", err)
	}
	exported := w.Record().ExportJS()
	if strings.Contains(exported, `await doro.ask("2+2")`) {
		t.Fatalf("ExportJS silently rerouted @my-agent to doro.ask():\n%s", exported)
	}
	if !strings.Contains(exported, `"my-agent"`) {
		t.Fatalf("ExportJS lost true target participant my-agent:\n%s", exported)
	}

	// R2 #11: Invited participant whose name matches a JSDoc tag (e.g. "note")
	// MUST receive @note prompts instead of being silently rerouted to doro!
	if _, _, err := w.InviteParticipant(InviteParticipantOptions{
		Name:  "note",
		Model: "other-model",
	}); err != nil {
		t.Fatalf("InviteParticipant note: %v", err)
	}
	var noteEvs []console.WindowEvent
	if _, err := w.Submit(t.Context(), console.SubmitRequest{
		Code: `// @note check this`,
	}, func(ev console.WindowEvent) error {
		noteEvs = append(noteEvs, ev)
		return nil
	}); err != nil {
		t.Fatalf("@note submit failed: %v", err)
	}
	rawNote, _ := json.Marshal(noteEvs)
	if !strings.Contains(string(rawNote), "reply:other-model") {
		t.Fatalf("expected @note to route to invited participant 'note' (other-model), got %s", string(rawNote))
	}

	// R2 #12: doro.new({name}) colliding with an existing globalThis variable
	// MUST preserve globalThis[name] AND report js_global === false!
	var collisionEvs []console.WindowEvent
	if _, err := w.Submit(t.Context(), console.SubmitRequest{
		Code: `globalThis.existingData = 42; const h = doro.new({ name: "existingData", model: "other-model" }); JSON.stringify({ jsGlobal: h.js_global, kept: globalThis.existingData })`,
	}, func(ev console.WindowEvent) error {
		collisionEvs = append(collisionEvs, ev)
		return nil
	}); err != nil {
		t.Fatalf("collision doro.new failed: %v", err)
	}
	rawColl, _ := json.Marshal(collisionEvs)
	if !strings.Contains(string(rawColl), `\"jsGlobal\":false`) || !strings.Contains(string(rawColl), `\"kept\":42`) {
		t.Fatalf("expected js_global=false and existingData=42 preserved, got %s", string(rawColl))
	}
}
