package mode_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode"
	"github.com/klarkxy/doro/mode/internal/engine"
)

func TestArgumentDiagnosticBudget(t *testing.T) {
	// The secret crosses both clipping boundaries and changes under quoting.
	secret := "private\"\\\n%s" + strings.Repeat("界", 180)
	redact := func(s string) string { return strings.ReplaceAll(s, secret, "***") }
	cause := errors.New("bad %s " + secret + strings.Repeat("读", 250))
	handlerErr := fmt.Errorf("%w: %w", mode.ErrInvalidArgument, cause)
	for _, tc := range []struct {
		name     string
		sync     bool
		validate bool
	}{
		{"validator", true, true},
		{"async validator", false, true},
		{"handler", true, false},
		{"async handler", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := mode.HostFuncOptions{Name: "op-" + secret + strings.Repeat("名", 150), Sync: tc.sync}
			if tc.validate {
				opts.ValidateArgs = func([]any) error { return cause }
			}
			fn := mode.NewHostFunc(opts, func(context.Context, []any) (any, error) {
				return nil, handlerErr
			})
			s, err := mode.New(mode.Options{Redact: redact})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			res, err := s.Submit(t.Context(), mode.Request{Code: "await inputs.fn()", Inputs: map[string]any{"fn": fn}})
			if !errors.Is(err, mode.ErrRuntime) || res.Error == nil {
				t.Fatal(err)
			}
			if !tc.validate && (!errors.Is(err, mode.ErrInvalidArgument) || !errors.Is(err, cause)) {
				t.Fatalf("lost handler cause: %v", err)
			}
			msg := res.Error.Message
			if len(msg) > 512 || !utf8.ValidString(msg) || strings.Contains(msg, "private") ||
				!strings.Contains(msg, "op-***") || !strings.Contains(msg, "bad %s ***读") ||
				!strings.HasSuffix(msg, "help() to inspect available operations)") {
				t.Errorf("unsafe or incomplete diagnostic (%d bytes): %q", len(msg), msg)
			}
			// Egress redaction cannot repair a secret already split inside the VM.
			if catalogEval(t, s, `String(_error).includes("private") || String(_error).length > 512 ||
				typeof _error.value?.Unwrap === "function"`) != false {
				t.Error("live error was not scrubbed before clipping")
			}
		})
	}
}

func TestSyncArgumentException(t *testing.T) {
	cause := &engine.InputError{Category: mode.ErrInvalidArgument, Path: "arg[0].private", Message: "bad input"}
	fn := mode.NewSyncFunc("check", func(context.Context, []any) (any, error) { return nil, cause })
	s := catalogSession(t, nil)
	res, err := s.Submit(t.Context(), mode.Request{Code: `
		const original = Promise.prototype.then
		Promise.prototype.then = function() { Promise.prototype.then = original; inputs.fn() }
		1`, Inputs: map[string]any{"fn": fn}})
	var detail *engine.InputError
	if !errors.Is(err, mode.ErrRuntime) || !errors.Is(err, mode.ErrInvalidArgument) ||
		!errors.As(err, &detail) || detail != cause || res.Error == nil || len(res.Error.Stack) == 0 {
		t.Fatalf("lost exception, stack or host cause: %+v, %v", res.Error, err)
	}
	if catalogEval(t, s, `String(_error).includes("private") || typeof _error.value.Unwrap === "function"`) != false {
		t.Fatal("host cause exposed to JS")
	}
}

func TestArgumentBudgetAfterRedaction(t *testing.T) {
	redact := strings.NewReplacer("private", "MASK", "MASK", strings.Repeat("界", 200),
		"check arguments", strings.Repeat("查", 200), "available operations", strings.Repeat("项", 200)).Replace
	reg := mode.NewStaticRegistry(nil)
	fail := func(context.Context, []any) (any, error) {
		return nil, fmt.Errorf("%w: private", mode.ErrInvalidArgument)
	}
	fn := mode.NewHostFunc(mode.HostFuncOptions{Name: "tools.run", MinArgs: 1, Detail: "takes a count"}, fail)
	if err := reg.RegisterNative("tools", map[string]any{"run": fn}); err != nil {
		t.Fatal(err)
	}
	for code, suffix := range map[string]string{
		`await require("tools").run()`:  ` (help("function:tools:run"))`,
		`await require("tools").run(1)`: ` (help("function:tools:run"))`,
		`await inputs.fn(1)`:            " (help())",
	} {
		req := mode.Request{Code: code, Inputs: map[string]any{"fn": mode.NewFunc("op", fail)}}
		res, err := mode.Run(t.Context(), mode.Options{Modules: reg, Redact: redact}, req)
		if !errors.Is(err, mode.ErrRuntime) || res.Error == nil {
			t.Fatal(err)
		}
		msg := res.Error.Message
		if len(msg) > 512 || !utf8.ValidString(msg) || strings.Contains(msg, "private") ||
			!strings.HasSuffix(msg, suffix) {
			t.Errorf("unsafe or incomplete diagnostic (%d bytes): %.100q", len(msg), msg)
		}
	}
}

func TestArgumentHintRequiresCatalogEntry(t *testing.T) {
	fn := mode.NewHostFunc(mode.HostFuncOptions{
		Name: "tools.run", MinArgs: 1, Detail: "takes a count",
	}, func(context.Context, []any) (any, error) { return nil, nil })
	// The module can still load when its exports don't fit in the catalog.
	for _, tc := range []string{"oversized module", "full catalog", "different function", "earlier discovery"} {
		t.Run(tc, func(t *testing.T) {
			reg := mode.NewStaticRegistry(nil)
			exports := map[string]any{"run": fn}
			code := `await require("tools").run()`
			discoveries := 0
			if tc == "earlier discovery" {
				if err := reg.RegisterModule(mode.NativeModule{Name: "earlier", Discover: func() []mode.Operation {
					discoveries++
					return nil
				}}); err != nil {
					t.Fatal(err)
				}
				code = `for (let i=0; i<10; i++) { try { await require("tools").run() } catch {} }` + code
			} else if tc == "different function" {
				exports["run"] = mode.NewFunc("tools.run", func(context.Context, []any) (any, error) { return nil, nil })
				code = "await inputs.fn()"
			} else {
				many := make(map[string]any, 8192)
				for i := range 8192 {
					many[fmt.Sprintf("f%d", i)] = fn
				}
				if tc == "oversized module" {
					many["run"] = fn
					exports = many
				} else if err := reg.RegisterNative("earlier", many); err != nil {
					t.Fatal(err)
				}
			}
			if err := reg.RegisterNative("tools", exports); err != nil {
				t.Fatal(err)
			}
			s := catalogSession(t, reg)
			res, err := s.Submit(t.Context(), mode.Request{Code: code, Inputs: map[string]any{"fn": fn}})
			if !errors.Is(err, mode.ErrRuntime) || res.Error == nil ||
				strings.Contains(res.Error.Message, "function:tools:run") ||
				!strings.Contains(res.Error.Message, "pass the called function to help()") {
				t.Fatalf("expected function fallback: %v", err)
			}
			if discoveries != 0 {
				t.Fatalf("argument errors ran discovery %d times", discoveries)
			}
			if tc != "different function" && catalogEval(t, s, `help(require("tools").run).includes("takes a count")`) != true {
				t.Fatal("direct function help missing")
			}
		})
	}
}

func TestArgumentDiagnosticLiteralHelpID(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	fn := mode.NewHostFunc(mode.HostFuncOptions{
		Name: "tools.%s%d", MinArgs: 1, Detail: "takes a count",
	}, func(context.Context, []any) (any, error) {
		return nil, fmt.Errorf("%w: expected 100%% %s", mode.ErrInvalidArgument, strings.Repeat("值", 140))
	})
	if err := reg.RegisterNative("tools", map[string]any{"%s%d": fn}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	for _, code := range []string{`await require("tools")["%s%d"]()`, `await require("tools")["%s%d"](0)`} {
		res, err := s.Submit(t.Context(), mode.Request{Code: code})
		const link = `help("function:tools:%s%d")`
		if !errors.Is(err, mode.ErrRuntime) || res.Error == nil || !strings.HasSuffix(res.Error.Message, link+")") ||
			len(res.Error.Message) > 512 || !utf8.ValidString(res.Error.Message) || strings.Contains(res.Error.Message, "%!") {
			t.Errorf("expected literal help link for %s: %v", code, err)
		}
		if catalogEval(t, s, link+`.includes("takes a count")`) != true {
			t.Fatal("help link did not resolve to function details")
		}
	}
}

func TestWrappedArgumentPathIsPrivate(t *testing.T) {
	detail := &engine.InputError{
		Category: mode.ErrInvalidArgument, Path: "arg[1][2].private.key", Message: "expected a string",
	}
	wrapped := fmt.Errorf("host validation: %w", detail)
	for _, tc := range []struct {
		name     string
		validate error
	}{
		{"handler", nil},
		{"validator", detail},
		{"wrapped validator", wrapped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := mode.HostFuncOptions{Name: "check"}
			if tc.validate != nil {
				opts.ValidateArgs = func([]any) error { return tc.validate }
			}
			fn := mode.NewHostFunc(opts, func(context.Context, []any) (any, error) { return nil, wrapped })
			s := catalogSession(t, nil)
			res, err := s.Submit(t.Context(), mode.Request{Code: "await inputs.fn()", Inputs: map[string]any{"fn": fn}})
			if !errors.Is(err, mode.ErrRuntime) || res.Error == nil {
				t.Fatal(err)
			}
			if tc.validate == nil && !errors.Is(err, detail) {
				t.Fatalf("lost original host error: %v", err)
			}
			for _, msg := range []string{res.Error.Message, catalogEval(t, s, "String(_error)").(string)} {
				if strings.Contains(msg, "private") || !strings.Contains(msg, "arg[1][2]: expected a string") {
					t.Errorf("unsafe or incomplete argument diagnostic: %q", msg)
				}
			}
		})
	}
}

type argumentRegistry struct {
	*mode.StaticRegistry
	lookups []string
}

func (r *argumentRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	r.lookups = append(r.lookups, name)
	return r.StaticRegistry.LookupNative(name)
}

func TestArgumentHintsAvoidRegistryProbes(t *testing.T) {
	fn := mode.NewHostFunc(mode.HostFuncOptions{
		Name: "tools.run", Detail: "takes a count", Sync: true, MinArgs: 1,
	}, func(context.Context, []any) (any, error) { return nil, nil })
	reg := &argumentRegistry{StaticRegistry: mode.NewStaticRegistry(nil)}
	if err := reg.RegisterNative("earlier", nil); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("tools", map[string]any{"run": fn}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	for _, call := range []string{"inputs.fn()", "run()"} {
		if call == "run()" {
			catalogEval(t, s, `const run = require("tools").run`)
		}
		reg.lookups = nil
		res, err := s.Submit(t.Context(), mode.Request{
			Code:   "try { " + call + " } catch(e) { return String(e) }",
			Inputs: map[string]any{"fn": fn},
		})
		msg, _ := res.Value.(string)
		if err != nil || !strings.Contains(msg, "expected at least") || !strings.Contains(msg, "pass the called function to help()") {
			t.Fatalf("%s: %v, %v", call, res.Value, err)
		}
		if len(reg.lookups) != 0 {
			t.Errorf("%s: caught argument error caused module lookups: %v", call, reg.lookups)
		}
	}
}

func TestArgumentHelpAfterInputDocEviction(t *testing.T) {
	fn := mode.NewHostFunc(mode.HostFuncOptions{
		Name: "check", Detail: "takes a count", MinArgs: 1,
	}, func(context.Context, []any) (any, error) { return nil, nil })
	s := catalogSession(t, nil)
	if _, err := s.Submit(t.Context(), mode.Request{Code: "const saved = inputs.fn", Inputs: map[string]any{"fn": fn}}); err != nil {
		t.Fatal(err)
	}
	many := make([]any, 256)
	for i := range many {
		many[i] = fn
	}
	if _, err := s.Submit(t.Context(), mode.Request{Code: "const recent = inputs.more[255]", Inputs: map[string]any{"more": many}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"saved", "recent"} {
		doc := catalogEval(t, s, "help("+name+")").(string)
		res, err := s.Submit(t.Context(), mode.Request{Code: "await " + name + "()"})
		if !errors.Is(err, mode.ErrRuntime) || res.Error == nil {
			t.Fatal(err)
		}
		want := name == "recent"
		if strings.Contains(doc, "takes a count") != want || strings.Contains(res.Error.Message, "pass the called function to help()") != want {
			t.Errorf("%s: help=%q error=%q", name, doc, res.Error.Message)
		}
	}
}

func TestForwardedArgumentRespectsSessionRedaction(t *testing.T) {
	const secret = "9876543210123456"
	res, forwarded := mode.Run(t.Context(), mode.Options{
		Redact: func(s string) string { return strings.ReplaceAll(s, secret, "[hidden]") },
	}, mode.Request{Code: "1", Inputs: map[string]any{"private": int64(9876543210123456)}})
	var detail *engine.InputError
	if !errors.Is(forwarded, mode.ErrInvalidInput) || !errors.As(forwarded, &detail) ||
		!strings.Contains(detail.Message, secret) || !strings.Contains(forwarded.Error(), "[hidden]") {
		t.Fatalf("expected a redacted session error wrapping an input failure: %v", forwarded)
	}
	for name, failure := range map[string]error{
		"session":       forwarded,
		"wrapped cause": fmt.Errorf("validation: %w", res.Error.Cause),
	} {
		t.Run(name, func(t *testing.T) {
			s := catalogSession(t, nil)
			fn := mode.NewHostFunc(mode.HostFuncOptions{
				Name: "check", ValidateArgs: func([]any) error { return failure },
			}, func(context.Context, []any) (any, error) { return nil, nil })
			req := mode.Request{Code: "try { await inputs.fn() } catch (e) { return String(e) }", Inputs: map[string]any{"fn": fn}}
			caught, err := s.Submit(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			req.Code = "await inputs.fn()"
			failed, err := s.Submit(t.Context(), req)
			if !errors.Is(err, mode.ErrRuntime) || failed.Error == nil {
				t.Fatalf("expected argument error: %v", err)
			}
			for _, msg := range []string{caught.Value.(string), failed.Error.Message, catalogEval(t, s, "String(_error)").(string)} {
				if strings.Contains(msg, secret) || strings.Contains(msg, "private") || !strings.Contains(msg, "[hidden]") {
					t.Errorf("diagnostic lost redaction or exposed a path: %q", msg)
				}
			}
		})
	}
}

func TestCopiedHostValueDoesNotSupplyErrorCause(t *testing.T) {
	s := catalogSession(t, nil)
	cause := errors.New("host only")
	fn := mode.NewSyncFunc("fail", func(context.Context, []any) (any, error) { return nil, cause })
	const rethrow = `
		try { inputs.fail() } catch (e) {
			const ordinary = Error("script failure")
			ordinary.value = e.value
			throw ordinary
		}
	`
	for name, code := range map[string]string{
		"rejection": rethrow,
		"exception": `
			const original = Promise.prototype.then
			Promise.prototype.then = function() {
				Promise.prototype.then = original
				` + rethrow + `
			}
			1`,
	} {
		res, err := s.Submit(t.Context(), mode.Request{Code: code, Inputs: map[string]any{"fail": fn}})
		if !errors.Is(err, mode.ErrRuntime) || res.Error == nil || res.Error.Message != "Error: script failure" || errors.Is(err, cause) {
			t.Errorf("%s: an ordinary Error acquired a copied Go cause: %v", name, err)
		}
	}
}

func TestRejectionCauseIgnoresDescriptorSetters(t *testing.T) {
	for _, reason := range []string{"({value: 1})", "host"} {
		t.Run(reason, func(t *testing.T) {
			s := catalogSession(t, nil)
			cause := errors.New("original")
			fn := mode.NewSyncFunc("fail", func(context.Context, []any) (any, error) { return nil, cause })
			res, err := s.Submit(t.Context(), mode.Request{Inputs: map[string]any{"fail": fn}, Code: `
				let writes = 0
				let host
				try { inputs.fail() } catch (e) { host = e }
				Object.defineProperty(Object.prototype, "value", {
					configurable: true, set(v) { writes++ }
				})
				throw ` + reason})
			if !errors.Is(err, mode.ErrRuntime) || res.Error == nil || errors.Is(err, cause) != (reason == "host") {
				t.Fatalf("lost or misattributed error: %v", err)
			}
			if got := catalogEval(t, s, "delete Object.prototype.value; writes"); got != int64(0) {
				t.Fatalf("extracting a cause triggered %v setter calls", got)
			}
		})
	}
}

func TestWrappedNativeArgumentHelp(t *testing.T) {
	fn := mode.NewHostFunc(mode.HostFuncOptions{
		Name: "tools.run", Detail: "takes a count", Sync: true, MinArgs: 1,
	}, func(context.Context, []any) (any, error) { return nil, nil })
	reg := &argumentRegistry{StaticRegistry: mode.NewStaticRegistry(nil)}
	if err := reg.RegisterNative("tools", map[string]any{"run": fn}); err != nil {
		t.Fatal(err)
	}
	s := catalogSession(t, reg)
	catalogEval(t, s, `
		const tools = require("tools")
		const original = tools.run
		tools.run = (...args) => original(...args)
	`)
	if catalogEval(t, s, `help(tools.run).includes("takes a count")`) != false {
		t.Fatal("wrapper unexpectedly has native docs")
	}
	const link = `help("function:tools:run")`
	for _, code := range []string{
		"tools.run()",
		`let reads = 0
		Object.defineProperty(tools, "run", {get() { reads++; throw Error("getter") }})
		original()`,
	} {
		reg.lookups = nil
		res, err := s.Submit(t.Context(), mode.Request{Code: code})
		if !errors.Is(err, mode.ErrRuntime) || res.Error == nil || !strings.Contains(res.Error.Message, link) ||
			strings.Contains(res.Error.Message, "pass the called function") {
			t.Errorf("expected catalog help for a replaced export: %v", err)
		}
		if len(reg.lookups) != 0 {
			t.Errorf("diagnostic queried the registry: %v", reg.lookups)
		}
	}
	if got := catalogEval(t, s, `[reads, `+link+`.includes("takes a count")].join("|")`); got != "0|true" {
		t.Fatalf("getter calls and catalog help: %v", got)
	}
}

func TestArgumentDiagnosticHidesJoinedPaths(t *testing.T) {
	first := &engine.InputError{Category: mode.ErrInvalidArgument, Path: "arg[0].private.first", Message: "expected a count"}
	second := &engine.InputError{Category: mode.ErrInvalidArgument, Path: "arg[1].private.second", Message: "expected text"}
	failure := fmt.Errorf("validation: %w", errors.Join(first, second))
	fn := mode.NewFunc("check", func(context.Context, []any) (any, error) { return nil, failure })
	s := catalogSession(t, nil)
	res, err := s.Submit(t.Context(), mode.Request{Code: "await inputs.fn()", Inputs: map[string]any{"fn": fn}})
	if !errors.Is(err, first) || !errors.Is(err, second) || !errors.Is(err, mode.ErrRuntime) || res.Error == nil {
		t.Fatalf("lost an input failure: %v", err)
	}
	for _, msg := range []string{res.Error.Message, catalogEval(t, s, "String(_error)").(string)} {
		if strings.Contains(msg, "private") || !strings.Contains(msg, "arg[0]: expected a count") ||
			!strings.Contains(msg, "arg[1]: expected text") {
			t.Errorf("unsafe or incomplete joined diagnostic: %q", msg)
		}
	}
}

func TestCopiedHostValueWithNestedJSException(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterPackage("broken", map[string]string{"data.json": "{"}); err != nil {
		t.Fatal(err)
	}
	for name, code := range map[string]string{
		"exception": `
			const original = Promise.prototype.then
			Promise.prototype.then = function() {
				Promise.prototype.then = original
				const failure = Error("script")
				failure.value = saved.value
				throw failure
			}
			1`,
		"rejection":  "throw saved",
		"bare cause": "throw saved.value",
	} {
		t.Run(name, func(t *testing.T) {
			s := catalogSession(t, reg)
			// JSON module errors wrap the parser's original JS exception.
			catalogEval(t, s, `
				let reads = 0, saved
				try { require("broken/data.json") } catch (e) { saved = e }
				if (!String(saved).includes("failed to parse JSON")) throw Error("expected parse error")
				Object.setPrototypeOf(SyntaxError.prototype, GoError.prototype)
				Object.defineProperty(SyntaxError.prototype, "value", {get() { reads++ }})
			`)
			res, err := s.Submit(t.Context(), mode.Request{Code: code})
			var input *engine.InputError
			if !errors.Is(err, mode.ErrRuntime) || res.Error == nil || errors.Is(err, context.Canceled) || errors.As(err, &input) {
				t.Fatalf("unexpected submission error: %v", err)
			}
			if got := catalogEval(t, s, "reads"); got != int64(0) {
				t.Fatalf("error inspection re-entered JS %v times", got)
			}
		})
	}
}

func TestForwardedArgumentHidesPartlyRedactedPath(t *testing.T) {
	const secret = "9876543210123456"
	source, forwarded := mode.Run(t.Context(), mode.Options{
		Redact: func(s string) string { return strings.ReplaceAll(s, secret, "[hidden]") },
	}, mode.Request{Code: "1", Inputs: map[string]any{
		"privatePrefix": map[string]any{secret + ": privateSuffix\nother": int64(9876543210123456)},
	}})
	var detail *engine.InputError
	if !errors.As(forwarded, &detail) || !strings.Contains(detail.Path, secret) ||
		!strings.Contains(forwarded.Error(), "privatePrefix.[hidden]") {
		t.Fatalf("expected a partially redacted input path: %v", forwarded)
	}
	for name, failure := range map[string]error{
		"session":       forwarded,
		"wrapped cause": fmt.Errorf("validation: %w", source.Error.Cause),
	} {
		t.Run(name, func(t *testing.T) {
			s := catalogSession(t, nil)
			fn := mode.NewFunc("check", func(context.Context, []any) (any, error) {
				return nil, errors.Join(mode.ErrInvalidArgument, failure)
			})
			req := mode.Request{Code: "try { await inputs.fn() } catch (e) { return String(e) }", Inputs: map[string]any{"fn": fn}}
			caught, err := s.Submit(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			req.Code = "await inputs.fn()"
			failed, err := s.Submit(t.Context(), req)
			if failed.Error == nil || !errors.Is(err, mode.ErrInvalidArgument) || !errors.Is(err, detail) {
				t.Fatalf("lost host error: %v", err)
			}
			for _, msg := range []string{caught.Value.(string), failed.Error.Message, catalogEval(t, s, "String(_error)").(string)} {
				if strings.Contains(msg, secret) || strings.Contains(msg, "private") || strings.Contains(msg, "other") ||
					!strings.Contains(msg, "help()") {
					t.Errorf("unsafe or incomplete diagnostic: %q", msg)
				}
			}
		})
	}
}

func TestHostErrorCauseFollowsOriginalObject(t *testing.T) {
	cause := errors.New("host failure")
	fn := mode.NewSyncFunc("fail", func(context.Context, []any) (any, error) { return nil, cause })
	for _, tc := range []struct {
		name    string
		rethrow string
		want    bool
	}{
		{"derived prototype", "Object.setPrototypeOf(e, Object.create(GoError.prototype)); throw e", true},
		{"copied value", "const fake = new GoError('script'); fake.value = e.value; throw fake", false},
		{"swapped value", "try { require('absent') } catch (other) { other.value = e.value; throw other }", false},
		{"bare value", "throw e.value", true},
	} {
		for _, path := range []string{"rejection", "exception"} {
			if tc.name == "bare value" && path == "exception" {
				continue // Only rejected bare Go values are unboxed.
			}
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				s := catalogSession(t, nil)
				code := "try { inputs.fail() } catch (e) { " + tc.rethrow + " }"
				if path == "exception" {
					code = `
						const then = Promise.prototype.then
						Promise.prototype.then = function() {
							Promise.prototype.then = then
							` + code + `
						}
						1`
				}
				res, err := s.Submit(t.Context(), mode.Request{Code: code, Inputs: map[string]any{"fail": fn}})
				if !errors.Is(err, mode.ErrRuntime) || res.Error == nil || errors.Is(err, cause) != tc.want {
					t.Fatalf("host cause match = %v, want %v: %v", errors.Is(err, cause), tc.want, err)
				}
			})
		}
	}
}

func TestForwardedInputArgumentBudget(t *testing.T) {
	_, forwarded := mode.Run(t.Context(), mode.Options{}, mode.Request{
		Code: "1", Inputs: map[string]any{"private": int64(9876543210123456)},
	})
	if !errors.Is(forwarded, mode.ErrInvalidInput) {
		t.Fatal(forwarded)
	}
	failure := errors.Join(mode.ErrInvalidArgument, forwarded, errors.New(strings.Repeat("说明", 160)))
	fn := mode.NewFunc("check", func(context.Context, []any) (any, error) { return nil, failure })
	for name, opts := range map[string]mode.Options{
		"plain":    {},
		"expanded": {Redact: func(s string) string { return strings.ReplaceAll(s, "说明", "更长的说明") }},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := mode.Run(t.Context(), opts, mode.Request{
				Code: "await inputs.fn()", Inputs: map[string]any{"fn": fn},
			})
			if res.Error == nil || res.Status != mode.StatusInvalidInput || !errors.Is(err, failure) ||
				!errors.Is(err, mode.ErrInvalidArgument) || !errors.Is(err, forwarded) {
				t.Fatalf("lost joined failure: %v", err)
			}
			msg := res.Error.Message
			if len(msg) > 512 || !utf8.ValidString(msg) || strings.Contains(msg, "private") ||
				!strings.HasPrefix(msg, "GoError: host function") || !strings.HasSuffix(msg, "help() to inspect available operations)") {
				t.Errorf("unsafe or incomplete session diagnostic (%d bytes): %q", len(msg), msg)
			}
		})
	}
}

func TestJoinedNilSessionError(t *testing.T) {
	var empty *mode.Error
	for name, inner := range map[string]*mode.Error{
		"nil":         empty,
		"wrapped nil": {Status: mode.StatusRuntimeError, Message: "forwarded error", Cause: empty},
	} {
		t.Run(name, func(t *testing.T) {
			failure := errors.Join(mode.ErrInvalidArgument, inner)
			fn := mode.NewFunc("check", func(context.Context, []any) (any, error) { return nil, failure })
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			res, err := mode.Run(ctx, mode.Options{}, mode.Request{
				Code: "await inputs.fn()", Inputs: map[string]any{"fn": fn},
			})
			if res.Status != mode.StatusRuntimeError || !errors.Is(err, failure) || !errors.Is(err, mode.ErrInvalidArgument) ||
				!errors.Is(err, inner) || errors.Is(err, context.Canceled) {
				t.Fatalf("expected a settled host failure with its captured chain, got %v", err)
			}
		})
	}
}
