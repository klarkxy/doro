package mode_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestMode_TwoTurnAndBoundary(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("tests", map[string]any{
		"rows": mode.NewSyncFunc("tests.rows", func(context.Context, []any) (any, error) {
			return []map[string]any{
				{"name": "parser", "ok": false},
				{"name": "queue", "ok": true},
			}, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{
		Modules: reg,
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()
	r1, err := sess.Submit(ctx, mode.Request{
		Code: `const failures = require("tests").rows().filter(r => !r.ok); failures.length`,
	})
	if err != nil || r1.Status != mode.StatusCompleted || !r1.HasResult || r1.Value != int64(1) {
		t.Fatalf("turn 1 mismatch: res=%+v err=%v", r1, err)
	}

	r2, err := sess.Submit(ctx, mode.Request{
		Code: `failures.map(r => r.name)`,
	})
	if err != nil || !reflect.DeepEqual(r2.Value, []any{"parser"}) {
		t.Fatalf("turn 2 mismatch: res=%+v err=%v", r2, err)
	}

	// Verify syntax/runtime/close error sentinels match mode.* exports.
	if _, err := sess.Submit(ctx, mode.Request{Code: "const x = ;"}); !errors.Is(err, mode.ErrSyntax) {
		t.Fatalf("expected mode.ErrSyntax, got %v", err)
	}
	if _, err := sess.Submit(ctx, mode.Request{Code: "nope.x"}); !errors.Is(err, mode.ErrRuntime) {
		t.Fatalf("expected mode.ErrRuntime, got %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !sess.Closed() {
		t.Fatalf("expected Closed() == true")
	}
	if _, err := sess.Submit(ctx, mode.Request{Code: "1"}); !errors.Is(err, mode.ErrClosed) {
		t.Fatalf("expected mode.ErrClosed, got %v", err)
	}

	// Ensure exported Session methods expose no JS engine types.
	st := reflect.TypeOf(sess)
	for i := range st.NumMethod() {
		m := st.Method(i)
		for j := range m.Type.NumIn() {
			s := m.Type.In(j).String()
			if strings.Contains(s, "goja") || strings.Contains(s, "moejs") || strings.Contains(s, "moego") {
				t.Fatalf("method %s input %d exposes JS engine type: %s", m.Name, j, s)
			}
		}
		for j := range m.Type.NumOut() {
			s := m.Type.Out(j).String()
			if strings.Contains(s, "goja") || strings.Contains(s, "moejs") || strings.Contains(s, "moego") {
				t.Fatalf("method %s output %d exposes JS engine type: %s", m.Name, j, s)
			}
		}
	}
}

func TestMode_ErrorLineMappingAndSingleEvalSurface(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()

	// Bare object literal fails single-parse without retry; parenthesized works.
	if _, err := sess.Submit(ctx, mode.Request{Code: `{ a: 1, b: 2 }`}); !errors.Is(err, mode.ErrSyntax) {
		t.Fatalf("bare object literal: expected mode.ErrSyntax, got %v", err)
	}
	resObj, err := sess.Submit(ctx, mode.Request{Code: `({ a: 1, b: 2 })`})
	if err != nil || !resObj.HasResult || !reflect.DeepEqual(resObj.Value, map[string]any{"a": int64(1), "b": int64(2)}) {
		t.Fatalf("parenthesized object literal: res=%+v err=%v", resObj, err)
	}

	// Cross-turn stack trace line numbers map back to user source through public mode.* Error.
	if _, err := sess.Submit(ctx, mode.Request{Code: "function failHere() {\n  throw new Error('mapped')\n}"}); err != nil {
		t.Fatalf("define failHere: %v", err)
	}
	_, err = sess.Submit(ctx, mode.Request{Code: "const pad = 1\nfailHere()"})
	var me *mode.Error
	if !errors.Is(err, mode.ErrRuntime) || !errors.As(err, &me) {
		t.Fatalf("expected mode.Error(ErrRuntime), got %v", err)
	}
	if len(me.Stack) < 2 || me.Stack[0].Line != 2 || me.Stack[1].Line != 2 {
		t.Fatalf("mode.Error cross-turn stack lines mismatch: %+v", me.Stack)
	}
}

func TestMode_ControlledCommonJSAndIsolation(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("tests", map[string]any{
		"list": mode.NewFunc("tests.list", func(context.Context, []any) (any, error) {
			return []map[string]any{
				{"name": "parser", "ok": false},
				{"name": "queue", "ok": true},
			}, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}
	if err := reg.RegisterPackage("analyzer", map[string]string{
		"package.json": `{"name":"analyzer","exports":{".":{"require":"./index.cjs"}}}`,
		"index.cjs": `
			const tests = require("tests");
			let runs = 0;
			exports.failedNames = async function() {
				runs++;
				const rows = await tests.list();
				return { runs, names: rows.filter(r => !r.ok).map(r => r.name) };
			};
		`,
	}); err != nil {
		t.Fatalf("RegisterPackage analyzer: %v", err)
	}

	s1, err := mode.New(mode.Options{
		Modules:      reg,
		ModuleLimits: mode.ModuleLimits{MaxDepth: 8, MaxModules: 16},
	})
	if err != nil {
		t.Fatalf("mode.New s1: %v", err)
	}
	defer s1.Close()

	s2, err := mode.New(mode.Options{
		Modules: reg,
	})
	if err != nil {
		t.Fatalf("mode.New s2: %v", err)
	}
	defer s2.Close()

	ctx := context.Background()
	r1, err := s1.Submit(ctx, mode.Request{Code: `await require("analyzer").failedNames()`})
	if err != nil || !reflect.DeepEqual(r1.Value, map[string]any{"runs": int64(1), "names": []any{"parser"}}) {
		t.Fatalf("s1 turn 1 = (%+v, %v)", r1, err)
	}
	// Turn 2 in s1 reuses cached analyzer (runs == 2).
	r2, err := s1.Submit(ctx, mode.Request{Code: `await require("analyzer").failedNames()`})
	if err != nil || !reflect.DeepEqual(r2.Value, map[string]any{"runs": int64(2), "names": []any{"parser"}}) {
		t.Fatalf("s1 turn 2 = (%+v, %v)", r2, err)
	}
	// s2 has its own isolated cache (runs == 1).
	rS2, err := s2.Submit(ctx, mode.Request{Code: `await require("analyzer").failedNames()`})
	if err != nil || !reflect.DeepEqual(rS2.Value, map[string]any{"runs": int64(1), "names": []any{"parser"}}) {
		t.Fatalf("s2 turn 1 = (%+v, %v)", rS2, err)
	}

	// Host OS path rejected with mode.ErrInvalidSpecifier.
	if _, err := s1.Submit(ctx, mode.Request{Code: `require("/etc/passwd")`}); !errors.Is(err, mode.ErrInvalidSpecifier) {
		t.Fatalf("expected mode.ErrInvalidSpecifier for /etc/passwd, got %v", err)
	}
}

func TestMode_BootstrapSilentNoTurnSeqOrHistoryPollution(t *testing.T) {
	bgLogged := make(chan struct{})
	var bgOnce sync.Once
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("setup", map[string]any{
		"answer": mode.NewSyncFunc("setup.answer", func(context.Context, []any) (any, error) {
			return int64(42), nil
		}),
		"markBg": mode.NewSyncFunc("setup.markBg", func(context.Context, []any) (any, error) {
			bgOnce.Do(func() { close(bgLogged) })
			return nil, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	var (
		evMu      sync.Mutex
		events    []mode.TurnEvent
		exitCalls atomic.Int32
	)
	sess, err := mode.New(mode.Options{
		Modules: reg,
		OnTurnEvent: func(ev mode.TurnEvent) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		},
		OnExit: func(int) {
			exitCalls.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()

	// Run two silent Bootstrap calls before any public turn.
	if err := sess.Bootstrap(ctx, `
		console.log("bootstrap-1-silent-log");
		globalThis.bootHelper = () => require("setup").answer();
		"ignored-bootstrap-value"
	`); err != nil {
		t.Fatalf("Bootstrap 1: %v", err)
	}
	if err := sess.Bootstrap(ctx, `const bootConst = 100; await Promise.resolve("ok")`); err != nil {
		t.Fatalf("Bootstrap 2: %v", err)
	}

	// Failed bootstrap (syntax + runtime) must NOT increment turn_seq or set _error.
	if err := sess.Bootstrap(ctx, `const = ;`); !errors.Is(err, mode.ErrSyntax) {
		t.Fatalf("Bootstrap syntax error = %v, want ErrSyntax", err)
	}
	if err := sess.Bootstrap(ctx, `throw new Error("boot-fail")`); !errors.Is(err, mode.ErrRuntime) {
		t.Fatalf("Bootstrap runtime error = %v, want ErrRuntime", err)
	}

	// Canceled / timed-out bootstrap must honor ctx and soft-interrupt cleanly without incrementing turn_seq.
	toCtx, toCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer toCancel()
	if err := sess.Bootstrap(toCtx, `while (true) {}`); !errors.Is(err, mode.ErrTimeout) || sess.Closed() {
		t.Fatalf("Bootstrap timeout = %v (closed=%v), want soft ErrTimeout", err, sess.Closed())
	}

	// Internal Submit with exit() must not fire OnExit or allocate TurnSeq.
	if resExit, err := sess.Submit(ctx, mode.Request{Code: `exit(7)`, Internal: true}); err != nil || resExit.TurnSeq != 0 || !resExit.ExitRequested || resExit.ExitCode != 7 {
		t.Fatalf("Internal exit submit = (%+v, %v), want TurnSeq=0 ExitRequested=true ExitCode=7", resExit, err)
	}
	if exitCalls.Load() != 0 {
		t.Fatalf("OnExit fired %d times during Internal submit, want 0", exitCalls.Load())
	}

	evMu.Lock()
	if len(events) != 0 {
		t.Fatalf("expected 0 OnTurnEvent callbacks during Bootstrap, got %+v", events)
	}
	evMu.Unlock()

	// First real user turn MUST receive TurnSeq == 1, see bootstrapped globals,
	// observe clean _, _1, _error, and no leaked bootstrap console logs.
	r1, err := sess.Submit(ctx, mode.Request{
		Actor: "user",
		Code: `
			setTimeout(() => { console.log("bg-after-t1"); require("setup").markBg(); }, 10);
			({
				val: bootHelper() + bootConst,
				hadUnderscore: typeof _ === "undefined",
				hadUnderscore1: typeof _1 === "undefined",
				hadError: typeof _error === "undefined",
			})
		`,
	})
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if r1.TurnSeq != 1 {
		t.Fatalf("first public turn TurnSeq = %d, want 1", r1.TurnSeq)
	}
	if len(r1.BackgroundLogs) != 0 {
		t.Fatalf("bootstrap console log leaked into turn 1 BackgroundLogs: %+v", r1.BackgroundLogs)
	}
	want1 := map[string]any{
		"val":            int64(142),
		"hadUnderscore":  true,
		"hadUnderscore1": true,
		"hadError":       true,
	}
	if !reflect.DeepEqual(r1.Value, want1) {
		t.Fatalf("turn 1 value = %#v, want %#v", r1.Value, want1)
	}

	// Wait for turn 1's background log to be buffered, then run mid-session Internal submit.
	select {
	case <-bgLogged:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for background timer")
	}

	rInt, err := sess.Submit(ctx, mode.Request{
		Code:     `globalThis.midBoot = inputs.v; "mid-internal-val"`,
		Inputs:   map[string]any{"v": "injected"},
		Internal: true,
	})
	if err != nil {
		t.Fatalf("mid-session internal submit: %v", err)
	}
	if rInt.TurnSeq != 0 || len(rInt.BackgroundLogs) != 0 {
		t.Fatalf("mid-session internal submit = (TurnSeq:%d bg:%+v), want TurnSeq=0 empty bg", rInt.TurnSeq, rInt.BackgroundLogs)
	}

	// Second real user turn MUST receive TurnSeq == 2, still receive turn 1's BackgroundLogs,
	// and observe _ === _1 (untouched by mid-session internal submit).
	r2, err := sess.Submit(ctx, mode.Request{
		Actor: "user",
		Code:  `({ midBoot, prevVal: _1.val, sameUnderscore: _ === _1, has2BeforeEnd: typeof _2 === "undefined" })`,
	})
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if r2.TurnSeq != 2 {
		t.Fatalf("second public turn TurnSeq = %d, want 2", r2.TurnSeq)
	}
	want2 := map[string]any{
		"midBoot":        "injected",
		"prevVal":        int64(142),
		"sameUnderscore": true,
		"has2BeforeEnd":  true,
	}
	if !reflect.DeepEqual(r2.Value, want2) {
		t.Fatalf("turn 2 value = %#v, want %#v", r2.Value, want2)
	}
	if len(r2.BackgroundLogs) != 1 || r2.BackgroundLogs[0].Message != "bg-after-t1" {
		t.Fatalf("turn 2 BackgroundLogs = %+v, want [bg-after-t1]", r2.BackgroundLogs)
	}

	// Verify OnTurnEvent only saw turns 1 and 2.
	evMu.Lock()
	var evSummary []string
	for _, ev := range events {
		evSummary = append(evSummary, fmt.Sprintf("%s:%d", ev.Kind, ev.TurnSeq))
	}
	evMu.Unlock()
	wantEv := []string{"turn_start:1", "turn_end:1", "turn_start:2", "turn_end:2"}
	if !reflect.DeepEqual(evSummary, wantEv) {
		t.Fatalf("OnTurnEvent sequence = %v, want %v", evSummary, wantEv)
	}

	// Bootstrap on closed session returns ErrClosed.
	_ = sess.Close()
	if err := sess.Bootstrap(ctx, `1 + 1`); !errors.Is(err, mode.ErrClosed) {
		t.Fatalf("Bootstrap on closed session = %v, want ErrClosed", err)
	}
}

func TestMode_RedactUniformEgressWithoutMutatingVM(t *testing.T) {
	const secret = "sk-live-SUPERSECRET999"
	const secretAlt = "sk-live-ALTSECRET888"
	sentinelErr := errors.New("custom-host-sentinel")

	redact := func(s string) string {
		s = strings.ReplaceAll(s, secret, "[REDACTED]")
		s = strings.ReplaceAll(s, secretAlt, "[REDACTED]")
		return s
	}

	bgDone := make(chan struct{})
	var bgDoneOnce sync.Once
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("sec", map[string]any{
		"failHost": mode.NewSyncFunc("sec.failHost", func(context.Context, []any) (any, error) {
			return nil, fmt.Errorf("%w: token=%s", sentinelErr, secret)
		}),
		"markBg": mode.NewSyncFunc("sec.markBg", func(context.Context, []any) (any, error) {
			bgDoneOnce.Do(func() { close(bgDone) })
			return nil, nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	sess, err := mode.New(mode.Options{
		Modules:        reg,
		MaxResultBytes: 96,
		MaxLogBytes:    64,
		Redact:         redact,
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()

	// 1. Structured Result.Value: plain string, nested slice, map values, and map keys.
	//    Live JS object in VM must NOT be mutated.
	rVal, err := sess.Submit(ctx, mode.Request{
		Code: fmt.Sprintf(`
			const liveObj = {
				token: %q,
				nested: ["ok", %q],
				["key-" + %q]: "v1",
				["key-" + %q]: "v2",
			};
			liveObj
		`, secret, secret, secret, secretAlt),
	})
	if err != nil {
		t.Fatalf("structured value submit: %v", err)
	}
	rawJSON, _ := json.Marshal(rVal)
	if strings.Contains(string(rawJSON), secret) || strings.Contains(string(rawJSON), secretAlt) {
		t.Fatalf("secret leaked in structured Result JSON: %s", rawJSON)
	}
	// Verify live JS object inside the VM still holds the unredacted value.
	rLiveCheck, err := sess.Submit(ctx, mode.Request{
		Code: fmt.Sprintf(`liveObj.token === %q && liveObj.nested[1] === %q`, secret, secret),
	})
	if err != nil || rLiveCheck.Value != true {
		t.Fatalf("redaction mutated live JS object in VM: res=%+v err=%v", rLiveCheck, err)
	}

	// 2. Preview values (Map, circular object, oversized truncated string).
	for _, code := range []string{
		fmt.Sprintf(`new Map([[%q, %q]])`, secret, secret),
		fmt.Sprintf(`const c = { s: %q }; c.self = c; c`, secret),
		fmt.Sprintf(`"head-" + %q + "-" + "z".repeat(200)`, secret),
		fmt.Sprintf(`({ get x() { throw new Error(%q) } })`, secret),
	} {
		rPrev, err := sess.Submit(ctx, mode.Request{Code: code})
		if err != nil {
			t.Fatalf("preview submit %q: %v", code, err)
		}
		if !rPrev.Preview {
			t.Fatalf("expected Preview=true for %q, got %+v", code, rPrev)
		}
		if strings.Contains(fmt.Sprint(rPrev.Value), secret) {
			t.Fatalf("secret leaked in Preview for %q: %v", code, rPrev.Value)
		}
	}

	// 3. Foreground Logs (normal + single oversized truncated log line).
	rLog, err := sess.Submit(ctx, mode.Request{
		Code: fmt.Sprintf(`console.log("normal", %q); console.error("err", %q); "ok"`, secret, secret),
	})
	if err != nil {
		t.Fatalf("log submit: %v", err)
	}
	for _, entry := range rLog.Logs {
		if strings.Contains(entry.Message, secret) {
			t.Fatalf("secret leaked in foreground Logs: %+v", rLog.Logs)
		}
		if !strings.Contains(entry.Message, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] in foreground Logs: %+v", rLog.Logs)
		}
	}
	rHugeLog, err := sess.Submit(ctx, mode.Request{
		Code: fmt.Sprintf(`console.log("p".repeat(30) + %q + "q".repeat(100)); "ok"`, secret),
	})
	if err != nil {
		t.Fatalf("huge log submit: %v", err)
	}
	if len(rHugeLog.Logs) != 1 || strings.Contains(rHugeLog.Logs[0].Message, secret) || !strings.Contains(rHugeLog.Logs[0].Message, "[REDACTED]") {
		t.Fatalf("huge truncated log leaked or missed redaction: %+v", rHugeLog.Logs)
	}

	// 4. BackgroundLogs: timer console, timer error, and unhandled Promise rejection.
	if _, err := sess.Submit(ctx, mode.Request{
		Code: fmt.Sprintf(`
			Promise.reject(new Error("rej:" + %q));
			setTimeout(() => { console.log("bglog:" + %q); }, 5);
			setTimeout(() => { require("sec").markBg(); throw new Error("bgerr:" + %q); }, 10);
			"armed"
		`, secret, secret, secret),
	}); err != nil {
		t.Fatalf("arm bg submit: %v", err)
	}
	select {
	case <-bgDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for background timers")
	}
	var allBg []mode.LogEntry
	bgDeadline := time.Now().Add(2 * time.Second)
	for len(allBg) < 3 && time.Now().Before(bgDeadline) {
		rDrain, err := sess.Submit(ctx, mode.Request{Code: `"drain"`})
		if err != nil {
			t.Fatalf("drain submit: %v", err)
		}
		allBg = append(allBg, rDrain.BackgroundLogs...)
		if len(allBg) < 3 {
			time.Sleep(15 * time.Millisecond)
		}
	}
	if len(allBg) < 3 {
		t.Fatalf("expected >= 3 background log entries, got %+v", allBg)
	}
	for _, entry := range allBg {
		if strings.Contains(entry.Message, secret) {
			t.Fatalf("secret leaked in BackgroundLogs: %+v", allBg)
		}
		if !strings.Contains(entry.Message, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] in BackgroundLogs entry: %+v", entry)
		}
	}

	// 5. Error.Message, Error.Stack (func name), err.Error(), and Error.Cause (preserving errors.Is).
	rErr, err := sess.Submit(ctx, mode.Request{
		Code: `
			const obj = { ["fn_" + "` + secret + `"]() { throw new Error("boom: ` + secret + `"); } };
			obj["fn_" + "` + secret + `"]();
		`,
	})
	if !errors.Is(err, mode.ErrRuntime) || rErr.Error == nil {
		t.Fatalf("expected ErrRuntime, got res=%+v err=%v", rErr, err)
	}
	errJSON, _ := json.Marshal(rErr.Error)
	if strings.Contains(string(errJSON), secret) || strings.Contains(err.Error(), secret) {
		t.Fatalf("secret leaked in Error: json=%s err=%s", errJSON, err.Error())
	}
	if rErr.Error.Cause != nil && strings.Contains(rErr.Error.Cause.Error(), secret) {
		t.Fatalf("secret leaked in Error.Cause.Error(): %s", rErr.Error.Cause.Error())
	}

	// Host error wrapping a sentinel must scrub secret while preserving errors.Is.
	rHostErr, hostErr := sess.Submit(ctx, mode.Request{Code: `require("sec").failHost()`})
	if !errors.Is(hostErr, mode.ErrRuntime) || !errors.Is(hostErr, sentinelErr) {
		t.Fatalf("expected ErrRuntime wrapping sentinelErr, got %v", hostErr)
	}
	if strings.Contains(hostErr.Error(), secret) || strings.Contains(rHostErr.Error.Message, secret) {
		t.Fatalf("secret leaked in host error: %s / %s", hostErr.Error(), rHostErr.Error.Message)
	}

	// 6. One-shot mode.Run honors Options.Redact identically.
	rOne, err := mode.Run(ctx, mode.Options{Redact: redact}, mode.Request{
		Code: fmt.Sprintf(`console.log(%q); ({ k: %q })`, secret, secret),
	})
	if err != nil {
		t.Fatalf("mode.Run: %v", err)
	}
	oneJSON, _ := json.Marshal(rOne)
	if strings.Contains(string(oneJSON), secret) || !strings.Contains(string(oneJSON), "[REDACTED]") {
		t.Fatalf("mode.Run redaction mismatch: %s", oneJSON)
	}

	// 7. Long (>100B) secret straddling MaxResultBytes must be redacted BEFORE
	//    preview truncation so no secret prefix leaks (both top-level string and nested object).
	longSecret := "sk-proj-" + strings.Repeat("AbCdEf0123456789", 10) // 168 bytes (> 64B default slack)
	longPrefix := longSecret[:16]
	redactLong := func(s string) string {
		return strings.ReplaceAll(s, longSecret, "[REDACTED]")
	}
	sessLong, err := mode.New(mode.Options{
		MaxResultBytes: 100,
		Redact:         redactLong,
	})
	if err != nil {
		t.Fatalf("mode.New long secret: %v", err)
	}
	defer sessLong.Close()

	for _, tc := range []struct {
		name           string
		code           string
		expectRedacted bool
	}{
		{
			name:           "top_level_string_straddling_limit",
			code:           fmt.Sprintf(`"x".repeat(70) + %q + "y".repeat(50)`, longSecret),
			expectRedacted: true,
		},
		{
			name:           "nested_object_value_straddling_limit",
			code:           fmt.Sprintf(`({ pad: "x".repeat(60), k: %q })`, longSecret),
			expectRedacted: true,
		},
		{
			name:           "nested_object_value_tight_boundary_no_prefix_leak",
			code:           fmt.Sprintf(`({ pad: "x".repeat(70), k: %q })`, longSecret),
			expectRedacted: false,
		},
		{
			name:           "nested_object_huge_value_straddling_limit",
			code:           fmt.Sprintf(`({ pad: "x".repeat(60), k: %q + "z".repeat(5000) })`, longSecret),
			expectRedacted: true,
		},
		{
			name:           "nested_object_key_straddling_limit",
			code:           fmt.Sprintf(`({ pad: "x".repeat(60), [%q]: "v" })`, longSecret),
			expectRedacted: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rStraddle, err := sessLong.Submit(ctx, mode.Request{Code: tc.code})
			if err != nil {
				t.Fatalf("Submit(%s): %v", tc.name, err)
			}
			if !rStraddle.Preview || !rStraddle.Truncated {
				t.Fatalf("%s: expected Preview=true Truncated=true, got %+v", tc.name, rStraddle)
			}
			out := fmt.Sprint(rStraddle.Value)
			if len(out) > 100 {
				t.Fatalf("%s: preview exceeded MaxResultBytes=100: len=%d val=%q", tc.name, len(out), out)
			}
			if strings.Contains(out, longSecret) || strings.Contains(out, longPrefix) || strings.Contains(out, "sk-proj") {
				t.Fatalf("%s: long secret prefix leaked in truncated preview: %q", tc.name, out)
			}
			if tc.expectRedacted && !strings.Contains(out, "[REDACTED]") {
				t.Fatalf("%s: expected [REDACTED] in preview, got %q", tc.name, out)
			}
		})
	}

	// 6. Secrets containing quotes, backslashes, or newlines must be redacted BEFORE
	//    preview quoting or console.log JSON.stringify escapes them.
	t.Run("escaped_chars_in_preview_and_console_object", func(t *testing.T) {
		const trickySecret = "sk-line1\n\"quoted\\secret\""
		sessTricky, err := mode.New(mode.Options{
			Redact: func(s string) string {
				return strings.ReplaceAll(s, trickySecret, "[REDACTED]")
			},
		})
		if err != nil {
			t.Fatalf("mode.New(tricky): %v", err)
		}
		defer sessTricky.Close()

		rTricky, err := sessTricky.Submit(ctx, mode.Request{
			Code: fmt.Sprintf(`
				const s = %q;
				console.log({ secret: s });
				const c = { secret: s };
				c.self = c;
				c
			`, trickySecret),
		})
		if err != nil {
			t.Fatalf("Submit(tricky): %v", err)
		}
		if !rTricky.Preview {
			t.Fatalf("expected Preview=true for circular object, got %+v", rTricky)
		}
		prevStr := fmt.Sprint(rTricky.Value)
		if strings.Contains(prevStr, "sk-line1") || strings.Contains(prevStr, "quoted") || !strings.Contains(prevStr, "[REDACTED]") {
			t.Fatalf("tricky secret leaked or not redacted in preview: %q", prevStr)
		}
		if len(rTricky.Logs) != 1 || strings.Contains(rTricky.Logs[0].Message, "sk-line1") || !strings.Contains(rTricky.Logs[0].Message, "[REDACTED]") {
			t.Fatalf("tricky secret leaked or not redacted in console object log: %+v", rTricky.Logs)
		}
	})

	// 7. Distinct map keys that collide after redaction must both be preserved without silent overwrite.
	t.Run("colliding_redacted_map_keys_preserved", func(t *testing.T) {
		sessWide, err := mode.New(mode.Options{
			Redact: redact,
		})
		if err != nil {
			t.Fatalf("mode.New(wide): %v", err)
		}
		defer sessWide.Close()

		rMap, err := sessWide.Submit(ctx, mode.Request{
			Code: fmt.Sprintf(`({ ["key-" + %q]: "v1", ["key-" + %q]: "v2" })`, secret, secretAlt),
		})
		if err != nil {
			t.Fatalf("Submit(colliding keys): %v", err)
		}
		m, ok := rMap.Value.(map[string]any)
		if !ok || len(m) != 2 {
			t.Fatalf("expected 2 preserved entries after colliding redacted keys, got %#v", rMap.Value)
		}
	})
}

func TestMode_CollapseDeepStackTraces(t *testing.T) {
	sess, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	ctx := context.Background()

	// 1. Infinite recursion stack overflow -> bounded to 31 frames (15 head + 1 marker + 15 tail).
	rInf, err := sess.Submit(ctx, mode.Request{
		Code: `function inf(){ return inf(); }; inf()`,
	})
	var me *mode.Error
	if !errors.Is(err, mode.ErrRuntime) || !errors.As(err, &me) {
		t.Fatalf("infinite recursion: expected mode.Error(ErrRuntime), got %v", err)
	}
	if len(me.Stack) != 31 {
		t.Fatalf("infinite recursion stack len = %d, want 31", len(me.Stack))
	}
	marker := me.Stack[15]
	if !strings.HasPrefix(marker.FuncName, "... (") || !strings.HasSuffix(marker.FuncName, " frames omitted)") || marker.Line != 0 {
		t.Fatalf("unexpected omission marker at index 15: %+v", marker)
	}
	rawJSON, _ := json.Marshal(rInf)
	if len(rawJSON) > 4096 {
		t.Fatalf("collapsed stack trace Result JSON too large: %d bytes (want <= 4096)", len(rawJSON))
	}

	// 2. Deep non-overflow exception (depth 60) -> collapsed to 31 frames with head & tail preserved.
	_, errDeep := sess.Submit(ctx, mode.Request{
		Code: `
			function deepThrow(n) {
				if (n <= 0) throw new Error("deep-boom");
				return deepThrow(n - 1);
			}
			function entry() { return deepThrow(60); }
			entry();
		`,
	})
	if !errors.Is(errDeep, mode.ErrRuntime) || !errors.As(errDeep, &me) {
		t.Fatalf("deep throw: expected mode.Error(ErrRuntime), got %v", errDeep)
	}
	if len(me.Stack) != 31 {
		t.Fatalf("deep throw stack len = %d, want 31", len(me.Stack))
	}
	if !strings.Contains(me.Stack[15].FuncName, "frames omitted") {
		t.Fatalf("deep throw missing omission marker at index 15: %+v", me.Stack[15])
	}
	if me.Stack[0].FuncName != "deepThrow" {
		t.Fatalf("deep throw head frame = %+v, want deepThrow", me.Stack[0])
	}
	foundEntry := false
	for _, f := range me.Stack[16:] {
		if f.FuncName == "entry" {
			foundEntry = true
			break
		}
	}
	if !foundEntry {
		t.Fatalf("deep throw tail frames missing caller 'entry': %+v", me.Stack[16:])
	}

	// 3. Shallow stack (depth 10 <= 32) -> NOT collapsed, zero omission markers.
	_, errShallow := sess.Submit(ctx, mode.Request{
		Code: `
			function shallow(n) {
				if (n <= 0) throw new Error("shallow-boom");
				return shallow(n - 1);
			}
			shallow(10);
		`,
	})
	if !errors.Is(errShallow, mode.ErrRuntime) || !errors.As(errShallow, &me) {
		t.Fatalf("shallow throw: expected mode.Error(ErrRuntime), got %v", errShallow)
	}
	if len(me.Stack) < 11 || len(me.Stack) > 32 {
		t.Fatalf("shallow throw stack len = %d, want in [11, 32]", len(me.Stack))
	}
	for _, f := range me.Stack {
		if strings.Contains(f.FuncName, "frames omitted") {
			t.Fatalf("shallow stack should not be collapsed: %+v", me.Stack)
		}
	}

	// 4. Rejected Promise carrying a deep Error.stack string (parsed via parseJSStackString) -> collapsed to 31 frames.
	_, errRej := sess.Submit(ctx, mode.Request{
		Code: `
			function makeDeepErr(n) {
				if (n <= 0) return new Error("rejected-deep");
				return makeDeepErr(n - 1);
			}
			await Promise.reject(makeDeepErr(60));
		`,
	})
	if !errors.Is(errRej, mode.ErrRuntime) || !errors.As(errRej, &me) {
		t.Fatalf("deep rejected promise: expected mode.Error(ErrRuntime), got %v", errRej)
	}
	if len(me.Stack) != 31 || !strings.Contains(me.Stack[15].FuncName, "frames omitted") {
		t.Fatalf("deep rejected promise stack not collapsed properly: len=%d mid=%+v", len(me.Stack), me.Stack)
	}
}
