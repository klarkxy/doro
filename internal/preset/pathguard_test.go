package preset

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestPathGuardBuiltinRulesWindowsAndPOSIX(t *testing.T) {
	wsDir := t.TempDir()
	homeDir := filepath.Join(t.TempDir(), "home", "alice")
	userCfgDir := filepath.Join(t.TempDir(), "appdata")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	if err := os.MkdirAll(userCfgDir, 0o755); err != nil {
		t.Fatalf("mkdir userCfg: %v", err)
	}
	if evalCfg, err := filepath.EvalSymlinks(userCfgDir); err == nil {
		userCfgDir = evalCfg
	}

	g, err := NewPathGuard([]string{wsDir}, false, PathGuardConfig{
		HomeDir:       homeDir,
		UserConfigDir: userCfgDir,
	})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	// Sensitive read+write targets MUST be blocked for read, write, edit, remove.
	sensitiveBlocked := []struct {
		path     string
		wantRule string
	}{
		{".env", "builtin:dotenv"},
		{"sub/.env.local", "builtin:dotenv"},
		{"deploy/.env.production", "builtin:dotenv"},
		{`sub\.ENV.SECRET`, "builtin:dotenv"},
		{"~/.ssh/id_rsa", "builtin:ssh-credentials"},
		{filepath.Join(homeDir, ".ssh", "known_hosts"), "builtin:ssh-credentials"},
		{"/home/bob/.ssh/config", "builtin:ssh-credentials"},
		{`C:\Users\bob\.ssh\id_ed25519`, "builtin:ssh-credentials"},
		{"~/.aws/credentials", "builtin:aws-credentials"},
		{filepath.Join(homeDir, ".aws", "config"), "builtin:aws-credentials"},
		{"~/.gnupg/secring.gpg", "builtin:gnupg-credentials"},
		{"~/.doro/config.json", "builtin:doro-config"},
		{filepath.Join(homeDir, ".doro", "config.json"), "builtin:doro-config"},
		{filepath.Join(userCfgDir, "doro", "config.json"), "builtin:doro-config"},
		{`C:\Users\alice\AppData\Roaming\doro\config.json`, "builtin:doro-config"},
		{"/home/alice/.config/doro/config.json", "builtin:doro-config"},
		{".doro.json", "builtin:doro-config"},
		{"sub/.doro.json", "builtin:doro-config"},
		{"nested/deep/.doro.json", "builtin:doro-config"},
		{filepath.Join(wsDir, ".doro.json"), "builtin:doro-config"},
		{`C:\proj\.DORO.JSON`, "builtin:doro-config"},
		{`C:\proj\.doro.json.`, "builtin:doro-config"},
		{"~/.doro/sessions", "builtin:doro-sessions"},
		{"~/.doro/sessions/", "builtin:doro-sessions"},
		{"~/.doro/sessions/ws_abc/main.json", "builtin:doro-sessions"},
		{filepath.Join(homeDir, ".doro", "sessions"), "builtin:doro-sessions"},
		{filepath.Join(homeDir, ".doro", "sessions", "ws_abc", "main.json"), "builtin:doro-sessions"},
		{"/home/bob/.doro/sessions/archive.json", "builtin:doro-sessions"},
		{`C:\Users\alice\.doro\sessions\ws_1\main.json`, "builtin:doro-sessions"},
		{`C:\Users\alice\.doro.\sessions.\main.json`, "builtin:doro-sessions"},
		{`C:\Users\alice\.doro\SESSIONS\main.json`, "builtin:doro-sessions"},
		{"certs/server.pem", "builtin:private-key"},
		{`certs\tls.KEY`, "builtin:private-key"},
		{"keys/id_ed25519", "builtin:private-key"},
		{"~/.netrc", "builtin:netrc"},
		{`C:\Users\alice\_netrc`, "builtin:netrc"},
	}
	for _, tc := range sensitiveBlocked {
		for _, op := range []PathOp{PathOpRead, PathOpWrite, PathOpEdit, PathOpRemove, PathOpList, PathOpGrep} {
			err := g.CheckOperation(op, tc.path, tc.path, tc.path)
			if !errors.Is(err, ErrPathGuardDenied) {
				t.Errorf("CheckOperation(%s, %q) = %v, want ErrPathGuardDenied", op, tc.path, err)
				continue
			}
			if !strings.Contains(err.Error(), tc.wantRule) {
				t.Errorf("CheckOperation(%s, %q) error = %q, want rule %q", op, tc.path, err.Error(), tc.wantRule)
			}
		}
	}
	if runtime.GOOS == "windows" {
		for _, op := range []PathOp{PathOpRead, PathOpWrite, PathOpEdit, PathOpRemove, PathOpList, PathOpGrep} {
			err := g.CheckOperation(op, `sub\.doro.json.`, `sub\.doro.json.`, `sub\.doro.json.`)
			if !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:doro-config") {
				t.Errorf("Windows relative trailing-dot CheckOperation(%s) = %v, want builtin:doro-config", op, err)
			}
		}
	}

	// Explicit .env / .doro.json templates and ordinary files MUST be allowed.
	allowedPaths := []string{
		".env.example",
		"config/.env.sample",
		"deploy/.env.template",
		".env.production.example",
		".env.dist",
		".doro.example.json",
		".doro.sample.json",
		".doro.template.json",
		".doro.json.example",
		"sub/.doro.json.sample",
		"sub/.doro.json.template",
		"project/sessions/data.json",
		filepath.Join(homeDir, ".doro", "notes.txt"),
		".gitignore",
		"README.md",
		"keys/id_ed25519.pub",
	}
	for _, p := range allowedPaths {
		for _, op := range []PathOp{PathOpRead, PathOpWrite, PathOpEdit, PathOpRemove} {
			if err := g.CheckOperation(op, p, p, p); err != nil {
				t.Errorf("CheckOperation(%s, %q) unexpectedly denied: %v", op, p, err)
			}
		}
	}

	// Write/delete-only protected targets (.git internals & OS system dirs).
	writeOnlyBlocked := []struct {
		path     string
		wantRule string
	}{
		{".git", "builtin:git-internals"},
		{".git/config", "builtin:git-internals"},
		{`subrepo\.git\HEAD`, "builtin:git-internals"},
		{"/repo/nested/.git/hooks/pre-commit", "builtin:git-internals"},
		{`C:\Windows\System32\drivers\etc\hosts`, "builtin:system-dir"},
		{`C:\Program Files\App\config.ini`, "builtin:system-dir"},
		{"/etc/hosts", "builtin:system-dir"},
		{"/System/Library/CoreServices/SystemVersion.plist", "builtin:system-dir"},
		{"/usr/bin/sh", "builtin:system-dir"},
	}
	for _, tc := range writeOnlyBlocked {
		// Reading non-secret files in .git or /etc is allowed by default.
		if err := g.CheckOperation(PathOpRead, tc.path, tc.path, tc.path); err != nil {
			t.Errorf("CheckOperation(read, %q) unexpectedly denied: %v", tc.path, err)
		}
		for _, op := range []PathOp{PathOpWrite, PathOpEdit, PathOpRemove} {
			err := g.CheckOperation(op, tc.path, tc.path, tc.path)
			if !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), tc.wantRule) {
				t.Errorf("CheckOperation(%s, %q) = %v, want rule %q", op, tc.path, err, tc.wantRule)
			}
		}
	}
}

func TestPathGuardCustomPatternsAndAllowlistWithSymlinkSafety(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsDir, "secrets"), 0o755); err != nil {
		t.Fatalf("mkdir secrets: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "locked"), 0o755); err != nil {
		t.Fatalf("mkdir locked: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "allowed-dir"), 0o755); err != nil {
		t.Fatalf("mkdir allowed-dir: %v", err)
	}

	writeFile := func(rel, content string) string {
		p := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		return p
	}
	writeFile(".env", "TOP_SECRET=123\n")
	writeFile(".env.local", "ALLOW_ME=ok\n")
	writeFile(".env.example", "EXAMPLE=1\n")
	writeFile("secrets/db.yaml", "password: secret\n")
	writeFile("locked/schema.sql", "CREATE TABLE t(id INT);\n")
	writeFile("app.token", "tok_live_123\n")
	dotEnvPath := filepath.Join(wsDir, ".env")

	// Try creating a symlink inside an allowlisted directory pointing to blocked .env.
	symlinkCreated := os.Symlink(dotEnvPath, filepath.Join(wsDir, "allowed-dir", "link-to-env")) == nil

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:   wsDir,
		TrustMode: true,
		PathGuard: PathGuardConfig{
			ProtectedPaths:      []string{"secrets/", "*.token"},
			ProtectedWritePaths: []string{"locked/**"},
			AllowedPaths:        []string{".env.local", "allowed-dir/**"},
		},
	})
	defer cleanup()
	ctx := context.Background()

	// 1. .env is still blocked; .env.example and explicitly allowlisted .env.local succeed.
	if res, err := sess.Submit(ctx, mode.Request{Code: `await require("fs").read(".env")`}); err == nil || !strings.Contains(res.Error.Message, "builtin:dotenv") {
		t.Fatalf("expected builtin:dotenv block for .env, got res=%+v err=%v", res, err)
	}
	rOK, err := sess.Submit(ctx, mode.Request{
		Code: `({
			ex: (await require("fs").read(".env.example")).content.trim(),
			local: (await require("fs").read(".env.local")).content.trim(),
			lockedRead: (await require("fs").read("locked/schema.sql")).content.trim(),
		})`,
	})
	if err != nil {
		t.Fatalf("allowed reads failed: %v (res=%+v)", err, rOK)
	}
	wantOK := map[string]any{
		"ex":         "EXAMPLE=1",
		"local":      "ALLOW_ME=ok",
		"lockedRead": "CREATE TABLE t(id INT);",
	}
	if !reflect.DeepEqual(rOK.Value, wantOK) {
		t.Fatalf("allowed reads = %#v, want %#v", rOK.Value, wantOK)
	}

	// 2. Custom ProtectedPaths block read & write with exact rule name.
	for _, tc := range []struct {
		code     string
		wantRule string
	}{
		{`await require("fs").read("secrets/db.yaml")`, "custom:protected-path:secrets/"},
		{`await require("fs").write("secrets/new.yaml", "x")`, "custom:protected-path:secrets/"},
		{`await require("fs").read("app.token")`, "custom:protected-path:*.token"},
		{`await require("fs").write("locked/schema.sql", "DROP TABLE t;")`, "custom:protected-write:locked/**"},
		{`await require("fs").edit("locked/schema.sql", "INT", "BIGINT")`, "custom:protected-write:locked/**"},
		{`await require("fs").remove("locked/schema.sql")`, "custom:protected-write:locked/**"},
	} {
		res, err := sess.Submit(ctx, mode.Request{Code: tc.code})
		if err == nil || res.Error == nil {
			t.Fatalf("expected error for %s", tc.code)
		}
		if !strings.Contains(res.Error.Message, tc.wantRule) {
			t.Fatalf("error for %s = %q, want rule %q", tc.code, res.Error.Message, tc.wantRule)
		}
	}

	// 3. Recursive fs.grep (with and without noIgnore) skips protected files (.env, secrets/db.yaml, app.token) without leaking secrets.
	for _, code := range []string{
		`await require("fs").grep("secret", { caseInsensitive: true })`,
		`await require("fs").grep("secret", { caseInsensitive: true, noIgnore: true })`,
	} {
		rGrep, err := sess.Submit(ctx, mode.Request{Code: code})
		if err != nil {
			t.Fatalf("fs.grep (%s) failed: %v (res=%+v)", code, err, rGrep)
		}
		resMap, ok := rGrep.Value.(map[string]any)
		if !ok {
			t.Fatalf("fs.grep (%s) expected object result, got %#v", code, rGrep.Value)
		}
		if matches := resMap["matches"].([]any); len(matches) != 0 {
			t.Fatalf("fs.grep (%s) leaked protected file content: %#v", code, matches)
		}
	}

	// 4. Symlink inside allowlisted directory pointing to .env MUST STILL be blocked!
	if symlinkCreated {
		res, err := sess.Submit(ctx, mode.Request{Code: `await require("fs").read("allowed-dir/link-to-env")`})
		if err == nil || res.Error == nil || !strings.Contains(res.Error.Message, "builtin:dotenv") {
			t.Fatalf("symlink inside allowlisted dir bypassed builtin:dotenv! res=%+v err=%v", res, err)
		}
	}
}

func TestDefaultUnconfinedAllowsCrossDirWhileStillEnforcingGuardrails(t *testing.T) {
	parent := t.TempDir()
	wsDir := filepath.Join(parent, "ws-a")
	otherDir := filepath.Join(parent, "other-repo")
	fakeHome := filepath.Join(parent, "fake-home")
	for _, d := range []string{wsDir, otherDir, filepath.Join(otherDir, ".git"), filepath.Join(fakeHome, ".ssh"), filepath.Join(fakeHome, ".doro")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(otherDir, "notes.txt"), []byte("cross-dir ok\n"), 0o600); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(otherDir, ".env"), []byte("OTHER_SECRET=xyz\n"), 0o600); err != nil {
		t.Fatalf("write other .env: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".ssh", "id_rsa"), []byte("PRIVATE KEY"), 0o600); err != nil {
		t.Fatalf("write id_rsa: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fakeHome, ".doro", "config.json"), []byte(`{"api_key":"sk-home"}`), 0o600); err != nil {
		t.Fatalf("write home config: %v", err)
	}

	// Default ConfineWorkDir=false allows cross-directory reads/writes to normal files
	// while still enforcing sensitive-path guardrails.
	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:   wsDir,
		TrustMode: true,
		PathGuard: PathGuardConfig{HomeDir: fakeHome},
	})
	defer cleanup()
	ctx := context.Background()

	rCross, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			const rel = await fs.read("../other-repo/notes.txt");
			const abs = await fs.read(inputs.otherNotes);
			await fs.write(inputs.otherOut, "written cross-dir");
			const readBack = await fs.read(inputs.otherOut);
			({ rel: rel.content.trim(), abs: abs.content.trim(), out: readBack.content })
		`,
		Inputs: map[string]any{
			"otherNotes": filepath.Join(otherDir, "notes.txt"),
			"otherOut":   filepath.Join(otherDir, "created.txt"),
		},
	})
	if err != nil {
		t.Fatalf("unconfined cross-dir access failed: %v (res=%+v)", err, rCross)
	}
	want := map[string]any{
		"rel": "cross-dir ok",
		"abs": "cross-dir ok",
		"out": "written cross-dir",
	}
	if !reflect.DeepEqual(rCross.Value, want) {
		t.Fatalf("cross-dir result = %#v, want %#v", rCross.Value, want)
	}

	// Sensitive paths outside workspace are STILL blocked!
	for _, tc := range []struct {
		code     string
		inputs   map[string]any
		wantRule string
	}{
		{`await require("fs").read("../other-repo/.env")`, nil, "builtin:dotenv"},
		{`await require("fs").read("~/.ssh/id_rsa")`, nil, "builtin:ssh-credentials"},
		{`await require("fs").read("~/.doro/config.json")`, nil, "builtin:doro-config"},
		{`await require("fs").write(inputs.gitCfg, "evil")`, map[string]any{"gitCfg": filepath.Join(otherDir, ".git", "config")}, "builtin:git-internals"},
	} {
		res, err := sess.Submit(ctx, mode.Request{Code: tc.code, Inputs: tc.inputs})
		if err == nil || res.Error == nil || !strings.Contains(res.Error.Message, tc.wantRule) {
			t.Fatalf("expected %s block for %s, got res=%+v err=%v", tc.wantRule, tc.code, res, err)
		}
	}
}

func makeDirLink(link, target string) error {
	if runtime.GOOS == "windows" {
		cmd := exec.Command("cmd", "/C", "mklink", "/J", link, target)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %s", err, string(out))
		}
		return nil
	}
	return os.Symlink(target, link)
}

func TestReadCWDConcurrentAndRetarget(t *testing.T) {
	root := t.TempDir()
	first, second := filepath.Join(root, "alpha"), filepath.Join(root, "beta")
	link := filepath.Join(root, "current")
	for _, dir := range []string{first, second} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tag"), []byte(filepath.Base(dir)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	w, err := newWorkspace(ApplyOptions{WorkDir: root, ConfineWorkDir: true})
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, dir, want string) {
		t.Helper()
		got, err := w.fsRead(WithCWD(t.Context(), dir), []any{"tag"})
		if err != nil || got.(map[string]any)["content"] != want {
			t.Errorf("dir=%s: %v, %v, want %q", dir, got, err, want)
		}
	}
	t.Run("concurrent", func(t *testing.T) {
		var wg sync.WaitGroup
		for range 16 {
			for _, dir := range []string{first, second} {
				wg.Go(func() { check(t, dir, filepath.Base(dir)) })
			}
		}
		wg.Wait()
	})
	t.Run("retarget", func(t *testing.T) {
		if err := makeDirLink(link, first); err != nil {
			t.Skipf("cannot create a directory link: %v", err)
		}
		check(t, link, "alpha")
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := makeDirLink(link, second); err != nil {
			t.Fatal(err)
		}
		check(t, link, "beta")
	})
}

func TestMultiWorkspaceConfineWorkDirWithSymlinksAndJunctions(t *testing.T) {
	parent := t.TempDir()
	wsA := filepath.Join(parent, "ws-a")
	wsB := filepath.Join(parent, "ws-b")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{wsA, wsB, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsA, "a.txt"), []byte("from-A"), 0o600); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsB, "b.txt"), []byte("from-B"), 0o600); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("OUTSIDE"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	// Create link from wsA -> wsB (inside union -> allowed) and wsA -> outside (outside union -> blocked).
	linkToB := filepath.Join(wsA, "link-to-b")
	linkToOutside := filepath.Join(wsA, "link-to-outside")
	linksReady := true
	if err := makeDirLink(linkToB, wsB); err != nil {
		linksReady = false
	}
	if err := makeDirLink(linkToOutside, outside); err != nil {
		linksReady = false
	}

	sess, cleanup := buildConfinedCodingSession(t, wsA, wsB)
	defer cleanup()
	ctx := context.Background()

	// Both wsA (relative) and wsB (absolute & sibling relative) are accessible!
	rUnion, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			const a = await fs.read("a.txt");
			const bAbs = await fs.read(inputs.bFile);
			const bRel = await fs.read("../ws-b/b.txt");
			await fs.write(inputs.bOut, "ok-in-B");
			const bOut = await fs.read(inputs.bOut);
			({ a: a.content, bAbs: bAbs.content, bRel: bRel.content, bOut: bOut.content })
		`,
		Inputs: map[string]any{
			"bFile": filepath.Join(wsB, "b.txt"),
			"bOut":  filepath.Join(wsB, "created.txt"),
		},
	})
	if err != nil {
		t.Fatalf("multi-workspace confined union access failed: %v (res=%+v)", err, rUnion)
	}
	want := map[string]any{
		"a":    "from-A",
		"bAbs": "from-B",
		"bRel": "from-B",
		"bOut": "ok-in-B",
	}
	if !reflect.DeepEqual(rUnion.Value, want) {
		t.Fatalf("union result = %#v, want %#v", rUnion.Value, want)
	}

	// Outside directory MUST be rejected without leaking host root paths.
	for _, tc := range []struct {
		code   string
		inputs map[string]any
	}{
		{`await require("fs").read("../outside/secret.txt")`, nil},
		{`await require("fs").read(inputs.outFile)`, map[string]any{"outFile": filepath.Join(outside, "secret.txt")}},
		{`await require("fs").remove(inputs.wsB)`, map[string]any{"wsB": wsB}},
	} {
		res, err := sess.Submit(ctx, mode.Request{Code: tc.code, Inputs: tc.inputs})
		if err == nil || res.Error == nil {
			t.Fatalf("expected confined rejection for %s", tc.code)
		}
		if strings.Contains(res.Error.Message, wsA) {
			t.Fatalf("error leaked wsA path: %q", res.Error.Message)
		}
	}

	if linksReady {
		// Link from wsA into wsB stays inside configured workspace union -> allowed!
		rLinkB, err := sess.Submit(ctx, mode.Request{Code: `(await require("fs").read("link-to-b/b.txt")).content`})
		if err != nil || rLinkB.Value != "from-B" {
			t.Fatalf("link into second configured workspace should succeed, got val=%#v err=%v", rLinkB.Value, err)
		}
		// Link from wsA into outside -> rejected without leaking parent path!
		resOut, err := sess.Submit(ctx, mode.Request{Code: `await require("fs").read("link-to-outside/secret.txt")`})
		if err == nil || resOut.Error == nil {
			t.Fatalf("escaping link/junction should be rejected")
		}
		if strings.Contains(resOut.Error.Message, parent) {
			t.Fatalf("escaping link error leaked host path: %q", resOut.Error.Message)
		}
	}
}

func TestCodingPresetWidenedSafetyValves(t *testing.T) {
	wsDir := t.TempDir()

	// Verify widened constants match #92 spec.
	if defaultReadMaxBytes != 4*1024*1024 || hardReadMaxBytes != 32*1024*1024 {
		t.Fatalf("fs.read limits = (%d, %d), want (4MiB, 32MiB)", defaultReadMaxBytes, hardReadMaxBytes)
	}
	if defaultListMaxEntries != 2000 || hardListMaxEntries != 50000 {
		t.Fatalf("fs.list limits = (%d, %d), want (2000, 50000)", defaultListMaxEntries, hardListMaxEntries)
	}
	if defaultGrepMaxMatches != 500 || maxGrepFileBytes != 16*1024*1024 {
		t.Fatalf("fs.grep limits = (%d, %d), want (500, 16MiB)", defaultGrepMaxMatches, maxGrepFileBytes)
	}
	if defaultExecMaxOutput < 4*1024*1024 || defaultExecMaxOutput > 8*1024*1024 || hardExecMaxOutput != 32*1024*1024 {
		t.Fatalf("exec output limits = (%d, %d), want (4-8MiB, 32MiB)", defaultExecMaxOutput, hardExecMaxOutput)
	}

	// 1. Multi-MB file (> old 768 KiB read cap and > old 2 MiB grep cap).
	bigPayload := strings.Repeat("alpha-line-payload\n", 140000) // ~2.66 MiB
	bigPayload += "NEEDLE_AT_END_OF_BIG_FILE\n"
	if err := os.WriteFile(filepath.Join(wsDir, "big.log"), []byte(bigPayload), 0o600); err != nil {
		t.Fatalf("write big.log: %v", err)
	}

	// 2. Directory with 600 files (> old 500 default list cap).
	manyDir := filepath.Join(wsDir, "many")
	if err := os.MkdirAll(manyDir, 0o755); err != nil {
		t.Fatalf("mkdir many: %v", err)
	}
	for i := 0; i < 600; i++ {
		if err := os.WriteFile(filepath.Join(manyDir, fmt.Sprintf("f-%04d.txt", i)), []byte("x"), 0o600); err != nil {
			t.Fatalf("write f-%04d: %v", i, err)
		}
	}

	// 3. File with 180 grep matches (> old 100 default grep cap).
	var matchLines strings.Builder
	for i := 0; i < 180; i++ {
		fmt.Fprintf(&matchLines, "MATCH_ITEM_%03d\n", i)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "matches.txt"), []byte(matchLines.String()), 0o600); err != nil {
		t.Fatalf("write matches.txt: %v", err)
	}

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:   wsDir,
		TrustMode: true,
	})
	defer cleanup()
	ctx := context.Background()

	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			const rd = await fs.read("big.log");
			const listed = await fs.list("many");
			const bigGrep = await fs.grep("NEEDLE_AT_END_OF_BIG_FILE", { path: "big.log" });
			const manyMatches = await fs.grep("MATCH_ITEM_", { path: "matches.txt" });
			({
				readBytes: rd.bytes,
				readTruncated: rd.truncated,
				listCount: listed.length,
				bigGrepCount: bigGrep.matches.length,
				manyMatchCount: manyMatches.matches.length,
			})
		`,
	})
	if err != nil {
		t.Fatalf("widened valves JS test failed: %v (res=%+v)", err, res)
	}
	m := res.Value.(map[string]any)
	if m["readBytes"] != int64(len(bigPayload)) || m["readTruncated"] != false {
		t.Fatalf("big.log read mismatch: got bytes=%v trunc=%v want bytes=%d trunc=false", m["readBytes"], m["readTruncated"], len(bigPayload))
	}
	if m["listCount"] != int64(600) {
		t.Fatalf("fs.list count = %v, want 600", m["listCount"])
	}
	if m["bigGrepCount"] != int64(1) {
		t.Fatalf("fs.grep on >2MiB file count = %v, want 1", m["bigGrepCount"])
	}
	if m["manyMatchCount"] != int64(180) {
		t.Fatalf("fs.grep default match count = %v, want 180", m["manyMatchCount"])
	}
}

func TestFsRemoveBlocksAncestorHomeAndProtectedDescendants(t *testing.T) {
	parent := t.TempDir()
	wsDir := filepath.Join(parent, "ws")
	sibling := filepath.Join(parent, "sibling")
	fakeHome := filepath.Join(parent, "home")
	for _, d := range []string{
		filepath.Join(wsDir, ".git"),
		filepath.Join(wsDir, "has-env"),
		filepath.Join(wsDir, "has-git", ".git"),
		filepath.Join(wsDir, "has-custom", "nested"),
		filepath.Join(wsDir, "clean-sub"),
		sibling,
		filepath.Join(fakeHome, ".ssh"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	mustWrite := func(p, content string) {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	mustWrite(filepath.Join(wsDir, ".env"), "ROOT_SECRET=1\n")
	mustWrite(filepath.Join(wsDir, ".git", "config"), "[core]\n")
	mustWrite(filepath.Join(wsDir, "has-env", ".env"), "SUB_SECRET=1\n")
	mustWrite(filepath.Join(wsDir, "has-env", "keep.txt"), "keep\n")
	mustWrite(filepath.Join(wsDir, "has-git", ".git", "HEAD"), "ref: refs/heads/main\n")
	mustWrite(filepath.Join(wsDir, "has-custom", "nested", "vault.secret"), "s\n")
	mustWrite(filepath.Join(wsDir, "clean-sub", "tmp.txt"), "delete me\n")
	mustWrite(filepath.Join(sibling, "other.txt"), "sibling\n")
	mustWrite(filepath.Join(fakeHome, ".ssh", "id_rsa"), "KEY\n")

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:   wsDir,
		TrustMode: true,
		PathGuard: PathGuardConfig{
			HomeDir:        fakeHome,
			ProtectedPaths: []string{"*.secret"},
		},
	})
	defer cleanup()
	ctx := context.Background()

	blocked := []struct {
		code     string
		wantRule string
	}{
		{`await require("fs").remove("..")`, "builtin:workspace-root"},
		{`await require("fs").remove("~")`, "builtin:home-dir"},
		{`await require("fs").remove("has-env")`, "builtin:dotenv"},
		{`await require("fs").remove("has-git")`, "builtin:git-internals"},
		{`await require("fs").remove("has-custom")`, "custom:protected-path:*.secret"},
	}
	for _, tc := range blocked {
		res, err := sess.Submit(ctx, mode.Request{Code: tc.code})
		if err == nil || res.Error == nil {
			t.Fatalf("expected error for %s, got res=%+v", tc.code, res)
		}
		if !strings.Contains(res.Error.Message, tc.wantRule) {
			t.Fatalf("error for %s = %q, want rule %q", tc.code, res.Error.Message, tc.wantRule)
		}
	}

	// Verify nothing in blocked directories or sibling repo was deleted.
	for _, intact := range []string{
		filepath.Join(wsDir, ".env"),
		filepath.Join(wsDir, ".git", "config"),
		filepath.Join(wsDir, "has-env", "keep.txt"),
		filepath.Join(wsDir, "has-git", ".git", "HEAD"),
		filepath.Join(wsDir, "has-custom", "nested", "vault.secret"),
		filepath.Join(sibling, "other.txt"),
		filepath.Join(fakeHome, ".ssh", "id_rsa"),
	} {
		if _, err := os.Stat(intact); err != nil {
			t.Fatalf("protected path %s was unexpectedly removed: %v", intact, err)
		}
	}

	// Clean directory with no protected descendants can still be removed.
	rOK, err := sess.Submit(ctx, mode.Request{Code: `(await require("fs").remove("clean-sub")).removed`})
	if err != nil || rOK.Value != true {
		t.Fatalf("expected clean-sub removal to succeed, got val=%#v err=%v", rOK.Value, err)
	}
}

func TestDanglingSymlinkWriteCannotBypassGuardrails(t *testing.T) {
	parent := t.TempDir()
	wsDir := filepath.Join(parent, "ws")
	fakeHome := filepath.Join(parent, "home")
	awsDir := filepath.Join(fakeHome, ".aws")
	gitHooksDir := filepath.Join(wsDir, ".git", "hooks")
	for _, d := range []string{wsDir, awsDir, gitHooksDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Create dangling symlinks to non-existent protected targets.
	awsTarget := filepath.Join(awsDir, "credentials")
	gitHookTarget := filepath.Join(gitHooksDir, "pre-commit")
	if err := os.Symlink(awsTarget, filepath.Join(wsDir, "notes.txt")); err != nil {
		t.Skipf("symlink creation unavailable on %s: %v", runtime.GOOS, err)
	}
	if err := os.Symlink(gitHookTarget, filepath.Join(wsDir, "hook.sh")); err != nil {
		t.Skipf("symlink creation unavailable on %s: %v", runtime.GOOS, err)
	}

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:   wsDir,
		TrustMode: true,
		PathGuard: PathGuardConfig{HomeDir: fakeHome},
	})
	defer cleanup()
	ctx := context.Background()

	for _, tc := range []struct {
		code     string
		target   string
		wantRule string
	}{
		{`await require("fs").write("notes.txt", "pwned")`, awsTarget, "builtin:aws-credentials"},
		{`await require("fs").write("hook.sh", "#!/bin/sh\necho pwned")`, gitHookTarget, "builtin:git-internals"},
	} {
		res, err := sess.Submit(ctx, mode.Request{Code: tc.code})
		if err == nil || res.Error == nil || !strings.Contains(res.Error.Message, tc.wantRule) {
			t.Fatalf("dangling symlink %s bypassed %s! res=%+v err=%v", tc.code, tc.wantRule, res, err)
		}
		if _, statErr := os.Stat(tc.target); !os.IsNotExist(statErr) {
			t.Fatalf("dangling symlink write created protected target %s!", tc.target)
		}
	}
}

func TestWindowsDriveRelativeNTFSStreamTrailingDotAndGlobDP(t *testing.T) {
	wsDir := t.TempDir()
	g, err := NewPathGuard([]string{wsDir}, false, PathGuardConfig{
		ProtectedPaths: []string{
			strings.Repeat("**/a/", 22) + "**/never_match",
		},
	})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	// 1. Drive-relative paths rejected in ResolvePath and caught in CheckOperation.
	for _, p := range []string{"C:.env", `C:.git\config`} {
		if _, _, err := g.ResolvePath(p, false); !errors.Is(err, ErrPathGuardDenied) {
			t.Errorf("ResolvePath(%q) = %v, want ErrPathGuardDenied", p, err)
		}
	}
	if err := g.CheckOperation(PathOpRead, "C:.env", "C:.env", "C:.env"); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:dotenv") {
		t.Fatalf("CheckOperation(C:.env) = %v, want builtin:dotenv", err)
	}
	if err := g.CheckOperation(PathOpWrite, `C:.git\config`, `C:.git\config`, `C:.git\config`); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:git-internals") {
		t.Fatalf("CheckOperation(C:.git\\config) = %v, want builtin:git-internals", err)
	}

	// 2. Windows NTFS ADS, trailing dots on sensitive files, workspace root, home dir, and OS system dirs caught.
	if _, _, err := g.ResolvePath(`C:\proj\.env::$DATA`, false); !errors.Is(err, ErrPathGuardDenied) {
		t.Fatalf("ResolvePath(NTFS ADS) = %v, want ErrPathGuardDenied", err)
	}
	for _, tc := range []struct {
		op       PathOp
		path     string
		wantRule string
	}{
		{PathOpWrite, `C:\proj\.env::$DATA`, "builtin:dotenv"},
		{PathOpWrite, `C:\proj\.env.`, "builtin:dotenv"},
		{PathOpWrite, `C:\proj\server.key.`, "builtin:private-key"},
		{PathOpWrite, `C:\proj\.git.\config`, "builtin:git-internals"},
		{PathOpWrite, `C:\Windows.\NewDir\x`, "builtin:system-dir"},
		{PathOpRemove, `C:\Program Files .\App`, "builtin:system-dir"},
	} {
		if err := g.CheckOperation(tc.op, tc.path, tc.path, tc.path); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), tc.wantRule) {
			t.Errorf("CheckOperation(%s, %q) = %v, want %s", tc.op, tc.path, err, tc.wantRule)
		}
	}

	// Trailing dot on workspace root or home dir MUST still be rejected by checkNotProtectedAncestor / ResolveLeafPath.
	if runtime.GOOS == "windows" {
		if _, _, err := g.ResolveLeafPath(wsDir + "."); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:workspace-root") {
			t.Fatalf("ResolveLeafPath(wsDir.) = %v, want builtin:workspace-root", err)
		}
	}
	winGuard, err := NewPathGuard([]string{wsDir}, false, PathGuardConfig{
		HomeDir:        `C:\Users\alice`,
		ProtectedPaths: []string{"/opt/*/secrets/"},
	})
	if err != nil {
		t.Fatalf("NewPathGuard winGuard: %v", err)
	}
	if err := winGuard.checkNotProtectedAncestor(`C:\Users\alice.`, `C:\Users\alice.`); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:home-dir") {
		t.Fatalf("checkNotProtectedAncestor(C:\\Users\\alice.) = %v, want builtin:home-dir", err)
	}
	// Wildcard absolute directory pattern must match descendants.
	if err := winGuard.CheckOperation(PathOpRead, "/opt/prod/secrets/db.yaml", "/opt/prod/secrets/db.yaml", "/opt/prod/secrets/db.yaml"); !errors.Is(err, ErrPathGuardDenied) {
		t.Fatalf("wildcard absolute dir pattern did not match: %v", err)
	}

	// 3. Repeated "**" glob pattern must complete in polynomial time (< 100ms), never hanging.
	deepPath := filepath.Join(wsDir, strings.Repeat("a/", 24)+"leaf.txt")
	start := time.Now()
	if err := g.CheckOperation(PathOpRead, deepPath, deepPath, "deep"); err != nil {
		t.Fatalf("unexpected deny on non-matching deep path: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("glob matching took too long (%v), possible backtracking regression", elapsed)
	}
}

func TestConfinedSentinelHostRedactionAndContextCWD(t *testing.T) {
	parent := t.TempDir()
	wsA := filepath.Join(parent, "ws-a")
	wsB := filepath.Join(parent, "ws-b")
	for _, d := range []string{wsA, wsB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsA, "same.txt"), []byte("in-A"), 0o600); err != nil {
		t.Fatalf("write wsA/same.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsB, "same.txt"), []byte("in-B"), 0o600); err != nil {
		t.Fatalf("write wsB/same.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsB, ".env"), []byte("SECRET=1"), 0o600); err != nil {
		t.Fatalf("write wsB/.env: %v", err)
	}

	g, err := NewPathGuard([]string{wsA, wsB}, true, PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	// 1. Confinement rejection wraps ErrPathGuardDenied.
	if _, _, err := g.ResolvePath("../outside.txt", false); !errors.Is(err, ErrPathGuardDenied) {
		t.Fatalf("confined ResolvePath escape err = %v, want ErrPathGuardDenied", err)
	}

	// 2. Display path for wsB in confined mode does NOT leak host parent prefix.
	absB, dispB, err := g.ResolvePath(filepath.Join(wsB, ".env"), false)
	if err != nil {
		t.Fatalf("ResolvePath(wsB/.env): %v", err)
	}
	if strings.Contains(dispB, parent) {
		t.Fatalf("confined displayPath leaked host prefix %q: %q", parent, dispB)
	}
	checkErr := g.CheckOperation(PathOpRead, "../ws-b/.env", absB, dispB)
	if !errors.Is(checkErr, ErrPathGuardDenied) || strings.Contains(checkErr.Error(), parent) {
		t.Fatalf("confined CheckOperation error = %v (must wrap ErrPathGuardDenied and not leak %q)", checkErr, parent)
	}

	// 3. Per-call WithCWD isolates relative resolution and returns cwd-relative displayPath,
	// and workspace[N]/... aliases round-trip cleanly in confined mode.
	absFromA, dispFromA, err := g.ResolvePathCtx(WithCWD(context.Background(), wsA), "same.txt", false)
	if err != nil {
		t.Fatalf("ResolvePathCtx(wsA): %v", err)
	}
	absFromB, dispFromB, err := g.ResolvePathCtx(WithCWD(context.Background(), wsB), "same.txt", false)
	if err != nil {
		t.Fatalf("ResolvePathCtx(wsB): %v", err)
	}
	if absFromA == absFromB {
		t.Fatalf("WithCWD failed to isolate sessions: both resolved to %q", absFromA)
	}
	if dispFromA != "same.txt" || dispFromB != "same.txt" {
		t.Fatalf("WithCWD displayPaths = (%q, %q), want (\"same.txt\", \"same.txt\")", dispFromA, dispFromB)
	}
	absAliasB, _, err := g.ResolvePath("workspace[1]/same.txt", false)
	if err != nil || absAliasB != absFromB {
		t.Fatalf("workspace[1]/same.txt resolved to (%q, %v), want %q", absAliasB, err, absFromB)
	}

	// 4. Cleaning ".." in rawPath avoids false positive on ".git/../same.txt".
	if err := g.CheckOperation(PathOpWrite, ".git/../same.txt", filepath.Join(wsA, "same.txt"), "same.txt"); err != nil {
		t.Fatalf(".git/../same.txt should not trigger builtin:git-internals, got: %v", err)
	}

	// 5. On Windows, root-relative "\Windows\win.ini" anchors to drive root and hits builtin:system-dir.
	if runtime.GOOS == "windows" {
		gUnconfined, err := NewPathGuard([]string{wsA}, false, PathGuardConfig{})
		if err != nil {
			t.Fatalf("NewPathGuard unconfined: %v", err)
		}
		absWin, dispWin, err := gUnconfined.ResolvePath(`\Windows\win.ini`, false)
		if err != nil {
			t.Fatalf("ResolvePath(\\Windows\\win.ini): %v", err)
		}
		if err := gUnconfined.CheckOperation(PathOpWrite, `\Windows\win.ini`, absWin, dispWin); !errors.Is(err, ErrPathGuardDenied) || !strings.Contains(err.Error(), "builtin:system-dir") {
			t.Fatalf("expected builtin:system-dir for \\Windows\\win.ini, got abs=%q err=%v", absWin, err)
		}
	}
}

func TestFsReadGrepRedactsActiveSecretAndFsListHidesSensitiveFiles(t *testing.T) {
	wsDir := t.TempDir()
	const activeSecret = "sk-active-file-secret-4242"
	if err := os.WriteFile(filepath.Join(wsDir, "notes.txt"), []byte("line1\nkey="+activeSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "tls.key"), []byte("PRIVATE"), 0o600); err != nil {
		t.Fatalf("write tls.key: %v", err)
	}

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{activeSecret},
	})
	defer cleanup()
	ctx := context.Background()

	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fs = require("fs");
			const rd = await fs.read("notes.txt");
			const gr = await fs.grep("key=");
			const ls = await fs.list(".", { includeHidden: true });
			const lsRec = await fs.list(".", { recursive: true, includeHidden: true });
			({
				content: rd.content,
				bytes: rd.bytes,
				grepText: gr.matches[0].text,
				lsNames: ls.map(e => e.name),
				lsRecNames: lsRec.map(e => e.name),
			})
		`,
	})
	if err != nil {
		t.Fatalf("fs secret/list check failed: %v (res=%+v)", err, res)
	}
	m := res.Value.(map[string]any)
	wantContent := "line1\nkey=***\n"
	if m["content"] != wantContent || m["bytes"] != int64(len(wantContent)) {
		t.Fatalf("fs.read did not redact active secret: content=%q bytes=%v", m["content"], m["bytes"])
	}
	if m["grepText"] != "key=***" {
		t.Fatalf("fs.grep did not redact active secret: %q", m["grepText"])
	}
	for _, field := range []string{"lsNames", "lsRecNames"} {
		for _, item := range m[field].([]any) {
			name := item.(string)
			if name == ".env" || name == "tls.key" {
				t.Fatalf("fs.list (%s) exposed sensitive file %q", field, name)
			}
		}
	}
}

func TestPathGuard_MargoPR112Regressions(t *testing.T) {
	ws := t.TempDir()
	otherHome := t.TempDir()
	otherCfg := t.TempDir()

	// 1. IsSensitiveForTraversal parity with CheckOperation across UNC, tilde, and ".." paths.
	gUNC, err := NewPathGuard([]string{ws}, false, PathGuardConfig{
		HomeDir:        otherHome,
		UserConfigDir:  otherCfg,
		ProtectedPaths: []string{"//server/share/secrets/sub/", "/server/share/secrets/sub/"},
	})
	if err != nil {
		t.Fatalf("NewPathGuard UNC: %v", err)
	}
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"//server/share/secrets/sub/token.txt", true},
		{"//server/share/public/readme.txt", false},
		{"~/.ssh/id_rsa", true},
		{filepath.Join(ws, "a", "..", ".env"), true},
	} {
		gotTrav := gUNC.IsSensitiveForTraversal(tc.path)
		gotDirect := gUNC.CheckOperation(PathOpRead, tc.path, tc.path, tc.path) != nil
		if gotTrav != gotDirect || gotTrav != tc.want {
			t.Fatalf("path %q: IsSensitiveForTraversal=%v, CheckOperationBlocked=%v, want=%v", tc.path, gotTrav, gotDirect, tc.want)
		}
	}

	// 2. EqualFold parity for config.j\u017fon (U+017F long s) vs builtin:doro-config.
	gCfg, err := NewPathGuard([]string{ws}, false, PathGuardConfig{
		HomeDir:       otherHome,
		UserConfigDir: otherCfg,
	})
	if err != nil {
		t.Fatalf("NewPathGuard cfg: %v", err)
	}
	longSTarget := filepath.ToSlash(otherHome) + "/.doro/config.j\u017fon"
	if err := gCfg.CheckOperation(PathOpRead, longSTarget, longSTarget, longSTarget); err == nil {
		t.Fatalf("expected builtin:doro-config to block EqualFold variant %q", longSTarget)
	}

	// 3. Root-level .config/doro/config.json without leading segment must not be falsely blocked.
	for _, rootPath := range []string{
		"C:/.config/doro/config.json",
		"C:/appdata/roaming/doro/config.json",
		"C:/library/Application Support/doro/config.json",
	} {
		if err := gCfg.CheckOperation(PathOpRead, rootPath, rootPath, rootPath); err != nil {
			t.Fatalf("root-level path %q should not trigger builtin:doro-config: %v", rootPath, err)
		}
	}

	// 4. AllowedPaths relSegs caching must stay isolated across fold=false vs fold=true patterns.
	gFold, err := NewPathGuard([]string{ws}, false, PathGuardConfig{
		HomeDir:       otherHome,
		UserConfigDir: otherCfg,
		AllowedPaths:  []string{"nomatch/z", "C:f*/.env"},
	})
	if err != nil {
		t.Fatalf("NewPathGuard fold: %v", err)
	}
	foldTarget := gFold.PrimaryRoot() + "/C:C:foo/.env"
	if err := gFold.CheckOperation(PathOpRead, foldTarget, foldTarget, foldTarget); err == nil {
		t.Fatalf("mixed fold AllowedPaths must not allow %q past builtin:dotenv", foldTarget)
	}
}

func TestPathGuardDotDoroJSONAndColdSessionArchives(t *testing.T) {
	parent := t.TempDir()
	wsDir := filepath.Join(parent, "ws")
	fakeHome := filepath.Join(parent, "home")
	sessionsDir := filepath.Join(fakeHome, ".doro", "sessions", "ws_abc")
	for _, d := range []string{
		filepath.Join(wsDir, "sub"),
		filepath.Join(wsDir, "allowed-dir"),
		sessionsDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	mustWrite := func(p, content string) {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	mustWrite(filepath.Join(wsDir, ".doro.json"), `{"model":"DORO_CFG_SECRET"}`)
	mustWrite(filepath.Join(wsDir, "sub", ".doro.json"), `{"model":"SUB_DORO_CFG_SECRET"}`)
	mustWrite(filepath.Join(wsDir, ".doro.example.json"), `{"model":"example-ok"}`)
	mustWrite(filepath.Join(wsDir, ".doro.sample.json"), `{"model":"sample-ok"}`)
	mustWrite(filepath.Join(wsDir, ".doro.template.json"), `{"model":"template-ok"}`)
	mustWrite(filepath.Join(wsDir, ".doro.json.example"), `{"model":"json-example-ok"}`)
	mustWrite(filepath.Join(sessionsDir, "main.json"), `{"archive":"ARCHIVE_SECRET"}`)
	mustWrite(filepath.Join(fakeHome, ".doro", "notes.txt"), "public-note\n")

	linkDotDoro := os.Symlink(filepath.Join(wsDir, ".doro.json"), filepath.Join(wsDir, "allowed-dir", "link-doro")) == nil
	linkArchive := os.Symlink(filepath.Join(sessionsDir, "main.json"), filepath.Join(wsDir, "allowed-dir", "link-archive")) == nil

	// 1. Default unconfined mode: .doro.json and ~/.doro/sessions/ are protected across all ops,
	// while explicit templates and ordinary files remain accessible.
	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:   wsDir,
		TrustMode: true,
		PathGuard: PathGuardConfig{
			HomeDir:      fakeHome,
			AllowedPaths: []string{"allowed-dir/**"},
		},
	})
	defer cleanup()
	ctx := context.Background()

	blocked := []struct {
		code     string
		wantRule string
	}{
		{`await require("fs").read(".doro.json")`, "builtin:doro-config"},
		{`await require("fs").write(".doro.json", "{}")`, "builtin:doro-config"},
		{`await require("fs").edit(".doro.json", "DORO", "X")`, "builtin:doro-config"},
		{`await require("fs").remove(".doro.json")`, "builtin:doro-config"},
		{`await require("fs").read("sub/.doro.json")`, "builtin:doro-config"},
		{`await require("fs").remove("sub")`, "builtin:doro-config"},
		{`await require("fs").read("~/.doro/sessions/ws_abc/main.json")`, "builtin:doro-sessions"},
		{`await require("fs").write("~/.doro/sessions/ws_abc/new.json", "{}")`, "builtin:doro-sessions"},
		{`await require("fs").edit("~/.doro/sessions/ws_abc/main.json", "ARCHIVE", "X")`, "builtin:doro-sessions"},
		{`await require("fs").remove("~/.doro/sessions/ws_abc/main.json")`, "builtin:doro-sessions"},
		{`await require("fs").list("~/.doro/sessions")`, "builtin:doro-sessions"},
		{`await require("fs").grep("ARCHIVE_SECRET", { path: "~/.doro/sessions" })`, "builtin:doro-sessions"},
	}
	for _, tc := range blocked {
		res, err := sess.Submit(ctx, mode.Request{Code: tc.code})
		if err == nil || res.Error == nil || !strings.Contains(res.Error.Message, tc.wantRule) {
			t.Fatalf("expected %s for %s, got res=%+v err=%v", tc.wantRule, tc.code, res, err)
		}
	}

	// Explicit templates and non-sensitive ~/.doro/notes.txt MUST succeed.
	rTemplates, err := sess.Submit(ctx, mode.Request{
		Code: `({
			ex: (await require("fs").read(".doro.example.json")).content,
			sample: (await require("fs").read(".doro.sample.json")).content,
			tmpl: (await require("fs").read(".doro.template.json")).content,
			jsonEx: (await require("fs").read(".doro.json.example")).content,
			note: (await require("fs").read("~/.doro/notes.txt")).content.trim(),
		})`,
	})
	if err != nil {
		t.Fatalf("templates/notes read failed: %v (res=%+v)", err, rTemplates)
	}
	tm := rTemplates.Value.(map[string]any)
	if !strings.Contains(tm["ex"].(string), "example-ok") ||
		!strings.Contains(tm["sample"].(string), "sample-ok") ||
		!strings.Contains(tm["tmpl"].(string), "template-ok") ||
		!strings.Contains(tm["jsonEx"].(string), "json-example-ok") ||
		tm["note"].(string) != "public-note" {
		t.Fatalf("unexpected template/note reads: %#v", tm)
	}

	// Recursive fs.grep (including noIgnore:true) must skip .doro.json and ~/.doro/sessions/.
	for _, tc := range []struct {
		code string
		desc string
	}{
		{`await require("fs").grep("DORO_CFG_SECRET", { noIgnore: true })`, "workspace .doro.json"},
		{`await require("fs").grep("ARCHIVE_SECRET", { path: "~/.doro", noIgnore: true })`, "home ~/.doro/sessions"},
	} {
		rGrep, err := sess.Submit(ctx, mode.Request{Code: tc.code})
		if err != nil {
			t.Fatalf("fs.grep (%s) failed: %v", tc.desc, err)
		}
		if matches := rGrep.Value.(map[string]any)["matches"].([]any); len(matches) != 0 {
			t.Fatalf("fs.grep (%s) leaked protected contents: %#v", tc.desc, matches)
		}
	}

	// Symlinks inside an allowlisted directory pointing to .doro.json or ~/.doro/sessions/ MUST remain blocked.
	if linkDotDoro {
		res, err := sess.Submit(ctx, mode.Request{Code: `await require("fs").read("allowed-dir/link-doro")`})
		if err == nil || res.Error == nil || !strings.Contains(res.Error.Message, "builtin:doro-config") {
			t.Fatalf("symlink inside allowlisted dir bypassed builtin:doro-config: res=%+v err=%v", res, err)
		}
	}
	if linkArchive {
		res, err := sess.Submit(ctx, mode.Request{Code: `await require("fs").read("allowed-dir/link-archive")`})
		if err == nil || res.Error == nil || !strings.Contains(res.Error.Message, "builtin:doro-sessions") {
			t.Fatalf("symlink inside allowlisted dir bypassed builtin:doro-sessions: res=%+v err=%v", res, err)
		}
	}

	// 2. Explicit AllowedPaths overrides both builtin:doro-config and builtin:doro-sessions.
	sessAllowed, cleanupAllowed := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:   wsDir,
		TrustMode: true,
		PathGuard: PathGuardConfig{
			HomeDir:      fakeHome,
			AllowedPaths: []string{".doro.json", "~/.doro/sessions/**"},
		},
	})
	defer cleanupAllowed()

	rAllow, err := sessAllowed.Submit(ctx, mode.Request{
		Code: `({
			cfg: (await require("fs").read(".doro.json")).content,
			arch: (await require("fs").read("~/.doro/sessions/ws_abc/main.json")).content,
		})`,
	})
	if err != nil {
		t.Fatalf("AllowedPaths override failed: %v (res=%+v)", err, rAllow)
	}
	am := rAllow.Value.(map[string]any)
	if !strings.Contains(am["cfg"].(string), "DORO_CFG_SECRET") || !strings.Contains(am["arch"].(string), "ARCHIVE_SECRET") {
		t.Fatalf("unexpected AllowedPaths override results: %#v", am)
	}
}

type fakeDirEntry struct {
	name string
	typ  fs.FileMode
}

func (e fakeDirEntry) Name() string               { return e.name }
func (e fakeDirEntry) IsDir() bool                { return e.typ.IsDir() }
func (e fakeDirEntry) Type() fs.FileMode          { return e.typ }
func (e fakeDirEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrInvalid }

func findDirEntry(t *testing.T, dir, name string) fs.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	for _, e := range entries {
		if e.Name() == name {
			return e
		}
	}
	t.Fatalf("entry %q not found in %q", name, dir)
	return nil
}

func TestPathGuardEntryAllowed(t *testing.T) {
	parent := t.TempDir()
	wsDir := filepath.Join(parent, "workspace")
	nestedDir := filepath.Join(wsDir, "sub", "nested")
	outsideDir := filepath.Join(parent, "outside")
	for _, d := range []string{nestedDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

	gConfined, err := NewPathGuard([]string{wsDir}, true, PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard(confined): %v", err)
	}
	gUnconfined, err := NewPathGuard([]string{wsDir}, false, PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard(unconfined): %v", err)
	}

	root := gConfined.PrimaryRoot()
	canonSub := filepath.Join(root, "sub")
	canonNested := filepath.Join(canonSub, "nested")
	canonOutside := filepath.Join(filepath.Dir(root), "outside")

	// 1. Regular subdirectories inside root pass without triggering link resolution.
	subEntry := findDirEntry(t, root, "sub")
	nestedEntry := findDirEntry(t, canonSub, "nested")
	if !gConfined.EntryAllowed(canonSub, subEntry) {
		t.Fatalf("confined EntryAllowed rejected regular subdir %q", canonSub)
	}
	if !gConfined.EntryAllowed(canonNested, nestedEntry) {
		t.Fatalf("confined EntryAllowed rejected nested regular subdir %q", canonNested)
	}
	if !gUnconfined.EntryAllowed(canonNested, nestedEntry) {
		t.Fatalf("unconfined EntryAllowed rejected nested regular subdir %q", canonNested)
	}
	// A NUL-containing regular dir path under root still passes because regular dirs skip Lstat.
	badProbePath := filepath.Join(root, "bad\x00name")
	if !gConfined.EntryAllowed(badProbePath, fakeDirEntry{name: "bad\x00name", typ: fs.ModeDir}) {
		t.Fatalf("expected regular dir entry to skip filesystem link resolution")
	}

	// 2. Regular directory outside root is rejected when confined, allowed when unconfined.
	outsideEntry := findDirEntry(t, filepath.Dir(root), "outside")
	if gConfined.EntryAllowed(canonOutside, outsideEntry) {
		t.Fatalf("confined EntryAllowed allowed outside dir %q", canonOutside)
	}
	if !gUnconfined.EntryAllowed(canonOutside, outsideEntry) {
		t.Fatalf("unconfined EntryAllowed rejected outside dir %q", canonOutside)
	}

	// 3. Symlinks: in-root allowed, escaping rejected when confined.
	inRootLink := filepath.Join(root, "link-in-root")
	escapeLink := filepath.Join(root, "link-escape")
	if err := os.Symlink(canonNested, inRootLink); err == nil {
		if err := os.Symlink(canonOutside, escapeLink); err != nil {
			t.Fatalf("symlink escape: %v", err)
		}
		inRootEntry := findDirEntry(t, root, "link-in-root")
		escapeEntry := findDirEntry(t, root, "link-escape")

		if !gConfined.EntryAllowed(inRootLink, inRootEntry) {
			t.Fatalf("confined EntryAllowed rejected in-root symlink %q", inRootLink)
		}
		if gConfined.EntryAllowed(escapeLink, escapeEntry) {
			t.Fatalf("confined EntryAllowed allowed escaping symlink %q", escapeLink)
		}
		if !gUnconfined.EntryAllowed(escapeLink, escapeEntry) {
			t.Fatalf("unconfined EntryAllowed rejected non-sensitive symlink %q", escapeLink)
		}

		// 4. Irregular reparse point mode (used for Windows NTFS junctions) always
		// triggers link resolution: escaping returns false, in-root returns true.
		if gConfined.EntryAllowed(escapeLink, fakeDirEntry{name: "link-escape", typ: fs.ModeIrregular}) {
			t.Fatalf("confined EntryAllowed allowed escaping ModeIrregular entry")
		}
		if !gConfined.EntryAllowed(inRootLink, fakeDirEntry{name: "link-in-root", typ: fs.ModeIrregular}) {
			t.Fatalf("confined EntryAllowed rejected in-root ModeIrregular entry")
		}
	}

	// Even without symlink privileges, verify ModeIrregular probes the filesystem and rejects unresolvable entries.
	if gConfined.EntryAllowed(badProbePath, fakeDirEntry{name: "bad\x00name", typ: fs.ModeIrregular}) {
		t.Fatalf("confined EntryAllowed allowed unresolvable ModeIrregular entry")
	}

	// 5. Real Windows NTFS directory junctions via mklink /J.
	if runtime.GOOS == "windows" {
		inRootJunction := filepath.Join(root, "junction-in-root")
		escapeJunction := filepath.Join(root, "junction-escape")
		if out, err := exec.Command("cmd", "/C", "mklink", "/J", inRootJunction, canonNested).CombinedOutput(); err != nil {
			t.Skipf("mklink /J in-root failed: %v (%s)", err, string(out))
		}
		if out, err := exec.Command("cmd", "/C", "mklink", "/J", escapeJunction, canonOutside).CombinedOutput(); err != nil {
			t.Skipf("mklink /J escape failed: %v (%s)", err, string(out))
		}
		inRootJEntry := findDirEntry(t, root, "junction-in-root")
		escapeJEntry := findDirEntry(t, root, "junction-escape")
		if !gConfined.EntryAllowed(inRootJunction, inRootJEntry) {
			t.Fatalf("confined EntryAllowed rejected in-root NTFS junction")
		}
		if gConfined.EntryAllowed(escapeJunction, escapeJEntry) {
			t.Fatalf("confined EntryAllowed allowed escaping NTFS junction")
		}
	}
}

