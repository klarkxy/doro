package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

const internalRunUserModuleName = "doro/run_user"

// runUserBootstrapJS mounts a read-only frozen global `user` participant in
// `doro run` so unattended scripts get a catchable window.ErrUnattended when
// calling `await user.ask(...)` instead of ReferenceError (CLI.md, API.md).
const runUserBootstrapJS = `"use strict";
(function () {
  const u = require("` + internalRunUserModuleName + `");
  Object.defineProperty(globalThis, "user", {
    value: Object.freeze({
      name: u.name,
      status: u.status,
      ask: u.ask,
    }),
    writable: false,
    enumerable: true,
    configurable: false,
  });
})();
`

type runUserOverlayRegistry struct {
	base    mode.ModuleRegistry
	exports map[string]any
}

func (o *runUserOverlayRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if name == internalRunUserModuleName {
		return &mode.NativeModule{
			Name:    internalRunUserModuleName,
			Exports: o.exports,
		}, true
	}
	if o.base != nil {
		return o.base.LookupNative(name)
	}
	return nil, false
}

func (o *runUserOverlayRegistry) CatalogNativeSource(owner mode.ModuleRegistry, name string) mode.ModuleRegistry {
	if owner != o || name == internalRunUserModuleName {
		return nil
	}
	return o.base
}

func (o *runUserOverlayRegistry) UnwrapModuleSources() mode.ModuleRegistry { return o.base }
func (o *runUserOverlayRegistry) UnwrapInMemoryHelp() mode.ModuleRegistry  { return o.base }

func (o *runUserOverlayRegistry) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	return mode.LoadSourceWithOrigin(o.base, virtualPath)
}

func (o *runUserOverlayRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if o.base != nil {
		return o.base.LoadSource(virtualPath)
	}
	return nil, mode.ErrModuleNotFound
}

func (o *runUserOverlayRegistry) ListNative() []string {
	if o.base == nil {
		return nil
	}
	names := slices.Clone(o.base.ListNative())
	slices.Sort(names)
	return names
}

func (o *runUserOverlayRegistry) ListAvailable() []mode.ModuleInfo {
	// The bootstrap participant is private even if the base published a
	// module with the same name. Resolution always selects the overlay.
	return slices.DeleteFunc(mode.ModuleCandidates(o.base), func(info mode.ModuleInfo) bool {
		return info.Name == internalRunUserModuleName
	})
}

func buildRunUserExports() map[string]any {
	unattended := window.UnattendedUserAsker("run")
	return map[string]any{
		"name": "user",
		"status": mode.NewSyncFunc("user.status", func(_ context.Context, _ []any) (any, error) {
			return map[string]any{
				"name":      "user",
				"kind":      "human",
				"available": false,
			}, nil
		}),
		"ask": mode.NewFunc("user.ask", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: user.ask(question, opts?) requires a question string", mode.ErrInvalidArgument)
			}
			question, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("%w: user.ask question must be a string", mode.ErrInvalidArgument)
			}
			secret := false
			if len(args) >= 2 && args[1] != nil {
				opts, ok := args[1].(map[string]any)
				if !ok {
					return nil, fmt.Errorf("%w: user.ask options must be an object", mode.ErrInvalidArgument)
				}
				if rawSec, exists := opts["secret"]; exists {
					b, ok := rawSec.(bool)
					if !ok {
						return nil, fmt.Errorf("%w: user.ask options.secret must be a boolean", mode.ErrInvalidArgument)
					}
					secret = b
				}
			}
			if secret {
				return nil, window.ErrSecretUnsupported
			}
			_, err := unattended(ctx, window.UserAskRequest{
				FromActor: "run",
				Question:  question,
				Secret:    false,
			})
			return nil, err
		}),
	}
}

// Exit codes returned by `doro run` and other CLI commands.
// They distinguish normal completion, script/runtime failures, syntax/CLI/file
// errors, and execution timeouts.
const (
	// ExitOK indicates the script completed successfully.
	ExitOK = 0

	// ExitRuntimeError indicates an uncaught JS runtime error, invalid input
	// rejected by the runtime boundary, or an internal execution failure.
	ExitRuntimeError = 1

	// ExitSyntaxError indicates a JS syntax error, invalid CLI usage/flags,
	// unreadable script file, or malformed --inputs JSON.
	ExitSyntaxError = 2

	// ExitTimeout indicates JS execution exceeded its timeout or was canceled.
	ExitTimeout = 124

	// ExitInterrupted indicates execution was aborted by user interrupt (Ctrl+C).
	ExitInterrupted = 130
)

type runScriptOptions struct {
	ScriptPath       string
	InputsRaw        string
	JSON             bool
	Timeout          time.Duration
	ModeOptions      mode.Options
	BootstrapScripts []string
	LiveConsole      bool
	Control          *runControl
	Interrupt        <-chan struct{}
	DebugRecorder    *debuglog.Recorder
}

// runControl coordinates process.exit(code) unwinding and synchronized live
// stdout/stderr streaming for a single `doro run` invocation.
type runControl struct {
	mu       sync.Mutex
	cancelFn context.CancelFunc
	drainFn  func(time.Duration) bool
	exited   bool
	exitCode int

	outMu     sync.Mutex
	stdout    io.Writer
	stderr    io.Writer
	outClosed bool
}

func newRunControl(stdout, stderr io.Writer) *runControl {
	return &runControl{
		stdout: stdout,
		stderr: stderr,
	}
}

func (c *runControl) setCancel(fn context.CancelFunc) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.cancelFn = fn
	alreadyExited := c.exited
	c.mu.Unlock()
	if alreadyExited && fn != nil {
		fn()
	}
}

func (c *runControl) setDrain(fn func(time.Duration) bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.drainFn = fn
	c.mu.Unlock()
}

func (c *runControl) onExit(code int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if !c.exited {
		c.exitCode = code
		c.exited = true
	}
	fn := c.cancelFn
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (c *runControl) hasExited() (int, bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	exited := c.exited
	code := c.exitCode
	c.mu.Unlock()
	return code, exited
}

func (c *runControl) writeStdout(s string) {
	if c == nil || s == "" {
		return
	}
	c.outMu.Lock()
	if !c.outClosed && c.stdout != nil {
		_, _ = io.WriteString(c.stdout, s)
	}
	c.outMu.Unlock()
}

func (c *runControl) writeStderr(s string) {
	if c == nil || s == "" {
		return
	}
	c.outMu.Lock()
	if !c.outClosed && c.stderr != nil {
		_, _ = io.WriteString(c.stderr, s)
	}
	c.outMu.Unlock()
}

func (c *runControl) closeOutput() {
	if c == nil {
		return
	}
	c.outMu.Lock()
	c.outClosed = true
	c.outMu.Unlock()
}

const runOutputDrainTimeout = 250 * time.Millisecond

func (c *runControl) drainAndCloseOutput(timeout time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	fn := c.drainFn
	c.mu.Unlock()
	if fn != nil {
		fn(timeout)
	}
	c.closeOutput()
}

// stripShebang replaces a leading Unix shebang line (`#!...`) with a JS comment
// while keeping the line terminator intact so 1-based line numbers stay exact.
func stripShebang(code string) string {
	if !strings.HasPrefix(code, "#!") {
		return code
	}
	if idx := strings.IndexByte(code, '\n'); idx >= 0 {
		if idx > 0 && code[idx-1] == '\r' {
			return "//\r" + code[idx:]
		}
		return "//" + code[idx:]
	}
	return "//"
}

func (a *App) defaultRunScript(ctx context.Context, opts runScriptOptions) int {
	var (
		src []byte
		err error
	)
	if opts.ScriptPath == "-" {
		src, err = io.ReadAll(a.stdin())
	} else {
		src, err = os.ReadFile(opts.ScriptPath)
	}
	if err != nil {
		fmt.Fprintf(a.stderr(), "run: read %q: %v\n", opts.ScriptPath, err)
		return ExitSyntaxError
	}

	inputs, err := parseRunInputs(opts.InputsRaw)
	if err != nil {
		fmt.Fprintf(a.stderr(), "run: %v\n", err)
		return ExitSyntaxError
	}

	var start time.Time
	if debuglog.Enabled && opts.DebugRecorder != nil {
		start = time.Now()
	}

	code := stripShebang(string(src))

	emitFailure := func(res mode.Result, runErr error) int {
		opts.Control.drainAndCloseOutput(runOutputDrainTimeout)
		res.SessionClosed = true
		if res.Status == "" {
			if ctx.Err() != nil {
				res.Status = mode.StatusCanceled
			} else {
				res.Status = mode.StatusRuntimeError
			}
		}
		if res.Error == nil && runErr != nil {
			res.Error = &mode.Error{
				Status:        res.Status,
				Message:       runErr.Error(),
				SessionClosed: true,
			}
		}
		if debuglog.Enabled && opts.DebugRecorder != nil {
			ev := executionFromModeResult(code, inputs, time.Since(start), res, runErr, false)
			ev.SessionClosed = true
			opts.DebugRecorder.Record(ev)
		}
		if opts.JSON {
			enc := json.NewEncoder(a.stdout())
			if encErr := enc.Encode(res); encErr != nil {
				fmt.Fprintf(a.stderr(), "run: encode JSON result: %v\n", encErr)
				return ExitRuntimeError
			}
		} else {
			writeHumanTurnOutputWithOptions(a.stdout(), a.stderr(), "run", res, runErr, false, false)
		}
		return exitCodeForResult(res, runErr)
	}

	modeOpts := opts.ModeOptions
	if opts.Control != nil && modeOpts.OnExit == nil {
		modeOpts.OnExit = opts.Control.onExit
	}
	modeOpts.Modules = &runUserOverlayRegistry{
		base:    modeOpts.Modules,
		exports: buildRunUserExports(),
	}

	sess, err := mode.New(modeOpts)
	if err != nil {
		return emitFailure(mode.Result{}, fmt.Errorf("start session: %w", err))
	}
	defer sess.Close()

	bootstrapScripts := make([]string, 0, 1+len(opts.BootstrapScripts))
	bootstrapScripts = append(bootstrapScripts, runUserBootstrapJS)
	bootstrapScripts = append(bootstrapScripts, opts.BootstrapScripts...)
	if bootRes, err := bootstrapModeSession(ctx, sess, bootstrapScripts); err != nil {
		return emitFailure(bootRes, fmt.Errorf("bootstrap host globals: %w", err))
	}

	turnCtx, turnCancel := context.WithCancel(ctx)
	defer turnCancel()
	if opts.Control != nil {
		opts.Control.setCancel(turnCancel)
	}

	type submitOutcome struct {
		res mode.Result
		err error
	}
	done := make(chan submitOutcome, 1)
	go func() {
		r, e := sess.Submit(turnCtx, mode.Request{
			Code:    code,
			Inputs:  inputs,
			Timeout: opts.Timeout,
		})
		done <- submitOutcome{res: r, err: e}
	}()

	var (
		out             submitOutcome
		userInterrupted bool
		ctrlCCount      int
	)
waitLoop:
	for {
		select {
		case out = <-done:
			break waitLoop
		case <-opts.Interrupt:
			ctrlCCount++
			userInterrupted = true
			if ctrlCCount == 1 {
				turnCancel()
			} else {
				_ = sess.Close()
			}
		}
	}

	sess.Close()
	opts.Control.drainAndCloseOutput(runOutputDrainTimeout)
	res, runErr := out.res, out.err
	// Preserve redacted actionable missing-package suggestions on host-side CLI
	// failure output without leaking raw host errors into JS (#437 / #441).
	var missingPkg *npmpkg.MissingPackageError
	if res.Error != nil && errors.As(runErr, &missingPkg) && !strings.Contains(res.Error.Message, missingPkg.Error()) {
		errCopy := *res.Error
		if strings.TrimSpace(errCopy.Message) != "" {
			errCopy.Message = errCopy.Message + " (" + missingPkg.Error() + ")"
		} else {
			errCopy.Message = missingPkg.Error()
		}
		res.Error = &errCopy
	}
	// `doro run` executes in an ephemeral window that is always closed before returning.
	res.SessionClosed = true
	if debuglog.Enabled && opts.DebugRecorder != nil {
		ev := executionFromModeResult(code, inputs, time.Since(start), res, runErr, userInterrupted)
		ev.SessionClosed = true
		opts.DebugRecorder.Record(ev)
	}

	exitCode, exited := opts.Control.hasExited()
	if !exited && res.ExitRequested {
		exited = true
		exitCode = res.ExitCode
	}
	if exited {
		res.ExitRequested = true
		res.ExitCode = exitCode
		if opts.JSON {
			// Produce a self-consistent JSON receipt reflecting an explicit script exit.
			res.Status = mode.StatusCompleted
			res.StatePartial = false
			res.Error = nil
			res.SessionClosed = true
			enc := json.NewEncoder(a.stdout())
			if err := enc.Encode(res); err != nil {
				fmt.Fprintf(a.stderr(), "run: encode JSON result: %v\n", err)
				return ExitRuntimeError
			}
		} else {
			// Warnings arrive at turn end, even when logs were already streamed.
			res.HasResult = false
			res.Error = nil
			writeHumanTurnOutputWithOptions(a.stdout(), a.stderr(), "run", res, nil, false, opts.LiveConsole)
		}
		return exitCode
	}

	if opts.JSON {
		enc := json.NewEncoder(a.stdout())
		if err := enc.Encode(res); err != nil {
			fmt.Fprintf(a.stderr(), "run: encode JSON result: %v\n", err)
			return ExitRuntimeError
		}
	} else {
		writeHumanTurnOutputWithOptions(a.stdout(), a.stderr(), "run", res, runErr, false, opts.LiveConsole)
	}

	if userInterrupted && (runErr != nil || res.Status != mode.StatusCompleted) {
		return ExitInterrupted
	}
	return exitCodeForResult(res, runErr)
}

// parseRunInputs parses --inputs as either an inline JSON object or @<file>.
// It uses json.Decoder.UseNumber() so large integers are preserved accurately
// for the runtime's safe-integer boundary check.
func parseRunInputs(inputsRaw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(inputsRaw)
	if trimmed == "" {
		return nil, nil
	}

	raw := []byte(trimmed)
	if filePath, ok := strings.CutPrefix(trimmed, "@"); ok {
		filePath = strings.TrimSpace(filePath)
		if filePath == "" {
			return nil, errors.New("parse --inputs: empty file path after '@'")
		}
		var err error
		raw, err = os.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("read --inputs %q: %w", filePath, err)
		}
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("parse --inputs JSON: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("parse --inputs JSON: unexpected trailing data")
	}

	obj, ok := parsed.(map[string]any)
	if !ok {
		return nil, errors.New("parse --inputs JSON: root value must be a JSON object")
	}
	return obj, nil
}

func writeHumanTurnOutput(stdout, stderr io.Writer, prefix string, res mode.Result, runErr error, showNoResult bool) {
	writeHumanTurnOutputWithOptions(stdout, stderr, prefix, res, runErr, showNoResult, false)
}

func writeHumanTurnOutputWithOptions(stdout, stderr io.Writer, prefix string, res mode.Result, runErr error, showNoResult, skipLogs bool) {
	if !skipLogs {
		for _, entry := range res.BackgroundLogs {
			if entry.Level != "" && entry.Level != "log" {
				fmt.Fprintf(stderr, "[background:%s] %s\n", entry.Level, entry.Message)
			} else {
				fmt.Fprintf(stderr, "[background] %s\n", entry.Message)
			}
		}
		if res.BackgroundLogsTruncated {
			fmt.Fprintf(stderr, "[background_logs truncated: %d dropped]\n", res.BackgroundLogsDropped)
		}

		for _, entry := range res.Logs {
			if entry.Level != "" && entry.Level != "log" {
				fmt.Fprintf(stdout, "[%s] %s\n", entry.Level, entry.Message)
			} else {
				fmt.Fprintln(stdout, entry.Message)
			}
		}
		if res.LogsTruncated {
			fmt.Fprintf(stderr, "[logs truncated: %d dropped]\n", res.LogsDropped)
		}
	}

	if notice := agent.BackgroundWarningsFrom(res).BackgroundNotice(); notice != "" {
		fmt.Fprintf(stderr, "[notice] %s\n", notice)
	}
	if res.HasResult {
		writeResultValue(stdout, res)
		switch {
		case res.Preview && res.Truncated:
			fmt.Fprintln(stderr, "[preview, truncated]")
		case res.Preview:
			fmt.Fprintln(stderr, "[preview]")
		case res.Truncated:
			fmt.Fprintln(stderr, "[truncated]")
		}
	} else if showNoResult && res.Status == mode.StatusCompleted && runErr == nil {
		fmt.Fprintln(stderr, "[has_result: false]")
	}

	if notice := res.AppendSourceNotice(""); notice != "" {
		fmt.Fprintf(stderr, "[notice] %s\n", notice)
	}
	if res.Error != nil {
		writeStructuredError(stderr, prefix, res.Status, res.Error)
	} else if runErr != nil {
		fmt.Fprintf(stderr, "%s: %v\n", prefix, runErr)
	}
}

func writeStructuredError(w io.Writer, prefix string, status mode.Status, err *mode.Error) {
	if err == nil {
		return
	}
	st := err.Status
	if st == "" {
		st = status
	}
	if err.Line > 0 {
		fmt.Fprintf(w, "%s: %s: %s (%s:%d:%d)\n", prefix, st, err.Message, err.Filename, err.Line, err.Column)
	} else {
		fmt.Fprintf(w, "%s: %s: %s\n", prefix, st, err.Message)
	}
	for _, frame := range err.Stack {
		if frame.Line == 0 && frame.Filename == "" && strings.HasPrefix(frame.FuncName, "... (") {
			fmt.Fprintf(w, "    at %s\n", frame.FuncName)
		} else if frame.FuncName != "" {
			fmt.Fprintf(w, "    at %s (%s:%d:%d)\n", frame.FuncName, frame.Filename, frame.Line, frame.Column)
		} else {
			fmt.Fprintf(w, "    at %s:%d:%d\n", frame.Filename, frame.Line, frame.Column)
		}
	}
}

func writeResultValue(w io.Writer, res mode.Result) {
	if res.IsUndefined {
		fmt.Fprintln(w, "undefined")
		return
	}
	if res.IsNull {
		fmt.Fprintln(w, "null")
		return
	}
	if s, ok := res.Value.(string); ok && res.Preview {
		fmt.Fprintln(w, s)
		return
	}
	data, err := json.Marshal(res.Value)
	if err != nil {
		fmt.Fprintln(w, res.Value)
		return
	}
	fmt.Fprintln(w, string(data))
}

func exitCodeForResult(res mode.Result, runErr error) int {
	if runErr == nil && res.Status == mode.StatusCompleted {
		return ExitOK
	}
	switch res.Status {
	case mode.StatusSyntaxError:
		return ExitSyntaxError
	case mode.StatusTimeout, mode.StatusCanceled, mode.StatusInterrupted:
		return ExitTimeout
	default:
		return ExitRuntimeError
	}
}
