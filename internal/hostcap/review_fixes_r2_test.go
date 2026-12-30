package hostcap

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

func createDirLinkForTest(t *testing.T, target, linkPath string) {
	t.Helper()
	if err := os.Symlink(target, linkPath); err == nil {
		return
	}
	if runtime.GOOS == "windows" {
		cmd := exec.Command("cmd", "/c", "mklink", "/J", linkPath, target)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mklink /J %s -> %s failed: %v (%s)", linkPath, target, err, string(out))
		}
		return
	}
	t.Fatalf("os.Symlink(%s -> %s) failed", linkPath, target)
}

func replaceDirLinkForTest(t *testing.T, newTarget, linkPath string) {
	t.Helper()
	if err := os.Remove(linkPath); err != nil {
		t.Fatalf("remove existing dir link %s: %v", linkPath, err)
	}
	createDirLinkForTest(t, newTarget, linkPath)
}

// Regression for 3e292e5bd51b: fs.write/fs.edit/fs.remove baseline git checks
// must pass the live scrubber and --secret-env names so allowlisted variables
// like USER or scrubber-registered values in TZ never leak into spawned git.
func TestFSGitBaselineStripsExtraSecretEnvAndScrubberValues(t *testing.T) {
	wsDir := t.TempDir()
	fakeBin := t.TempDir()
	dumpFile := filepath.Join(t.TempDir(), "git_env.txt")

	// Mark wsDir as a git repository so DetectGitStateWithSecrets spawns git.
	if err := os.MkdirAll(filepath.Join(wsDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS == "windows" {
		script := "@echo off\r\nset >> \"" + dumpFile + "\"\r\necho --- >> \"" + dumpFile + "\"\r\nexit /b 0\r\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "git.cmd"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	} else {
		script := "#!/bin/sh\nenv >> '" + dumpFile + "'\necho '---' >> '" + dumpFile + "'\nexit 0\n"
		if err := os.WriteFile(filepath.Join(fakeBin, "git"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	const plainUserSecret = "plain_user_secret_3e292e"
	const tzSecret = "scrubber_tz_secret_value_3e292e"
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("USER", plainUserSecret)
	t.Setenv("USERNAME", plainUserSecret)
	t.Setenv("TZ", tzSecret)

	buildRes, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:          true,
		CompatLegacyFS:     true,
		WorkDir:            wsDir,
		ExtraSecretEnvVars: []string{"USER", "USERNAME"},
		SecretValues:       []string{tzSecret},
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	// Exercise all 3 mutation call sites: fs.write, fs.edit, fs.remove.
	r := evalHostcapJS(t, buildRes, t.Context(), `
		await fs.write("a.txt", "hello\n");
		await fs.write("b.txt", "before\n");
		await fs.edit("b.txt", "before", "after");
		await fs.remove("a.txt");
		"ok"
	`)
	if r.Status != mode.StatusCompleted {
		t.Fatalf("script failed: %+v", r.Error)
	}

	dumped, err := os.ReadFile(dumpFile)
	if err != nil {
		t.Fatalf("expected fake git to be invoked and write %s: %v", dumpFile, err)
	}
	text := string(dumped)
	if !strings.Contains(text, "---") {
		t.Fatalf("fake git output missing marker: %q", text)
	}
	if strings.Contains(text, plainUserSecret) {
		t.Fatalf("git subprocess leaked --secret-env USER/USERNAME:\n%s", text)
	}
	if strings.Contains(text, tzSecret) {
		t.Fatalf("git subprocess leaked scrubber-registered TZ secret:\n%s", text)
	}
}

// Regression for e30d07ec1e3e: fs.write on a file previously read by this
// window and externally replaced with a >maxEditFileBytes file must enforce
// the implicit precondition using the streamed version token.
func TestFSWriteOversizedFileEnforcesImplicitPrecondition(t *testing.T) {
	origMax := editMaxFileBytes
	editMaxFileBytes = 128
	t.Cleanup(func() { editMaxFileBytes = origMax })

	wsDir := t.TempDir()
	dataPath := filepath.Join(wsDir, "data.txt")
	if err := os.WriteFile(dataPath, []byte("small initial"), 0o644); err != nil {
		t.Fatal(err)
	}

	buildRes, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDir:        wsDir,
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	// 1. Read small file so tracker records its version.
	r1 := evalHostcapJS(t, buildRes, t.Context(), `(await fs.read("data.txt")).version`)
	if r1.Status != mode.StatusCompleted || r1.Value == "" {
		t.Fatalf("fs.read failed: %+v", r1)
	}

	// 2. External process replaces file with content exceeding editMaxFileBytes.
	oversized := bytes.Repeat([]byte("EXTERNAL-DATA-"), 40) // 560 bytes > 128
	if err := os.WriteFile(dataPath, oversized, 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Implicit fs.write (no expectedVersion) must reject with conflict and preserve disk.
	col := receipts.NewCollector(receipts.Options{})
	ctxWithCol := receipts.WithCollector(t.Context(), col)
	r2 := evalHostcapJS(t, buildRes, ctxWithCol, `
		let errMsg = "";
		try {
			await fs.write("data.txt", "updated");
		} catch (e) {
			errMsg = String(e.message || e);
		}
		errMsg
	`)
	if r2.Status != mode.StatusCompleted {
		t.Fatalf("script failed: %+v", r2.Error)
	}
	if msg, _ := r2.Value.(string); !strings.Contains(msg, "file changed on disk") {
		t.Fatalf("expected concurrent modification error on oversized write, got %q", msg)
	}
	gotDisk, err := os.ReadFile(dataPath)
	if err != nil || !bytes.Equal(gotDisk, oversized) {
		t.Fatalf("external oversized file was unexpectedly modified (len=%d, err=%v)", len(gotDisk), err)
	}
	summary := col.Finalize(false)
	if len(summary.Items) != 1 || summary.Items[0].Status != receipts.StatusFailed || summary.Items[0].ErrorCategory != "conflict" {
		t.Fatalf("unexpected receipt for oversized conflict: %+v", summary.Items)
	}

	// 4. Passing the matching explicit streamed version allows the write.
	streamVer, err := computeFileVersionByPath(dataPath)
	if err != nil {
		t.Fatalf("computeFileVersionByPath: %v", err)
	}
	r3 := evalHostcapJS(t, buildRes, t.Context(), `
		await fs.write("data.txt", "updated", { expectedVersion: "`+streamVer+`" });
		"ok"
	`)
	if r3.Status != mode.StatusCompleted {
		t.Fatalf("explicit matching streamed version write failed: %+v", r3.Error)
	}
	gotAfter, err := os.ReadFile(dataPath)
	if err != nil || string(gotAfter) != "updated" {
		t.Fatalf("expected updated content, got %q err=%v", string(gotAfter), err)
	}
}

// Regression for 23b0075fac45: if a parent directory symlink switches targets
// during fs.write approval, re-resolution must fail with conflict instead of
// overwriting the new target with stale baseline/permissions.
func TestFSWriteRejectsSwappedSymlinkTargetDuringApproval(t *testing.T) {
	wsDir := t.TempDir()
	projA := filepath.Join(wsDir, "projectA")
	projB := filepath.Join(wsDir, "projectB")
	if err := os.MkdirAll(projA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projB, 0o755); err != nil {
		t.Fatal(err)
	}
	projBNotes := filepath.Join(projB, "notes.txt")
	const origB = "projectB user content"
	if err := os.WriteFile(projBNotes, []byte(origB), 0o644); err != nil {
		t.Fatal(err)
	}
	currentLink := filepath.Join(wsDir, "current")
	createDirLinkForTest(t, projA, currentLink)

	swapped := false
	eng := &approval.Engine{
		Mode: approval.ModeAll,
		Decider: approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
			if act.Kind == approval.ActionFSWrite && !swapped {
				swapped = true
				replaceDirLinkForTest(t, projB, currentLink)
			}
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}

	buildRes, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDir:        wsDir,
		Approval:       eng,
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	col := receipts.NewCollector(receipts.Options{})
	ctxWithCol := receipts.WithCollector(t.Context(), col)
	r := evalHostcapJS(t, buildRes, ctxWithCol, `
		let errMsg = "";
		try {
			await fs.write("current/notes.txt", "new", { expectedVersion: "missing" });
		} catch (e) {
			errMsg = String(e.message || e);
		}
		errMsg
	`)
	if r.Status != mode.StatusCompleted {
		t.Fatalf("script failed: %+v", r.Error)
	}
	if msg, _ := r.Value.(string); !strings.Contains(msg, "changed during write") {
		t.Fatalf("expected conflict error on swapped symlink target, got %q", msg)
	}
	gotB, err := os.ReadFile(projBNotes)
	if err != nil || string(gotB) != origB {
		t.Fatalf("projectB/notes.txt was unexpectedly modified: %q err=%v", string(gotB), err)
	}
	if changes := buildRes.WindowState.Tracker().ListChanges(); len(changes) != 0 {
		t.Fatalf("expected no tracked changes after rejected swapped write, got %+v", changes)
	}
	summary := col.Finalize(false)
	if len(summary.Items) != 1 || summary.Items[0].Status != receipts.StatusFailed || summary.Items[0].ErrorCategory != "conflict" {
		t.Fatalf("unexpected receipt for swapped write: %+v", summary.Items)
	}
}

// Regression for ab391ff797a7: fs.remove must enforce tracker preconditions
// (both in-memory and streamed for files exceeding the snapshot cap) before
// removing regular files so external edits are never silently deleted.
func TestFSRemoveEnforcesPreconditionForSmallAndOversizedFiles(t *testing.T) {
	origSnap := removeSnapshotMaxBytes
	removeSnapshotMaxBytes = 128
	t.Cleanup(func() { removeSnapshotMaxBytes = origSnap })

	wsDir := t.TempDir()
	buildRes, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:      true,
		CompatLegacyFS: true,
		WorkDir:        wsDir,
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	// 1. Small file written by agent, then modified externally -> fs.remove must conflict.
	notesPath := filepath.Join(wsDir, "notes.txt")
	r1 := evalHostcapJS(t, buildRes, t.Context(), `await fs.write("notes.txt", "agent")`)
	if r1.Status != mode.StatusCompleted {
		t.Fatalf("fs.write failed: %+v", r1.Error)
	}
	if err := os.WriteFile(notesPath, []byte("user changes"), 0o644); err != nil {
		t.Fatal(err)
	}
	col1 := receipts.NewCollector(receipts.Options{})
	r2 := evalHostcapJS(t, buildRes, receipts.WithCollector(t.Context(), col1), `
		let errMsg = "";
		try {
			await fs.remove("notes.txt");
		} catch (e) {
			errMsg = String(e.message || e);
		}
		errMsg
	`)
	if r2.Status != mode.StatusCompleted {
		t.Fatalf("script failed: %+v", r2.Error)
	}
	if msg, _ := r2.Value.(string); !strings.Contains(msg, "file changed on disk") {
		t.Fatalf("expected conflict on externally modified small file remove, got %q", msg)
	}
	if got, err := os.ReadFile(notesPath); err != nil || string(got) != "user changes" {
		t.Fatalf("externally modified notes.txt was deleted or altered: %q err=%v", string(got), err)
	}
	s1 := col1.Finalize(false)
	if len(s1.Items) != 1 || s1.Items[0].Status != receipts.StatusFailed || s1.Items[0].ErrorCategory != "conflict" {
		t.Fatalf("unexpected receipt for small remove conflict: %+v", s1.Items)
	}

	// 2. Previously read file replaced with >removeSnapshotMaxBytes content -> streamed conflict.
	bigPath := filepath.Join(wsDir, "big.txt")
	if err := os.WriteFile(bigPath, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	r3 := evalHostcapJS(t, buildRes, t.Context(), `await fs.read("big.txt")`)
	if r3.Status != mode.StatusCompleted {
		t.Fatalf("fs.read big.txt failed: %+v", r3.Error)
	}
	oversized := bytes.Repeat([]byte("BIG-USER-EDIT-"), 30) // 420 bytes > 128
	if err := os.WriteFile(bigPath, oversized, 0o644); err != nil {
		t.Fatal(err)
	}
	col2 := receipts.NewCollector(receipts.Options{})
	r4 := evalHostcapJS(t, buildRes, receipts.WithCollector(t.Context(), col2), `
		let errMsg = "";
		try {
			await fs.remove("big.txt");
		} catch (e) {
			errMsg = String(e.message || e);
		}
		errMsg
	`)
	if r4.Status != mode.StatusCompleted {
		t.Fatalf("script failed: %+v", r4.Error)
	}
	if msg, _ := r4.Value.(string); !strings.Contains(msg, "file changed on disk") {
		t.Fatalf("expected conflict on oversized file remove, got %q", msg)
	}
	if got, err := os.ReadFile(bigPath); err != nil || !bytes.Equal(got, oversized) {
		t.Fatalf("oversized big.txt was deleted or altered: len=%d err=%v", len(got), err)
	}
	s2 := col2.Finalize(false)
	if len(s2.Items) != 1 || s2.Items[0].Status != receipts.StatusFailed || s2.Items[0].ErrorCategory != "conflict" {
		t.Fatalf("unexpected receipt for oversized remove conflict: %+v", s2.Items)
	}

	// 3. Unmodified file written by agent still removes cleanly.
	r5 := evalHostcapJS(t, buildRes, t.Context(), `
		await fs.write("clean.txt", "agent");
		const rm = await fs.remove("clean.txt");
		rm.removed
	`)
	if r5.Status != mode.StatusCompleted || r5.Value != true {
		t.Fatalf("clean fs.remove failed: %+v", r5)
	}
}

// Regression for bdcaec73c280: non-zero exec.run exit must record a failed
// receipt ("non_zero_exit") with exit code metadata while preserving the JS
// return contract.
func TestExecRunNonZeroExitRecordsFailedReceipt(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)

	buildRes, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:  true,
		WorkDir:    wsDir,
		InitialEnv: append(filteredHostEnv(), parityHelperEnv+"=1"),
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	col := receipts.NewCollector(receipts.Options{})
	ctxWithCol := receipts.WithCollector(t.Context(), col)
	sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(t.Context(), sess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}

	res, err := sess.Submit(ctxWithCol, mode.Request{
		Code: `
			const failRes = await exec.run(inputs.exe, ["fail", "3"]);
			const okRes = await exec.run(inputs.exe, ["fail", "0"]);
			({ failCode: failRes.exitCode, failTimedOut: failRes.timedOut, okCode: okRes.exitCode })
		`,
		Inputs: map[string]any{"exe": helperExe},
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("Submit failed: err=%v status=%s resErr=%+v", err, res.Status, res.Error)
	}
	m := res.Value.(map[string]any)
	if m["failCode"] != int64(3) || m["failTimedOut"] != false || m["okCode"] != int64(0) {
		t.Fatalf("unexpected JS return contract: %#v", m)
	}

	summary := col.Finalize(false)
	if summary.Failed != 1 || summary.Completed != 1 || len(summary.Items) != 2 {
		t.Fatalf("unexpected receipt counts: failed=%d completed=%d items=%+v", summary.Failed, summary.Completed, summary.Items)
	}
	failItem := summary.Items[0]
	if failItem.Status != receipts.StatusFailed || failItem.ErrorCategory != "non_zero_exit" ||
		failItem.Command == nil || failItem.Command.ExitCode == nil || *failItem.Command.ExitCode != 3 {
		t.Fatalf("non-zero exec.run receipt mismatch: %+v", failItem)
	}
	okItem := summary.Items[1]
	if okItem.Status != receipts.StatusCompleted || okItem.Command == nil || okItem.Command.ExitCode == nil || *okItem.Command.ExitCode != 0 {
		t.Fatalf("zero exec.run receipt mismatch: %+v", okItem)
	}
}

// Regression for 00480f93c8ae: closing an older Build that reused an externally
// managed ApplyOptions.WindowState must reap only that build's bgproc manager,
// leaving subsequent and overlapping builds on the same WindowState functional.
func TestExternalWindowStateReusedAcrossBuildsIsolatesBGProc(t *testing.T) {
	wsDir := t.TempDir()
	subDir := filepath.Join(wsDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	helperExe := parityHelperExe(t)

	ws, err := NewWindowState(ApplyOptions{
		WorkDir:    wsDir,
		InitialEnv: append(filteredHostEnv(), parityHelperEnv+"=1"),
	})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	defer func() { _ = ws.CloseResources() }()

	// Generation 1: mutate cwd/env and start a background process, then close gen 1.
	b1, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:   true,
		WorkDir:     wsDir,
		WindowState: ws,
	}, nil)
	if err != nil {
		t.Fatalf("Build gen1: %v", err)
	}
	s1, err := mode.New(b1.ApplyModeOptions(mode.Options{}))
	if err != nil {
		_ = b1.Close()
		t.Fatalf("mode.New gen1: %v", err)
	}
	defer s1.Close()
	if err := BootstrapSession(t.Context(), s1, b1.BootstrapScripts); err != nil {
		_ = b1.Close()
		t.Fatalf("Bootstrap gen1: %v", err)
	}
	r1, err := s1.Submit(t.Context(), mode.Request{
		Code: `
			cd("sub");
			process.env.KEEP_GEN = "yes";
			const p = await exec.start(inputs.exe, ["sleep-forever"]);
			p.pid
		`,
		Inputs: map[string]any{"exe": helperExe},
	})
	if err != nil || r1.Status != mode.StatusCompleted {
		_ = b1.Close()
		t.Fatalf("gen1 start failed: err=%v resErr=%+v", err, r1.Error)
	}
	pid1 := int(r1.Value.(int64))
	if err := b1.Close(); err != nil {
		t.Fatalf("b1.Close: %v", err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !isProcessAlive(pid1) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if isProcessAlive(pid1) {
		t.Fatalf("gen1 bgproc pid %d remained alive after b1.Close()", pid1)
	}

	// Generation 2 & Generation 3 overlapping on the same WindowState.
	b2, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:   true,
		WorkDir:     wsDir,
		WindowState: ws,
	}, nil)
	if err != nil {
		t.Fatalf("Build gen2: %v", err)
	}
	defer b2.Close()
	s2, err := mode.New(b2.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New gen2: %v", err)
	}
	defer s2.Close()
	if err := BootstrapSession(t.Context(), s2, b2.BootstrapScripts); err != nil {
		t.Fatalf("Bootstrap gen2: %v", err)
	}

	b3, err := Build(t.Context(), FullLocal(), ApplyOptions{
		TrustMode:   true,
		WorkDir:     wsDir,
		WindowState: ws,
	}, nil)
	if err != nil {
		t.Fatalf("Build gen3: %v", err)
	}
	defer b3.Close()
	s3, err := mode.New(b3.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New gen3: %v", err)
	}
	defer s3.Close()
	if err := BootstrapSession(t.Context(), s3, b3.BootstrapScripts); err != nil {
		t.Fatalf("Bootstrap gen3: %v", err)
	}

	r2, err := s2.Submit(t.Context(), mode.Request{
		Code: `
			const p2 = await exec.start(inputs.exe, ["sleep-forever"]);
			({ cwd: pwd(), env: process.env.KEEP_GEN, pid: p2.pid, id: p2.id })
		`,
		Inputs: map[string]any{"exe": helperExe},
	})
	if err != nil || r2.Status != mode.StatusCompleted {
		t.Fatalf("gen2 start failed after b1.Close(): err=%v resErr=%+v", err, r2.Error)
	}
	m2 := r2.Value.(map[string]any)
	if m2["env"] != "yes" || !strings.HasSuffix(m2["cwd"].(string), "/sub") {
		t.Fatalf("gen2 lost WindowState cwd/env: %#v", m2)
	}
	pid2 := int(m2["pid"].(int64))

	r3, err := s3.Submit(t.Context(), mode.Request{
		Code: `
			const p3 = await exec.start(inputs.exe, ["sleep-forever"]);
			({ pid: p3.pid, id: p3.id })
		`,
		Inputs: map[string]any{"exe": helperExe},
	})
	if err != nil || r3.Status != mode.StatusCompleted {
		t.Fatalf("gen3 start failed: err=%v resErr=%+v", err, r3.Error)
	}
	m3 := r3.Value.(map[string]any)
	pid3 := int(m3["pid"].(int64))
	id3 := m3["id"].(string)

	// Closing overlapping gen 2 must reap ONLY pid2 and leave gen 3's pid3 alive and usable.
	if err := b2.Close(); err != nil {
		t.Fatalf("b2.Close: %v", err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !isProcessAlive(pid2) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if isProcessAlive(pid2) {
		t.Fatalf("gen2 bgproc pid %d remained alive after b2.Close()", pid2)
	}

	r3Check, err := s3.Submit(t.Context(), mode.Request{
		Code: `
			const st = await exec.status(inputs.id3);
			const p4 = await exec.start(inputs.exe, ["fail", "0"]);
			const ex = await exec.waitExit(p4.id, { timeoutMs: 5000 });
			({ status: st.status, exitCode: ex.exitCode })
		`,
		Inputs: map[string]any{"id3": id3, "exe": helperExe},
	})
	if err != nil || r3Check.Status != mode.StatusCompleted {
		t.Fatalf("gen3 impacted by b2.Close(): err=%v resErr=%+v", err, r3Check.Error)
	}
	m3Check := r3Check.Value.(map[string]any)
	if m3Check["status"] != "running" || m3Check["exitCode"] != int64(0) {
		t.Fatalf("gen3 unexpected status after b2.Close(): %#v", m3Check)
	}

	// Closing WindowState resources must reap remaining attached build processes too.
	if err := ws.CloseResources(); err != nil {
		t.Fatalf("ws.CloseResources: %v", err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !isProcessAlive(pid3) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if isProcessAlive(pid3) {
		t.Fatalf("gen3 bgproc pid %d remained alive after ws.CloseResources()", pid3)
	}
	if _, err := ws.BGProc().Start(t.Context(), bgproc.StartSpec{Command: helperExe}); !errors.Is(err, bgproc.ErrManagerClosed) {
		t.Fatalf("expected ErrManagerClosed after ws.CloseResources(), got %v", err)
	}
}

// Regression for 01a4543110c0: fs.glob with an explicit cwd must compute
// approval and receipt display targets relative to the original window CWD
// (obeying confined workspace rules) while keeping returned paths relative to cwd.
func TestFSGlobApprovalDisplaysWindowRelativePathWithExplicitCWD(t *testing.T) {
	parent := t.TempDir()
	projectDir := filepath.Join(parent, "project")
	sharedDir := filepath.Join(parent, "shared")
	sharedSub := filepath.Join(sharedDir, "sub")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sharedSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "local.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedDir, "top.txt"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sharedSub, "nested.txt"), []byte("c"), 0o644); err != nil {
		t.Fatal(err)
	}

	runCase := func(t *testing.T, confined bool, workDirs []string) {
		t.Helper()
		var mu sync.Mutex
		var targets []string
		eng := &approval.Engine{
			Mode: approval.ModeAll,
			Decider: approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
				mu.Lock()
				targets = append(targets, act.Target)
				mu.Unlock()
				return approval.Reply{Decision: approval.AllowOnce}, nil
			}),
		}
		buildRes, err := Build(t.Context(), ParseMustReadOnly(), ApplyOptions{
			TrustMode:      true,
			CompatLegacyFS: true,
			WorkDirs:       workDirs,
			ConfineWorkDir: confined,
			Approval:       eng,
		}, nil)
		if err != nil {
			t.Fatalf("Build(confined=%v): %v", confined, err)
		}
		defer buildRes.Close()

		r := evalHostcapJS(t, buildRes, t.Context(), `
			const r1 = await fs.glob("*.txt");
			const r2 = await fs.glob("*.txt", { cwd: "../shared" });
			const r3 = await fs.glob("sub/*.txt", { cwd: "../shared" });
			({ r1, r2, r3 })
		`)
		if r.Status != mode.StatusCompleted {
			t.Fatalf("glob script failed (confined=%v): %+v", confined, r.Error)
		}
		m := r.Value.(map[string]any)
		// Returned paths remain relative to explicit cwd.
		if r2 := m["r2"].([]any); len(r2) != 1 || r2[0] != "top.txt" {
			t.Fatalf("r2 paths = %#v, want [top.txt]", r2)
		}
		if r3 := m["r3"].([]any); len(r3) != 1 || r3[0] != "sub/nested.txt" {
			t.Fatalf("r3 paths = %#v, want [sub/nested.txt]", r3)
		}

		mu.Lock()
		got := append([]string(nil), targets...)
		mu.Unlock()
		if len(got) != 3 {
			t.Fatalf("expected 3 approval targets, got %v", got)
		}
		if got[0] != "." {
			t.Fatalf("default cwd glob target = %q, want \".\"", got[0])
		}
		if got[1] == "." || !strings.Contains(got[1], "shared") {
			t.Fatalf("explicit cwd wildcard target = %q, want path identifying shared (not \".\")", got[1])
		}
		if got[2] == "sub" || !strings.Contains(got[2], "shared/sub") {
			t.Fatalf("explicit cwd static-prefix target = %q, want path identifying shared/sub (not \"sub\")", got[2])
		}
		if confined {
			if filepath.IsAbs(got[1]) || filepath.IsAbs(got[2]) {
				t.Fatalf("confined approval targets leaked absolute host paths: %v", got)
			}
		}
	}

	t.Run("unconfined", func(t *testing.T) {
		runCase(t, false, []string{projectDir})
	})
	t.Run("confined_multi_root", func(t *testing.T) {
		runCase(t, true, []string{projectDir, sharedDir})
	})
}
