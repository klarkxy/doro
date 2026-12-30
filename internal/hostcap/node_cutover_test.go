package hostcap

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestNodeFirstCutover_DefaultNodeFSAndHelpersAndConvergence(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "app.go"), []byte("package app\nconst Answer = 41\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("SECRET_TOKEN=super-secret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	built, err := Build(ctx, FullLocal(), ApplyOptions{
		WorkDir:        ws,
		ConfineWorkDir: true,
		TrustMode:      true,
		InitialEnv:     []string{"CUTOVER_VAR=ok"},
	}, nil)
	if err != nil {
		t.Fatalf("Build FullLocal: %v", err)
	}
	defer built.Close()

	sess, err := mode.New(built.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(ctx, sess, built.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}

	// 0. Before any user import, verify ZERO global fs / glob shadow pollution!
	preRes, err := sess.Submit(ctx, mode.Request{
		Code: `typeof globalThis.fs === "undefined" && typeof globalThis.glob === "undefined"`,
	})
	if err != nil || preRes.Status != mode.StatusCompleted || preRes.Value != true {
		t.Fatalf("expected no global fs/glob before import, got res=%+v err=%v", preRes, err)
	}

	// 1. Default Node-first runtime: node:fs / node:fs/promises + doro/edit + doro/grep + nodestdlib
	//    + workspace.{cd,pwd} <-> process.{chdir,cwd} convergence (and top-level `import fs` binds cleanly!).
	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			import fs from "node:fs";
			import fsp from "node:fs/promises";
			import path from "node:path";
			import { edit } from "doro/edit";
			import { grep } from "doro/grep";

			const noShadow = typeof globalThis.glob === "undefined";
			const singleInit = fs === require("fs") && fsp === fs.promises && fsp === require("fs/promises");
			await edit("app.go", { target: "Answer = 41", replacement: "Answer = 42" });
			const content = await fsp.readFile("app.go", "utf8");
			await fsp.writeFile(path.join("sub", "note.txt"), "needle-in-sub\n", "utf8");
			const g = await grep("needle-in-sub");

			// process.chdir <-> pwd() and cd() <-> process.cwd() converge on the same WindowState!
			process.chdir("sub");
			const pwdAfterChdir = pwd();
			const subRead = await fsp.readFile("note.txt", "utf8");
			cd("..");
			const cwdAfterCD = process.cwd().replace(/\\/g, "/");

			({
				noShadow,
				singleInit,
				edited: content.includes("Answer = 42"),
				grepCount: g.matches.length,
				pwdAfterChdir: pwdAfterChdir.endsWith("/sub"),
				subRead: subRead.trim(),
				cwdRestored: !cwdAfterCD.endsWith("/sub"),
				hasURL: typeof URL === "function" && new URL("https://example.com/a").pathname === "/a",
				noBrowserGlobals: typeof window === "undefined" && typeof self === "undefined",
				envOK: process.env.CUTOVER_VAR === "ok",
			})
		`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("Node-first turn failed: err=%v res=%+v", err, res)
	}
	m := res.Value.(map[string]any)
	for _, key := range []string{"noShadow", "singleInit", "edited", "pwdAfterChdir", "cwdRestored", "hasURL", "noBrowserGlobals", "envOK"} {
		if m[key] != true {
			t.Fatalf("check %q failed: %#v", key, m)
		}
	}
	if m["grepCount"] != int64(1) || m["subRead"] != "needle-in-sub" {
		t.Fatalf("unexpected grep/subRead results: %#v", m)
	}

	// Verify filediff.Tracker recorded both edits made through doro/edit & node:fs/promises!
	changes := built.WindowState.Tracker().ListChanges()
	if len(changes) != 2 {
		t.Fatalf("expected 2 tracked file changes in WindowState.Tracker, got %+v", changes)
	}

	// 2. Loud legacy fs.read("str") / fs.write("str", ...) collision guards AND rich MisuseHints!
	collisionRes, err := sess.Submit(ctx, mode.Request{
		Code: `
			const nodeFS = require("fs");
			const caught = {};
			for (const [name, fn] of [
				["read", () => nodeFS.read("app.go")],
				["write", () => nodeFS.write("app.go", "x")],
			]) {
				try {
					fn();
				} catch (e) {
					caught[name] = { code: e.code || "", msg: String(e.message || e) };
				}
			}
			caught
		`,
	})
	if err != nil || collisionRes.Status != mode.StatusCompleted {
		t.Fatalf("collision guard turn failed: err=%v res=%+v", err, collisionRes)
	}
	cm := collisionRes.Value.(map[string]any)
	readErr := cm["read"].(map[string]any)
	writeErr := cm["write"].(map[string]any)
	if !strings.Contains(readErr["msg"].(string), "fs.promises.readFile") {
		t.Fatalf("fs.read collision guard missing readFile hint: %#v", readErr)
	}
	if !strings.Contains(writeErr["msg"].(string), "fs.promises.writeFile") {
		t.Fatalf("fs.write collision guard missing writeFile hint: %#v", writeErr)
	}

	// Verify mode.MisuseHints fire on legacy fs.edit / fs.grep / fs.diff / fs.list / fs.remove!
	for _, tc := range []struct {
		code string
		want string
	}{
		{`require("fs").edit("app.go", "a", "b")`, `doro/edit`},
		{`require("fs").grep("Answer")`, `doro/grep`},
		{`require("fs").diff("app.go")`, `session.diff`},
		{`require("fs").list(".")`, `fs.promises.readdir`},
		{`require("fs").remove("app.go")`, `fs.promises.rm`},
	} {
		r, rErr := sess.Submit(ctx, mode.Request{Code: tc.code})
		if rErr == nil || r.Error == nil {
			t.Fatalf("%s expected runtime error with misuse hint, got res=%+v", tc.code, r)
		}
		if !strings.Contains(r.Error.Message, tc.want) {
			t.Fatalf("%s error %q missing misuse hint %q", tc.code, r.Error.Message, tc.want)
		}
	}
}

func TestNodeFirstCutover_CompatLegacyFSRollbackPath(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	built, err := Build(ctx, FullLocal(), ApplyOptions{
		WorkDir:        ws,
		ConfineWorkDir: true,
		TrustMode:      true,
		CompatLegacyFS: true,
	}, nil)
	if err != nil {
		t.Fatalf("Build CompatLegacyFS: %v", err)
	}
	defer built.Close()

	// BoundaryMetadata records CompatLegacyFS=true and BuiltinHostCapsForRegistry stays accurate!
	meta, ok := BoundaryMetadataForRegistry(built.Registry)
	if !ok || !meta.CompatLegacyFS || !meta.Caps.Equal(FullLocal()) {
		t.Fatalf("BoundaryMetadataForRegistry = (%+v, %t), want CompatLegacyFS=true FullLocal", meta, ok)
	}
	if caps, ok := BuiltinHostCapsForRegistry(built.Registry); !ok || !caps.Equal(FullLocal()) {
		t.Fatalf("BuiltinHostCapsForRegistry = (%s, %t), want FullLocal", caps, ok)
	}
	prot := ProtectedGlobalsForRegistry(built.Registry)
	for _, want := range []string{"fs", "glob", "cd", "pwd", "exec", "$", "process", "URL"} {
		if !slices.Contains(prot, want) {
			t.Fatalf("CompatLegacyFS ProtectedGlobalsForRegistry missing %q: %v", want, prot)
		}
	}

	sess, err := mode.New(built.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(ctx, sess, built.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}

	// Under CompatLegacyFS: true, legacy fs/glob globals work AND node:fs/promises + doro/edit + doro/grep + nodestdlib ALSO work!
	res, err := sess.Submit(ctx, mode.Request{
		Code: `
			const fsp = require("node:fs/promises");
			const path = require("node:path");
			const { edit } = require("doro/edit");
			const { grep } = require("doro/grep");

			const legacyRead = (await fs.read("hello.txt")).content;
			const globMatches = await glob("*.txt");
			await edit("hello.txt", { target: "v1", replacement: "v2" });
			const nodeRead = await fsp.readFile("hello.txt", "utf8");
			const g = await grep("v2");
			({
				hasLegacyGlobals: globalThis.fs === require("fs") && typeof globalThis.glob === "function",
				legacyRead: legacyRead.trim(),
				globMatches: globMatches.join(","),
				nodeRead: nodeRead.trim(),
				grepCount: g.matches.length,
				pathJoin: path.posix.join("a", "b"),
			})
		`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("CompatLegacyFS turn failed: err=%v res=%+v", err, res)
	}
	m := res.Value.(map[string]any)
	if m["hasLegacyGlobals"] != true || m["legacyRead"] != "v1" || m["globMatches"] != "hello.txt" ||
		m["nodeRead"] != "v2" || m["grepCount"] != int64(1) || m["pathJoin"] != "a/b" {
		t.Fatalf("unexpected CompatLegacyFS result: %#v", m)
	}
}
