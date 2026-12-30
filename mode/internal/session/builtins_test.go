package session_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode/internal/modules"
	"github.com/klarkxy/doro/mode/internal/session"
)

func TestBuiltins_ResultHistoryUnderscoreErrorAndTurnN(t *testing.T) {
	sess, err := session.New(session.Options{
		MaxResultBytes: 128, // force preview truncation to verify _n preserves full live JS value
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	// Turn 1: successful result -> _ and _1 both set.
	r1, err := sess.Submit(context.Background(), session.Request{Code: `10 + 5`})
	if err != nil || r1.TurnSeq != 1 || r1.Value != int64(15) {
		t.Fatalf("turn 1 = (%+v, %v)", r1, err)
	}

	// Turn 2: use _ and _1; return large string so Result is truncated while _2 keeps full value.
	r2, err := sess.Submit(context.Background(), session.Request{
		Code: `const prevOk = (_ === 15 && _1 === 15); "A".repeat(400)`,
	})
	if err != nil || r2.TurnSeq != 2 || !r2.Truncated {
		t.Fatalf("turn 2 = (%+v, %v), want Truncated=true", r2, err)
	}

	// Turn 3: verify full untruncated string is intact in _ and _2.
	r3, err := sess.Submit(context.Background(), session.Request{
		Code: `({ prevOk, uLen: _.length, n2Len: _2.length, n1: _1 })`,
	})
	if err != nil || r3.TurnSeq != 3 {
		t.Fatalf("turn 3 = (%+v, %v)", r3, err)
	}
	want3 := map[string]any{"prevOk": true, "uLen": int64(400), "n2Len": int64(400), "n1": int64(15)}
	if !reflect.DeepEqual(r3.Value, want3) {
		t.Fatalf("turn 3 value = %#v, want %#v", r3.Value, want3)
	}

	// Turn 4: statement-only turn (HasResult: false) must NOT overwrite _.
	r4, err := sess.Submit(context.Background(), session.Request{Code: `const stmtOnly = 99;`})
	if err != nil || r4.HasResult || r4.TurnSeq != 4 {
		t.Fatalf("turn 4 = (%+v, %v)", r4, err)
	}

	// Turn 5: runtime error must NOT overwrite _, and MUST set _error.
	r5, err5 := sess.Submit(context.Background(), session.Request{Code: `throw new Error("boom-5")`})
	if !errors.Is(err5, session.ErrRuntime) || r5.TurnSeq != 5 {
		t.Fatalf("turn 5 = (%+v, %v), want ErrRuntime TurnSeq=5", r5, err5)
	}

	// Turn 6: verify _ still holds turn 3's object, _error holds boom-5, _5 was not set.
	r6, err := sess.Submit(context.Background(), session.Request{
		Code: `({ uN1: _.n1, errMsg: _error && _error.message, has5: typeof _5 })`,
	})
	if err != nil || r6.TurnSeq != 6 {
		t.Fatalf("turn 6 = (%+v, %v)", r6, err)
	}
	want6 := map[string]any{"uN1": int64(15), "errMsg": "boom-5", "has5": "undefined"}
	if !reflect.DeepEqual(r6.Value, want6) {
		t.Fatalf("turn 6 value = %#v, want %#v", r6.Value, want6)
	}

	// Turn 7: syntax error must NOT overwrite _, and MUST update _error.
	r7, err7 := sess.Submit(context.Background(), session.Request{Code: `const = ;`})
	if !errors.Is(err7, session.ErrSyntax) || r7.TurnSeq != 7 {
		t.Fatalf("turn 7 = (%+v, %v), want ErrSyntax TurnSeq=7", r7, err7)
	}
	r8, err := sess.Submit(context.Background(), session.Request{
		Code: `({ uErrMsg: _.errMsg, errContains: String(_error) })`,
	})
	if err != nil || r8.TurnSeq != 8 {
		t.Fatalf("turn 8 = (%+v, %v)", r8, err)
	}
	m8 := r8.Value.(map[string]any)
	if m8["uErrMsg"] != "boom-5" || !strings.Contains(fmt.Sprint(m8["errContains"]), "SyntaxError") {
		t.Fatalf("turn 8 mismatch: %#v", m8)
	}

	// Turn 9: rejected Promise must NOT overwrite _, and MUST update _error.
	_, err9 := sess.Submit(context.Background(), session.Request{Code: `await Promise.reject(new TypeError("async-bad"))`})
	if !errors.Is(err9, session.ErrRuntime) {
		t.Fatalf("turn 9 err = %v, want ErrRuntime", err9)
	}
	r10, err := sess.Submit(context.Background(), session.Request{
		Code: `({ prevStill8: _.uErrMsg === "boom-5", errMsg: _error && _error.message })`,
	})
	if err != nil || !reflect.DeepEqual(r10.Value, map[string]any{"prevStill8": true, "errMsg": "async-bad"}) {
		t.Fatalf("turn 10 = (%+v, %v)", r10, err)
	}

	// Turn 11: user assigns _ directly (Node REPL semantics) -> stops auto-overwriting _, while _n keeps recording.
	if _, err := sess.Submit(context.Background(), session.Request{Code: `_ = "user-owned"`}); err != nil {
		t.Fatalf("turn 11 assign _: %v", err)
	}
	r12, err := sess.Submit(context.Background(), session.Request{Code: `777`})
	if err != nil || r12.TurnSeq != 12 || r12.Value != int64(777) {
		t.Fatalf("turn 12 = (%+v, %v)", r12, err)
	}
	r13, err := sess.Submit(context.Background(), session.Request{Code: `({ underscore: _, n12: _12 })`})
	if err != nil || !reflect.DeepEqual(r13.Value, map[string]any{"underscore": "user-owned", "n12": int64(777)}) {
		t.Fatalf("turn 13 = (%+v, %v), want underscore=user-owned n12=777", r13, err)
	}

	// Separate session: const _ = ... also stops auto-overwriting _ and enforces const.
	sess2, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New 2: %v", err)
	}
	defer sess2.Close()
	if _, err := sess2.Submit(context.Background(), session.Request{Code: `const _ = 42`}); err != nil {
		t.Fatalf("const _ failed: %v", err)
	}
	if _, err := sess2.Submit(context.Background(), session.Request{Code: `999`}); err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	chk, err := sess2.Submit(context.Background(), session.Request{Code: `({ u: _, n2: _2 })`})
	if err != nil || !reflect.DeepEqual(chk.Value, map[string]any{"u": int64(42), "n2": int64(999)}) {
		t.Fatalf("const _ check = (%+v, %v)", chk, err)
	}
	if _, err := sess2.Submit(context.Background(), session.Request{Code: `_ = 100`}); !errors.Is(err, session.ErrRuntime) {
		t.Fatalf("reassigning const _ should fail with TypeError, got %v", err)
	}
}

type fakePackageLoader struct {
	files map[string][]byte
	pkgs  []string
}

func (f *fakePackageLoader) Load(vp string) ([]byte, error) {
	if b, ok := f.files[vp]; ok {
		return b, nil
	}
	return nil, modules.ErrModuleNotFound
}

func (f *fakePackageLoader) ListPackages() []string {
	return append([]string(nil), f.pkgs...)
}

func TestBuiltins_HelpDirRequireIntrospectionAndNoSideEffects(t *testing.T) {
	loader := &fakePackageLoader{
		files: map[string][]byte{
			"/node_modules/tiny-math/index.js": []byte(`exports.add = (a, b) => a + b;`),
		},
		pkgs: []string{"tiny-math", "../escape-attempt", "C:\\Windows\\secret"},
	}
	reg := modules.NewStaticRegistry(loader)
	if err := reg.RegisterNativeWithDescription("fs", "Sandboxed workspace file operations", map[string]any{
		"read": session.NewHostFunc(session.HostFuncOptions{
			Name:        "fs.read",
			Description: "read(path) -> Promise<string>: read UTF-8 text file within workspace",
		}, func(_ context.Context, args []any) (any, error) {
			return "contents:" + fmt.Sprint(args[0]), nil
		}),
		"write": session.NewHostFunc(session.HostFuncOptions{
			Name:        "fs.write",
			Description: "write(path, content) -> Promise<void>: write UTF-8 text file",
		}, func(_ context.Context, _ []any) (any, error) {
			return nil, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNativeWithDescription: %v", err)
	}
	if err := reg.RegisterPackage("helpers", map[string]string{
		"index.js": `exports.greet = name => "hi " + name;`,
	}); err != nil {
		t.Fatalf("RegisterPackage: %v", err)
	}

	sess, err := session.New(session.Options{
		Modules: reg,
		UnavailableCapabilities: []session.UnavailableCapability{
			{Name: "net", Reason: "network access disabled (pass --preset web to enable)"},
		},
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	// 1. Model discovers available modules, descriptions, exports, and unavailable reasons using ONLY help().
	resHelp, err := sess.Submit(context.Background(), session.Request{Code: `help()`})
	if err != nil {
		t.Fatalf("help() failed: %v", err)
	}
	helpStr := fmt.Sprint(resHelp.Value)
	for _, want := range []string{
		"fs (native)",
		"Sandboxed workspace file operations",
		"read, write",
		"helpers (package)",
		"tiny-math (package)",
		"net: unavailable (network access disabled",
		"sleep(ms)",
		"exit([code])",
	} {
		if !strings.Contains(helpStr, want) {
			t.Fatalf("help() missing %q:\n%s", want, helpStr)
		}
	}
	// Ensure invalid/host-path entries from PackageLister are NEVER exposed.
	if strings.Contains(helpStr, "escape-attempt") || strings.Contains(helpStr, "Windows") {
		t.Fatalf("help() leaked unsafe package name:\n%s", helpStr)
	}

	// 2. help("fs"), help("net"), help(require("fs")), help(fn)
	resModHelp, err := sess.Submit(context.Background(), session.Request{
		Code: `
			const byName = help("fs");
			const unavail = help("net");
			const fsMod = require("fs");
			const byObj = help(fsMod);
			const fnCopy = fsMod.read;
			const byFn = help(fnCopy);
			({ byName, unavail, byObj, byFn })
		`,
	})
	if err != nil {
		t.Fatalf("detailed help() failed: %v", err)
	}
	hm := resModHelp.Value.(map[string]any)
	if !strings.Contains(fmt.Sprint(hm["byName"]), "read(path) -> Promise<string>") {
		t.Fatalf("help('fs') = %v", hm["byName"])
	}
	if !strings.Contains(fmt.Sprint(hm["unavail"]), "network access disabled") {
		t.Fatalf("help('net') = %v", hm["unavail"])
	}
	if !strings.Contains(fmt.Sprint(hm["byObj"]), "Sandboxed workspace file operations") ||
		!strings.Contains(fmt.Sprint(hm["byObj"]), "write(path, content)") {
		t.Fatalf("help(fsMod) = %v", hm["byObj"])
	}
	if !strings.Contains(fmt.Sprint(hm["byFn"]), "fs.read (async): read(path) -> Promise<string>") {
		t.Fatalf("help(fnCopy) = %v", hm["byFn"])
	}

	// 3. require.available() and require.list() without leaking host paths.
	resReq, err := sess.Submit(context.Background(), session.Request{
		Code: `
			const avail = require.available();
			const loadedBefore = require.list();
			require("helpers");
			const loadedAfter = require.list();
			({ avail, loadedBefore, loadedAfter })
		`,
	})
	if err != nil {
		t.Fatalf("require introspection failed: %v", err)
	}
	rm := resReq.Value.(map[string]any)
	wantAvail := []any{"fs", "helpers", "tiny-math"}
	if !reflect.DeepEqual(rm["avail"], wantAvail) {
		t.Fatalf("require.available() = %#v, want %#v", rm["avail"], wantAvail)
	}
	if !reflect.DeepEqual(rm["loadedBefore"], []any{"fs"}) {
		t.Fatalf("require.list() before = %#v, want [fs]", rm["loadedBefore"])
	}
	if !reflect.DeepEqual(rm["loadedAfter"], []any{"/node_modules/helpers/index.js", "fs"}) {
		t.Fatalf("require.list() after = %#v", rm["loadedAfter"])
	}

	// 4. dir() lists user bindings + builtins; circular refs, throwing getters, and Proxy traps NEVER execute!
	resSafe, err := sess.Submit(context.Background(), session.Request{
		Code: `
			let getterCalls = 0;
			let trapCalls = 0;
			const circ = { a: 1 };
			circ.self = circ;

			const withGetter = {
				ok: 42,
				get boom() { getterCalls++; throw new Error("getter must not run"); }
			};

			const trapHandler = {
				get() { trapCalls++; throw new Error("get trap"); },
				ownKeys() { trapCalls++; throw new Error("ownKeys trap"); },
				getOwnPropertyDescriptor() { trapCalls++; throw new Error("desc trap"); },
				getPrototypeOf() { trapCalls++; throw new Error("proto trap"); },
				has() { trapCalls++; throw new Error("has trap"); }
			};
			const toxicProxy = new Proxy({ secret: 1 }, trapHandler);
			const rev = Proxy.revocable({}, trapHandler);
			rev.revoke();
			const nestedProxy = { inner: toxicProxy, revoked: rev.proxy };

			const huge = {};
			for (let i = 0; i < 400; i++) huge["k" + i] = i;

			const globalDir = dir();
			const getterDir = dir(withGetter);
			const proxyDir = dir(toxicProxy);
			const revokedDir = dir(rev.proxy);
			const hugeDir = dir(huge);

			const circHelp = help(circ);
			const getterHelp = help(withGetter);
			const proxyHelp = help(toxicProxy);
			const revokedHelp = help(rev.proxy);
			const nestedHelp = help(nestedProxy);
			const hugeHelp = help(huge);

			({
				getterCalls,
				trapCalls,
				hasCircInGlobalDir: globalDir.includes("circ") && globalDir.includes("help") && globalDir.includes("_"),
				getterDir,
				proxyDir,
				revokedDir,
				hugeDirLen: hugeDir.length,
				circHelp,
				getterHelp,
				proxyHelp,
				revokedHelp,
				nestedHelp,
				hugeHelpLen: hugeHelp.length
			})
		`,
	})
	if err != nil {
		t.Fatalf("safety test failed: %v", err)
	}
	sm := resSafe.Value.(map[string]any)
	if sm["getterCalls"] != int64(0) || sm["trapCalls"] != int64(0) {
		t.Fatalf("side effects invoked! getterCalls=%v trapCalls=%v", sm["getterCalls"], sm["trapCalls"])
	}
	if sm["hasCircInGlobalDir"] != true {
		t.Fatalf("global dir() missing expected symbols")
	}
	if !reflect.DeepEqual(sm["getterDir"], []any{"boom", "ok"}) {
		t.Fatalf("dir(withGetter) = %#v", sm["getterDir"])
	}
	if !reflect.DeepEqual(sm["proxyDir"], []any{"[Proxy]"}) || !reflect.DeepEqual(sm["revokedDir"], []any{"[Proxy]"}) {
		t.Fatalf("dir(proxy) = %#v / %#v", sm["proxyDir"], sm["revokedDir"])
	}
	if !strings.Contains(fmt.Sprint(sm["circHelp"]), "[Circular]") {
		t.Fatalf("help(circ) missing [Circular]: %v", sm["circHelp"])
	}
	if !strings.Contains(fmt.Sprint(sm["getterHelp"]), "boom: [Getter]") {
		t.Fatalf("help(withGetter) missing [Getter]: %v", sm["getterHelp"])
	}
	if !strings.Contains(fmt.Sprint(sm["proxyHelp"]), "[Proxy") || !strings.Contains(fmt.Sprint(sm["revokedHelp"]), "[Proxy") {
		t.Fatalf("help(proxy) = %v / %v", sm["proxyHelp"], sm["revokedHelp"])
	}
	if !strings.Contains(fmt.Sprint(sm["nestedHelp"]), "inner: [Proxy]") || !strings.Contains(fmt.Sprint(sm["nestedHelp"]), "revoked: [Proxy]") {
		t.Fatalf("help(nestedProxy) = %v", sm["nestedHelp"])
	}
	if sm["hugeDirLen"].(int64) > 201 || sm["hugeHelpLen"].(int64) > 16*1024 {
		t.Fatalf("huge object inspection not bounded: dirLen=%v helpLen=%v", sm["hugeDirLen"], sm["hugeHelpLen"])
	}
}

func TestBuiltins_SleepSoftInterruptAndExitSemantics(t *testing.T) {
	t.Run("SleepResolvesValidatesAndCancelsCleanly", func(t *testing.T) {
		runtime.GC()
		baseline := runtime.NumGoroutine()

		entered := make(chan struct{})
		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"mark": session.NewSyncFunc("p.mark", func(context.Context, []any) (any, error) {
				close(entered)
				return nil, nil
			}),
		})

		sess, err := session.New(session.Options{Modules: reg, InterruptGrace: 100 * time.Millisecond})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		// Normal sleep + zero sleep + invalid arg rejection.
		res, err := sess.Submit(context.Background(), session.Request{
			Code: `
				const t0 = Date.now();
				await sleep(25);
				const dt = Date.now() - t0;
				await sleep(0);
				await sleep();
				let badMsg = "";
				try { await sleep(-5); } catch (e) { badMsg = e.message; }
				let strMsg = "";
				try { await sleep("10"); } catch (e) { strMsg = e.message; }
				({ dt, badMsg, strMsg })
			`,
		})
		if err != nil {
			t.Fatalf("sleep normal test failed: %v", err)
		}
		m := res.Value.(map[string]any)
		if m["dt"].(int64) < 15 || !strings.Contains(fmt.Sprint(m["badMsg"]), "non-negative") || !strings.Contains(fmt.Sprint(m["strMsg"]), "non-negative") {
			t.Fatalf("sleep results mismatch: %#v", m)
		}

		// Long sleep soft-interrupted via InterruptTop -> session & vars survive, no leaked timers/goroutines.
		errCh := make(chan error, 1)
		resCh := make(chan session.Result, 1)
		go func() {
			r, e := sess.Submit(context.Background(), session.Request{
				Code: `const keptBeforeSleep = "ok"; require("p").mark(); await sleep(30000); globalThis.afterSleep = true;`,
			})
			resCh <- r
			errCh <- e
		}()
		waitCh(t, entered, "sleep entered")
		if !sess.InterruptTop() {
			t.Fatalf("InterruptTop returned false")
		}
		rInt := <-resCh
		eInt := <-errCh
		if !errors.Is(eInt, session.ErrInterrupted) || rInt.SessionClosed || sess.Closed() {
			t.Fatalf("sleep interrupt = (%+v, %v), want soft interrupt", rInt, eInt)
		}

		chk, err := sess.Submit(context.Background(), session.Request{Code: `[keptBeforeSleep, typeof globalThis.afterSleep]`})
		if err != nil || !reflect.DeepEqual(chk.Value, []any{"ok", "undefined"}) {
			t.Fatalf("post-sleep-interrupt check = (%+v, %v)", chk, err)
		}
		_ = sess.Close()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			runtime.GC()
			if runtime.NumGoroutine() <= baseline+2 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("goroutine leak after sleep soft interrupt: baseline=%d current=%d", baseline, runtime.NumGoroutine())
	})

	t.Run("ExitSyncAsyncUncatchableAndOnExitSafeToClose", func(t *testing.T) {
		var (
			mu    sync.Mutex
			codes []int
		)
		sess, err := session.New(session.Options{
			OnExit: func(code int) {
				mu.Lock()
				codes = append(codes, code)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		if _, err := sess.Submit(context.Background(), session.Request{Code: `123`}); err != nil {
			t.Fatalf("seed _: %v", err)
		}

		// Sync exit inside try/catch/finally stops execution immediately without running catch/finally.
		r1, err := sess.Submit(context.Background(), session.Request{
			Code: `
				var reachedAfterExit = false;
				try {
					exit(0);
					reachedAfterExit = true;
				} catch (e) {
					reachedAfterExit = true;
				} finally {
					reachedAfterExit = true;
				}
			`,
		})
		if err != nil || r1.Status != session.StatusCompleted || !r1.ExitRequested || r1.ExitCode != 0 {
			t.Fatalf("sync exit(0) = (%+v, %v)", r1, err)
		}

		// Frontend chose not to close; VM stays clean, _ still 123, subsequent code never ran.
		chk, err := sess.Submit(context.Background(), session.Request{Code: `[reachedAfterExit, _]`})
		if err != nil || !reflect.DeepEqual(chk.Value, []any{false, int64(123)}) {
			t.Fatalf("post-exit check = (%+v, %v)", chk, err)
		}

		// Async exit after await sleep() works cleanly too.
		r2, err := sess.Submit(context.Background(), session.Request{
			Code: `await sleep(5); exit(7); globalThis.afterAsyncExit = true;`,
		})
		if err != nil || r2.Status != session.StatusCompleted || !r2.ExitRequested || r2.ExitCode != 7 {
			t.Fatalf("async exit(7) = (%+v, %v)", r2, err)
		}
		chk2, err := sess.Submit(context.Background(), session.Request{Code: `typeof globalThis.afterAsyncExit`})
		if err != nil || chk2.Value != "undefined" {
			t.Fatalf("afterAsyncExit = (%+v, %v)", chk2, err)
		}

		// Invalid exit code throws TypeError.
		if _, err := sess.Submit(context.Background(), session.Request{Code: `exit("bad")`}); !errors.Is(err, session.ErrRuntime) {
			t.Fatalf("exit('bad') err = %v, want ErrRuntime", err)
		}

		mu.Lock()
		gotCodes := append([]int(nil), codes...)
		mu.Unlock()
		if !reflect.DeepEqual(gotCodes, []int{0, 7}) {
			t.Fatalf("OnExit codes = %v, want [0 7]", gotCodes)
		}

		// OnExit callback calling sess.Close() directly must not deadlock.
		var sessClose *session.Session
		sessClose, err = session.New(session.Options{
			OnExit: func(int) {
				_ = sessClose.Close()
			},
		})
		if err != nil {
			t.Fatalf("session.New close: %v", err)
		}
		rClose, err := sessClose.Submit(context.Background(), session.Request{Code: `exit(2)`})
		if err != nil || !rClose.ExitRequested || rClose.ExitCode != 2 || !sessClose.Closed() {
			t.Fatalf("OnExit Close = (%+v, %v) closed=%v", rClose, err, sessClose.Closed())
		}
	})
}

func TestBuiltins_ActionableMisuseHints(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("fs", map[string]any{
		"read": session.NewFunc("fs.read", func(context.Context, []any) (any, error) { return "ok", nil }),
	})
	_ = reg.RegisterNative("exec", map[string]any{
		"run": session.NewFunc("exec.run", func(context.Context, []any) (any, error) { return "ok", nil }),
	})

	sess, err := session.New(session.Options{
		Modules: reg,
		UnavailableCapabilities: []session.UnavailableCapability{
			{Name: "net", Reason: "disabled by default"},
		},
		MisuseHints: []session.MisuseHint{
			{Module: "fs", Member: "customWrong", Message: "use fs.read(path) instead of fs.customWrong"},
			{Module: "axios", Message: "axios is not installed; check require.available()"},
		},
	})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	cases := []struct {
		name    string
		code    string
		wantSub string
		wantErr error
	}{
		{
			name:    "FsReadFileSync",
			code:    `require("fs").readFileSync("a.txt")`,
			wantSub: "fs.readFileSync is not available; use await fs.read(path)",
			wantErr: session.ErrRuntime,
		},
		{
			name:    "CustomMemberHint",
			code:    `require("fs").customWrong()`,
			wantSub: "use fs.read(path) instead of fs.customWrong",
			wantErr: session.ErrRuntime,
		},
		{
			name:    "NodeFSAlias",
			code:    `require("node:fs")`,
			wantSub: `use require("fs")`,
			wantErr: session.ErrCapabilityNotFound,
		},
		{
			name:    "ChildProcessAlias",
			code:    `require("child_process")`,
			wantSub: `use require("exec")`,
			wantErr: session.ErrCapabilityNotFound,
		},
		{
			name:    "UnavailableCapabilityRequire",
			code:    `require("net")`,
			wantSub: "disabled by default",
			wantErr: session.ErrCapabilityNotFound,
		},
		{
			name:    "CustomModuleHint",
			code:    `require("axios")`,
			wantSub: "axios is not installed",
			wantErr: session.ErrCapabilityNotFound,
		},
		{
			name:    "ESMExportSyntaxHint",
			code:    `export default 123;`,
			wantSub: `use CommonJS require("...")`,
			wantErr: session.ErrSyntax,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := sess.Submit(context.Background(), session.Request{Code: tc.code})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if res.Error == nil || !strings.Contains(res.Error.Message, tc.wantSub) {
				t.Fatalf("error message = %q, want substring %q", res.Error.Message, tc.wantSub)
			}
		})
	}
}

func TestBuiltins_InspectAndRestoreBindingsNoSideEffectsAndCaps(t *testing.T) {
	reg := modules.NewStaticRegistry(nil)
	_ = reg.RegisterNative("m", map[string]any{
		"ping": session.NewFunc("m.ping", func(context.Context, []any) (any, error) { return "pong", nil }),
	})

	sess, err := session.New(session.Options{Modules: reg})
	if err != nil {
		t.Fatalf("session.New: %v", err)
	}
	defer sess.Close()

	_, err = sess.Submit(context.Background(), session.Request{
		Code: `
			let getterRuns = 0;
			let proxyRuns = 0;

			const numConst = 42;
			let objLet = { a: 1, nested: [true, "hi", null] };
			const bigStr = "X".repeat(600);
			const secondStr = "Y".repeat(300);

			const fnVal = () => 1;
			const hostFn = require("m").ping;
			const promVal = new Promise(() => {});
			const dateVal = new Date(0);
			const nanVal = NaN;
			const undefVal = undefined;
			const bigIntVal = 123n;
			const symVal = Symbol("s");

			const circVal = { k: 1 };
			circVal.self = circVal;

			const getterObj = {
				ok: 1,
				get trap() { getterRuns++; throw new Error("boom"); }
			};
			const proxyVal = new Proxy({ a: 1 }, {
				get() { proxyRuns++; throw new Error("get"); },
				ownKeys() { proxyRuns++; throw new Error("keys"); },
				getOwnPropertyDescriptor() { proxyRuns++; throw new Error("desc"); }
			});
			const nestedProxyObj = { p: proxyVal };
		`,
	})
	if err != nil {
		t.Fatalf("seed bindings failed: %v", err)
	}

	// Set tight per-var (400B) and total (500B) caps to verify both cap reasons.
	snaps, err := sess.InspectBindings(session.SnapshotOptions{
		MaxVarBytes:   400,
		MaxTotalBytes: 500,
	})
	if err != nil {
		t.Fatalf("InspectBindings failed: %v", err)
	}

	// Verify ZERO getter or Proxy trap side effects occurred during inspection!
	chk, err := sess.Submit(context.Background(), session.Request{Code: `[getterRuns, proxyRuns]`})
	if err != nil || !reflect.DeepEqual(chk.Value, []any{int64(0), int64(0)}) {
		t.Fatalf("InspectBindings triggered side effects: %+v (%v)", chk, err)
	}

	byName := make(map[string]session.BindingSnapshot, len(snaps))
	for _, s := range snaps {
		byName[s.Name] = s
	}

	// Verify auto history vars (_, _error, _n) are NOT mixed into user slots.
	if _, exists := byName["_"]; exists {
		t.Fatalf("auto _ should not appear in user slots snapshot")
	}

	// Verify restorable JSON bindings.
	if s := byName["numConst"]; !s.Restorable || !s.IsConst || string(s.ValueJSON) != "42" {
		t.Fatalf("numConst snap = %+v", s)
	}
	if s := byName["objLet"]; !s.Restorable || s.IsConst || !json.Valid(s.ValueJSON) {
		t.Fatalf("objLet snap = %+v", s)
	}

	// Verify exact UnarchivedReason for every non-restorable category.
	wantReasons := map[string]string{
		"bigStr":         "var_size_exceeded",
		"fnVal":          "function",
		"hostFn":         "host_handle",
		"promVal":        "promise",
		"dateVal":        "non_json_object",
		"nanVal":         "non_finite_number",
		"undefVal":       "undefined",
		"bigIntVal":      "bigint",
		"symVal":         "symbol",
		"circVal":        "circular_reference",
		"getterObj":      "accessor_property",
		"proxyVal":       "proxy",
		"nestedProxyObj": "proxy",
	}
	for name, wantReason := range wantReasons {
		s, ok := byName[name]
		if !ok {
			t.Fatalf("missing snapshot entry for %q", name)
		}
		if s.Restorable || s.UnarchivedReason != wantReason {
			t.Fatalf("binding %q: Restorable=%v UnarchivedReason=%q, want false / %q", name, s.Restorable, s.UnarchivedReason, wantReason)
		}
	}

	// Test total_size_exceeded with two 300-byte strings under 400B var cap and 450B total cap.
	sessTotal, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New total: %v", err)
	}
	defer sessTotal.Close()
	if _, err := sessTotal.Submit(context.Background(), session.Request{
		Code: `const s1 = "a".repeat(300); const s2 = "b".repeat(300);`,
	}); err != nil {
		t.Fatalf("seed total cap: %v", err)
	}
	totalSnaps, err := sessTotal.InspectBindings(session.SnapshotOptions{MaxVarBytes: 400, MaxTotalBytes: 450})
	if err != nil {
		t.Fatalf("InspectBindings total: %v", err)
	}
	if len(totalSnaps) != 2 || !totalSnaps[0].Restorable || totalSnaps[1].Restorable || totalSnaps[1].UnarchivedReason != "total_size_exceeded" {
		t.Fatalf("total cap snaps = %+v", totalSnaps)
	}

	// Restore restorable bindings into a brand-new Session and verify values + isConst enforcement.
	sess2, err := session.New(session.Options{})
	if err != nil {
		t.Fatalf("session.New 2: %v", err)
	}
	defer sess2.Close()

	for _, name := range []string{"numConst", "objLet"} {
		s := byName[name]
		if err := sess2.RestoreBinding(s.Name, s.ValueJSON, s.IsConst); err != nil {
			t.Fatalf("RestoreBinding(%q): %v", name, err)
		}
	}

	// Verify restored values and mutability vs constness.
	rVerify, err := sess2.Submit(context.Background(), session.Request{
		Code: `
			objLet.a = 99;
			({ numConst, objA: objLet.a, nested: objLet.nested })
		`,
	})
	if err != nil {
		t.Fatalf("verify restored bindings: %v", err)
	}
	wantRestored := map[string]any{
		"numConst": int64(42),
		"objA":     int64(99),
		"nested":   []any{true, "hi", nil},
	}
	if !reflect.DeepEqual(rVerify.Value, wantRestored) {
		t.Fatalf("restored value = %#v, want %#v", rVerify.Value, wantRestored)
	}
	if _, err := sess2.Submit(context.Background(), session.Request{Code: `numConst = 100`}); !errors.Is(err, session.ErrRuntime) {
		t.Fatalf("mutating restored const should throw TypeError, got %v", err)
	}

	// Invalid names and malformed JSON rejected with ErrInvalidInput.
	for _, badName := range []string{"", "1abc", "bad name", "__proto__", "const"} {
		if err := sess2.RestoreBinding(badName, []byte(`1`), false); !errors.Is(err, session.ErrInvalidInput) {
			t.Fatalf("RestoreBinding(%q) = %v, want ErrInvalidInput", badName, err)
		}
	}
	if err := sess2.RestoreBinding("okName", []byte(`{bad json`), false); !errors.Is(err, session.ErrInvalidInput) {
		t.Fatalf("malformed JSON err = %v, want ErrInvalidInput", err)
	}

	// Closed session returns ErrClosed.
	_ = sess2.Close()
	if _, err := sess2.InspectBindings(session.SnapshotOptions{}); !errors.Is(err, session.ErrClosed) {
		t.Fatalf("InspectBindings after Close = %v, want ErrClosed", err)
	}
	if err := sess2.RestoreBinding("x", []byte(`1`), false); !errors.Is(err, session.ErrClosed) {
		t.Fatalf("RestoreBinding after Close = %v, want ErrClosed", err)
	}
}

func TestBuiltins_MargoRound1SecurityAndEdgeCases(t *testing.T) {
	t.Run("ObjectPrototypeGetPollutionCannotPanicOrTriggerGetters", func(t *testing.T) {
		sess, err := session.New(session.Options{})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		_, err = sess.Submit(context.Background(), session.Request{
			Code: `
				let protoCalls = 0;
				const target = { a: 1, b: "ok" };
				const defProtoTrap = (prop) => {
					const d = Object.create(null);
					d.configurable = true;
					d.get = function() { protoCalls++; throw new Error("proto-" + prop + "-boom"); };
					Object.defineProperty(Object.prototype, prop, d);
				};
				defProtoTrap("get");
				defProtoTrap("set");
				defProtoTrap("enumerable");
				const h = help(target);
				({ h, protoCalls })
			`,
		})
		if err != nil {
			t.Fatalf("help(target) with polluted Object.prototype failed: %v", err)
		}

		snaps, err := sess.InspectBindings(session.SnapshotOptions{})
		if err != nil {
			t.Fatalf("InspectBindings with polluted Object.prototype failed: %v", err)
		}
		var foundTarget bool
		for _, s := range snaps {
			if s.Name == "target" {
				foundTarget = true
				if !s.Restorable || !strings.Contains(string(s.ValueJSON), `"a":1`) {
					t.Fatalf("target snapshot corrupted by Object.prototype pollution: %+v", s)
				}
			}
		}
		if !foundTarget {
			t.Fatalf("target binding missing from snapshot")
		}
		chk, err := sess.Submit(context.Background(), session.Request{Code: `protoCalls`})
		if err != nil || chk.Value != int64(0) {
			t.Fatalf("Object.prototype getters were invoked: (%+v, %v)", chk, err)
		}
	})

	t.Run("SyntaxErrorDoesNotBlockBehindStuckBackgroundTimer", func(t *testing.T) {
		timerStarted := make(chan struct{})
		releaseTimer := make(chan struct{})
		timerDone := make(chan struct{})

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"block": session.NewSyncFunc("p.block", func(context.Context, []any) (any, error) {
				close(timerStarted)
				defer close(timerDone)
				<-releaseTimer
				return nil, nil
			}),
		})

		sess, err := session.New(session.Options{Modules: reg})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer func() {
			close(releaseTimer)
			waitCh(t, timerDone, "timerDone")
			_ = sess.Close()
		}()

		if _, err := sess.Submit(context.Background(), session.Request{
			Code: `setTimeout(() => require("p").block(), 5); "armed"`,
		}); err != nil {
			t.Fatalf("arm timer: %v", err)
		}
		waitCh(t, timerStarted, "timerStarted")

		done := make(chan error, 1)
		go func() {
			_, e := sess.Submit(context.Background(), session.Request{Code: `const = ;`})
			done <- e
		}()

		select {
		case synErr := <-done:
			if !errors.Is(synErr, session.ErrSyntax) {
				t.Fatalf("syntax err = %v, want ErrSyntax", synErr)
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("syntax error Submit blocked behind background timer!")
		}
	})

	t.Run("ExitInsideHostFuncArgGetterStopsSubsequentJS", func(t *testing.T) {
		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"echo": session.NewFunc("p.echo", func(_ context.Context, args []any) (any, error) {
				return args[0], nil
			}),
		})
		sess, err := session.New(session.Options{Modules: reg})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		res, err := sess.Submit(context.Background(), session.Request{
			Code: `
				var afterGetterExit = false;
				const trap = { get x() { exit(9); return 1; } };
				try {
					await require("p").echo(trap);
					afterGetterExit = true;
				} catch (e) {
					afterGetterExit = true;
				} finally {
					afterGetterExit = true;
				}
			`,
		})
		if err != nil || !res.ExitRequested || res.ExitCode != 9 {
			t.Fatalf("exit in getter = (%+v, %v), want ExitRequested=true ExitCode=9", res, err)
		}
		chk, err := sess.Submit(context.Background(), session.Request{Code: `afterGetterExit`})
		if err != nil || chk.Value != false {
			t.Fatalf("code ran after exit() in arg getter: (%+v, %v)", chk, err)
		}
	})

	t.Run("BusyMutexOnInspectRestoreAndOwnedRestoreWithContext", func(t *testing.T) {
		var sess *session.Session
		entered := make(chan struct{})
		release := make(chan struct{})
		var (
			syncInspectErr  error
			syncRestoreErr  error
			ownedRestoreErr error
		)

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"syncProbe": session.NewSyncFunc("p.syncProbe", func(ctx context.Context, _ []any) (any, error) {
				_, syncInspectErr = sess.InspectBindings(session.SnapshotOptions{})
				syncRestoreErr = sess.RestoreBindingWithContext(ctx, "z", []byte(`1`), false)
				return "ok", nil
			}),
			"holdAndRestore": session.NewFunc("p.holdAndRestore", func(ctx context.Context, _ []any) (any, error) {
				close(entered)
				<-release
				ownedRestoreErr = sess.RestoreBindingWithContext(ctx, "restoredInTurn", []byte(`77`), true)
				return "done", ownedRestoreErr
			}),
		})

		var err error
		sess, err = session.New(session.Options{Modules: reg})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		// Sync HostFunc calling InspectBindings / RestoreBindingWithContext must fail fast without deadlock.
		if _, err := sess.Submit(context.Background(), session.Request{Code: `require("p").syncProbe()`}); err != nil {
			t.Fatalf("syncProbe failed: %v", err)
		}
		if !errors.Is(syncInspectErr, session.ErrBusy) || !errors.Is(syncRestoreErr, session.ErrInvalidInput) {
			t.Fatalf("sync host errs: inspect=%v restore=%v", syncInspectErr, syncRestoreErr)
		}

		// Concurrent unrelated goroutine calling InspectBindings / RestoreBinding during suspended await -> ErrBusy;
		// owning top turn's async HostFunc calling RestoreBindingWithContext(ctx, ...) -> succeeds.
		turnDone := make(chan error, 1)
		go func() {
			_, e := sess.Submit(context.Background(), session.Request{
				Code: `await require("p").holdAndRestore(); restoredInTurn`,
			})
			turnDone <- e
		}()
		waitCh(t, entered, "holdAndRestore entered")

		if _, err := sess.InspectBindings(session.SnapshotOptions{}); !errors.Is(err, session.ErrBusy) {
			t.Fatalf("concurrent InspectBindings err = %v, want ErrBusy", err)
		}
		if err := sess.RestoreBinding("x", []byte(`1`), false); !errors.Is(err, session.ErrBusy) {
			t.Fatalf("concurrent RestoreBinding err = %v, want ErrBusy", err)
		}
		close(release)
		if err := <-turnDone; err != nil {
			t.Fatalf("turn with owned RestoreBindingWithContext failed: %v", err)
		}
		if ownedRestoreErr != nil {
			t.Fatalf("ownedRestoreErr = %v", ownedRestoreErr)
		}
		chk, err := sess.Submit(context.Background(), session.Request{Code: `restoredInTurn`})
		if err != nil || chk.Value != int64(77) {
			t.Fatalf("restoredInTurn = (%+v, %v), want 77", chk, err)
		}
	})

	t.Run("LargeNumberUnicodeIdentNonConfigurableAndHistoryEdgeCases", func(t *testing.T) {
		reg := modules.NewStaticRegistry(nil)
		// Single-file virtual module IS discoverable; .txt-only dir is NOT; colon name rejected.
		if err := reg.RegisterSource("/node_modules/single.js", []byte(`exports.v = 1;`)); err != nil {
			t.Fatalf("RegisterSource single.js: %v", err)
		}
		if err := reg.RegisterSource("/node_modules/broken/readme.txt", []byte(`not js`)); err != nil {
			t.Fatalf("RegisterSource broken: %v", err)
		}
		if err := reg.RegisterNative("bad:name", map[string]any{}); !errors.Is(err, modules.ErrInvalidModuleName) {
			t.Fatalf("colon module name err = %v, want ErrInvalidModuleName", err)
		}

		sess, err := session.New(session.Options{Modules: reg})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		// 1. require.available() includes single, excludes broken.
		rAvail, err := sess.Submit(context.Background(), session.Request{Code: `require.available()`})
		if err != nil || !reflect.DeepEqual(rAvail.Value, []any{"single"}) {
			t.Fatalf("require.available() = (%+v, %v), want [single]", rAvail, err)
		}

		// 2. Large exact JS number (2^53 + 2) and Unicode combining-mark identifier round-trip cleanly.
		if _, err := sess.Submit(context.Background(), session.Request{
			Code: "const bigExact = 9007199254740994; const café\u0301 = 'ok';",
		}); err != nil {
			t.Fatalf("seed big/unicode: %v", err)
		}
		snaps, err := sess.InspectBindings(session.SnapshotOptions{})
		if err != nil {
			t.Fatalf("InspectBindings: %v", err)
		}
		sess2, err := session.New(session.Options{})
		if err != nil {
			t.Fatalf("session.New 2: %v", err)
		}
		defer sess2.Close()
		for _, s := range snaps {
			if !s.Restorable {
				t.Fatalf("expected %q to be restorable, got %+v", s.Name, s)
			}
			if err := sess2.RestoreBinding(s.Name, s.ValueJSON, s.IsConst); err != nil {
				t.Fatalf("RestoreBinding(%q) failed: %v", s.Name, err)
			}
		}
		rRT, err := sess2.Submit(context.Background(), session.Request{
			Code: "[bigExact === 9007199254740994, café\u0301]",
		})
		if err != nil || !reflect.DeepEqual(rRT.Value, []any{true, "ok"}) {
			t.Fatalf("round-trip check = (%+v, %v)", rRT, err)
		}

		// 3. Non-configurable global cannot be silently overwritten by RestoreBinding.
		if _, err := sess2.Submit(context.Background(), session.Request{
			Code: `Object.defineProperty(globalThis, "lockedGlobal", { value: 1, configurable: false, writable: false });`,
		}); err != nil {
			t.Fatalf("lock global: %v", err)
		}
		if err := sess2.RestoreBinding("lockedGlobal", []byte(`2`), true); !errors.Is(err, session.ErrInvalidInput) {
			t.Fatalf("RestoreBinding on non-configurable global = %v, want ErrInvalidInput", err)
		}

		// 4. Failing `var _ = throwExpr()` does NOT steal auto-update of `_`;
		//    non-configurable writable `_error` still updates;
		//    non-extensible globalThis still updates `_`;
		//    throwing Promise.prototype.then updates `_error`.
		sess3, err := session.New(session.Options{})
		if err != nil {
			t.Fatalf("session.New 3: %v", err)
		}
		defer sess3.Close()
		if _, err := sess3.Submit(context.Background(), session.Request{Code: `100`}); err != nil {
			t.Fatalf("seed 100: %v", err)
		}
		if _, err := sess3.Submit(context.Background(), session.Request{Code: `var _ = (function(){ throw new Error("init-fail"); })();`}); !errors.Is(err, session.ErrRuntime) {
			t.Fatalf("var _ init throw = %v, want ErrRuntime", err)
		}
		if _, err := sess3.Submit(context.Background(), session.Request{Code: `200`}); err != nil {
			t.Fatalf("turn 200: %v", err)
		}
		if r, err := sess3.Submit(context.Background(), session.Request{Code: `_`}); err != nil || r.Value != int64(200) {
			t.Fatalf("_ after failed var _ init = (%+v, %v), want 200", r, err)
		}
		// Non-configurable writable _error still updates on next failure.
		if _, err := sess3.Submit(context.Background(), session.Request{
			Code: `Object.defineProperty(globalThis, "_error", { configurable: false, writable: true, value: "old" });`,
		}); err != nil {
			t.Fatalf("redefine _error: %v", err)
		}
		_, _ = sess3.Submit(context.Background(), session.Request{Code: `throw new Error("updated-err")`})
		if r, err := sess3.Submit(context.Background(), session.Request{Code: `_error && _error.message`}); err != nil || r.Value != "updated-err" {
			t.Fatalf("non-configurable writable _error = (%+v, %v), want updated-err", r, err)
		}

		// 5. Block comment mentioning `import` does NOT trigger false ESM hint; `import.meta` DOES.
		resNotESM, err := sess3.Submit(context.Background(), session.Request{Code: "/* import x from 'y' */\nconst = ;"})
		if !errors.Is(err, session.ErrSyntax) || strings.Contains(resNotESM.Error.Message, "ESM import/export") {
			t.Fatalf("block comment caused false ESM hint: %+v", resNotESM.Error)
		}
		resImportMeta, err := sess3.Submit(context.Background(), session.Request{Code: "const u = import.meta.url;"})
		if !errors.Is(err, session.ErrSyntax) || !strings.Contains(resImportMeta.Error.Message, "ESM import/export") {
			t.Fatalf("import.meta missing ESM hint: %+v", resImportMeta.Error)
		}
	})
}

func TestBuiltins_MargoRound2Fixes(t *testing.T) {
	t.Run("ExitInsidePromiseThenGetterAndConsoleLogDoesNotCrashOrContinue", func(t *testing.T) {
		sess, err := session.New(session.Options{})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		// 1. Promise.prototype.then getter calling exit(7) inside bare loop job must not crash.
		res, err := sess.Submit(context.Background(), session.Request{
			Code: `
				Object.defineProperty(Promise.prototype, "then", {
					configurable: true,
					get() { exit(7); return undefined; }
				});
				1
			`,
		})
		if err != nil {
			t.Fatalf("Submit with exit inside Promise.prototype.then getter failed: %v", err)
		}
		if !res.ExitRequested || res.ExitCode != 7 {
			t.Fatalf("expected ExitRequested=true ExitCode=7, got %+v", res)
		}

		// 2. console.log toJSON/getter calling exit(9) must stop subsequent JS and finally.
		sess2, err := session.New(session.Options{})
		if err != nil {
			t.Fatalf("session.New 2: %v", err)
		}
		defer sess2.Close()

		res2, err := sess2.Submit(context.Background(), session.Request{
			Code: `
				let afterLog = false;
				let finallyRan = false;
				try {
					console.log({ toJSON() { exit(9); return "ok"; } });
					afterLog = true;
				} finally {
					finallyRan = true;
				}
			`,
		})
		if err != nil {
			t.Fatalf("Submit with exit inside console.log toJSON failed: %v", err)
		}
		if !res2.ExitRequested || res2.ExitCode != 9 {
			t.Fatalf("expected ExitRequested=true ExitCode=9, got %+v", res2)
		}
		chk, err := sess2.Submit(context.Background(), session.Request{Code: `[afterLog, finallyRan]`})
		if err != nil || !reflect.DeepEqual(chk.Value, []any{false, false}) {
			t.Fatalf("code after console.log exit still ran: (%+v, %v)", chk, err)
		}
	})

	t.Run("BackgroundTimerSyncHostFuncCallingInspectOrRestoreDoesNotDeadlock", func(t *testing.T) {
		var sess *session.Session
		inspectErrCh := make(chan error, 1)
		restoreErrCh := make(chan error, 1)

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("bg", map[string]any{
			"check": session.NewSyncFunc("bg.check", func(context.Context, []any) (any, error) {
				_, iErr := sess.InspectBindings(session.SnapshotOptions{})
				inspectErrCh <- iErr
				rErr := sess.RestoreBinding("fromBg", []byte(`1`), false)
				restoreErrCh <- rErr
				return "done", nil
			}),
		})

		var err error
		sess, err = session.New(session.Options{Modules: reg})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		// Schedule a background timer that fires AFTER the foreground turn finishes (len(floor) == 0).
		if _, err := sess.Submit(context.Background(), session.Request{
			Code: `const bg = require("bg"); setTimeout(() => { bg.check(); }, 15); "scheduled"`,
		}); err != nil {
			t.Fatalf("schedule bg timer: %v", err)
		}

		select {
		case iErr := <-inspectErrCh:
			if !errors.Is(iErr, session.ErrBusy) {
				t.Fatalf("InspectBindings from bg timer sync HostFunc = %v, want ErrBusy", iErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("deadlock: InspectBindings from bg timer sync HostFunc never returned")
		}
		select {
		case rErr := <-restoreErrCh:
			if !errors.Is(rErr, session.ErrBusy) {
				t.Fatalf("RestoreBinding from bg timer sync HostFunc = %v, want ErrBusy", rErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("deadlock: RestoreBinding from bg timer sync HostFunc never returned")
		}

		// Session must still be completely responsive afterward.
		res, err := sess.Submit(context.Background(), session.Request{Code: `40 + 2`})
		if err != nil || res.Value != int64(42) {
			t.Fatalf("session unresponsive after bg timer check: (%+v, %v)", res, err)
		}
	})

	t.Run("FunctionPrototypeCallAndArrayPrototypePushPollutionHardening", func(t *testing.T) {
		sess, err := session.New(session.Options{})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		if _, err := sess.Submit(context.Background(), session.Request{
			Code: `
				let callTrapHits = 0;
				const keepObj = { a: 1, b: "ok" };
				Array.prototype.push = function() { return 0; };
				const d = Object.create(null);
				d.configurable = true;
				d.get = function() { callTrapHits++; throw new Error("call-trap"); };
				Object.defineProperty(Function.prototype, "call", d);
				help(keepObj);
			`,
		}); err != nil {
			t.Fatalf("pollute Function.prototype.call and Array.prototype.push: %v", err)
		}

		snaps, err := sess.InspectBindings(session.SnapshotOptions{})
		if err != nil {
			t.Fatalf("InspectBindings failed under pollution: %v", err)
		}
		var found bool
		for _, s := range snaps {
			if s.Name == "keepObj" {
				found = true
				if !s.Restorable || !strings.Contains(string(s.ValueJSON), `"a":1`) {
					t.Fatalf("keepObj snapshot corrupted: %+v", s)
				}
			}
		}
		if !found {
			t.Fatalf("keepObj missing from snapshot (Array.prototype.push pollution leaked?): %+v", snaps)
		}
		chk, err := sess.Submit(context.Background(), session.Request{Code: `callTrapHits`})
		if err != nil || chk.Value != int64(0) {
			t.Fatalf("Function.prototype.call getter was triggered: (%+v, %v)", chk, err)
		}
	})

	t.Run("SnapshotSurrogatesFloatsNonEnumerableLimitsAndReservedNames", func(t *testing.T) {
		sess, err := session.New(session.Options{
			InputLimits: session.InputLimits{
				MaxBytes: 128,
				MaxDepth: 3,
			},
		})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		if _, err := sess.Submit(context.Background(), session.Request{
			Code: `
				const loneSurrogate = "\ud83d";
				const validEmoji = "😀";
				const tinyFloats = [1e-7, 1e-8, 1e-9, 1e-7, 1e-8];
				const nonEnumObj = { a: 1 };
				for (let i = 0; i < 40; i++) {
					Object.defineProperty(nonEnumObj, "h" + i, { value: i, enumerable: false });
				}
				const tooDeep = { a: { b: { c: { d: 1 } } } };
				const okDepth = { a: { b: { c: 1 } } };
			`,
		}); err != nil {
			t.Fatalf("setup snapshot values: %v", err)
		}

		snaps, err := sess.InspectBindings(session.SnapshotOptions{
			MaxVarBytes:   256, // deliberately larger than InputLimits.MaxBytes (128)
			MaxTotalBytes: 4096,
		})
		if err != nil {
			t.Fatalf("InspectBindings: %v", err)
		}
		byName := make(map[string]session.BindingSnapshot, len(snaps))
		for _, s := range snaps {
			byName[s.Name] = s
		}

		if byName["loneSurrogate"].Restorable || byName["loneSurrogate"].UnarchivedReason != "lone_surrogate" {
			t.Fatalf("loneSurrogate must be marked non-restorable lone_surrogate (no silent U+FFFD corruption), got %+v", byName["loneSurrogate"])
		}
		if !byName["validEmoji"].Restorable {
			t.Fatalf("validEmoji should be Restorable: %+v", byName["validEmoji"])
		}
		if !byName["tinyFloats"].Restorable {
			t.Fatalf("tinyFloats should be Restorable: %+v", byName["tinyFloats"])
		}
		if !byName["nonEnumObj"].Restorable || string(byName["nonEnumObj"].ValueJSON) != `{"a":1}` {
			t.Fatalf("nonEnumObj should be Restorable {\"a\":1}, got %+v", byName["nonEnumObj"])
		}
		if byName["tooDeep"].Restorable || byName["tooDeep"].UnarchivedReason != "max_depth_exceeded" {
			t.Fatalf("tooDeep should be unarchived for max_depth_exceeded under InputLimits.MaxDepth=3, got %+v", byName["tooDeep"])
		}
		if !byName["okDepth"].Restorable {
			t.Fatalf("okDepth should be Restorable under InputLimits.MaxDepth=3, got %+v", byName["okDepth"])
		}

		// Restore into fresh session with same InputLimits: every Restorable snapshot must restore cleanly!
		sess2, err := session.New(session.Options{
			InputLimits: session.InputLimits{
				MaxBytes: 128,
				MaxDepth: 3,
			},
		})
		if err != nil {
			t.Fatalf("session.New 2: %v", err)
		}
		defer sess2.Close()

		for _, s := range snaps {
			if !s.Restorable {
				continue
			}
			if err := sess2.RestoreBinding(s.Name, s.ValueJSON, s.IsConst); err != nil {
				t.Fatalf("RestoreBinding(%q) failed for Restorable snapshot: %v", s.Name, err)
			}
		}
		chk, err := sess2.Submit(context.Background(), session.Request{
			Code: `[validEmoji === "😀", nonEnumObj.a, okDepth.a.b.c]`,
		})
		if err != nil || !reflect.DeepEqual(chk.Value, []any{true, int64(1), int64(1)}) {
			t.Fatalf("restored values mismatch: (%+v, %v)", chk, err)
		}

		// Oversized & overdeep payloads must match BOTH ErrInvalidInput AND specific sentinel!
		bigErr := sess2.RestoreBinding("big", []byte(`"`+strings.Repeat("a", 200)+`"`), false)
		if !errors.Is(bigErr, session.ErrInvalidInput) || !errors.Is(bigErr, session.ErrInputSizeExceeded) {
			t.Fatalf("oversized RestoreBinding err = %v, want ErrInvalidInput + ErrInputSizeExceeded", bigErr)
		}
		deepErr := sess2.RestoreBinding("deep", []byte(`[[[[]]]]`), false)
		if !errors.Is(deepErr, session.ErrInvalidInput) || !errors.Is(deepErr, session.ErrInputDepthExceeded) {
			t.Fatalf("overdeep RestoreBinding err = %v, want ErrInvalidInput + ErrInputDepthExceeded", deepErr)
		}

		// Wrapper reserved names and system history names must be rejected.
		for _, bad := range []string{"inputs", "arguments", "__doro_def", "await", "_error", "_1"} {
			if err := sess2.RestoreBinding(bad, []byte(`1`), false); !errors.Is(err, session.ErrInvalidInput) {
				t.Fatalf("RestoreBinding(%q) = %v, want ErrInvalidInput", bad, err)
			}
		}
	})

	t.Run("VirtualPackageLoadedHelpPostNewModuleESMAndThenErrorEdgeCases", func(t *testing.T) {
		loader := &testPkgSourceLoader{
			files: map[string]string{
				"/node_modules/helpers/index.js": `exports.val = 123;`,
			},
			pkgs: []string{"helpers"},
		}
		reg2 := modules.NewStaticRegistry(loader)
		sess, err := session.New(session.Options{Modules: reg2})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()

		// Register a native module AFTER session.New and verify require.available() + help() see it.
		if err := reg2.RegisterNativeWithDescription("late", "Added after New", map[string]any{
			"ping": session.NewSyncFunc("late.ping", func(context.Context, []any) (any, error) { return "pong", nil }),
		}); err != nil {
			t.Fatalf("RegisterNativeWithDescription late: %v", err)
		}

		res, err := sess.Submit(context.Background(), session.Request{
			Code: `
				const beforeHelp = help("helpers");
				const h = require("helpers");
				const afterHelp = help("helpers");
				const l = require("late");
				({ avail: require.available(), helpText: help(), beforeHelp, afterHelp, hv: h.val, lp: l.ping() })
			`,
		})
		if err != nil {
			t.Fatalf("virtual package + late module test: %v", err)
		}
		m := res.Value.(map[string]any)
		if beforeHelp, _ := m["beforeHelp"].(string); !strings.Contains(beforeHelp, "not yet loaded") {
			t.Fatalf("unloaded virtual package help(\"helpers\") = %q, want 'not yet loaded'", beforeHelp)
		}
		if afterHelp, _ := m["afterHelp"].(string); !strings.Contains(afterHelp, "val") {
			t.Fatalf("loaded virtual package help(\"helpers\") = %q, want exported member 'val'", afterHelp)
		}
		helpText := m["helpText"].(string)
		if !strings.Contains(helpText, "- helpers (package) [loaded]") {
			t.Fatalf("loaded virtual package missing [loaded] tag in help():\n%s", helpText)
		}
		if !strings.Contains(helpText, "- late (native) [loaded]: Added after New") {
			t.Fatalf("post-New native module missing in help():\n%s", helpText)
		}

		// ASI-preceded unsupported ESM export must produce ESM hint; api.import(x) and regex must NOT.
		resASI, err := sess.Submit(context.Background(), session.Request{Code: "const a = 1\nexport const b = 2"})
		if !errors.Is(err, session.ErrSyntax) || !strings.Contains(resASI.Error.Message, "ESM import/export") {
			t.Fatalf("ASI-preceded ESM missing hint: %+v", resASI.Error)
		}
		resMember, err := sess.Submit(context.Background(), session.Request{Code: "api.import(x)\nconst = ;"})
		if !errors.Is(err, session.ErrSyntax) || strings.Contains(resMember.Error.Message, "ESM import/export") {
			t.Fatalf("member call api.import caused false ESM hint: %+v", resMember.Error)
		}
		resRegex, err := sess.Submit(context.Background(), session.Request{Code: "const r = /{import x/;\nconst = ;"})
		if !errors.Is(err, session.ErrSyntax) || strings.Contains(resRegex.Error.Message, "ESM import/export") {
			t.Fatalf("regex literal caused false ESM hint: %+v", resRegex.Error)
		}

		// Promise.then calling onFulfilled then throwing must NOT overwrite _error.
		if _, err := sess.Submit(context.Background(), session.Request{Code: `_error = "keep-me"`}); err != nil {
			t.Fatalf("seed _error: %v", err)
		}
		resThen, err := sess.Submit(context.Background(), session.Request{
			Code: `({ then(resolve) { resolve(77); throw new Error("post-resolve-boom"); } })`,
		})
		if err != nil || resThen.Value != int64(77) {
			t.Fatalf("then resolve+throw = (%+v, %v), want 77", resThen, err)
		}
		errChk, err := sess.Submit(context.Background(), session.Request{Code: `_error`})
		if err != nil || errChk.Value != "keep-me" {
			t.Fatalf("_error overwritten after committed success: (%+v, %v), want keep-me", errChk, err)
		}
	})
}

func TestBuiltins_MargoRound3Fixes(t *testing.T) {
	t.Run("ExitInsideThrownErrorAndRejectedReasonToStringDoesNotHang", func(t *testing.T) {
		cases := []struct {
			name string
			code string
			want int
		}{
			{
				name: "syncThrowToStringExit",
				code: `throw { toString() { exit(5); return "never"; } }`,
				want: 5,
			},
			{
				name: "rejectedPromiseToStringExit",
				code: `Promise.reject({ toString() { exit(6); return "never"; } })`,
				want: 6,
			},
			{
				name: "thenThrowToStringExit",
				code: `Promise.prototype.then = function() { throw { toString() { exit(8); return "never"; } }; }; 1`,
				want: 8,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var onExitCode int
				var onExitCalled bool
				sess, err := session.New(session.Options{
					OnExit: func(code int) {
						onExitCalled = true
						onExitCode = code
					},
				})
				if err != nil {
					t.Fatalf("session.New: %v", err)
				}
				defer sess.Close()

				// Use context.Background() (no timeout) in a goroutine to prove Submit never hangs!
				type subOut struct {
					res session.Result
					err error
				}
				ch := make(chan subOut, 1)
				go func() {
					res, err := sess.Submit(context.Background(), session.Request{Code: tc.code})
					ch <- subOut{res: res, err: err}
				}()

				select {
				case out := <-ch:
					if out.err != nil {
						t.Fatalf("Submit(%s) returned error: %v", tc.name, out.err)
					}
					if !out.res.ExitRequested || out.res.ExitCode != tc.want {
						t.Fatalf("Submit(%s) = %+v, want ExitRequested=true ExitCode=%d", tc.name, out.res, tc.want)
					}
					if !onExitCalled || onExitCode != tc.want {
						t.Fatalf("OnExit = (%v, %d), want (true, %d)", onExitCalled, onExitCode, tc.want)
					}
				case <-time.After(3 * time.Second):
					t.Fatalf("Submit(%s) hung instead of delivering exit(%d)", tc.name, tc.want)
				}
			})
		}
	})

	t.Run("IdleRestoreBindingWithContextHonorsTimeoutAndDoesNotMutate", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})

		reg := modules.NewStaticRegistry(nil)
		_ = reg.RegisterNative("p", map[string]any{
			"block": session.NewSyncFunc("p.block", func(context.Context, []any) (any, error) {
				close(started)
				defer close(done)
				<-release
				return nil, nil
			}),
		})

		sess, err := session.New(session.Options{Modules: reg})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
			sess.Close()
		}()

		if _, err := sess.Submit(context.Background(), session.Request{
			Code: `const p = require("p"); setTimeout(() => p.block(), 10); "ok"`,
		}); err != nil {
			t.Fatalf("schedule blocking bg timer: %v", err)
		}
		<-started

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		rErr := sess.RestoreBindingWithContext(ctx, "shouldNotExist", []byte(`999`), false)
		if !errors.Is(rErr, session.ErrTimeout) {
			t.Fatalf("idle RestoreBindingWithContext under blocked loop = %v, want ErrTimeout", rErr)
		}

		// Release timer and ensure the canceled restore job did NOT write the binding.
		close(release)
		<-done
		chk, err := sess.Submit(context.Background(), session.Request{Code: `typeof shouldNotExist`})
		if err != nil || chk.Value != "undefined" {
			t.Fatalf("canceled RestoreBindingWithContext mutated binding: (%+v, %v)", chk, err)
		}
	})

	t.Run("SpreadDynamicImportSupported", func(t *testing.T) {
		sess, err := session.New(session.Options{})
		if err != nil {
			t.Fatalf("session.New: %v", err)
		}
		defer sess.Close()
		// Dynamic import() is now valid syntax and returns a Promise; spreading
		// a Promise throws a runtime TypeError (not a syntax error).
		res, err := sess.Submit(context.Background(), session.Request{Code: `const a = [...import("x")];`})
		if !errors.Is(err, session.ErrRuntime) || res.Error == nil {
			t.Fatalf("spread dynamic import expected runtime TypeError, got: (%+v, %v)", res.Error, err)
		}
	})
}

type testPkgSourceLoader struct {
	files map[string]string
	pkgs  []string
}

func (l *testPkgSourceLoader) Load(p string) ([]byte, error) {
	if s, ok := l.files[p]; ok {
		return []byte(s), nil
	}
	return nil, modules.ErrModuleNotFound
}

func (l *testPkgSourceLoader) ListPackages() []string {
	return append([]string(nil), l.pkgs...)
}
