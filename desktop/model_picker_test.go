package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/llm"
)

func configuredModelWorkspace(t *testing.T, dir, home string, cfgObj map[string]any, client llm.Client, extraArgs ...string) (*workspace, string) {
	t.Helper()
	cfgPath := filepath.Join(home, "config.json")
	if cfgObj != nil {
		data, err := json.Marshal(cfgObj)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"--workdir", dir, "--max-steps", "4", "--max-duration", "60s", "--max-tool-calls", "2", "--confine-workdir"}
	if cfgObj != nil {
		args = append([]string{"--config", cfgPath}, args...)
	}
	args = append(args, extraArgs...)
	open := configured(func(app *cli.App) {
		app.LLMClient = client
		app.Getenv = func(k string) string {
			switch k {
			case "DORO_API_KEY":
				if cfgObj != nil {
					return "sk-secret-fixture-999999"
				}
			case "APPDATA", "HOME", "USERPROFILE", "XDG_CONFIG_HOME":
				return home
			}
			return ""
		}
	}, args...)
	a, err := workspaceWith(dir, "", open)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.close)
	return a, cfgPath
}

func TestModelPickerSearchProviderDisambiguationAndKeyboard(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	cfg := map[string]any{
		"protocol": "openai",
		"provider": "openai",
		"model":    "openai/gpt-4o",
		"models": []string{
			"openai/gpt-4o",
			"openrouter/gpt-4o",
			"anthropic/claude-sonnet-4",
		},
		"base_url": "http://127.0.0.1:3425/v1",
		"model_options": map[string]any{
			"openai/gpt-4o": map[string]any{
				"capabilities": map[string]any{"reasoning": false},
			},
			"openrouter/gpt-4o": map[string]any{
				"capabilities": map[string]any{"reasoning": true},
			},
			"anthropic/claude-sonnet-4": map[string]any{
				"capabilities": map[string]any{"reasoning": true},
			},
		},
	}
	a, _ := configuredModelWorkspace(t, dir, home, cfg, mockAgent())
	tt := ui.NewTester(a.view, 1180, 780)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	p := a.active()
	if p.win.Doro() == nil {
		t.Fatal("expected configured doro participant")
	}

	// Preserve both AI draft and JS draft across opening, searching, cancelling, and selecting.
	tt.Type("ai draft keep")
	switchMode(t, tt, p, false)
	tt.Type("const jsDraftKeep = 10")
	switchMode(t, tt, p, true)

	// Duplicate model name ("gpt-4o") must be disambiguated with provider on trigger & catalog.
	if got := p.formatModelDisplay("openai/gpt-4o"); !strings.Contains(got, "openai") || !strings.Contains(got, "gpt-4o") {
		t.Fatalf("duplicate model display not disambiguated: %q", got)
	}
	if got := p.formatModelDisplay("anthropic/claude-sonnet-4"); got != "claude-sonnet-4" {
		t.Fatalf("unique model display=%q want claude-sonnet-4", got)
	}

	// Open picker, verify provider grouping & non-reasoning message for openai/gpt-4o.
	if err := tt.Click("选择模型"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("openai") || !tt.HasText("openrouter") || !tt.HasText("当前模型不支持推理强度设置") {
		t.Fatalf("picker missing provider disambiguation or unsupported-effort notice: %v", tt.Texts())
	}
	capture(t, tt, "model-picker-providers")

	// Escape must close picker, preserve AI draft, and restore inline prompt focus.
	tt.Key(0, ui.KeyEscape)
	tt.Advance(250 * time.Millisecond)
	if a.picker.Peek() {
		t.Fatal("picker stayed open after Escape")
	}
	tt.Type("!")
	if p.draft.String() != "ai draft keep!" {
		t.Fatalf("draft/focus lost after Escape: %q", p.draft.String())
	}

	// Reopen picker, search by provider + model token ("openrouter gpt-4o"), and confirm with Enter.
	if err := tt.Click("选择模型"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(250 * time.Millisecond)
	tt.Type("openrouter gpt-4o")
	tt.Advance(150 * time.Millisecond)
	tt.Key(0, ui.KeyEnter)
	tt.Advance(250 * time.Millisecond)

	if a.picker.Peek() {
		t.Fatal("picker stayed open after Enter selection")
	}
	if got := p.win.Doro().Status().Model; got != "openrouter/gpt-4o" {
		t.Fatalf("keyboard Enter did not select openrouter/gpt-4o, got %q", got)
	}
	// Focus must be back on inline prompt without losing AI or JS draft.
	tt.Type("?")
	if p.draft.String() != "ai draft keep!?" {
		t.Fatalf("AI draft/focus corrupted after keyboard pick: %q", p.draft.String())
	}
	switchMode(t, tt, p, false)
	if p.draft.String() != "const jsDraftKeep = 10" {
		t.Fatalf("JS draft lost after model pick: %q", p.draft.String())
	}

	// Reopen picker and test ArrowDown + ArrowUp keyboard navigation across models.
	if err := tt.Click("选择模型"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(250 * time.Millisecond)
	// Reasoning-capable openrouter/gpt-4o must now show CrychicUI effort segments ("高") instead of unsupported message.
	if !tt.HasText("推理强度") || !tt.HasText("高") {
		t.Fatalf("reasoning effort segments missing for openrouter/gpt-4o: %v", tt.Texts())
	}
	if err := tt.Click("高"); err != nil {
		t.Fatalf("clicking effort segment failed: %v", err)
	}
	tt.Advance(200 * time.Millisecond)
	if got := p.win.Doro().Status().Effort.Effective(); got != llm.EffortHigh {
		t.Fatalf("effort after clicking 高 = %q want high", got)
	}

	// Move highlight with ArrowDown twice (0 -> 1 -> 2 = anthropic/claude-sonnet-4) and Enter.
	tt.Key(0, ui.KeyDown)
	tt.Key(0, ui.KeyDown)
	tt.Advance(100 * time.Millisecond)
	tt.Key(0, ui.KeyEnter)
	tt.Advance(250 * time.Millisecond)
	if got := p.win.Doro().Status().Model; got != "anthropic/claude-sonnet-4" {
		t.Fatalf("ArrowDown+Enter model=%q want anthropic/claude-sonnet-4", got)
	}

	// Verify interleaved provider ordering keeps keyboard ArrowDown aligned with visual grouped order.
	interleaved := []modelCatalogItem{
		{ID: "openai/a", Provider: "openai", Model: "a"},
		{ID: "anthropic/b", Provider: "anthropic", Model: "b"},
		{ID: "openai/c", Provider: "openai", Model: "c"},
	}
	flat := flattenModelGroups(groupModelCatalog(interleaved))
	if len(flat) != 3 || flat[0].ID != "openai/a" || flat[1].ID != "openai/c" || flat[2].ID != "anthropic/b" {
		t.Fatalf("interleaved visual flatten order mismatch: %+v", flat)
	}
}

func TestModelPickerMultiWindowIsolationAndVMVariables(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	cfg := map[string]any{
		"protocol": "openai",
		"provider": "openai",
		"model":    "gpt-fast",
		"models":   []string{"gpt-fast", "gpt-think"},
		"base_url": "http://127.0.0.1:3425/v1",
		"model_options": map[string]any{
			"gpt-fast":  map[string]any{"capabilities": map[string]any{"reasoning": false}},
			"gpt-think": map[string]any{"capabilities": map[string]any{"reasoning": true}},
		},
	}
	a, _ := configuredModelWorkspace(t, dir, home, cfg, mockAgent())
	tt := ui.NewTester(a.view, 1180, 780)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	w1 := a.active()
	switchMode(t, tt, w1, false)
	runLine(t, tt, w1, "const keptVMVar = 77")
	vmBefore, ok := w1.win.LiveVM()
	if !ok {
		t.Fatal("w1 VM not live")
	}

	// Open second window and verify independent model & effort state.
	if err := a.addSheet(); err != nil {
		t.Fatal(err)
	}
	tt.Advance(250 * time.Millisecond)
	w2 := a.active()
	if w2.id == w1.id {
		t.Fatal("second window did not open")
	}

	// Switch w2 to gpt-think + high effort; w1 must remain gpt-fast with default effort.
	if err := w2.selectModel("gpt-think"); err != nil {
		t.Fatal(err)
	}
	if err := w2.setEffort(llm.EffortHigh); err != nil {
		t.Fatal(err)
	}
	if w1.win.Doro().Status().Model != "gpt-fast" || w1.win.Doro().Status().Effort.Effective() != llm.EffortDefault {
		t.Fatalf("w2 switch leaked into w1: %+v", w1.win.Doro().Status())
	}
	if w2.win.Doro().Status().Model != "gpt-think" || w2.win.Doro().Status().Effort.Effective() != llm.EffortHigh {
		t.Fatalf("w2 switch not applied: %+v", w2.win.Doro().Status())
	}

	// Switch w1 to gpt-think and back to gpt-fast: JS VM variable & generation must stay intact.
	a.selectWindow(w1.id)
	tt.Advance(200 * time.Millisecond)
	if err := w1.selectModel("gpt-think"); err != nil {
		t.Fatal(err)
	}
	if err := w1.setEffort(llm.EffortMedium); err != nil {
		t.Fatal(err)
	}
	// Switching back to non-reasoning gpt-fast must disallow effort.
	if err := w1.selectModel("gpt-fast"); err != nil {
		t.Fatal(err)
	}
	if w1.win.Doro().CanSetReasoningEffort() || w1.setEffort(llm.EffortHigh) == nil {
		t.Fatal("non-reasoning model accepted effort after switch")
	}

	vmAfter, ok := w1.win.LiveVM()
	if !ok || vmAfter.Generation != vmBefore.Generation {
		t.Fatalf("model switch reset VM generation: before=%+v after=%+v", vmBefore, vmAfter)
	}
	runLine(t, tt, w1, "keptVMVar + 23")
	if !tt.HasExactText("100") {
		t.Fatalf("JS VM variable lost after model switch: %v", tt.Texts())
	}
}

func TestModelPickerMidRunSwitchAppliesNextTurn(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	turn1Entered := make(chan struct{})
	releaseTurn1 := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseTurn1) }) }
	t.Cleanup(release)
	var reqMu sync.Mutex
	var recorded []struct {
		model  string
		effort llm.ReasoningEffort
	}
	client := llm.NewMockClient(
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			reqMu.Lock()
			recorded = append(recorded, struct {
				model  string
				effort llm.ReasoningEffort
			}{req.Model, req.Effort})
			reqMu.Unlock()
			close(turn1Entered)
			<-releaseTurn1
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "turn1-done"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "turn1-done", StopReason: llm.StopReasonEndTurn}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			reqMu.Lock()
			recorded = append(recorded, struct {
				model  string
				effort llm.ReasoningEffort
			}{req.Model, req.Effort})
			reqMu.Unlock()
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "turn2-done"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "turn2-done", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	cfg := map[string]any{
		"protocol": "openai",
		"provider": "openai",
		"model":    "gpt-first",
		"models":   []string{"gpt-first", "gpt-next"},
		"base_url": "http://127.0.0.1:3425/v1",
		"model_options": map[string]any{
			"gpt-first": map[string]any{"capabilities": map[string]any{"reasoning": true}},
			"gpt-next":  map[string]any{"capabilities": map[string]any{"reasoning": true}},
		},
	}
	a, _ := configuredModelWorkspace(t, dir, home, cfg, client)
	tt := ui.NewTester(a.view, 1180, 780)
	t.Cleanup(tt.Close)
	tt.Advance(300 * time.Millisecond)

	p := a.active()
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "const persistAcrossRun = 'still-here'")
	switchMode(t, tt, p, true)

	// Start Turn 1.
	tt.Type("first request")
	tt.Key(0, ui.KeyEnter)
	select {
	case <-turn1Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("turn 1 never started")
	}
	tt.Frame()

	// Switch model & effort WHILE Turn 1 is actively running.
	if err := p.selectModel("gpt-next"); err != nil {
		t.Fatalf("mid-run selectModel failed: %v", err)
	}
	if err := p.setEffort(llm.EffortHigh); err != nil {
		t.Fatalf("mid-run setEffort failed: %v", err)
	}
	// Active run must NOT be cancelled or mutated.
	if p.run.Peek() == nil {
		t.Fatal("mid-run switch cancelled active run")
	}
	if got := p.win.Doro().Status().Model; got != "gpt-first" {
		t.Fatalf("mid-run switch mutated active model to %q", got)
	}
	if p.pendingModel.Peek() != "gpt-next" || !p.pendingEffortSet.Peek() || p.pendingEffort.Peek() != llm.EffortHigh {
		t.Fatalf("pending switch state missing: model=%q effSet=%t eff=%q", p.pendingModel.Peek(), p.pendingEffortSet.Peek(), p.pendingEffort.Peek())
	}

	// Complete Turn 1 -> queued model & effort must auto-apply for Turn 2.
	release()
	waitIdle(t, tt, p)
	if got := p.win.Doro().Status().Model; got != "gpt-next" {
		t.Fatalf("post-turn1 active model=%q want gpt-next", got)
	}
	if got := p.win.Doro().Status().Effort.Effective(); got != llm.EffortHigh {
		t.Fatalf("post-turn1 active effort=%q want high", got)
	}

	// Submit Turn 2 and verify exact wire request used gpt-next + high effort.
	tt.Type("second request")
	tt.Key(0, ui.KeyEnter)
	waitIdle(t, tt, p)

	reqMu.Lock()
	defer reqMu.Unlock()
	if len(recorded) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(recorded))
	}
	if recorded[0].model != "gpt-first" {
		t.Fatalf("turn 1 wire model=%q want gpt-first", recorded[0].model)
	}
	if recorded[1].model != "gpt-next" || recorded[1].effort != llm.EffortHigh {
		t.Fatalf("turn 2 wire request=%+v want gpt-next/high", recorded[1])
	}

	// JS variable created before Turn 1 must still exist untouched.
	switchMode(t, tt, p, false)
	runLine(t, tt, p, "persistAcrossRun")
	if !tt.HasText("still-here") {
		t.Fatalf("VM variable lost across mid-run switch: %v", tt.Texts())
	}
}

func TestNoModelBrokenConfigAndOfflineDegradation(t *testing.T) {
	// 1. First-run missing config -> pure JS mode + header status popover + JS & history intact.
	dir1, home1 := t.TempDir(), t.TempDir()
	a1, _ := configuredModelWorkspace(t, dir1, home1, nil, nil)
	tt1 := ui.NewTester(a1.view, 1100, 720)
	t.Cleanup(tt1.Close)
	tt1.Advance(300 * time.Millisecond)

	p1 := a1.active()
	if p1.win.Doro() != nil || p1.ai.Peek() || p1.modelState.Peek() != modelStateMissing {
		t.Fatalf("unexpected first-run state: doro=%v ai=%t state=%q", p1.win.Doro() != nil, p1.ai.Peek(), p1.modelState.Peek())
	}
	if !tt1.HasText("未配置模型 · 仅 JS") {
		t.Fatalf("missing no-model header indicator: %v", tt1.Texts())
	}
	runLine(t, tt1, p1, "const firstRunJS = 6 * 7; firstRunJS")
	if !tt1.HasExactText("42") {
		t.Fatalf("JS broken on first-run missing config: %v", tt1.Texts())
	}
	if err := tt1.Click("选择模型"); err != nil {
		t.Fatal(err)
	}
	tt1.Advance(250 * time.Millisecond)
	if !tt1.HasText("模型未就绪") || !tt1.HasText("仅 JS 模式") {
		t.Fatalf("degraded popover missing guidance: %v", tt1.Texts())
	}
	capture(t, tt1, "model-picker-degraded")
	tt1.Key(0, ui.KeyEscape)
	tt1.Advance(200 * time.Millisecond)

	// 2. Broken JSON config with embedded secret -> never leaks secret, preserves JS, recovers on new window once fixed.
	const brokenSecret = "sk-broken-secret-88888"
	const liveSecret = "sk-live-secret-77777"
	dir2, home2 := t.TempDir(), t.TempDir()
	badCfgPath := filepath.Join(home2, "config.json")
	if err := os.WriteFile(badCfgPath, []byte(`{"api_key":"`+brokenSecret+`",bad_json}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a2, err := workspaceWith(dir2, "", configured(func(app *cli.App) {
		app.LLMClient = mockAgent()
		app.Getenv = func(k string) string {
			switch k {
			case "HOME", "APPDATA", "USERPROFILE", "XDG_CONFIG_HOME":
				return home2
			}
			return ""
		}
	}, "--config", badCfgPath, "--workdir", dir2))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a2.close)
	tt2 := ui.NewTester(a2.view, 1100, 720)
	t.Cleanup(tt2.Close)
	tt2.Advance(300 * time.Millisecond)

	p2 := a2.active()
	if p2.modelState.Peek() != modelStateBroken || tt2.HasText(brokenSecret) {
		t.Fatalf("broken config state=%q or secret leaked: %v", p2.modelState.Peek(), tt2.Texts())
	}
	runLine(t, tt2, p2, "const survivedBroken = 'ok-js'")
	if !tt2.HasText("配置异常 · 仅 JS") {
		t.Fatalf("missing broken-config header pill: %v", tt2.Texts())
	}
	// Repair config file on disk and click "新建窗口检测配置" via popover -> new window picks up model while old JS window stays intact.
	goodJSON := `{"protocol":"openai","model":"recovered-model","api_key":"` + liveSecret + `","base_url":"http://127.0.0.1:3425/v1"}`
	if err := os.WriteFile(badCfgPath, []byte(goodJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tt2.Click("选择模型"); err != nil {
		t.Fatal(err)
	}
	tt2.Advance(200 * time.Millisecond)
	if err := tt2.Click("新建窗口检测配置"); err != nil {
		t.Fatal(err)
	}
	tt2.Advance(300 * time.Millisecond)
	p2New := a2.active()
	if p2New.id == p2.id || p2New.win.Doro() == nil || p2New.model.Peek() != "recovered-model" {
		t.Fatalf("recovery new window failed: id=%q doro=%v model=%q", p2New.id, p2New.win.Doro() != nil, p2New.model.Peek())
	}
	if tt2.HasText(liveSecret) {
		t.Fatal("live API key leaked into UI after config recovery")
	}

	// 3. Offline / network transport error containing a bearer token -> redacts token,
	// shows recoverable banner, switching to JS keeps existing VM variables & history.
	dir3, home3 := t.TempDir(), t.TempDir()
	offlineClient := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
			return llm.Response{}, errors.New("dial tcp 127.0.0.1:443: connection refused (Authorization: Bearer sk-offline-leak-55555)")
		},
	)
	cfg3 := map[string]any{
		"protocol": "openai",
		"provider": "openai",
		"model":    "offline-model",
		"base_url": "http://127.0.0.1:3425/v1",
	}
	a3, _ := configuredModelWorkspace(t, dir3, home3, cfg3, offlineClient)
	tt3 := ui.NewTester(a3.view, 1100, 720)
	t.Cleanup(tt3.Close)
	tt3.Advance(300 * time.Millisecond)

	p3 := a3.active()
	switchMode(t, tt3, p3, false)
	runLine(t, tt3, p3, "const preOffline = 314")
	switchMode(t, tt3, p3, true)
	tt3.Type("hello while offline")
	tt3.Key(0, ui.KeyEnter)
	waitIdle(t, tt3, p3)
	tt3.Advance(200 * time.Millisecond)

	if tt3.HasText("sk-offline-leak-55555") || strings.Contains(p3.modelError.Peek(), "sk-offline-leak-55555") {
		t.Fatalf("offline error leaked secret: err=%q texts=%v", p3.modelError.Peek(), tt3.Texts())
	}
	if p3.modelError.Peek() == "" || !tt3.HasText("切到 JS 模式") {
		t.Fatalf("expected recoverable offline banner: err=%q texts=%v", p3.modelError.Peek(), tt3.Texts())
	}
	// IME composition must guard the banner's switch-to-JS button.
	tt3.Compose("zhongwen", 8)
	if err := tt3.Click("切到 JS 模式"); err != nil {
		t.Fatal(err)
	}
	if !p3.ai.Peek() {
		t.Fatal("error banner switched mode during IME composition")
	}
	tt3.Compose("", 0)
	tt3.Frame()
	if err := tt3.Click("切到 JS 模式"); err != nil {
		t.Fatal(err)
	}
	tt3.Advance(200 * time.Millisecond)
	if p3.ai.Peek() {
		t.Fatal("failed to switch to JS mode from offline error banner")
	}
	runLine(t, tt3, p3, "preOffline + 1")
	if !tt3.HasExactText("315") {
		t.Fatalf("JS VM variable lost after offline error recovery: %v", tt3.Texts())
	}
}
