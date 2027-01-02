package hostcap

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func TestWave2B_ApprovalDispatchNonBypassable(t *testing.T) {
	wsDir := t.TempDir()
	outsideDir := t.TempDir()
	helperExe := parityHelperExe(t)

	if err := os.WriteFile(filepath.Join(wsDir, "in.txt"), []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "out.txt")
	if err := os.WriteFile(outsideFile, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}

	const devSecret = "ghp_wave2b_approval_secret_token_999"
	ws, err := NewWindowState(ApplyOptions{
		WorkDir: wsDir,
		InitialEnv: append(
			filteredHostEnv("GITHUB_TOKEN", "DORO_API_KEY", "OPENAI_API_KEY"),
			parityHelperEnv+"=1",
			"GITHUB_TOKEN="+devSecret,
		),
	})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}

	var (
		mu      sync.Mutex
		actions []approval.Action
		reqIDs  = make(map[string]struct{})
	)
	var writeAttempts atomic.Int64

	decider := approval.DeciderFunc(func(ctx context.Context, act approval.Action) (approval.Reply, error) {
		mu.Lock()
		actions = append(actions, act)
		if _, dup := reqIDs[act.RequestID]; dup {
			mu.Unlock()
			return approval.Reply{Decision: approval.DenyOnce, Reason: "duplicate request id"}, nil
		}
		reqIDs[act.RequestID] = struct{}{}
		mu.Unlock()

		// Ensure secret values NEVER appear in Action metadata sent to Decider.
		if strings.Contains(act.Detail, devSecret) || strings.Contains(act.Target, devSecret) {
			t.Errorf("secret value leaked into approval Action: %+v", act)
		}
		for _, n := range act.SecretEnvNames {
			if strings.Contains(n, devSecret) {
				t.Errorf("secret value leaked into SecretEnvNames: %+v", act.SecretEnvNames)
			}
		}

		// Allow first fs.write (w1.txt), deny second fs.write (w2.txt) and deny out-of-workspace read.
		switch {
		case act.Kind == approval.ActionFSWrite:
			if writeAttempts.Add(1) == 1 && strings.HasSuffix(act.Target, "w1.txt") {
				return approval.Reply{Decision: approval.AllowOnce}, nil
			}
			return approval.Reply{Decision: approval.DenyOnce, Reason: "second write denied"}, nil
		case act.Kind == approval.ActionFSRead && act.OutOfWorkspace:
			return approval.Reply{Decision: approval.DenyOnce, Reason: "outside read denied"}, nil
		case act.Kind == approval.ActionExecRun:
			return approval.Reply{Decision: approval.AllowOnce}, nil
		default:
			return approval.Reply{Decision: approval.DenyOnce, Reason: "unexpected"}, nil
		}
	})

	eng := &approval.Engine{
		Mode:    approval.ModeMutating,
		Decider: decider,
	}

	buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
		WorkDir:        wsDir,
		TrustMode:      true,
		CompatLegacyFS: true,
		WindowState:    ws,
		Approval:       eng,
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}

	turnCtx, col := receipts.Start(context.Background(), receipts.Options{})
	res, err := sess.Submit(turnCtx, mode.Request{
		Code: `
			// Save function references before invoking (must NOT bypass dispatch approval).
			const savedWrite = fs.write;
			const savedRead = fs.read;
			const savedRun = exec.run;

			// In-workspace read auto-allowed under ModeMutating (0 prompts).
			const inRead = await savedRead("in.txt");

			// Out-of-workspace read must prompt and be denied.
			let outReadErr = "";
			try {
				await savedRead(inputs.outsideFile);
			} catch (e) {
				outReadErr = String(e.message || e);
			}

			// Single-use settlement across sequential & Promise.all calls:
			// allowing w1.txt must NOT authorize w2.txt.
			const w1 = await savedWrite("w1.txt", "ok-1");
			let w2Err = "";
			const [w2Settled, runRes] = await Promise.allSettled([
				savedWrite("w2.txt", "should-not-exist"),
				savedRun(inputs.exe, ["env", "GH_TOKEN"], { secretEnv: { GH_TOKEN: "GITHUB_TOKEN" } }),
			]);
			if (w2Settled.status === "rejected") {
				w2Err = String(w2Settled.reason && w2Settled.reason.message || w2Settled.reason);
			}
			({
				inContent: inRead.content,
				outReadErr,
				w1Path: w1.path,
				w2Err,
				runStatus: runRes.status,
				runStdout: runRes.status === "fulfilled" ? runRes.value.stdout : "",
			})
		`,
		Inputs: map[string]any{
			"outsideFile": outsideFile,
			"exe":         helperExe,
		},
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("Submit failed: status=%s err=%v resErr=%+v", res.Status, err, res.Error)
	}
	m := res.Value.(map[string]any)
	if m["inContent"] != "inside" {
		t.Fatalf("inContent = %#v, want inside", m["inContent"])
	}
	if !strings.Contains(m["outReadErr"].(string), "denied") {
		t.Fatalf("expected out-of-workspace read denial, got %q", m["outReadErr"])
	}
	if !strings.Contains(m["w2Err"].(string), "denied") {
		t.Fatalf("expected w2.txt denial, got %q", m["w2Err"])
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "w2.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("denied fs.write created w2.txt on disk! err=%v", statErr)
	}
	if got, err := os.ReadFile(filepath.Join(wsDir, "w1.txt")); err != nil || string(got) != "ok-1" {
		t.Fatalf("allowed w1.txt = %q (%v), want ok-1", string(got), err)
	}
	if m["runStatus"] != "fulfilled" || strings.Contains(m["runStdout"].(string), devSecret) {
		t.Fatalf("exec.run failed or leaked secret: %#v", m)
	}

	mu.Lock()
	gotActions := slices.Clone(actions)
	mu.Unlock()

	var sawOutRead, sawExec bool
	for _, a := range gotActions {
		if a.Kind == approval.ActionFSRead && !a.OutOfWorkspace {
			t.Errorf("in-workspace fs.read should not prompt under ModeMutating: %+v", a)
		}
		if a.Kind == approval.ActionFSRead && a.OutOfWorkspace {
			sawOutRead = true
		}
		if a.Kind == approval.ActionExecRun {
			sawExec = true
			if a.BoundaryNote == "" {
				t.Errorf("exec.run approval missing BoundaryNote: %+v", a)
			}
			if !slices.Equal(a.SecretEnvNames, []string{"GH_TOKEN"}) {
				t.Errorf("exec.run SecretEnvNames = %v, want [GH_TOKEN]", a.SecretEnvNames)
			}
		}
	}
	if !sawOutRead || !sawExec {
		t.Fatalf("missing expected prompted actions: sawOutRead=%v sawExec=%v actions=%+v", sawOutRead, sawExec, gotActions)
	}

	summary := col.Finalize(false)
	if summary.Denied < 2 {
		t.Fatalf("expected >= 2 denied receipts (outRead + w2), got %+v", summary)
	}
	if slices.Contains(summary.MutatedPaths, "w2.txt") {
		t.Fatalf("denied w2.txt must not appear in MutatedPaths: %v", summary.MutatedPaths)
	}

	// Verify ErrNoChannel (nil Decider) fails closed with 0 side effects.
	noChanCtx := approval.WithEngine(context.Background(), &approval.Engine{Mode: approval.ModeMutating})
	resNoChan, err := sess.Submit(noChanCtx, mode.Request{
		Code: `
			let errMsg = "";
			try {
				await fs.write("w3.txt", "blocked");
			} catch (e) {
				errMsg = String(e.message || e);
			}
			errMsg
		`,
	})
	if err != nil || resNoChan.Status != mode.StatusCompleted {
		t.Fatalf("no-channel submit failed: %v %+v", err, resNoChan.Error)
	}
	if !strings.Contains(resNoChan.Value.(string), "no interactive confirmation channel") {
		t.Fatalf("expected ErrNoChannel message, got %q", resNoChan.Value)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "w3.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("ErrNoChannel write created w3.txt on disk!")
	}
}

func TestWave2B_SafeFileOpsDiffAndUndo(t *testing.T) {
	wsDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(wsDir); err == nil {
		wsDir = resolved
	}
	// Seed a UTF-8 BOM + CRLF text file and a binary file.
	bomCRLFPath := filepath.Join(wsDir, "win.txt")
	origBOMCRLF := append([]byte{0xEF, 0xBB, 0xBF}, []byte("line1\r\nline2\r\nline3\r\n")...)
	if err := os.WriteFile(bomCRLFPath, origBOMCRLF, 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(wsDir, "bin.dat")
	if err := os.WriteFile(binPath, []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}
	delPath := filepath.Join(wsDir, "gone.txt")
	if err := os.WriteFile(delPath, []byte("restore-me\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ws, err := NewWindowState(ApplyOptions{WorkDir: wsDir})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
		WorkDir:        wsDir,
		TrustMode:      true,
		CompatLegacyFS: true,
		WindowState:    ws,
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			// 1. fs.read returns optimistic version token.
			const r1 = await fs.read("win.txt");

			// 2. fs.edit dryRun computes unified diff without touching disk.
			const dry = await fs.edit("win.txt", "line2", "LINE_TWO", { dryRun: true, expectedVersion: r1.version });

			// 3. Multi-hunk atomic failure: hunk 2 missing must leave hunk 1 unwritten!
			let atomicErr = "";
			try {
				await fs.edit("win.txt", {
					edits: [
						{ target: "line1", replacement: "SHOULD_NOT_WRITE" },
						{ target: "does-not-exist", replacement: "nope" },
					],
					expectedVersion: r1.version,
				});
			} catch (e) {
				atomicErr = String(e.message || e);
			}

			// 4. Multi-hunk atomic success preserves BOM + CRLF.
			const ed = await fs.edit("win.txt", {
				edits: [
					{ target: "line1", replacement: "ALPHA" },
					{ target: "line3", replacement: "OMEGA" },
				],
				expectedVersion: r1.version,
			});

			// 5. Stale expectedVersion returns conflict error without modifying file.
			let conflictErr = "";
			try {
				await fs.write("win.txt", "overwrite", { expectedVersion: r1.version });
			} catch (e) {
				conflictErr = String(e.message || e);
			}

			// 6. Binary edit rejection.
			let binErr = "";
			try {
				await fs.edit("bin.dat", "PNG", "JPG");
			} catch (e) {
				binErr = String(e.message || e);
			}

			// 7. fs.write dryRun on new file must NOT create file.
			const newDry = await fs.write("dryonly.txt", "hello\n", { dryRun: true });

			// 8. fs.write with BOM+CRLF preservation even when input starts with BOM.
			const wBOM = await fs.write("win.txt", "\ufeffALPHA\nMIDDLE\nOMEGA\n", { expectedVersion: ed.version });

			// 9. fs.remove captures baseline for diff & undo.
			await fs.remove("gone.txt");

			const winDiff = await fs.diff("win.txt");
			const goneDiff = await fs.diff("gone.txt");
			const allDiffs = await fs.diff();

			({
				r1Ver: r1.version,
				dryRun: dry.dryRun,
				dryDiff: dry.diff,
				atomicErr,
				edReplacements: ed.replacements,
				conflictErr,
				binErr,
				newDryFlag: newDry.dryRun,
				wBOMVer: wBOM.version,
				winDiff,
				goneDiff,
				allCount: allDiffs.length,
			})
		`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("Submit failed: status=%s err=%v resErr=%+v", res.Status, err, res.Error)
	}
	m := res.Value.(map[string]any)
	if !strings.HasPrefix(m["r1Ver"].(string), "v1:") {
		t.Fatalf("r1.version = %q, want v1:...", m["r1Ver"])
	}
	if m["dryRun"] != true || !strings.Contains(m["dryDiff"].(string), "+LINE_TWO") {
		t.Fatalf("dryRun edit diff unexpected: %#v", m["dryDiff"])
	}
	if !strings.Contains(m["atomicErr"].(string), "hunk 1") {
		t.Fatalf("multi-hunk atomic error = %q, want hunk 1 failure", m["atomicErr"])
	}
	if m["edReplacements"] != int64(2) {
		t.Fatalf("edReplacements = %#v, want 2", m["edReplacements"])
	}
	if !strings.Contains(m["conflictErr"].(string), "changed on disk") && !strings.Contains(m["conflictErr"].(string), "conflict") {
		t.Fatalf("expected conflict error, got %q", m["conflictErr"])
	}
	if !strings.Contains(strings.ToLower(m["binErr"].(string)), "binary") {
		t.Fatalf("expected binary file error, got %q", m["binErr"])
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "dryonly.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("dryRun fs.write created dryonly.txt on disk!")
	}

	// Verify UTF-8 BOM (single, not doubled!) and CRLF preserved on win.txt.
	finalWin, err := os.ReadFile(bomCRLFPath)
	if err != nil {
		t.Fatalf("ReadFile win.txt: %v", err)
	}
	wantWin := append([]byte{0xEF, 0xBB, 0xBF}, []byte("ALPHA\r\nMIDDLE\r\nOMEGA\r\n")...)
	if string(finalWin) != string(wantWin) {
		t.Fatalf("win.txt bytes = %q, want %q", finalWin, wantWin)
	}

	winDiff := m["winDiff"].(map[string]any)
	if winDiff["can_undo"] != true || winDiff["external_drift"] != false {
		t.Fatalf("winDiff flags unexpected: %#v", winDiff)
	}
	if winDiff["pre_task_git"] == "" {
		t.Fatalf("winDiff pre_task_git empty: %#v", winDiff)
	}
	goneDiff := m["goneDiff"].(map[string]any)
	if goneDiff["change_type"] != "deleted" || goneDiff["can_undo"] != true {
		t.Fatalf("goneDiff unexpected: %#v", goneDiff)
	}
	if m["allCount"] != int64(2) {
		t.Fatalf("fs.diff() count = %v, want 2", m["allCount"])
	}

	// Undo deleted file via Tracker().Undo and verify restored content.
	if _, err := ws.Tracker().Undo(context.Background(), delPath); err != nil {
		t.Fatalf("Undo gone.txt: %v", err)
	}
	restored, err := os.ReadFile(delPath)
	if err != nil || string(restored) != "restore-me\n" {
		t.Fatalf("restored gone.txt = %q (%v), want restore-me\\n", string(restored), err)
	}

	// Simulate external drift on win.txt -> fs.diff marks external_drift=true, Undo returns ErrUndoConflict.
	if err := os.WriteFile(bomCRLFPath, []byte("external edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	driftRes, err := sess.Submit(context.Background(), mode.Request{Code: `await fs.diff("win.txt")`})
	if err != nil || driftRes.Status != mode.StatusCompleted {
		t.Fatalf("drift diff failed: %v %+v", err, driftRes.Error)
	}
	driftMap := driftRes.Value.(map[string]any)
	if driftMap["external_drift"] != true || driftMap["can_undo"] != false {
		t.Fatalf("expected external_drift=true, can_undo=false, got %#v", driftMap)
	}
	if _, undoErr := ws.Tracker().Undo(context.Background(), bomCRLFPath); !errors.Is(undoErr, filediff.ErrUndoConflict) {
		t.Fatalf("expected ErrUndoConflict after external edit, got %v", undoErr)
	}
}

func TestWave2B_SecretVaultAndModelKeyBoundary(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)

	const (
		envModelKey    = "sk-env-model-key-wave2b-0123456789"
		cfgModelKey    = "cfg-model-key-wave2b-9876543210"
		devGitHubToken = "ghp_wave2b_dev_github_token_123456"
		devCustomCred  = "custom-db-password-wave2b-654321"
		devValueToken  = "sk-dev-value-prefix-token-01234567"
		handleSecret   = "deploy-secret-handle-value-777888"
	)

	ws, err := NewWindowState(ApplyOptions{
		WorkDir:            wsDir,
		SecretValues:       []string{cfgModelKey},
		ExtraSecretEnvVars: []string{"CUSTOM_CRED"},
		InitialEnv: append(
			filteredHostEnv("OPENAI_API_KEY", "DORO_API_KEY", "GITHUB_TOKEN", "CUSTOM_CRED", "TOKEN_BY_VAL", "SAFE_VAR"),
			parityHelperEnv+"=1",
			"OPENAI_API_KEY="+envModelKey,
			"GITHUB_TOKEN="+devGitHubToken,
			"CUSTOM_CRED="+devCustomCred,
			"TOKEN_BY_VAL="+devValueToken,
			"SAFE_VAR=visible-val",
		),
	})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	handle := ws.Vault().Put("deploy_token", handleSecret)

	// HiddenEnvNames must list dev secrets ONLY (never OPENAI_API_KEY).
	hidden := ws.HiddenEnvNames()
	for _, want := range []string{"CUSTOM_CRED", "GITHUB_TOKEN", "TOKEN_BY_VAL"} {
		if !slices.Contains(hidden, want) {
			t.Fatalf("HiddenEnvNames() = %v, missing %q", hidden, want)
		}
	}
	if slices.Contains(hidden, "OPENAI_API_KEY") {
		t.Fatalf("HiddenEnvNames() must never include model key OPENAI_API_KEY: %v", hidden)
	}

	buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{cfgModelKey},
		WindowState:  ws,
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const hiddenCheck = {
				openai: process.env.OPENAI_API_KEY === undefined && !("OPENAI_API_KEY" in process.env),
				github: process.env.GITHUB_TOKEN === undefined && !("GITHUB_TOKEN" in process.env),
				custom: process.env.CUSTOM_CRED === undefined && !("CUSTOM_CRED" in process.env),
				byVal: process.env.TOKEN_BY_VAL === undefined && !("TOKEN_BY_VAL" in process.env),
				keys: Object.keys(process.env),
				safe: process.env.SAFE_VAR,
			};

			// Pass dev secrets via exec.run secretEnv (both name and SecretHandle).
			// Echoed output must be redacted by scrubber, while child actually received non-empty values.
			const runEcho = await exec.run(inputs.exe, ["env-multi", "GH_TOKEN", "DB_PASS", "DEPLOY"], {
				secretEnv: {
					GH_TOKEN: "GITHUB_TOKEN",
					DB_PASS: "CUSTOM_CRED",
					DEPLOY: inputs.handle,
				},
			});

			// Pass dev secret via $.secretEnv() chaining; ensure single-command isolation.
			const dollarOut = await $` + "`${inputs.exe} env GH_PASS`" + `.secretEnv({ GH_PASS: "GITHUB_TOKEN" }).text();
			const siblingOut = await $` + "`${inputs.exe} env GH_PASS`" + `.text();

			// Forbidden model keys MUST fail with ErrModelKeyForbidden.
			let modelKeyNameErr = "";
			try {
				await exec.run(inputs.exe, ["env", "ALIAS"], { secretEnv: { ALIAS: "OPENAI_API_KEY" } });
			} catch (e) {
				modelKeyNameErr = String(e.message || e);
			}
			let modelKeyTargetErr = "";
			try {
				await exec.run(inputs.exe, ["env", "OPENAI_API_KEY"], { secretEnv: { OPENAI_API_KEY: "GITHUB_TOKEN" } });
			} catch (e) {
				modelKeyTargetErr = String(e.message || e);
			}

			({
				hiddenCheck,
				runStdout: runEcho.stdout,
				dollarOut,
				siblingOut,
				afterGH: process.env.GH_TOKEN === undefined,
				modelKeyNameErr,
				modelKeyTargetErr,
			})
		`,
		Inputs: map[string]any{
			"exe":    helperExe,
			"handle": handle.ToMap(),
		},
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("Submit failed: status=%s err=%v resErr=%+v", res.Status, err, res.Error)
	}
	m := res.Value.(map[string]any)
	hc := m["hiddenCheck"].(map[string]any)
	if hc["openai"] != true || hc["github"] != true || hc["custom"] != true || hc["byVal"] != true || hc["safe"] != "visible-val" {
		t.Fatalf("process.env hiding broken: %#v", hc)
	}
	for _, k := range hc["keys"].([]any) {
		ks := k.(string)
		if ks == "OPENAI_API_KEY" || ks == "GITHUB_TOKEN" || ks == "CUSTOM_CRED" || ks == "TOKEN_BY_VAL" {
			t.Fatalf("secret key %q leaked into Object.keys(process.env)", ks)
		}
	}
	runStdout := m["runStdout"].(string)
	for _, leak := range []string{devGitHubToken, devCustomCred, handleSecret} {
		if strings.Contains(runStdout, leak) {
			t.Fatalf("exec.run stdout leaked secret %q: %q", leak, runStdout)
		}
	}
	// All three keys must have been set (redacted to "***", not null).
	if strings.Contains(runStdout, "null") || !strings.Contains(runStdout, "***") {
		t.Fatalf("expected child to receive redacted non-null secrets, got %q", runStdout)
	}
	if m["dollarOut"] != "***" {
		t.Fatalf("dollarOut = %q, want *** (received and redacted)", m["dollarOut"])
	}
	if m["siblingOut"] != "<UNSET>" || m["afterGH"] != true {
		t.Fatalf("secretEnv leaked beyond single command: siblingOut=%q afterGH=%v", m["siblingOut"], m["afterGH"])
	}
	if !strings.Contains(m["modelKeyNameErr"].(string), secrets.ErrModelKeyForbidden.Error()) {
		t.Fatalf("modelKeyNameErr = %q, want ErrModelKeyForbidden", m["modelKeyNameErr"])
	}
	if !strings.Contains(m["modelKeyTargetErr"].(string), secrets.ErrModelKeyForbidden.Error()) {
		t.Fatalf("modelKeyTargetErr = %q, want ErrModelKeyForbidden", m["modelKeyTargetErr"])
	}

	// Verify shared Build model key cannot be smuggled via an external WindowState's Vault.
	extWS, err := NewWindowState(ApplyOptions{
		WorkDir:    wsDir,
		InitialEnv: append(filteredHostEnv("DORO_API_KEY"), parityHelperEnv+"=1"),
	})
	if err != nil {
		t.Fatalf("NewWindowState ext: %v", err)
	}
	smuggledHandle := extWS.Vault().Put("smuggled", cfgModelKey)
	extSess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{
		WithHostContext: func(ctx context.Context) context.Context {
			return WithWindowState(ctx, extWS)
		},
	}))
	if err != nil {
		t.Fatalf("mode.New ext: %v", err)
	}
	defer extSess.Close()
	if err := BootstrapSession(context.Background(), extSess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession ext: %v", err)
	}
	extRes, err := extSess.Submit(context.Background(), mode.Request{
		Code: `
			let errMsg = "";
			try {
				await exec.run(inputs.exe, ["env", "SMUGGLED"], { secretEnv: { SMUGGLED: inputs.h } });
			} catch (e) {
				errMsg = String(e.message || e);
			}
			errMsg
		`,
		Inputs: map[string]any{"exe": helperExe, "h": smuggledHandle.ToMap()},
	})
	if err != nil || extRes.Status != mode.StatusCompleted {
		t.Fatalf("ext submit failed: %v %+v", err, extRes.Error)
	}
	if !strings.Contains(extRes.Value.(string), secrets.ErrModelKeyForbidden.Error()) {
		t.Fatalf("shared model key smuggling not blocked: %q", extRes.Value)
	}
}

func TestWave2B_BackgroundProcessLifecycleAndCleanup(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)
	const bgSecret = "ghp_bgproc_secret_token_wave2b_111"

	ws, err := NewWindowState(ApplyOptions{
		WorkDir: wsDir,
		InitialEnv: append(
			filteredHostEnv("GITHUB_TOKEN"),
			parityHelperEnv+"=1",
			"GITHUB_TOKEN="+bgSecret,
		),
	})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	defer func() { _ = ws.CloseResources() }()

	buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
		WorkDir:        wsDir,
		TrustMode:      true,
		CompatLegacyFS: true,
		WindowState:    ws,
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			// 1. Start long-running server-like process, waitReady, incremental logs, waitReady timeout, restart, stop.
			const p1 = await exec.start(inputs.exe, ["ready-server", "ready-413"]);
			const ready = await exec.waitReady(p1.id, { pattern: "ready:ready-413", timeoutMs: 5000 });
			const logs1 = await exec.logs(p1.id);
			const logs2 = await exec.logs(p1.id, { after: logs1.nextCursor });

			// waitReady timeout MUST NOT stop the background process.
			const timedOut = await exec.waitReady(p1.id, { pattern: "never-matches", timeoutMs: 60 });
			const afterTimeout = await exec.status(p1.id);

			const restarted = await exec.restart(p1.id, { graceMs: 1000 });
			const ready2 = await exec.waitReady(restarted.id, { pattern: "ready:ready-413", timeoutMs: 5000 });
			const stopped = await exec.stop(restarted.id, { graceMs: 1000 });

			// 2. Start short-lived process with secretEnv -> waitExit + redacted logs.
			const p2 = await exec.start(inputs.exe, ["env", "BG_TOK"], { secretEnv: { BG_TOK: "GITHUB_TOKEN" } });
			const exited = await exec.waitExit(p2.id, { timeoutMs: 5000 });
			const p2Logs = await exec.logs(p2.id);

			// 3. Start one more long-running process left running for BuildResult.Close() cleanup verification.
			const p3 = await exec.start(inputs.exe, ["sleep-forever"]);
			const list = await exec.list();

			({
				p1ID: p1.id,
				p1PID: p1.pid,
				ready: ready.ready,
				matched: ready.matched || "",
				logs1Count: logs1.chunks.length,
				logs2Count: logs2.chunks.length,
				timedOutFlag: timedOut.timedOut,
				timedOutStatus: timedOut.status,
				afterTimeoutStatus: afterTimeout.status,
				restartedPID: restarted.pid,
				ready2: ready2.ready,
				stoppedStatus: stopped.status,
				exitedStatus: exited.status,
				exitedCode: exited.exitCode,
				p2Text: p2Logs.chunks.map(c => c.text).join(""),
				p3ID: p3.id,
				listLen: list.length,
			})
		`,
		Inputs: map[string]any{"exe": helperExe},
	})
	if err != nil || res.Status != mode.StatusCompleted {
		_ = buildRes.Close()
		t.Fatalf("Submit failed: status=%s err=%v resErr=%+v", res.Status, err, res.Error)
	}
	m := res.Value.(map[string]any)
	if m["ready"] != true || !strings.Contains(m["matched"].(string), "ready:ready-413") {
		t.Fatalf("waitReady unexpected: %#v", m)
	}
	if m["logs1Count"].(int64) < 1 || m["logs2Count"].(int64) != 0 {
		t.Fatalf("incremental cursor logs unexpected: logs1=%v logs2=%v", m["logs1Count"], m["logs2Count"])
	}
	if m["timedOutFlag"] != true || m["timedOutStatus"] != "running" || m["afterTimeoutStatus"] != "running" {
		t.Fatalf("waitReady timeout stopped process unexpectedly: %#v", m)
	}
	if m["ready2"] != true || m["restartedPID"] == m["p1PID"] {
		t.Fatalf("restart unexpected: p1PID=%v restartedPID=%v ready2=%v", m["p1PID"], m["restartedPID"], m["ready2"])
	}
	if m["stoppedStatus"] != "stopped" {
		t.Fatalf("stoppedStatus = %v, want stopped", m["stoppedStatus"])
	}
	if m["exitedStatus"] != "exited" || m["exitedCode"] != int64(0) {
		t.Fatalf("waitExit unexpected: status=%v code=%v", m["exitedStatus"], m["exitedCode"])
	}
	if p2Text := m["p2Text"].(string); p2Text != "***" || strings.Contains(p2Text, bgSecret) {
		t.Fatalf("bgproc secretEnv log = %q, want ***", p2Text)
	}
	if m["listLen"].(int64) < 3 {
		t.Fatalf("exec.list() len = %v, want >= 3", m["listLen"])
	}

	// Caller-owned WindowState stays open across buildRes.Close() until CloseResources().
	if err := buildRes.Close(); err != nil {
		t.Fatalf("buildRes.Close: %v", err)
	}
	if err := ws.CloseResources(); err != nil {
		t.Fatalf("ws.CloseResources: %v", err)
	}
	// After CloseResources, manager refuses new starts with ErrManagerClosed and Vault is zeroed.
	if _, err := ws.BGProc().Start(context.Background(), bgproc.StartSpec{Command: helperExe}); !errors.Is(err, bgproc.ErrManagerClosed) {
		t.Fatalf("expected ErrManagerClosed after Close, got %v", err)
	}
	if ws.Vault().Len() != 0 {
		t.Fatalf("Vault not zeroed after CloseResources: len=%d", ws.Vault().Len())
	}
	p3ID := m["p3ID"].(string)
	if _, err := ws.BGProc().Status(p3ID); !errors.Is(err, bgproc.ErrManagerClosed) {
		t.Fatalf("expected ErrManagerClosed for closed manager Status(%s), got %v", p3ID, err)
	}

	// Verify Build-owned WindowState + BindWindow spawned state reaps bgproc automatically on buildRes.Close().
	ownedBuild, err := Build(context.Background(), FullLocal(), ApplyOptions{
		WorkDir:    wsDir,
		TrustMode:  true,
		InitialEnv: append(filteredHostEnv(), parityHelperEnv+"=1"),
	}, nil)
	if err != nil {
		t.Fatalf("Build owned: %v", err)
	}
	ownedSess, err := mode.New(ownedBuild.ApplyModeOptions(mode.Options{
		WithHostContext: BindWindow(wsDir, nil, nil, nil),
	}))
	if err != nil {
		_ = ownedBuild.Close()
		t.Fatalf("mode.New owned: %v", err)
	}
	defer ownedSess.Close()
	if err := BootstrapSession(context.Background(), ownedSess, ownedBuild.BootstrapScripts); err != nil {
		_ = ownedBuild.Close()
		t.Fatalf("BootstrapSession owned: %v", err)
	}
	pidFile := filepath.Join(wsDir, "grandchild.pid")
	ownedRes, err := ownedSess.Submit(context.Background(), mode.Request{
		Code: `
			const p = await exec.start(inputs.exe, ["spawn-grandchild", inputs.pidFile]);
			p.id
		`,
		Inputs: map[string]any{"exe": helperExe, "pidFile": pidFile},
	})
	if err != nil || ownedRes.Status != mode.StatusCompleted {
		_ = ownedBuild.Close()
		t.Fatalf("owned start failed: %v %+v", err, ownedRes.Error)
	}
	waitPIDDeadline := time.Now().Add(3 * time.Second)
	for {
		if b, rErr := os.ReadFile(pidFile); rErr == nil && len(strings.TrimSpace(string(b))) > 0 {
			break
		}
		if time.Now().After(waitPIDDeadline) {
			_ = ownedBuild.Close()
			t.Fatalf("grandchild pid file never appeared")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := ownedBuild.Close(); err != nil {
		t.Fatalf("ownedBuild.Close: %v", err)
	}
}

func TestWave2B_ReceiptsCorrelation(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)
	if err := os.WriteFile(filepath.Join(wsDir, "seed.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "existing.txt"), []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
		WorkDir:        wsDir,
		TrustMode:      true,
		CompatLegacyFS: true,
		InitialEnv:     append(os.Environ(), parityHelperEnv+"=1"),
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}

	turnCtx, col := receipts.Start(context.Background(), receipts.Options{})
	res, err := sess.Submit(turnCtx, mode.Request{
		Code: `
			await fs.read("seed.txt");
			await fs.write("created.txt", "a\nb\n");
			await fs.edit("existing.txt", "old", "new");
			await fs.remove("seed.txt");
			await exec.run(inputs.exe, ["echo-args", "ok"]);
			const p = await exec.start(inputs.exe, ["sleep-forever"]);
			await exec.stop(p.id, { graceMs: 1000 });
			"ok"
		`,
		Inputs: map[string]any{"exe": helperExe},
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("Submit failed: status=%s err=%v resErr=%+v", res.Status, err, res.Error)
	}

	summary := col.Finalize(false)
	wantKinds := map[receipts.Kind]bool{
		receipts.KindFSRead:    false,
		receipts.KindFSWrite:   false,
		receipts.KindFSEdit:    false,
		receipts.KindFSRemove:  false,
		receipts.KindExecRun:   false,
		receipts.KindExecStart: false,
		receipts.KindExecStop:  false,
	}
	for _, item := range summary.Items {
		if _, tracked := wantKinds[item.Kind]; tracked && item.Status == receipts.StatusCompleted {
			wantKinds[item.Kind] = true
		}
		if item.Kind == receipts.KindFSWrite && (item.Diff == nil || item.Diff.ChangeType != "created" || item.Diff.Additions != 2) {
			t.Errorf("fs.write receipt missing expected DiffStat: %+v", item)
		}
		if item.Kind == receipts.KindFSEdit && (item.Diff == nil || item.Diff.ChangeType != "modified") {
			t.Errorf("fs.edit receipt missing expected DiffStat: %+v", item)
		}
		if item.Kind == receipts.KindExecRun && (item.Command == nil || item.Command.ExitCode == nil || *item.Command.ExitCode != 0) {
			t.Errorf("exec.run receipt missing expected CommandMeta: %+v", item)
		}
		if item.Kind == receipts.KindExecStart && (item.Command == nil || item.Command.ProcessID == "") {
			t.Errorf("exec.start receipt missing ProcessID: %+v", item)
		}
	}
	for k, seen := range wantKinds {
		if !seen {
			t.Errorf("missing completed receipt for kind %q; summary=%+v", k, summary)
		}
	}
	if !slices.Contains(summary.MutatedPaths, "created.txt") || !slices.Contains(summary.MutatedPaths, "existing.txt") || !slices.Contains(summary.MutatedPaths, "seed.txt") {
		t.Errorf("MutatedPaths = %v, want created.txt, existing.txt, and seed.txt", summary.MutatedPaths)
	}
}

func TestWave2B_AuditRegressions(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)

	const (
		sharedModelKey = "cfg-shared-model-key-audit-0001"
		winAPrivate    = "priv-window-a-only-secret-0002"
		devToken       = "ghp_audit_dev_secret_token_0003"
	)

	// P0-1a: Concurrent BindWindow sessions on a shared Build get isolated Vaults & Scrubbers.
	t.Run("P0_1_BindWindowVaultIsolation", func(t *testing.T) {
		buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir:      wsDir,
			TrustMode:    true,
			SecretValues: []string{sharedModelKey},
			InitialEnv: append(
				filteredHostEnv("GITHUB_TOKEN", "DORO_API_KEY", "OPENAI_API_KEY"),
				parityHelperEnv+"=1",
				"GITHUB_TOKEN="+devToken,
			),
		}, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer buildRes.Close()

		var stateA, stateB *WindowState
		bindA := BindWindow(wsDir, nil, nil, nil)
		bindB := BindWindow(wsDir, nil, nil, nil)
		sessA, err := mode.New(buildRes.ApplyModeOptions(mode.Options{
			WithHostContext: func(ctx context.Context) context.Context {
				c := bindA(ctx)
				if st := WindowStateFromContext(c); st != nil {
					stateA = st
				}
				return c
			},
		}))
		if err != nil {
			t.Fatalf("mode.New A: %v", err)
		}
		defer sessA.Close()
		_ = BootstrapSession(context.Background(), sessA, buildRes.BootstrapScripts)

		sessB, err := mode.New(buildRes.ApplyModeOptions(mode.Options{
			WithHostContext: func(ctx context.Context) context.Context {
				c := bindB(ctx)
				if st := WindowStateFromContext(c); st != nil {
					stateB = st
				}
				return c
			},
		}))
		if err != nil {
			t.Fatalf("mode.New B: %v", err)
		}
		defer sessB.Close()
		_ = BootstrapSession(context.Background(), sessB, buildRes.BootstrapScripts)

		// Prime both windows so fromTemplate resolves each window's isolated WindowState.
		_, _ = sessA.Submit(context.Background(), mode.Request{Code: `pwd()`})
		_, _ = sessB.Submit(context.Background(), mode.Request{Code: `pwd()`})
		_, _ = sessA.Submit(context.Background(), mode.Request{Code: `pwd()`})
		_, _ = sessB.Submit(context.Background(), mode.Request{Code: `pwd()`})
		if stateA == nil || stateB == nil {
			t.Fatalf("expected resolved window states: stateA=%v stateB=%v", stateA, stateB)
		}
		if stateA.Vault() == stateB.Vault() {
			t.Fatalf("Window A and Window B must NOT share the same Vault pointer")
		}

		// Store runtime secret in Window A's Vault.
		handleA := stateA.Vault().Put("winA_only", winAPrivate)

		// Window B MUST NOT be able to resolve Window A's handle ID, AND Window A's secret
		// must NOT pollute Window B's scrubber.
		resB, err := sessB.Submit(context.Background(), mode.Request{
			Code: `
				let stealErr = "";
				try {
					await exec.run(inputs.exe, ["env", "STOLEN"], { secretEnv: { STOLEN: inputs.h } });
				} catch (e) {
					stealErr = String(e.message || e);
				}
				// Window B still has its own template-seeded GITHUB_TOKEN.
				const ownTok = await exec.run(inputs.exe, ["env", "OWN"], { secretEnv: { OWN: "GITHUB_TOKEN" } });
				const echoWinA = await exec.run(inputs.exe, ["echo-args", inputs.priv]);
				({ stealErr, ownOut: ownTok.stdout, echoWinA: echoWinA.stdout })
			`,
			Inputs: map[string]any{"exe": helperExe, "h": handleA.ToMap(), "priv": winAPrivate},
		})
		if err != nil || resB.Status != mode.StatusCompleted {
			t.Fatalf("Window B submit failed: %v %+v", err, resB.Error)
		}
		mB := resB.Value.(map[string]any)
		if !strings.Contains(mB["stealErr"].(string), "could not be resolved") {
			t.Fatalf("Window B should fail to resolve Window A's vault handle, got %q", mB["stealErr"])
		}
		if mB["ownOut"] != "***" {
			t.Fatalf("Window B lost template-seeded GITHUB_TOKEN: %q", mB["ownOut"])
		}
		if !strings.Contains(mB["echoWinA"].(string), winAPrivate) {
			t.Fatalf("Window A's private secret leaked into Window B scrubber: %q", mB["echoWinA"])
		}
	})

	// P0-1b & P0-1c: Caller WindowState scrubber must not alias w.secrets; composite model-key values blocked.
	t.Run("P0_1_CallerScrubberAndCompositeModelKey", func(t *testing.T) {
		stA, err := NewWindowState(ApplyOptions{
			WorkDir:      wsDir,
			SecretValues: []string{winAPrivate},
			InitialEnv:   append(filteredHostEnv("DORO_API_KEY"), parityHelperEnv+"=1"),
		})
		if err != nil {
			t.Fatalf("NewWindowState A: %v", err)
		}
		defer func() { _ = stA.CloseResources() }()

		buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir:      wsDir,
			TrustMode:    true,
			SecretValues: []string{sharedModelKey},
			WindowState:  stA,
		}, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer buildRes.Close()

		stB, err := NewWindowState(ApplyOptions{
			WorkDir:    wsDir,
			InitialEnv: append(filteredHostEnv("DORO_API_KEY"), parityHelperEnv+"=1"),
		})
		if err != nil {
			t.Fatalf("NewWindowState B: %v", err)
		}
		defer func() { _ = stB.CloseResources() }()
		compositeHandle := stB.Vault().Put("auth_hdr", "Bearer "+sharedModelKey)

		sessB, err := mode.New(buildRes.ApplyModeOptions(mode.Options{
			WithHostContext: func(ctx context.Context) context.Context {
				return WithWindowState(ctx, stB)
			},
		}))
		if err != nil {
			t.Fatalf("mode.New B: %v", err)
		}
		defer sessB.Close()
		_ = BootstrapSession(context.Background(), sessB, buildRes.BootstrapScripts)

		resB, err := sessB.Submit(context.Background(), mode.Request{
			Code: `
				const echoRes = await exec.run(inputs.exe, ["echo-args", inputs.priv, inputs.model]);
				let smuggleErr = "";
				try {
					await exec.run(inputs.exe, ["env", "AUTH"], { secretEnv: { AUTH: inputs.h } });
				} catch (e) {
					smuggleErr = String(e.message || e);
				}
				// External WindowState bgproc ring buffer must redact shared model key
				// BEFORE WaitReady pattern matching so probes cannot match raw model key.
				const bg = await exec.start(inputs.exe, ["ready-server", inputs.model]);
				const probeRaw = await exec.waitReady(bg.id, { pattern: inputs.model, timeoutMs: 120 });
				const probeRedacted = await exec.waitReady(bg.id, { pattern: "ready:***", timeoutMs: 2000 });
				await exec.stop(bg.id, { graceMs: 1000 });
				({ out: echoRes.stdout, smuggleErr, rawMatched: probeRaw.ready, redactedMatched: probeRedacted.ready })
			`,
			Inputs: map[string]any{"exe": helperExe, "priv": winAPrivate, "model": sharedModelKey, "h": compositeHandle.ToMap()},
		})
		if err != nil || resB.Status != mode.StatusCompleted {
			t.Fatalf("Window B submit failed: %v %+v", err, resB.Error)
		}
		mB := resB.Value.(map[string]any)
		out := mB["out"].(string)
		if !strings.Contains(out, winAPrivate) {
			t.Fatalf("caller WindowState A aliased w.secrets into Window B: %q", out)
		}
		if strings.Contains(out, sharedModelKey) {
			t.Fatalf("shared model key leaked in Window B: %q", out)
		}
		if !strings.Contains(mB["smuggleErr"].(string), secrets.ErrModelKeyForbidden.Error()) {
			t.Fatalf("composite model key smuggling not blocked: %q", mB["smuggleErr"])
		}
		if mB["rawMatched"] != false || mB["redactedMatched"] != true {
			t.Fatalf("external WindowState bgproc WaitReady matched unredacted model key: raw=%v redacted=%v", mB["rawMatched"], mB["redactedMatched"])
		}
	})

	// P1-1: Timed-out / canceled exec.run after cmd.Start() leaves receipt in StatusUnknown + HasUnknownWrite=true.
	t.Run("P1_1_ExecRunTimeoutAndCancelUnknownWrite", func(t *testing.T) {
		buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir:    wsDir,
			TrustMode:  true,
			InitialEnv: append(filteredHostEnv(), parityHelperEnv+"=1"),
		}, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer buildRes.Close()

		sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()
		_ = BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts)

		// Case 1: explicit timeoutMs expires after process started.
		tCtx1, col1 := receipts.Start(context.Background(), receipts.Options{})
		res1, err := sess.Submit(tCtx1, mode.Request{
			Code:   `await exec.run(inputs.exe, ["sleep-forever"], { timeoutMs: 80 })`,
			Inputs: map[string]any{"exe": helperExe},
		})
		if err != nil || res1.Status != mode.StatusCompleted {
			t.Fatalf("timeout submit failed: %v %+v", err, res1.Error)
		}
		s1 := col1.Finalize(true)
		if s1.Unknown != 1 || !s1.HasUnknownWrite {
			t.Fatalf("timed-out exec.run must record StatusUnknown + HasUnknownWrite=true, got %+v", s1)
		}

		// Case 2: turn context canceled mid-command.
		cancelCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		tCtx2, col2 := receipts.Start(cancelCtx, receipts.Options{})
		_, _ = sess.Submit(tCtx2, mode.Request{
			Code:   `await exec.run(inputs.exe, ["sleep-forever"])`,
			Inputs: map[string]any{"exe": helperExe},
		})
		s2 := col2.Finalize(true)
		if s2.Unknown != 1 || !s2.HasUnknownWrite {
			t.Fatalf("canceled exec.run must record StatusUnknown + HasUnknownWrite=true, got %+v", s2)
		}
	})

	// P1-3, P1-4, P2-1: Confined cwd redaction, exec.restart SecretEnvNames, secretEnv key omission, fs.diff ModeAll receipt.
	t.Run("P1_3_P1_4_P2_1_ConfinedCWDAndRestartSecretsAndFSDiffReceipt", func(t *testing.T) {
		var (
			mu      sync.Mutex
			actions []approval.Action
		)
		eng := &approval.Engine{
			Mode: approval.ModeAll,
			Decider: approval.DeciderFunc(func(ctx context.Context, act approval.Action) (approval.Reply, error) {
				mu.Lock()
				actions = append(actions, act)
				mu.Unlock()
				if act.Target == "fs.diff" {
					return approval.Reply{Decision: approval.DenyOnce, Reason: "diff denied"}, nil
				}
				return approval.Reply{Decision: approval.AllowOnce}, nil
			}),
		}

		buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir:        wsDir,
			ConfineWorkDir: true,
			TrustMode:      true,
			CompatLegacyFS: true,
			Approval:       eng,
			InitialEnv: append(
				filteredHostEnv("GITHUB_TOKEN"),
				parityHelperEnv+"=1",
				"GITHUB_TOKEN="+devToken,
			),
		}, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer buildRes.Close()

		sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()
		_ = BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts)

		tCtx, col := receipts.Start(context.Background(), receipts.Options{})
		res, err := sess.Submit(tCtx, mode.Request{
			Code: `
				const p = await exec.start(inputs.exe, ["ready-server", "audit"], { secretEnv: { DB_TOK: "GITHUB_TOKEN" } });
				const r = await exec.restart(p.id, { graceMs: 1000 });
				await exec.stop(r.id, { graceMs: 1000 });

				let missingKeyErr = "";
				try {
					await exec.run(inputs.exe, ["echo-args", "x"], { secretEnv: { SENSITIVE_SECRET_KEY_NAME: "NO_SUCH_SECRET" } });
				} catch (e) {
					missingKeyErr = String(e.message || e);
				}

				let diffDeniedErr = "";
				try {
					await fs.diff();
				} catch (e) {
					diffDeniedErr = String(e.message || e);
				}

				({ startCWD: p.cwd, restartCWD: r.cwd, missingKeyErr, diffDeniedErr })
			`,
			Inputs: map[string]any{"exe": helperExe},
		})
		if err != nil || res.Status != mode.StatusCompleted {
			t.Fatalf("Submit failed: %v %+v", err, res.Error)
		}
		m := res.Value.(map[string]any)
		normWS := filepath.ToSlash(wsDir)
		for _, k := range []string{"startCWD", "restartCWD"} {
			v := m[k].(string)
			if strings.Contains(v, normWS) || strings.Contains(v, wsDir) {
				t.Fatalf("confined %s leaked host workspace root %q: %q", k, wsDir, v)
			}
		}
		if strings.Contains(m["missingKeyErr"].(string), "SENSITIVE_SECRET_KEY_NAME") {
			t.Fatalf("secretEnv error echoed raw variable name: %q", m["missingKeyErr"])
		}
		if !strings.Contains(m["diffDeniedErr"].(string), "denied") {
			t.Fatalf("expected fs.diff denial, got %q", m["diffDeniedErr"])
		}

		mu.Lock()
		gotActions := slices.Clone(actions)
		mu.Unlock()
		var sawRestart bool
		for _, a := range gotActions {
			if strings.Contains(a.Detail, normWS) || strings.Contains(a.Detail, wsDir) {
				t.Errorf("confined approval Detail leaked host root: %+v", a)
			}
			if a.Kind == approval.ActionExecRestart {
				sawRestart = true
				if !slices.Equal(a.SecretEnvNames, []string{"DB_TOK"}) {
					t.Errorf("ActionExecRestart SecretEnvNames = %v, want [DB_TOK]", a.SecretEnvNames)
				}
			}
		}
		if !sawRestart {
			t.Fatalf("expected ActionExecRestart in approval actions: %+v", gotActions)
		}

		summary := col.Finalize(false)
		var sawDiffDenied bool
		for _, item := range summary.Items {
			if item.Target == "fs.diff" && item.Status == receipts.StatusDenied {
				sawDiffDenied = true
			}
		}
		if !sawDiffDenied {
			t.Fatalf("expected StatusDenied receipt for fs.diff under ModeAll: %+v", summary)
		}
	})
}
