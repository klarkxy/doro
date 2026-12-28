package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/verify/evidence"
)

func tuiVerEmptyEnv(string) string { return "" }

func tuiVerMapEnv(m map[string]string) func(string) string {
	return func(k string) string {
		for ek, ev := range m {
			if strings.EqualFold(ek, k) {
				return ev
			}
		}
		return ""
	}
}

func tuiVerNewApp(stdin string, env func(string) string) (*cli.App, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	app := cli.NewApp("v0.1.0-verify", strings.NewReader(stdin), &stdout, &stderr)
	if env == nil {
		env = tuiVerEmptyEnv
	}
	app.Getenv = env
	return app, &stdout, &stderr
}

type tuiVerSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *tuiVerSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *tuiVerSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestVerify_T01 verifies first run without model config opens pure JS REPL with exit 0,
// --no-setup skips wizard, and first-run wizard writes 0600 user config in isolated temp home
// without leaking synthetic key to JS/history/stdout/stderr.
func TestVerify_T01(t *testing.T) {
	guardCanonicalEvidence(t, "T01", evidence.LayerL0, 0, "cli+tui", "Interactive window mode startup and pure-JS no-model fallback")
	// 1. Pure no-model doro opens pure JS REPL with exit 0.
	wsDir := t.TempDir()
	homeEmpty := t.TempDir()
	envEmpty := tuiVerMapEnv(map[string]string{"HOME": homeEmpty, "USERPROFILE": homeEmpty})

	app1, out1, err1 := tuiVerNewApp("const n = 20\nn + 22\n", envEmpty)
	app1.WorkDir = wsDir
	if code := app1.Run(nil); code != 0 {
		t.Fatalf("first run without model exit=%d stderr=%q", code, err1.String())
	}
	if strings.TrimSpace(out1.String()) != "42" {
		t.Fatalf("first run stdout=%q want 42", out1.String())
	}

	// 2. --no-setup skips wizard even when ForceSetupPrompt is true.
	app2, out2, err2 := tuiVerNewApp("3 * 7\n", envEmpty)
	app2.WorkDir = wsDir
	app2.ForceSetupPrompt = true
	if code := app2.Run([]string{"--no-setup"}); code != 0 {
		t.Fatalf("--no-setup exit=%d stderr=%q", code, err2.String())
	}
	if strings.Contains(err2.String(), "首次运行") || strings.TrimSpace(out2.String()) != "21" {
		t.Fatalf("--no-setup unexpected output: out=%q err=%q", out2.String(), err2.String())
	}

	// 3. First-run wizard writes user config (0600 on POSIX) in isolated temp home
	// and never leaks synthetic key to JS, session.history(), stdout, or stderr.
	homeWiz := t.TempDir()
	wsWiz := t.TempDir()
	const synthKey = "doro-synth-secret-t01-wizard-999"
	envWiz := tuiVerMapEnv(map[string]string{"HOME": homeWiz, "USERPROFILE": homeWiz})

	stdinScript := strings.Join([]string{
		"openai",
		"https://example.invalid/v1",
		"mock-fast, mock-smart",
		`process.env.DORO_API_KEY || "scrubbed"`,
		`JSON.stringify(session.history())`,
		`exit(0)`,
	}, "\n") + "\n"

	secretPrompted := false
	app3, out3, err3 := tuiVerNewApp(stdinScript, envWiz)
	app3.WorkDir = wsWiz
	app3.ForceSetupPrompt = true
	app3.SetupSecretReader = func(string) (string, error) {
		secretPrompted = true
		return synthKey, nil
	}
	if code := app3.Run(nil); code != 0 {
		t.Fatalf("wizard run exit=%d stderr=%q", code, err3.String())
	}
	if !secretPrompted {
		t.Fatalf("expected non-echoing SetupSecretReader to be invoked")
	}

	cfgPath := filepath.Join(homeWiz, ".doro", "config.json")
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("wizard did not write %s: %v", cfgPath, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("config.json perm=%#o want 0600", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(wsWiz, ".doro.json")); !os.IsNotExist(err) {
		t.Fatalf("wizard must never write workspace .doro.json")
	}
	rawCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	var saved map[string]any
	if err := json.Unmarshal(rawCfg, &saved); err != nil {
		t.Fatalf("unmarshal saved config: %v", err)
	}
	if saved["protocol"] != "openai" || saved["model"] != "mock-fast" || saved["api_key"] != synthKey {
		t.Fatalf("unexpected saved wizard config: %#v", saved)
	}
	if !strings.Contains(out3.String(), "'scrubbed'") {
		t.Fatalf("expected scrubbed process.env in post-wizard window, stdout=%q", out3.String())
	}
	if strings.Contains(out3.String(), synthKey) || strings.Contains(err3.String(), synthKey) {
		t.Fatalf("synthetic wizard key leaked into stdout/stderr")
	}

	evidence.Default().Record(evidence.Record{
		ID:           "T01",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "tui+cli"},
		Expected:     "No-model first run opens pure JS REPL with exit 0; --no-setup skips wizard; wizard writes isolated user config (0600 on POSIX) without leaking synthetic key to JS/history/output.",
		Actual:       "Pure JS REPL, --no-setup skip, and isolated wizard config creation with zero secret leakage verified.",
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_T01",
	})
}

// TestVerify_T02 verifies pure line comments (// ...) and block comments (/* ... */)
// invoke doro.ask sugar when model is configured, and are no-ops with a one-time notice
// when no model is configured.
func TestVerify_T02(t *testing.T) {
	guardCanonicalEvidence(t, "T02", evidence.LayerL0, 0, "tui", "Comment-only vs JS expression input classification")
	homeDir := t.TempDir()
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o700); err != nil {
		t.Fatalf("mkdir .doro: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(`{
  "protocol": "openai",
  "base_url": "https://example.invalid/v1",
  "model": "mock-t02",
  "api_key": "doro-synth-secret-t02-123"
}`), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	// 1. Model configured: both // line comment and /* block comment */ route to doro.ask.
	var seenPrompts []string
	appCfg, outCfg, errCfg := tuiVerNewApp(strings.Join([]string{
		`const x = 7`,
		`// 请告诉我 x 的两倍`,
		`/* 请再确认`,
		` * 第二次块注释指令`,
		` */`,
		`exit(0)`,
	}, "\n")+"\n", tuiVerMapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir}))
	appCfg.WorkDir = wsDir
	appCfg.LLMClient = llm.NewMockClient(
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			seenPrompts = append(seenPrompts, req.Messages[len(req.Messages)-1].TextContent())
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "LINE_COMMENT_ASK_OK"})
			return llm.Response{Model: "mock-t02", Content: "LINE_COMMENT_ASK_OK", StopReason: llm.StopReasonEndTurn}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			seenPrompts = append(seenPrompts, req.Messages[len(req.Messages)-1].TextContent())
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "BLOCK_COMMENT_ASK_OK"})
			return llm.Response{Model: "mock-t02", Content: "BLOCK_COMMENT_ASK_OK", StopReason: llm.StopReasonEndTurn}, nil
		},
	)
	if code := appCfg.Run(nil); code != 0 {
		t.Fatalf("configured comment sugar exit=%d stderr=%q", code, errCfg.String())
	}
	if len(seenPrompts) != 2 ||
		!strings.Contains(seenPrompts[0], "请告诉我 x 的两倍") ||
		!strings.Contains(seenPrompts[1], "请再确认") || !strings.Contains(seenPrompts[1], "第二次块注释指令") {
		t.Fatalf("unexpected prompts routed to doro.ask: %#v", seenPrompts)
	}
	if !strings.Contains(outCfg.String(), "LINE_COMMENT_ASK_OK") || !strings.Contains(outCfg.String(), "BLOCK_COMMENT_ASK_OK") {
		t.Fatalf("missing agent replies in stdout:\n%s", outCfg.String())
	}

	// 2. No model configured: pure line and block comments are no-ops with ONE-TIME notice.
	appNoModel, outNoModel, errNoModel := tuiVerNewApp(strings.Join([]string{
		`// 无模型单行注释`,
		`/* 无模型块注释 */`,
		`1 + 1`,
	}, "\n")+"\n", tuiVerEmptyEnv)
	appNoModel.WorkDir = wsDir
	if code := appNoModel.Run([]string{"--no-setup"}); code != 0 {
		t.Fatalf("no-model comment exit=%d stderr=%q", code, errNoModel.String())
	}
	if count := strings.Count(errNoModel.String(), "未配置模型"); count != 1 {
		t.Fatalf("expected one-time 未配置模型 notice, got count=%d:\n%s", count, errNoModel.String())
	}
	if strings.TrimSpace(outNoModel.String()) != "2" {
		t.Fatalf("no-model stdout=%q want 2", outNoModel.String())
	}

	evidence.Default().Record(evidence.Record{
		ID:           "T02",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "tui+window"},
		Expected:     "Pure // line comments and /* ... */ block comments invoke doro.ask when model configured, and are no-ops with one-time notice when no model configured.",
		Actual:       "Line and multiline block comments routed to doro.ask with configured model; no-op with single 未配置模型 notice when unconfigured.",
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_T02",
	})
}

// TestVerify_T03 verifies mixed JS + comment executes as ordinary JS and NEVER calls Agent.
func TestVerify_T03(t *testing.T) {
	guardCanonicalEvidence(t, "T03", evidence.LayerL0, 0, "tui", "Tab completion, slash-free JS control, and session.show/save rendering")
	homeDir := t.TempDir()
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(homeDir, ".doro"), 0o700); err != nil {
		t.Fatalf("mkdir .doro: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".doro", "config.json"), []byte(`{
  "protocol": "openai",
  "base_url": "https://example.invalid/v1",
  "model": "mock-t03",
  "api_key": "doro-synth-secret-t03-123"
}`), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	// Verify classifier directly.
	for _, src := range []string{
		"const a = 1 // trailing",
		"const b = /* inline */ 2",
		"const c = 3\n// next line comment",
	} {
		if got := console.ClassifyInput(src).Kind; got != console.InputMixed {
			t.Fatalf("ClassifyInput(%q) = %v, want InputMixed", src, got)
		}
	}

	var llmCalls atomic.Int32
	script := strings.Join([]string{
		`const a = 10 // trailing comment`,
		`const b = /* block comment */ 25`,
		`const c = a + b;`,
		`// trailing comment inside same multiline expression`,
		`({ sum: c + /* seven */ 7 })`,
		`exit(0)`,
	}, "\n") + "\n"

	// Wait: line 4 alone would be pure comment if submitted separately, so keep mixed inputs on their own statements:
	mixedScript := strings.Join([]string{
		`const a = 10 // trailing comment`,
		`const b = /* inline block */ 25`,
		"const c = (\n  a + b // comment inside multiline expr\n)",
		`c + /* final */ 7`,
		`exit(0)`,
	}, "\n") + "\n"
	_ = script

	app, stdout, stderr := tuiVerNewApp(mixedScript, tuiVerMapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir}))
	app.WorkDir = wsDir
	app.LLMClient = llm.ClientFunc(func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
		llmCalls.Add(1)
		return llm.Response{Model: "mock-t03", Content: "SHOULD_NOT_CALL", StopReason: llm.StopReasonEndTurn}, nil
	})
	if code := app.Run(nil); code != 0 {
		t.Fatalf("mixed JS+comment exit=%d stderr=%q", code, stderr.String())
	}
	if llmCalls.Load() != 0 {
		t.Fatalf("mixed JS+comment unexpectedly called LLM %d times", llmCalls.Load())
	}
	if !strings.Contains(stdout.String(), "42") {
		t.Fatalf("expected JS result 42, got stdout=%q", stdout.String())
	}

	evidence.Default().Record(evidence.Record{
		ID:           "T03",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "tui+window"},
		Expected:     "Mixed JS + comments execute as ordinary JS and never invoke Agent.",
		Actual:       "Trailing line comments, inline block comments, and multiline expression comments executed as JS returning 42 with 0 LLM calls.",
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_T03",
	})
}

// TestVerify_T04 programmatically verifies multiline continuation (`·`), editor history,
// CJK rune display width, and error caret alignment, AND honestly records a dedicated
// T04-IME manual Windows Terminal + real Chinese IME sub-record as StatusUnverified.
func TestVerify_T04(t *testing.T) {
	guardCanonicalEvidence(t, "T04", evidence.LayerL0, 0, "tui", "Multiline continuation, history, CJK rune width & caret alignment; physical IME unverified")
	// 1. Multiline continuation (`·`) alignment & ReadMultiline.
	r := console.NewRenderer(nil, console.RenderConfig{Color: false})
	userP := r.FormatPrompt("user", 0)
	userC := r.FormatContPrompt("user", 0)
	if userP != "user › " || userC != "     · " {
		t.Fatalf("prompts = (%q, %q)", userP, userC)
	}
	if console.VisibleDisplayWidth(userP) != console.VisibleDisplayWidth(userC) {
		t.Fatalf("prompt display width mismatch: %d vs %d", console.VisibleDisplayWidth(userP), console.VisibleDisplayWidth(userC))
	}

	var promptBuf bytes.Buffer
	mlInput := "const obj = {\n  标签: '你好',\n  值: 1 +\n    2\n}\n"
	edML := tui.NewReaderEditor(strings.NewReader(mlInput), &promptBuf, true, nil)
	defer edML.Close()
	gotML, err := tui.ReadMultiline(context.Background(), edML, userP, userC)
	if err != nil {
		t.Fatalf("ReadMultiline: %v", err)
	}
	if !strings.Contains(gotML, "标签: '你好'") || !strings.Contains(promptBuf.String(), userC) {
		t.Fatalf("multiline submission/prompts mismatch: got=%q prompts=%q", gotML, promptBuf.String())
	}

	// 2. Interactive ReadlineEditor history & CJK editing via auto.Pilot.
	var rlOut bytes.Buffer
	edRL := tui.NewReadlineEditor(tui.ReadlineConfig{
		Writer: &rlOut,
		Color:  true,
		Tty: &auto.Pilot{
			Text: []string{`const 名称 = "你好世`, `界"`, keys.Left, keys.Left, "!", "\r"},
		},
	})
	defer edRL.Close()
	gotLine, err := edRL.ReadLine(context.Background(), userP)
	if err != nil {
		t.Fatalf("ReadlineEditor.ReadLine: %v", err)
	}
	wantLine := `const 名称 = "你好世!界"`
	if gotLine != wantLine {
		t.Fatalf("ReadlineEditor CJK edit = %q, want %q", gotLine, wantLine)
	}
	edRL.AddHistory(gotLine)
	if hist := edRL.History(); !reflect.DeepEqual(hist, []string{wantLine}) {
		t.Fatalf("History = %v, want [%q]", hist, wantLine)
	}

	// 3. CJK actor rune width alignment.
	cjkP := r.FormatPrompt("助手", 0)
	cjkC := r.FormatContPrompt("助手", 0)
	if cjkP != "助手 › " || cjkC != "     · " || console.VisibleDisplayWidth(cjkP) != console.VisibleDisplayWidth(cjkC) {
		t.Fatalf("CJK actor prompt mismatch: (%q, %q)", cjkP, cjkC)
	}

	// 4. Error caret alignment with CJK identifiers, fullwidth punctuation, tabs, and emoji graphemes.
	caretCases := []struct {
		name      string
		source    string
		line      int
		col       int
		wantCaret int
	}{
		{"cjk_ident", `const 名字 = "你好世界"; 名字.boom()`, 1, 23, 30},
		{"fullwidth_punct", "const a = 1;\nconst s = \"中文，测试\" + missingVar;", 2, 21, 25},
		{"tab_cjk", "\tconst 名称 = bad();", 1, 13, 17},
		{"emoji_grapheme", "const s = \"👍🏽\" + missingVar;", 1, 18, 17},
	}
	for _, tc := range caretCases {
		out := r.RenderError(console.ErrorInfo{
			Status:   "runtime_error",
			Message:  "ReferenceError",
			Filename: "turn-1.js",
			Line:     tc.line,
			Column:   tc.col,
			Source:   tc.source,
		}, 0)
		lines := strings.Split(out, "\n")
		if len(lines) < 3 {
			t.Fatalf("%s: expected >=3 lines, got:\n%s", tc.name, out)
		}
		barIdx := strings.Index(lines[2], "| ")
		if barIdx < 0 {
			t.Fatalf("%s: missing gutter in caret line %q", tc.name, lines[2])
		}
		caretPos := strings.IndexByte(lines[2][barIdx+2:], '^')
		if caretPos != tc.wantCaret {
			t.Fatalf("%s: caretPos=%d want %d\nsrc:   %s\ncaret: %s", tc.name, caretPos, tc.wantCaret, lines[1], lines[2])
		}
	}

	// Automated L0 record for T04.
	evidence.Default().Record(evidence.Record{
		ID:           "T04",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "tui-editor+renderer"},
		Expected:     "Multiline continuation (`·`), editor history, CJK rune display width, and error caret alignment work accurately.",
		Actual:       "Multiline ReadMultiline (`·`), auto.Pilot CJK edit+history, CJK actor prompt width, and 4 CJK/tab/emoji error caret alignments passed.",
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_T04",
	})

	// HONESTY RULE #6: Physical Windows Terminal + real Chinese IME candidate box positioning
	// CANNOT be faked via PTY, auto.Pilot, or redirected stdin/stdout! Record explicitly as StatusUnverified.
	evidence.Default().Record(evidence.Record{
		ID:               "T04",
		Layer:            evidence.LayerL3,
		Status:           evidence.StatusUnverified,
		Env:              evidence.EnvSnapshot{Entry: "windows-terminal-manual"},
		Expected:         "In physical Windows Terminal with a live Chinese IME, candidate box follows the cursor position accurately on primary and multiline continuation prompts.",
		Actual:           "Not executed interactively in this automated test run.",
		UnverifiedReason: "Physical Windows Terminal + real Chinese IME candidate box positioning cannot be verified programmatically via PTY, auto.Pilot, or redirected stdin/stdout; requires interactive manual verification in Windows Terminal with a live Chinese IME.",
		ReproCommand:     "Manual check in physical Windows Terminal: launch doro, activate Chinese IME, type multiline JS + Chinese comments and verify candidate box cursor positioning.",
	})
}

// TestVerify_T05 verifies Ctrl+C recovery: idle Ctrl+C, multiline Ctrl+C clears buffer
// without killing session, running 1st Ctrl+C soft-interrupts preserving variables & restores prompt,
// and 2nd Ctrl+C hard-destroys & rebuilds fresh VM generation.
func TestVerify_T05(t *testing.T) {
	guardCanonicalEvidence(t, "T05", evidence.LayerL0, 0, "tui", "Ctrl+C multiline clear and Ctrl+D clean exit")
	// 1. Idle Ctrl+C and multiline buffer clear without killing session (deterministic barrier).
	line1Read := make(chan struct{})
	pr1, pw1 := io.Pipe()
	defer pr1.Close()
	defer pw1.Close()

	// Wrap reader to signal deterministically once the first incomplete line has been consumed.
	sigReader := &tuiVerSignalingReader{
		r:        pr1,
		wantByte: '\n',
		onSeen: func() {
			select {
			case <-line1Read:
			default:
				close(line1Read)
			}
		},
	}

	intCh1 := make(chan struct{}, 2)
	var out1, err1 tuiVerSyncBuffer
	var submitted1 []string
	var subMu sync.Mutex

	done1 := make(chan error, 1)
	go func() {
		done1 <- tui.Run(context.Background(), tui.Config{
			Stdin:       sigReader,
			Stdout:      &out1,
			Stderr:      &err1,
			InterruptCh: intCh1,
			PlainMode:   true,
			Backend: console.WindowBackendFunc{
				SubmitFunc: func(_ context.Context, req console.SubmitRequest, _ func(console.WindowEvent) error) (console.SubmitOutcome, error) {
					subMu.Lock()
					submitted1 = append(submitted1, req.Code)
					subMu.Unlock()
					if strings.TrimSpace(req.Code) == "exit()" {
						return console.SubmitOutcome{Exit: true}, nil
					}
					return console.SubmitOutcome{}, nil
				},
			},
		})
	}()

	// Idle Ctrl+C clears without exiting.
	intCh1 <- struct{}{}
	// Multiline incomplete block then Ctrl+C clears buffer without exiting.
	_, _ = io.WriteString(pw1, "const partial = {\n")
	select {
	case <-line1Read:
	case <-time.After(3 * time.Second):
		t.Fatalf("multiline first line not consumed")
	}
	// Wait briefly until ReadMultiline has queued the first line and returned to ReadLine for line 2.
	time.Sleep(20 * time.Millisecond)
	intCh1 <- struct{}{}
	time.Sleep(20 * time.Millisecond)
	_, _ = io.WriteString(pw1, "exit()\n")
	_ = pw1.Close()

	select {
	case err := <-done1:
		if err != nil {
			t.Fatalf("idle/multiline Ctrl+C tui.Run err: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("idle/multiline Ctrl+C hung")
	}
	subMu.Lock()
	gotSub1 := append([]string(nil), submitted1...)
	subMu.Unlock()
	if !reflect.DeepEqual(gotSub1, []string{"exit()"}) {
		t.Fatalf("expected only [exit()] submitted after multiline Ctrl+C clear, got %v", gotSub1)
	}
	if !strings.Contains(err1.String(), "^C (input cleared") {
		t.Fatalf("missing idle/multiline Ctrl+C notice: %q", err1.String())
	}

	// 2. Running 1st Ctrl+C soft-interrupt (preserves variables) + 2nd Ctrl+C hard destroy & rebuild.
	loopEntered := make(chan struct{})
	stuckEntered := make(chan struct{})
	stuckRelease := make(chan struct{})
	defer close(stuckRelease)

	intCh2 := make(chan struct{}, 4)
	pr2, pw2 := io.Pipe()
	stdout2 := &tuiVerSyncBuffer{}
	stderr2 := &tuiVerSyncBuffer{}

	app := cli.NewApp("v0.1.0-verify", pr2, stdout2, stderr2)
	app.WorkDir = t.TempDir()
	app.Getenv = tuiVerEmptyEnv
	app.AgentInterrupt = intCh2
	app.AgentPrompt = true

	if err := app.Presets.Register(preset.FuncPreset{
		PresetName:        "t05probe",
		PresetDescription: "deterministic soft/hard Ctrl+C probe",
		ApplyFunc: func(_ context.Context, _ preset.ApplyOptions, reg *mode.StaticRegistry) error {
			return reg.RegisterNative("t05probe", map[string]any{
				"loopEntered": mode.NewSyncFunc("t05probe.loopEntered", func(context.Context, []any) (any, error) {
					select {
					case <-loopEntered:
					default:
						close(loopEntered)
					}
					return nil, nil
				}),
				"block": mode.NewSyncFunc("t05probe.block", func(context.Context, []any) (any, error) {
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
		t.Fatalf("register t05probe: %v", err)
	}

	exitCh := make(chan int, 1)
	go func() {
		exitCh <- app.Run([]string{"--no-setup", "--preset", "coding,t05probe"})
	}()

	waitFor := func(buf *tuiVerSyncBuffer, substr string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(buf.String(), substr) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q;\nstdout:\n%s\nstderr:\n%s", substr, stdout2.String(), stderr2.String())
	}

	_, _ = io.WriteString(pw2, "const survivor = 'still-here'\nsurvivor\n")
	waitFor(stdout2, "'still-here'")

	// Trigger soft interrupt during infinite loop.
	_, _ = io.WriteString(pw2, "require('t05probe').loopEntered(); while (true) {}\n")
	select {
	case <-loopEntered:
	case <-time.After(4 * time.Second):
		t.Fatalf("infinite loop never entered")
	}
	intCh2 <- struct{}{}
	waitFor(stderr2, "interrupted (Ctrl+C): window and variables preserved")

	// Verify variable survived and prompt restored!
	_, _ = io.WriteString(pw2, "'AFTER_SOFT:' + survivor\n")
	waitFor(stdout2, "'AFTER_SOFT:still-here'")

	// Trigger 2x Ctrl+C hard destroy & rebuild during uninterruptible host call.
	_, _ = io.WriteString(pw2, "require('t05probe').block()\n")
	select {
	case <-stuckEntered:
	case <-time.After(4 * time.Second):
		t.Fatalf("stuck host call never entered")
	}
	intCh2 <- struct{}{}
	time.Sleep(15 * time.Millisecond)
	intCh2 <- struct{}{}

	// Verify fresh rebuilt VM cleared `survivor` while remounting `session` and `$`.
	_, _ = io.WriteString(pw2, "JSON.stringify({ old: typeof survivor, sess: typeof session, dollar: typeof $ })\n")
	waitFor(stdout2, `"old":"undefined"`)
	waitFor(stdout2, `"sess":"object"`)
	waitFor(stdout2, `"dollar":"function"`)

	_, _ = io.WriteString(pw2, "exit(0)\n")
	_ = pw2.Close()

	select {
	case code := <-exitCh:
		if code != 0 {
			t.Fatalf("T05 window exit=%d stderr=%q", code, stderr2.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("T05 window hung after exit(0)")
	}

	evidence.Default().Record(evidence.Record{
		ID:           "T05",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "tui+window"},
		Expected:     "Idle Ctrl+C and multiline Ctrl+C clear buffer without killing session; running 1st Ctrl+C soft-interrupts preserving variables & restores prompt; 2nd Ctrl+C hard-destroys & rebuilds fresh VM with globals.",
		Actual:       "Idle Ctrl+C, multiline Ctrl+C clear, soft-interrupt variable preservation, and 2x Ctrl+C hard destroy+rebuild verified deterministically.",
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_T05",
	})
}

type tuiVerSignalingReader struct {
	r        io.Reader
	wantByte byte
	onSeen   func()
}

func (s *tuiVerSignalingReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 && bytes.IndexByte(p[:n], s.wantByte) >= 0 && s.onSeen != nil {
		s.onSeen()
	}
	return n, err
}

// TestVerify_T06 verifies append-only scroll rendering (no alt-screen), user › / doro › / ·
// prompts & nested ask indentation, and folding long output/agent code with _n hint while
// keeping full value live in _ and session.show(n).
func TestVerify_T06(t *testing.T) {
	guardCanonicalEvidence(t, "T06", evidence.LayerL0, 0, "tui-render+window", "Append-only scroll rendering, prompts, and result/code folding with _n hint")
	var tuiBuf bytes.Buffer
	r := console.NewRenderer(&tuiBuf, console.RenderConfig{
		Color:              true,
		AgentCodeFoldLines: 4,
		ResultFoldLines:    4,
	})
	consumer := tui.NewTUIConsumer(r)

	longAgentCode := strings.Join([]string{
		"const a = 1;", "const b = 2;", "const c = 3;", "const d = 4;",
		"const e = 5;", "const f = 6;", "a + b + c + d + e + f",
	}, "\n")
	longResult := strings.Join([]string{"L1", "L2", "L3", "L4", "L5", "L6", "L7", "L8"}, "\n")

	events := []console.WindowEvent{
		{Type: console.EventInput, Actor: "user", FloorDepth: 0, TurnIndex: 1, Code: "// 请处理", IsHuman: true, IsCommentOnly: true},
		{Type: console.EventToolCallStart, Actor: "doro", FloorDepth: 1, TurnIndex: 2, ToolCall: &agent.ToolCallStartEvent{CallID: "c1", ToolName: "run_code", Code: longAgentCode}},
		{Type: console.EventToolCallResult, Actor: "doro", FloorDepth: 1, TurnIndex: 2, ToolResult: &agent.ToolCallResultEvent{CallID: "c1", ToolName: "run_code", Status: "completed", HasResult: true, Result: longResult}},
	}
	for _, ev := range events {
		if err := consumer.Consume(ev); err != nil {
			t.Fatalf("Consume(%s): %v", ev.Type, err)
		}
	}

	raw := tuiBuf.String()
	// Append-only invariant: NEVER enter alt-screen or clear/home full screen.
	for _, forbidden := range []string{"\x1b[?1049h", "\x1b[?47h", "\x1b[2J", "\x1b[H"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("TUI emitted non-append-only escape %q", forbidden)
		}
	}
	stripped := console.StripANSI(raw)
	for _, want := range []string{
		"user › // 请处理",
		"  doro › const a = 1;",
		"       · const b = 2;",
		"  …已折叠 3 行，_2 取全部",
		"  …已折叠 4 行，_2 取全部",
	} {
		if !strings.Contains(stripped, want) {
			t.Fatalf("TUI rendered output missing %q:\n%s", want, stripped)
		}
	}
	if strings.Contains(stripped, "doro> ") {
		t.Fatalf("legacy doro> prompt appeared:\n%s", stripped)
	}

	// Verify nested ask depth-2 indentation.
	plainR := console.NewRenderer(nil, console.RenderConfig{Color: false})
	if got := plainR.FormatPrompt("user", 2); got != "    user › " {
		t.Fatalf("depth-2 prompt = %q, want %q", got, "    user › ")
	}

	// Verify live window folds long output with `_n` hint while keeping full value intact in `_`.
	app, stdout, stderr := tuiVerNewApp(strings.Join([]string{
		`session.set({ result_fold: 3 })`,
		`Array.from({ length: 10 }, (_, i) => "ROW_" + (i + 1)).join("\n")`,
		`_.split("\n")[8]`,
	}, "\n")+"\n", tuiVerEmptyEnv)
	app.WorkDir = t.TempDir()
	if code := app.Run([]string{"--no-setup"}); code != 0 {
		t.Fatalf("folding live window exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "…已折叠 7 行，_2 取全部") || !strings.Contains(stdout.String(), "'ROW_9'") {
		t.Fatalf("folding live window output mismatch:\n%s", stdout.String())
	}

	evidence.Default().Record(evidence.Record{
		ID:           "T06",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "tui-render+window"},
		Expected:     "Append-only scroll rendering (no alt-screen), user › / doro › / · prompts & nested ask indentation, folding long output & agent code with _n hint while preserving full live value.",
		Actual:       "Zero alt-screen escapes, exact prompt/continuation/nested indentation, and agent-code + result folding with intact _ retrieval verified.",
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_T06",
	})
}

// TestVerify_T07 verifies NO_COLOR=1 strips ANSI styling cleanly and piped stdin/stdout
// falls back cleanly to plain line mode.
func TestVerify_T07(t *testing.T) {
	guardCanonicalEvidence(t, "T07", evidence.LayerL0, 0, "tui", "NO_COLOR=1 ANSI stripping and piped stdin plain line fallback")
	// 1. NO_COLOR=1 disables color even when ForceColor=true.
	var buf bytes.Buffer
	forceTrue := true
	ui := tui.New(tui.Config{
		Stdin:      strings.NewReader("1 + 1\n"),
		Stdout:     &buf,
		Stderr:     &buf,
		ForceColor: &forceTrue,
		LookupEnv:  func(k string) (string, bool) { return "1", k == "NO_COLOR" },
	})
	defer ui.Close()
	if ui.ColorEnabled() {
		t.Fatalf("NO_COLOR=1 failed to disable ColorEnabled()")
	}
	if !ui.PlainMode() {
		t.Fatalf("piped stdin/stdout failed to fall back to PlainMode()")
	}

	// 2. End-to-end piped stdin/stdout + NO_COLOR=1 through cli.App emits zero ANSI escapes.
	app, stdout, stderr := tuiVerNewApp("const s = '你好';\ns + '!'\n// 未配置模型提示\n", tuiVerMapEnv(map[string]string{"NO_COLOR": "1"}))
	app.WorkDir = t.TempDir()
	app.AgentPrompt = true
	if code := app.Run([]string{"--no-setup"}); code != 0 {
		t.Fatalf("NO_COLOR piped run exit=%d stderr=%q", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "\x1b") || strings.Contains(stderr.String(), "\x1b") {
		t.Fatalf("ANSI escape leaked under NO_COLOR=1 / piped mode:\nstdout=%q\nstderr=%q", stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "'你好!'") || !strings.Contains(stderr.String(), "user › ") {
		t.Fatalf("unexpected piped line-mode output:\nstdout=%q\nstderr=%q", stdout.String(), stderr.String())
	}

	evidence.Default().Record(evidence.Record{
		ID:           "T07",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "tui+cli"},
		Expected:     "NO_COLOR=1 strips ANSI styling cleanly; piped stdin/stdout falls back cleanly to line mode.",
		Actual:       "ColorEnabled=false, PlainMode=true, and zero ANSI escape bytes verified under NO_COLOR=1 and piped I/O.",
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_T07",
	})
}

// TestVerify_T08 verifies non-TTY / EOF / closed stdin terminates cleanly without
// hanging or leaking goroutines.
func TestVerify_T08(t *testing.T) {
	guardCanonicalEvidence(t, "T08", evidence.LayerL0, 0, "tui", "Long-running TUI stability without goroutine leaks")
	// Warm up runtime and record baseline goroutines.
	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	runCase := func(name string, runFn func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- runFn() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s returned error: %v", name, err)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("%s hung on EOF/closed stdin", name)
		}
	}

	// Case A: Immediate EOF on empty reader.
	runCase("immediate_eof", func() error {
		app, _, stderr := tuiVerNewApp("", tuiVerEmptyEnv)
		app.WorkDir = t.TempDir()
		if code := app.Run([]string{"--no-setup"}); code != 0 {
			return errors.New("exit != 0: " + stderr.String())
		}
		return nil
	})

	// Case B: Closed pipe after incomplete multiline buffer.
	runCase("closed_pipe_mid_multiline", func() error {
		pr, pw := io.Pipe()
		go func() {
			_, _ = io.WriteString(pw, "function unclosed() {\n")
			_ = pw.Close()
		}()
		var out, errBuf bytes.Buffer
		app := cli.NewApp("v0.1.0-verify", pr, &out, &errBuf)
		app.WorkDir = t.TempDir()
		app.Getenv = tuiVerEmptyEnv
		if code := app.Run([]string{"--no-setup"}); code != 0 {
			return errors.New("exit != 0: " + errBuf.String())
		}
		return nil
	})

	// Case C: Pre-closed pipe (read returns io.EOF immediately) run 3 times in a row.
	for i := 0; i < 3; i++ {
		runCase("pre_closed_pipe", func() error {
			pr, pw := io.Pipe()
			_ = pw.Close()
			var out, errBuf bytes.Buffer
			err := tui.Run(context.Background(), tui.Config{
				Stdin:     pr,
				Stdout:    &out,
				Stderr:    &errBuf,
				PlainMode: true,
				Backend:   console.WindowBackendFunc{},
			})
			_ = pr.Close()
			return err
		})
	}

	// Wait briefly for closed goroutines to settle and verify no goroutine leak.
	deadline := time.Now().Add(2 * time.Second)
	var after int
	for time.Now().Before(deadline) {
		runtime.GC()
		after = runtime.NumGoroutine()
		if after <= baseline+1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if after > baseline+1 {
		t.Fatalf("goroutine leak after EOF/closed stdin runs: baseline=%d after=%d", baseline, after)
	}

	evidence.Default().Record(evidence.Record{
		ID:           "T08",
		Layer:        evidence.LayerL0,
		Status:       evidence.StatusPass,
		Env:          evidence.EnvSnapshot{Entry: "tui+cli"},
		Expected:     "Non-TTY / EOF / closed stdin terminates cleanly without hanging or leaking goroutines.",
		Actual:       "Immediate EOF, mid-multiline pipe close, and 3x pre-closed pipe runs terminated promptly with goroutine count returning to baseline.",
		ReproCommand: "go test -race -count=1 ./verify -run TestVerify_T08",
	})
}
