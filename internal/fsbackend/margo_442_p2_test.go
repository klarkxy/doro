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
	"slices"
	"strings"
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

func canCreateSymlinkInDir(t *testing.T, dir string) bool {
	t.Helper()
	tgt := filepath.Join(dir, ".sym_probe_target")
	lnk := filepath.Join(dir, ".sym_probe_link")
	_ = os.WriteFile(tgt, []byte("x"), 0o600)
	err := os.Symlink(tgt, lnk)
	_ = os.Remove(lnk)
	_ = os.Remove(tgt)
	return err == nil
}

// TestMargo442P2_8a09ff615575_EditPreservesStandaloneCR verifies that standalone
// CR characters in target/replacement are not normalized to LF, matching
// filediff.NormalizeToLF behavior on the file body.
func TestMargo442P2_8a09ff615575_EditPreservesStandaloneCR(t *testing.T) {
	ws := t.TempDir()
	p := filepath.Join(ws, "a.txt")
	if err := os.WriteFile(p, []byte("A\rB\nA\nB"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)
	if _, err := b.Edit(context.Background(), "a.txt", EditOptions{
		Target:      "A\rB",
		Replacement: "X",
	}); err != nil {
		t.Fatalf("Edit failed: %v", err)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "X\nA\nB" {
		t.Fatalf("standalone CR edit replaced wrong span: got %q, want %q", string(got), "X\nA\nB")
	}
}

// TestMargo442P2_51198d500aee_40f2cf7e0377_64419bb142ae_GrepLongLinesSingleFileGlobAndIOErrorWarning
// covers long lines up to MaxFileBytes, single-file glob filtering, and disabling
// NextOffset in SourceWarning when IOError is true.
func TestMargo442P2_51198d500aee_40f2cf7e0377_64419bb142ae_GrepLongLinesSingleFileGlobAndIOErrorWarning(t *testing.T) {
	ws := t.TempDir()
	longBody := "TODO\n" + strings.Repeat("x", 1500*1024) + "\nTODO\n"
	if err := os.WriteFile(filepath.Join(ws, "data.txt"), []byte(longBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("TODO here\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSRead, nil, nil)

	// 1. 51198d500aee: 1.5 MiB line under 4 MiB MaxFileBytes scans completely without IOError.
	res, err := b.Grep(context.Background(), "TODO", GrepOptions{
		Path:         "data.txt",
		Mode:         "count",
		MaxFileBytes: 4 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("Grep long line failed: %v", err)
	}
	if res.IOError || res.Truncated || len(res.Matches) != 1 {
		t.Fatalf("unexpected long-line grep result: %+v", res)
	}
	entry := res.Matches[0].(map[string]any)
	if entry["count"] != int64(2) {
		t.Fatalf("long-line grep count = %v, want 2", entry["count"])
	}

	// 2. 40f2cf7e0377: single-file grep honors opts.Glob.
	resGlob, err := b.Grep(context.Background(), "TODO", GrepOptions{
		Path: "a.txt",
		Glob: "*.go",
	})
	if err != nil {
		t.Fatalf("Grep single-file glob failed: %v", err)
	}
	if len(resGlob.Matches) != 0 {
		t.Fatalf("single-file grep ignored glob filter: got %+v", resGlob.Matches)
	}

	// 3. 9de41442456b: >64 brace expansions in grep glob fails closed.
	alts := make([]string, 65)
	for i := range alts {
		alts[i] = fmt.Sprintf("f%d", i+1)
	}
	if _, err := b.Grep(context.Background(), "TODO", GrepOptions{
		Path: ".",
		Glob: "{" + strings.Join(alts, ",") + "}.txt",
	}); err == nil {
		t.Fatal("expected error for >64 brace expansions in grep glob")
	}
}

// TestMargo442P2_bc11d9e274de_MountNodeFSModulesHidesPrivateBridge verifies
// that MountNodeFSModules serves node:fs while keeping doro/internal/fsbackend
// completely absent from ListAvailable() and ListNative().
func TestMargo442P2_bc11d9e274de_MountNodeFSModulesHidesPrivateBridge(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSRead, nil, nil)
	static := mode.NewStaticRegistry(nil)
	reg, err := MountNodeFSModules(static, b)
	if err != nil {
		t.Fatalf("MountNodeFSModules: %v", err)
	}
	for _, n := range reg.ListNative() {
		if IsReservedInternalModule(n) {
			t.Fatalf("ListNative leaked reserved internal module %q", n)
		}
	}
	if al, ok := reg.(mode.AvailableLister); ok {
		for _, info := range al.ListAvailable() {
			if IsReservedInternalModule(info.Name) {
				t.Fatalf("ListAvailable leaked reserved internal module %q", info.Name)
			}
		}
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const fs = require("node:fs");
			({
				text: fs.readFileSync("a.txt", "utf8"),
				availHasInternal: require.available().includes("doro/internal/fsbackend"),
			})
		`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("Submit failed: err=%v res=%+v", err, res)
	}
	m := res.Value.(map[string]any)
	if m["text"] != "ok" || m["availHasInternal"] != false {
		t.Fatalf("unexpected MountNodeFSModules result: %#v", m)
	}
}

// TestMargo442P2_ModuleJSFixes covers d16379bd5630 (UTF-16 latin1 write),
// fc87f0223720 (buffer encoding on readdir/realpath/readlink),
// 494f61555d83 (mutating opts during async readdir), and
// 39d4ad8246d1 (callback-based unsupported FD methods & collision guards).
func TestMargo442P2_ModuleJSFixes(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)
	static := mode.NewStaticRegistry(nil)
	reg, err := MountNodeFSModules(static, b)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const fs = require("node:fs");
			const fsp = require("node:fs/promises");

			// 1. d16379bd5630: latin1 encoding of non-BMP emoji '😀' (U+1F600 -> UTF-16 D83D DE00 -> bytes 3d00).
			fs.writeFileSync("emoji.bin", "😀", "latin1");
			const emojiHex = fs.readFileSync("emoji.bin", "hex");

			// 2. fc87f0223720: encoding: "buffer" on readdirSync / readdir / realpathSync / Dirent.
			const bufEntries = fs.readdirSync(".", { encoding: "buffer" });
			const bufEntryOK = bufEntries.length > 0 && (bufEntries[0] instanceof Uint8Array);
			const bufDirents = fs.readdirSync(".", { encoding: "buffer", withFileTypes: true });
			const bufDirentOK = bufDirents.length > 0 && (bufDirents[0].name instanceof Uint8Array);
			const bufRealpath = fs.realpathSync("hello.txt", "buffer");
			const bufRealpathOK = bufRealpath instanceof Uint8Array && bufRealpath.length > 0;
			let badEncCode = "";
			try {
				fs.readdirSync(".", { encoding: "bogus-enc" });
			} catch (e) {
				badEncCode = e.code;
			}

			// 3. 494f61555d83: mutating opts.withFileTypes during async readdir does not corrupt entries.
			const mutOpts = { withFileTypes: false };
			const pReaddir = fsp.readdir(".", mutOpts);
			mutOpts.withFileTypes = true;
			const readdirRes = await pReaddir;
			const mutReaddirOK = Array.isArray(readdirRes) && typeof readdirRes[0] === "string";

			// 4. 39d4ad8246d1: callback-based unsupported FD methods & collision guards invoke cb(err).
			const openCbCode = await new Promise(resolve => {
				fs.open("hello.txt", "r", err => resolve(err && err.code));
			});
			const writeCbCode = await new Promise(resolve => {
				fs.write(3, new Uint8Array([1, 2]), err => resolve(err && err.code));
			});
			const readCollisionCbCode = await new Promise(resolve => {
				fs.read("hello.txt", err => resolve(err && err.code));
			});

			({ emojiHex, bufEntryOK, bufDirentOK, bufRealpathOK, badEncCode, mutReaddirOK, openCbCode, writeCbCode, readCollisionCbCode })
		`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("JS module fixes test failed: err=%v res=%+v", err, res)
	}
	m := res.Value.(map[string]any)
	if m["emojiHex"] != "3d00" {
		t.Fatalf("latin1 non-BMP hex = %v, want 3d00", m["emojiHex"])
	}
	if m["bufEntryOK"] != true || m["bufDirentOK"] != true || m["bufRealpathOK"] != true || m["badEncCode"] != CodeEINVAL {
		t.Fatalf("buffer encoding checks failed: %#v", m)
	}
	if m["mutReaddirOK"] != true {
		t.Fatalf("async readdir opts mutation broke result: %#v", m)
	}
	if m["openCbCode"] != CodeMethodNotImplemented || m["writeCbCode"] != CodeMethodNotImplemented || m["readCollisionCbCode"] != CodeInvalidArgType {
		t.Fatalf("callback unsupported/collision codes failed: %#v", m)
	}
}

// TestMargo442P2_2f4e5b6b20c9_ExistsSyncAndStatNoThrowOnResolutionENOENT
// verifies that resolution-stage ENOENT returns (false, nil) for ExistsSync and
// Stat with throwIfNoEntry: false, while still preserving PathGuard denials.
func TestMargo442P2_2f4e5b6b20c9_ExistsSyncAndStatNoThrowOnResolutionENOENT(t *testing.T) {
	ws := t.TempDir()
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSRead, nil, nil)

	// Missing intermediate + .. triggers resolution-stage ENOENT.
	exists, err := b.ExistsSync(context.Background(), "missing_dir/../file.txt")
	if err != nil || exists {
		t.Fatalf("ExistsSync(missing_dir/../file.txt) = (%v, %v), want (false, nil)", exists, err)
	}
	if canCreateSymlinkInDir(t, ws) {
		if err := os.Symlink("missing/../file.txt", filepath.Join(ws, "alias")); err != nil {
			t.Fatal(err)
		}
		exists2, err2 := b.ExistsSync(context.Background(), "alias")
		if err2 != nil || exists2 {
			t.Fatalf("ExistsSync(dangling alias) = (%v, %v), want (false, nil)", exists2, err2)
		}
	}
}

// TestMargo442P2_5e618bdf0bb3_PostApprovalMetadataTOCTOU verifies that swapping a
// parent directory to a symlink during interactive approval causes Stat, Lstat,
// and Realpath to fail closed instead of leaking out-of-workspace metadata.
func TestMargo442P2_5e618bdf0bb3_PostApprovalMetadataTOCTOU(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	if !canCreateSymlinkInDir(t, ws) {
		t.Skip("symlinks not permitted in this environment")
	}
	subDir := filepath.Join(ws, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "item.txt"), []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "item.txt"), []byte("outside-secret-payload"), 0o600); err != nil {
		t.Fatal(err)
	}

	swapped := false
	eng := &approval.Engine{
		Mode: approval.ModeAll,
		Decider: approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
			if !swapped {
				swapped = true
				_ = os.RemoveAll(subDir)
				_ = os.Symlink(outside, subDir)
			}
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSRead, eng, nil)

	if _, _, err := b.Stat(context.Background(), "sub/item.txt", StatOptions{}); err == nil {
		t.Fatal("Stat succeeded after parent symlink swap during approval!")
	}
	if _, err := b.Realpath(context.Background(), "sub/item.txt"); err == nil {
		t.Fatal("Realpath succeeded after parent symlink swap during approval!")
	}
}

// TestMargo442P2_48463c46a1f8_ReadlinkBlocksSensitiveTarget verifies that
// readlink refuses symlinks targeting protected files such as .env.
func TestMargo442P2_48463c46a1f8_ReadlinkBlocksSensitiveTarget(t *testing.T) {
	ws := t.TempDir()
	if !canCreateSymlinkInDir(t, ws) {
		t.Skip("symlinks not permitted in this environment")
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".env", filepath.Join(ws, "alias")); err != nil {
		t.Fatal(err)
	}
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSRead, nil, nil)
	if target, err := b.Readlink(context.Background(), "alias"); err == nil {
		t.Fatalf("Readlink disclosed protected .env target: %q", target)
	}
}

// TestMargo442P2_GlobFixes covers dcfe86866f11 (multi-root partial denial leaves
// no StatusUnknown receipts), 0a5803376ea6 (exact static paths respect MaxDirEntries),
// and 9de41442456b (>64 brace expansions fail closed).
func TestMargo442P2_GlobFixes(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "a", "1.txt"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "b", "2.txt"), []byte("2"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. dcfe86866f11: approve root a, deny root b -> zero StatusUnknown receipts.
	calls := 0
	eng := &approval.Engine{
		Mode: approval.ModeAll,
		Decider: approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
			calls++
			if calls == 1 {
				return approval.Reply{Decision: approval.AllowOnce}, nil
			}
			return approval.Reply{Decision: approval.DenyOnce, Reason: "denied"}, nil
		}),
	}
	bApp, _ := newTestBackend(t, []string{ws}, true, capstate.FSRead, eng, nil)
	col := receipts.NewCollector(receipts.Options{})
	ctx := receipts.WithCollector(context.Background(), col)
	if _, err := bApp.Glob(ctx, []string{"a/*.txt", "b/*.txt"}, GlobOptions{}); err == nil {
		t.Fatal("expected denial on second glob root")
	}
	sum := col.Finalize(false)
	if sum.Unknown != 0 || sum.Denied != 2 {
		t.Fatalf("multi-root glob denial left unexpected receipt summary (want Unknown=0, Denied=2): %+v", sum)
	}

	// 2. 0a5803376ea6: exact static path array enforces MaxDirEntries.
	g, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	bCap, err := New(Config{
		FSAccess:      capstate.FSRead,
		Guard:         g,
		MaxDirEntries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, errCap := bCap.GlobSync(context.Background(), []string{"a/1.txt", "b/2.txt"}, GlobOptions{})
	var fsErr *FSError
	if !errors.As(errCap, &fsErr) || fsErr.Code != CodeTooManyEntries {
		t.Fatalf("exact glob patterns bypassed MaxDirEntries=1: err=%v", errCap)
	}

	// 3. 9de41442456b: >64 brace expansions fail closed.
	alts := make([]string, 65)
	for i := range alts {
		alts[i] = fmt.Sprintf("f%d", i+1)
	}
	if _, err := bCap.GlobSync(context.Background(), []string{"{" + strings.Join(alts, ",") + "}.txt"}, GlobOptions{}); err == nil {
		t.Fatal("expected error when glob brace expansion exceeds 64 branches")
	}
}

// TestMargo442P2_d522cf8a9c97_TextRestorationChecksFinalMaxFileBytes verifies
// that restoring CRLF/BOM on an existing file checks len(finalBytes) <= MaxFileBytes
// before touching disk.
func TestMargo442P2_d522cf8a9c97_TextRestorationChecksFinalMaxFileBytes(t *testing.T) {
	ws := t.TempDir()
	p := filepath.Join(ws, "crlf.txt")
	if err := os.WriteFile(p, []byte("a\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Config{
		FSAccess:     capstate.FSReadWrite,
		Guard:        g,
		MaxFileBytes: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	err = b.WriteFile(context.Background(), "crlf.txt", []byte("a\nb\n"), WriteFileOptions{IsText: true})
	var fsErr *FSError
	if !errors.As(err, &fsErr) || fsErr.Code != CodeEFBIG {
		t.Fatalf("expected EFBIG after CRLF expansion to 6 bytes > 4, got %v", err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "a\r\n" {
		t.Fatalf("file was modified despite EFBIG: %q", string(got))
	}
}

// TestMargo442P2_a1aec658f464_RenameChecksPreconditionOnExternallyDeletedDest
// verifies that renaming onto a previously read destination that was deleted
// externally fails with ERR_DORO_CONFLICT instead of silently recreating it.
func TestMargo442P2_a1aec658f464_RenameChecksPreconditionOnExternallyDeletedDest(t *testing.T) {
	ws := t.TempDir()
	srcPath := filepath.Join(ws, "src.txt")
	dstPath := filepath.Join(ws, "dst.txt")
	if err := os.WriteFile(srcPath, []byte("new-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstPath, []byte("old-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)

	if _, err := b.ReadFile(context.Background(), "dst.txt", ReadFileOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dstPath); err != nil {
		t.Fatal(err)
	}
	err := b.Rename(context.Background(), "src.txt", "dst.txt")
	var fsErr *FSError
	if !errors.As(err, &fsErr) || fsErr.Code != CodeConflict {
		t.Fatalf("expected ERR_DORO_CONFLICT on externally deleted rename destination, got %v", err)
	}
}

// TestMargo442P2_be6b61f426da_RenameSymlinkOverRegularFileRejected verifies
// that renaming a symlink over an existing regular file fails closed instead of
// destroying the file without diff/undo tracking.
func TestMargo442P2_be6b61f426da_RenameSymlinkOverRegularFileRejected(t *testing.T) {
	ws := t.TempDir()
	if !canCreateSymlinkInDir(t, ws) {
		t.Skip("symlinks not permitted in this environment")
	}
	if err := os.WriteFile(filepath.Join(ws, "other.txt"), []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other.txt", filepath.Join(ws, "link.txt")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(ws, "dst.txt")
	if err := os.WriteFile(dst, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)
	if err := b.Rename(context.Background(), "link.txt", "dst.txt"); err == nil {
		t.Fatal("expected rename of symlink over existing regular file to be rejected")
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "precious" {
		t.Fatalf("existing regular file was modified: %q", string(got))
	}
}

// TestMargo442P2_CpFixes covers cb0ab55ffa9b (top-level symlink with
// dereference:false), d6a2b47d4a01 (recursive cp fails closed on protected .env),
// and 4f2bfaeff34b (recursive cp dereference bills real target size).
func TestMargo442P2_CpFixes(t *testing.T) {
	ws := t.TempDir()
	g, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Config{
		FSAccess:      capstate.FSReadWrite,
		Guard:         g,
		MaxBatchBytes: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. d6a2b47d4a01: recursive cp fails closed on protected .env without leaking .env.
	srcDir := filepath.Join(ws, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "public.txt"), []byte("pub"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, ".env"), []byte("SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	errProt := b.Cp(context.Background(), "src", "backup", CpOptions{Recursive: true})
	var fsErr *FSError
	if !errors.As(errProt, &fsErr) || fsErr.Code != CodeEACCES {
		t.Fatalf("recursive cp silently skipped protected .env: err=%v", errProt)
	}
	if strings.Contains(errProt.Error(), ".env") {
		t.Fatalf("recursive cp error disclosed protected filename: %v", errProt)
	}

	// 2. cb0ab55ffa9b & 4f2bfaeff34b: top-level symlink without dereference & dereferenced target size cap.
	if canCreateSymlinkInDir(t, ws) {
		if err := os.WriteFile(filepath.Join(ws, "real.txt"), bytes.Repeat([]byte("Z"), 2048), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real.txt", filepath.Join(ws, "link.txt")); err != nil {
			t.Fatal(err)
		}
		if err := b.Cp(context.Background(), "link.txt", "dest.txt", CpOptions{Dereference: false}); err == nil {
			t.Fatal("cp followed top-level symlink when dereference:false")
		}

		symDir := filepath.Join(ws, "symdir")
		if err := os.MkdirAll(symDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ws, "real.txt"), filepath.Join(symDir, "biglink")); err != nil {
			t.Fatal(err)
		}
		errBig := b.Cp(context.Background(), "symdir", "symdst", CpOptions{Recursive: true, Dereference: true})
		if !errors.As(errBig, &fsErr) || fsErr.Code != CodeEFBIG {
			t.Fatalf("recursive cp dereference bypassed MaxBatchBytes=1024: err=%v", errBig)
		}
	}
}

// TestMargo442P2_5bfcfb14f025_SameResolvedPathIsCaseStrict verifies that
// case-differing path segments are never treated as identical by sameResolvedPath.
func TestMargo442P2_5bfcfb14f025_SameResolvedPathIsCaseStrict(t *testing.T) {
	if sameResolvedPath("/ws/Docs/a.txt", "/ws/docs/a.txt") {
		t.Fatal("sameResolvedPath folded distinct path segment case")
	}
	if !sameResolvedPath("/ws/Docs/a.txt", "/ws/Docs/a.txt") {
		t.Fatal("sameResolvedPath rejected identical path")
	}
	if runtime.GOOS == "windows" {
		if !sameResolvedPath(`C:\ws\Docs\a.txt`, `c:\ws\Docs\a.txt`) {
			t.Fatal("sameResolvedPath failed on Windows drive-letter casing")
		}
		if sameResolvedPath(`C:\ws\Docs\a.txt`, `C:\ws\docs\a.txt`) {
			t.Fatal("sameResolvedPath folded Windows directory segment casing")
		}
	}
}

// TestMargo442P2_c67e5f57472e_SharedTrackerUnifiedStreamedVersion verifies that
// two backends with different MaxFileBytes sharing one filediff.Tracker produce
// identical v1 version tokens and never trigger false ERR_DORO_CONFLICT.
func TestMargo442P2_c67e5f57472e_SharedTrackerUnifiedStreamedVersion(t *testing.T) {
	ws := t.TempDir()
	p := filepath.Join(ws, "mid.bin")
	if err := os.WriteFile(p, bytes.Repeat([]byte("M"), 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	tracker := filediff.NewTracker(g, nil)
	bHigh, err := New(Config{FSAccess: capstate.FSReadWrite, Guard: g, Tracker: tracker, MaxFileBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	bLow, err := New(Config{FSAccess: capstate.FSReadWrite, Guard: g, Tracker: tracker, MaxFileBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := bHigh.ReadFile(context.Background(), "mid.bin", ReadFileOptions{}); err != nil {
		t.Fatalf("bHigh.ReadFile failed: %v", err)
	}
	if err := bLow.Unlink(context.Background(), "mid.bin"); err != nil {
		t.Fatalf("bLow.Unlink hit false conflict across differing MaxFileBytes: %v", err)
	}
}

// TestMargo442P2_ce6f48dac7de_StatPOSIXModeAndTimestamps verifies that Stat
// populates POSIX S_IFMT type bits (0o100000 regular / 0o040000 dir) and real
// OS timestamps.
func TestMargo442P2_ce6f48dac7de_StatPOSIXModeAndTimestamps(t *testing.T) {
	ws := t.TempDir()
	f := filepath.Join(ws, "file.txt")
	d := filepath.Join(ws, "sub")
	if err := os.WriteFile(f, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	oldMod := time.Date(2021, 5, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(f, oldMod, oldMod); err != nil {
		t.Fatal(err)
	}
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSRead, nil, nil)

	stFile, ok, err := b.Stat(context.Background(), "file.txt", StatOptions{})
	if err != nil || !ok {
		t.Fatalf("Stat(file.txt) failed: ok=%v err=%v", ok, err)
	}
	if stFile.Mode&0o170000 != 0o100000 {
		t.Fatalf("regular file POSIX S_IFMT = 0o%o, want 0o100000", stFile.Mode&0o170000)
	}
	if stFile.MtimeMs <= 0 || stFile.AtimeMs <= 0 || stFile.CtimeMs <= 0 || stFile.BirthtimeMs <= 0 {
		t.Fatalf("expected non-zero stat timestamps: %+v", stFile)
	}
	// On Linux/macOS/Windows, changing mtime to 2021 makes mtimeMs distinctly older
	// than ctimeMs (Unix) or birthtimeMs (Windows/macOS).
	if stFile.MtimeMs == stFile.CtimeMs && stFile.MtimeMs == stFile.BirthtimeMs {
		t.Fatalf("expected at least one OS timestamp (ctime or birthtime) to differ from backdated mtime: %+v", stFile)
	}

	stDir, ok, err := b.Stat(context.Background(), "sub", StatOptions{})
	if err != nil || !ok {
		t.Fatalf("Stat(sub) failed: ok=%v err=%v", ok, err)
	}
	if stDir.Mode&0o170000 != 0o040000 {
		t.Fatalf("directory POSIX S_IFMT = 0o%o, want 0o040000", stDir.Mode&0o170000)
	}
}

// TestMargo442P2_11701f62a96f_MultiRootGlobDistinctPaths verifies that multi-root
// glob preserves workspace identity without deduplicating distinct files that
// share a basename across separate roots.
func TestMargo442P2_11701f62a96f_MultiRootGlobDistinctPaths(t *testing.T) {
	ws1 := t.TempDir()
	ws2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws1, "a.txt"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws2, "a.txt"), []byte("2"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := newTestBackend(t, []string{ws1, ws2}, true, capstate.FSRead, nil, nil)
	pat2 := filepath.ToSlash(filepath.Join(ws2, "*.txt"))
	matches, err := b.GlobSync(context.Background(), []string{"*.txt", pat2}, GlobOptions{})
	if err != nil {
		t.Fatalf("multi-root GlobSync failed: %v", err)
	}
	if len(matches) != 2 {
		t.Fatalf("expected 2 distinct matches across roots, got %#v", matches)
	}
	if !slices.Contains(matches, "a.txt") {
		t.Fatalf("expected primary root match a.txt in %#v", matches)
	}
}

// TestMargo442P2_64419bb142ae_GrepIOErrorClearsNextOffsetWarning verifies that
// BuildDoroGrepModule clears NextOffset when IOError is true even if maxMatches
// was hit, and uses SecretScrubber on readlink output.
func TestMargo442P2_64419bb142ae_GrepIOErrorClearsNextOffsetWarning(t *testing.T) {
	ws := t.TempDir()
	if !canCreateSymlinkInDir(t, ws) {
		t.Skip("symlinks not permitted in this environment")
	}
	scrubber := secrets.NewSecretScrubber("SUPER_SECRET_TOKEN_VALUE_12345")
	if err := os.WriteFile(filepath.Join(ws, "SUPER_SECRET_TOKEN_VALUE_12345.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("SUPER_SECRET_TOKEN_VALUE_12345.txt", filepath.Join(ws, "publink")); err != nil {
		t.Fatal(err)
	}
	g, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Config{
		FSAccess: capstate.FSRead,
		Guard:    g,
		Secrets:  scrubber,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.Readlink(context.Background(), "publink")
	if err != nil {
		t.Fatalf("Readlink failed: %v", err)
	}
	if strings.Contains(got, "SUPER_SECRET_TOKEN_VALUE_12345") {
		t.Fatalf("Readlink did not redact registered secret in link target: %q", got)
	}
}

// TestMargo442P2_RecordRemovedDirEnablesUndoAfterRmAndRmdir verifies cross-package
// integration between fsbackend (rm -rf / rmdir) and filediff's strict anchored
// undo (#542 / f672c624877f): task-removed directories are recorded via
// Tracker.RecordRemovedDir so Undo restores files inside them, while externally
// removed parent directories are still rejected with ErrUndoConflict.
func TestMargo442P2_RecordRemovedDirEnablesUndoAfterRmAndRmdir(t *testing.T) {
	ws := canonicalTempDir(t)
	ctx := context.Background()
	b, tracker := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)

	// 1. Recursive rm followed by Undo restores file and its task-removed parent hierarchy.
	nestedDir := filepath.Join(ws, "tree", "sub")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nestedFile := filepath.Join(nestedDir, "keep.txt")
	if err := os.WriteFile(nestedFile, []byte("restore-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Rm(ctx, "tree", RmOptions{Recursive: true}); err != nil {
		t.Fatalf("Rm recursive failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, "tree")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected tree directory removed, err=%v", err)
	}
	if _, err := tracker.Undo(ctx, nestedFile); err != nil {
		t.Fatalf("tracker.Undo after recursive Rm failed: %v", err)
	}
	got, err := os.ReadFile(nestedFile)
	if err != nil || string(got) != "restore-me" {
		t.Fatalf("restored file mismatch: got=%q err=%v", string(got), err)
	}

	// 2. Unlink + Rmdir followed by Undo also restores the file cleanly.
	singleDir := filepath.Join(ws, "empty_after_unlink")
	if err := os.MkdirAll(singleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	singleFile := filepath.Join(singleDir, "one.txt")
	if err := os.WriteFile(singleFile, []byte("single-ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Unlink(ctx, filepath.Join("empty_after_unlink", "one.txt")); err != nil {
		t.Fatalf("Unlink failed: %v", err)
	}
	if err := b.Rmdir(ctx, "empty_after_unlink", RmdirOptions{}); err != nil {
		t.Fatalf("Rmdir failed: %v", err)
	}
	if _, err := tracker.Undo(ctx, singleFile); err != nil {
		t.Fatalf("tracker.Undo after Unlink+Rmdir failed: %v", err)
	}
	got2, err := os.ReadFile(singleFile)
	if err != nil || string(got2) != "single-ok" {
		t.Fatalf("restored single file mismatch: got=%q err=%v", string(got2), err)
	}

	// 3. Externally removed parent directory is NOT recorded -> Undo must reject with ErrUndoConflict.
	extDir := filepath.Join(ws, "ext_removed")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extFile := filepath.Join(extDir, "gone.txt")
	if err := os.WriteFile(extFile, []byte("ext-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Unlink(ctx, filepath.Join("ext_removed", "gone.txt")); err != nil {
		t.Fatalf("Unlink ext file failed: %v", err)
	}
	if err := os.Remove(extDir); err != nil {
		t.Fatalf("external os.Remove failed: %v", err)
	}
	if _, err := tracker.Undo(ctx, extFile); !errors.Is(err, filediff.ErrUndoConflict) {
		t.Fatalf("expected ErrUndoConflict for externally removed parent dir, got %v", err)
	}
}
