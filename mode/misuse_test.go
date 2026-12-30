package mode_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode"
)

func TestPromiseArgumentHintPreservesBackgroundWork(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	calls := 0
	echo := mode.NewSyncFunc("echo", func(_ context.Context, args []any) (any, error) {
		calls++
		return args[0], nil
	})
	run := func(code string) (mode.Result, error) {
		return s.Submit(t.Context(), mode.Request{Code: code, Inputs: map[string]any{"echo": echo}})
	}
	decl, err := run(`let runs = 0; const task = sleep(1).then(() => ++runs)`)
	if err != nil || decl.HasResult || decl.Error != nil {
		t.Fatalf("background declaration: %+v, %v", decl, err)
	}
	bad, err := run(`inputs.echo([task])`)
	if !errors.Is(err, mode.ErrRuntime) || bad.Error == nil || !strings.Contains(bad.Error.Message, "await Promise.all") || calls != 0 {
		t.Fatalf("Promise misuse: %+v, %v, calls=%d", bad, err, calls)
	}
	ok, err := run(`inputs.echo(await Promise.all([task]))[0] === 1 && runs === 1`)
	if err != nil || ok.Value != true || calls != 1 {
		t.Fatalf("await existing work: %+v, %v, calls=%d", ok, err, calls)
	}
	// An arbitrary constructor name or a then field is not evidence of a Promise.
	plain, err := run(`inputs.echo({constructor: {name: "Promise"}, then: "ok"}).then`)
	if err != nil || plain.Value != "ok" {
		t.Fatalf("plain object: %+v, %v", plain, err)
	}
	missing, err := run(`_1`)
	if !errors.Is(err, mode.ErrRuntime) || missing.Error == nil || !strings.Contains(missing.Error.Message, "help()") || strings.Contains(missing.Error.Message, "session.") {
		t.Fatalf("no saved result or session controls: %+v, %v", missing, err)
	}
	other, err := run(`_1x`)
	if err == nil || other.Error == nil || strings.Contains(other.Error.Message, "hint:") {
		t.Fatalf("unrelated reference: %+v, %v", other, err)
	}
}

func TestHistoryHintAfterDeletingLatestName(t *testing.T) {
	s := catalogSession(t, nil)
	catalogEval(t, s, `"kept"`)
	catalogEval(t, s, `"replaced"`)
	catalogEval(t, s, `({ answer: 42 })`)
	res, err := s.Submit(t.Context(), mode.Request{Code: `
		let reads = 0
		Object.defineProperty(globalThis, "_2", {get() { reads++; throw Error("getter") }})
		Object.defineProperty(globalThis, "session", {get() { reads++; throw Error("getter") }})
		delete globalThis._3
		_3
	`})
	if !errors.Is(err, mode.ErrRuntime) || res.Error == nil {
		t.Fatalf("missing history name: %v", err)
	}
	msg := res.Error.Message
	if !strings.Contains(msg, "_3") || !strings.Contains(msg, "may still be in _") ||
		!strings.Contains(msg, "help()") || strings.Contains(msg, "session.") || strings.Contains(msg, "raw result is unavailable") {
		t.Errorf("misleading history hint: %q", msg)
	}
	got := catalogEval(t, s, `
		const latest = _
		const listed = help();
		[latest.answer, listed.includes("History vars: _1"), listed.includes("_3"),
			dir().includes("_1"), dir().includes("_3"), reads].join("|")
	`)
	if got != "42|true|false|true|false|0" {
		t.Fatalf("latest result, history listing, getter calls: %v", got)
	}
}

func TestHostMisuseHintBudget(t *testing.T) {
	opts := mode.Options{MisuseHints: []mode.MisuseHint{
		{Module: "missing", Message: "Use " + strings.Repeat("读", 1024)},
		{Member: "unknown", Message: "Use " + strings.Repeat("读", 1024)},
	}}
	for _, code := range []string{`require("missing")`, `({}).unknown()`} {
		res, err := mode.Run(t.Context(), opts, mode.Request{Code: code})
		if err == nil || res.Error == nil || !strings.Contains(res.Error.Message, "Use 读") ||
			len(res.Error.Message) > 512 || !utf8.ValidString(res.Error.Message) {
			t.Fatalf("%s: expected bounded UTF-8 hint, got %+v", code, res.Error)
		}
	}
}

type unlistedRegistry struct{ *mode.StaticRegistry }

func (unlistedRegistry) ListAvailable() []mode.ModuleInfo { return nil }

func TestCustomHintsRedactBeforeClipping(t *testing.T) {
	const secret = "private-keep-me-hidden"
	opts := mode.Options{MisuseHints: []mode.MisuseHint{{Module: "x", Message: strings.Repeat("a", 375) + secret}}, Redact: func(s string) string { return strings.ReplaceAll(s, secret, "***") }}
	res, err := mode.Run(t.Context(), opts, mode.Request{Code: `require("x")`})
	if !errors.Is(err, mode.ErrModuleNotFound) || res.Error == nil || strings.Contains(res.Error.Message, "private") || !strings.Contains(res.Error.Message, "***") {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestMisuseHintsOnlySuggestVisibleCapabilities(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("fs", map[string]any{
		"read": mode.NewFunc("fs.read", func(context.Context, []any) (any, error) { return nil, nil }),
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		code    string
		want    error
		modules mode.ModuleRegistry
	}{
		{`require("fs").readFileSync("private")`, mode.ErrCapabilityNotFound, nil},
		{`fs.readFileSync("private")`, mode.ErrRuntime, nil},
		{`require("node:fs")`, mode.ErrModuleNotFound, nil},
		{`require("private".repeat(5000))`, mode.ErrModuleNotFound, nil},
		{`require("/private/file")`, mode.ErrInvalidSpecifier, nil},
		{`require(null)`, mode.ErrRuntime, nil},
		{`import x from "private"`, mode.ErrModuleNotFound, nil},
		{`await import("private")`, mode.ErrModuleNotFound, nil},
		{`export default 123`, mode.ErrSyntax, nil},
		{`require("fs").readFileSync("private")`, mode.ErrRuntime, unlistedRegistry{reg}},
		{`require("fs"); require("node:fs")`, mode.ErrCapabilityNotFound, unlistedRegistry{reg}},
	} {
		res, err := mode.Run(t.Context(), mode.Options{Modules: tc.modules}, mode.Request{Code: tc.code})
		if !errors.Is(err, tc.want) || res.Error == nil {
			t.Fatalf("%s: %+v, %v", tc.code, res, err)
		}
		msg := res.Error.Message
		if !strings.Contains(msg, `help.search("")`) || !strings.Contains(msg, "require.available()") ||
			strings.Contains(msg, "private") || strings.Contains(msg, "fs.read") || strings.Contains(msg, `require("fs")`) || len(msg) > 512 {
			t.Errorf("%s: %q", tc.code, msg)
		}
		if tc.want == mode.ErrSyntax && (res.Status != mode.StatusSyntaxError || !strings.Contains(msg, "CommonJS")) {
			t.Errorf("%s: %+v", tc.code, res.Error)
		}
	}
}

func TestReloadRejectionsOmitRequestedNames(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterSource("/node_modules/private-file.js", []byte("exports.n = 1")); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("private-native", nil); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{
		`require.reload("private-file")`,
		`require("private-file"); require.reload("private-file")`,
		`require.reload("private-native")`,
		`require("private-native"); require.reload("private-native")`,
	} {
		res, err := mode.Run(t.Context(), mode.Options{Modules: reg}, mode.Request{Code: code})
		if !errors.Is(err, mode.ErrRuntime) || res.Error == nil || strings.Contains(res.Error.Message, "private") || strings.Contains(err.Error(), "private") {
			t.Errorf("%s: unexpected public error %+v (%v)", code, res.Error, err)
		}
	}
}

func TestReloadResolveErrorsAreRedacted(t *testing.T) {
	loaderErr := errors.New("private loader detail")
	reg := mode.NewStaticRegistry(mode.SourceLoaderFunc(func(path string) ([]byte, error) {
		if path == "/node_modules/private-blocked/package.json" {
			return nil, errors.Join(mode.ErrModuleAccessDenied, loaderErr)
		}
		if path == "/node_modules/private-loader/package.json" {
			return nil, loaderErr
		}
		return nil, mode.ErrModuleNotFound
	}))
	if err := reg.RegisterSource("/node_modules/private-pkg/package.json", []byte(`{"exports":{}}`)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		code string
		want error
	}{
		{`require.reload("private-loader")`, loaderErr},
		{`require.reload("private-blocked")`, mode.ErrModuleAccessDenied},
		{`require("private-blocked")`, mode.ErrModuleAccessDenied},
		{`require.reload("private-missing")`, mode.ErrModuleNotFound},
		{`await Promise.resolve().then(() => require.reload("private-missing"))`, mode.ErrModuleNotFound},
		{`require.reload("/private/path")`, mode.ErrInvalidSpecifier},
		{`require.reload("private/sub.mjs")`, mode.ErrUnsupportedFormat},
		{`require("private-pkg/private-sub")`, mode.ErrSubpathNotExported},
		{`require.reload("private-pkg/private-sub")`, mode.ErrSubpathNotExported},
		{`await Promise.resolve().then(() => require.reload("private-pkg"))`, mode.ErrSubpathNotExported},
	} {
		res, err := mode.Run(t.Context(), mode.Options{Modules: reg}, mode.Request{Code: tc.code})
		if !errors.Is(err, tc.want) || res.Error == nil {
			t.Fatalf("%s: got %+v, %v, want %v", tc.code, res.Error, err, tc.want)
		}
		if res.Error.Filename != "turn-1.js" || res.Error.Line != 1 {
			t.Errorf("expected the caller location, got %+v", res.Error)
		}
		for _, frame := range res.Error.Stack {
			if frame.Filename == "<doro-bootstrap>" {
				t.Errorf("internal reload frame in public stack: %+v", res.Error.Stack)
			}
		}
		if tc.want == mode.ErrModuleAccessDenied && (!errors.Is(err, mode.ErrInvalidSpecifier) ||
			!strings.Contains(res.Error.Message, "access denied")) {
			t.Errorf("denied read lost its error classification: %v", err)
		}
		if tc.want == mode.ErrModuleNotFound && !errors.Is(err, mode.ErrCapabilityNotFound) {
			t.Errorf("missing module lost capability error: %v", err)
		}
		if msg := res.Error.Message; strings.Contains(msg, "private") || strings.Contains(err.Error(), "private") ||
			!strings.Contains(msg, `help.search("")`) || !strings.Contains(msg, "require.available()") {
			t.Errorf("%s: unexpected diagnostic %q (%v)", tc.code, msg, err)
		}
	}
}

func TestHistoryHintRequiresAutomaticUnderscore(t *testing.T) {
	for _, take := range []string{
		`_ = "mine"`, `const _ = "mine"`, `delete globalThis._`,
		`Object.defineProperty(globalThis, "_", {get() { reads++; throw Error("getter") }})`,
	} {
		for _, before := range []bool{true, false} {
			s := catalogSession(t, nil)
			setup, overwrite := "", take+";"
			if before {
				setup, overwrite = overwrite, ""
			}
			catalogEval(t, s, `let reads = 0; `+setup+` 42`)
			res, err := s.Submit(t.Context(), mode.Request{Code: overwrite + ` delete globalThis._1; _1`})
			if !errors.Is(err, mode.ErrRuntime) || res.Error == nil || !strings.Contains(res.Error.Message, "help()") ||
				strings.Contains(res.Error.Message, "may still be in _") {
				t.Errorf("takeover %s before=%t: %v", take, before, err)
			}
			if got := catalogEval(t, s, "reads"); got != int64(0) {
				t.Fatalf("read _ getter %v times", got)
			}
		}
	}
}

func TestHistoryHintIgnoresDescriptorSetters(t *testing.T) {
	s := catalogSession(t, nil)
	catalogEval(t, s, "let writes = 0; 42")
	res, err := s.Submit(t.Context(), mode.Request{Code: `
		Object.defineProperty(Object.prototype, "set", {
			configurable: true, set(v) { writes++; _ = "changed" }
		})
		delete globalThis._1
		_1
	`})
	if !errors.Is(err, mode.ErrRuntime) || res.Error == nil || !strings.Contains(res.Error.Message, "may still be in _") {
		t.Fatalf("missing recovery hint: %v", err)
	}
	if got := catalogEval(t, s, `delete Object.prototype.set; [writes, _, String(_error)].join("|")`); got != "0|42|ReferenceError: _1 is not defined" {
		t.Fatalf("writes, latest and error after recovery check: %v", got)
	}
}

// The Go host needs its typed error back. JavaScript receives only the
// public classification, even when an application catches the exception.
func TestModuleErrorKeepsPrivateCauseOnHost(t *testing.T) {
	for _, kind := range []error{mode.ErrSubpathNotExported, mode.ErrInvalidSpecifier, mode.ErrModuleNotFound, mode.ErrUnsupportedFormat, errors.New("private cause")} {
		loaderErr := &moduleFixtureError{kind}
		reg := mode.NewStaticRegistry(mode.SourceLoaderFunc(func(string) ([]byte, error) {
			return nil, loaderErr
		}))
		for _, code := range []string{
			`require("private-example")`,
			`require.reload("private-example")`,
			`await Promise.resolve().then(() => require.reload("private-example"))`,
		} {
			res, err := mode.Run(t.Context(), mode.Options{Modules: reg}, mode.Request{Code: code})
			var actual *moduleFixtureError
			// A not-found probe continues to other candidates; the resolver
			// reports its own final miss, not an individual probe error.
			if !errors.Is(err, kind) || (kind != mode.ErrModuleNotFound &&
				(!errors.Is(err, loaderErr) || !errors.As(err, &actual) || actual != loaderErr)) {
				t.Errorf("%s lost the loader error: %v", code, err)
			}
			if res.Error == nil || strings.Contains(res.Error.Message, "private") || strings.Contains(err.Error(), "private") {
				t.Errorf("private diagnostic: %+v, %v", res.Error, err)
			}
		}
		res, err := mode.Run(t.Context(), mode.Options{Modules: reg}, mode.Request{Code: `
			(() => {
				try { require("private-example") } catch (e) {
					return typeof e.value.Unwrap === "undefined" &&
						!String(e).includes("private") && !String(e.value).includes("private")
				}
			})()
		`})
		if err != nil || res.Value != true {
			t.Errorf("resolution cause exposed to JS: %+v, %v", res, err)
		}
	}
}

type moduleFixtureError struct{ kind error }

func (e *moduleFixtureError) Error() string { return "private loader diagnostic" }
func (e *moduleFixtureError) Unwrap() error { return e.kind }

func TestBorrowFloorModuleErrorKeepsPrivateCauseOnHost(t *testing.T) {
	loaderErr := &moduleFixtureError{mode.ErrSubpathNotExported}
	reg := mode.NewStaticRegistry(mode.SourceLoaderFunc(func(string) ([]byte, error) {
		return nil, loaderErr
	}))
	var sess *mode.Session
	child := mode.NewFunc("child", func(ctx context.Context, args []any) (any, error) {
		return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "child"}, func(ctx context.Context) (any, error) {
			_, err := sess.Submit(ctx, mode.Request{Actor: "child", Code: args[0].(string)})
			return nil, err
		})
	})
	var err error
	sess, err = mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	for _, code := range []string{
		`require("private-module")`,
		`await Promise.resolve().then(() => require.reload("private-module"))`,
	} {
		submit := func(js string) (mode.Result, error) {
			return sess.Submit(t.Context(), mode.Request{Actor: "parent", Code: js, Inputs: map[string]any{"child": child, "code": code}})
		}
		got, err := submit(`
			await inputs.child(inputs.code).catch(e =>
				typeof e.value.Unwrap === "undefined" && typeof e.value.Cause === "undefined" &&
				!String(e).includes("private") && !String(e.value).includes("private"))
		`)
		if err != nil || got.Value != true {
			t.Errorf("%s: nested loader cause accessible to script: %+v, %v", code, got, err)
		}
		got, err = submit(`await inputs.child(inputs.code)`)
		var actual *moduleFixtureError
		if !errors.Is(err, mode.ErrSubpathNotExported) || !errors.As(err, &actual) || actual != loaderErr ||
			got.Error == nil || strings.Contains(err.Error(), "private") || strings.Contains(got.Error.Message, "private") {
			t.Errorf("%s: nested caller lost typed cause or exposed private message: %+v, %v", code, got.Error, err)
		}
	}
}
