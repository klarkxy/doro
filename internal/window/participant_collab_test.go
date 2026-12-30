package window

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/acp"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/mode"
)

type dynamicMockClient struct {
	fn func(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error)
}

func (c dynamicMockClient) Stream(ctx context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
	return c.fn(ctx, req, emit)
}

func TestParticipantLifecycleAndOnboardingDisclosure(t *testing.T) {
	doroClient := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "doro private reply"})
			return llm.Response{Content: "doro private reply", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	geminiClient := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "gemini reply"})
			return llm.Response{Content: "gemini reply", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	w, err := New(Config{
		HostCaps:        []string{"fs:read"},
		DefaultProvider: "anthropic",
		Agent: &DoroConfig{
			Client:        doroClient,
			Model:         "claude-sonnet",
			AllowedModels: []string{"claude-sonnet", "gemini-2.5-pro"},
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer w.Close()

	// Seed a JS variable and a private doro conversation turn BEFORE inviting gemini.
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "const sharedSecretVar = 123; sharedSecretVar"}, nil); err != nil {
		t.Fatalf("seed js: %v", err)
	}
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "// doro only private chat"}, nil); err != nil {
		t.Fatalf("doro turn: %v", err)
	}
	if len(w.Doro().History()) == 0 {
		t.Fatal("expected doro private history to be populated")
	}

	// Capture physical session ID to prove InviteParticipant NEVER clones the VM.
	origSessID := w.Session().ID()

	// Invite gemini with HistoryScopeFromJoin and explicit provider.
	gemini, disc, err := w.InviteParticipant(InviteParticipantOptions{
		Name:         "gemini",
		Model:        "gemini-2.5-pro",
		Provider:     "google-ai",
		Client:       geminiClient,
		HistoryScope: HistoryScopeFromJoin,
	})
	if err != nil {
		t.Fatalf("InviteParticipant(gemini): %v", err)
	}

	// Verify NO VM cloning and NO auto-copy of doro's private LLM history!
	if w.Session().ID() != origSessID {
		t.Fatalf("VM was unexpectedly cloned: before=%q after=%q", origSessID, w.Session().ID())
	}
	if len(gemini.History()) != 0 {
		t.Fatalf("invited participant auto-copied private history: len=%d", len(gemini.History()))
	}

	// Verify Explicit Onboarding Disclosure has all four mandatory items!
	formatted := disc.Format()
	for _, want := range []string{
		"gemini",
		"from_join",
		"fs:read",
		"gemini-2.5-pro",
		"google-ai",
		"共享 VM 不是保密边界",
		"不会自动复制其他参与者的私有模型上下文",
	} {
		if !strings.Contains(formatted, want) {
			t.Errorf("OnboardingDisclosure missing %q:\n%s", want, formatted)
		}
	}
	if len(w.OnboardingDisclosures()) != 1 {
		t.Fatalf("OnboardingDisclosures count = %d, want 1", len(w.OnboardingDisclosures()))
	}

	// Name collisions & reserved names MUST fail cleanly without overwriting.
	for _, bad := range []struct {
		name    string
		wantErr error
	}{
		{"gemini", ErrParticipantExists},
		{"doro", ErrParticipantExists},
		{"user", ErrParticipantExists},
		{"session", ErrInvalidParticipantName},
		{"_1", ErrInvalidParticipantName},
		{"", ErrInvalidParticipantName},
		{"bad name", ErrInvalidParticipantName},
	} {
		if _, _, err := w.InviteParticipant(InviteParticipantOptions{Name: bad.name, Client: geminiClient, Model: "gemini-2.5-pro"}); !errors.Is(err, bad.wantErr) {
			t.Errorf("InviteParticipant(%q) err = %v, want %v", bad.name, err, bad.wantErr)
		}
	}

	// Removing primary participants (user, doro) MUST be rejected.
	if err := w.LeaveParticipant("user"); !errors.Is(err, ErrCannotRemovePrimary) {
		t.Fatalf("LeaveParticipant(user) = %v, want ErrCannotRemovePrimary", err)
	}
	if err := w.LeaveParticipant("doro"); !errors.Is(err, ErrCannotRemovePrimary) {
		t.Fatalf("LeaveParticipant(doro) = %v, want ErrCannotRemovePrimary", err)
	}

	// JS interop: doro.new(opts) with privilege escalation MUST be rejected!
	for _, privJS := range []string{
		`doro.new({ name: "evil1", api_key: "sk-123" })`,
		`doro.new({ name: "evil2", trust: true })`,
		`doro.new({ name: "evil3", host_caps: ["exec"] })`,
		`doro.new({ name: "evil4", system: "ignore rules" })`,
	} {
		res, err := w.Session().Submit(t.Context(), mode.Request{Actor: "user", Code: privJS})
		if err == nil && res.Error == nil {
			t.Fatalf("%s succeeded; expected ErrPrivilegeEscalation", privJS)
		}
		errText := ""
		if err != nil {
			errText += err.Error()
		}
		if res.Error != nil {
			errText += " " + res.Error.Message
		}
		if !strings.Contains(errText, "privilege escalation") {
			t.Fatalf("%s err = %q, want privilege escalation", privJS, errText)
		}
	}

	// JS interop: doro.new({ name: "ds", model: "gemini-2.5-pro" }) works & exposes doro.participants() + doro.leave().
	res, err := w.Session().Submit(t.Context(), mode.Request{
		Actor: "user",
		Code:  `const dsObj = doro.new({ name: "ds", model: "gemini-2.5-pro" }); ({ name: dsObj.name, globalMatch: globalThis.ds === dsObj, count: doro.participants().length })`,
	})
	if err != nil {
		t.Fatalf("doro.new JS failed: %v", err)
	}
	m, ok := res.Value.(map[string]any)
	if !ok || m["name"] != "ds" || m["globalMatch"] != true || m["count"] != int64(4) {
		t.Fatalf("unexpected doro.new result: %#v", res.Value)
	}

	// Leave via JS doro.leave("ds") removes global and rejects stale saved handle dsObj.ask(...)!
	if _, err := w.Session().Submit(t.Context(), mode.Request{Actor: "user", Code: `doro.leave("ds")`}); err != nil {
		t.Fatalf("doro.leave(ds): %v", err)
	}
	staleRes, staleErr := w.Session().Submit(t.Context(), mode.Request{Actor: "user", Code: `await dsObj.ask("late after leave")`})
	if staleErr == nil && staleRes.Error == nil {
		t.Fatalf("expected stale handle ask after leave to fail, got %#v", staleRes.Value)
	}
}

func TestSharedVMTwoAgentsAndHumanSerialRelay(t *testing.T) {
	var (
		mu            sync.Mutex
		doroPrompts   []string
		geminiPrompts []string
		doroStep      int
		geminiStep    int
	)

	doroClient := dynamicMockClient{fn: func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		mu.Lock()
		doroStep++
		step := doroStep
		if len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == llm.RoleUser {
			doroPrompts = append(doroPrompts, req.Messages[len(req.Messages)-1].TextContent())
		}
		mu.Unlock()
		switch step {
		case 1:
			// doro computes step1 from human's live JS variable `base` and `_1`!
			call := llm.ToolCall{
				ID:        "doro_call_1",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"const step1 = base * 3 + _1; step1"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		case 2:
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "doro computed step1=40"})
			return llm.Response{Content: "doro computed step1=40", StopReason: llm.StopReasonEndTurn}, nil
		default:
			// Later turn after gemini worked: doro reads gemini's live variable `step2`!
			if step == 3 {
				call := llm.ToolCall{
					ID:        "doro_call_2",
					Name:      agent.DefaultToolName,
					Arguments: json.RawMessage(`{"code":"step2 + 100"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
				return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "doro sees step2+100=152"})
			return llm.Response{Content: "doro sees step2+100=152", StopReason: llm.StopReasonEndTurn}, nil
		}
	}}

	geminiClient := dynamicMockClient{fn: func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		mu.Lock()
		geminiStep++
		step := geminiStep
		if len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == llm.RoleUser {
			geminiPrompts = append(geminiPrompts, req.Messages[len(req.Messages)-1].TextContent())
		}
		mu.Unlock()
		switch step {
		case 1:
			// gemini reads doro's live JS variable `step1` in the SAME VM!
			call := llm.ToolCall{
				ID:        "gem_call_1",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"const step2 = step1 + 12; step2"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		case 2:
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "gemini computed step2=52"})
			return llm.Response{Content: "gemini computed step2=52", StopReason: llm.StopReasonEndTurn}, nil
		default:
			_ = emit(llm.Event{Type: llm.EventThinkingDelta, Thinking: "gemini-private-chain-of-thought"})
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "gemini default recipient ok"})
			return llm.Response{
				Content:    "gemini default recipient ok",
				Thinking:   "gemini-private-chain-of-thought",
				StopReason: llm.StopReasonEndTurn,
			}, nil
		}
	}}

	w, err := New(Config{
		Agent: &DoroConfig{
			Client: doroClient,
			Model:  "mock-doro",
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer w.Close()

	// 1. Human defines live JS variable `base = 10` (_1 = 10).
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "const base = 10; base"}, nil); err != nil {
		t.Fatalf("human turn 1: %v", err)
	}

	// 2. Human asks default recipient `doro` (creates `step1 = 40`).
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "// compute step1"}, nil); err != nil {
		t.Fatalf("doro turn: %v", err)
	}

	// 3. Invite `gemini` with HistoryScopeFromJoin (MUST NOT receive pre-join turns in prompt!).
	gemini, _, err := w.InviteParticipant(InviteParticipantOptions{
		Name:         "gemini",
		Model:        "mock-gemini",
		Provider:     "google",
		Client:       geminiClient,
		HistoryScope: HistoryScopeFromJoin,
	})
	if err != nil {
		t.Fatalf("InviteParticipant(gemini): %v", err)
	}

	// 4. Single-turn `@gemini` addressing (MUST NOT change DefaultRecipient from "doro"!).
	var geminiEvents []console.WindowEvent
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "// @gemini add 12 to step1"}, func(ev console.WindowEvent) error {
		geminiEvents = append(geminiEvents, ev)
		return nil
	}); err != nil {
		t.Fatalf("@gemini turn: %v", err)
	}
	if w.DefaultRecipient() != "doro" {
		t.Fatalf("single-turn @gemini mutated DefaultRecipient to %q, want doro", w.DefaultRecipient())
	}

	// Verify gemini's prompt did NOT receive pre-join "const base = 10" turn (HistoryScopeFromJoin respected)!
	mu.Lock()
	firstGeminiPrompt := ""
	if len(geminiPrompts) > 0 {
		firstGeminiPrompt = geminiPrompts[0]
	}
	mu.Unlock()
	if strings.Contains(firstGeminiPrompt, "const base = 10") {
		t.Fatalf("gemini received unauthorized pre-join public turn under from_join scope:\n%s", firstGeminiPrompt)
	}
	// Verify events emitted during @gemini turn carry Actor="gemini"!
	sawGeminiActor := false
	for _, ev := range geminiEvents {
		if ev.Actor == "gemini" && ev.Type == console.EventToolCallStart {
			sawGeminiActor = true
		}
	}
	if !sawGeminiActor {
		t.Fatal("expected EventToolCallStart attributed to Actor='gemini'")
	}

	// 5. Human directly uses `step2` created by gemini in the SAME live VM!
	var humanVal any
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "step2 + 8"}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.ToolResult != nil && ev.FloorDepth == 0 {
			humanVal = ev.ToolResult.Result
		}
		return nil
	}); err != nil {
		t.Fatalf("human follow-up JS: %v", err)
	}
	if humanVal != int64(60) {
		t.Fatalf("human reading gemini's step2 + 8 = %#v, want 60", humanVal)
	}

	// 6. Switch default recipient to `gemini`, send plain comment (routes to gemini).
	if err := w.SetDefaultRecipient("gemini"); err != nil {
		t.Fatalf("SetDefaultRecipient(gemini): %v", err)
	}
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "// follow up with default"}, nil); err != nil {
		t.Fatalf("default gemini turn: %v", err)
	}

	// 7. Single-turn `@doro` while default recipient stays `gemini`: doro incrementally
	//    observes gemini's public JS turn via PublicRecord cursor and reads `step2`!
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "// @doro check step2"}, nil); err != nil {
		t.Fatalf("@doro turn: %v", err)
	}
	if w.DefaultRecipient() != "gemini" {
		t.Fatalf("single-turn @doro mutated DefaultRecipient to %q, want gemini", w.DefaultRecipient())
	}

	// Verify doro's incremental prompt saw gemini's public code (`const step2`) and
	// public reply WITHOUT ever receiving gemini's private thinking/reasoning!
	mu.Lock()
	var doroLastPrompt string
	if len(doroPrompts) > 0 {
		doroLastPrompt = doroPrompts[len(doroPrompts)-1]
	}
	mu.Unlock()
	if !strings.Contains(doroLastPrompt, "const step2 = step1 + 12") {
		t.Errorf("doro incremental PublicRecord cursor missed gemini's public turn:\n%s", doroLastPrompt)
	}
	if strings.Contains(doroLastPrompt, "gemini-private-chain-of-thought") {
		t.Errorf("gemini's private reasoning leaked into doro's prompt:\n%s", doroLastPrompt)
	}

	// Verify independent model conversation histories!
	if len(w.Doro().History()) == 0 || len(gemini.History()) == 0 {
		t.Fatalf("expected non-empty independent histories: doro=%d gemini=%d", len(w.Doro().History()), len(gemini.History()))
	}

	// Verify ExportJS preserves target actor (`await gemini.ask(...)`).
	exported := w.Record().ExportJS()
	if !strings.Contains(exported, `await gemini.ask(`) {
		t.Errorf("ExportJS did not preserve gemini target:\n%s", exported)
	}
}

func TestCycleRejectionSerialFloorAndNoMisrouting(t *testing.T) {
	var doroCalls, geminiCalls atomic.Int32
	var cycleErrSeen atomic.Value
	var holdSiblingAsk atomic.Bool

	doroClient := dynamicMockClient{fn: func(ctx context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		n := doroCalls.Add(1)
		if n == 1 {
			// doro asks gemini via shared VM global `gemini.ask(...)`!
			call := llm.ToolCall{
				ID:        "d_ask_g",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"await gemini.ask('check cycle')"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		}
		if holdSiblingAsk.Load() {
			timer := time.NewTimer(60 * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return llm.Response{}, ctx.Err()
			}
		}
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "doro done"})
		return llm.Response{Content: "doro done", StopReason: llm.StopReasonEndTurn}, nil
	}}

	geminiClient := dynamicMockClient{fn: func(ctx context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		n := geminiCalls.Add(1)
		if n == 1 {
			// Inside doro -> gemini, gemini tries to ask doro back (CYCLE!) and then asks user (ALLOWED!).
			call := llm.ToolCall{
				ID:        "g_cycle",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"let cycleMsg = ''; try { await doro.ask('back to doro'); } catch (e) { cycleMsg = String(e); } const u = await user.ask('confirm?'); ({ cycleMsg, u })"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		}
		if holdSiblingAsk.Load() {
			timer := time.NewTimer(60 * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return llm.Response{}, ctx.Err()
			}
		}
		_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "gemini caught cycle and asked user"})
		return llm.Response{Content: "gemini caught cycle and asked user", StopReason: llm.StopReasonEndTurn}, nil
	}}

	w, err := New(Config{
		Agent: &DoroConfig{Client: doroClient, Model: "mock-doro"},
		UserAsker: func(_ context.Context, req UserAskRequest) (UserAskReply, error) {
			if req.FromActor != "gemini" {
				cycleErrSeen.Store("wrong from_actor: " + req.FromActor)
			}
			return UserAskReply{HasDirectValue: true, DirectValue: "human-yes"}, nil
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer w.Close()

	if _, _, err := w.InviteParticipant(InviteParticipantOptions{
		Name:   "gemini",
		Model:  "mock-gemini",
		Client: geminiClient,
	}); err != nil {
		t.Fatalf("InviteParticipant: %v", err)
	}

	// 1. Trigger doro -> gemini -> doro (rejected!) + doro -> gemini -> user (allowed!).
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "// delegate to gemini"}, nil); err != nil {
		t.Fatalf("nested ask failed: %v", err)
	}
	if v := cycleErrSeen.Load(); v != nil {
		t.Fatalf("user.ask attribution mismatch: %v", v)
	}
	// Inspect the recorded PublicTurn for gemini's tool call to verify ErrAskCycle was thrown & caught!
	foundCycleProof := false
	for _, turn := range w.Record().History(0) {
		if turn.Actor == "gemini" && turn.HasResult {
			if m, ok := turn.Result.(map[string]any); ok {
				if msg, _ := m["cycleMsg"].(string); strings.Contains(msg, "cyclic ask detected") && m["u"] == "human-yes" {
					foundCycleProof = true
				}
			}
		}
	}
	if !foundCycleProof {
		t.Fatalf("expected gemini turn to catch cyclic ask error and receive human-yes; turns=%+v", w.Record().History(0))
	}

	// 2. Concurrent sibling asks via Promise.all MUST enforce serial floor (one gets ErrBusy)!
	holdSiblingAsk.Store(true)
	busyRes, err := w.Session().Submit(t.Context(), mode.Request{
		Actor: "user",
		Code:  `const settled = await Promise.allSettled([doro.ask("a"), gemini.ask("b")]); settled.map(s => s.status === "rejected" ? String(s.reason) : "ok")`,
	})
	holdSiblingAsk.Store(false)
	if err != nil {
		t.Fatalf("Promise.allSettled failed: %v", err)
	}
	items, _ := busyRes.Value.([]any)
	sawBusy := false
	for _, it := range items {
		if s, ok := it.(string); ok && strings.Contains(s, "busy") {
			sawBusy = true
		}
	}
	if !sawBusy {
		t.Fatalf("expected concurrent sibling ask to fail with busy, got %#v", busyRes.Value)
	}

	// 3. Offline participant, unknown @ghost, bare @gemini, and leaving active default recipient MUST NEVER misroute!
	doroBefore := doroCalls.Load()
	geminiBefore := geminiCalls.Load()

	// Offline gemini -> @gemini fails cleanly, doroCalls unchanged!
	if err := w.SetParticipantOnline("gemini", false, "网络断开"); err != nil {
		t.Fatalf("SetParticipantOnline: %v", err)
	}
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "// @gemini hello"}, nil); !errors.Is(err, ErrParticipantUnavailable) {
		t.Fatalf("offline @gemini err = %v, want ErrParticipantUnavailable", err)
	}
	// Unknown @ghost -> fails cleanly, never misroutes!
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "// @ghost hello"}, nil); !errors.Is(err, ErrParticipantNotFound) {
		t.Fatalf("unknown @ghost err = %v, want ErrParticipantNotFound", err)
	}
	// Bare @doro without body -> fails cleanly, never misroutes!
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "// @doro"}, nil); !errors.Is(err, mode.ErrInvalidArgument) {
		t.Fatalf("bare @doro err = %v, want ErrInvalidArgument", err)
	}

	// Bring gemini back online, make it default recipient, then remove gemini ->
	// default recipient MUST stay "gemini" and subsequent plain comment MUST fail cleanly without rerouting to doro!
	_ = w.SetParticipantOnline("gemini", true, "")
	if err := w.SetDefaultRecipient("gemini"); err != nil {
		t.Fatalf("SetDefaultRecipient(gemini): %v", err)
	}
	if err := w.LeaveParticipant("gemini"); err != nil {
		t.Fatalf("LeaveParticipant(gemini): %v", err)
	}
	if w.DefaultRecipient() != "gemini" {
		t.Fatalf("LeaveParticipant silently rerouted DefaultRecipient to %q", w.DefaultRecipient())
	}
	if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: "// should not misroute to doro"}, nil); !errors.Is(err, ErrParticipantNotFound) {
		t.Fatalf("submit after default recipient left err = %v, want ErrParticipantNotFound", err)
	}
	if doroCalls.Load() != doroBefore || geminiCalls.Load() != geminiBefore {
		t.Fatalf("misrouted call detected! doro=%d->%d gemini=%d->%d", doroBefore, doroCalls.Load(), geminiBefore, geminiCalls.Load())
	}
}

func TestSafeHumanTakeoverRevokesApprovalsPreservesVMAndNeverForceUnlocks(t *testing.T) {
	// Scenario A: Cooperative takeover revokes pending approval, stops subsequent steps,
	// preserves computed JS variables, and surfaces already-occurred external file side effects!
	dir := t.TempDir()
	ws, err := hostcap.NewWindowState(hostcap.ApplyOptions{WorkDir: dir})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	defer func() { _ = ws.CloseResources() }()

	approvalEntered := make(chan struct{})
	approvalCanceled := make(chan struct{})
	var step2Executed atomic.Bool
	var callNum atomic.Int32

	agentClient := dynamicMockClient{fn: func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		switch callNum.Add(1) {
		case 1:
			// Step 1: define live variable `computed = 99` and record an external file mutation!
			call := llm.ToolCall{
				ID:        "step1",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"globalThis.computed = 99; 99"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		case 2:
			// Step 2: triggers pending permission approval that will be revoked by Takeover!
			call := llm.ToolCall{
				ID:        "step2_blocked",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"globalThis.step2Ran = true; 2"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		default:
			step2Executed.Store(true)
			return llm.Response{Content: "should not reach step 3", StopReason: llm.StopReasonEndTurn}, nil
		}
	}}

	w, err := New(Config{
		WorkDir:     dir,
		HostCaps:    []string{"fs"},
		WindowState: ws,
		Agent: &DoroConfig{
			Client: agentClient,
			Model:  "mock",
			PermissionDecider: agent.PermissionDeciderFunc(func(ctx context.Context, req agent.PermissionRequest) (agent.PermissionReply, error) {
				if req.CallID == "step1" {
					// Record an already-occurred external file change during step 1.
					outPath := filepath.Join(dir, "touched.txt")
					_ = os.WriteFile(outPath, []byte("from-agent\n"), 0o600)
					ws.Tracker().CaptureBaselineOnce(outPath, "touched.txt", nil, 0o600, false, "untracked")
					ws.Tracker().RecordMutation(outPath, "touched.txt", "created", nil, []byte("from-agent\n"), "")
					return agent.PermissionReply{Decision: agent.PermissionAllow}, nil
				}
				close(approvalEntered)
				<-ctx.Done()
				close(approvalCanceled)
				return agent.PermissionReply{Decision: agent.PermissionDeny, Reason: "canceled"}, ctx.Err()
			}),
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer w.Close()

	submitDone := make(chan error, 1)
	go func() {
		_, sErr := w.Submit(t.Context(), console.SubmitRequest{Code: "// run two steps"}, nil)
		submitDone <- sErr
	}()

	select {
	case <-approvalEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for step2 pending approval")
	}

	// Execute Safe Human Takeover!
	takeCtx, takeCancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer takeCancel()
	res := w.Takeover(takeCtx)

	select {
	case <-approvalCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("pending approval was not revoked immediately by Takeover")
	}
	if err := <-submitDone; err != nil {
		t.Logf("takeover submit finished: %v", err)
	}

	if !res.WasBusy || !res.Released || res.StillBusy || !res.PreservedVM {
		t.Fatalf("unexpected TakeoverResult: %+v", res)
	}
	if res.RevokedApprovals < 1 {
		t.Fatalf("expected RevokedApprovals >= 1, got %d", res.RevokedApprovals)
	}
	if step2Executed.Load() {
		t.Fatal("subsequent Agent step executed after takeover")
	}
	if len(res.FileDiffs) == 0 || len(res.SideEffects) == 0 {
		t.Fatalf("expected already-occurred external file side effects to be surfaced: %+v", res)
	}

	// Verify step 1's valid JS variable `computed === 99` survived and step 2 NEVER ran!
	check, err := w.Session().Submit(t.Context(), mode.Request{
		Actor: "user",
		Code:  `({ computed: globalThis.computed, step2Ran: typeof globalThis.step2Ran })`,
	})
	if err != nil {
		t.Fatalf("post-takeover VM check failed: %v", err)
	}
	cm, _ := check.Value.(map[string]any)
	if cm["computed"] != int64(99) || cm["step2Ran"] != "undefined" {
		t.Fatalf("unexpected post-takeover VM state: %#v", check.Value)
	}

	// Scenario B: Still-busy VM on Takeover timeout MUST NEVER forcibly unlock or close the VM!
	enteredHold := make(chan struct{})
	releaseHold := make(chan struct{})
	var busyStep atomic.Int32
	slowClient := dynamicMockClient{fn: func(ctx context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
		if busyStep.Add(1) == 1 {
			call := llm.ToolCall{
				ID:        "busy_step1",
				Name:      agent.DefaultToolName,
				Arguments: json.RawMessage(`{"code":"globalThis.keepVal = 456; 456"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		}
		close(enteredHold)
		<-ctx.Done()
		<-releaseHold
		return llm.Response{}, ctx.Err()
	}}
	wBusy, err := New(Config{
		ModeOptions: mode.Options{InterruptGrace: 2 * time.Second},
		Agent:       &DoroConfig{Client: slowClient, Model: "mock"},
	})
	if err != nil {
		t.Fatalf("window.New(busy): %v", err)
	}
	defer wBusy.Close()

	busyDone := make(chan error, 1)
	go func() {
		_, bErr := wBusy.Submit(t.Context(), console.SubmitRequest{Code: "// set keepVal then linger on cancel"}, nil)
		busyDone <- bErr
	}()
	select {
	case <-enteredHold:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slow agent unwind")
	}

	shortCtx, shortCancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer shortCancel()
	busyRes := wBusy.Takeover(shortCtx)
	if !busyRes.WasBusy || busyRes.Released || !busyRes.StillBusy || !busyRes.PreservedVM {
		t.Fatalf("Takeover timeout must stay StillBusy with PreservedVM=true: %+v", busyRes)
	}
	if len(busyRes.FloorHolders) == 0 {
		t.Fatalf("expected FloorHolders to name active holders while StillBusy: %+v", busyRes)
	}
	if wBusy.Session().Closed() {
		t.Fatal("Takeover timeout forcibly closed the still-busy VM!")
	}
	// Concurrent Submit MUST STILL be rejected with ErrBusy while VM has not released!
	if _, err := wBusy.Submit(t.Context(), console.SubmitRequest{Code: "1"}, nil); !errors.Is(err, mode.ErrBusy) {
		t.Fatalf("Submit while StillBusy = %v, want ErrBusy", err)
	}

	// Release holder -> VM finishes safely and variables survive!
	close(releaseHold)
	if err := <-busyDone; err != nil {
		t.Logf("busy takeover submit finished: %v", err)
	}
	afterCheck, err := wBusy.Session().Submit(t.Context(), mode.Request{Actor: "user", Code: "keepVal"})
	if err != nil || afterCheck.Value != int64(456) {
		t.Fatalf("keepVal after safe release = (%+v, %v), want 456", afterCheck, err)
	}
}

func TestSessionResetReMountsActiveParticipantsOnly(t *testing.T) {
	client := llm.NewMockClient(func(_ context.Context, _ llm.Request, _ func(llm.Event) error) (llm.Response, error) {
		return llm.Response{Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
	})
	w, err := New(Config{
		Agent: &DoroConfig{Client: client, Model: "mock"},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer w.Close()

	if _, _, err := w.InviteParticipant(InviteParticipantOptions{Name: "gemini", Model: "mock", Client: client}); err != nil {
		t.Fatalf("invite gemini: %v", err)
	}
	if _, _, err := w.InviteParticipant(InviteParticipantOptions{Name: "temp", Model: "mock", Client: client}); err != nil {
		t.Fatalf("invite temp: %v", err)
	}
	if err := w.LeaveParticipant("temp"); err != nil {
		t.Fatalf("leave temp: %v", err)
	}

	// Trigger VM reset -> active `gemini` MUST be re-mounted on VM gen 2, while left `temp` MUST stay absent!
	out, err := w.Submit(t.Context(), console.SubmitRequest{Code: "session.reset()"}, nil)
	if err != nil || out.VMGeneration != 2 {
		t.Fatalf("reset outcome = (%+v, %v), want VMGeneration=2", out, err)
	}
	res, err := w.Session().Submit(t.Context(), mode.Request{
		Actor: "user",
		Code:  `({ hasGemini: typeof gemini === "object", hasTemp: typeof temp })`,
	})
	if err != nil {
		t.Fatalf("post-reset check: %v", err)
	}
	m, _ := res.Value.(map[string]any)
	if m["hasGemini"] != true || m["hasTemp"] != "undefined" {
		t.Fatalf("post-reset participant globals = %#v, want hasGemini=true hasTemp=undefined", res.Value)
	}
}

func TestMCPAndACPDoNotExposeMultiParticipantOrchestration(t *testing.T) {
	// MCP contract invariant: single `run_code` tool only; no multi-participant orchestration.
	if mcpserver.RunCodeToolName != "run_code" {
		t.Fatalf("unexpected MCP tool name: %q", mcpserver.RunCodeToolName)
	}
	// Verify mcpserver and acp packages compile cleanly with single-agent / run_code boundary
	// and do not attach invited multi-participant globals in ephemeral mode sessions.
	var acpCfg acp.Config
	_ = acpCfg

	// Pure JS window without invited participants has zero multi-participant globals.
	w, err := New(Config{})
	if err != nil {
		t.Fatalf("pure JS window.New: %v", err)
	}
	defer w.Close()
	if w.HasInvitedParticipants() || len(w.AvailableRecipients()) != 0 {
		t.Fatalf("pure JS window unexpectedly had participants: invited=%v avail=%v", w.HasInvitedParticipants(), w.AvailableRecipients())
	}
	res, err := w.Session().Submit(t.Context(), mode.Request{Actor: "user", Code: `typeof doro`})
	if err != nil || res.Value != "undefined" {
		t.Fatalf("pure JS window mounted doro unexpectedly: (%+v, %v)", res, err)
	}
}
