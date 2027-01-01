package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter/auto"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/internal/tui"
)

func TestTUIWave3_DispatchApprovalZeroSideEffectsAndDefaultYOLO(t *testing.T) {
	t.Run("approval_mutating_rejects_bare_enter_ime_and_denies_with_zero_side_effects", func(t *testing.T) {
		wsDir := t.TempDir()
		app, stdout, stderr := newTestApp("", mapEnv(map[string]string{"NO_COLOR": "1"}))
		app.WorkDir = wsDir

		// Verify dispatch-time approval prompts on fs.write (showing kind & target)
		// and exec.run (showing SecretEnvNames names only & exec BoundaryNote),
		// rejecting bare Enter + IME text + stray keys, denying on 'n' & Esc with 0 side effects!
		const envSecret = "doro-synth-secret-env-334455"
		t.Setenv("SYNTH_DEPLOY_TOKEN", envSecret)

		var terminal bytes.Buffer
		pilot := &auto.Pilot{Text: []string{
			// 1. fs.write denied after bare Enter, IME "是", full-width "ｙ", stray "k", then "n"
			`let err1 = ""; try { await require("node:fs/promises").writeFile("denied.txt", "should-not-exist"); } catch (e) { err1 = String(e.message || e); } err1`, keys.Enter,
			keys.Enter,      // bare Enter -> rejected
			"是", keys.Enter, // IME -> rejected
			"ｙ", keys.Enter, // full-width -> rejected
			"k", keys.Enter, // stray -> rejected
			"n", keys.Enter, // explicit deny -> 0 disk writes!
			// 2. exec.run with secretEnv denied via Esc -> 0 execution side effects!
			`let err2 = ""; try { await exec.run("echo", ["hello"], { secretEnv: { DEPLOY_TOK: "SYNTH_DEPLOY_TOKEN" } }); } catch (e) { err2 = String(e.message || e); } err2`, keys.Enter,
			keys.Escape, // Esc -> deny once cleanly
			// 3. fs.write allowed explicitly via "yes" -> file written!
			`await require("node:fs/promises").writeFile("allowed.txt", "ok-written\n"); "WRITE_OK"`, keys.Enter,
			"yes", keys.Enter,
			`exit(0)`, keys.Enter,
		}}
		ed := tui.NewReadlineEditor(tui.ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
		defer ed.Close()

		flags := DefaultCommonFlagsForMode(ModeREPL)
		flags.HostCaps = hostcap.FullLocal()
		flags.ApprovalMode = "mutating"
		flags.ApprovalModeSet = true
		eff, err := app.EffectiveConfig(t.Context(), ModeREPL, flags)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		code := app.runInteractiveWindow(ctx, interactiveWindowOptions{
			Mode:        ModeREPL,
			Common:      flags,
			Effective:   eff,
			ForcePrompt: true,
			Editor:      ed,
		})
		if code != ExitOK {
			t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
		if len(pilot.Text) != 0 {
			t.Fatalf("unconsumed keys: %q", pilot.Text)
		}

		// Denied write must have 0 side effects!
		if _, err := os.Stat(filepath.Join(wsDir, "denied.txt")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("denied fs.write created denied.txt!")
		}
		// Allowed write succeeded!
		raw, err := os.ReadFile(filepath.Join(wsDir, "allowed.txt"))
		if err != nil || string(raw) != "ok-written\n" {
			t.Fatalf("allowed.txt = (%q, %v), want ok-written\\n", string(raw), err)
		}

		outStr := stdout.String()
		if strings.ContainsRune(outStr, '\x1b') {
			t.Fatalf("NO_COLOR=1 stdout emitted ANSI escape:\n%q", outStr)
		}
		// Secret literal MUST NEVER appear in stdout/stderr/terminal!
		if strings.Contains(outStr+stderr.String()+terminal.String(), envSecret) {
			t.Fatalf("secret env value leaked into TUI output!")
		}
		for _, want := range []string{
			"[confirm action] fs.write -> denied.txt",
			"explicit confirmation required",
			"[confirm action] exec.run -> echo",
			"secret_env: [DEPLOY_TOK] (names only)",
			"boundary: subprocess runs with host-user privileges",
			"denied via Esc",
			"WRITE_OK",
		} {
			if !strings.Contains(outStr, want) {
				t.Errorf("stdout missing %q:\n%s", want, outStr)
			}
		}
		// Confirmation answers must NEVER enter JS history.
		for _, h := range ed.History() {
			if h == "n" || h == "yes" || h == "是" {
				t.Fatalf("confirmation leaked into JS history: %q", ed.History())
			}
		}
	})

	t.Run("confirm_flag_triggers_dispatch_time_confirmation_even_after_run_code_allow", func(t *testing.T) {
		wsDir := t.TempDir()
		app, stdout, stderr := newTestApp("", mapEnv(map[string]string{"NO_COLOR": "1"}))
		app.WorkDir = wsDir
		app.LLMClient = llm.NewMockClient(
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "tc-1",
					Name:      "run_code",
					Arguments: json.RawMessage(`{"code":"let m = 'WROTE'; try { await require('node:fs/promises').writeFile('confirm_blocked.txt', 'bad'); } catch (e) { m = 'DENIED:' + e.message; } m"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: req.Model, ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "done after deny"})
				return llm.Response{Model: req.Model, Content: "done after deny", StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		var terminal bytes.Buffer
		pilot := &auto.Pilot{Text: []string{
			"// write a file", keys.Enter,
			"y", keys.Enter, // allow outer run_code
			"n", keys.Enter, // deny dispatch-time fs.write -> 0 disk side effects!
			"exit(0)", keys.Enter,
		}}
		ed := tui.NewReadlineEditor(tui.ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
		defer ed.Close()

		flags := DefaultCommonFlagsForMode(ModeAgent)
		flags.HostCaps = hostcap.FullLocal()
		eff, err := app.EffectiveConfig(t.Context(), ModeAgent, flags)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		code := app.runInteractiveWindow(ctx, interactiveWindowOptions{
			Mode:        ModeAgent,
			Common:      flags,
			Effective:   eff,
			HasModel:    true,
			Confirm:     true,
			ForcePrompt: true,
			Editor:      ed,
		})
		if code != ExitOK {
			t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
		if _, err := os.Stat(filepath.Join(wsDir, "confirm_blocked.txt")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("outer run_code approval bypassed dispatch-time confirmation and created confirm_blocked.txt!")
		}
		if !strings.Contains(stdout.String(), "[confirm action] fs.write -> confirm_blocked.txt") {
			t.Fatalf("expected dispatch-time confirmation prompt in stdout:\n%s", stdout.String())
		}
	})

	t.Run("trusted_local_cli_default_remains_yolo", func(t *testing.T) {
		wsDir := t.TempDir()
		app, stdout, stderr := newTestApp(`await require("node:fs/promises").writeFile("yolo.txt", "fast"); "YOLO_OK"`+"\nexit(0)\n", emptyEnv)
		app.WorkDir = wsDir
		if code := app.Run([]string{"--no-setup"}); code != ExitOK {
			t.Fatalf("default YOLO exit=%d stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "YOLO_OK") {
			t.Fatalf("stdout missing YOLO_OK: %q", stdout.String())
		}
		got, err := os.ReadFile(filepath.Join(wsDir, "yolo.txt"))
		if err != nil || string(got) != "fast" {
			t.Fatalf("yolo.txt = (%q, %v), want fast", string(got), err)
		}
	})
}

func TestTUIWave3_ProtectedSecretInputToVaultAndFailClosed(t *testing.T) {
	const secretVal = "doro-w3-protected-secret-998877"

	// 1. Non-TTY pipe with NO SecretReader MUST fail closed with ErrSecretInputUnavailable
	//    without echoing or consuming plaintext when doro invokes user.ask({secret:true}).
	t.Run("non_tty_fails_closed", func(t *testing.T) {
		wsDir := t.TempDir()
		app, stdout, stderr := newTestApp("// ask me for a secret\nexit(0)\n", emptyEnv)
		app.WorkDir = wsDir
		app.LLMClient = llm.NewMockClient(
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "sec-pipe-1",
					Name:      "run_code",
					Arguments: json.RawMessage(`{"code":"let errMsg = ''; try { await user.ask('Enter API token', { secret: true }); } catch (e) { errMsg = String(e.message || e); } errMsg"}`),
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: req.Model, ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "handled fail-closed"})
				return llm.Response{Model: req.Model, Content: "handled fail-closed", StopReason: llm.StopReasonEndTurn}, nil
			},
		)
		if code := app.Run([]string{"--no-setup"}); code != ExitOK {
			t.Fatalf("non-TTY secret test exit=%d stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), secrets.ErrSecretInputUnavailable.Error()) {
			t.Fatalf("expected ErrSecretInputUnavailable on non-TTY, got stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	// 2. Protected SecretReader stores secret in shared WindowState.Vault(), returns
	//    frozen opaque SecretHandle, passes into exec.run({secretEnv}) for child
	//    verification, and NEVER leaks into stdout, stderr, history, or debuglog!
	t.Run("protected_secret_vault_to_subprocess_zero_leaks", func(t *testing.T) {
		wsDir := t.TempDir()
		debugPath := filepath.Join(t.TempDir(), "secret-debug.jsonl")
		env := mapEnv(map[string]string{
			"NO_COLOR":       "1",
			"DORO_DEBUG_LOG": debugPath,
		})
		app, stdout, stderr := newTestApp("", env)
		app.WorkDir = wsDir

		sinkFile := filepath.Join(wsDir, "child_env_sink.txt")
		var writeCmdJS string
		if runtime.GOOS == "windows" {
			writeCmdJS = `await exec.run("cmd", ["/c", "echo %MY_DEPLOY_TOK%>child_env_sink.txt"], { secretEnv: { MY_DEPLOY_TOK: h } })`
		} else {
			writeCmdJS = `await exec.run("sh", ["-c", "printf '%s' \"$MY_DEPLOY_TOK\" > child_env_sink.txt"], { secretEnv: { MY_DEPLOY_TOK: h } })`
		}
		jsCode := `const h = await user.ask("Enter deploy token", { secret: true }); ` + writeCmdJS + `; ({ frozen: Object.isFrozen(h), str: String(h), json: JSON.stringify(h), id: h.id })`
		argsJSON, _ := json.Marshal(map[string]any{"code": jsCode})

		app.LLMClient = llm.NewMockClient(
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				tc := llm.ToolCall{
					ID:        "sec-tty-1",
					Name:      "run_code",
					Arguments: argsJSON,
				}
				_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
				return llm.Response{Model: req.Model, ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
			},
			func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
				_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "secret deploy complete"})
				return llm.Response{Model: req.Model, Content: "secret deploy complete", StopReason: llm.StopReasonEndTurn}, nil
			},
		)

		var terminal bytes.Buffer
		pilot := &auto.Pilot{Text: []string{
			`// run deploy with protected secret`, keys.Enter,
			`JSON.stringify(session.history())`, keys.Enter,
			`exit(0)`, keys.Enter,
		}}
		ed := tui.NewReadlineEditor(tui.ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
		defer ed.Close()

		flags := DefaultCommonFlagsForMode(ModeAgent)
		flags.HostCaps = hostcap.FullLocal()
		eff, err := app.EffectiveConfig(t.Context(), ModeAgent, flags)
		if err != nil {
			t.Fatal(err)
		}

		var readerCalls atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		code := app.runInteractiveWindow(ctx, interactiveWindowOptions{
			Mode:        ModeAgent,
			Common:      flags,
			Effective:   eff,
			HasModel:    true,
			ForcePrompt: true,
			Editor:      ed,
			SecretReader: func(_ context.Context, _ string) (string, error) {
				readerCalls.Add(1)
				return secretVal, nil
			},
		})
		if code != ExitOK {
			t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
		if readerCalls.Load() != 1 {
			t.Fatalf("SecretReader calls = %d, want 1", readerCalls.Load())
		}

		// Verify child subprocess actually received the exact secret from shared WindowState.Vault()!
		sinkRaw, err := os.ReadFile(sinkFile)
		if err != nil {
			t.Fatalf("read child_env_sink.txt: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
		}
		if strings.TrimSpace(string(sinkRaw)) != secretVal {
			t.Fatalf("child subprocess env = %q, want %q", strings.TrimSpace(string(sinkRaw)), secretVal)
		}

		// Verify secret NEVER appeared in stdout, stderr, terminal output, readline history, or debuglog!
		outStr := stdout.String()
		if !strings.Contains(outStr, "[REDACTED_SECRET]") {
			t.Fatalf("expected [REDACTED_SECRET] handle rendering in stdout:\n%s", outStr)
		}
		for label, corpus := range map[string]string{
			"stdout":   outStr,
			"stderr":   stderr.String(),
			"terminal": terminal.String(),
		} {
			if strings.Contains(corpus, secretVal) {
				t.Fatalf("secret leaked into %s!", label)
			}
		}
		for _, h := range ed.History() {
			if strings.Contains(h, secretVal) {
				t.Fatalf("secret leaked into readline history!")
			}
		}
		if debuglog.Enabled {
			if rawDbg, rErr := os.ReadFile(debugPath); rErr == nil && strings.Contains(string(rawDbg), secretVal) {
				t.Fatalf("secret leaked into debuglog!")
			}
		}
	})
}

type testMemArchiveStore struct {
	entry *host.PersistedSession
}

func (s *testMemArchiveStore) Save(_ context.Context, snap host.PersistedSession, _ host.VM) (*host.ArchiveRecord, error) {
	cp := snap
	s.entry = &cp
	rec := snap.Archive
	return &rec, nil
}

func (s *testMemArchiveStore) Load(_ context.Context, key host.SessionKey) (*host.PersistedSession, error) {
	if s.entry == nil || s.entry.Key.Normalize() != key.Normalize() {
		return nil, nil
	}
	cp := *s.entry
	return &cp, nil
}

func (s *testMemArchiveStore) Delete(_ context.Context, _ host.SessionKey) error {
	s.entry = nil
	return nil
}

func TestTUIWave3_ReceiptsDiffsDotDiffDotUndoAndReconcileResume(t *testing.T) {
	wsDir := t.TempDir()
	targetFile := filepath.Join(wsDir, "app.txt")
	if err := os.WriteFile(targetFile, []byte("line1\nold_line\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Part A: Live edit -> receipt badge + file diff stats -> `.diff app.txt` -> `.undo app.txt` restores original!
	app, stdout, stderr := newTestApp("", mapEnv(map[string]string{"NO_COLOR": "1"}))
	app.WorkDir = wsDir

	var terminal bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		`await require("doro/edit").edit("app.txt", "old_line", "new_line"); "EDITED"`, keys.Enter,
		`.diff app.txt`, keys.Enter,
		`.undo app.txt`, keys.Enter,
		`exit(0)`, keys.Enter,
	}}
	ed := tui.NewReadlineEditor(tui.ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
	defer ed.Close()

	flags := DefaultCommonFlagsForMode(ModeREPL)
	flags.HostCaps = hostcap.FullLocal()
	eff, err := app.EffectiveConfig(t.Context(), ModeREPL, flags)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	code := app.runInteractiveWindow(ctx, interactiveWindowOptions{
		Mode:      ModeREPL,
		Common:    flags,
		Effective: eff,
		Editor:    ed,
	})
	if code != ExitOK {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	// `.undo app.txt` must have restored app.txt cleanly on disk!
	restored, err := os.ReadFile(targetFile)
	if err != nil || string(restored) != "line1\nold_line\nline3\n" {
		t.Fatalf("app.txt after .undo = (%q, %v), want original content", string(restored), err)
	}
	outStr := stdout.String()
	if strings.ContainsRune(outStr, '\x1b') {
		t.Fatalf("NO_COLOR=1 stdout emitted ANSI escape:\n%q", outStr)
	}
	for _, want := range []string{
		"receipts: 1 edit · 0 denied",
		"M app.txt (+1/-1)",
		"-old_line",
		"+new_line",
		"restored",
	} {
		if !strings.Contains(outStr, want) {
			t.Errorf("stdout missing %q:\n%s", want, outStr)
		}
	}
	if slices.Contains(ed.History(), ".diff app.txt") || slices.Contains(ed.History(), ".undo app.txt") {
		t.Fatalf("dot-commands leaked into history: %q", ed.History())
	}

	// Part B: Reopen an archived session where disk file diverged externally ->
	// ReconcileArchive notice is displayed cleanly in TUI without replaying writes!
	if err := os.WriteFile(targetFile, []byte("external_user_edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	key := host.SessionKey{Namespace: "tui", Name: "resume-test"}
	store := &testMemArchiveStore{
		entry: &host.PersistedSession{
			Key:          key.Normalize(),
			SessionID:    "sess-prev-1",
			VMGeneration: 1,
			CWD:          wsDir,
			InitialCWD:   wsDir,
			Archive: host.ArchiveRecord{
				Reason:       host.ArchiveReasonManual,
				VMGeneration: 1,
				Bindings: []host.BindingSummary{
					{Name: "liveSocket", Restorable: false, DroppedReason: "non-serializable"},
				},
			},
			TouchedFiles: []host.PersistedFileState{
				{Path: "app.txt", LastWrittenHash: strings.Repeat("a", 64), ChangeType: "modified"},
			},
			HadRunningBGProcs:  1,
			HadUnknownReceipts: true,
		},
	}

	app2, stdout2, stderr2 := newTestApp("", mapEnv(map[string]string{"NO_COLOR": "1"}))
	app2.WorkDir = wsDir
	var term2 bytes.Buffer
	ed2 := tui.NewReadlineEditor(tui.ReadlineConfig{
		Writer: &term2,
		Tty:    &auto.Pilot{Text: []string{"exit(0)", keys.Enter}},
		Color:  false,
	})
	defer ed2.Close()

	code2 := app2.runInteractiveWindow(ctx, interactiveWindowOptions{
		Mode:         ModeREPL,
		Common:       flags,
		Effective:    eff,
		Editor:       ed2,
		ArchiveStore: store,
		SessionKey:   key,
	})
	if code2 != ExitOK {
		t.Fatalf("resume exit=%d stdout=%s stderr=%s", code2, stdout2.String(), stderr2.String())
	}
	// Disk file must remain untouched (NEVER auto-replayed on resume!).
	afterResume, _ := os.ReadFile(targetFile)
	if string(afterResume) != "external_user_edit\n" {
		t.Fatalf("archive resume mutated disk file: %q", string(afterResume))
	}
	out2 := stdout2.String()
	if strings.ContainsRune(out2, '\x1b') {
		t.Fatalf("NO_COLOR=1 resume stdout emitted ANSI:\n%q", out2)
	}
	for _, want := range []string{
		"resumed archived session — disk reconciliation:",
		"externally modified: app.txt",
		"1 background process(es) terminated at archive time",
		"unrecovered bindings: liveSocket (non-serializable)",
		"unknown-outcome writes",
		"no previous writes or commands were automatically replayed",
	} {
		if !strings.Contains(out2, want) {
			t.Errorf("resume stdout missing %q:\n%s", want, out2)
		}
	}
}

func TestTUIWave3_SetupFailsClosedOnNonTTYWithoutSecretReader(t *testing.T) {
	homeDir := t.TempDir()
	wsDir := t.TempDir()
	env := mapEnv(map[string]string{"HOME": homeDir, "USERPROFILE": homeDir})

	// Supply protocol, base_url, model, and a plaintext API key over non-TTY stdin
	// WITHOUT SetupSecretReader: setup MUST fail closed with ErrSecretInputUnavailable
	// and NEVER echo the key or write ~/.doro/config.json!
	const leakedCandidate = "sk-must-not-be-read-from-pipe-112233"
	stdin := strings.Join([]string{
		"openai",
		"https://gateway.example/v1",
		"gpt-4o",
		leakedCandidate,
	}, "\n") + "\n"

	app, stdout, stderr := newTestApp(stdin, env)
	app.WorkDir = wsDir
	app.ForceSetupPrompt = true
	// Intentionally leave app.SetupSecretReader == nil.

	code := app.Run(nil)
	if code != ExitSyntaxError {
		t.Fatalf("non-TTY setup without SetupSecretReader exit = %d, want 2 (stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), secrets.ErrSecretInputUnavailable.Error()) {
		t.Fatalf("expected ErrSecretInputUnavailable in stderr, got: %q", stderr.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), leakedCandidate) {
		t.Fatalf("API key leaked into stdout/stderr on non-TTY setup refusal!")
	}
	if _, err := os.Stat(filepath.Join(homeDir, ".doro", "config.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed non-TTY setup must not write ~/.doro/config.json")
	}

	// Verify readSetupSecret directly returns wrapped ErrSecretInputUnavailable on non-TTY.
	_, err := app.readSetupSecret("API Key: ", strings.NewReader(leakedCandidate+"\n"))
	if !errors.Is(err, secrets.ErrSecretInputUnavailable) {
		t.Fatalf("readSetupSecret non-TTY err = %v, want ErrSecretInputUnavailable", err)
	}
}

func TestTUIWave3_ApprovalCardRedactsVaultAndEnvSecrets(t *testing.T) {
	wsDir := t.TempDir()
	const envDevSecret = "doro-env-secret-card-445566"
	const vaultSecret = "doro-vault-secret-card-778899"
	t.Setenv("SYNTH_CARD_DEV_TOKEN", envDevSecret)

	app, stdout, stderr := newTestApp("", mapEnv(map[string]string{"NO_COLOR": "1"}))
	app.WorkDir = wsDir

	// Build secret strings via concatenation inside JS so EventToolCallStart does
	// not echo the literal secret before fs.write dispatches; the runtime target
	// passed to approval.Engine.Check contains the full secret literal and must
	// be redacted to "***" by WindowState.Vault().Scrubber().
	jsCode := `
		await user.ask("Enter vault secret", { secret: true });
		const s1 = "doro-env-secret" + "-card-445566";
		const s2 = "doro-vault-secret" + "-card-778899";
		let r1 = "", r2 = "";
		try { await require("node:fs/promises").writeFile("prefix-" + s1 + "-a.txt", "x"); } catch (e) { r1 = String(e.message || e); }
		try { await require("node:fs/promises").writeFile("prefix-" + s2 + "-b.txt", "x"); } catch (e) { r2 = String(e.message || e); }
		({ r1, r2 })
	`
	argsJSON, _ := json.Marshal(map[string]any{"code": jsCode})
	app.LLMClient = llm.NewMockClient(
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			tc := llm.ToolCall{ID: "card-redact-1", Name: "run_code", Arguments: argsJSON}
			_ = emit(llm.Event{Type: llm.EventToolCallReady, ToolCall: &tc})
			return llm.Response{Model: req.Model, ToolCalls: []llm.ToolCall{tc}, StopReason: llm.StopReasonToolUse}, nil
		},
		func(_ context.Context, req llm.Request, emit func(llm.Event) error) (llm.Response, error) {
			_ = emit(llm.Event{Type: llm.EventTextDelta, Text: "redaction verified"})
			return llm.Response{Model: req.Model, Content: "redaction verified", StopReason: llm.StopReasonEndTurn}, nil
		},
	)

	var terminal bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		"// test approval card redaction", keys.Enter,
		"n", keys.Enter, // deny write #1 (env dev secret in target)
		"n", keys.Enter, // deny write #2 (vault secret in target)
		"exit(0)", keys.Enter,
	}}
	ed := tui.NewReadlineEditor(tui.ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
	defer ed.Close()

	flags := DefaultCommonFlagsForMode(ModeAgent)
	flags.HostCaps = hostcap.FullLocal()
	flags.ApprovalMode = "mutating"
	flags.ApprovalModeSet = true
	eff, err := app.EffectiveConfig(t.Context(), ModeAgent, flags)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	code := app.runInteractiveWindow(ctx, interactiveWindowOptions{
		Mode:        ModeAgent,
		Common:      flags,
		Effective:   eff,
		HasModel:    true,
		ForcePrompt: true,
		Editor:      ed,
		SecretReader: func(_ context.Context, _ string) (string, error) {
			return vaultSecret, nil
		},
	})
	if code != ExitOK {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	outStr := stdout.String()
	// Both approval cards must have appeared with redacted targets ("***"), and
	// NEVER with either secret literal!
	if !strings.Contains(outStr, "[confirm action] fs.write -> prefix-***-a.txt") {
		t.Fatalf("expected env secret redacted to *** in approval card:\n%s", outStr)
	}
	if !strings.Contains(outStr, "[confirm action] fs.write -> prefix-***-b.txt") {
		t.Fatalf("expected vault secret redacted to *** in approval card:\n%s", outStr)
	}
	for label, corpus := range map[string]string{
		"stdout":   outStr,
		"stderr":   stderr.String(),
		"terminal": terminal.String(),
	} {
		if strings.Contains(corpus, envDevSecret) || strings.Contains(corpus, vaultSecret) {
			t.Fatalf("secret literal leaked into %s!", label)
		}
	}
}

func TestTUIWave3_PostResetWindowStateFileDiffsAndBGProcContinuity(t *testing.T) {
	wsDir := t.TempDir()
	app, stdout, stderr := newTestApp("", mapEnv(map[string]string{"NO_COLOR": "1"}))
	app.WorkDir = wsDir

	var bgCmdJS string
	if runtime.GOOS == "windows" {
		bgCmdJS = `const p = await exec.start("cmd", ["/c", "echo BG_GEN2_OK"]); await exec.waitExit(p.id, 3000); const l = await exec.logs(p.id); l.chunks.map(c => c.text).join("").trim()`
	} else {
		bgCmdJS = `const p = await exec.start("sh", ["-c", "echo BG_GEN2_OK"]); await exec.waitExit(p.id, 3000); const l = await exec.logs(p.id); l.chunks.map(c => c.text).join("").trim()`
	}

	var terminal bytes.Buffer
	pilot := &auto.Pilot{Text: []string{
		// Gen 1: write a file and schedule session.reset().
		`await require("node:fs/promises").writeFile("before_reset.txt", "gen1\n"); session.reset(); "GEN1_RESET"`, keys.Enter,
		// Gen 2: write a new file -> WindowEvent.FileDiffs + `.diff` + `.undo` must reflect gen-2 WindowState!
		`await require("node:fs/promises").writeFile("after_reset.txt", "gen2_line\n"); "GEN2_WRITE"`, keys.Enter,
		`.diff after_reset.txt`, keys.Enter,
		`.undo after_reset.txt`, keys.Enter,
		// Gen 2: exec.start must succeed on fresh gen-2 bgproc.Manager (never ErrManagerClosed!).
		bgCmdJS, keys.Enter,
		`exit(0)`, keys.Enter,
	}}
	ed := tui.NewReadlineEditor(tui.ReadlineConfig{Writer: &terminal, Tty: pilot, Color: false})
	defer ed.Close()

	flags := DefaultCommonFlagsForMode(ModeREPL)
	flags.HostCaps = hostcap.FullLocal()
	eff, err := app.EffectiveConfig(t.Context(), ModeREPL, flags)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	code := app.runInteractiveWindow(ctx, interactiveWindowOptions{
		Mode:      ModeREPL,
		Common:    flags,
		Effective: eff,
		Editor:    ed,
	})
	if code != ExitOK {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	// after_reset.txt was created in gen 2 and removed cleanly by `.undo after_reset.txt`!
	if _, err := os.Stat(filepath.Join(wsDir, "after_reset.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected .undo after_reset.txt on gen 2 to remove created file")
	}

	outStr := stdout.String()
	for _, want := range []string{
		"GEN1_RESET",
		"A before_reset.txt (+1/-0)",
		"GEN2_WRITE",
		"A after_reset.txt (+1/-0)",
		"+gen2_line",
		"removed_created_file",
		"BG_GEN2_OK",
	} {
		if !strings.Contains(outStr, want) {
			t.Errorf("post-reset stdout missing %q:\n%s", want, outStr)
		}
	}
}
