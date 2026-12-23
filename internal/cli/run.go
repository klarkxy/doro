package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/mode"
)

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
)

func (a *App) defaultRunScript(ctx context.Context, scriptPath, inputsRaw string, jsonOut bool, timeout time.Duration, modeOpts mode.Options, debugRec *debuglog.Recorder) int {
	var (
		src []byte
		err error
	)
	if scriptPath == "-" {
		src, err = io.ReadAll(a.stdin())
	} else {
		src, err = os.ReadFile(scriptPath)
	}
	if err != nil {
		fmt.Fprintf(a.stderr(), "run: read %q: %v\n", scriptPath, err)
		return ExitSyntaxError
	}

	inputs, err := parseRunInputs(inputsRaw)
	if err != nil {
		fmt.Fprintf(a.stderr(), "run: %v\n", err)
		return ExitSyntaxError
	}

	var start time.Time
	if debuglog.Enabled && debugRec != nil {
		start = time.Now()
	}

	code := string(src)
	res, runErr := mode.Run(ctx, modeOpts, mode.Request{
		Code:    code,
		Inputs:  inputs,
		Timeout: timeout,
	})
	// mode.Run executes in an ephemeral window that is always closed before returning.
	res.SessionClosed = true
	if debuglog.Enabled && debugRec != nil {
		ev := executionFromModeResult(code, inputs, time.Since(start), res, runErr, false)
		ev.SessionClosed = true
		debugRec.Record(ev)
	}

	if jsonOut {
		enc := json.NewEncoder(a.stdout())
		if err := enc.Encode(res); err != nil {
			fmt.Fprintf(a.stderr(), "run: encode JSON result: %v\n", err)
			return ExitRuntimeError
		}
	} else {
		writeHumanTurnOutput(a.stdout(), a.stderr(), "run", res, runErr, false)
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
		if frame.FuncName != "" {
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
