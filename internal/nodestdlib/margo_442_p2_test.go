package nodestdlib_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/nodestdlib"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

func evalP2JS(t *testing.T, opts nodestdlib.Options, code string) any {
	t.Helper()
	b, err := nodestdlib.Build(opts)
	if err != nil {
		t.Fatalf("nodestdlib.Build: %v", err)
	}
	sess, err := mode.New(b.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := b.BootstrapSession(context.Background(), sess); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res, err := sess.Submit(ctx, mode.Request{Code: code})
	if err != nil {
		t.Fatalf("Submit error: %v", err)
	}
	if res.Status != mode.StatusCompleted {
		t.Fatalf("Submit status=%s err=%+v", res.Status, res.Error)
	}
	return res.Value
}

func TestMargo442P2_AssertShim(t *testing.T) {
	// Covers e222cd936d97, a412889ff6e1, 189b68d87a22, 592e4511ccd1.
	val := evalP2JS(t, nodestdlib.Options{}, `
		const assert = require("node:assert");

		// e222cd936d97: RegExp matches full String(err) including error type prefix.
		assert.throws(() => { throw new TypeError("bad"); }, /^TypeError: bad$/);

		// a412889ff6e1: arrow-function predicate does not throw instanceof TypeError,
		// and predicate's own error propagates.
		assert.throws(() => { throw new Error("bad"); }, e => e.message === "bad");
		let predErr = "";
		try {
			assert.throws(() => { throw new Error("bad"); }, () => { throw new RangeError("pred-boom"); });
		} catch (e) {
			predErr = e.message;
		}

		// 189b68d87a22: Error instance expected matches non-enumerable name & message.
		let mismatchFailed = false;
		try {
			assert.throws(() => { throw new RangeError("wrong"); }, new TypeError("expected"));
		} catch (e) {
			mismatchFailed = e.code === "ERR_ASSERTION";
		}
		assert.throws(() => { throw new TypeError("expected"); }, new TypeError("expected"));

		// 592e4511ccd1: rejects does NOT treat sync throw as rejection, and doesNotReject
		// rejects non-Promise return value (e.g. 42).
		let syncPropagated = false;
		try {
			await assert.rejects(() => { throw new TypeError("sync"); }, TypeError);
		} catch (e) {
			syncPropagated = (e instanceof TypeError) && e.message === "sync";
		}
		let nonPromiseFailed = false;
		try {
			await assert.doesNotReject(() => 42);
		} catch (e) {
			nonPromiseFailed = e.code === "ERR_INVALID_RETURN_VALUE";
		}

		({ predErr, mismatchFailed, syncPropagated, nonPromiseFailed });
	`)
	m := val.(map[string]any)
	if m["predErr"] != "pred-boom" || m["mismatchFailed"] != true || m["syncPropagated"] != true || m["nonPromiseFailed"] != true {
		t.Fatalf("unexpected assert P2 results: %#v", m)
	}
}

func TestMargo442P2_EventsShim(t *testing.T) {
	// Covers ccd7d0a50173, 567e1fc3e43e, aa50ae3b3ff9, 073cb5fec6ed.
	val := evalP2JS(t, nodestdlib.Options{}, `
		const EventEmitter = require("node:events");

		// ccd7d0a50173: captureRejections forwards async listener rejections to "error".
		const ee1 = new EventEmitter({ captureRejections: true });
		const captured = [];
		ee1.on("error", e => captured.push(e.message));
		ee1.on("work", async () => { throw new Error("async-fail"); });
		ee1.emit("work");
		await Promise.resolve();
		await Promise.resolve();

		// 567e1fc3e43e: re-entrant abort inside newListener leaves zero dangling listeners.
		const ee2 = new EventEmitter();
		const ac = new AbortController();
		ee2.on("newListener", name => { if (name === "data") ac.abort(); });
		await EventEmitter.once(ee2, "data", { signal: ac.signal }).catch(() => {});
		const onceCounts = [ee2.listenerCount("data"), ee2.listenerCount("error")];

		const ee3 = new EventEmitter();
		const ac3 = new AbortController();
		ee3.on("newListener", name => { if (name === "data") ac3.abort(); });
		EventEmitter.on(ee3, "data", { signal: ac3.signal });
		const onCounts = [ee3.listenerCount("data"), ee3.listenerCount("error")];

		// aa50ae3b3ff9: EventTarget close option ends events.on() iterator.
		const target = new EventTarget();
		const itTarget = EventEmitter.on(target, "data", { close: ["end"] });
		const pNext = itTarget.next();
		target.dispatchEvent(new Event("end"));
		const targetClosed = (await pNext).done === true;

		// 073cb5fec6ed: iterator.throw() settles pending next() instead of hanging.
		const ee4 = new EventEmitter();
		const it4 = EventEmitter.on(ee4, "data");
		const pendingNext = it4.next();
		await it4.throw(new Error("stop")).catch(() => {});
		let pendingErr = "";
		try {
			await pendingNext;
		} catch (e) {
			pendingErr = e.message;
		}

		({ captured, onceCounts, onCounts, targetClosed, pendingErr });
	`)
	m := val.(map[string]any)
	caps := m["captured"].([]any)
	if len(caps) != 1 || caps[0] != "async-fail" {
		t.Fatalf("captureRejections failed: %#v", m)
	}
	oc := m["onceCounts"].([]any)
	onc := m["onCounts"].([]any)
	if oc[0] != int64(0) || oc[1] != int64(0) || onc[0] != int64(0) || onc[1] != int64(0) {
		t.Fatalf("dangling listeners after re-entrant abort: once=%v on=%v", oc, onc)
	}
	if m["targetClosed"] != true || m["pendingErr"] != "stop" {
		t.Fatalf("events.on close/throw failed: %#v", m)
	}
}

func TestMargo442P2_GlobalsURLPathTimersStringDecoder(t *testing.T) {
	// Covers 2da2fa524f66, a3c44dd67b01, 8055c7332689, 2e015dbcdc5f, 53f9fbd1c4ba,
	// 701501700380, 5f226aa927a0, f333e5d7fbcd, 535c91f39d74, 66a121aadebc, 284cff29db94.
	val := evalP2JS(t, nodestdlib.Options{}, `
		const events = require("node:events");
		const { StringDecoder } = require("node:string_decoder");
		const timers = require("node:timers/promises");

		// 5f226aa927a0: loading path/posix FIRST still exposes posix.win32.
		const posixFirst = require("node:path/posix");
		const crossWinJoin = posixFirst.win32.join("a", "b");

		// 535c91f39d74: win32.normalize keeps relative ./C:/tmp/a relative.
		const w32 = require("node:path/win32");
		const normRelDrive = w32.normalize("./C:/tmp/a");
		const normRelDriveIsAbs = w32.isAbsolute(normRelDrive);

		// 2da2fa524f66: aborting old signal does not remove re-registered listener.
		const t1 = new EventTarget();
		const c1 = new AbortController();
		let n1 = 0;
		const f1 = () => n1++;
		t1.addEventListener("x", f1, { signal: c1.signal });
		t1.removeEventListener("x", f1);
		t1.addEventListener("x", f1);
		c1.abort();
		t1.dispatchEvent(new Event("x"));

		// a3c44dd67b01: listener removed during dispatch does not run; re-entrant once runs once.
		const t2 = new EventTarget();
		let n2 = 0;
		const f2 = () => n2++;
		t2.addEventListener("x", () => t2.removeEventListener("x", f2));
		t2.addEventListener("x", f2);
		t2.dispatchEvent(new Event("x"));

		const t3 = new EventTarget();
		let n3 = 0;
		t3.addEventListener("x", () => { n3++; if (n3 === 1) t3.dispatchEvent(new Event("x")); }, { once: true });
		t3.dispatchEvent(new Event("x"));

		// 8055c7332689: AbortSignal.any detaches listeners on surviving root signal after abort.
		const root = new AbortController();
		for (let i = 0; i < 5; i++) {
			const short = new AbortController();
			AbortSignal.any([root.signal, short.signal]);
			short.abort();
		}
		const leakedRootListeners = events.getEventListeners(root.signal, "abort").length;

		// 2e015dbcdc5f, 53f9fbd1c4ba, 701501700380: URL double slashes, invalid hosts, search '#'.
		const doubleSlashPath = new URL("https://example.com/a//b").pathname;
		const badHost1 = URL.canParse("https://bad host/a");
		const badHost2 = URL.canParse("http://[invalid]/");
		const u = new URL("https://example.com/");
		u.search = "q=a#b";
		const searchRoundTrip = new URL(u.href).searchParams.get("q");

		// 66a121aadebc: StringDecoder preserves U+FEFF at chunk boundary.
		const sd = new StringDecoder("utf8");
		const sdOut = sd.write(Buffer.from("a")) + sd.end(Buffer.from("\uFEFFb"));

		// 284cff29db94: timers/promises.setInterval with never-resolving Promise value still yields & aborts cleanly.
		const acInt = new AbortController();
		const neverP = new Promise(() => {});
		const intIt = timers.setInterval(1, neverP, { signal: acInt.signal });
		const firstTick = await intIt.next();
		const secondP = intIt.next();
		acInt.abort();
		let secondAborted = false;
		try {
			await secondP;
		} catch (e) {
			secondAborted = e.name === "AbortError" || e.code === "ABORT_ERR";
		}

		({
			crossWinJoin, normRelDrive, normRelDriveIsAbs,
			n1, n2, n3, leakedRootListeners,
			doubleSlashPath, badHost1, badHost2, searchRoundTrip,
			sdHasBOM: sdOut === "a\uFEFFb",
			firstTickIsPromise: firstTick.done === false && firstTick.value === neverP,
			secondAborted,
		});
	`)
	m := val.(map[string]any)
	if m["crossWinJoin"] != `a\b` || m["normRelDrive"] != `.\C:\tmp\a` || m["normRelDriveIsAbs"] != false {
		t.Fatalf("path P2 failure: %#v", m)
	}
	if m["n1"] != int64(1) || m["n2"] != int64(0) || m["n3"] != int64(1) || m["leakedRootListeners"] != int64(0) {
		t.Fatalf("EventTarget/AbortSignal P2 failure: %#v", m)
	}
	if m["doubleSlashPath"] != "/a//b" || m["badHost1"] != false || m["badHost2"] != false || m["searchRoundTrip"] != "a#b" {
		t.Fatalf("URL P2 failure: %#v", m)
	}
	if m["sdHasBOM"] != true || m["firstTickIsPromise"] != true || m["secondAborted"] != true {
		t.Fatalf("StringDecoder/timers P2 failure: %#v", m)
	}

	// f333e5d7fbcd: path.posix.resolve on Windows platform strips drive letter so result is POSIX absolute.
	wsWin, err := capstate.NewWindowState(capstate.StateOptions{WorkDirs: []string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wsWin.CloseResources() }()
	winPosixVal := evalP2JS(t, nodestdlib.Options{Platform: "win32", WindowState: wsWin}, `
		const p = require("node:path/posix");
		const origCwd = process.cwd;
		process.cwd = () => "C:\\repo\\src";
		const r = p.resolve("file.js");
		process.cwd = origCwd;
		({ r, isAbs: p.isAbsolute(r) });
	`)
	wm := winPosixVal.(map[string]any)
	if wm["isAbs"] != true || wm["r"] != "/repo/src/file.js" {
		t.Fatalf("path.posix.resolve on win32 returned non-absolute path: %#v", wm)
	}
}

func TestMargo442P2_UtilAndStreamShims(t *testing.T) {
	// Covers 7dbfbf5d8283, 1bebcad688e4, 860ae380f9cb, 855bf7c15060, cd0fe85d4c75,
	// 17c7e7785c52, 511500d22f9c, 78424d527769, f0f59e0900c9, ad1b0a49941b,
	// 99fa4c37f20b, d8ad2a6ff61a, 79bdf668e4fd, 8e3574907456, bf47ef93fc6b.
	val := evalP2JS(t, nodestdlib.Options{}, `
		const util = require("node:util");
		const assert = require("node:assert");
		const { Readable } = require("node:stream");
		const sp = require("node:stream/promises");
		const { ReadableStream, WritableStream } = require("node:stream/web");

		// 7dbfbf5d8283: re-promisifying a custom promisified function succeeds.
		function customFn() {}
		customFn[util.promisify.custom] = async x => x * 2;
		const p1 = util.promisify(customFn);
		const rePromisified = await util.promisify(p1)(21);

		// 1bebcad688e4: callbackify invokes synchronously, preserves receiver 'this', sets ERR_FALSY_VALUE_REJECTION.
		const obj = { n: 0, f: util.callbackify(async function () { return ++this.n; }) };
		let cbThisOk = false;
		await new Promise(resolve => {
			obj.f(function (err, v) { cbThisOk = (this === obj && v === 1); resolve(); });
			if (obj.n !== 1) throw new Error("callbackify did not start synchronously");
		});
		let falsyCode = "";
		await new Promise(resolve => {
			util.callbackify(async () => { throw 0; })((err) => { falsyCode = err && err.code; resolve(); });
		});

		// 860ae380f9cb & 855bf7c15060: util.format single arg & non-string first & %j error propagation.
		const fmtSingle = util.format("100%%");
		const fmtNonStr = util.format(1, "ok");
		let fmtJsonErr = "";
		try {
			util.format("%j", { toJSON() { throw new Error("invalid data"); } });
		} catch (e) {
			fmtJsonErr = e.message;
		}
		const cyc = {}; cyc.self = cyc;
		const fmtCyc = util.format("%j", cyc);

		// Deep equality fixes: cd0fe85d4c75, 17c7e7785c52, 511500d22f9c, 78424d527769, f0f59e0900c9, ad1b0a49941b.
		const looseObjPrim = util._isDeepEqual([], false, false) || util._isDeepEqual({ valueOf() { return 1; } }, 1, false);
		const sharedX = { n: 1 };
		const sharedRefEq = util.isDeepStrictEqual([sharedX, sharedX], [{ n: 1 }, { n: 1 }]);
		const sparseEq = util.isDeepStrictEqual(new Array(1), [undefined]);
		const arrExtra = [1]; arrExtra.extra = 2;
		const arrExtraEq = util.isDeepStrictEqual(arrExtra, [1]);
		const setDupEq = util.isDeepStrictEqual(new Set([{ x: 1 }, { x: 1 }]), new Set([{ x: 1 }, { x: 2 }]));
		const mapObjEq = util.isDeepStrictEqual(new Map([[{ id: 1 }, "a"]]), new Map([[{ id: 1 }, "a"]]));
		const errDiffEq = util.isDeepStrictEqual(new Error("first"), new Error("second"));
		const abDiffEq = util.isDeepStrictEqual(new ArrayBuffer(1), new ArrayBuffer(8));

		// 99fa4c37f20b: setEncoding decodes already-buffered bytes across UTF-8 boundary.
		const rEnc = new Readable({ read() {} });
		rEnc.push(Buffer.from([228, 184]));
		rEnc.setEncoding("utf8");
		rEnc.push(Buffer.from([173]));
		rEnc.push(null);
		const decodedStr = rEnc.read();

		// d8ad2a6ff61a: premature destroy rejects async iterator / toArray.
		const rPrem = new Readable({ read() { this.push("partial"); this.destroy(); } });
		let premIterCode = "";
		try {
			await rPrem.toArray();
		} catch (e) {
			premIterCode = e.code;
		}

		// 79bdf668e4fd: finished() called after premature close rejects with ERR_STREAM_PREMATURE_CLOSE.
		const rFin = new Readable({ read() {} });
		let finAfterCloseCode = "";
		const finDone = new Promise(resolve => {
			rFin.once("close", () => {
				sp.finished(rFin).catch(e => { finAfterCloseCode = e.code; resolve(); });
			});
		});
		rFin.destroy();
		await finDone;

		// 8e3574907456: ReadableStream cancel discards queue & releaseLock rejects old reader's pending read.
		const rs1 = new ReadableStream({ start(c) { c.enqueue(1); } });
		const rd1 = rs1.getReader();
		await rd1.cancel();
		const afterCancel = await rd1.read();

		let ctrl2;
		const rs2 = new ReadableStream({ start(c) { ctrl2 = c; } });
		const rd2a = rs2.getReader();
		const oldPending = rd2a.read();
		rd2a.releaseLock();
		let oldRejected = false;
		await oldPending.catch(() => { oldRejected = true; });
		const rd2b = rs2.getReader();
		const newPending = rd2b.read();
		ctrl2.enqueue("for-new");
		const newVal = (await newPending).value;

		// bf47ef93fc6b: WritableStream serializes writes/close across writer lock handoff.
		const order = [];
		let releaseWrite;
		const ws = new WritableStream({
			write(chunk) {
				order.push("start:" + chunk);
				return new Promise(r => { releaseWrite = () => { order.push("end:" + chunk); r(); }; });
			},
			close() {
				order.push("close");
			},
		});
		const w1 = ws.getWriter();
		const wp1 = w1.write("a");
		w1.releaseLock();
		const w2 = ws.getWriter();
		const cp2 = w2.close();
		await Promise.resolve();
		await Promise.resolve();
		releaseWrite();
		await wp1;
		await cp2;

		({
			rePromisified, cbThisOk, falsyCode,
			fmtSingle, fmtNonStr, fmtJsonErr, fmtCyc,
			looseObjPrim, sharedRefEq, sparseEq, arrExtraEq, setDupEq, mapObjEq, errDiffEq, abDiffEq,
			decodedStr, premIterCode, finAfterCloseCode,
			afterCancelDone: afterCancel.done, oldRejected, newVal,
			wsOrder: order.join(","),
		});
	`)
	m := val.(map[string]any)
	if m["rePromisified"] != int64(42) || m["cbThisOk"] != true || m["falsyCode"] != "ERR_FALSY_VALUE_REJECTION" {
		t.Fatalf("promisify/callbackify P2 failed: %#v", m)
	}
	if m["fmtSingle"] != "100%%" || m["fmtNonStr"] != "1 ok" || m["fmtJsonErr"] != "invalid data" || m["fmtCyc"] != "[Circular]" {
		t.Fatalf("util.format P2 failed: %#v", m)
	}
	if m["looseObjPrim"] != false || m["sharedRefEq"] != true || m["sparseEq"] != false || m["arrExtraEq"] != false ||
		m["setDupEq"] != false || m["mapObjEq"] != true || m["errDiffEq"] != false || m["abDiffEq"] != false {
		t.Fatalf("deepEqual P2 failed: %#v", m)
	}
	if m["decodedStr"] != "中" || m["premIterCode"] != "ERR_STREAM_PREMATURE_CLOSE" || m["finAfterCloseCode"] != "ERR_STREAM_PREMATURE_CLOSE" {
		t.Fatalf("Node stream P2 failed: %#v", m)
	}
	if m["afterCancelDone"] != true || m["oldRejected"] != true || m["newVal"] != "for-new" || m["wsOrder"] != "start:a,end:a,close" {
		t.Fatalf("Web stream P2 failed: %#v", m)
	}
}

func TestMargo442P2_OptionsAndProcess(t *testing.T) {
	// ba00f5454de7: Install(independentBase, nil, opts) still resolves stdlib & bootstraps process.
	bIndep, err := nodestdlib.Install(mode.NewStaticRegistry(nil), nil, nodestdlib.Options{})
	if err != nil {
		t.Fatalf("Install(indep, nil): %v", err)
	}
	sessIndep, err := mode.New(bIndep.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatal(err)
	}
	defer sessIndep.Close()
	if err := bIndep.BootstrapSession(context.Background(), sessIndep); err != nil {
		t.Fatalf("BootstrapSession(indep): %v", err)
	}
	resIndep, err := sessIndep.Submit(context.Background(), mode.Request{Code: `typeof require("node:process").cwd`})
	if err != nil || resIndep.Value != "function" {
		t.Fatalf("independent base failed to resolve node:process: (%+v, %v)", resIndep, err)
	}

	// 604c7f29cc2c: PreserveHostProcess=true still allows require("node:process") and import("node:process")
	// returning the exact same singleton as require("process") and globalThis.process.
	wsDir := t.TempDir()
	hcRes, err := hostcap.Build(context.Background(), hostcap.FullLocal(), hostcap.ApplyOptions{
		WorkDir:        wsDir,
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hcRes.Close()
	bPres, err := nodestdlib.Install(hcRes.Registry, hcRes.Static, nodestdlib.Options{
		HostCaps:            hcRes.Caps,
		WindowState:         hcRes.WindowState,
		PreserveHostProcess: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sessPres, err := mode.New(bPres.ApplyModeOptions(hcRes.ApplyModeOptions(mode.Options{})))
	if err != nil {
		t.Fatal(err)
	}
	defer sessPres.Close()
	for _, script := range hcRes.BootstrapScripts {
		if _, err := sessPres.Submit(context.Background(), mode.Request{Code: script, Internal: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := bPres.BootstrapSession(context.Background(), sessPres); err != nil {
		t.Fatal(err)
	}
	resPres, err := sessPres.Submit(context.Background(), mode.Request{Code: `
		const pBare = require("process");
		const pNode = require("node:process");
		const pImp = (await import("node:process")).default;
		({ sameBareNode: pBare === pNode, sameGlobal: pNode === globalThis.process, sameImp: pImp === pNode });
	`})
	if err != nil || resPres.Status != mode.StatusCompleted {
		t.Fatalf("PreserveHostProcess node:process failed: (%+v, %v)", resPres, err)
	}
	pm := resPres.Value.(map[string]any)
	if pm["sameBareNode"] != true || pm["sameGlobal"] != true || pm["sameImp"] != true {
		t.Fatalf("PreserveHostProcess did not share singleton: %#v", pm)
	}

	// 6914d6c0255f: Alias "events/index.js" returns exact same constructor singleton as "node:events".
	aliasVal := evalP2JS(t, nodestdlib.Options{}, `
		const E = require("node:events");
		const Alias = require("events/index.js");
		const e = new E();
		({ same: E === Alias, inst: e instanceof Alias });
	`)
	am := aliasVal.(map[string]any)
	if am["same"] != true || am["inst"] != true {
		t.Fatalf("events/index.js alias created second instance: %#v", am)
	}

	// 323f9799e7ab, ea445bc69daa, d472f6a84207:
	// - Case-insensitive window hides ExtraSecretEnvVars under alternate casing.
	// - Non-RunMode hides WindowState.Argv().
	// - Standalone Env without WindowState persists process.env writes.
	caseInsensitive := true
	wsCI, err := capstate.NewWindowState(capstate.StateOptions{
		WorkDirs:           []string{wsDir},
		EnvCaseInsensitive: &caseInsensitive,
		InitialEnv:         []string{"PROJECT_SETTING=private-value-123456"},
		Argv:               []string{"doro", "task.js", "private-input"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wsCI.CloseResources() }()
	procVal := evalP2JS(t, nodestdlib.Options{
		HostCaps:           capstate.HostCaps{Env: true},
		WindowState:        wsCI,
		ExtraSecretEnvVars: []string{"PROJECT_SETTING"},
		RunMode:            false,
	}, `
		const p = require("node:process");
		({
			upper: p.env.PROJECT_SETTING === undefined ? null : p.env.PROJECT_SETTING,
			lower: p.env.project_setting === undefined ? null : p.env.project_setting,
			argvLen: p.argv.length,
			argv0: p.argv[0],
		});
	`)
	prm := procVal.(map[string]any)
	if prm["upper"] != nil || prm["lower"] != nil {
		t.Fatalf("case-insensitive hidden env leaked: %#v", prm)
	}
	if prm["argvLen"] != int64(1) || prm["argv0"] != "doro" {
		t.Fatalf("non-RunMode process.argv leaked script args: %#v", prm)
	}

	noWSVal := evalP2JS(t, nodestdlib.Options{HostCaps: capstate.HostCaps{Env: true}}, `
		const p = require("node:process");
		p.env.APP_MODE = "test";
		({ got: p.env.APP_MODE, hasKey: Object.keys(p.env).includes("APP_MODE") });
	`)
	nm := noWSVal.(map[string]any)
	if nm["got"] != "test" || nm["hasKey"] != true {
		t.Fatalf("standalone Env without WindowState dropped assignment: %#v", nm)
	}
}

func TestMargo442P2_ChildProcessCaptureSecretsTimeoutAndSpawnOrder(t *testing.T) {
	wsDir := t.TempDir()
	ws, err := capstate.NewWindowState(capstate.StateOptions{
		WorkDirs:   []string{wsDir},
		InitialEnv: []string{"PATH=" + os.Getenv("PATH"), "TAG=first", "LATE_FLAG=super-secret-value-987654321"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseResources() }()

	// 5a9dec2d88ad + b94adaea0073: async execFile freezes env/cwd at invocation time
	// before subsequent JS statements mutate process.env.
	// 6ca267daaf3e: secret registered during approval callback is stripped from child env & output.
	// 36c161a04d23: spawn emits stdout/stderr "end" strictly before child "close".
	// faa530e67217: started command timeout leaves receipt open so Finalize marks HasUnknownWrite.
	var cmdStr, argsJSON, sleepCmd, sleepArgsJSON string
	if runtime.GOOS == "windows" {
		cmdStr = "cmd.exe"
		argsJSON = `["/c", "echo %TAG%:%LATE_FLAG%"]`
		sleepCmd = "ping.exe"
		sleepArgsJSON = `["-n", "5", "127.0.0.1"]`
	} else {
		cmdStr = "/bin/sh"
		argsJSON = `["-c", "printf '%s:%s' \"$TAG\" \"$LATE_FLAG\""]`
		sleepCmd = "/bin/sh"
		sleepArgsJSON = `["-c", "sleep 5"]`
	}

	eng := &approval.Engine{
		Mode: approval.ModeMutating,
		Decider: approval.DeciderFunc(func(_ context.Context, act approval.Action) (approval.Reply, error) {
			// Register LATE_FLAG's value into vault DURING approval callback (6ca267daaf3e).
			if ws.Vault() != nil {
				ws.Vault().Put("late", "super-secret-value-987654321")
			}
			return approval.Reply{Decision: approval.AllowOnce}, nil
		}),
	}

	b, err := nodestdlib.Build(nodestdlib.Options{
		HostCaps:    capstate.HostCaps{Exec: true, Env: true, FS: capstate.FSReadWrite},
		WindowState: ws,
		Approval:    eng,
	})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := mode.New(b.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := b.BootstrapSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}

	// Test 1: CaptureContext env freeze + post-approval secret scrubbing + spawn close-after-end order.
	res1, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const cp = require("node:child_process");
			const util = require("node:util");
			const execFileP = util.promisify(cp.execFile);

			const pending = execFileP(` + `"` + cmdStr + `"` + `, ` + argsJSON + `, { encoding: "utf8" });
			process.env.TAG = "second";
			const out = (await pending).stdout.trim();

			const events = [];
			const child = cp.spawn(` + `"` + cmdStr + `"` + `, ` + (func() string {
			if runtime.GOOS == "windows" {
				return `["/c", "rem"]`
			}
			return `["-c", "true"]`
		}()) + `);
			child.stdout.on("end", () => events.push("stdout:end"));
			child.stderr.on("end", () => events.push("stderr:end"));
			await new Promise(resolve => {
				child.on("close", () => { events.push("close"); resolve(); });
			});

			({ out, events });
		`,
	})
	if err != nil || res1.Status != mode.StatusCompleted {
		t.Fatalf("child_process P2 turn 1 failed: (%+v, %v)", res1, err)
	}
	m1 := res1.Value.(map[string]any)
	outStr := m1["out"].(string)
	if !strings.HasPrefix(outStr, "first:") {
		t.Fatalf("async execFile did not freeze TAG=first at invocation time: got %q", outStr)
	}
	if strings.Contains(outStr, "super-secret-value-987654321") {
		t.Fatalf("post-approval vault secret leaked into child env/output: %q", outStr)
	}
	evList := m1["events"].([]any)
	if len(evList) != 3 || evList[2] != "close" {
		t.Fatalf("spawn emitted close before stdout/stderr end: %v", evList)
	}

	// Test 2: Started command timeout leaves mutating receipt un-finalized -> HasUnknownWrite == true.
	col := receipts.NewCollector(receipts.Options{})
	tCtx := receipts.WithCollector(context.Background(), col)
	res2, err := sess.Submit(tCtx, mode.Request{
		Code: `
			const cp = require("node:child_process");
			let errCode = "";
			try {
				await new Promise((resolve, reject) => {
					cp.execFile(` + `"` + sleepCmd + `"` + `, ` + sleepArgsJSON + `, { timeout: 100 }, (err) => {
						if (err) reject(err); else resolve();
					});
				});
			} catch (e) {
				errCode = e.code || "";
			}
			errCode;
		`,
	})
	if err != nil || res2.Status != mode.StatusCompleted {
		t.Fatalf("timeout test failed: (%+v, %v)", res2, err)
	}
	summary := col.Finalize(false)
	if !summary.HasUnknownWrite {
		t.Fatalf("expected HasUnknownWrite=true on started command timeout, got summary=%+v", summary)
	}

	// Test 3 (cf2ab5aa722c): Default CWD replaced with symlink during approval triggers ERR_DORO_CONFLICT.
	dirA := filepath.Join(wsDir, "dirA")
	dirB := filepath.Join(wsDir, "dirB")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(wsDir, ".sym-probe-dir")
	if err := os.Symlink(dirB, probe); err == nil {
		_ = os.Remove(probe)
		wsSwap, err := capstate.NewWindowState(capstate.StateOptions{
			WorkDirs:   []string{dirA},
			InitialEnv: []string{"PATH=" + os.Getenv("PATH")},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = wsSwap.CloseResources() }()
		swapEng := &approval.Engine{
			Mode: approval.ModeMutating,
			Decider: approval.DeciderFunc(func(_ context.Context, _ approval.Action) (approval.Reply, error) {
				_ = os.Rename(dirA, filepath.Join(wsDir, "dirA_moved"))
				_ = os.Symlink(dirB, dirA)
				return approval.Reply{Decision: approval.AllowOnce}, nil
			}),
		}
		bSwap, err := nodestdlib.Build(nodestdlib.Options{
			HostCaps:    capstate.HostCaps{Exec: true},
			WindowState: wsSwap,
			Approval:    swapEng,
		})
		if err != nil {
			t.Fatal(err)
		}
		sessSwap, err := mode.New(bSwap.ApplyModeOptions(mode.Options{}))
		if err != nil {
			t.Fatal(err)
		}
		defer sessSwap.Close()
		if err := bSwap.BootstrapSession(context.Background(), sessSwap); err != nil {
			t.Fatal(err)
		}
		resSwap, err := sessSwap.Submit(context.Background(), mode.Request{
			Code: `
				const cp = require("node:child_process");
				let msg = "";
				try {
					await new Promise((resolve, reject) => {
						cp.execFile(` + `"` + cmdStr + `"` + `, ` + argsJSON + `, (err) => err ? reject(err) : resolve());
					});
				} catch (e) {
					msg = String(e.message || e);
				}
				msg;
			`,
		})
		if err != nil || resSwap.Status != mode.StatusCompleted {
			t.Fatalf("cwd swap turn failed: (%+v, %v)", resSwap, err)
		}
		if !strings.Contains(resSwap.Value.(string), "ERR_DORO_CONFLICT") {
			t.Fatalf("expected ERR_DORO_CONFLICT when default CWD swapped during approval, got %q", resSwap.Value)
		}
	}
}
