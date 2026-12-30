package fsbackend

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/mode"
)

func newTestJSSession(t *testing.T, b *Backend) *mode.Session {
	t.Helper()
	reg := mode.NewStaticRegistry(nil)
	if err := RegisterNodeFSModules(reg, b); err != nil {
		t.Fatalf("RegisterNodeFSModules: %v", err)
	}
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func TestModule_NodeFSAndPromisesEndToEndAndCollisionGuards(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("hello node:fs"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "sub", "item.txt"), []byte("nested"), 0o600); err != nil {
		t.Fatal(err)
	}

	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, nil, nil)
	sess := newTestJSSession(t, b)

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const fs = require("fs");
			const fsp = require("fs/promises");

			// 1. fs.promises and fs/promises expose identical APIs.
			const samePromises = (fsp === fs.promises) && (typeof fsp.readFile === "function") && (typeof fs.readFileSync === "function");

			// 2. Promise readFile (UTF-8 string + raw binary Uint8Array/Buffer).
			const text = await fsp.readFile("hello.txt", "utf8");
			const rawBytes = await fsp.readFile("hello.txt");
			const isBytes = (rawBytes instanceof Uint8Array) && rawBytes.length === 13 && rawBytes[0] === 104;

			// 3. Stats & Dirent with all 7 is*() predicates.
			const st = await fsp.stat("hello.txt");
			const statChecks = st.isFile() && !st.isDirectory() && !st.isSymbolicLink() && !st.isBlockDevice() && !st.isCharacterDevice() && !st.isFIFO() && !st.isSocket() && st.size === 13;
			const ents = await fsp.readdir(".", { withFileTypes: true });
			const helloEnt = ents.find(e => e.name === "hello.txt");
			const subEnt = ents.find(e => e.name === "sub");
			const direntChecks = !!(helloEnt && helloEnt.isFile() && !helloEnt.isDirectory() && subEnt && subEnt.isDirectory() && !subEnt.isFile());

			// 4. Async callback API (node:fs.readFile).
			const cbText = await new Promise((resolve, reject) => {
				fs.readFile("hello.txt", "utf8", (err, val) => err ? reject(err) : resolve(val));
			});

			// 5. AsyncIterable fs.promises.glob.
			const globbed = [];
			for await (const m of fsp.glob("**/*.txt")) globbed.push(m);

			// 6. POSIX ENOENT error carries .code === "ENOENT" and .syscall.
			let enoentCode = "";
			try {
				await fsp.readFile("does_not_exist.txt", "utf8");
			} catch (e) {
				enoentCode = e.code;
			}

			// 7. Loud legacy collision diagnostics for fs.read("path") & fs.write("path", "x").
			let readCollision = null;
			try {
				fs.read("hello.txt");
			} catch (e) {
				readCollision = { code: e.code, msg: e.message };
			}
			let writeCollision = null;
			try {
				fs.write("hello.txt", "overwrite");
			} catch (e) {
				writeCollision = { code: e.code, msg: e.message };
			}

			// 8. Unsupported ops throw ERR_METHOD_NOT_IMPLEMENTED.
			let openCode = "";
			try {
				fs.open("hello.txt");
			} catch (e) {
				openCode = e.code;
			}
			let symlinkCode = "";
			try {
				await fsp.symlink("hello.txt", "link.txt");
			} catch (e) {
				symlinkCode = e.code;
			}

			// 9. Write binary & read back.
			await fsp.writeFile("bin.dat", new Uint8Array([1, 2, 3, 4]));
			const binBack = await fsp.readFile("bin.dat");
			const binOK = binBack.length === 4 && binBack[0] === 1 && binBack[3] === 4;

			({ samePromises, text, isBytes, statChecks, direntChecks, cbText, globbed, enoentCode, readCollision, writeCollision, openCode, symlinkCode, binOK })
		`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("JS test failed: err=%v res=%+v", err, res)
	}
	m, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %#v", res.Value)
	}
	if m["samePromises"] != true || m["text"] != "hello node:fs" || m["isBytes"] != true {
		t.Fatalf("basic read checks failed: %#v", m)
	}
	if m["statChecks"] != true || m["direntChecks"] != true || m["cbText"] != "hello node:fs" || m["binOK"] != true {
		t.Fatalf("stat/dirent/cb/bin checks failed: %#v", m)
	}
	if m["enoentCode"] != CodeENOENT {
		t.Fatalf("expected ENOENT, got %v", m["enoentCode"])
	}
	rc := m["readCollision"].(map[string]any)
	if rc["code"] != CodeInvalidArgType || !strings.Contains(rc["msg"].(string), "fs.promises.readFile") {
		t.Fatalf("unexpected fs.read collision diagnostic: %#v", rc)
	}
	wc := m["writeCollision"].(map[string]any)
	if wc["code"] != CodeInvalidArgType || !strings.Contains(wc["msg"].(string), "fs.promises.writeFile") {
		t.Fatalf("unexpected fs.write collision diagnostic: %#v", wc)
	}
	if m["openCode"] != CodeMethodNotImplemented || m["symlinkCode"] != CodeMethodNotImplemented {
		t.Fatalf("expected ERR_METHOD_NOT_IMPLEMENTED for open/symlink, got open=%v symlink=%v", m["openCode"], m["symlinkCode"])
	}
}

func TestModule_SyncApprovalErrorCodeInJS(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	eng := &approval.Engine{Mode: approval.ModeMutating}
	b, _ := newTestBackend(t, []string{ws}, true, capstate.FSReadWrite, eng, nil)
	sess := newTestJSSession(t, b)

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const fs = require("fs");
			const r = fs.readFileSync("a.txt", "utf8");
			let syncErrCode = "";
			try {
				fs.writeFileSync("b.txt", "blocked");
			} catch (e) {
				syncErrCode = e.code;
			}
			({ r, syncErrCode })
		`,
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("JS sync approval test failed: err=%v res=%+v", err, res)
	}
	m := res.Value.(map[string]any)
	if m["r"] != "ok" || m["syncErrCode"] != CodeSyncApprovalRequired {
		t.Fatalf("unexpected sync approval result: %#v", m)
	}
}
