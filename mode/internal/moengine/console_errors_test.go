package moengine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moejs"
)

func TestConsole_LevelsFormattingOrderingAndRedaction(t *testing.T) {
	var mu sync.Mutex
	var entries []ConsoleEntry
	r, err := NewRuntime(RuntimeOptions{
		Redact: func(s string) string {
			return strings.ReplaceAll(s, "secret\"tok", "***")
		},
		OnConsole: func(entry ConsoleEntry) {
			mu.Lock()
			entries = append(entries, entry)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	mustEval(t, r, `
		console.log("hello", 42, true, null, undefined);
		console.info({ msg: 'secret"tok', boxed: new String('secret"tok'), ['secret"tok']: 1, n: 1 });
		console.warn(new Error('bad secret"tok'), /abc/gi, Symbol("sym"), 123n);
		console.error(Object.create(null));
		const circ = { name: "loop" };
		circ.self = circ;
		console.debug(circ, { toString() { throw new Error("nope"); }, self: circ });
	`, nil)

	mu.Lock()
	got := append([]ConsoleEntry(nil), entries...)
	mu.Unlock()

	if len(got) != 5 {
		t.Fatalf("expected 5 console entries, got %d: %+v", len(got), got)
	}
	// OnConsole set => internal buffer remains empty.
	if len(r.Logs()) != 0 {
		t.Fatalf("expected internal Logs() buffer empty when OnConsole is set, got %+v", r.Logs())
	}

	wantLevels := []string{"log", "info", "warn", "error", "debug"}
	for i, lvl := range wantLevels {
		if got[i].Level != lvl {
			t.Errorf("entry %d level = %q, want %q", i, got[i].Level, lvl)
		}
		if got[i].Scope != 1 || got[i].Background {
			t.Errorf("entry %d scope/bg = (%d, %v), want (1, false)", i, got[i].Scope, got[i].Background)
		}
	}
	if got[0].Message != "hello 42 true null undefined" {
		t.Errorf("log message = %q", got[0].Message)
	}
	if got[1].Message != `{"msg":"***","boxed":"***","***":1,"n":1}` {
		t.Errorf("info message = %q (expected redaction of strings, boxed String, and keys before JSON escaping)", got[1].Message)
	}
	if !strings.Contains(got[2].Message, "Error: bad ***") ||
		!strings.Contains(got[2].Message, "/abc/gi") ||
		!strings.Contains(got[2].Message, "Symbol(sym)") ||
		!strings.Contains(got[2].Message, "123") ||
		strings.Contains(got[2].Message, "secret") {
		t.Errorf("warn message = %q", got[2].Message)
	}
	if got[3].Message != "{}" {
		t.Errorf("error Object.create(null) message = %q, want {}", got[3].Message)
	}
	if !strings.Contains(got[4].Message, "[object Object]") {
		t.Errorf("debug circular/throwing message = %q", got[4].Message)
	}
}

func TestConsole_ProxyAndNonPlainObjectRedaction(t *testing.T) {
	var mu sync.Mutex
	var entries []ConsoleEntry
	r, err := NewRuntime(RuntimeOptions{
		Redact: func(s string) string {
			s = strings.ReplaceAll(s, "TOP_SECRET", "***")
			s = strings.ReplaceAll(s, "secret\"tok", "***")
			s = strings.ReplaceAll(s, "SPLIT SECRET", "***")
			return s
		},
		OnConsole: func(entry ConsoleEntry) {
			mu.Lock()
			entries = append(entries, entry)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	res := mustEval(t, r, `
		let proxyGets = 0;
		const proxiedKey = new Proxy({ TOP_SECRET: 123 }, {
			get(target, prop, receiver) {
				if (prop === "TOP_SECRET") proxyGets++;
				return Reflect.get(target, prop, receiver);
			}
		});
		console.log(proxiedKey);
		console.log(new Proxy({ msg: 'secret"tok' }, {}));
		console.log(Object.assign(new Set(), { TOP_SECRET: 123 }));
		console.log({ toJSON() { return new Proxy({ TOP_SECRET: 456 }, {}); } });
		console.log("SPLIT", "SECRET");
		proxyGets;
	`, nil)
	if res.Value != int64(1) {
		t.Fatalf("expected Proxy get trap invoked once, got %v", res.Value)
	}

	mu.Lock()
	got := append([]ConsoleEntry(nil), entries...)
	mu.Unlock()

	want := []string{
		`{"***":123}`,
		`{"msg":"***"}`,
		`{"***":123}`,
		`{"***":456}`,
		`***`,
	}
	if len(got) != len(want) {
		t.Fatalf("expected %d console entries, got %d: %+v", len(want), len(got), got)
	}
	for i, w := range want {
		if got[i].Message != w {
			t.Errorf("entry %d = %q, want %q", i, got[i].Message, w)
		}
		if strings.Contains(got[i].Message, "TOP_SECRET") || strings.Contains(got[i].Message, "secret") || strings.Contains(got[i].Message, "SECRET") {
			t.Errorf("entry %d leaked unredacted secret: %q", i, got[i].Message)
		}
	}
}

func TestConsole_BackgroundAttributionAndNoCrossTurnLeakage(t *testing.T) {
	var mu sync.Mutex
	var entries []ConsoleEntry
	bgDone := make(chan struct{}, 1)
	r, err := NewRuntime(RuntimeOptions{
		OnConsole: func(entry ConsoleEntry) {
			mu.Lock()
			entries = append(entries, entry)
			mu.Unlock()
			if entry.Message == "bg-from-turn-1" {
				select {
				case bgDone <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// Turn 1 logs synchronously and schedules a background timer log.
	mustEval(t, r, `
		console.log("fg-turn-1");
		setTimeout(() => { console.log("bg-from-turn-1"); }, 15);
	`, nil)

	select {
	case <-bgDone:
	case <-time.After(2 * time.Second):
		t.Fatal("background console.log did not fire")
	}

	// Turn 2 throws after logging; Turn 3 must not see Turn 2's scope on its logs.
	if _, err := r.Eval(context.Background(), `console.log("fg-turn-2-before-throw"); throw new Error("fail-t2")`, nil); err == nil {
		t.Fatal("expected turn 2 error")
	}
	mustEval(t, r, `console.log("fg-turn-3")`, nil)

	// Turn 4 calls exit(9) inside toJSON; console.log must abort without emitting a bogus entry.
	exitRes := mustEval(t, r, `
		let afterExit = false;
		console.log({ toJSON() { exit(9); return "should-not-emit"; } });
		afterExit = true;
	`, nil)
	if !exitRes.ExitRequested || exitRes.ExitCode != 9 {
		t.Fatalf("expected ExitRequested=true ExitCode=9, got %+v", exitRes)
	}
	if chk := mustEval(t, r, `afterExit`, nil); chk.Value != false {
		t.Fatalf("code after console.log exit ran: %+v", chk)
	}

	// Turn 5 calls exit(11) inside a returned object's getter; buildResult must stop
	// immediately on interrupt without running the getter a second time.
	exitGetterRes := mustEval(t, r, `
		let getterExitRuns = 0;
		({ get trigger() { getterExitRuns++; exit(11); return 1; } })
	`, nil)
	if !exitGetterRes.ExitRequested || exitGetterRes.ExitCode != 11 {
		t.Fatalf("expected ExitRequested=true ExitCode=11 from getter, got %+v", exitGetterRes)
	}
	if chk := mustEval(t, r, `getterExitRuns`, nil); chk.Value != int64(1) {
		t.Fatalf("getter calling exit() ran %v times, want 1", chk.Value)
	}

	mu.Lock()
	got := append([]ConsoleEntry(nil), entries...)
	mu.Unlock()

	byMsg := make(map[string]ConsoleEntry, len(got))
	for _, e := range got {
		byMsg[e.Message] = e
	}
	if e, ok := byMsg["fg-turn-1"]; !ok || e.Scope != 1 || e.Background {
		t.Errorf("fg-turn-1 attribution = %+v", e)
	}
	if e, ok := byMsg["bg-from-turn-1"]; !ok || !e.Background {
		t.Errorf("bg-from-turn-1 should be Background=true, got %+v", e)
	}
	if e, ok := byMsg["fg-turn-2-before-throw"]; !ok || e.Scope != 2 || e.Background {
		t.Errorf("fg-turn-2-before-throw attribution = %+v", e)
	}
	if e, ok := byMsg["fg-turn-3"]; !ok || e.Scope != 3 || e.Background {
		t.Errorf("fg-turn-3 attribution = %+v", e)
	}
	if _, leaked := byMsg["should-not-emit"]; leaked {
		t.Errorf("console.log emitted entry after exit() inside toJSON")
	}
}

func TestErrors_MappingSyntaxRuntimeInterruptMemoryLimitAndInternal(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{MemoryLimit: 2 * 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// 1. SyntaxError maps wrapper lines back to user source lines.
	_, err = r.Eval(context.Background(), "const ok = 1;\nconst bad = ;\n", nil)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax || ev.Line != 2 {
		t.Fatalf("syntax error mapping = %+v (err=%v), want SyntaxError line 2", ev, err)
	}

	// 2. Runtime JS Exception preserves Error name, message, stack, and mapped user line numbers.
	_, err = r.Eval(context.Background(), "// line 1\nfunction boom() {\n  throw new TypeError('bad-arg');\n}\nboom();", nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || ev.Line != 3 || !strings.Contains(ev.Message, "TypeError: bad-arg") {
		t.Fatalf("runtime exception mapping = %+v (err=%v), want RuntimeError line 3", ev, err)
	}
	if len(ev.Stack) < 2 || ev.Stack[0].FuncName != "boom" || ev.Stack[0].Line != 3 {
		t.Fatalf("unexpected mapped stack: %+v", ev.Stack)
	}

	// Synchronous *moejs.Exception mapped through mapRuntimeError preserves *moejs.Exception via errors.As.
	var syncExErr error
	if err := r.loop.RunSync(func(vm *moejs.Runtime) {
		sc, cErr := moejs.CompileScript("sync.js", "function syncBoom() { throw new RangeError('sync-bad'); } syncBoom();")
		if cErr != nil {
			t.Errorf("CompileScript: %v", cErr)
			return
		}
		_, runErr := vm.RunScript(sc)
		syncExErr = r.mapRuntimeError("sync.js", runErr)
	}); err != nil {
		t.Fatal(err)
	}
	var rawEx *moejs.Exception
	if !errors.As(syncExErr, &rawEx) || rawEx == nil {
		t.Fatalf("expected *moejs.Exception accessible via errors.As on mapped runtime exception: %v", syncExErr)
	}

	// 3. InterruptedError (deadline exceeded) maps to ErrKindInterrupted and unwraps DeadlineExceeded.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err = r.Eval(ctx, `while (true) {}`, nil)
	if !errors.As(err, &ev) || ev.Kind != ErrKindInterrupted || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout interrupt mapping = %+v (err=%v)", ev, err)
	}

	// 4. MemoryLimitError maps to ErrKindRuntime (NOT ErrKindInterrupted) and unwraps moejs.ErrMemoryLimit.
	memEv := r.mapRuntimeError("turn-mem.js", &moejs.InterruptedError{
		Value: &moejs.MemoryLimitError{Limit: 1024, Allocated: 2048, Live: 512},
	})
	if memEv.Kind != ErrKindRuntime || !errors.Is(memEv, moejs.ErrMemoryLimit) {
		t.Fatalf("MemoryLimitError mapping = %+v, want ErrKindRuntime + ErrMemoryLimit", memEv)
	}

	// 5. InternalError maps cleanly to ErrKindRuntime and unwraps the inner panic error.
	innerPanic := errors.New("engine invariant broken")
	intEv := r.mapRuntimeError("turn-int.js", &moejs.InternalError{Value: innerPanic})
	if intEv.Kind != ErrKindRuntime || !errors.Is(intEv, innerPanic) || !strings.Contains(intEv.Message, "engine invariant broken") {
		t.Fatalf("InternalError mapping = %+v", intEv)
	}

	// 6. GoError forgery resistance: copying another GoError's .value cannot forge a Go cause.
	sentinel := errors.New("host-sentinel")
	failFn := NewFunc("fail", func(context.Context, []any) (any, error) {
		return nil, sentinel
	})
	_, err = r.Eval(context.Background(), `
		let stolen;
		try { await inputs.fail(); } catch (e) { stolen = e.value; }
		const forged = new GoError("forged");
		forged.value = stolen;
		throw forged;
	`, map[string]any{"fail": failFn})
	if errors.Is(err, sentinel) {
		t.Fatalf("forged GoError unexpectedly carried original host sentinel cause: %v", err)
	}

	// 7. Genuine host error rejection preserves wrapped Go error cause and GoError identity.
	_, err = r.Eval(context.Background(), `await inputs.fail()`, map[string]any{"fail": failFn})
	if !errors.Is(err, sentinel) {
		t.Fatalf("genuine host error lost sentinel cause: %v", err)
	}
}

type nilHostError struct{ cause error }

func (*nilHostError) Error() string   { return "nil host error" }
func (e *nilHostError) Unwrap() error { return e.cause }
func (e *nilHostError) Is(error) bool { panic("called Is on typed nil") }
func (e *nilHostError) As(any) bool   { panic("called As on typed nil") }

func TestErrors_AsyncArgumentWithTypedNilBranch(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	detail := &InputError{Category: ErrInvalidArgument, Path: "arg[0].private", Message: "expected text"}
	var empty *nilHostError
	failure := errors.Join(detail, empty)
	fn := NewFunc("check", func(context.Context, []any) (any, error) { return nil, failure })
	inputs := map[string]any{"fn": fn}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = r.Eval(ctx, "await inputs.fn()", inputs)
	var ev *EvalError
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || strings.Contains(ev.Message, "private") {
		t.Fatalf("expected a settled argument rejection without leaked path, got %v", err)
	}
	// Even a negative match must traverse the whole tree without calling
	// methods on the typed nil after the submission has returned.
	if !errors.Is(err, failure) || !errors.Is(err, detail) || !errors.Is(err, ErrInvalidArgument) ||
		!errors.Is(err, empty) || errors.Is(err, context.Canceled) {
		t.Fatal("lost or misclassified a joined host error")
	}
	var matched *nilHostError
	var absent *moejs.Exception
	if !errors.As(err, &matched) || matched != nil || errors.As(err, &absent) {
		t.Fatal("unexpected type matching for a typed nil branch")
	}
	got, err := r.Eval(ctx, "try { await inputs.fn() } catch (e) { return e instanceof GoError }", inputs)
	if err != nil || got.Value != true {
		t.Fatalf("next call did not reject normally: %v, %v", got.Value, err)
	}
}

type classifiedHostError struct {
	exception *moejs.Exception
	detail    *InputError
}

func (e *classifiedHostError) Error() string        { return e.exception.Error() }
func (e *classifiedHostError) Unwrap() error        { return e.exception }
func (e *classifiedHostError) Is(target error) bool { return target == ErrInvalidArgument }
func (e *classifiedHostError) As(target any) bool {
	p, ok := target.(**InputError)
	if ok {
		*p = e.detail
	}
	return ok
}

func TestErrors_HostExceptionPreservesWrapperMatching(t *testing.T) {
	foreign := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	installGoError(foreign.Realm())
	sc, err := moejs.CompileScript("foreign.js", `
		var reads = 0;
		const bad = new GoError("foreign");
		bad.toString = () => { reads++; return "foreign"; };
		Object.defineProperty(bad, "value", { get() { reads++; } });
		throw bad;
	`)
	if err != nil {
		t.Fatal(err)
	}
	_, thrown := foreign.RunScript(sc)
	ex, ok := thrown.(*moejs.Exception)
	if !ok {
		t.Fatalf("expected a foreign *moejs.Exception, got %T (%v)", thrown, thrown)
	}
	failure := &classifiedHostError{exception: ex, detail: &InputError{Message: "custom detail"}}
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	fn := NewFunc("check", func(context.Context, []any) (any, error) { return nil, failure })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = r.Eval(ctx, "await inputs.fn()", map[string]any{"fn": fn})
	var ev *EvalError
	var matched *classifiedHostError
	var detail *InputError
	var nested *moejs.Exception
	if !errors.As(err, &ev) || ev.Kind != ErrKindRuntime || !errors.Is(err, ErrInvalidArgument) || !errors.Is(err, failure) {
		t.Errorf("lost classification or identity: %v", err)
	}
	if !errors.As(err, &matched) || matched != failure || !errors.As(err, &detail) || detail != failure.detail {
		t.Error("lost the original wrapper type or its custom As result")
	}
	readsVal := getGlobal(foreign.Realm(), "reads")
	if !errors.As(err, &nested) || nested != ex || errors.Is(err, context.Canceled) || valueToInteger(readsVal) != 0 {
		t.Errorf("lost nested exception or re-entered foreign VM: nested=%v reads=%v", nested, readsVal)
	}
}

func TestErrors_DetachedErrorMappingPreservesScriptStack(t *testing.T) {
	vm := moejs.NewRuntime(moejs.Options{MutableIntrinsics: true})
	sc, err := moejs.CompileScript("test.js", "throw new Error('script')")
	if err != nil {
		t.Fatal(err)
	}
	_, thrown := vm.RunScript(sc)
	ex, ok := thrown.(*moejs.Exception)
	if !ok {
		t.Fatalf("expected *moejs.Exception, got %T (%v)", thrown, thrown)
	}
	// Populate Stack from the throwing VM before detaching.
	if ex.Stack == "" {
		ex.Stack = vm.StackTrace(ex)
	}
	r := new(Runtime)
	ev := r.mapRuntimeError("test.js", ex)
	if ev.Message != "Error: script" || len(ev.Stack) == 0 || ev.Stack[0].Filename != "test.js" {
		t.Fatalf("lost script error or stack: %+v", ev)
	}
}
