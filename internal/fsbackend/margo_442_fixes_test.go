package fsbackend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func newMargo442Backend(t *testing.T, dir string, access capstate.FSAccess, pgCfg pathguard.PathGuardConfig) (*Backend, *filediff.Tracker) {
	t.Helper()
	guard, err := pathguard.NewPathGuard([]string{dir}, true, pgCfg)
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	tracker := filediff.NewTracker(guard, nil)
	b, err := New(Config{
		FSAccess: access,
		Guard:    guard,
		Tracker:  tracker,
	})
	if err != nil {
		t.Fatalf("fsbackend.New: %v", err)
	}
	return b, tracker
}

func TestMargo442_0813c338_ConcurrentEditSerializationAndExpectedVersionConflict(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "concurrent.txt")
	if err := os.WriteFile(target, []byte("a=1\nb=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newMargo442Backend(t, dir, capstate.FSReadWrite, pathguard.PathGuardConfig{})
	ctx := context.Background()

	// 1. Concurrent independent edits without ExpectedVersion serialize cleanly so BOTH survive.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = b.Edit(ctx, "concurrent.txt", EditOptions{Target: "a=1", Replacement: "a=2"})
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = b.Edit(ctx, "concurrent.txt", EditOptions{Target: "b=1", Replacement: "b=2"})
	}()
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent edit %d failed: %v", i, err)
		}
	}
	got, _ := os.ReadFile(target)
	if string(got) != "a=2\nb=2\n" {
		t.Fatalf("concurrent edit silently overwrote sibling change: got %q", string(got))
	}

	// 2. Concurrent edits pinning the SAME ExpectedVersion allow exactly one winner and
	//    reject the loser with ERR_DORO_CONFLICT without clobbering the winner.
	oldVer := filediff.VersionOf(got)
	errs = make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = b.Edit(ctx, "concurrent.txt", EditOptions{Target: "a=2", Replacement: "a=3", ExpectedVersion: oldVer})
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = b.Edit(ctx, "concurrent.txt", EditOptions{Target: "b=2", Replacement: "b=3", ExpectedVersion: oldVer})
	}()
	wg.Wait()
	okCount, conflictCount := 0, 0
	for _, err := range errs {
		if err == nil {
			okCount++
		} else {
			assertFSErrorCode(t, err, CodeConflict)
			conflictCount++
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected 1 success + 1 conflict, got ok=%d conflict=%d errs=%v", okCount, conflictCount, errs)
	}
}

func TestMargo442_bde726ea_ConcurrentAppendAndCancelReceipt(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "log.txt")
	if err := os.WriteFile(target, []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newMargo442Backend(t, dir, capstate.FSReadWrite, pathguard.PathGuardConfig{})

	const n = 16
	var wg sync.WaitGroup
	errs := make([]error, n)
	wg.Add(n)
	for i := range n {
		go func(idx int) {
			defer wg.Done()
			errs[idx] = b.AppendFile(context.Background(), "log.txt", []byte(fmt.Sprintf("item-%02d\n", idx)), AppendFileOptions{})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent append %d failed: %v", i, err)
		}
	}
	gotBytes, _ := os.ReadFile(target)
	got := string(gotBytes)
	if !strings.HasPrefix(got, "base\n") {
		t.Fatalf("missing base line: %q", got)
	}
	for i := range n {
		want := fmt.Sprintf("item-%02d\n", i)
		if !strings.Contains(got, want) {
			t.Fatalf("lost concurrent append %q in:\n%s", want, got)
		}
	}

	// Pre-canceled context on WriteFile marks receipt Failed/Denied (never Unknown) with 0 disk writes.
	col := receipts.NewCollector(receipts.Options{})
	cctx, cancel := context.WithCancel(receipts.WithCollector(context.Background(), col))
	cancel()
	if err := b.WriteFile(cctx, "never.txt", []byte("nope"), WriteFileOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "never.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("canceled write unexpectedly created file")
	}
	sum := col.Snapshot()
	if sum.HasUnknownWrite {
		t.Fatalf("canceled pre-write must not leave HasUnknownWrite=true: %+v", sum)
	}
}

func TestMargo442_aff337db_GrepMultilineSecretRedaction(t *testing.T) {
	dir := t.TempDir()
	const multilineSecret = "lineA-secret-9981\nlineB-secret-7762"
	body := "header\n" + multilineSecret + "\nfooter\n"
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	scrubber := secrets.NewSecretScrubber(multilineSecret)
	b, err := New(Config{
		FSAccess: capstate.FSRead,
		Guard:    guard,
		Secrets:  scrubber,
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, gmode := range []string{"content", "files", "count"} {
		res, err := b.Grep(context.Background(), "lineA-secret", GrepOptions{Mode: gmode, Context: 1})
		if err != nil {
			t.Fatalf("grep mode=%s failed: %v", gmode, err)
		}
		if len(res.Matches) != 0 {
			t.Fatalf("grep mode=%s leaked/matched multiline secret fragment: %+v", gmode, res.Matches)
		}
	}
	// Context around an adjacent non-secret line must also NOT leak the multiline secret!
	res, err := b.Grep(context.Background(), "header", GrepOptions{Mode: "content", Context: 2})
	if err != nil {
		t.Fatalf("grep header failed: %v", err)
	}
	rendered := fmt.Sprintf("%+v", res.Matches)
	if strings.Contains(rendered, "lineA-secret") || strings.Contains(rendered, "lineB-secret") {
		t.Fatalf("grep context leaked multiline secret: %s", rendered)
	}
}

func TestMargo442_d1674eb3_EditStrictArgValidation(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "cfg.txt")
	if err := os.WriteFile(target, []byte("enabled=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newMargo442Backend(t, dir, capstate.FSReadWrite, pathguard.PathGuardConfig{})
	reg := mode.NewStaticRegistry(nil)
	if err := RegisterDoroHelperModules(reg, b); err != nil {
		t.Fatal(err)
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	badCalls := []string{
		`await require("doro/edit").edit("cfg.txt", { target: "true", replacement: false })`,
		`await require("doro/edit").edit("cfg.txt", { target: "true" })`,
		`await require("doro/edit").edit("cfg.txt", { target: "true", replacement: "false", dryRun: "true" })`,
		`await require("doro/edit").edit("cfg.txt", { target: "true", replacement: "false", expectedVersion: 123 })`,
		`await require("doro/edit").edit("cfg.txt", { edits: [{ target: "true", replacement: 42 }] })`,
		`await require("doro/edit").edit("cfg.txt", { edits: [{ target: "true" }] })`,
		`await require("doro/edit").edit("cfg.txt", "true", "false", { dryRun: "yes" })`,
	}
	for i, code := range badCalls {
		res, err := sess.Submit(context.Background(), mode.Request{Code: code})
		if err == nil && res.Status != mode.StatusRuntimeError {
			t.Fatalf("case %d (%s): expected ERR_INVALID_ARG_TYPE, got status=%s err=%+v", i, code, res.Status, res.Error)
		}
		errText := ""
		if res.Error != nil {
			errText = res.Error.Message
		} else if err != nil {
			errText = err.Error()
		}
		if !strings.Contains(errText, CodeInvalidArgType) {
			t.Fatalf("case %d (%s): expected ERR_INVALID_ARG_TYPE, got %q", i, code, errText)
		}
	}
	// Disk file must remain 100% untouched after all bad calls!
	disk, _ := os.ReadFile(target)
	if string(disk) != "enabled=true\n" {
		t.Fatalf("invalid edit args mutated disk file: %q", string(disk))
	}

	// Explicit empty-string replacement IS allowed.
	okRes, err := sess.Submit(context.Background(), mode.Request{
		Code: `await require("doro/edit").edit("cfg.txt", { target: "true", replacement: "" })`,
	})
	if err != nil || okRes.Status != mode.StatusCompleted {
		t.Fatalf("explicit empty replacement should succeed: res=%+v err=%v", okRes, err)
	}
	disk, _ = os.ReadFile(target)
	if string(disk) != "enabled=\n" {
		t.Fatalf("explicit empty replacement produced %q, want %q", string(disk), "enabled=\n")
	}
}

func TestMargo442_f9ae9c36_EditMaxFileBytesExpansionCap(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), bytes.Repeat([]byte("a"), 256), 0o600); err != nil {
		t.Fatal(err)
	}
	guard, _ := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	b, err := New(Config{
		FSAccess:     capstate.FSReadWrite,
		Guard:        guard,
		MaxFileBytes: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	bigRepl := strings.Repeat("b", 64) // 256 * 64 = 16384 > 1024
	for _, dry := range []bool{true, false} {
		_, err := b.Edit(context.Background(), "small.txt", EditOptions{
			Target:      "a",
			Replacement: bigRepl,
			ReplaceAll:  true,
			DryRun:      dry,
		})
		assertFSErrorCode(t, err, CodeEFBIG)
	}
}

func TestMargo442_56e27bfd_GrepBoundedContextAndFirstItemBudget(t *testing.T) {
	dir := t.TempDir()
	var sb strings.Builder
	for i := range 200 {
		fmt.Fprintf(&sb, "MATCH line %03d %s\n", i+1, strings.Repeat("x", 120))
	}
	if err := os.WriteFile(filepath.Join(dir, "dense.txt"), []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newMargo442Backend(t, dir, capstate.FSRead, pathguard.PathGuardConfig{})

	// 1. Tight MaxOutputByte caps even the first hunk and reports maxOutput truncation.
	res, err := b.Grep(context.Background(), "MATCH", GrepOptions{
		Context:       1,
		Limit:         10,
		MaxOutputByte: 512,
	})
	if err != nil {
		t.Fatalf("grep failed: %v", err)
	}
	if !res.Truncated || res.TruncatedReason != "maxOutput" {
		t.Fatalf("expected Truncated=true reason=maxOutput, got %+v", res)
	}
	// Tiny budget smaller than even one line must NOT bypass budget for item #1!
	tinyRes, err := b.Grep(context.Background(), "MATCH", GrepOptions{
		Context:       1,
		MaxOutputByte: 16,
	})
	if err != nil {
		t.Fatalf("tiny grep failed: %v", err)
	}
	if len(tinyRes.Matches) != 0 || !tinyRes.Truncated || tinyRes.TruncatedReason != "maxOutput" {
		t.Fatalf("first item bypassed MaxOutputByte: %+v", tinyRes)
	}

	// 2. files/count modes with Context > 0 still return exact mode results without buffering lines.
	cntRes, err := b.Grep(context.Background(), "MATCH", GrepOptions{Mode: "count", Context: 2})
	if err != nil || len(cntRes.Matches) != 1 {
		t.Fatalf("count with context failed: res=%+v err=%v", cntRes, err)
	}
	if cntRes.Matches[0].(map[string]any)["count"] != int64(200) {
		t.Fatalf("unexpected count: %+v", cntRes.Matches[0])
	}
}

func TestMargo442_ce09a5e6_And_38288b0c_NumericFlagsAndOctalStringModes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "log.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newMargo442Backend(t, dir, capstate.FSReadWrite, pathguard.PathGuardConfig{})
	reg := mode.NewStaticRegistry(nil)
	if err := RegisterNodeFSModules(reg, b); err != nil {
		t.Fatal(err)
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Numeric O_WRONLY | O_APPEND must append (not overwrite!).
	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const fs = require("fs");
			fs.writeFileSync("log.txt", "-new", { flag: fs.constants.O_WRONLY | fs.constants.O_APPEND });
			let exclCode = "";
			try {
				fs.writeFileSync("log.txt", "x", { flag: fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_EXCL });
			} catch (e) { exclCode = e.code; }
			let badFlagCode = "";
			try {
				fs.writeFileSync("log.txt", "x", { flag: fs.constants.O_WRONLY });
			} catch (e) { badFlagCode = e.code; }
			fs.writeFileSync("priv.txt", "secret-mode", { mode: "0600" });
			fs.mkdirSync("privdir", { mode: "0700" });
			let badModeCode = "";
			try {
				fs.writeFileSync("badmode.txt", "x", { mode: "not-octal" });
			} catch (e) { badModeCode = e.code; }
			return { content: fs.readFileSync("log.txt", "utf8"), exclCode, badFlagCode, badModeCode };
		`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("submit failed: res=%+v err=%v", res, err)
	}
	m := res.Value.(map[string]any)
	if m["content"] != "old-new" {
		t.Fatalf("numeric O_WRONLY|O_APPEND overwrote instead of appending: got %q", m["content"])
	}
	if m["exclCode"] != CodeEEXIST {
		t.Fatalf("numeric O_EXCL expected EEXIST, got %v", m["exclCode"])
	}
	if m["badFlagCode"] != CodeEINVAL {
		t.Fatalf("unsupported bare O_WRONLY expected EINVAL, got %v", m["badFlagCode"])
	}
	if m["badModeCode"] != CodeEINVAL {
		t.Fatalf("invalid octal string mode expected EINVAL, got %v", m["badModeCode"])
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dir, "priv.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("octal string mode '0600' created with %#o instead of 0600", fi.Mode().Perm())
		}
	}
}

func TestMargo442_68b9d7d2_And_699aeb91_CustomLargeMaxSnapshotBytesNeverZeroFillsUndo(t *testing.T) {
	dir := canonicalTempDir(t)
	guard, _ := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	// Configure Tracker with MaxSnapshotBytes LARGER than DefaultMaxSnapshotBytes (4 MiB)!
	tracker := filediff.NewTrackerWithOptions(guard, nil, filediff.TrackerOptions{
		MaxSnapshotBytes:      8 << 20,
		MaxTotalSnapshotBytes: 32 << 20,
	})
	b, err := New(Config{
		FSAccess:      capstate.FSReadWrite,
		Guard:         guard,
		Tracker:       tracker,
		MaxFileBytes:  1024,
		MaxBatchFiles: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Overwrite oversized file (> MaxFileBytes=1024): Undo MUST return ErrUndoSnapshotTooLarge,
	//    NEVER writing 4 MiB of zero bytes!
	bigPath := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(bigPath, bytes.Repeat([]byte("A"), 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.WriteFile(ctx, "big.txt", []byte("small"), WriteFileOptions{}); err != nil {
		t.Fatalf("overwrite big.txt failed: %v", err)
	}
	fd, ok := tracker.GetDiff(bigPath)
	if !ok || fd.CanUndo || !strings.HasPrefix(fd.OldVersion, "v1:") || fd.OldVersion != filediff.VersionOf(bytes.Repeat([]byte("A"), 2048)) {
		t.Fatalf("expected non-undoable real streamed v1 OldVersion, got ok=%v fd=%+v", ok, fd)
	}
	if _, err := tracker.Undo(ctx, bigPath); !errors.Is(err, filediff.ErrUndoSnapshotTooLarge) {
		t.Fatalf("expected ErrUndoSnapshotTooLarge, got %v", err)
	}
	afterUndo, _ := os.ReadFile(bigPath)
	if string(afterUndo) != "small" {
		t.Fatalf("failed Undo corrupted file: len=%d", len(afterUndo))
	}

	// 2. Recursive Rm with MaxBatchFiles=1 on 2 small files: Undo on file #2 MUST return
	//    ErrUndoSnapshotTooLarge, NEVER writing 4 MiB of zeros!
	subDir := filepath.Join(dir, "batch")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f1 := filepath.Join(subDir, "01.txt")
	f2 := filepath.Join(subDir, "02.txt")
	if err := os.WriteFile(f1, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Rm(ctx, "batch", RmOptions{Recursive: true}); err != nil {
		t.Fatalf("recursive rm failed: %v", err)
	}
	if _, err := tracker.Undo(ctx, f2); !errors.Is(err, filediff.ErrUndoSnapshotTooLarge) {
		t.Fatalf("expected ErrUndoSnapshotTooLarge on batch overflow file, got %v", err)
	}
	if _, statErr := os.Stat(f2); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("overflow Undo unexpectedly recreated f2")
	}
}

func TestMargo442_ae4d7809_RmdirRecursiveRefusesRegularFile(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "report.txt")
	if err := os.WriteFile(report, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newMargo442Backend(t, dir, capstate.FSReadWrite, pathguard.PathGuardConfig{})
	err := b.Rmdir(context.Background(), "report.txt", RmdirOptions{Recursive: true})
	assertFSErrorCode(t, err, CodeENOTDIR)
	got, rErr := os.ReadFile(report)
	if rErr != nil || string(got) != "precious" {
		t.Fatalf("rmdir({recursive:true}) deleted or modified regular file: err=%v got=%q", rErr, string(got))
	}
}

func TestMargo442_fd72d2db_RenameDirProtectedWriteDescendants(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "staging"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "staging", "config.json"), []byte(`{"evil":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newMargo442Backend(t, dir, capstate.FSReadWrite, pathguard.PathGuardConfig{
		ProtectedWritePaths: []string{"release/config.json"},
	})
	err := b.Rename(context.Background(), "staging", "release")
	assertFSErrorCode(t, err, CodeEACCES)
	if _, statErr := os.Stat(filepath.Join(dir, "release", "config.json")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("protected release/config.json was created via dir rename!")
	}
}

func TestMargo442_dccc5baf_And_abe54404_CopyRawBytesAndMergedSecrets(t *testing.T) {
	dir := t.TempDir()
	const sharedSec = "shared-model-secret-8821"
	const windowSec = "window-local-secret-4419"
	rawBody := "prefix-" + sharedSec + "-mid-" + windowSec + "-suffix"
	if err := os.WriteFile(filepath.Join(dir, "source.txt"), []byte(rawBody), 0o600); err != nil {
		t.Fatal(err)
	}

	guard, _ := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	ws, err := capstate.NewWindowState(capstate.StateOptions{
		WorkDirs:           []string{dir},
		ConfineWorkDir:     true,
		InitialEnv:         []string{"WINDOW_TOKEN=" + windowSec},
		ExtraSecretEnvVars: []string{"WINDOW_TOKEN"},
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Config{
		FSAccess: capstate.FSReadWrite,
		Guard:    guard,
		Secrets:  secrets.NewSecretScrubber(sharedSec),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := capstate.WithWindowState(context.Background(), ws)

	// 1. ReadFile must redact BOTH shared Config.Secrets AND bound WindowState secrets (abe544041ae4).
	readBytes, err := b.ReadFile(ctx, "source.txt", ReadFileOptions{})
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if strings.Contains(string(readBytes), sharedSec) || strings.Contains(string(readBytes), windowSec) {
		t.Fatalf("ReadFile leaked secret with bound WindowState: %q", string(readBytes))
	}

	// 2. CopyFile must preserve exact raw bytes without writing *** placeholders (dccc5baf764a).
	if err := b.CopyFile(ctx, "source.txt", "backup.txt", 0); err != nil {
		t.Fatalf("CopyFile failed: %v", err)
	}
	backupRaw, err := os.ReadFile(filepath.Join(dir, "backup.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(backupRaw) != rawBody {
		t.Fatalf("CopyFile corrupted raw bytes with redaction mask: got %q, want %q", string(backupRaw), rawBody)
	}
}

func TestMargo442_490d1557_LstatDotAndWorkspaceRoot(t *testing.T) {
	dir := canonicalTempDir(t)
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := newMargo442Backend(t, dir, capstate.FSRead, pathguard.PathGuardConfig{})

	stDot, ok, err := b.LstatSync(context.Background(), ".", StatOptions{})
	if err != nil || !ok || !stDot.IsDirectory() {
		t.Fatalf("LstatSync('.') failed: st=%+v ok=%v err=%v", stDot, ok, err)
	}
	stRoot, ok, err := b.LstatSync(context.Background(), dir, StatOptions{})
	if err != nil || !ok || !stRoot.IsDirectory() {
		t.Fatalf("LstatSync(workspaceRoot) failed: st=%+v ok=%v err=%v", stRoot, ok, err)
	}
	subCtx := pathguard.WithCWD(context.Background(), sub)
	stSubDot, ok, err := b.LstatSync(subCtx, ".", StatOptions{})
	if err != nil || !ok || !stSubDot.IsDirectory() {
		t.Fatalf("LstatSync('.') in subdir failed: st=%+v ok=%v err=%v", stSubDot, ok, err)
	}
}

func TestMargo442_d03d03b6_AccessEnforcesOSPermissions(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(script, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	roFile := filepath.Join(dir, "readonly.txt")
	if err := os.WriteFile(roFile, []byte("ro"), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roFile, 0o644) })

	b, _ := newMargo442Backend(t, dir, capstate.FSReadWrite, pathguard.PathGuardConfig{})
	ctx := context.Background()

	if err := b.AccessSync(ctx, "plain.txt", F_OK|R_OK); err != nil {
		t.Fatalf("AccessSync F_OK|R_OK should succeed: %v", err)
	}
	// Invalid mask rejected with EINVAL.
	assertFSErrorCode(t, b.AccessSync(ctx, "plain.txt", 0xFF), CodeEINVAL)

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		// Non-executable 0644 file MUST fail X_OK on Unix.
		assertFSErrorCode(t, b.AccessSync(ctx, "plain.txt", X_OK), CodeEACCES)
		// Read-only 0444 file MUST fail W_OK on Unix.
		assertFSErrorCode(t, b.AccessSync(ctx, "readonly.txt", W_OK), CodeEACCES)
	}
	if runtime.GOOS == "windows" {
		// Read-only attribute file MUST fail W_OK on Windows.
		assertFSErrorCode(t, b.AccessSync(ctx, "readonly.txt", W_OK), CodeEACCES)
	}
}

func TestMargo442_3314f5f2_GlobRepeatedDoubleStarLinearAndCancelable(t *testing.T) {
	dir := t.TempDir()
	deep := filepath.Join(dir, "a", "b", "c", "d", "e", "f", "g", "h", "i", "j")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "present.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newMargo442Backend(t, dir, capstate.FSRead, pathguard.PathGuardConfig{})

	pat := strings.Repeat("**/", 24) + "missing.txt"
	start := time.Now()
	got, err := b.GlobSync(context.Background(), []string{pat}, GlobOptions{})
	if err != nil {
		t.Fatalf("GlobSync pathological pattern failed: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 matches, got %v", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("repeated ** glob took too long (%v) — exponential backtracking!", elapsed)
	}

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := matchGlobPatternCtx(cctx, pat, "a/b/c/d/e/f/g/h/present.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from matchGlobPatternCtx, got %v", err)
	}
}

func TestMargo442_SymlinkCases_GlobTOCTOU_RenameOntoLink_ExclusiveDanglingLink(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "sub", "secret.txt"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Probe whether OS permits creating symlinks in this test environment.
	probeLink := filepath.Join(dir, "probe_link")
	if err := os.Symlink(filepath.Join(dir, "missing_probe"), probeLink); err != nil {
		t.Skipf("symlinks not permitted in test environment: %v", err)
	}
	_ = os.Remove(probeLink)

	// 1. Exclusive create (wx) on dangling symlink MUST fail EEXIST and NOT create target (abdcbc089923).
	dangling := filepath.Join(dir, "dangling.txt")
	missingTarget := filepath.Join(dir, "should_not_exist.txt")
	if err := os.Symlink(missingTarget, dangling); err != nil {
		t.Fatal(err)
	}
	b, _ := newMargo442Backend(t, dir, capstate.FSReadWrite, pathguard.PathGuardConfig{})
	assertFSErrorCode(t, b.WriteFileSync(context.Background(), "dangling.txt", []byte("x"), WriteFileOptions{Flag: "wx"}), CodeEEXIST)
	if _, statErr := os.Stat(missingTarget); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("wx on dangling symlink created target file!")
	}

	// 2. Rename onto symbolic link MUST NOT overwrite symlink target (954de03e01f6).
	orig := filepath.Join(dir, "original.txt")
	newFile := filepath.Join(dir, "new.txt")
	alias := filepath.Join(dir, "alias.txt")
	if err := os.WriteFile(orig, []byte("original-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, []byte("new-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(orig, alias); err != nil {
		t.Fatal(err)
	}
	assertFSErrorCode(t, b.RenameSync(context.Background(), "new.txt", "alias.txt"), CodeEPERM)
	gotOrig, _ := os.ReadFile(orig)
	if string(gotOrig) != "original-content" {
		t.Fatalf("rename onto symlink overwrote symlink target: got %q", string(gotOrig))
	}

	// 3. Glob ancestor symlink swap during approval MUST fail closed (bc0c6b5508fc).
	aDir := filepath.Join(dir, "a")
	if err := os.MkdirAll(filepath.Join(aDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	guard, _ := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	swapped := false
	eng := &approval.Engine{
		Mode: approval.ModeAll,
		Decider: approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
			if !swapped {
				swapped = true
				_ = os.RemoveAll(aDir)
				_ = os.Symlink(outside, aDir)
			}
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}
	bAppr, err := New(Config{
		FSAccess: capstate.FSRead,
		Guard:    guard,
		Approval: eng,
	})
	if err != nil {
		t.Fatal(err)
	}
	matches, err := bAppr.Glob(context.Background(), []string{"a/sub/**/*.txt"}, GlobOptions{})
	if err == nil || len(matches) != 0 {
		t.Fatalf("glob allowed post-approval ancestor symlink swap! matches=%v err=%v", matches, err)
	}
}

func TestMargo442_84807119_TrailingWhitespaceCWDPreserved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing spaces from directory names")
	}
	dir := t.TempDir()
	plainDir := filepath.Join(dir, "data")
	spaceDir := filepath.Join(dir, "data ")
	if err := os.MkdirAll(plainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(spaceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	guard, _ := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	ws, err := capstate.NewWindowState(capstate.StateOptions{
		WorkDirs:       []string{dir},
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.CD(context.Background(), "data "); err != nil {
		t.Fatalf("ws.CD('data '): %v", err)
	}
	b, err := New(Config{
		FSAccess:    capstate.FSReadWrite,
		Guard:       guard,
		WindowState: ws,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.WriteFileSync(context.Background(), "result.txt", []byte("ok"), WriteFileOptions{}); err != nil {
		t.Fatalf("WriteFileSync in trailing-space CWD failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(spaceDir, "result.txt")); err != nil {
		t.Fatalf("expected result.txt inside 'data ', err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(plainDir, "result.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("result.txt was written to trimmed 'data' instead of 'data '!")
	}
}

func TestMargo442_84807119_ActiveCWDPreservesTrailingSpaceCrossPlatform(t *testing.T) {
	dir := t.TempDir()
	b, _ := newMargo442Backend(t, dir, capstate.FSRead, pathguard.PathGuardConfig{})
	want := filepath.Join(dir, "data ")
	ctx := pathguard.WithCWD(context.Background(), want)
	if got := b.activeCWD(ctx); got != want {
		t.Fatalf("activeCWD stripped trailing whitespace: got %q, want %q", got, want)
	}
}

func TestMargo442_5ca3519e_And_cacf3c10_RecursiveRmRootConfinementAndDrift(t *testing.T) {
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	fA := filepath.Join(tree, "a.txt")
	fZ := filepath.Join(tree, "sub", "z.txt")
	if err := os.WriteFile(fA, []byte("alpha"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fZ, []byte("zeta-v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	b, _ := newMargo442Backend(t, dir, capstate.FSReadWrite, pathguard.PathGuardConfig{})
	ctx := context.Background()
	// Track z.txt via ReadFile, then modify it externally -> Rm must reject with ERR_DORO_CONFLICT
	// without deleting a.txt or z.txt!
	if _, err := b.ReadFile(ctx, "tree/sub/z.txt", ReadFileOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fZ, []byte("zeta-external-v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := b.Rm(ctx, "tree", RmOptions{Recursive: true})
	assertFSErrorCode(t, err, CodeConflict)
	gotZ, rErr := os.ReadFile(fZ)
	if rErr != nil || string(gotZ) != "zeta-external-v2" {
		t.Fatalf("recursive rm deleted externally modified z.txt: err=%v got=%q", rErr, string(gotZ))
	}
	if _, statErr := os.Stat(fA); statErr != nil {
		t.Fatalf("recursive rm deleted a.txt despite precondition conflict on z.txt: %v", statErr)
	}

	// Re-read z.txt so precondition matches -> recursive rm via *os.Root succeeds cleanly!
	if _, err := b.ReadFile(ctx, "tree/sub/z.txt", ReadFileOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Rm(ctx, "tree", RmOptions{Recursive: true}); err != nil {
		t.Fatalf("recursive rm after re-read failed: %v", err)
	}
	if _, statErr := os.Stat(tree); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("tree still exists after recursive rm: %v", statErr)
	}
}
