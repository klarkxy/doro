package window_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

func TestExecResultIndexZeroWhenNumberedSlotNonConfigurable(t *testing.T) {
	w, err := window.New(window.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Lock _2 as non-configurable so turn 2 cannot bind _2.
	_, err = w.Submit(context.Background(), console.SubmitRequest{
		Code: `Object.defineProperty(globalThis, "_2", { value: "locked", writable: false, configurable: false }); void 0`,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	res, err := w.ExecuteAgentTool(context.Background(), agent.ExecRequest{
		CallID: "c1",
		Code:   `"new-value"`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Index != 0 {
		t.Fatalf("expected ExecResult.Index == 0 when _2 could not be bound, got %d", res.Index)
	}
}

func TestUserAskFallbackToUnderscoreWhenNumberedSlotLocked(t *testing.T) {
	asker := func(_ context.Context, _ window.UserAskRequest) (window.UserAskReply, error) {
		return window.UserAskReply{RawInput: `({ answer: 42 })`, EvaluateAsJS: true}, nil
	}
	client := llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			rawArgs, _ := json.Marshal(map[string]any{
				"code": `
					for (let i = 1; i <= 10; i++) {
						Object.defineProperty(globalThis, "_" + i, { value: "locked", writable: false, configurable: false });
					}
					const v = await user.ask("give object");
					v.answer
				`,
			})
			call := llm.ToolCall{ID: "ask-1", Name: agent.DefaultToolName, Arguments: rawArgs}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &call})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonToolUse})
			return llm.Response{ToolCalls: []llm.ToolCall{call}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "42"})
			_ = emit(llm.Event{Type: llm.EventDone, StopReason: llm.StopReasonEndTurn})
			return llm.Response{Content: "42", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	w, err := window.New(window.Config{
		UserAsker: asker,
		Agent:     &window.DoroConfig{Client: client, Model: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	var toolVal any
	var toolErr *agent.ToolError
	_, err = w.Submit(context.Background(), console.SubmitRequest{Code: `// ask`}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventToolCallResult && ev.Actor == "doro" && ev.ToolResult != nil {
			toolVal = ev.ToolResult.Result
			toolErr = ev.ToolResult.Error
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if toolErr != nil || (toolVal != int64(42) && toolVal != float64(42)) {
		t.Fatalf("expected user.ask to succeed via _ fallback with 42, got val=%#v err=%+v", toolVal, toolErr)
	}
}

func TestInspectionReflectsLiveGlobalsAndShortcuts(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("workspace", map[string]any{
		"pwd": mode.NewSyncFunc("pwd", func(context.Context, []any) (any, error) { return "/tmp", nil }),
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("fs", map[string]any{
		"glob": mode.NewSyncFunc("glob", func(context.Context, []any) (any, error) { return []any{}, nil }),
	}); err != nil {
		t.Fatal(err)
	}
	w, err := window.New(window.Config{
		ModeOptions: mode.Options{Modules: reg},
		OnSessionReady: func(ctx context.Context, sess *mode.Session) error {
			return sess.Bootstrap(ctx, `
				globalThis.fs = require("fs");
				globalThis.glob = globalThis.fs.glob;
				globalThis.pwd = require("workspace").pwd;
			`)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Replace globalThis.fs with a primitive; globalThis.pwd and globalThis.glob must remain advertised!
	_, err = w.Submit(context.Background(), console.SubmitRequest{Code: `globalThis.fs = 123; void 0`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	info, err := w.Inspect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	foundPwd, foundGlob := false, false
	for _, s := range info.Members[""] {
		if s.Name == "pwd" {
			foundPwd = true
		}
		if s.Name == "glob" {
			foundGlob = true
		}
	}
	if !foundPwd || !foundGlob {
		t.Fatalf("expected live global shortcuts pwd & glob to survive replacing globalThis.fs; globals=%+v", info.Members[""])
	}
}

func TestInspectionDoesNotAdvertiseUnmountedHostBridgeCapabilities(t *testing.T) {
	key := host.SessionKey{Namespace: "test", Name: "late-attach-inspect"}
	bridge := window.NewHostBridge(key, mode.Options{})
	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
	})
	if err != nil {
		t.Fatalf("host.NewManager: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()
	if _, err := mgr.Acquire(ctx, key, host.AcquireOptions{CWD: t.TempDir()}); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	// Pre-load doro/window on the VM BEFORE window.New attaches with Agent + SaveFileFunc,
	// so the cached module omits session.save and doro on globalThis.
	if err := bridge.CurrentSession().Bootstrap(ctx, `require("doro/window"); void 0`); err != nil {
		t.Fatalf("preload doro/window: %v", err)
	}

	client := llm.NewMockClient()
	w, err := window.New(window.Config{
		HostBridge:         bridge,
		HostSessionControl: mgr.SessionControl(key),
		Agent:              &window.DoroConfig{Client: client, Model: "mock"},
		SaveFileFunc: func(context.Context, string, []byte) (string, error) {
			return "", nil
		},
	})
	if err != nil {
		t.Fatalf("window.New: %v", err)
	}
	defer w.Close()

	info, err := w.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range info.Members[""] {
		if s.Name == "doro" {
			t.Fatalf("unexpected unmounted doro advertised on late-attached HostBridge: %+v", info.Members[""])
		}
	}
	for _, s := range info.Members["session"] {
		if s.Name == "save" {
			t.Fatalf("unexpected unmounted session.save advertised on late-attached HostBridge: %+v", info.Members["session"])
		}
	}
}
