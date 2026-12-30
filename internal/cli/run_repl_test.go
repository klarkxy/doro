package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRun_FourExitCodesAndJSONReceipts(t *testing.T) {
	tmpDir := t.TempDir()

	writeFile := func(name, content string) string {
		t.Helper()
		p := filepath.Join(tmpDir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}

	okScript := writeFile("ok.js", `
		console.log("hello", inputs.name);
		const failures = inputs.rows.filter(r => !r.ok);
		({ count: failures.length, names: failures.map(r => r.name) })
	`)
	runtimeErrScript := writeFile("runtime_err.js", "const a = 1\nmissingVar.boom")
	syntaxErrScript := writeFile("syntax_err.js", "const x = 1\nconst y = ;")
	timeoutScript := writeFile("timeout.js", "while (true) {}")
	inputsFile := writeFile("inputs.json", `{"name":"doro","rows":[{"name":"parser","ok":false},{"name":"queue","ok":true}]}`)

	// 1. ExitOK (0) with --inputs @file and --json full #35 receipt.
	app, stdout, stderr := newTestApp("", emptyEnv)
	code := app.Run([]string{"run", "--inputs", "@" + inputsFile, "--json", okScript})
	if code != ExitOK {
		t.Fatalf("ok script exit = %d, want %d (stderr=%q)", code, ExitOK, stderr.String())
	}
	var receipt mode.Result
	if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil {
		t.Fatalf("unmarshal ok receipt: %v (raw=%q)", err, stdout.String())
	}
	if receipt.SessionID == "" || receipt.Status != mode.StatusCompleted || !receipt.HasResult || receipt.Preview || receipt.Truncated {
		t.Fatalf("unexpected ok receipt: %+v", receipt)
	}
	if len(receipt.Logs) != 1 || receipt.Logs[0].Message != "hello doro" {
		t.Fatalf("unexpected ok logs: %+v", receipt.Logs)
	}
	wantVal := map[string]any{"count": float64(1), "names": []any{"parser"}}
	if !reflect.DeepEqual(receipt.Value, wantVal) {
		t.Fatalf("receipt value = %#v, want %#v", receipt.Value, wantVal)
	}

	// 1b. ExitOK (0) with inline --inputs JSON and reading script from stdin ("-").
	app, stdout, stderr = newTestApp("inputs.x * 2", emptyEnv)
	if code := app.Run([]string{"run", "--inputs", `{"x":21}`, "-"}); code != ExitOK {
		t.Fatalf("stdin run exit = %d, want %d (stderr=%q)", code, ExitOK, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "42" {
		t.Fatalf("stdin run stdout = %q, want 42", stdout.String())
	}

	// 2. ExitRuntimeError (1) on JS runtime error (with --json receipt).
	app, stdout, stderr = newTestApp("", emptyEnv)
	code = app.Run([]string{"run", "--json", runtimeErrScript})
	if code != ExitRuntimeError {
		t.Fatalf("runtime error exit = %d, want %d (stderr=%q)", code, ExitRuntimeError, stderr.String())
	}
	var runReceipt mode.Result
	if err := json.Unmarshal(stdout.Bytes(), &runReceipt); err != nil {
		t.Fatalf("unmarshal runtime error receipt: %v", err)
	}
	if runReceipt.Status != mode.StatusRuntimeError || runReceipt.Error == nil || runReceipt.Error.Line != 2 {
		t.Fatalf("unexpected runtime error receipt: %+v", runReceipt)
	}

	// 2b. ExitRuntimeError (1) on unsafe integer rejected by runtime input validation (UseNumber preserves precision).
	app, stdout, stderr = newTestApp("inputs.big", emptyEnv)
	code = app.Run([]string{"run", "--inputs", `{"big":9007199254740993}`, "--json", "-"})
	if code != ExitRuntimeError {
		t.Fatalf("unsafe integer exit = %d, want %d (out=%q err=%q)", code, ExitRuntimeError, stdout.String(), stderr.String())
	}
	var invalidReceipt mode.Result
	if err := json.Unmarshal(stdout.Bytes(), &invalidReceipt); err != nil {
		t.Fatalf("unmarshal invalid_input receipt: %v", err)
	}
	if invalidReceipt.Status != mode.StatusInvalidInput {
		t.Fatalf("unsafe integer status = %q, want %q", invalidReceipt.Status, mode.StatusInvalidInput)
	}

	// 3. ExitSyntaxError (2) on JS syntax error (with --json receipt).
	app, stdout, stderr = newTestApp("", emptyEnv)
	code = app.Run([]string{"run", "--json", syntaxErrScript})
	if code != ExitSyntaxError {
		t.Fatalf("syntax error exit = %d, want %d (stderr=%q)", code, ExitSyntaxError, stderr.String())
	}
	var synReceipt mode.Result
	if err := json.Unmarshal(stdout.Bytes(), &synReceipt); err != nil {
		t.Fatalf("unmarshal syntax error receipt: %v", err)
	}
	if synReceipt.Status != mode.StatusSyntaxError || synReceipt.Error == nil || synReceipt.Error.Line != 2 {
		t.Fatalf("unexpected syntax error receipt: %+v", synReceipt)
	}

	// 3b. ExitSyntaxError (2) on missing file, malformed --inputs JSON, and non-object --inputs JSON.
	for _, args := range [][]string{
		{"run", filepath.Join(tmpDir, "missing.js")},
		{"run", "--inputs", "{not-json", okScript},
		{"run", "--inputs", "[1,2,3]", okScript},
		{"run", "--inputs", "null", okScript},
		{"run", "--inputs", "@" + filepath.Join(tmpDir, "missing.json"), okScript},
	} {
		app, _, stderr = newTestApp("", emptyEnv)
		if code := app.Run(args); code != ExitSyntaxError {
			t.Fatalf("args %v exit = %d, want %d (stderr=%q)", args, code, ExitSyntaxError, stderr.String())
		}
	}

	// 4. ExitTimeout (124) on infinite loop with --timeout and --json receipt.
	app, stdout, stderr = newTestApp("", emptyEnv)
	code = app.Run([]string{"run", "--timeout", "50ms", "--json", timeoutScript})
	if code != ExitTimeout {
		t.Fatalf("timeout exit = %d, want %d (stderr=%q)", code, ExitTimeout, stderr.String())
	}
	var toReceipt mode.Result
	if err := json.Unmarshal(stdout.Bytes(), &toReceipt); err != nil {
		t.Fatalf("unmarshal timeout receipt: %v", err)
	}
	if toReceipt.Status != mode.StatusTimeout || !toReceipt.SessionClosed {
		t.Fatalf("unexpected timeout receipt: %+v", toReceipt)
	}

	// Verify all 4 exit codes are distinct.
	codes := map[int]bool{ExitOK: true, ExitRuntimeError: true, ExitSyntaxError: true, ExitTimeout: true}
	if len(codes) != 4 {
		t.Fatalf("expected 4 distinct exit codes, got %v", codes)
	}
}

func TestRun_HumanOutputConversionsPreviewAndTruncation(t *testing.T) {
	// Preview object (Set) prints preview string to stdout and [preview] marker to stderr.
	app, stdout, stderr := newTestApp("console.log('hi'); new Set([1, 2])", emptyEnv)
	if code := app.Run([]string{"run", "-"}); code != ExitOK {
		t.Fatalf("run preview exit = %d, stderr = %q", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 || lines[0] != "hi" || !strings.Contains(lines[1], "Set") {
		t.Fatalf("unexpected preview stdout: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "[preview]") {
		t.Fatalf("expected [preview] marker on stderr, got: %q", stderr.String())
	}

	// Oversized string triggers truncation marker.
	app, stdout, stderr = newTestApp(`"x".repeat(300)`, emptyEnv)
	if code := app.Run([]string{"run", "--max-result-bytes", "64", "-"}); code != ExitOK {
		t.Fatalf("run truncated exit = %d, stderr = %q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "truncated") {
		t.Fatalf("expected truncated marker on stderr, got: %q", stderr.String())
	}

	// Declaration-only script prints nothing to stdout.
	app, stdout, stderr = newTestApp(`const onlyDecl = 123`, emptyEnv)
	if code := app.Run([]string{"run", "-"}); code != ExitOK {
		t.Fatalf("run decl-only exit = %d, stderr = %q", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("decl-only run should not print a fake result, got stdout=%q", stdout.String())
	}
}

func TestREPL_Issue3EvalSemanticsBackgroundLogsPreviewAndMultiline(t *testing.T) {
	// Reproduce #3 eval semantics in repl:
	// 1. Cross-turn persistence & redeclaration (const override)
	// 2. const read-only TypeError across turns
	// 3. Trailing assignment no-result (has_result: false) vs explicit return
	// 4. Top-level await + multiline function/object/template/backslash continuation
	// 5. background_logs delivery on a subsequent turn
	// 6. preview: true display
	// 7. .reset clears window variables
	script := strings.Join([]string{
		`const x = 10`,
		`x`,
		`const x = 20`,
		`x`,
		`x = 30`,
		`let mut = 1`,
		`mut = 99`,
		`return (mut = 100)`,
		`function add(a, b) {`,
		`  return a + b;`,
		`}`,
		`add(19, 23)`,
		"const msg = `hello",
		"world ${add(1, 2)}`",
		`msg`,
		`const sum = 1 + \`,
		`  2 + 3`,
		`sum`,
		`const awaited = await new Promise(r => setTimeout(() => r(41), 10)); awaited + 1`,
		`new Set([1, 2])`,
		`setTimeout(() => { console.log("bg-fired") }, 15); "armed"`,
		`await new Promise(r => setTimeout(r, 60)); "draining"`,
		`"after-bg"`,
		`session.reset()`,
		`typeof x`,
		`exit()`,
	}, "\n") + "\n"

	app, stdout, stderr := newTestApp(script, emptyEnv)
	if code := app.Run([]string{"repl"}); code != ExitOK {
		t.Fatalf("repl exit = %d, stderr = %q", code, stderr.String())
	}

	outStr := stdout.String()
	errStr := stderr.String()

	// Cross-turn persistence & redeclaration: 10 then 20; verbatim multiline string & JS literals.
	outLines := strings.Split(strings.TrimSpace(outStr), "\n")
	wantSubseq := []string{
		"10",
		"20",
		"100",
		"42",
		"hello",
		"world 3",
		"6",
		"42",
		"'armed'",
		"'draining'",
		"'after-bg'",
		"'undefined'",
	}
	idx := 0
	for _, want := range wantSubseq {
		found := false
		for idx < len(outLines) {
			if strings.TrimSpace(outLines[idx]) == want {
				found = true
				idx++
				break
			}
			idx++
		}
		if !found {
			t.Fatalf("missing expected stdout line %q in order;\nstdout:\n%s\nstderr:\n%s", want, outStr, errStr)
		}
	}

	// const read-only TypeError reported on stderr.
	if !strings.Contains(errStr, "constant") {
		t.Fatalf("expected const read-only TypeError on stderr, got:\n%s", errStr)
	}
	// Preview marker displayed for Set.
	if !strings.Contains(outStr, "[preview]") || !strings.Contains(outStr, "Set") {
		t.Fatalf("expected Set preview display, stdout=%q stderr=%q", outStr, errStr)
	}
	// Background log from prior timer delivered on stderr.
	if !strings.Contains(errStr, "bg-fired") {
		t.Fatalf("expected bg-fired background log on stderr, got:\n%s", errStr)
	}
}

func TestREPL_CtrlCSoftInterruptPreservesWindowAndSecondCtrlCDestroys(t *testing.T) {
	entered := make(chan struct{})
	stuckEntered := make(chan struct{})
	stuckRelease := make(chan struct{})
	interruptCh := make(chan struct{}, 4)

	pr, pw := io.Pipe()
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	app := NewApp("v0.1.0-test", pr, stdout, stderr)
	app.Getenv = emptyEnv
	app.REPLInterrupt = interruptCh

	// Register an extra native module exposing synchronous probes so the test triggers
	// Ctrl+C deterministically during an infinite loop and during a stuck host call.
	app.ExtraNativeModules = []mode.NativeModule{{
		Name: "probe",
		Exports: map[string]any{
			"entered": mode.NewSyncFunc("probe.entered", func(context.Context, []any) (any, error) {
				select {
				case <-entered:
				default:
					close(entered)
				}
				return nil, nil
			}),
			"stuck": mode.NewSyncFunc("probe.stuck", func(context.Context, []any) (any, error) {
				select {
				case <-stuckEntered:
				default:
					close(stuckEntered)
				}
				<-stuckRelease
				return "never", nil
			}),
		},
	}}

	exitCh := make(chan int, 1)
	go func() {
		exitCh <- app.Run([]string{"repl"})
	}()

	writeLine := func(line string) {
		t.Helper()
		if _, err := io.WriteString(pw, line+"\n"); err != nil {
			t.Fatalf("write repl line %q: %v", line, err)
		}
	}

	// Turn 1: define a persistent variable in window #1.
	writeLine(`const secret = "window-1-only"`)
	writeLine(`secret`)

	// Turn 2: start an infinite loop after signaling probe.entered().
	writeLine(`require("probe").entered(); while (true) {}`)

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("REPL never entered infinite loop")
	}

	// 1st Ctrl+C during while(true){} -> soft interrupt! Window & `secret` MUST survive!
	interruptCh <- struct{}{}

	// Turn 3: verify `secret` survived the soft interrupt!
	writeLine(`secret`)

	// Turn 4: enter a stuck sync host call and press Ctrl+C TWICE -> escalates to destroying window!
	writeLine(`require("probe").stuck()`)
	select {
	case <-stuckEntered:
	case <-time.After(3 * time.Second):
		t.Fatalf("REPL never entered stuck host call")
	}
	interruptCh <- struct{}{}
	time.Sleep(15 * time.Millisecond)
	interruptCh <- struct{}{}

	// Turn 5: verify prior variable is undefined in the fresh window, and fresh window works.
	writeLine(`typeof secret`)
	writeLine(`const fresh = 7 * 6; fresh`)
	writeLine(`exit()`)
	_ = pw.Close()

	select {
	case code := <-exitCh:
		if code != ExitOK {
			t.Fatalf("repl exit = %d, want 0 (stderr=%q)", code, stderr.String())
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("REPL hung after Ctrl+C / exit(); stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	close(stuckRelease)

	errStr := stderr.String()
	if !strings.Contains(errStr, "window and variables preserved") {
		t.Fatalf("expected soft-interrupt preserved notice on stderr, got:\n%s", errStr)
	}
	if !strings.Contains(errStr, "window destroyed") || !strings.Contains(errStr, "lost") {
		t.Fatalf("expected second Ctrl+C window-destroyed & lost-variables notice on stderr, got:\n%s", errStr)
	}

	outLines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	want := []string{`'window-1-only'`, `'window-1-only'`, `'undefined'`, "42"}
	if !reflect.DeepEqual(outLines, want) {
		t.Fatalf("stdout lines = %v, want %v\nstderr:\n%s", outLines, want, errStr)
	}
}

func TestREPL_CtrlCDuringMultilineClearsBufferWithoutDestroyingSession(t *testing.T) {
	interruptCh := make(chan struct{}, 2)
	pr, pw := io.Pipe()
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	app := NewApp("v0.1.0-test", pr, stdout, stderr)
	app.Getenv = emptyEnv
	app.REPLInterrupt = interruptCh
	app.REPLPrompt = true

	exitCh := make(chan int, 1)
	go func() {
		exitCh <- app.Run([]string{"repl"})
	}()

	writeLine := func(line string) {
		t.Helper()
		if _, err := io.WriteString(pw, line+"\n"); err != nil {
			t.Fatalf("write %q: %v", line, err)
		}
	}

	waitStderr := func(substr string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(stderr.String(), substr) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q in stderr; got %q", substr, stderr.String())
	}

	writeLine(`const survivor = "still-here"`)
	waitStderr(`const survivor = "still-here"`)

	// Start a multiline block, wait for continuation prompt "· ", then hit Ctrl+C.
	writeLine(`function unfinished() {`)
	waitStderr("· ")
	interruptCh <- struct{}{}
	waitStderr("input cleared")

	// Session variable must still be intact!
	writeLine(`survivor`)
	writeLine(`exit()`)
	_ = pw.Close()

	select {
	case code := <-exitCh:
		if code != ExitOK {
			t.Fatalf("repl exit = %d, stderr = %q", code, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("REPL hung")
	}

	if strings.TrimSpace(stdout.String()) != `'still-here'` {
		t.Fatalf("session variable lost after multiline Ctrl+C: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestREPL_JSONModeReceipts(t *testing.T) {
	script := "const a = 1\na + 41\nnew Set([1])\n.exit\n"
	app, stdout, stderr := newTestApp(script, emptyEnv)
	if code := app.Run([]string{"repl", "--json"}); code != ExitOK {
		t.Fatalf("repl --json exit = %d, stderr = %q", code, stderr.String())
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON receipts, got %d:\n%s", len(lines), stdout.String())
	}

	var r1, r2, r3 mode.Result
	for i, dst := range []*mode.Result{&r1, &r2, &r3} {
		if err := json.Unmarshal([]byte(lines[i]), dst); err != nil {
			t.Fatalf("line %d invalid JSON %q: %v", i, lines[i], err)
		}
	}
	if r1.Status != mode.StatusCompleted || r1.HasResult {
		t.Fatalf("turn 1 receipt mismatch: %+v", r1)
	}
	if r2.Status != mode.StatusCompleted || !r2.HasResult || r2.Value != float64(42) || r2.SessionID != r1.SessionID {
		t.Fatalf("turn 2 receipt mismatch: %+v", r2)
	}
	if r3.Status != mode.StatusCompleted || !r3.HasResult || !r3.Preview {
		t.Fatalf("turn 3 preview receipt mismatch: %+v", r3)
	}
}

func TestREPL_JSONModeMultilineAndDotCommands(t *testing.T) {
	cases := []struct {
		name         string
		input        string
		wantStatuses []mode.Status
		wantLastVal  any
	}{
		{
			name:         "unclosed_single_quote_does_not_swallow_next_turn_or_exit",
			input:        "const s = 'abc\n1 + 1\n.exit\n2 + 2\n",
			wantStatuses: []mode.Status{mode.StatusSyntaxError, mode.StatusCompleted},
			wantLastVal:  float64(2),
		},
		{
			name:         "trailing_operator_submits_each_line_and_honors_exit",
			input:        "1 +\n2\n.exit\n",
			wantStatuses: []mode.Status{mode.StatusSyntaxError, mode.StatusCompleted},
			wantLastVal:  float64(2),
		},
		{
			name:         "if_header_without_brace_submits_each_line",
			input:        "if (x)\n1 + 1\n.exit\n",
			wantStatuses: []mode.Status{mode.StatusSyntaxError, mode.StatusCompleted},
			wantLastVal:  float64(2),
		},
		{
			name:         "residual_cr_before_space_is_not_line_continuation",
			input:        "1\\\r \n + 2\n.exit\n",
			wantStatuses: []mode.Status{mode.StatusSyntaxError, mode.StatusCompleted},
			wantLastVal:  float64(2),
		},
		{
			name:         "unclosed_brace_buffers_multiline_then_submits",
			input:        "function add(a, b) {\n  return a + b;\n}\nadd(20, 22)\n.exit\n",
			wantStatuses: []mode.Status{mode.StatusCompleted, mode.StatusCompleted},
			wantLastVal:  float64(42),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, stdout, stderr := newTestApp(tc.input, emptyEnv)
			if code := app.Run([]string{"repl", "--json"}); code != ExitOK {
				t.Fatalf("repl --json exit = %d, stderr = %q", code, stderr.String())
			}
			lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
			if len(lines) != len(tc.wantStatuses) {
				t.Fatalf("expected %d receipts, got %d:\n%s", len(tc.wantStatuses), len(lines), stdout.String())
			}
			var last mode.Result
			for i, wantStatus := range tc.wantStatuses {
				var r mode.Result
				if err := json.Unmarshal([]byte(lines[i]), &r); err != nil {
					t.Fatalf("line %d invalid JSON %q: %v", i, lines[i], err)
				}
				if r.Status != wantStatus {
					t.Fatalf("receipt %d status = %q, want %q (line=%s)", i, r.Status, wantStatus, lines[i])
				}
				last = r
			}
			if tc.wantLastVal != nil && last.Value != tc.wantLastVal {
				t.Fatalf("last receipt value = %#v, want %#v", last.Value, tc.wantLastVal)
			}
		})
	}
}

func TestRun_CodingDefaultsArgvShebangExitStdinStreamingAndCtrlC(t *testing.T) {
	wsDir := t.TempDir()

	writeScript := func(name, body string) string {
		t.Helper()
		p := filepath.Join(wsDir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}

	// 1. Default `doro run` (no --preset flag) provides coding globals (fs, exec, cd, pwd, glob, $, process)
	//    and forwards script arguments into process.argv = ["doro", scriptPath, ...args].
	if err := os.WriteFile(filepath.Join(wsDir, "sample.txt"), []byte("hello-default"), 0o600); err != nil {
		t.Fatalf("write sample.txt: %v", err)
	}
	argvScript := writeScript("argv.js", `#!/usr/bin/env -S doro run
const data = await require("node:fs/promises").readFile("sample.txt", "utf8");
const files = require("node:fs").globSync("*.txt");
({
  argv: process.argv,
  data,
  files,
  hasDollar: typeof $ === "function",
  hasCD: typeof cd === "function",
  hasPWD: typeof pwd === "function"
});
`)
	app, stdout, stderr := newTestApp("", emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", argvScript, "alpha", "beta gamma"}); code != ExitOK {
		t.Fatalf("default run exit = %d, stderr = %q", code, stderr.String())
	}
	var argvOut map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &argvOut); err != nil {
		t.Fatalf("unmarshal argv stdout %q: %v", stdout.String(), err)
	}
	wantArgv := []any{"doro", argvScript, "alpha", "beta gamma"}
	if !reflect.DeepEqual(argvOut["argv"], wantArgv) {
		t.Fatalf("process.argv = %#v, want %#v", argvOut["argv"], wantArgv)
	}
	if argvOut["data"] != "hello-default" || argvOut["hasDollar"] != true || argvOut["hasCD"] != true || argvOut["hasPWD"] != true {
		t.Fatalf("default coding globals mismatch: %#v", argvOut)
	}

	// 2. Shebang replacement preserves 1-based line numbers on errors.
	shebangErrScript := writeScript("shebang_err.js", "#!/usr/bin/env -S doro run\nconst ok = 1;\nmissingShebangSymbol.boom\n")
	app, stdout, stderr = newTestApp("", emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", "--json", shebangErrScript}); code != ExitRuntimeError {
		t.Fatalf("shebang error exit = %d, want %d (stderr=%q)", code, ExitRuntimeError, stderr.String())
	}
	var shebangReceipt mode.Result
	if err := json.Unmarshal(stdout.Bytes(), &shebangReceipt); err != nil {
		t.Fatalf("unmarshal shebang error receipt: %v", err)
	}
	if shebangReceipt.Error == nil || shebangReceipt.Error.Line != 3 {
		t.Fatalf("expected error on line 3 after shebang, got: %+v", shebangReceipt.Error)
	}

	// 3. process.exit(code) returns exact exit code cleanly (even inside try/catch) with no synthetic error on stderr.
	exitScript := writeScript("exit42.js", `
console.log("before-exit");
try {
  process.exit(42);
} catch (e) {
  console.log("MUST_NOT_RUN");
}
console.log("ALSO_MUST_NOT_RUN");
`)
	app, stdout, stderr = newTestApp("", emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", exitScript}); code != 42 {
		t.Fatalf("process.exit(42) returned %d, want 42 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "before-exit" {
		t.Fatalf("process.exit(42) stdout = %q, want %q", stdout.String(), "before-exit")
	}
	if stderr.Len() != 0 {
		t.Fatalf("process.exit(42) should not print synthetic error to stderr, got: %q", stderr.String())
	}

	// 3b. process.exit(0) returns ExitOK (0) cleanly.
	exitZeroScript := writeScript("exit0.js", `process.exit(0); console.log("never");`)
	app, stdout, stderr = newTestApp("", emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", exitZeroScript}); code != ExitOK {
		t.Fatalf("process.exit(0) returned %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("process.exit(0) unexpected output: out=%q err=%q", stdout.String(), stderr.String())
	}

	// 4. process.stdin.text() reads piped stdin when running a script file.
	stdinScript := writeScript("stdin.js", `(await process.stdin.text()).trim().toUpperCase()`)
	app, stdout, stderr = newTestApp("hello stdin\n", emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", stdinScript}); code != ExitOK {
		t.Fatalf("stdin script exit = %d, stderr = %q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != `"HELLO STDIN"` {
		t.Fatalf("stdin script stdout = %q, want \"HELLO STDIN\"", stdout.String())
	}

	// 5. Real-time streaming: console.log emits to stdout BEFORE the script finishes.
	streamScript := writeScript("stream.js", `
console.log("FIRST_CHUNK");
await new Promise(r => setTimeout(r, 250));
console.log("SECOND_CHUNK");
`)
	firstSeen := make(chan struct{})
	var firstOnce sync.Once
	liveOut := &callbackWriter{
		onWrite: func(s string) {
			if strings.Contains(s, "FIRST_CHUNK") {
				firstOnce.Do(func() { close(firstSeen) })
			}
		},
	}
	var liveErr syncBuffer
	streamApp := NewApp("v0.1.0-test", strings.NewReader(""), liveOut, &liveErr)
	streamApp.Getenv = emptyEnv
	streamApp.WorkDir = wsDir

	doneRun := make(chan int, 1)
	go func() {
		doneRun <- streamApp.Run([]string{"run", streamScript})
	}()

	select {
	case <-firstSeen:
		// Verify script has NOT completed yet when FIRST_CHUNK was already written!
		select {
		case code := <-doneRun:
			t.Fatalf("script finished too early (exit %d) before streaming could be distinguished", code)
		default:
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for streamed FIRST_CHUNK")
	}

	select {
	case code := <-doneRun:
		if code != ExitOK {
			t.Fatalf("stream script exit = %d, stderr = %q", code, liveErr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("stream script hung")
	}
	if !strings.Contains(liveOut.String(), "SECOND_CHUNK") {
		t.Fatalf("missing SECOND_CHUNK in stdout: %q", liveOut.String())
	}

	// 6. Ctrl+C interrupts `doro run` cleanly and returns ExitInterrupted (130).
	loopScript := writeScript("loop.js", `console.log("READY"); while (true) {}`)
	readyCh := make(chan struct{})
	var readyOnce sync.Once
	intOut := &callbackWriter{
		onWrite: func(s string) {
			if strings.Contains(s, "READY") {
				readyOnce.Do(func() { close(readyCh) })
			}
		},
	}
	var intErr syncBuffer
	intCh := make(chan struct{}, 2)
	intApp := NewApp("v0.1.0-test", strings.NewReader(""), intOut, &intErr)
	intApp.Getenv = emptyEnv
	intApp.WorkDir = wsDir
	intApp.RunInterrupt = intCh

	intDone := make(chan int, 1)
	go func() {
		intDone <- intApp.Run([]string{"run", loopScript})
	}()

	select {
	case <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("loop script never printed READY")
	}
	intCh <- struct{}{}

	select {
	case code := <-intDone:
		if code != ExitInterrupted {
			t.Fatalf("Ctrl+C exit = %d, want %d (stderr=%q)", code, ExitInterrupted, intErr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("doro run did not exit after Ctrl+C")
	}
}

func TestRun_BuiltinExitCodeNormalAndJSON(t *testing.T) {
	wsDir := t.TempDir()
	writeScript := func(name, body string) string {
		t.Helper()
		p := filepath.Join(wsDir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}

	builtinExit42 := writeScript("builtin_exit42.js", `
console.log("before-builtin-exit");
try {
  exit(42);
} catch (e) {
  console.log("MUST_NOT_RUN");
}
console.log("ALSO_MUST_NOT_RUN");
`)

	// 1. Default `doro run` honors built-in `exit(42)` with exact exit code and no synthetic stderr error.
	app, stdout, stderr := newTestApp("", emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", builtinExit42}); code != 42 {
		t.Fatalf("exit(42) returned %d, want 42 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "before-builtin-exit" {
		t.Fatalf("exit(42) stdout = %q, want %q", stdout.String(), "before-builtin-exit")
	}
	if stderr.Len() != 0 {
		t.Fatalf("exit(42) unexpected stderr = %q", stderr.String())
	}

	// 2. `doro run --json` honors built-in `exit(42)` and emits a self-consistent JSON receipt.
	app, stdout, stderr = newTestApp("", emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", "--json", builtinExit42}); code != 42 {
		t.Fatalf("exit(42) --json returned %d, want 42 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	var receipt mode.Result
	if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil {
		t.Fatalf("unmarshal exit(42) JSON receipt: %v (raw=%q)", err, stdout.String())
	}
	if receipt.Status != mode.StatusCompleted || !receipt.ExitRequested || receipt.ExitCode != 42 || !receipt.SessionClosed || receipt.Error != nil {
		t.Fatalf("unexpected exit(42) JSON receipt: %+v", receipt)
	}
	if len(receipt.Logs) != 1 || receipt.Logs[0].Message != "before-builtin-exit" {
		t.Fatalf("unexpected exit(42) JSON logs: %+v", receipt.Logs)
	}

	// 3. Built-in `exit(19)` works even without coding preset (`--trust-mode=false`, LiveConsole=false)
	//    and flushes buffered console logs.
	app, stdout, stderr = newTestApp(`console.log("zero-mod-log"); exit(19); console.log("never");`, emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", "--trust-mode=false", "-"}); code != 19 {
		t.Fatalf("zero-module exit(19) returned %d, want 19 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "zero-mod-log" {
		t.Fatalf("zero-module exit(19) stdout = %q, want %q", stdout.String(), "zero-mod-log")
	}
	if stderr.Len() != 0 {
		t.Fatalf("zero-module exit(19) unexpected stderr = %q", stderr.String())
	}

	// 4. Built-in `exit(0)` returns ExitOK cleanly without spurious output.
	app, stdout, stderr = newTestApp(`exit(0); console.log("never");`, emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", "-"}); code != ExitOK {
		t.Fatalf("exit(0) returned %d, want 0 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("exit(0) unexpected output: out=%q err=%q", stdout.String(), stderr.String())
	}

	// 5. `process.exit(17)` in `--json` mode also returns 17 with ExitRequested=true, ExitCode=17.
	app, stdout, stderr = newTestApp(`process.exit(17);`, emptyEnv)
	app.WorkDir = wsDir
	if code := app.Run([]string{"run", "--json", "-"}); code != 17 {
		t.Fatalf("process.exit(17) --json returned %d, want 17 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	var procReceipt mode.Result
	if err := json.Unmarshal(stdout.Bytes(), &procReceipt); err != nil {
		t.Fatalf("unmarshal process.exit(17) JSON receipt: %v (raw=%q)", err, stdout.String())
	}
	if procReceipt.Status != mode.StatusCompleted || !procReceipt.ExitRequested || procReceipt.ExitCode != 17 || !procReceipt.SessionClosed || procReceipt.Error != nil {
		t.Fatalf("unexpected process.exit(17) JSON receipt: %+v", procReceipt)
	}
}

func TestRunUnattendedUserGlobal(t *testing.T) {
	wsDir := t.TempDir()
	emptyEnv := func(string) string { return "" }

	script := `
const hasUser = typeof user === "object" && user !== null && typeof user.ask === "function";
const frozen = Object.isFrozen(user);
const keys = Object.keys(user).sort();
const status = user.status();
let askErr = "";
try {
  await user.ask("Proceed?");
} catch (e) {
  askErr = e && e.message ? e.message : String(e);
}
let secretErr = "";
try {
  await user.ask("Token?", { secret: true });
} catch (e) {
  secretErr = e && e.message ? e.message : String(e);
}
const mods = require.available();
({ hasUser, frozen, keys, name: user.name, status, askErr, secretErr, mods })
`
	for _, tc := range []struct {
		name     string
		args     []string
		wantMods []any
	}{
		{name: "default_coding", args: []string{"run", "--json", "-"}},
		{name: "zero_module_no_trust", args: []string{"run", "--trust-mode=false", "--json", "-"}, wantMods: []any{"process"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, stdout, stderr := newTestApp(script, emptyEnv)
			app.WorkDir = wsDir
			if code := app.Run(tc.args); code != ExitOK {
				t.Fatalf("doro %v returned %d, want 0 (stdout=%q stderr=%q)", tc.args, code, stdout.String(), stderr.String())
			}
			var receipt mode.Result
			if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil {
				t.Fatalf("unmarshal receipt: %v (raw=%q)", err, stdout.String())
			}
			if receipt.TurnSeq != 1 {
				t.Fatalf("TurnSeq = %d, want 1 (silent bootstrap)", receipt.TurnSeq)
			}
			m, ok := receipt.Value.(map[string]any)
			if !ok {
				t.Fatalf("expected object result, got %#v", receipt.Value)
			}
			if m["hasUser"] != true || m["frozen"] != true || m["name"] != "user" {
				t.Fatalf("unexpected user object properties: %+v", m)
			}
			statusMap, _ := m["status"].(map[string]any)
			if statusMap["name"] != "user" || statusMap["kind"] != "human" || statusMap["available"] != false {
				t.Fatalf("unexpected user.status(): %+v", statusMap)
			}
			askErr, _ := m["askErr"].(string)
			if !strings.Contains(strings.ToLower(askErr), "unattended") {
				t.Fatalf("user.ask() error = %q, want unattended error", askErr)
			}
			secretErr, _ := m["secretErr"].(string)
			if !strings.Contains(strings.ToLower(secretErr), "secret") {
				t.Fatalf("user.ask({secret:true}) error = %q, want secret unsupported error", secretErr)
			}
			mods, _ := m["mods"].([]any)
			for _, item := range mods {
				if item == internalRunUserModuleName {
					t.Fatalf("internal module %q leaked into require.available(): %v", internalRunUserModuleName, mods)
				}
			}
			if tc.name == "zero_module_no_trust" {
				if !slices.Contains(mods, any("process")) {
					t.Fatalf("zero-module run mode require.available() missing process: %v", mods)
				}
				for _, item := range mods {
					if item == "fs" || item == "exec" || item == "workspace" || item == "$" || item == "doro" {
						t.Fatalf("zero-module run mode leaked host capability %q: %v", item, mods)
					}
				}
			}
		})
	}
}

func TestRun_ZeroCapLiveStreamingConsoleProcessExitAndJSONPurity(t *testing.T) {
	wsDir := t.TempDir()
	writeScript := func(name, body string) string {
		t.Helper()
		p := filepath.Join(wsDir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}
	const secret = "sk-run-live-secret-987654321"
	envWithSecret := func(k string) string {
		if k == "DORO_API_KEY" {
			return secret
		}
		return ""
	}

	// 1. Zero-cap `doro run --trust-mode=false`: streams console.log & console.error live
	//    BEFORE script exits, provides argv/stdin/exit, omits fs/exec/process.env, redacts secrets,
	//    and stops immediately on process.exit(37) past try/catch/finally.
	streamScript := writeScript("zero_cap_stream.js", `
const stdinVal = (await process.stdin.text()).trim();
console.log("ZERO_FIRST", stdinVal, process.argv.slice(2).join("|"));
console.error("ZERO_ERR", { tok: "`+secret+`" });
if (typeof fs !== "undefined" || typeof exec !== "undefined" || typeof $ !== "undefined") {
  throw new Error("unexpected host capabilities mounted");
}
if (typeof process.env !== "object" || process.env === null || Object.keys(process.env).length !== 0) {
  throw new Error("process.env must be empty when env cap is disabled");
}
await sleep(250);
console.log("ZERO_SECOND");
try {
  process.exit(37);
} catch (e) {
  console.log("MUST_NOT_CATCH");
} finally {
  console.log("MUST_NOT_FINALLY");
}
console.log("MUST_NOT_REACH");
`)

	firstSeen := make(chan struct{})
	var firstOnce sync.Once
	liveOut := &callbackWriter{
		onWrite: func(s string) {
			if strings.Contains(s, "ZERO_FIRST") {
				firstOnce.Do(func() { close(firstSeen) })
			}
		},
	}
	var liveErr syncBuffer
	app := NewApp("v0.1.0-test", strings.NewReader("piped-zero-stdin\n"), liveOut, &liveErr)
	app.Getenv = envWithSecret
	app.WorkDir = wsDir

	doneRun := make(chan int, 1)
	go func() {
		doneRun <- app.Run([]string{"run", "--trust-mode=false", streamScript, "argA", "arg B"})
	}()

	select {
	case <-firstSeen:
		// Confirm script is STILL running when ZERO_FIRST was already written to stdout!
		select {
		case code := <-doneRun:
			t.Fatalf("zero-cap script finished too early (exit %d) before streaming could be distinguished", code)
		default:
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for live streamed ZERO_FIRST in zero-cap run")
	}

	var exitCode int
	select {
	case exitCode = <-doneRun:
	case <-time.After(3 * time.Second):
		t.Fatalf("zero-cap run script hung")
	}
	if exitCode != 37 {
		t.Fatalf("zero-cap process.exit(37) returned %d, want 37 (stdout=%q stderr=%q)", exitCode, liveOut.String(), liveErr.String())
	}

	gotOut := liveOut.String()
	gotErr := liveErr.String()
	wantOut := "ZERO_FIRST piped-zero-stdin argA|arg B\nZERO_SECOND\n"
	if gotOut != wantOut {
		t.Fatalf("zero-cap stdout = %q, want %q (no duplicate logs)", gotOut, wantOut)
	}
	if strings.Contains(gotErr, secret) || !strings.Contains(gotErr, `ZERO_ERR {"tok":"***"}`) {
		t.Fatalf("zero-cap stderr redaction/stream mismatch: %q", gotErr)
	}
	if strings.Count(gotErr, "ZERO_ERR") != 1 {
		t.Fatalf("zero-cap stderr duplicated console.error: %q", gotErr)
	}

	// 2. `doro run --trust-mode=false --json`: protocol stdout stays pure JSON (unpolluted by
	//    live console), logs stay budgeted & redacted, and process.exit(37) yields clean receipt.
	jsonScript := writeScript("zero_cap_json.js", `
console.log("json-line-1", "`+secret+`");
console.error("json-err-2");
for (let i = 0; i < 40; i++) {
  console.log("overflow-" + i + "-" + "x".repeat(20));
}
process.exit(37);
`)
	appJSON, outJSON, errJSON := newTestApp("", envWithSecret)
	appJSON.WorkDir = wsDir
	if code := appJSON.Run([]string{"run", "--trust-mode=false", "--json", "--max-log-bytes", "128", jsonScript}); code != 37 {
		t.Fatalf("zero-cap --json exit = %d, want 37 (out=%q err=%q)", code, outJSON.String(), errJSON.String())
	}
	if errJSON.Len() != 0 {
		t.Fatalf("zero-cap --json polluted stderr: %q", errJSON.String())
	}
	if strings.Contains(outJSON.String(), secret) {
		t.Fatalf("secret leaked in --json output: %q", outJSON.String())
	}
	var receipt mode.Result
	if err := json.Unmarshal(outJSON.Bytes(), &receipt); err != nil {
		t.Fatalf("--json stdout is not pure valid JSON: %v (raw=%q)", err, outJSON.String())
	}
	if receipt.Status != mode.StatusCompleted || !receipt.ExitRequested || receipt.ExitCode != 37 || receipt.Error != nil {
		t.Fatalf("unexpected --json exit receipt: %+v", receipt)
	}
	if !receipt.LogsTruncated || receipt.LogsDropped <= 0 || len(receipt.Logs) == 0 {
		t.Fatalf("expected bounded LogsTruncated/LogsDropped in --json receipt: %+v", receipt)
	}
	if receipt.Logs[0].Message != "json-line-1 ***" {
		t.Fatalf("receipt.Logs[0] = %+v, want redacted json-line-1 ***", receipt.Logs[0])
	}

	// 3. `process.exit("bad")`, `process.exit(null)`, non-int, and out-of-range throw TypeError (consistent with builtin exit).
	for _, expr := range []string{`process.exit("bad")`, `process.exit(null)`, `process.exit(1.5)`, `process.exit(NaN)`, `process.exit(2147483648)`} {
		appBad, outBad, errBad := newTestApp(expr, envWithSecret)
		appBad.WorkDir = wsDir
		if code := appBad.Run([]string{"run", "--trust-mode=false", "--json", "-"}); code != ExitRuntimeError {
			t.Fatalf("%s returned %d, want %d (out=%q err=%q)", expr, code, ExitRuntimeError, outBad.String(), errBad.String())
		}
		var badReceipt mode.Result
		if err := json.Unmarshal(outBad.Bytes(), &badReceipt); err != nil {
			t.Fatalf("%s JSON unmarshal: %v (raw=%q)", expr, err, outBad.String())
		}
		if badReceipt.Error == nil || !strings.Contains(badReceipt.Error.Message, "TypeError") {
			t.Fatalf("%s expected TypeError in receipt, got: %+v", expr, badReceipt.Error)
		}
	}
}

func TestRunCascadingStarMaskSecretRedaction(t *testing.T) {
	wsDir := t.TempDir()
	const cascadingSecret = "***aaaaa"
	env := mapEnv(map[string]string{
		"DORO_API_KEY": cascadingSecret,
	})
	script := `console.log("***" + "a".repeat(15)); "ok"`

	// 1. JSON mode (Result.Logs): cascading "***aaaaa" must never reappear.
	appJSON, outJSON, errJSON := newTestApp(script, env)
	appJSON.WorkDir = wsDir
	if code := appJSON.Run([]string{"run", "--trust-mode=false", "--json", "-"}); code != ExitOK {
		t.Fatalf("run --json returned %d (out=%q err=%q)", code, outJSON.String(), errJSON.String())
	}
	if strings.Contains(outJSON.String(), cascadingSecret) {
		t.Fatalf("run --json leaked cascading secret %q: %s", cascadingSecret, outJSON.String())
	}
	var receipt mode.Result
	if err := json.Unmarshal(outJSON.Bytes(), &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	if len(receipt.Logs) != 1 || strings.Contains(receipt.Logs[0].Message, cascadingSecret) || receipt.Logs[0].Message != "***" {
		t.Fatalf("Result.Logs = %+v, want single redacted '***' entry", receipt.Logs)
	}

	// 2. Streaming mode (OnConsole -> stdout): cascading "***aaaaa" must never reappear.
	appLive, outLive, errLive := newTestApp(script, env)
	appLive.WorkDir = wsDir
	if code := appLive.Run([]string{"run", "--trust-mode=false", "-"}); code != ExitOK {
		t.Fatalf("run live returned %d (out=%q err=%q)", code, outLive.String(), errLive.String())
	}
	if strings.Contains(outLive.String(), cascadingSecret) {
		t.Fatalf("run live stdout leaked cascading secret %q: %q", cascadingSecret, outLive.String())
	}
	if !strings.Contains(outLive.String(), "***") {
		t.Fatalf("run live stdout missing mask: %q", outLive.String())
	}
}

func TestRunControlDrainAndRejectsLateOutputAfterClose(t *testing.T) {
	var outBuf, errBuf bytes.Buffer
	ctrl := newRunControl(&outBuf, &errBuf)

	drainStarted := make(chan struct{})
	releaseDrain := make(chan struct{})
	ctrl.setDrain(func(timeout time.Duration) bool {
		close(drainStarted)
		// Write during drain must still reach the live output sink.
		ctrl.writeStdout("drained-tail\n")
		select {
		case <-releaseDrain:
			return true
		case <-time.After(timeout):
			return false
		}
	})

	done := make(chan struct{})
	go func() {
		ctrl.drainAndCloseOutput(50 * time.Millisecond)
		close(done)
	}()

	<-drainStarted
	close(releaseDrain)
	<-done

	// Late callbacks arriving after drainAndCloseOutput must be dropped.
	ctrl.writeStdout("late-stdout\n")
	ctrl.writeStderr("late-stderr\n")

	if got := outBuf.String(); got != "drained-tail\n" {
		t.Fatalf("stdout = %q, want %q", got, "drained-tail\n")
	}
	if got := errBuf.String(); got != "" {
		t.Fatalf("stderr = %q, want empty", got)
	}

	// Bounded drain must still close output when an in-flight exec exceeds timeout.
	var outBuf2 bytes.Buffer
	ctrl2 := newRunControl(&outBuf2, nil)
	ctrl2.setDrain(func(timeout time.Duration) bool {
		time.Sleep(timeout)
		return false
	})
	start := time.Now()
	ctrl2.drainAndCloseOutput(20 * time.Millisecond)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("drainAndCloseOutput blocked too long: %v", elapsed)
	}
	ctrl2.writeStdout("after-timeout\n")
	if got := outBuf2.String(); got != "" {
		t.Fatalf("late write after bounded drain leaked: %q", got)
	}
}

type callbackWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	onWrite func(string)
}

func (w *callbackWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	if w.onWrite != nil && n > 0 {
		w.onWrite(string(p[:n]))
	}
	return n, err
}

func (w *callbackWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
