package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

func TestWindowCLI_PureREPLWithoutModelAndCodingGlobals(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "sample.txt"), []byte("hello-window\n"), 0o600); err != nil {
		t.Fatalf("write sample.txt: %v", err)
	}

	// 1. Direct `doro` with no model configured opens pure JS REPL with coding globals
	// by default (v0.1 YOLO), prints one-time "未配置模型" notice on comment-only input,
	// and exits cleanly (exit code 0, never exit code 2).
	script := strings.Join([]string{
		`const x = 10`,
		`x * 3`,
		`typeof $`,
		`pwd()`,
		`(await require("fs").read("sample.txt")).content.trim()`,
		`// 第一条中文注释`,
		`// 第二条中文注释`,
	}, "\n") + "\n"

	app, stdout, stderr := newTestApp(script, emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"--no-setup"}); code != ExitOK {
		t.Fatalf("doro pure REPL exit = %d, stderr = %q", code, stderr.String())
	}

	outStr := stdout.String()
	errStr := stderr.String()
	for _, want := range []string{"30", "'function'", "'hello-window'"} {
		if !strings.Contains(outStr, want) {
			t.Fatalf("pure REPL stdout missing %q:\nstdout:\n%s\nstderr:\n%s", want, outStr, errStr)
		}
	}
	if count := strings.Count(errStr, "未配置模型"); count != 1 {
		t.Fatalf("expected one-time 未配置模型 notice, got count=%d:\n%s", count, errStr)
	}

	// 2. `exit(code)` propagates exact non-zero exit code out of `doro`.
	app, _, stderr = newTestApp("exit(7)\n", emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"--no-setup"}); code != 7 {
		t.Fatalf("exit(7) returned %d, want 7 (stderr=%q)", code, stderr.String())
	}

	// 3. `doro --trust-mode=false` without model degrades to zero-module pure JS REPL (CLI.md Boundary #4).
	app, stdout, stderr = newTestApp("const a = 20\na + 22\ntypeof $\n", emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"--trust-mode=false", "--no-setup"}); code != ExitOK {
		t.Fatalf("doro --trust-mode=false without model exit = %d, stderr = %q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "42") || !strings.Contains(stdout.String(), "'undefined'") {
		t.Fatalf("expected zero-module pure JS REPL output, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	// 4. `doro --trust-mode=false --preset coding` without model refuses with exit 2.
	app, _, stderr = newTestApp("1 + 1\n", emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"--trust-mode=false", "--preset", "coding", "--no-setup"}); code != ExitSyntaxError {
		t.Fatalf("doro --trust-mode=false --preset coding exit = %d, want 2 (stderr=%q)", code, stderr.String())
	}

	// 5. `doro repl` alias shares the same IPython scrolling window with `user › ` prompt.
	app, stdout, stderr = newTestApp("typeof $\nsession.status().trust_mode\n", emptyEnv)
	app.WorkDir = wsDir
	app.REPLPrompt = true
	if code := app.Run([]string{"repl"}); code != ExitOK {
		t.Fatalf("doro repl exit = %d, stderr = %q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "user › ") {
		t.Fatalf("expected `user › ` prompt on stderr, got: %q", stderr.String())
	}
	if strings.Contains(stderr.String(), "doro> ") {
		t.Fatalf("legacy `doro> ` prompt must not appear: %q", stderr.String())
	}
	if !strings.Contains(stdout.String(), "'function'") || !strings.Contains(stdout.String(), "true") {
		t.Fatalf("doro repl expected coding globals & session.status(): stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestWindowCLI_ConfiguredModelJoinsDoroAndModelSwitching(t *testing.T) {
	homeDir := t.TempDir()
	wsDir := t.TempDir()
	doroCfgDir := filepath.Join(homeDir, ".doro")
	if err := os.MkdirAll(doroCfgDir, 0o700); err != nil {
		t.Fatalf("mkdir ~/.doro: %v", err)
	}
	cfgPath := filepath.Join(doroCfgDir, "config.json")
	cfgJSON := `{
  "protocol": "openai",
  "base_url": "https://example.invalid/v1",
  "model": "mock-alpha",
  "models": ["mock-alpha", "mock-beta"],
  "api_key": "sk-configured-secret-xyz"
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	var seenModels []string
	mockClient := llm.NewMockClient(
		// Ask 1 step 1: read human's `items` variable via run_code.
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			seenModels = append(seenModels, req.Model)
			tc := llm.ToolCall{
				ID:        "c1",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"items.reduce((a, b) => a + b, 0)"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			return llm.Response{Model: req.Model, ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		// Ask 1 step 2: answer with sum.
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			seenModels = append(seenModels, req.Model)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "总和是 60。"})
			return llm.Response{Model: req.Model, Content: "总和是 60。", StopReason: llm.StopReasonEndTurn}, nil
		},
		// Ask 2: after doro.set({ model: "mock-beta" }).
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			seenModels = append(seenModels, req.Model)
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "已切换到 " + req.Model})
			return llm.Response{Model: req.Model, Content: "已切换到 " + req.Model, StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	script := strings.Join([]string{
		`const items = [10, 20, 30]`,
		`// 请计算 items 的总和`,
		`doro.set({ model: "mock-beta" }).model`,
		`// 确认当前模型`,
		`(() => { try { doro.set({ model: "not-allowed" }); return "BAD" } catch (e) { return "REJECTED:" + e.message } })()`,
		`exit(0)`,
	}, "\n") + "\n"

	env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})
	app, stdout, stderr := newTestApp(script, env)
	app.WorkDir = wsDir
	app.LLMClient = mockClient

	if code := app.Run(nil); code != ExitOK {
		t.Fatalf("doro configured exit = %d, stderr = %q", code, stderr.String())
	}

	outStr := stdout.String()
	errStr := stderr.String()
	for _, want := range []string{"60", "总和是 60。", "'mock-beta'", "已切换到 mock-beta", "REJECTED:"} {
		if !strings.Contains(outStr, want) {
			t.Fatalf("configured window stdout missing %q:\nstdout:\n%s\nstderr:\n%s", want, outStr, errStr)
		}
	}
	if got := strings.Count(outStr, "总和是 60。"); got != 1 {
		t.Fatalf("comment-only doro.ask answer printed %d times (want 1):\nstdout:\n%s", got, outStr)
	}
	if got := strings.Count(outStr, "已切换到 mock-beta"); got != 1 {
		t.Fatalf("second comment-only doro.ask answer printed %d times (want 1):\nstdout:\n%s", got, outStr)
	}
	wantModels := []string{"mock-alpha", "mock-alpha", "mock-beta"}
	if !reflect.DeepEqual(seenModels, wantModels) {
		t.Fatalf("LLM requests used models %v, want %v", seenModels, wantModels)
	}
	if strings.Contains(outStr, "sk-configured-secret-xyz") || strings.Contains(errStr, "sk-configured-secret-xyz") {
		t.Fatalf("API key leaked into window output")
	}
}

func TestWindowCLI_FirstRunSetupSkipAndWrite0600NoSecretLeak(t *testing.T) {
	// Subtest A: pressing Enter skips setup immediately and opens pure JS REPL without losing stdin bytes.
	t.Run("skip_on_enter_opens_pure_repl", func(t *testing.T) {
		homeDir := t.TempDir()
		wsDir := t.TempDir()
		env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})

		// First blank line skips setup; subsequent lines execute in pure JS REPL.
		app, stdout, stderr := newTestApp("\nconst n = 21\nn * 2\n", env)
		app.WorkDir = wsDir
		app.ForceSetupPrompt = true

		if code := app.Run(nil); code != ExitOK {
			t.Fatalf("skip setup exit = %d, stderr = %q", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "首次运行") || !strings.Contains(stderr.String(), "已跳过") {
			t.Fatalf("expected first-run skip messages on stderr, got:\n%s", stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != "42" {
			t.Fatalf("pure REPL after skip stdout = %q, want 42 (stderr=%q)", stdout.String(), stderr.String())
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".doro", "config.json")); !os.IsNotExist(err) {
			t.Fatalf("skipping setup must not write ~/.doro/config.json")
		}
	})

	// Subtest B: completing setup writes ~/.doro/config.json (0600, never workspace .doro.json)
	// and proves API key NEVER appears in stdout, stderr, session.history(), or debuglog.
	t.Run("write_user_config_0600_and_never_leak_secret", func(t *testing.T) {
		homeDir := t.TempDir()
		wsDir := t.TempDir()
		debugPath := filepath.Join(t.TempDir(), "setup-debug.jsonl")
		secretKey := "sk-first-run-ultra-secret-999"

		env := mapEnv(map[string]string{
			"HOME":           homeDir,
			"USERPROFILE":    homeDir,
			"DORO_DEBUG_LOG": debugPath,
		})

		// Setup answers: protocol, base_url, models; API key comes via SetupSecretReader (non-echoing).
		// Followed immediately by JS turns in the opened window.
		stdinScript := strings.Join([]string{
			"openai",
			"https://gateway.local/v1",
			"m-fast, m-smart",
			`JSON.stringify(session.history())`,
			`process.env.DORO_API_KEY || "scrubbed"`,
			`const ok = 42; ok`,
			`exit(0)`,
		}, "\n") + "\n"

		secretPrompted := false
		app, stdout, stderr := newTestApp(stdinScript, env)
		app.WorkDir = wsDir
		app.ForceSetupPrompt = true
		app.SetupSecretReader = func(prompt string) (string, error) {
			secretPrompted = true
			return secretKey, nil
		}

		if code := app.Run(nil); code != ExitOK {
			t.Fatalf("setup + run exit = %d, stderr = %q", code, stderr.String())
		}
		if !secretPrompted {
			t.Fatalf("expected non-echoing SetupSecretReader to be invoked")
		}

		userCfgPath := filepath.Join(homeDir, ".doro", "config.json")
		info, err := os.Stat(userCfgPath)
		if err != nil {
			t.Fatalf("expected ~/.doro/config.json to be written: %v", err)
		}
		if runtime.GOOS != "windows" {
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("~/.doro/config.json mode = %#o, want 0600", perm)
			}
		}
		if _, err := os.Stat(filepath.Join(wsDir, ".doro.json")); !os.IsNotExist(err) {
			t.Fatalf("first-run setup must NEVER write workspace .doro.json")
		}

		rawCfg, err := os.ReadFile(userCfgPath)
		if err != nil {
			t.Fatalf("read written config: %v", err)
		}
		var saved setupConfigFile
		if err := json.Unmarshal(rawCfg, &saved); err != nil {
			t.Fatalf("unmarshal written config: %v\nraw=%s", err, string(rawCfg))
		}
		if saved.Protocol != "openai" || saved.BaseURL != "https://gateway.local/v1" ||
			saved.Model != "m-fast" || !reflect.DeepEqual(saved.Models, []string{"m-fast", "m-smart"}) ||
			saved.APIKey != secretKey {
			t.Fatalf("unexpected written config: %+v", saved)
		}

		outStr := stdout.String()
		errStr := stderr.String()
		if !strings.Contains(outStr, "42") || !strings.Contains(outStr, "'scrubbed'") {
			t.Fatalf("expected post-setup JS window output, stdout=%q stderr=%q", outStr, errStr)
		}
		if strings.Contains(outStr, secretKey) {
			t.Fatalf("API key leaked into stdout:\n%s", outStr)
		}
		if strings.Contains(errStr, secretKey) {
			t.Fatalf("API key leaked into stderr:\n%s", errStr)
		}
		if debuglog.Enabled {
			rawDebug, readErr := os.ReadFile(debugPath)
			if readErr == nil && strings.Contains(string(rawDebug), secretKey) {
				t.Fatalf("API key leaked into debuglog:\n%s", string(rawDebug))
			}
		}
	})

	// Subtest C: --no-setup suppresses setup prompt even when ForceSetupPrompt is true.
	t.Run("no_setup_flag_skips_wizard", func(t *testing.T) {
		homeDir := t.TempDir()
		env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})
		app, stdout, stderr := newTestApp("2 + 3\n", env)
		app.WorkDir = t.TempDir()
		app.ForceSetupPrompt = true
		if code := app.Run([]string{"--no-setup"}); code != ExitOK {
			t.Fatalf("--no-setup exit = %d, stderr = %q", code, stderr.String())
		}
		if strings.Contains(stderr.String(), "首次运行") {
			t.Fatalf("--no-setup must not trigger setup wizard: %q", stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != "5" {
			t.Fatalf("stdout = %q, want 5", stdout.String())
		}
	})
}

func TestWindowCLI_MultiTurnChineseInterleavedAskCtrlCAndFolding(t *testing.T) {
	loopEntered := make(chan struct{})
	interruptCh := make(chan struct{}, 2)

	pr, pw := io.Pipe()
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	env := mapEnv(map[string]string{"NO_COLOR": "1"})
	app := NewApp("v0.1.0-test", pr, stdout, stderr)
	app.WorkDir = t.TempDir()
	app.Getenv = env
	app.AgentInterrupt = interruptCh
	app.AgentPrompt = true

	if err := app.Presets.Register(preset.FuncPreset{
		PresetName:        "probe",
		PresetDescription: "deterministic Ctrl+C probe",
		ApplyFunc: func(_ context.Context, _ preset.ApplyOptions, reg *mode.StaticRegistry) error {
			return reg.RegisterNative("probe", map[string]any{
				"entered": mode.NewSyncFunc("probe.entered", func(context.Context, []any) (any, error) {
					select {
					case <-loopEntered:
					default:
						close(loopEntered)
					}
					return nil, nil
				}),
			})
		},
	}); err != nil {
		t.Fatalf("register probe preset: %v", err)
	}

	app.LLMClient = llm.NewMockClient(
		// Step 1: doro reads human's Chinese array `水果` and asks human a Chinese question via user.ask().
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "cn-1",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"const 确认 = await user.ask(\"请输入中文确认词\"); const 汇总 = 水果.join(\"、\") + \":\" + 确认; 汇总"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			return llm.Response{Model: "mock-cn", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		// Step 2: doro responds in Chinese confirming the combined value.
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			if tr := last.ToolResult(); tr == nil || !strings.Contains(tr.Content, "苹果、香蕉、橘子:确认通过") {
				t.Errorf("expected Chinese tool result with user.ask answer, got %+v", tr)
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "已完成中文汇总：苹果、香蕉、橘子:确认通过"})
			return llm.Response{Model: "mock-cn", Content: "已完成中文汇总：苹果、香蕉、橘子:确认通过", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	exitCh := make(chan int, 1)
	go func() {
		exitCh <- app.Run([]string{"--preset", "probe"})
	}()

	writeLine := func(line string) {
		t.Helper()
		if _, err := io.WriteString(pw, line+"\n"); err != nil {
			t.Fatalf("write %q: %v", line, err)
		}
	}
	waitFor := func(buf *syncBuffer, substr string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(buf.String(), substr) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q;\nstdout:\n%s\nstderr:\n%s", substr, stdout.String(), stderr.String())
	}

	// Turn 1: Human defines Chinese data in JS.
	writeLine(`const 水果 = ["苹果", "香蕉", "橘子"]; 水果.length`)
	waitFor(stdout, "3")

	// Turn 2: Human sends Chinese comment instruction; doro calls user.ask() in Chinese.
	writeLine(`// 请汇总水果列表并向我确认`)
	waitFor(stderr, "请输入中文确认词")
	writeLine(`// 确认通过`)
	waitFor(stdout, "已完成中文汇总：苹果、香蕉、橘子:确认通过")

	// Turn 3: Ctrl+C soft interrupt during infinite loop preserves `水果` and `汇总`.
	writeLine(`require("probe").entered(); while (true) {}`)
	select {
	case <-loopEntered:
	case <-time.After(3 * time.Second):
		t.Fatalf("infinite loop never entered")
	}
	interruptCh <- struct{}{}
	waitFor(stderr, "interrupted (Ctrl+C): window and variables preserved")

	writeLine(`汇总`)
	waitFor(stdout, "'苹果、香蕉、橘子:确认通过'")

	// Turn 4: Folded large Chinese output (40 lines) folds at print time with 已折叠 notice,
	// while full value remains intact in `_` / `session.show(n)`!
	writeLine(`session.set({ fold: 6 })`)
	waitFor(stdout, "result_fold: 6")

	writeLine(`Array.from({ length: 20 }, (_, i) => "第" + (i + 1) + "行中文内容").join("\n")`)
	waitFor(stdout, "已折叠")
	waitFor(stdout, "第1行中文内容")
	if strings.Contains(stdout.String(), "第15行中文内容") {
		t.Fatalf("expected middle line 15 to be folded before expanding:\n%s", stdout.String())
	}

	// Retrieve intact full value via `_` (last result) and `session.show(n)`.
	writeLine(`_.split("\n")[14]`)
	waitFor(stdout, "'第15行中文内容'")

	writeLine(`const hist = session.history(); const big = hist.find(h => h.folded_result && h.folded_result.includes("已折叠")); session.show(big.turn_seq).result.split("\n")[15]`)
	waitFor(stdout, "'第16行中文内容'")

	writeLine(`exit(0)`)
	_ = pw.Close()

	select {
	case code := <-exitCh:
		if code != ExitOK {
			t.Fatalf("multi-turn Chinese session exit = %d, stderr = %q", code, stderr.String())
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("multi-turn Chinese session hung;\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}

	if strings.Contains(stderr.String(), "runtime_error") || strings.Contains(stderr.String(), "TypeError") {
		t.Fatalf("unexpected runtime error during Chinese session (e.g. session.show):\n%s", stderr.String())
	}

	// Verify NO_COLOR=1 emitted zero ANSI escape sequences.
	if strings.Contains(stdout.String(), "\x1b[") || strings.Contains(stderr.String(), "\x1b[") {
		t.Fatalf("NO_COLOR=1 must not emit ANSI escapes;\nstdout=%q\nstderr=%q", stdout.String(), stderr.String())
	}
}

func TestWindowCLI_ThreeWayParityTUIPrintJSONAndACP(t *testing.T) {
	makeParityClient := func() *llm.MockClient {
		return llm.NewMockClient(
			func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "parity-call-1",
					Name:      "run_code",
					Arguments: json.RawMessage(`{"code":"const s = require(\"parity/store\"); const fs = require(\"fs\"); await fs.write(\"parity.txt\", \"result=42\"); s.add(19); s.add(23)"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: "parity-model", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				last := req.Messages[len(req.Messages)-1]
				if tr := last.ToolResult(); tr == nil || !strings.Contains(tr.Content, "42") {
					t.Errorf("expected tool result 42, got %+v", tr)
				}
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "PARITY_DONE=42"})
				return llm.Response{Model: "parity-model", Content: "PARITY_DONE=42", StopReason: llm.StopReasonEndTurn}, nil
			},
		)
	}

	makeStorePreset := func(sum *atomic.Int64) preset.Preset {
		return preset.FuncPreset{
			PresetName:        "parity",
			PresetDescription: "side-effecting parity counter",
			ApplyFunc: func(_ context.Context, _ preset.ApplyOptions, reg *mode.StaticRegistry) error {
				return reg.RegisterNative("parity/store", map[string]any{
					"add": mode.NewSyncFunc("parity/store.add", func(_ context.Context, args []any) (any, error) {
						n, ok := args[0].(int64)
						if !ok {
							return nil, mode.ErrInvalidArgument
						}
						return sum.Add(n), nil
					}),
				})
			},
		}
	}

	makeDecider := func(hits *atomic.Int32) agent.PermissionDecider {
		return agent.PermissionDeciderFunc(func(_ context.Context, _ agent.PermissionRequest) (agent.PermissionReply, error) {
			hits.Add(1)
			return agent.PermissionReply{Decision: agent.PermissionAllow, Reason: "approved"}, nil
		})
	}

	type outcome struct {
		hasFinalText   bool
		sideEffectSum  int64
		permissionHits int32
		fileContent    string
	}

	// (1) TUI (`doro --preset coding,parity`).
	wsTUI := t.TempDir()
	var sumTUI atomic.Int64
	var permTUI atomic.Int32
	appTUI, outTUI, errTUI := newTestApp("// run parity task\nexit(0)\n", emptyEnv)
	appTUI.WorkDir = wsTUI
	if err := appTUI.Presets.Register(makeStorePreset(&sumTUI)); err != nil {
		t.Fatalf("register parity preset: %v", err)
	}
	appTUI.LLMClient = makeParityClient()
	appTUI.PermissionDecider = makeDecider(&permTUI)
	if code := appTUI.Run([]string{"--preset", "coding,parity"}); code != ExitOK {
		t.Fatalf("TUI parity exit = %d, stderr = %q", code, errTUI.String())
	}
	rawTUIFile, err := os.ReadFile(filepath.Join(wsTUI, "parity.txt"))
	if err != nil {
		t.Fatalf("TUI did not create parity.txt: %v", err)
	}
	resTUI := outcome{
		hasFinalText:   strings.Contains(outTUI.String(), "PARITY_DONE=42"),
		sideEffectSum:  sumTUI.Load(),
		permissionHits: permTUI.Load(),
		fileContent:    string(rawTUIFile),
	}

	// (2) One-shot `-p --json` (`doro -p "run parity task" --json --preset coding,parity`).
	wsPrint := t.TempDir()
	var sumPrint atomic.Int64
	var permPrint atomic.Int32
	appPrint, outPrint, errPrint := newTestApp("", emptyEnv)
	appPrint.WorkDir = wsPrint
	if err := appPrint.Presets.Register(makeStorePreset(&sumPrint)); err != nil {
		t.Fatalf("register parity preset: %v", err)
	}
	appPrint.LLMClient = makeParityClient()
	appPrint.PermissionDecider = makeDecider(&permPrint)
	if code := appPrint.Run([]string{"-p", "run parity task", "--json", "--preset", "coding,parity"}); code != ExitOK {
		t.Fatalf("-p --json parity exit = %d, stderr = %q", code, errPrint.String())
	}
	var printText strings.Builder
	for i, line := range strings.Split(strings.TrimSpace(outPrint.String()), "\n") {
		var ev agent.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("-p --json line %d invalid JSON %q: %v", i, line, err)
		}
		if ev.Type == agent.EventTextDelta {
			printText.WriteString(ev.Text)
		}
	}
	rawPrintFile, err := os.ReadFile(filepath.Join(wsPrint, "parity.txt"))
	if err != nil {
		t.Fatalf("-p --json did not create parity.txt: %v", err)
	}
	resPrint := outcome{
		hasFinalText:   strings.Contains(printText.String(), "PARITY_DONE=42"),
		sideEffectSum:  sumPrint.Load(),
		permissionHits: permPrint.Load(),
		fileContent:    string(rawPrintFile),
	}

	// (3) ACP (`doro acp --preset coding,parity`).
	wsACP := t.TempDir()
	var sumACP atomic.Int64
	var permACP atomic.Int32

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	var rawACPStdout syncBuffer
	var acpStderr syncBuffer

	appACP := NewApp("v0.1.0-test", c2sR, io.MultiWriter(s2cW, &rawACPStdout), &acpStderr)
	appACP.WorkDir = wsACP
	appACP.Getenv = emptyEnv
	if err := appACP.Presets.Register(makeStorePreset(&sumACP)); err != nil {
		t.Fatalf("register parity preset: %v", err)
	}
	appACP.LLMClient = makeParityClient()
	appACP.PermissionDecider = makeDecider(&permACP)

	acpExit := make(chan int, 1)
	go func() {
		defer s2cW.Close()
		acpExit <- appACP.Run([]string{"acp", "--preset", "coding,parity"})
	}()

	acpClient := &cliTestACPClient{}
	conn := acpsdk.NewClientSideConnection(acpClient, c2sW, s2cR)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		ClientInfo:      &acpsdk.Implementation{Name: "parity-test", Version: "1.0.0"},
	}); err != nil {
		t.Fatalf("ACP Initialize: %v", err)
	}
	sessResp, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wsACP, McpServers: []acpsdk.McpServer{}})
	if err != nil {
		t.Fatalf("ACP NewSession: %v", err)
	}
	promptResp, err := conn.Prompt(ctx, acpsdk.PromptRequest{
		SessionId: sessResp.SessionId,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock("run parity task")},
	})
	if err != nil {
		t.Fatalf("ACP Prompt: %v", err)
	}
	if promptResp.StopReason != acpsdk.StopReasonEndTurn {
		t.Fatalf("ACP StopReason = %q, want end_turn", promptResp.StopReason)
	}
	_ = c2sW.Close()
	select {
	case code := <-acpExit:
		if code != ExitOK {
			t.Fatalf("ACP exit = %d, stderr = %q", code, acpStderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("ACP did not exit cleanly")
	}

	rawACPFile, err := os.ReadFile(filepath.Join(wsACP, "parity.txt"))
	if err != nil {
		t.Fatalf("ACP did not create parity.txt: %v", err)
	}
	resACP := outcome{
		hasFinalText:   strings.Contains(acpClient.text(), "PARITY_DONE=42"),
		sideEffectSum:  sumACP.Load(),
		permissionHits: permACP.Load(),
		fileContent:    string(rawACPFile),
	}

	want := outcome{
		hasFinalText:   true,
		sideEffectSum:  42,
		permissionHits: 1,
		fileContent:    "result=42",
	}
	if resTUI != want || resPrint != want || resACP != want {
		t.Fatalf("3-way parity mismatch:\nwant:      %+v\nTUI:       %+v\n-p --json: %+v\nACP:       %+v",
			want, resTUI, resPrint, resACP)
	}

	// (4) Verify `-p --json` emits structured `ask_prompt` JSON event before throwing catchable ErrUnattended on `user.ask()`.
	var askPromptSeen bool
	var caughtUnattended bool
	appAsk, outAsk, errAsk := newTestApp("", emptyEnv)
	appAsk.WorkDir = t.TempDir()
	appAsk.LLMClient = llm.NewMockClient(
		func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{
				ID:        "ask-unattended-1",
				Name:      "run_code",
				Arguments: json.RawMessage(`{"code":"let out = \"OK\"; try { await user.ask(\"Need confirmation?\"); } catch (e) { out = \"CAUGHT:\" + e.message; } out"}`),
			}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			if tr := last.ToolResult(); tr != nil && strings.Contains(tr.Content, "CAUGHT:") {
				caughtUnattended = true
			}
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "handled unattended ask"})
			return llm.Response{Model: "m1", Content: "handled unattended ask", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	if code := appAsk.Run([]string{"-p", "ask user", "--json"}); code != ExitOK {
		t.Fatalf("-p --json unattended ask exit = %d, stderr = %q", code, errAsk.String())
	}
	for i, line := range strings.Split(strings.TrimSpace(outAsk.String()), "\n") {
		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			t.Fatalf("-p --json ask line %d invalid JSON %q: %v", i, line, err)
		}
		if raw["type"] == string(console.EventAskPrompt) {
			ts, _ := raw["timestamp"].(string)
			if ts == "" || strings.HasPrefix(ts, "0001-") {
				t.Fatalf("ask_prompt missing non-zero timestamp: %+v", raw)
			}
			if raw["actor"] != "doro" {
				t.Fatalf("ask_prompt actor = %v, want doro", raw["actor"])
			}
			ap, _ := raw["ask_prompt"].(map[string]any)
			if ap == nil || ap["question"] != "Need confirmation?" || ap["from_actor"] != "doro" {
				t.Fatalf("ask_prompt payload mismatch: %+v", raw)
			}
			askPromptSeen = true
		}
	}
	if !askPromptSeen {
		t.Fatalf("expected structured ask_prompt NDJSON event in -p --json output:\n%s", outAsk.String())
	}
	if !caughtUnattended {
		t.Fatalf("expected user.ask() in -p --json to throw catchable unattended error")
	}

	// Ensure bytes import stays used cleanly if needed in assertions.
	_ = bytes.TrimSpace(rawTUIFile)
}

func TestWindowCLI_MargoRegressionFixes(t *testing.T) {
	// 1. Setup with protocol=auto and blank Base URL fails BEFORE writing ~/.doro/config.json.
	t.Run("setup_auto_blank_baseurl_does_not_write_broken_config", func(t *testing.T) {
		homeDir := t.TempDir()
		env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})
		stdin := strings.Join([]string{"auto", "", "m-auto"}, "\n") + "\n"
		app, _, stderr := newTestApp(stdin, env)
		app.WorkDir = t.TempDir()
		app.ForceSetupPrompt = true
		app.SetupSecretReader = func(string) (string, error) { return "sk-auto-test", nil }
		if code := app.Run(nil); code != ExitSyntaxError {
			t.Fatalf("auto with blank base_url exit = %d, want 2 (stderr=%q)", code, stderr.String())
		}
		if _, err := os.Stat(filepath.Join(homeDir, ".doro", "config.json")); !os.IsNotExist(err) {
			t.Fatalf("invalid auto config must NOT be written to ~/.doro/config.json")
		}
	})

	// 2. Empty env (no HOME/USERPROFILE/XDG_CONFIG_HOME/APPDATA) never writes relative .config/doro/config.json into CWD.
	t.Run("empty_env_never_writes_relative_config_to_cwd", func(t *testing.T) {
		if p := UserDoroConfigPath(emptyEnv, true); p != "" {
			t.Fatalf("UserDoroConfigPath(emptyEnv) = %q, want empty", p)
		}
		wsDir := t.TempDir()
		app, stdout, stderr := newTestApp("3 + 4\n", emptyEnv)
		app.WorkDir = wsDir
		app.ForceSetupPrompt = true
		if code := app.Run(nil); code != ExitOK {
			t.Fatalf("empty env pure REPL exit = %d, stderr = %q", code, stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != "7" {
			t.Fatalf("stdout = %q, want 7", stdout.String())
		}
		if _, err := os.Stat(filepath.Join(wsDir, ".config", "doro", "config.json")); !os.IsNotExist(err) {
			t.Fatalf("must never write relative .config/doro/config.json into workspace")
		}
	})

	// 3. Explicit --config file missing api_key fails with exit 2 (never silently falls back to pure REPL).
	t.Run("explicit_config_missing_api_key_exits_2", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "nokey.json")
		if err := os.WriteFile(cfgPath, []byte(`{"protocol":"openai","model":"gpt-4o"}`), 0o600); err != nil {
			t.Fatalf("write nokey.json: %v", err)
		}
		app, _, stderr := newTestApp("1 + 1\n", emptyEnv)
		app.WorkDir = t.TempDir()
		if code := app.Run([]string{"--config", cfgPath}); code != ExitSyntaxError {
			t.Fatalf("explicit --config missing api_key exit = %d, want 2 (stderr=%q)", code, stderr.String())
		}
	})

	// 4. Unconfigured `doro --timeout 40ms` enforces human timeout identically to `doro repl --timeout 40ms`.
	t.Run("unconfigured_doro_respects_explicit_timeout", func(t *testing.T) {
		app, stdout, stderr := newTestApp("const k = 1\nwhile (true) {}\ntypeof k\nexit(0)\n", emptyEnv)
		app.WorkDir = t.TempDir()
		if code := app.Run([]string{"--no-setup", "--timeout", "40ms"}); code != ExitOK {
			t.Fatalf("doro --timeout exit = %d, stderr = %q", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "timeout") {
			t.Fatalf("expected timeout notice on stderr, got: %q", stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != "'number'" {
			t.Fatalf("expected variable k preserved after soft timeout, stdout = %q", stdout.String())
		}
	})

	// 5. HardInterrupt (Ctrl+C x2) on HostBridge-backed `doro` rebuilds VM with
	// `session`, `user`, `doro`, AND coding globals (`$`, `pwd`) intact!
	t.Run("hard_interrupt_rebuild_remounts_window_and_coding_globals", func(t *testing.T) {
		stuckEntered := make(chan struct{})
		stuckRelease := make(chan struct{})
		interruptCh := make(chan struct{}, 4)

		pr, pw := io.Pipe()
		stdout := &syncBuffer{}
		stderr := &syncBuffer{}

		app := NewApp("v0.1.0-test", pr, stdout, stderr)
		app.WorkDir = t.TempDir()
		app.Getenv = emptyEnv
		app.AgentInterrupt = interruptCh

		if err := app.Presets.Register(preset.FuncPreset{
			PresetName:        "stuckprobe",
			PresetDescription: "stuck host call for Ctrl+C x2",
			ApplyFunc: func(_ context.Context, _ preset.ApplyOptions, reg *mode.StaticRegistry) error {
				return reg.RegisterNative("stuckprobe", map[string]any{
					"block": mode.NewSyncFunc("stuckprobe.block", func(context.Context, []any) (any, error) {
						select {
						case <-stuckEntered:
						default:
							close(stuckEntered)
						}
						<-stuckRelease
						return "never", nil
					}),
				})
			},
		}); err != nil {
			t.Fatalf("register stuckprobe: %v", err)
		}

		app.LLMClient = llm.NewMockClient(
			func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "DORO_AFTER_HARD_RESET_OK"})
				return llm.Response{Model: "m1", Content: "DORO_AFTER_HARD_RESET_OK", StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		exitCh := make(chan int, 1)
		go func() {
			exitCh <- app.Run([]string{"--preset", "coding,stuckprobe"})
		}()

		writeLine := func(s string) {
			t.Helper()
			if _, err := io.WriteString(pw, s+"\n"); err != nil {
				t.Fatalf("write %q: %v", s, err)
			}
		}
		waitOut := func(substr string) {
			t.Helper()
			deadline := time.Now().Add(4 * time.Second)
			for time.Now().Before(deadline) {
				if strings.Contains(stdout.String(), substr) {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for %q;\nstdout:\n%s\nstderr:\n%s", substr, stdout.String(), stderr.String())
		}

		writeLine(`const beforeHard = 99; beforeHard`)
		waitOut("99")

		writeLine(`require("stuckprobe").block()`)
		select {
		case <-stuckEntered:
		case <-time.After(3 * time.Second):
			t.Fatalf("stuckprobe never entered")
		}
		// Trigger HardInterrupt via 2x Ctrl+C.
		interruptCh <- struct{}{}
		time.Sleep(15 * time.Millisecond)
		interruptCh <- struct{}{}

		// Immediately verify on the VERY FIRST turn after HardInterrupt that:
		// beforeHard is gone, AND session, user, doro, $, pwd are all mounted!
		writeLine(`JSON.stringify({ old: typeof beforeHard, session: typeof session, user: typeof user, doro: typeof doro, dollar: typeof $, pwd: typeof pwd })`)
		waitOut(`"old":"undefined"`)
		waitOut(`"session":"object"`)
		waitOut(`"user":"object"`)
		waitOut(`"doro":"object"`)
		waitOut(`"dollar":"function"`)
		waitOut(`"pwd":"function"`)

		// Verify comment sugar `// ...` still works after HardInterrupt rebuild!
		writeLine(`// still alive after hard reset?`)
		waitOut("DORO_AFTER_HARD_RESET_OK")

		writeLine(`exit(0)`)
		_ = pw.Close()
		close(stuckRelease)

		select {
		case code := <-exitCh:
			if code != ExitOK {
				t.Fatalf("hard reset window exit = %d, stderr = %q", code, stderr.String())
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("window hung after hard reset")
		}
	})

	// 6. `doro -p --preset coding` exposes coding globals (`$`, `cd`, `pwd`, `glob`, `process`)
	// on Turn 1 AND preserves them across synchronous `session.reset()` while recording turns into `session.history()`.
	t.Run("print_mode_coding_globals_and_session_reset", func(t *testing.T) {
		var sawTurn1Globals bool
		var sawAfterReset bool
		app, stdout, stderr := newTestApp("", emptyEnv)
		app.WorkDir = t.TempDir()
		app.LLMClient = llm.NewMockClient(
			func(_ context.Context, _ llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "reset-step-1",
					Name:      "run_code",
					Arguments: json.RawMessage(`{"code":"const transientVal = 777; const before = { dollar: typeof $, cd: typeof cd, pwd: typeof pwd, glob: typeof glob, proc: typeof process, cwdNonEmpty: typeof pwd() === 'string' && pwd().length > 0 }; session.reset(); before"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				last := req.Messages[len(req.Messages)-1]
				if tr := last.ToolResult(); tr != nil &&
					strings.Contains(tr.Content, `"dollar":"function"`) &&
					strings.Contains(tr.Content, `"cd":"function"`) &&
					strings.Contains(tr.Content, `"pwd":"function"`) &&
					strings.Contains(tr.Content, `"glob":"function"`) &&
					strings.Contains(tr.Content, `"proc":"object"`) &&
					strings.Contains(tr.Content, `"cwdNonEmpty":true`) {
					sawTurn1Globals = true
				}
				tc := llm.ToolCall{
					ID:        "reset-step-2",
					Name:      "run_code",
					Arguments: json.RawMessage(`{"code":"({ oldType: typeof transientVal, dollar: typeof $, pwd: typeof pwd, histLen: session.history().length })"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: "m1", ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				last := req.Messages[len(req.Messages)-1]
				if tr := last.ToolResult(); tr != nil &&
					strings.Contains(tr.Content, `"oldType":"undefined"`) &&
					strings.Contains(tr.Content, `"dollar":"function"`) &&
					strings.Contains(tr.Content, `"pwd":"function"`) &&
					strings.Contains(tr.Content, `"histLen":1`) {
					sawAfterReset = true
				}
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "RESET_PARITY_OK"})
				return llm.Response{Model: "m1", Content: "RESET_PARITY_OK", StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		if code := app.Run([]string{"-p", "reset and check", "--preset", "coding"}); code != ExitOK {
			t.Fatalf("-p reset test exit = %d, stderr = %q", code, stderr.String())
		}
		if !sawTurn1Globals {
			t.Fatalf("expected turn 1 in `doro -p --preset coding` to expose $, cd, pwd, glob, process; stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if !sawAfterReset {
			t.Fatalf("expected post-reset tool step to see oldType=undefined, dollar=function, pwd=function, histLen=1; stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})
}
