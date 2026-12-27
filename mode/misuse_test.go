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
		{`import x from "private"`, mode.ErrSyntax, nil},
		{`await import("private")`, mode.ErrSyntax, nil},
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
