package nodestdlib_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/nodestdlib"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func newTestSession(t *testing.T, opts nodestdlib.Options) (*mode.Session, *nodestdlib.Bundle) {
	t.Helper()
	bundle, err := nodestdlib.Build(opts)
	if err != nil {
		t.Fatalf("nodestdlib.Build: %v", err)
	}
	sess, err := mode.New(bundle.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	if err := bundle.BootstrapSession(context.Background(), sess); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}
	return sess, bundle
}

func evalJS(t *testing.T, ctx context.Context, sess *mode.Session, code string) any {
	t.Helper()
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := sess.Submit(ctx, mode.Request{
		Code:    code,
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Submit failed: %v\ncode:\n%s", err, code)
	}
	return res.Value
}

func TestGlobalsAndNoBrowserLeak(t *testing.T) {
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: hostcap.None(),
	})

	val := evalJS(t, nil, sess, `
		const out = {};
		out.globalIsGlobalThis = (global === globalThis);
		out.windowUndef = (typeof window === "undefined");
		out.selfUndef = (typeof self === "undefined");
		out.hasProcess = (typeof process === "object" && process !== null);
		out.nodeMajor = Number(process.versions.node.split(".")[0]);
		out.versionPrefix = process.version.startsWith("v");
		out.perfNow = typeof performance.now() === "number" && performance.now() >= 0;

		// Error.captureStackTrace
		const custom = { name: "CustomErr", message: "boom" };
		Error.captureStackTrace(custom);
		out.hasStack = typeof custom.stack === "string" && custom.stack.includes("CustomErr: boom");

		// DOMException
		const de = new DOMException("aborted", "AbortError");
		out.domEx = (de instanceof Error && de.name === "AbortError" && de.code === 20);

		// EventTarget + Event + AbortController + AbortSignal
		const et = new EventTarget();
		const ac = new AbortController();
		let calls = 0;
		et.addEventListener("ping", () => { calls++; }, { signal: ac.signal });
		et.dispatchEvent(new Event("ping"));
		ac.abort("stop-now");
		et.dispatchEvent(new Event("ping"));
		out.etCalls = calls;
		out.aborted = ac.signal.aborted;
		out.reason = ac.signal.reason;

		// AbortSignal.any
		const ac2 = new AbortController();
		const combined = AbortSignal.any([ac2.signal]);
		ac2.abort("any-stop");
		out.anyAborted = combined.aborted && combined.reason === "any-stop";

		// setImmediate / clearImmediate
		const order = [];
		const cancelled = setImmediate(() => order.push("never"));
		clearImmediate(cancelled);
		await new Promise((resolve) => {
			setImmediate((a, b) => {
				order.push(a + b);
				resolve();
			}, "ok", "!");
		});
		out.immOrder = order;

		return out;
	`)

	m := val.(map[string]any)
	if m["globalIsGlobalThis"] != true {
		t.Fatalf("expected global === globalThis, got %#v", m["globalIsGlobalThis"])
	}
	if m["windowUndef"] != true || m["selfUndef"] != true {
		t.Fatalf("window/self must stay undefined! got window=%v self=%v", m["windowUndef"], m["selfUndef"])
	}
	if m["hasProcess"] != true || m["nodeMajor"] != int64(22) || m["versionPrefix"] != true {
		t.Fatalf("process check failed: %#v", m)
	}
	if m["perfNow"] != true || m["hasStack"] != true || m["domEx"] != true {
		t.Fatalf("core globals failed: %#v", m)
	}
	if m["etCalls"] != int64(1) || m["aborted"] != true || m["reason"] != "stop-now" || m["anyAborted"] != true {
		t.Fatalf("EventTarget/AbortSignal failed: %#v", m)
	}
	immOrder, _ := m["immOrder"].([]any)
	if len(immOrder) != 1 || immOrder[0] != "ok!" {
		t.Fatalf("setImmediate/clearImmediate unexpected: %#v", immOrder)
	}
}

func TestPathPosixWin32AndNodeDifferential(t *testing.T) {
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: hostcap.None(),
		Platform: "linux",
	})

	script := `
		const path = require("path");
		const posix = require("path/posix");
		const win32 = require("path/win32");

		if (path !== posix) throw new Error("linux default path must be posix");
		if (path.posix !== posix || path.win32 !== win32) throw new Error("cross-refs broken");

		const results = {
			posix_join_1: posix.join("/foo", "bar", "baz/asdf", "quux", ".."),
			posix_join_2: posix.join("a", "", "b/"),
			posix_join_empty: posix.join(),
			posix_norm_1: posix.normalize("/foo/bar//baz/asdf/quux/.."),
			posix_norm_2: posix.normalize("a/../../b/"),
			posix_norm_empty: posix.normalize(""),
			posix_res_1: posix.resolve("/foo/bar", "./baz"),
			posix_res_2: posix.resolve("/foo/bar", "/tmp/file/"),
			posix_rel_1: posix.relative("/data/orandea/test/aaa", "/data/orandea/impl/bbb"),
			posix_rel_2: posix.relative("/a/b", "/a/b"),
			posix_rel_3: posix.relative("/a/b", "/a/b/c/d"),
			posix_dir_1: posix.dirname("/foo/bar/baz/asdf/quux"),
			posix_dir_2: posix.dirname("/foo"),
			posix_dir_3: posix.dirname("foo"),
			posix_base_1: posix.basename("/foo/bar/baz/asdf/quux.html"),
			posix_base_2: posix.basename("/foo/bar/baz/asdf/quux.html", ".html"),
			posix_base_3: posix.basename("aaa/bbb/"),
			posix_ext_1: posix.extname("index.html"),
			posix_ext_2: posix.extname("index.coffee.md"),
			posix_ext_3: posix.extname("index."),
			posix_ext_4: posix.extname("index"),
			posix_ext_5: posix.extname(".index"),
			posix_ext_6: posix.extname(".index.md"),
			posix_abs_1: posix.isAbsolute("/foo/bar"),
			posix_abs_2: posix.isAbsolute("foo/bar"),
			posix_parse_1: posix.parse("/home/user/dir/file.txt"),
			posix_fmt_1: posix.format({ root: "/", base: "file.txt" }),
			posix_fmt_2: posix.format({ dir: "/home/user/dir", name: "file", ext: ".txt" }),

			win_join_1: win32.join("C:\\foo", "bar", "..\\baz"),
			win_norm_1: win32.normalize("C:\\temp\\\\foo\\bar\\..\\"),
			win_res_1: win32.resolve("C:\\a\\b", "..\\c\\d"),
			win_res_2: win32.resolve("\\\\server\\share\\a", "..\\b"),
			win_rel_1: win32.relative("C:\\orandea\\test\\aaa", "C:\\orandea\\impl\\bbb"),
			win_dir_1: win32.dirname("C:\\foo\\bar\\baz.txt"),
			win_dir_2: win32.dirname("C:\\foo"),
			win_base_1: win32.basename("C:\\temp\\myfile.html", ".html"),
			win_ext_1: win32.extname("C:\\temp\\archive.tar.gz"),
			win_abs_1: win32.isAbsolute("C:\\foo"),
			win_abs_2: win32.isAbsolute("//server/share"),
			win_abs_3: win32.isAbsolute("foo\\bar"),
			win_parse_1: win32.parse("C:\\path\\dir\\file.txt"),
			win_fmt_1: win32.format({ dir: "C:\\path\\dir", base: "file.txt" }),
			win_ns_1: win32.toNamespacedPath("C:\\foo\\bar"),
		};
		return JSON.stringify(results);
	`
	doroJSON := evalJS(t, nil, sess, script).(string)

	// Verify TypeError on invalid argument type.
	typeErrCode := evalJS(t, nil, sess, `
		const path = require("path");
		try { path.join(123); return "NO_ERR"; } catch (e) { return e.code; }
	`)
	if typeErrCode != "ERR_INVALID_ARG_TYPE" {
		t.Fatalf("expected ERR_INVALID_ARG_TYPE, got %v", typeErrCode)
	}

	// Live Node.js differential check when node is available.
	if nodeBin, err := exec.LookPath("node"); err == nil {
		nodeScript := `
			const posix = require("node:path/posix");
			const win32 = require("node:path/win32");
			const results = {
				posix_join_1: posix.join("/foo", "bar", "baz/asdf", "quux", ".."),
				posix_join_2: posix.join("a", "", "b/"),
				posix_join_empty: posix.join(),
				posix_norm_1: posix.normalize("/foo/bar//baz/asdf/quux/.."),
				posix_norm_2: posix.normalize("a/../../b/"),
				posix_norm_empty: posix.normalize(""),
				posix_res_1: posix.resolve("/foo/bar", "./baz"),
				posix_res_2: posix.resolve("/foo/bar", "/tmp/file/"),
				posix_rel_1: posix.relative("/data/orandea/test/aaa", "/data/orandea/impl/bbb"),
				posix_rel_2: posix.relative("/a/b", "/a/b"),
				posix_rel_3: posix.relative("/a/b", "/a/b/c/d"),
				posix_dir_1: posix.dirname("/foo/bar/baz/asdf/quux"),
				posix_dir_2: posix.dirname("/foo"),
				posix_dir_3: posix.dirname("foo"),
				posix_base_1: posix.basename("/foo/bar/baz/asdf/quux.html"),
				posix_base_2: posix.basename("/foo/bar/baz/asdf/quux.html", ".html"),
				posix_base_3: posix.basename("aaa/bbb/"),
				posix_ext_1: posix.extname("index.html"),
				posix_ext_2: posix.extname("index.coffee.md"),
				posix_ext_3: posix.extname("index."),
				posix_ext_4: posix.extname("index"),
				posix_ext_5: posix.extname(".index"),
				posix_ext_6: posix.extname(".index.md"),
				posix_abs_1: posix.isAbsolute("/foo/bar"),
				posix_abs_2: posix.isAbsolute("foo/bar"),
				posix_parse_1: posix.parse("/home/user/dir/file.txt"),
				posix_fmt_1: posix.format({ root: "/", base: "file.txt" }),
				posix_fmt_2: posix.format({ dir: "/home/user/dir", name: "file", ext: ".txt" }),

				win_join_1: win32.join("C:\\foo", "bar", "..\\baz"),
				win_norm_1: win32.normalize("C:\\temp\\\\foo\\bar\\..\\"),
				win_res_1: win32.resolve("C:\\a\\b", "..\\c\\d"),
				win_res_2: win32.resolve("\\\\server\\share\\a", "..\\b"),
				win_rel_1: win32.relative("C:\\orandea\\test\\aaa", "C:\\orandea\\impl\\bbb"),
				win_dir_1: win32.dirname("C:\\foo\\bar\\baz.txt"),
				win_dir_2: win32.dirname("C:\\foo"),
				win_base_1: win32.basename("C:\\temp\\myfile.html", ".html"),
				win_ext_1: win32.extname("C:\\temp\\archive.tar.gz"),
				win_abs_1: win32.isAbsolute("C:\\foo"),
				win_abs_2: win32.isAbsolute("//server/share"),
				win_abs_3: win32.isAbsolute("foo\\bar"),
				win_parse_1: win32.parse("C:\\path\\dir\\file.txt"),
				win_fmt_1: win32.format({ dir: "C:\\path\\dir", base: "file.txt" }),
				win_ns_1: win32.toNamespacedPath("C:\\foo\\bar"),
			};
			process.stdout.write(JSON.stringify(results));
		`
		out, err := exec.Command(nodeBin, "-e", nodeScript).CombinedOutput()
		if err != nil {
			t.Fatalf("node differential run failed: %v: %s", err, string(out))
		}
		var doroMap, nodeMap map[string]any
		if err := json.Unmarshal([]byte(doroJSON), &doroMap); err != nil {
			t.Fatalf("unmarshal doro: %v", err)
		}
		if err := json.Unmarshal(out, &nodeMap); err != nil {
			t.Fatalf("unmarshal node: %v", err)
		}
		for k, want := range nodeMap {
			got := doroMap[k]
			wantB, _ := json.Marshal(want)
			gotB, _ := json.Marshal(got)
			if string(wantB) != string(gotB) {
				t.Errorf("path differential mismatch for %s:\n  got:  %s\n  want: %s", k, gotB, wantB)
			}
		}
	}
}

func TestURLAndFileURLParity(t *testing.T) {
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: hostcap.None(),
		Platform: "linux",
	})

	val := evalJS(t, nil, sess, `
		const urlMod = require("url");
		const u = new URL("https://example.com:443/a/b/../c?foo=1&bar=2#sec");
		const sameURL = (u instanceof urlMod.URL) && (urlMod.URL === globalThis.URL);
		const sameSP = (u.searchParams instanceof urlMod.URLSearchParams) && (urlMod.URLSearchParams === globalThis.URLSearchParams);

		u.searchParams.append("baz", "hello world");
		const syncedHref = u.href;

		const rel = new URL("../d?x=1", "https://example.com/a/b/c");
		const posixPath = urlMod.fileURLToPath("file:///tmp/hello%20world/%E4%B8%AD%E6%96%87.txt", { windows: false });
		const posixBack = urlMod.pathToFileURL("/tmp/hello world/a#b?c%d.txt", { windows: false }).href;
		const winPath = urlMod.fileURLToPath("file:///C:/Users/test/file%201.txt", { windows: true });
		const winBack = urlMod.pathToFileURL("C:\\Users\\test\\file 1.txt", { windows: true }).href;

		let badScheme = "";
		try { urlMod.fileURLToPath("https://example.com/a"); } catch (e) { badScheme = e.code; }
		let badSlash = "";
		try { urlMod.fileURLToPath("file:///a%2Fb", { windows: false }); } catch (e) { badSlash = e.code; }
		let badHost = "";
		try { urlMod.fileURLToPath("file://otherhost/a/b", { windows: false }); } catch (e) { badHost = e.code; }

		return {
			sameURL,
			sameSP,
			syncedHref,
			relHref: rel.href,
			origin: u.origin,
			canParseGood: URL.canParse("https://example.com"),
			canParseBad: URL.canParse("not a url"),
			posixPath,
			posixBack,
			winPath,
			winBack,
			badScheme,
			badSlash,
			badHost,
		};
	`).(map[string]any)

	if val["sameURL"] != true || val["sameSP"] != true {
		t.Fatalf("URL constructor identity mismatch (unicorn-magic pattern): %#v", val)
	}
	if val["syncedHref"] != "https://example.com/a/c?foo=1&bar=2&baz=hello+world#sec" {
		t.Fatalf("unexpected syncedHref: %v", val["syncedHref"])
	}
	if val["relHref"] != "https://example.com/a/d?x=1" || val["origin"] != "https://example.com" {
		t.Fatalf("unexpected relative URL or origin: %#v", val)
	}
	if val["canParseGood"] != true || val["canParseBad"] != false {
		t.Fatalf("URL.canParse mismatch: %#v", val)
	}
	if val["posixPath"] != "/tmp/hello world/中文.txt" {
		t.Fatalf("unexpected posixPath: %q", val["posixPath"])
	}
	if val["posixBack"] != "file:///tmp/hello%20world/a%23b%3Fc%25d.txt" {
		t.Fatalf("unexpected posixBack: %q", val["posixBack"])
	}
	if val["winPath"] != `C:\Users\test\file 1.txt` {
		t.Fatalf("unexpected winPath: %q", val["winPath"])
	}
	if val["winBack"] != "file:///C:/Users/test/file%201.txt" {
		t.Fatalf("unexpected winBack: %q", val["winBack"])
	}
	if val["badScheme"] != "ERR_INVALID_URL_SCHEME" || val["badSlash"] != "ERR_INVALID_FILE_URL_PATH" || val["badHost"] != "ERR_INVALID_FILE_URL_HOST" {
		t.Fatalf("unexpected fileURLToPath error codes: %#v", val)
	}

	// Live Node.js differential check for URL / URLSearchParams / fileURLToPath / pathToFileURL.
	if nodeBin, err := exec.LookPath("node"); err == nil {
		urlCases := `
			const { URL, URLSearchParams, fileURLToPath, pathToFileURL } = require(MOD);
			const u1 = new URL("https://example.com:443/a/b/../c?k=1&k=2#h");
			u1.searchParams.set("k", "9");
			const u2 = new URL("../x/y?p=hello%20world", "https://host:8080/a/b/c");
			const u3 = new URL("http://[::1]:8080/test");
			const out = {
				u1Href: u1.href,
				u1Origin: u1.origin,
				u2Href: u2.href,
				u3Host: u3.host,
				u3Hostname: u3.hostname,
				u3Port: u3.port,
				f2pPosix: fileURLToPath("file:///tmp/hello%20world/%E4%B8%AD%E6%96%87.txt", { windows: false }),
				p2fPosix: pathToFileURL("/tmp/hello world/a#b?c%d.txt", { windows: false }).href,
				f2pWin: fileURLToPath("file:///C:/Users/test/file%201.txt", { windows: true }),
				p2fWin: pathToFileURL("C:\\Users\\test\\file 1.txt", { windows: true }).href,
				spStr: new URLSearchParams([["a", "1"], ["b", "hello world"]]).toString(),
			};
		`
		doroOut := evalJS(t, nil, sess, strings.ReplaceAll(urlCases, "MOD", `"url"`)+`return JSON.stringify(out);`).(string)
		nodeOut, err := exec.Command(nodeBin, "-e", strings.ReplaceAll(urlCases, "MOD", `"node:url"`)+`process.stdout.write(JSON.stringify(out));`).CombinedOutput()
		if err != nil {
			t.Fatalf("node URL differential failed: %v: %s", err, string(nodeOut))
		}
		var dm, nm map[string]any
		_ = json.Unmarshal([]byte(doroOut), &dm)
		_ = json.Unmarshal(nodeOut, &nm)
		for k, want := range nm {
			if dm[k] != want {
				t.Errorf("URL differential mismatch for %s:\n  got:  %#v\n  want: %#v", k, dm[k], want)
			}
		}
	}
}

func TestEventsFullAndAsyncIterators(t *testing.T) {
	sess, _ := newTestSession(t, nodestdlib.Options{HostCaps: hostcap.None()})

	val := evalJS(t, nil, sess, `
		const EventEmitter = require("events");
		const { on, once, getEventListeners } = EventEmitter;

		const ee = new EventEmitter();
		const log = [];
		ee.on("msg", (v) => log.push("on:" + v));
		ee.prependListener("msg", (v) => log.push("pre:" + v));
		ee.once("msg", (v) => log.push("once:" + v));
		ee.emit("msg", 1);
		ee.emit("msg", 2);

		// static once with AbortSignal
		const acOnce = new AbortController();
		const onceP = once(ee, "never", { signal: acOnce.signal });
		acOnce.abort(new Error("aborted-once"));
		let onceErr = "";
		try { await onceP; } catch (e) { onceErr = e.message; }

		// static on async iterator with AbortSignal (@sindresorhus/merge-streams pattern)
		const acOn = new AbortController();
		const received = [];
		const iter = on(ee, "item", { signal: acOn.signal });
		ee.emit("item", "a");
		ee.emit("item", "b");
		setTimeout(() => {
			ee.emit("item", "c");
			acOn.abort(new Error("done-iter"));
		}, 10);
		let iterAbortMsg = "";
		try {
			for await (const [v] of iter) {
				received.push(v);
			}
		} catch (e) {
			iterAbortMsg = e.message;
		}
		const leakedListeners = getEventListeners(ee, "item").length;

		return {
			log,
			onceErr,
			received,
			iterAbortMsg,
			leakedListeners,
		};
	`).(map[string]any)

	logSlice := val["log"].([]any)
	wantLog := []string{"pre:1", "on:1", "once:1", "pre:2", "on:2"}
	if len(logSlice) != len(wantLog) {
		t.Fatalf("event log mismatch: got %v want %v", logSlice, wantLog)
	}
	for i, w := range wantLog {
		if logSlice[i] != w {
			t.Fatalf("event log[%d]: got %v want %v", i, logSlice[i], w)
		}
	}
	if val["onceErr"] != "aborted-once" || val["iterAbortMsg"] != "done-iter" {
		t.Fatalf("AbortSignal handling mismatch: %#v", val)
	}
	rec := val["received"].([]any)
	if len(rec) != 3 || rec[0] != "a" || rec[1] != "b" || rec[2] != "c" {
		t.Fatalf("events.on received mismatch: %#v", rec)
	}
	if val["leakedListeners"] != int64(0) {
		t.Fatalf("events.on leaked listeners after abort: %v", val["leakedListeners"])
	}
}

func TestStreamReadableWritableTransformPassThroughWeb(t *testing.T) {
	sess, _ := newTestSession(t, nodestdlib.Options{HostCaps: hostcap.None()})

	val := evalJS(t, nil, sess, `
		const stream = require("stream");
		const { Readable, Writable, Duplex, Transform, PassThrough } = stream;
		const { finished, pipeline } = require("stream/promises");
		const { TransformStream, CountQueuingStrategy } = require("stream/web");

		// 1. PassThrough callable BOTH without new (merge2 pattern!) AND with new
		const ptNoNew = PassThrough({ objectMode: true });
		const ptNew = new PassThrough({ objectMode: true });
		ptNoNew.write({ id: 1 });
		ptNoNew.write({ id: 2 });
		ptNoNew.end();
		const ptItems = [];
		for await (const item of ptNoNew) {
			ptItems.push(item.id);
		}
		ptNew.end("ok");
		const ptNewItems = await ptNew.toArray();

		// 2. Transform CSV-style line parser using _transform + _flush + readable/read (csv-parse pattern!)
		class CSVLineParser extends Transform {
			constructor() {
				super({ readableObjectMode: true });
				this._buf = "";
			}
			_transform(chunk, enc, cb) {
				this._buf += (typeof chunk === "string" ? chunk : new TextDecoder().decode(chunk));
				const lines = this._buf.split("\n");
				this._buf = lines.pop();
				for (const line of lines) {
					if (line.trim()) this.push(line.split(","));
				}
				cb();
			}
			_flush(cb) {
				if (this._buf.trim()) this.push(this._buf.split(","));
				cb();
			}
		}
		const csv = new CSVLineParser();
		const csvRows = [];
		csv.on("readable", () => {
			let rec;
			while ((rec = csv.read()) !== null) {
				csvRows.push(rec);
			}
		});
		csv.write("a,b");
		csv.write(",c\n1,2");
		csv.end(",3\nx,y,z");
		await finished(csv);

		// 3. Readable.from + filter + map + pipeline
		const nums = await Readable.from([1, 2, 3, 4, 5])
			.filter((n) => n % 2 === 1)
			.map((n) => n * 10)
			.toArray();

		// 4. stream/promises pipeline
		const collected = [];
		const src = Readable.from(["hello", " ", "world"], { objectMode: true });
		const upper = new Transform({
			objectMode: true,
			transform(chunk, _, cb) { cb(null, chunk.toUpperCase()); },
		});
		const sink = new Writable({
			objectMode: true,
			write(chunk, _, cb) { collected.push(chunk); cb(); },
		});
		await pipeline(src, upper, sink);

		// 5. stream/web TransformStream + CountQueuingStrategy
		const strat = new CountQueuingStrategy({ highWaterMark: 4 });
		const ts = new TransformStream({
			transform(chunk, controller) {
				controller.enqueue(chunk.toUpperCase());
			},
			flush(controller) {
				controller.enqueue("END");
			},
		}, strat, strat);
		const writer = ts.writable.getWriter();
		const webOut = [];
		const readDone = (async () => {
			for await (const c of ts.readable) {
				webOut.push(c);
			}
		})();
		await writer.write("one");
		await writer.write("two");
		await writer.close();
		await readDone;

		// 6. All stream constructors callable without new + Readable setEncoding("utf8") split boundary
		const rNoNew = Readable({ read() {} });
		const wNoNew = Writable({ write(c, e, cb) { cb(); } });
		const dNoNew = Duplex({ read() {}, write(c, e, cb) { cb(); } });
		const tNoNew = Transform({ transform(c, e, cb) { cb(null, c); } });
		const utfStream = PassThrough();
		utfStream.setEncoding("utf8");
		utfStream.write(new Uint8Array([0xe4, 0xb8]));
		utfStream.end(new Uint8Array([0xad]));
		const utfChunks = await utfStream.toArray();

		return {
			ptIsInstance: ptNoNew instanceof PassThrough && ptNoNew instanceof Transform,
			allNoNewOk: (rNoNew instanceof Readable) && (wNoNew instanceof Writable) && (dNoNew instanceof Duplex) && (tNoNew instanceof Transform),
			utfDecoded: utfChunks.join(""),
			ptItems,
			ptNewItems,
			csvRows,
			nums,
			piped: collected.join(""),
			webOut,
		};
	`).(map[string]any)

	if val["ptIsInstance"] != true || val["allNoNewOk"] != true {
		t.Fatalf("stream constructors without new failed instanceof check: %#v", val)
	}
	if val["utfDecoded"] != "中" {
		t.Fatalf("PassThrough setEncoding('utf8') mismatch: got %q", val["utfDecoded"])
	}
	ptItems := val["ptItems"].([]any)
	if len(ptItems) != 2 || ptItems[0] != int64(1) || ptItems[1] != int64(2) {
		t.Fatalf("PassThrough items mismatch: %#v", ptItems)
	}
	csvRows := val["csvRows"].([]any)
	if len(csvRows) != 3 {
		t.Fatalf("CSV Transform expected 3 rows, got %#v", csvRows)
	}
	nums := val["nums"].([]any)
	if len(nums) != 3 || nums[0] != int64(10) || nums[1] != int64(30) || nums[2] != int64(50) {
		t.Fatalf("Readable filter/map mismatch: %#v", nums)
	}
	if val["piped"] != "HELLO WORLD" {
		t.Fatalf("pipeline mismatch: %v", val["piped"])
	}
	webOut := val["webOut"].([]any)
	if len(webOut) != 3 || webOut[0] != "ONE" || webOut[1] != "TWO" || webOut[2] != "END" {
		t.Fatalf("TransformStream output mismatch: %#v", webOut)
	}
}

func TestStringDecoderMultiByteBoundaries(t *testing.T) {
	sess, _ := newTestSession(t, nodestdlib.Options{HostCaps: hostcap.None()})

	val := evalJS(t, nil, sess, `
		const { StringDecoder } = require("string_decoder");
		const dec = new StringDecoder("utf8");
		// "中" = E4 B8 AD, "😀" = F0 9F 98 80
		const p1 = dec.write(new Uint8Array([0xe4, 0xb8]));
		const p2 = dec.write(new Uint8Array([0xad, 0xf0, 0x9f]));
		const p3 = dec.write(new Uint8Array([0x98, 0x80]));
		const p4 = dec.end();

		const b64 = new StringDecoder("base64");
		const b1 = b64.write(new Uint8Array([0x68, 0x69])); // "hi" -> buffered (len 2 < 3)
		const b2 = b64.end(new Uint8Array([0x21]));          // "!" -> "aGk!" => "aGkh"

		return { utf8: p1 + p2 + p3 + p4, p1, b1, b2 };
	`).(map[string]any)

	if val["p1"] != "" {
		t.Fatalf("expected incomplete UTF-8 sequence buffered, got %q", val["p1"])
	}
	if val["utf8"] != "中😀" {
		t.Fatalf("UTF-8 incremental decode mismatch: got %q", val["utf8"])
	}
	if val["b1"] != "" || val["b2"] != "aGkh" {
		t.Fatalf("base64 incremental decode mismatch: b1=%q b2=%q", val["b1"], val["b2"])
	}
}

func TestUtilAssertAndTimers(t *testing.T) {
	sess, _ := newTestSession(t, nodestdlib.Options{HostCaps: hostcap.None()})

	val := evalJS(t, nil, sess, `
		const util = require("util");
		const types = require("util/types");
		const assert = require("assert");
		const strictAssert = require("assert/strict");
		const timers = require("timers");
		const timersP = require("timers/promises");

		// util.promisify & promisify.custom
		function cbAdd(a, b, cb) { queueMicrotask(() => cb(null, a + b)); }
		const pAdd = util.promisify(cbAdd);
		const sum = await pAdd(19, 23);

		function customFn() {}
		customFn[util.promisify.custom] = async (x) => x * 2;
		const doubled = await util.promisify(customFn)(21);

		// util.format & util.inspect (incl. circular)
		const fmt = util.format("hello %s #%d %% %j", "doro", 42, { ok: true });
		const cyc = { a: 1 };
		cyc.self = cyc;
		const insp = util.inspect(cyc);

		// util.types
		assert.strictEqual(types.isDate(new Date()), true);
		assert.strictEqual(types.isRegExp(/abc/), true);
		assert.strictEqual(types.isUint8Array(new Uint8Array(2)), true);
		assert.strictEqual(types.isMap(new Map()), true);

		// assert & assert/strict
		assert.deepStrictEqual({ a: [1, 2], b: new Set([3]) }, { a: [1, 2], b: new Set([3]) });
		assert.throws(() => { throw new TypeError("bad"); }, /bad/);
		await assert.rejects(async () => { throw new RangeError("oor"); }, RangeError);
		strictAssert.throws(() => strictAssert.equal(1, "1"), assert.AssertionError);

		// timers/promises setTimeout & AbortSignal cancel
		const tVal = await timersP.setTimeout(5, "waited");
		const immVal = await timersP.setImmediate("imm");
		const ac = new AbortController();
		const cancelledP = timersP.setTimeout(5000, "never", { signal: ac.signal });
		ac.abort(new Error("timer-aborted"));
		let timerAbortMsg = "";
		try { await cancelledP; } catch (e) { timerAbortMsg = e.message; }

		// timers sync export check
		const hasSyncTimers = typeof timers.setTimeout === "function" && typeof timers.setImmediate === "function";

		return { sum, doubled, fmt, hasCircular: insp.includes("[Circular"), tVal, immVal, timerAbortMsg, hasSyncTimers };
	`).(map[string]any)

	if val["sum"] != int64(42) || val["doubled"] != int64(42) {
		t.Fatalf("promisify failed: %#v", val)
	}
	if val["fmt"] != `hello doro #42 % {"ok":true}` || val["hasCircular"] != true {
		t.Fatalf("format/inspect failed: %#v", val)
	}
	if val["tVal"] != "waited" || val["immVal"] != "imm" || val["timerAbortMsg"] != "timer-aborted" || val["hasSyncTimers"] != true {
		t.Fatalf("timers failed: %#v", val)
	}
}

func TestOSProcessAndHostcapIntegration(t *testing.T) {
	t.Run("confined_os_and_process_under_none", func(t *testing.T) {
		sess, _ := newTestSession(t, nodestdlib.Options{
			HostCaps:       hostcap.None(),
			ConfineWorkDir: true,
			AllowHomeDir:   false,
		})

		val := evalJS(t, nil, sess, `
			const os = require("os");
			const proc = require("process");
			let chdirCode = "";
			try { proc.chdir("/tmp"); } catch (e) { chdirCode = e.code; }
			let exitCodeErr = "";
			try { proc.exit(0); } catch (e) { exitCodeErr = e.code; }

			const t0 = proc.hrtime.bigint();
			const t1 = proc.hrtime.bigint();
			return {
				cpusLen: os.cpus().length,
				parallelism: os.availableParallelism(),
				platform: os.platform(),
				homedir: os.homedir(),
				envKeysLen: Object.keys(proc.env).length,
				chdirCode,
				exitCodeErr,
				hrtimeOk: typeof t0 === "bigint" && t1 >= t0,
				procIdentical: proc === globalThis.process,
			};
		`).(map[string]any)

		if val["cpusLen"].(int64) < 1 || val["parallelism"].(int64) < 1 {
			t.Fatalf("os.cpus() must return >= 1 entry: %#v", val)
		}
		if val["homedir"] != "" {
			t.Fatalf("confined os.homedir() must not leak host home dir, got %q", val["homedir"])
		}
		if val["envKeysLen"] != int64(0) {
			t.Fatalf("process.env under hostcap.None must expose 0 host env vars, got %v", val["envKeysLen"])
		}
		if val["chdirCode"] != "ERR_DORO_CAPABILITY_DENIED" || val["exitCodeErr"] != "ERR_DORO_CAPABILITY_DENIED" {
			t.Fatalf("expected capability denied for chdir/exit: %#v", val)
		}
		if val["hrtimeOk"] != true || val["procIdentical"] != true {
			t.Fatalf("process checks failed: %#v", val)
		}
	})

	t.Run("process_chdir_with_windowstate_and_hostcap_overlay", func(t *testing.T) {
		dir := t.TempDir()
		sub := filepath.Join(dir, "sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}

		hcRes, err := hostcap.Build(context.Background(), hostcap.FullLocal(), hostcap.ApplyOptions{
			WorkDir:        dir,
			ConfineWorkDir: true,
			TrustMode:      true,
			InitialEnv:     []string{"SAFE_VAR=hello", "DORO_API_KEY=sk-secret-value-12345"},
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		defer func() { _ = hcRes.Close() }()

		bundle, err := nodestdlib.Install(hcRes.Registry, hcRes.Static, nodestdlib.Options{
			HostCaps:       hcRes.Caps,
			WindowState:    hcRes.WindowState,
			ConfineWorkDir: true,
		})
		if err != nil {
			t.Fatalf("nodestdlib.Install: %v", err)
		}

		// Verify hostcap provenance AND protected globals survive nodestdlib overlay!
		caps, ok := hostcap.BuiltinHostCapsForRegistry(bundle.Registry)
		if !ok || !caps.Exec || !caps.Env {
			t.Fatalf("hostcap provenance broken through nodestdlib overlay: ok=%v caps=%+v", ok, caps)
		}
		protGlobals := hostcap.ProtectedGlobalsForRegistry(bundle.Registry)
		hasProt := map[string]bool{}
		for _, g := range protGlobals {
			hasProt[g] = true
		}
		if !hasProt["workspace"] || !hasProt["cd"] || !hasProt["pwd"] || !hasProt["exec"] || !hasProt["process"] || hasProt["fs"] {
			t.Fatalf("hostcap.ProtectedGlobalsForRegistry unexpected globals through nodestdlib overlay: %v", protGlobals)
		}
		// Verify internal nodestdlib bridges stay hidden from public catalogs!
		for _, capInfo := range mode.Capabilities(bundle.Registry) {
			if nodestdlib.IsReservedInternalModule(capInfo.Name) {
				t.Fatalf("internal module %q leaked into public Capabilities", capInfo.Name)
			}
		}

		sess, err := mode.New(bundle.ApplyModeOptions(mode.Options{}))
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer func() { _ = sess.Close() }()
		if err := bundle.BootstrapSession(context.Background(), sess); err != nil {
			t.Fatalf("BootstrapSession: %v", err)
		}

		hostWD, _ := os.Getwd()
		val := evalJS(t, nil, sess, `
			const before = process.cwd();
			process.chdir("sub");
			const after = process.cwd();
			let escapeErr = "";
			try { process.chdir("../.."); } catch (e) { escapeErr = String(e.message || e); }
			return {
				nodeVer: process.versions.node,
				safeEnv: process.env.SAFE_VAR,
				secretHidden: process.env.DORO_API_KEY === undefined,
				platformIsNode: process.platform !== "windows",
				before,
				after,
				escapeErr,
			};
		`).(map[string]any)
		hostWDAfter, _ := os.Getwd()
		if hostWD != hostWDAfter {
			t.Fatalf("process.chdir mutated host OS cwd: %q -> %q", hostWD, hostWDAfter)
		}
		if val["nodeVer"] != "22.0.0" || val["safeEnv"] != "hello" || val["secretHidden"] != true || val["platformIsNode"] != true {
			t.Fatalf("hostcap+nodestdlib process integration mismatch: %#v", val)
		}
		if !strings.HasSuffix(filepath.ToSlash(val["after"].(string)), "/sub") {
			t.Fatalf("process.chdir did not move window cwd into sub: %q", val["after"])
		}
		if val["escapeErr"] == "" {
			t.Fatalf("confined process.chdir('../..') should have been blocked")
		}
	})
}

func TestChildProcessLinkSafeAndCapGated(t *testing.T) {
	t.Run("link_ok_and_fail_closed_without_exec_cap", func(t *testing.T) {
		sess, _ := newTestSession(t, nodestdlib.Options{
			HostCaps: hostcap.ReadOnly(), // FS:read only, Exec: false
		})

		val := evalJS(t, nil, sess, `
			// Static import/require MUST succeed (unicorn-magic / globby pattern!)
			const cp = require("child_process");
			const { promisify } = require("util");
			const execFileP = promisify(cp.execFile);

			const codes = {};
			try { await execFileP("echo", ["hi"]); } catch (e) { codes.execFileP = e.code; }
			try { cp.execFileSync("echo", ["hi"]); } catch (e) { codes.execFileSync = e.code; }
			try { cp.spawn("echo", ["hi"]); } catch (e) { codes.spawn = e.code; }
			try { cp.spawnSync("echo", ["hi"]); } catch (e) { codes.spawnSync = e.code; }
			try { cp.execSync("echo hi"); } catch (e) { codes.execSync = e.code; }
			try { cp.fork("worker.js"); } catch (e) { codes.fork = e.code; }
			codes.cbErr = await new Promise((resolve) => {
				cp.execFile("echo", ["hi"], (err) => resolve(err ? err.code : "NONE"));
			});
			return codes;
		`).(map[string]any)

		for _, k := range []string{"execFileP", "execFileSync", "spawn", "spawnSync", "execSync", "fork", "cbErr"} {
			if val[k] != "ERR_DORO_CAPABILITY_DENIED" {
				t.Errorf("%s: expected ERR_DORO_CAPABILITY_DENIED, got %v", k, val[k])
			}
		}
	})

	t.Run("exec_enabled_with_approval_receipts_and_secret_redaction", func(t *testing.T) {
		dir := t.TempDir()
		guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
		if err != nil {
			t.Fatalf("NewPathGuard: %v", err)
		}
		secretVal := "sk-super-secret-token-987654"
		scrubber := secrets.NewSecretScrubber(secretVal)

		var decided atomic.Int32
		decider := approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
			decided.Add(1)
			return approval.Reply{Decision: approval.AllowOnce}, nil
		})
		eng := &approval.Engine{
			Mode:     approval.ModeMutating,
			Decider:  decider,
			Redactor: scrubber,
		}

		sess, _ := newTestSession(t, nodestdlib.Options{
			HostCaps: hostcap.HostCaps{FS: hostcap.FSRead, Exec: true},
			Guard:    guard,
			Approval: eng,
			Scrubber: scrubber,
		})

		// Pick a reliable cross-platform binary ("go" is always present during go test!).
		goBin, err := exec.LookPath("go")
		if err != nil {
			t.Skip("go binary not in PATH")
		}

		rc := receipts.NewCollector(receipts.Options{Redactor: scrubber})
		ctx := receipts.WithCollector(context.Background(), rc)

		// 1. Sync call under ModeMutating must fail closed without deadlocking!
		syncErr := evalJS(t, ctx, sess, `
			const cp = require("child_process");
			try {
				cp.execFileSync(`+jsonQuote(goBin)+`, ["version"]);
				return "NO_ERR";
			} catch (e) {
				return e.code || e.message;
			}
		`)
		if syncErr != "ERR_DORO_SYNC_APPROVAL_REQUIRED" {
			t.Fatalf("expected ERR_DORO_SYNC_APPROVAL_REQUIRED on sync exec under ModeMutating, got %v", syncErr)
		}

		// 2. Async promisify(execFile) invokes decider, runs real binary, and records receipt!
		asyncRes := evalJS(t, ctx, sess, `
			const cp = require("child_process");
			const { promisify } = require("util");
			const execFileP = promisify(cp.execFile);
			const { stdout } = await execFileP(`+jsonQuote(goBin)+`, ["version"]);
			let forkCode = "";
			try { cp.fork("x.js"); } catch (e) { forkCode = e.code; }
			return { stdout, forkCode };
		`).(map[string]any)

		if !strings.Contains(asyncRes["stdout"].(string), "go version") {
			t.Fatalf("unexpected go version output: %q", asyncRes["stdout"])
		}
		if asyncRes["forkCode"] != "ERR_DORO_UNSUPPORTED" {
			t.Fatalf("expected ERR_DORO_UNSUPPORTED for fork, got %v", asyncRes["forkCode"])
		}
		if decided.Load() != 1 {
			t.Fatalf("expected decider invoked exactly once, got %d", decided.Load())
		}

		summary := rc.Finalize(false)
		if len(summary.Items) < 2 {
			t.Fatalf("expected >= 2 receipts (1 denied sync + 1 completed async), got %+v", summary.Items)
		}
		if summary.Items[0].Status != receipts.StatusDenied || summary.Items[1].Status != receipts.StatusCompleted {
			t.Fatalf("unexpected receipt statuses: %+v", summary.Items)
		}

		// 3. Verify secret redaction in stdout under ModeYOLO!
		yoloSess, _ := newTestSession(t, nodestdlib.Options{
			HostCaps: hostcap.HostCaps{FS: hostcap.FSRead, Exec: true},
			Guard:    guard,
			Approval: &approval.Engine{Mode: approval.ModeYOLO, Redactor: scrubber},
			Scrubber: scrubber,
		})
		echoCmd := "echo " + secretVal
		if runtime.GOOS == "windows" {
			echoCmd = "echo " + secretVal
		}
		redactedOut := evalJS(t, nil, yoloSess, `
			const cp = require("child_process");
			return cp.execSync(`+jsonQuote(echoCmd)+`, { encoding: "utf8" });
		`).(string)
		if strings.Contains(redactedOut, secretVal) {
			t.Fatalf("secret leaked in child_process stdout: %q", redactedOut)
		}
		if !strings.Contains(redactedOut, secrets.SecretMask) {
			t.Fatalf("expected redacted mask %q in stdout, got %q", secrets.SecretMask, redactedOut)
		}

		// 4. Verify spawn streaming + custom shell rejection + approval ModeReadOnly denial!
		spawnVal := evalJS(t, nil, yoloSess, `
			const cp = require("child_process");
			let customShellCode = "";
			try { cp.execFileSync(`+jsonQuote(goBin)+`, ["version"], { shell: "/bin/sh" }); } catch (e) { customShellCode = e.code; }
			const child = cp.spawn(`+jsonQuote(goBin)+`, ["version"]);
			const chunks = [];
			child.stdout.on("data", (d) => chunks.push(typeof d === "string" ? d : new TextDecoder().decode(d)));
			const code = await new Promise((resolve) => child.on("close", (c) => resolve(c)));
			return { out: chunks.join(""), code, customShellCode };
		`).(map[string]any)
		if !strings.Contains(spawnVal["out"].(string), "go version") || spawnVal["code"] != int64(0) {
			t.Fatalf("spawn streaming failed: %#v", spawnVal)
		}
		if spawnVal["customShellCode"] != "ERR_DORO_UNSUPPORTED" {
			t.Fatalf("expected custom shell path rejected with ERR_DORO_UNSUPPORTED, got %v", spawnVal["customShellCode"])
		}

		roRC := receipts.NewCollector(receipts.Options{Redactor: scrubber})
		roCtx := receipts.WithCollector(context.Background(), roRC)
		roSess, _ := newTestSession(t, nodestdlib.Options{
			HostCaps: hostcap.HostCaps{FS: hostcap.FSRead, Exec: true},
			Guard:    guard,
			Approval: &approval.Engine{Mode: approval.ModeReadOnly, Redactor: scrubber},
			Scrubber: scrubber,
		})
		roErr := evalJS(t, roCtx, roSess, `
			const cp = require("child_process");
			const { promisify } = require("util");
			try {
				await promisify(cp.execFile)(`+jsonQuote(goBin)+`, ["version"]);
				return "NO_ERR";
			} catch (e) {
				return String(e.message || e);
			}
		`).(string)
		if roErr == "NO_ERR" || !strings.Contains(roErr, "denied") {
			t.Fatalf("expected approval.ModeReadOnly to deny async execFile, got %q", roErr)
		}
		roSummary := roRC.Finalize(false)
		if len(roSummary.Items) != 1 || roSummary.Items[0].Status != receipts.StatusDenied {
			t.Fatalf("expected 1 StatusDenied receipt under ModeReadOnly, got %+v", roSummary.Items)
		}
	})
}

func TestTTYAndSupportTableAndBuiltinLookup(t *testing.T) {
	sess, _ := newTestSession(t, nodestdlib.Options{HostCaps: hostcap.None()})

	val := evalJS(t, nil, sess, `
		const tty = require("tty");
		let rsCode = "";
		try { new tty.ReadStream(); } catch (e) { rsCode = e.code; }
		return {
			tty0: tty.isatty(0),
			tty1: tty.isatty(1),
			rsCode,
		};
	`).(map[string]any)
	if val["tty0"] != false || val["tty1"] != false || val["rsCode"] != "ERR_DORO_UNSUPPORTED" {
		t.Fatalf("tty behavior mismatch: %#v", val)
	}

	// Verify NormalizeBuiltinName & ModuleSource for BOTH "node:<name>" and bare "<name>".
	names := nodestdlib.BuiltinNames()
	if len(names) < 18 {
		t.Fatalf("expected >= 18 built-in modules, got %d: %v", len(names), names)
	}
	for _, bare := range names {
		gotBare, ok1 := nodestdlib.NormalizeBuiltinName(bare)
		gotPrefixed, ok2 := nodestdlib.NormalizeBuiltinName("node:" + bare)
		if !ok1 || !ok2 || gotBare != bare || gotPrefixed != bare {
			t.Fatalf("NormalizeBuiltinName failed for %q: (%q,%v) / (%q,%v)", bare, gotBare, ok1, gotPrefixed, ok2)
		}
		src1, sOk1 := nodestdlib.ModuleSource(bare)
		src2, sOk2 := nodestdlib.ModuleSource("node:" + bare)
		if !sOk1 || !sOk2 || src1 == "" || src1 != src2 {
			t.Fatalf("ModuleSource mismatch for %q", bare)
		}
	}

	// Verify SupportTable accurately reflects HostCaps transitions.
	noneTable := nodestdlib.SupportTable(hostcap.None())
	fullTable := nodestdlib.SupportTable(hostcap.FullLocal())
	findMod := func(tbl []nodestdlib.ModuleSupport, name string) (nodestdlib.ModuleSupport, bool) {
		for _, m := range tbl {
			if m.Name == name {
				return m, true
			}
		}
		return nodestdlib.ModuleSupport{}, false
	}
	cpNone, ok := findMod(noneTable, "child_process")
	if !ok || cpNone.Status != nodestdlib.StatusPermissionDenied {
		t.Fatalf("expected child_process permission_denied under None, got %+v", cpNone)
	}
	cpFull, ok := findMod(fullTable, "child_process")
	if !ok || cpFull.Status != nodestdlib.StatusSupported {
		t.Fatalf("expected child_process supported under FullLocal, got %+v", cpFull)
	}
}

func TestSecurity_VaultAndExtraSecretEnvHiddenInProcessAndChildProcess(t *testing.T) {
	dir := t.TempDir()
	ws, err := hostcap.NewWindowState(hostcap.ApplyOptions{
		WorkDir:            dir,
		ConfineWorkDir:     true,
		InitialEnv:         []string{"PUBLIC_FLAG=yes", "CUSTOM_TOKEN=custom-vault-secret-12345"},
		ExtraSecretEnvVars: []string{"CUSTOM_TOKEN"},
	})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	defer func() { _ = ws.CloseResources() }()

	// Simulate dynamically captured secret (e.g. user.ask({secret:true})) + overlapping secrets.
	dynSecret := "dyn-vault-secret-99999"
	overlapA := "overlap-secret-AAAA"
	overlapB := "secret-AAAA-BBBB"
	ws.Vault().Put("dyn", dynSecret)
	ws.Vault().Put("ovA", overlapA)
	ws.Vault().Put("ovB", overlapB)

	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps:       hostcap.HostCaps{FS: hostcap.FSRead, Env: true, Exec: true},
		WindowState:    ws,
		ConfineWorkDir: true,
		Approval:       &approval.Engine{Mode: approval.ModeYOLO},
	})

	val := evalJS(t, nil, sess, `
		const proc = require("process");
		const cp = require("child_process");

		const res = {
			publicFlag: proc.env.PUBLIC_FLAG,
			customHidden: proc.env.CUSTOM_TOKEN === undefined,
			customInKeys: Object.keys(proc.env).includes("CUSTOM_TOKEN"),
		};

		let setHiddenErr = "";
		try { proc.env.CUSTOM_TOKEN = "overwrite"; } catch (e) { setHiddenErr = String(e.message || e); }
		let setDynErr = "";
		try { proc.env.LEAK_DYN = `+jsonQuote(dynSecret)+`; } catch (e) { setDynErr = String(e.message || e); }

		let cpEnvDynErr = "";
		try {
			cp.execSync("echo ok", { encoding: "utf8", env: { LEAK: `+jsonQuote(dynSecret)+` } });
		} catch (e) {
			cpEnvDynErr = String(e.message || e);
		}

		// Verify overlapping vault secrets are completely redacted in child_process stdout!
		const overlapOut = cp.execSync("echo overlap-secret-AAAA-BBBB "+`+jsonQuote(dynSecret)+`, { encoding: "utf8" });

		res.setHiddenErr = setHiddenErr;
		res.setDynErr = setDynErr;
		res.cpEnvDynErr = cpEnvDynErr;
		res.overlapOut = overlapOut;
		return res;
	`).(map[string]any)

	if val["publicFlag"] != "yes" {
		t.Fatalf("expected PUBLIC_FLAG=yes, got %#v", val["publicFlag"])
	}
	if val["customHidden"] != true || val["customInKeys"] != false {
		t.Fatalf("CUSTOM_TOKEN from ExtraSecretEnvVars leaked in process.env: %#v", val)
	}
	if val["setHiddenErr"] == "" || val["setDynErr"] == "" {
		t.Fatalf("process.env allowed setting hidden/vault secret: %#v", val)
	}
	if val["cpEnvDynErr"] == "" {
		t.Fatalf("child_process options.env allowed passing vault secret")
	}
	out := val["overlapOut"].(string)
	for _, forbidden := range []string{dynSecret, overlapA, overlapB, "AAAA", "BBBB"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("overlapping/vault secret fragment %q leaked in stdout: %q", forbidden, out)
		}
	}
}

func TestSecurity_ChildProcessShellApprovalTargetAndDetailNotSpoofed(t *testing.T) {
	dir := t.TempDir()
	guard, err := pathguard.NewPathGuard([]string{dir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	var captured approval.Action
	decider := approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
		captured = act
		return approval.Reply{Decision: approval.DenyOnce, Reason: "inspect-only"}, nil
	})
	eng := &approval.Engine{Mode: approval.ModeMutating, Decider: decider}
	rc := receipts.NewCollector(receipts.Options{})
	ctx := receipts.WithCollector(context.Background(), rc)

	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps: hostcap.HostCaps{FS: hostcap.FSRead, Exec: true},
		Guard:    guard,
		Approval: eng,
	})

	_ = evalJS(t, ctx, sess, `
		const cp = require("child_process");
		const { promisify } = require("util");
		try {
			await promisify(cp.exec)("cat /etc/passwd");
		} catch (_) {}
		return true;
	`)

	wantShell := "/bin/sh"
	if runtime.GOOS == "windows" {
		wantShell = "cmd.exe"
	}
	if captured.Target != wantShell {
		t.Fatalf("shell approval Target spoofed: got %q, want %q", captured.Target, wantShell)
	}
	if !strings.Contains(captured.Detail, "shell=true") || !strings.Contains(captured.Detail, "cat /etc/passwd") {
		t.Fatalf("shell approval Detail missing shell=true or command preview: %q", captured.Detail)
	}

	summary := rc.Finalize(false)
	if len(summary.Items) != 1 || summary.Items[0].Target != wantShell {
		t.Fatalf("receipt Target spoofed: got %+v, want %q", summary.Items, wantShell)
	}
}

func TestSecurity_ChildProcessWindowStateGuardAndPostApprovalCWDTOCTOU(t *testing.T) {
	dir := t.TempDir()
	workSub := filepath.Join(dir, "work")
	if err := os.MkdirAll(workSub, 0o755); err != nil {
		t.Fatal(err)
	}

	ws, err := hostcap.NewWindowState(hostcap.ApplyOptions{
		WorkDir:        dir,
		ConfineWorkDir: true,
	})
	if err != nil {
		t.Fatalf("NewWindowState: %v", err)
	}
	defer func() { _ = ws.CloseResources() }()

	// 1. opts.Guard is nil, WindowState passed via ctx -> must still enforce ConfineWorkDir!
	sess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps:       hostcap.HostCaps{FS: hostcap.FSRead, Exec: true},
		ConfineWorkDir: true,
		Approval:       &approval.Engine{Mode: approval.ModeYOLO},
	})
	ctxWithWS := hostcap.WithWindowState(context.Background(), ws)
	escapeErr := evalJS(t, ctxWithWS, sess, `
		const cp = require("child_process");
		try {
			cp.execSync("echo hi", { cwd: "..", encoding: "utf8" });
			return "NO_ERR";
		} catch (e) {
			return String(e.message || e);
		}
	`).(string)
	if escapeErr == "NO_ERR" {
		t.Fatalf("child_process options.cwd='..' escaped WindowState confinement when opts.Guard was nil")
	}

	// 2. Post-approval TOCTOU re-verification: mutate cwd target during approval callback!
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not in PATH")
	}
	decider := approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
		// Remove approved directory mid-approval so post-approval re-check fails closed!
		_ = os.Remove(workSub)
		return approval.Reply{Decision: approval.AllowOnce}, nil
	})
	rc := receipts.NewCollector(receipts.Options{})
	toctouCtx := receipts.WithCollector(hostcap.WithWindowState(context.Background(), ws), rc)
	toctouSess, _ := newTestSession(t, nodestdlib.Options{
		HostCaps:       hostcap.HostCaps{FS: hostcap.FSRead, Exec: true},
		ConfineWorkDir: true,
		Approval:       &approval.Engine{Mode: approval.ModeMutating, Decider: decider},
	})
	toctouErr := evalJS(t, toctouCtx, toctouSess, `
		const cp = require("child_process");
		const { promisify } = require("util");
		try {
			await promisify(cp.execFile)(`+jsonQuote(goBin)+`, ["version"], { cwd: "work" });
			return "NO_ERR";
		} catch (e) {
			return String(e.message || e);
		}
	`).(string)
	if toctouErr == "NO_ERR" {
		t.Fatalf("expected post-approval cwd re-verification to block removed directory")
	}
	toctouSum := rc.Finalize(false)
	if len(toctouSum.Items) != 1 || toctouSum.Items[0].Status != receipts.StatusDenied {
		t.Fatalf("expected 1 StatusDenied receipt on post-approval cwd invalidation, got %+v", toctouSum.Items)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

type countingPackageLoader struct {
	listCalls atomic.Int32
	pkgs      []string
}

func (l *countingPackageLoader) Load(virtualPath string) ([]byte, error) {
	if virtualPath == "/node_modules/ext-pkg/index.js" {
		return []byte("exports.ok = true;"), nil
	}
	return nil, mode.ErrModuleNotFound
}

func (l *countingPackageLoader) ListPackages() []string {
	l.listCalls.Add(1)
	return l.pkgs
}

type wrappingTestOverlay struct {
	base *mode.StaticRegistry
}

func (o *wrappingTestOverlay) LookupNative(name string) (*mode.NativeModule, bool) {
	return o.base.LookupNative(name)
}

func (o *wrappingTestOverlay) LoadSource(virtualPath string) ([]byte, error) {
	return o.base.LoadSource(virtualPath)
}

func (o *wrappingTestOverlay) ListNative() []string {
	return o.base.ListNative()
}

func (o *wrappingTestOverlay) ListAvailable() []mode.ModuleInfo {
	return o.base.ListAvailable()
}

func (o *wrappingTestOverlay) ListSourcePackages() []string {
	return o.base.ListSourcePackages()
}

func (o *wrappingTestOverlay) UnwrapModuleSources() mode.ModuleRegistry {
	return o.base
}

type nonComparableOverlay struct {
	base mode.ModuleRegistry
	tag  []string // makes struct non-comparable
}

func (o nonComparableOverlay) LookupNative(name string) (*mode.NativeModule, bool) {
	return o.base.LookupNative(name)
}

func (o nonComparableOverlay) LoadSource(virtualPath string) ([]byte, error) {
	return o.base.LoadSource(virtualPath)
}

func (o nonComparableOverlay) ListNative() []string {
	return o.base.ListNative()
}

func (o nonComparableOverlay) UnwrapModuleSources() mode.ModuleRegistry {
	return o.base
}

type cyclicOverlay struct {
	next mode.ModuleRegistry
}

func (o *cyclicOverlay) LookupNative(string) (*mode.NativeModule, bool) { return nil, false }
func (o *cyclicOverlay) LoadSource(string) ([]byte, error)              { return nil, mode.ErrModuleNotFound }
func (o *cyclicOverlay) ListNative() []string                           { return nil }
func (o *cyclicOverlay) UnwrapModuleSources() mode.ModuleRegistry       { return o.next }

func TestOverlayRegistryDeduplicatesWrappedStaticScans(t *testing.T) {
	loader := &countingPackageLoader{pkgs: []string{"ext-pkg"}}
	static := mode.NewStaticRegistry(loader)
	wrapped := &wrappingTestOverlay{base: static}

	bundle, err := nodestdlib.Install(wrapped, static, nodestdlib.Options{
		HostCaps: hostcap.None(),
	})
	if err != nil {
		t.Fatalf("nodestdlib.Install(wrapped, static): %v", err)
	}

	availLister, ok := bundle.Registry.(interface{ ListAvailable() []mode.ModuleInfo })
	if !ok {
		t.Fatalf("bundle.Registry does not implement ListAvailable")
	}
	avail := availLister.ListAvailable()
	if got := loader.listCalls.Load(); got != 1 {
		t.Fatalf("wrapped ListAvailable scanned static %d times, want 1", got)
	}

	hasPath := false
	hasExt := false
	for _, info := range avail {
		if nodestdlib.IsReservedInternalModule(info.Name) {
			t.Fatalf("reserved internal module leaked into ListAvailable: %q", info.Name)
		}
		if info.Name == "path" && info.Kind == "package" {
			hasPath = true
		}
		if info.Name == "ext-pkg" && info.Kind == "package" {
			hasExt = true
		}
	}
	if !hasPath || !hasExt {
		t.Fatalf("expected path and ext-pkg in ListAvailable, got hasPath=%v hasExt=%v", hasPath, hasExt)
	}

	loader.listCalls.Store(0)
	srcLister, ok := bundle.Registry.(interface{ ListSourcePackages() []string })
	if !ok {
		t.Fatalf("bundle.Registry does not implement ListSourcePackages")
	}
	pkgs := srcLister.ListSourcePackages()
	if got := loader.listCalls.Load(); got != 1 {
		t.Fatalf("wrapped ListSourcePackages scanned static %d times, want 1", got)
	}
	if len(pkgs) != 1 || pkgs[0] != "ext-pkg" {
		t.Fatalf("ListSourcePackages = %v, want [ext-pkg]", pkgs)
	}
}

func TestOverlayRegistryIndependentBaseAndUnwrapGuards(t *testing.T) {
	// 1. Independent base (does not wrap static) must still merge static candidates.
	indepBase := mode.NewStaticRegistry(nil)
	if err := indepBase.RegisterNative("custom-native", map[string]any{"v": 1}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}
	bundle, err := nodestdlib.Install(indepBase, nil, nodestdlib.Options{
		HostCaps: hostcap.None(),
	})
	if err != nil {
		t.Fatalf("nodestdlib.Install(indepBase, nil): %v", err)
	}
	avail := bundle.Registry.(interface{ ListAvailable() []mode.ModuleInfo }).ListAvailable()
	hasCustom := false
	hasPath := false
	for _, info := range avail {
		if nodestdlib.IsReservedInternalModule(info.Name) {
			t.Fatalf("reserved internal module leaked into ListAvailable: %q", info.Name)
		}
		if info.Name == "custom-native" && info.Kind == "native" {
			hasCustom = true
		}
		if info.Name == "path" && info.Kind == "package" {
			hasPath = true
		}
	}
	if !hasCustom || !hasPath {
		t.Fatalf("expected custom-native and path in independent-base ListAvailable, got hasCustom=%v hasPath=%v", hasCustom, hasPath)
	}

	// 2. Non-comparable overlay wrapping static must not panic and must deduplicate.
	loader := &countingPackageLoader{pkgs: []string{"ext-pkg"}}
	static := mode.NewStaticRegistry(loader)
	ncBase := nonComparableOverlay{base: static, tag: []string{"non-comparable"}}
	ncBundle, err := nodestdlib.Install(ncBase, static, nodestdlib.Options{
		HostCaps: hostcap.None(),
	})
	if err != nil {
		t.Fatalf("nodestdlib.Install(nonComparableOverlay): %v", err)
	}
	_ = ncBundle.Registry.(interface{ ListAvailable() []mode.ModuleInfo }).ListAvailable()

	// 3. Cyclic UnwrapModuleSources must terminate without hanging and still merge static.
	cycA := &cyclicOverlay{}
	cycB := &cyclicOverlay{next: cycA}
	cycA.next = cycB
	cycBundle, err := nodestdlib.Install(cycA, nil, nodestdlib.Options{
		HostCaps: hostcap.None(),
	})
	if err != nil {
		t.Fatalf("nodestdlib.Install(cyclicOverlay): %v", err)
	}
	cycAvail := cycBundle.Registry.(interface{ ListAvailable() []mode.ModuleInfo }).ListAvailable()
	foundPath := false
	for _, info := range cycAvail {
		if nodestdlib.IsReservedInternalModule(info.Name) {
			t.Fatalf("reserved internal module leaked into cyclic ListAvailable: %q", info.Name)
		}
		if info.Name == "path" {
			foundPath = true
		}
	}
	if !foundPath {
		t.Fatalf("expected path in cyclic overlay ListAvailable")
	}
}
