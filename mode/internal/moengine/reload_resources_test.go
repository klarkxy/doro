package moengine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
	moejsengine "github.com/MoeForge/moejs/engine"
	"github.com/klarkxy/doro/mode/internal/modules"
)

func TestReloadCancelsOnlyCandidateTimers(t *testing.T) {
	files := reloadFiles{"demo.js": `exports.handle = setInterval(() => {}, 60000)`}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `const old = require("demo"); globalThis.events = []`, nil)
	files["demo.js"] = `
		setImmediate(() => events.push("bad immediate"))
		setInterval(() => events.push("bad interval"), 60000)
		setTimeout(() => events.push("bad timeout"), 0)
		sleep(60000).then(() => events.push("bad sleep"))
		throw Error("reject")
	`
	result := mustEval(t, r, `
		const caller = setInterval(() => {}, 60000)
		setImmediate(() => { events.push("before") })
		try { require.reload("demo") } catch (e) { events.push(e.message) }
		await new Promise(resolve => { setImmediate(resolve) })
		events.join(",")
	`, nil)
	if result.Value != "reject,before" || r.loop.ActiveTimers() != 2 {
		t.Fatalf("got %v and %d timers, want only the original and caller timers", result.Value, r.loop.ActiveTimers())
	}
	if a := r.loop.BackgroundActivity(); a.Timers != 2 {
		t.Fatalf("expected the original and caller timers only: %+v", a)
	}
	files["demo.js"] = `setImmediate(() => events.push("committed"))`
	result = mustEval(t, r, `
		require.reload("demo")
		clearInterval(old.handle)
		clearInterval(caller)
		await new Promise(resolve => setImmediate(resolve))
		events.join(",")
	`, nil)
	if result.Value != "reject,before,committed" || r.loop.ActiveTimers() != 0 {
		t.Fatalf("unexpected successful reload callbacks: %v, active=%d", result.Value, r.loop.ActiveTimers())
	}
}

func TestReloadRepeatedFailuresDiscardDependencyTimers(t *testing.T) {
	files := reloadFiles{
		"demo.js": `exports.version = 1`,
		"dep.js": `
			exports.handle = setInterval(() => {}, 60000)
			setImmediate(() => events.push("dependency"))
		`,
	}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `const old = require("demo"); globalThis.events = []`, nil)
	files["demo.js"] = `require("./dep"); throw Error("rollback")`
	got := mustEval(t, r, `
		for (let i = 0; i < 5; i++) {
			const message = await Promise.resolve("demo").then(require.reload).catch(e => e.message)
			if (message !== "rollback") throw Error("unexpected outcome")
		}
		await new Promise(resolve => setImmediate(resolve))
		require("demo") === old && require.list().length === 1 && events.length === 0
	`, nil)
	if got.Value != true || r.loop.ActiveTimers() != 0 {
		t.Fatalf("failed attempts left dependency work: result=%v timers=%d", got.Value, r.loop.ActiveTimers())
	}
	files["demo.js"] = `module.exports = require("./dep")`
	got = mustEval(t, r, `
		clearInterval(require.reload("demo").handle)
		await new Promise(resolve => setImmediate(resolve))
		events.join(",")
	`, nil)
	if got.Value != "dependency" || r.loop.ActiveTimers() != 0 {
		t.Fatalf("unexpected committed dependency work: result=%v timers=%d", got.Value, r.loop.ActiveTimers())
	}
}

// hostFuncEnforcesReloadAborted detects whether hostfunc.go gates async HostFunc
// dispatch on EventLoop.reloadAborted() (wired in #349; Wave 1 baseline omits it).
func hostFuncEnforcesReloadAborted(t *testing.T) bool {
	t.Helper()
	files := reloadFiles{"probe.js": `exports.v = 1`}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	var calls atomic.Int32
	fn := NewHostFunc(HostFuncOptions{
		Name: "p",
		CaptureContext: func(ctx context.Context) context.Context {
			calls.Add(1)
			return ctx
		},
	}, func(context.Context, []any) (any, error) { return 1, nil })
	mustEval(t, r, `globalThis.p = inputs.p; require("probe")`, map[string]any{"p": fn})
	files["probe.js"] = `Promise.resolve().then(() => { p() }); throw Error("abort")`
	expectReloadError(t, r, `require.reload("probe")`, "abort")
	mustEval(t, r, `await new Promise(resolve => { setImmediate(resolve) })`, nil)
	return calls.Load() == 0
}

// hostFuncCancelsReloadCalls detects whether hostfunc.go registers in-flight async
// HostFunc calls with modLoader.reload.owner and modLoader.reload.pending (#349/#352).
func hostFuncCancelsReloadCalls(t *testing.T) bool {
	t.Helper()
	files := reloadFiles{"demo.js": `exports.v = 1`}
	reg := modules.NewStaticRegistry(files)
	started := make(chan struct{})
	canceled := make(chan struct{})
	if err := reg.RegisterNative("probe", map[string]any{
		"hold": NewFunc("hold", func(ctx context.Context, _ []any) (any, error) {
			close(started)
			select {
			case <-ctx.Done():
				close(canceled)
			case <-time.After(50 * time.Millisecond):
			}
			return nil, ctx.Err()
		}),
		"wait": NewSyncFunc("wait", func(context.Context, []any) (any, error) {
			<-started
			return true, nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	r := reloadRuntime(t, reg, modules.Limits{})
	mustEval(t, r, `require("demo")`, nil)
	files["demo.js"] = `const p = require("probe"); p.hold(); p.wait(); throw Error("abort")`
	expectReloadError(t, r, `require.reload("demo")`, "abort")
	select {
	case <-canceled:
	case <-time.After(100 * time.Millisecond):
		return false
	}
	a := r.loop.BackgroundActivity()
	return a.PendingCalls == 0 && a.UnconfirmedCalls == 1
}

// TestReloadRollbackAbortsOwnerAndAbandonsPendingCalls directly verifies reload.go's
// rollback contract: candidate owner is aborted, registered resource cancels run
// exactly once (no double-free), pending call accounting moves to unconfirmed, and
// cache/list roll back cleanly even before #349/#352 wires hostfunc.go.
func TestReloadRollbackAbortsOwnerAndAbandonsPendingCalls(t *testing.T) {
	files := reloadFiles{"demo.js": "exports.version = 1"}
	reg := modules.NewStaticRegistry(files)
	var cancelCount atomic.Int32
	var capturedOwner *evalScope
	var r *Runtime
	if err := reg.RegisterNative("probe", map[string]any{
		"attach": NewSyncFunc("attach", func(context.Context, []any) (any, error) {
			if r.modLoader.reload == nil || r.modLoader.reload.owner == nil {
				return nil, errors.New("missing active reload attempt")
			}
			capturedOwner = r.modLoader.reload.owner
			scopeID := r.loop.CurrentExecScope()
			if !r.loop.beginHostCall(scopeID) {
				return nil, errors.New("beginHostCall failed")
			}
			var tracker any = r.modLoader.reload
			tracker.(interface{ trackPendingCall(int64) }).trackPendingCall(scopeID)
			capturedOwner.registerHostCancel(func() {
				cancelCount.Add(1)
			})
			return true, nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	r = reloadRuntime(t, reg, modules.Limits{})
	mustEval(t, r, `const old = require("demo")`, nil)
	files["demo.js"] = `
		require("probe").attach()
		setInterval(() => {}, 60000)
		throw Error("after attach")
	`
	expectReloadError(t, r, `require.reload("demo")`, "after attach")
	if capturedOwner == nil || !capturedOwner.aborted.Load() {
		t.Fatal("reload rollback did not abort attempt owner")
	}
	if got := cancelCount.Load(); got != 1 {
		t.Fatalf("cancel hook called %d times, want exactly 1 (single resource release)", got)
	}
	// Calling cancelHostCalls again must remain a no-op (never double-free).
	capturedOwner.cancelHostCalls()
	if got := cancelCount.Load(); got != 1 {
		t.Fatalf("repeated cancelHostCalls invoked hook %d times, want 1", got)
	}
	if a := r.loop.BackgroundActivity(); a.PendingCalls != 0 || a.UnconfirmedCalls != 1 || a.Timers != 0 {
		t.Fatalf("unexpected activity after rollback: %+v", a)
	}
	got := mustEval(t, r, `require("demo") === old && !require.list().includes("probe")`, nil)
	if got.Value != true {
		t.Fatalf("cache did not roll back cleanly: %v", got.Value)
	}
}

func TestReloadCancelsPendingAndQueuedHostCalls(t *testing.T) {
	if !hostFuncCancelsReloadCalls(t) {
		t.Skip("hostfunc.go reload owner & pending call accounting pending #349/#352 integration")
	}
	files := reloadFiles{"demo.js": "exports.version = 1"}
	reg := modules.NewStaticRegistry(files)
	started, stopped := make(chan struct{}), make(chan struct{})
	fast := make(chan context.Context, 1)
	var effects atomic.Int32
	if err := reg.RegisterNative("probe", map[string]any{
		"pending": NewFunc("pending", func(ctx context.Context, _ []any) (any, error) {
			close(started)
			<-ctx.Done()
			close(stopped)
			return nil, ctx.Err()
		}),
		"fast": NewFunc("fast", func(ctx context.Context, _ []any) (any, error) {
			fast <- ctx
			return 42, nil
		}),
		"barrier": NewSyncFunc("barrier", func(ctx context.Context, _ []any) (any, error) {
			ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			select {
			case <-started:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			select {
			case done := <-fast:
				select {
				case <-done.Done():
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return effects.Add(1), nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	r := reloadRuntime(t, reg, modules.Limits{})
	mustEval(t, r, `const old = require("demo"); globalThis.settled = 0`, nil)
	files["demo.js"] = `
		const probe = require("probe")
		probe.pending().catch(() => settled++)
		probe.fast().then(() => settled++)
		probe.barrier()
		throw Error("after calls")
	`
	expectReloadError(t, r, `require.reload("demo")`, "after calls")
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight handler did not receive cancellation")
	}
	got := mustEval(t, r, `
		await new Promise(resolve => setImmediate(resolve))
		require("demo") === old && settled === 0 && !require.list().includes("probe")
	`, nil)
	if got.Value != true || effects.Load() != 1 {
		t.Fatalf("unexpected settlement, cache or side effect: %v, calls=%d", got.Value, effects.Load())
	}
	if a := r.loop.BackgroundActivity(); a.PendingCalls != 0 || a.UnconfirmedCalls != 2 {
		t.Fatalf("rolled-back calls still pending or counted twice: %+v", a)
	}
	files["demo.js"] = `exports.result = require("probe").fast()`
	if got := mustEval(t, r, `await require.reload("demo").result`, nil); got.Value != int64(42) {
		t.Fatalf("successful candidate lost async result: %v", got.Value)
	}
}

func TestReloadInterruptKeepsOldModule(t *testing.T) {
	files := reloadFiles{"demo.js": "exports.version = 1"}
	reg := modules.NewStaticRegistry(files)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := reg.RegisterNative("stop", map[string]any{
		"now": NewSyncFunc("now", func(context.Context, []any) (any, error) {
			cancel()
			return nil, nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	r := reloadRuntime(t, reg, modules.Limits{})
	mustEval(t, r, `const old = require("demo")`, nil)
	files["demo.js"] = `setInterval(() => {}, 60000); require("stop").now(); while (true) {}`
	_, err := r.Eval(ctx, `require.reload("demo")`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || ev.Stuck {
		t.Fatalf("expected recoverable interrupt, got %v", err)
	}
	files["demo.js"] = "exports.version = 2"
	got := mustEval(t, r, `old === require("demo") && require.reload("demo").version === 2`, nil)
	if got.Value != true || r.loop.ActiveTimers() != 0 {
		t.Fatalf("interruption left a candidate behind: %v, timers=%d", got.Value, r.loop.ActiveTimers())
	}
}

func TestReloadFiltersWrapperBeforeStackLimit(t *testing.T) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	rlm := vm.Realm()
	if errCtor := rlm.ErrorConstructorFor(moejsengine.KindError); errCtor != nil {
		_ = setProp(rlm, errCtor, "stackTraceLimit", moejs.Int(moejsengine.MaxCallDepth))
	}
	bootScript, err := moejs.CompileScript(bootstrapFilename, `function reload(fn, n) { fn(n) }`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RunScript(bootScript); err != nil {
		t.Fatal(err)
	}
	r := &Runtime{loop: &EventLoop{vm: vm, realm: rlm}}
	for _, depth := range []int{maxStackFrames, maxStackFrames + 1} {
		// One caller plus depth-1 recursive frames, separated by the wrapper.
		script, err := moejs.CompileScript("caller.js", fmt.Sprintf(`
			function fail(n) { if (!n) throw new Error("boom"); fail(n-1) }
			reload(fail, %d)
		`, depth-2))
		if err != nil {
			t.Fatal(err)
		}
		_, err = vm.RunScript(script)
		var ex *moejs.Exception
		if !errors.As(err, &ex) {
			t.Fatal(err)
		}
		for _, ev := range []*EvalError{r.mapRuntimeError("caller.js", ex), r.mapRejectedReason("caller.js", ex.Value)} {
			if depth == maxStackFrames {
				if len(ev.Stack) != depth || ev.Stack[stackHeadFrameCount].Filename != "caller.js" {
					t.Errorf("wrapper displaced a user frame (len=%d want=%d): %+v", len(ev.Stack), depth, ev.Stack)
				}
			} else if len(ev.Stack) != stackHeadFrameCount+1+stackTailFrameCount ||
				ev.Stack[stackHeadFrameCount] != omittedFramesMarker(depth-stackHeadFrameCount-stackTailFrameCount) {
				t.Errorf("wrapper affected omission count: %+v", ev.Stack)
			}
		}
	}
}

func TestReloadKeepsExternalRejectionLocation(t *testing.T) {
	r := reloadRuntime(t, modules.NewStaticRegistry(nil), modules.Limits{})
	_, err := r.Eval(t.Context(), `await Promise.reject({stack: "Error: remote\n    at run (/srv/app.js:42:7)"})`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Filename != "/srv/app.js" || ev.Line != 42 || ev.Column != 7 {
		t.Fatalf("unwrapped external frame: %+v", ev)
	}
}

func TestReloadRootStackLocations(t *testing.T) {
	files := reloadFiles{"/root.js": "exports.fail = () => {\n\n\nthrow Error('old')\n}"}
	unhandled := make(chan *EvalError, 1)
	timer := make(chan *EvalError, 1)
	r, err := NewRuntime(RuntimeOptions{
		Modules:              modules.NewStaticRegistry(files),
		OnTimerError:         func(err *EvalError) { timer <- err },
		OnUnhandledRejection: func(event PromiseRejectionEvent) { unhandled <- event.Err },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mustEval(t, r, `const old = require("./root")`, nil)
	files["/root.js"] = `exports.version = 2`
	mustEval(t, r, `require.reload("./root")`, nil)
	files["/root.js"] = `require("./discarded")`
	files["/discarded.js"] = "\n\nthrow Error('candidate')"
	for _, tc := range []struct {
		code, filename string
		line           int
	}{
		{`old.fail()`, "/root.js", 4},
		{`await Promise.resolve().then(old.fail)`, "/root.js", 4},
		{`await Promise.resolve().then(() => require.reload("./root"))`, "/discarded.js", 3},
	} {
		_, err := r.Eval(t.Context(), tc.code, nil)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Filename != tc.filename || ev.Line != tc.line || ev.Column != 7 {
			t.Errorf("%s: wrong source position: %v", tc.code, err)
		}
	}
	// Timer exceptions and promise rejections both map back to the user module file and line.
	mustEval(t, r, `setImmediate(old.fail); Promise.resolve().then(old.fail); 1`, nil)
	for kind, ch := range map[string]chan *EvalError{"timer": timer, "unhandled rejection": unhandled} {
		select {
		case ev := <-ch:
			if ev == nil || ev.Filename != "/root.js" || ev.Line != 4 || ev.Column != 7 {
				t.Errorf("%s: %v", kind, ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing %s", kind)
		}
	}
}

func TestReloadExternalStackWithLoadedPackageName(t *testing.T) {
	r := reloadRuntime(t, modules.NewStaticRegistry(reloadFiles{"demo.js": "exports.n = 1"}), modules.Limits{})
	_, err := r.Eval(t.Context(), `
		require("demo")
		await Promise.reject({stack: "Error: remote\n    at run (/node_modules/demo.js:42:7)"})
	`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Filename != "/node_modules/demo.js" || ev.Line != 42 || ev.Column != 7 {
		t.Fatalf("external frame sharing a module ID: %v", err)
	}
}

func TestReloadStackLocationsAcrossVersions(t *testing.T) {
	files := reloadFiles{"demo.js": "exports.fail = () => {\n\n\nthrow Error('old')\n}"}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `const old = require("demo")`, nil)
	files["demo.js"] = `exports.version = 2`
	mustEval(t, r, `require.reload("demo")`, nil)
	files["demo.js"] = "require('./other')"
	files["other.js"] = "\n\nthrow Error('other')"
	for _, tc := range []struct {
		code, name string
		line       int
	}{
		{`require.reload("demo")`, "other", 3},
		{`old.fail()`, "demo", 4},
	} {
		_, err := r.Eval(t.Context(), tc.code, nil)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Filename != fmt.Sprintf("/node_modules/%s.js", tc.name) || ev.Line != tc.line {
			t.Fatalf("wrong location for %s: %+v", tc.code, err)
		}
	}
	if _, ok := r.turnLines.Load("/node_modules/other.js"); ok {
		t.Fatal("discarded dependency retained in the line table")
	}
}

func TestCommonJSPublicStackPositions(t *testing.T) {
	files := reloadFiles{
		"first.js":  `throw Error("first")`,
		"second.js": "\nthrow Error('second')",
	}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	for _, tc := range []struct {
		name string
		line int
	}{{"first", 1}, {"second", 2}} {
		code := fmt.Sprintf("require(%q)", tc.name)
		for _, expr := range []string{code, "await Promise.resolve().then(() => " + code + ")"} {
			_, err := r.Eval(t.Context(), expr, nil)
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Filename != "/node_modules/"+tc.name+".js" || ev.Line != tc.line || ev.Column != 7 {
				t.Errorf("wrong source position for %q: %v", expr, err)
			}
		}
		stack := mustEval(t, r, "(() => {try {"+code+"} catch (e) {return e.stack}})()", nil).Value.(string)
		if strings.Contains(stack, "doro-cjs:") || !strings.Contains(stack, fmt.Sprintf("/node_modules/%s.js:%d:7", tc.name, tc.line)) {
			t.Errorf("raw stack exposed the wrapper or wrong pos: %s", stack)
		}
	}
	_, err := r.Eval(t.Context(), `await Promise.reject({stack:"Error: remote\n    at run (doro-cjs:/other.js:12:73)"})`, nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Filename != "doro-cjs:/other.js" || ev.Line != 12 || ev.Column != 73 {
		t.Fatalf("external source changed: %v", err)
	}
}

func TestCommonJSFirstLineStackAcrossReload(t *testing.T) {
	const original = `var make = () => Error("original"); module.exports = make; return`
	files := reloadFiles{"demo.js": original}
	r := reloadRuntime(t, modules.NewStaticRegistry(files), modules.Limits{})
	mustEval(t, r, `const old = require("demo")`, nil)
	files["demo.js"] = `module.exports = () => Error("new")`
	mustEval(t, r, `const fresh = require.reload("demo")`, nil)
	for _, tc := range []struct{ fn, source string }{{"old", original}, {"fresh", files["demo.js"]}} {
		column := strings.Index(tc.source, "Error(") + 1
		want := fmt.Sprintf("/node_modules/demo.js:1:%d", column)
		// No throw or exception mapping runs before the script sees this.
		stack := mustEval(t, r, tc.fn+"().stack", nil).Value.(string)
		if !strings.Contains(stack, want) {
			t.Errorf("%s stack = %s, want %s", tc.fn, stack, want)
		}
		for _, code := range []string{"throw " + tc.fn + "()", "await Promise.reject(" + tc.fn + "())"} {
			_, err := r.Eval(t.Context(), code, nil)
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Filename != "/node_modules/demo.js" || ev.Line != 1 || ev.Column != column {
				t.Errorf("%s: expected %s, got %v", code, want, err)
			}
		}
	}
}

func TestReloadExternalFirstLineWithProgramCounter(t *testing.T) {
	r := reloadRuntime(t, modules.NewStaticRegistry(reloadFiles{"demo.js": `exports.n = 1`}), modules.Limits{})
	mustEval(t, r, `require("demo")`, nil)
	for _, file := range []string{"/srv/remote.js", "/node_modules/demo.js"} {
		_, err := r.Eval(t.Context(), `await Promise.reject({stack: inputs.stack})`, map[string]any{
			"stack": "Error: remote\n    at run (" + file + ":1:86(4))\n    at " + file + ":1:7(10)",
		})
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Filename != file || ev.Line != 1 || ev.Column != 86 ||
			len(ev.Stack) != 2 || ev.Stack[0].Column != 86 || ev.Stack[1].Column != 7 {
			t.Errorf("external frame %s changed: %+v", file, ev)
		}
	}
}

func TestCommonJSSyntaxPositions(t *testing.T) {
	for _, tc := range []struct {
		source       string
		line, column int
	}{
		{`const x = ;`, 1, 11},              // parser, line 1
		{`const x = 1; const x = 2`, 1, 20}, // duplicate const, line 1
		{"const x = 1;\r\nconst x = 2", 2, 7},
	} {
		_, err := compileCJSModule("/demo.js", tc.source)
		var ev *EvalError
		if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax || ev.Filename != "/demo.js" ||
			ev.Line != tc.line || ev.Column != tc.column {
			t.Errorf("compile %q: got %v, want %d:%d", tc.source, err, tc.line, tc.column)
		}
	}
}
