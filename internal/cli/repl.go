package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/mode"
)

type replLine struct {
	text string
	err  error
}

type replSubmitOutcome struct {
	res mode.Result
	err error
}

func isInteractiveInput(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok || f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func drainInterrupts(ch <-chan struct{}) {
	if ch == nil {
		return
	}
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

func (a *App) defaultRunREPL(ctx context.Context, interruptCh <-chan struct{}, jsonOut bool, timeout time.Duration, modeOpts mode.Options, bootstrapScripts []string, debugRec *debuglog.Recorder) int {
	newBootstrappedSession := func() (*mode.Session, error) {
		s, err := mode.New(modeOpts)
		if err != nil {
			return nil, err
		}
		if _, err := bootstrapModeSession(ctx, s, bootstrapScripts); err != nil {
			_ = s.Close()
			return nil, fmt.Errorf("bootstrap preset globals: %w", err)
		}
		return s, nil
	}

	sess, err := newBootstrappedSession()
	if err != nil {
		fmt.Fprintf(a.stderr(), "repl: create session: %v\n", err)
		return ExitRuntimeError
	}
	defer func() {
		if sess != nil {
			_ = sess.Close()
		}
	}()

	interactive := a.REPLPrompt || isInteractiveInput(a.stdin())
	readDone := make(chan struct{})
	defer close(readDone)

	lineCh := make(chan replLine)
	go func() {
		defer close(lineCh)
		reader := bufio.NewReaderSize(a.stdin(), 64*1024)
		for {
			line, readErr := reader.ReadString('\n')
			if len(line) > 0 || readErr == nil {
				line = strings.TrimSuffix(line, "\n")
				line = strings.TrimSuffix(line, "\r")
				select {
				case lineCh <- replLine{text: line}:
				case <-readDone:
					return
				case <-ctx.Done():
					return
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					select {
					case lineCh <- replLine{err: readErr}:
					case <-readDone:
					case <-ctx.Done():
					}
				}
				return
			}
		}
	}()

	var bufLines []string

	submitCode := func(code string) (exitCode int, stop bool) {
		drainInterrupts(interruptCh)
		turnCtx, turnCancel := context.WithCancel(ctx)
		defer turnCancel()

		var start time.Time
		if debuglog.Enabled && debugRec != nil {
			start = time.Now()
		}

		resCh := make(chan replSubmitOutcome, 1)
		go func() {
			res, runErr := sess.Submit(turnCtx, mode.Request{
				Code:    code,
				Timeout: timeout,
			})
			resCh <- replSubmitOutcome{res: res, err: runErr}
		}()

		var (
			out           replSubmitOutcome
			interrupted   bool
			hardDestroyed bool
			terminatedSig bool
		)
	waitSubmit:
		for {
			select {
			case out = <-resCh:
				break waitSubmit
			case _, ok := <-interruptCh:
				if !ok {
					interruptCh = nil
					continue
				}
				interrupted = true
				turnCancel()
				// First Ctrl+C requests a soft interrupt (preserving window & variables).
				// A second Ctrl+C while execution is still unwinding escalates to destroying the window.
				for {
					select {
					case out = <-resCh:
						break waitSubmit
					case _, ok := <-interruptCh:
						if !ok {
							interruptCh = nil
							continue
						}
						hardDestroyed = true
						_ = sess.Close()
						out = <-resCh
						break waitSubmit
					case <-ctx.Done():
						terminatedSig = true
						_ = sess.Close()
						out = <-resCh
						break waitSubmit
					}
				}
			case <-ctx.Done():
				terminatedSig = true
				turnCancel()
				out = <-resCh
				break waitSubmit
			}
		}

		if hardDestroyed && out.res.Status == mode.StatusClosed {
			out.res.Status = mode.StatusCanceled
			out.res.StatePartial = true
			out.res.SessionClosed = true
			out.res.Error = &mode.Error{
				Status:        mode.StatusCanceled,
				Message:       "execution hard-interrupted (second Ctrl+C); window destroyed",
				SessionClosed: true,
			}
		}

		if debuglog.Enabled && debugRec != nil {
			debugRec.Record(executionFromModeResult(code, nil, time.Since(start), out.res, out.err, interrupted))
		}

		if terminatedSig {
			return ExitOK, true
		}

		if jsonOut {
			enc := json.NewEncoder(a.stdout())
			if err := enc.Encode(out.res); err != nil {
				fmt.Fprintf(a.stderr(), "repl: encode JSON result: %v\n", err)
				return ExitRuntimeError, true
			}
		} else {
			writeHumanTurnOutput(a.stdout(), a.stderr(), "repl", out.res, out.err, true)
		}

		if out.res.SessionClosed || sess.Closed() {
			_ = sess.Close()
			sess = nil
			fresh, err := newBootstrappedSession()
			if err != nil {
				fmt.Fprintf(a.stderr(), "repl: recreate session: %v\n", err)
				return ExitRuntimeError, true
			}
			sess = fresh
			switch {
			case hardDestroyed:
				fmt.Fprintln(a.stderr(), "repl: interrupted twice (Ctrl+C): window destroyed and previous variables were lost; started a fresh window")
			case interrupted:
				fmt.Fprintln(a.stderr(), "repl: interrupted (Ctrl+C): runtime did not stop within grace period; window destroyed and previous variables were lost; started a fresh window")
			case out.res.Status == mode.StatusTimeout:
				fmt.Fprintln(a.stderr(), "repl: timeout: runtime did not stop within grace period; window destroyed and previous variables were lost; started a fresh window")
			default:
				fmt.Fprintln(a.stderr(), "repl: window destroyed and previous variables were lost; started a fresh window")
			}
		} else if interrupted || out.res.Status == mode.StatusInterrupted || out.res.Status == mode.StatusTimeout {
			if out.res.Status == mode.StatusTimeout {
				fmt.Fprintln(a.stderr(), "repl: timeout (soft interrupt): window and variables preserved (partial state may have changed)")
			} else {
				fmt.Fprintln(a.stderr(), "repl: interrupted (Ctrl+C): window and variables preserved (partial state may have changed)")
			}
		}
		return ExitOK, false
	}

replLoop:
	for {
		if interactive {
			if len(bufLines) == 0 {
				fmt.Fprint(a.stderr(), "user › ")
			} else {
				fmt.Fprint(a.stderr(), "     · ")
			}
		}

		var (
			item replLine
			ok   bool
		)
	waitInput:
		for {
			select {
			case <-ctx.Done():
				return ExitOK

			case _, chOK := <-interruptCh:
				if !chOK {
					interruptCh = nil
					continue
				}
				if len(bufLines) > 0 {
					bufLines = nil
					fmt.Fprintln(a.stderr(), "repl: ^C (multiline input cleared)")
				} else {
					fmt.Fprintln(a.stderr(), "repl: ^C (use .exit or Ctrl+D to quit)")
				}
				continue replLoop

			case item, ok = <-lineCh:
				break waitInput
			}
		}

		if !ok {
			// EOF: flush any buffered multiline input before exiting.
			if len(bufLines) > 0 {
				code := strings.Join(bufLines, "\n")
				if strings.TrimSpace(code) != "" {
					codeExit, _ := submitCode(code)
					return codeExit
				}
			}
			return ExitOK
		}
		if item.err != nil {
			fmt.Fprintf(a.stderr(), "repl: read stdin: %v\n", item.err)
			return ExitRuntimeError
		}

		rawLine := item.text
		trimmed := strings.TrimSpace(rawLine)

		// Handle REPL dot-commands only at top-level prompt (empty buffer).
		if len(bufLines) == 0 {
			if trimmed == "" {
				continue
			}
			switch trimmed {
			case ".exit", ".quit":
				return ExitOK
			case ".help":
				fmt.Fprintln(a.stderr(), "REPL commands: .reset (destroy window and start fresh), .exit / .quit (exit), .help")
				continue
			case ".reset":
				_ = sess.Close()
				sess = nil
				fresh, err := newBootstrappedSession()
				if err != nil {
					fmt.Fprintf(a.stderr(), "repl: reset session: %v\n", err)
					return ExitRuntimeError
				}
				sess = fresh
				fmt.Fprintln(a.stderr(), "repl: window reset; previous variables were lost; started a fresh window")
				continue
			}
		}

		// Explicit backslash line continuation (strip trailing '\' and read next line).
		lineCont := false
		if hasTrailingLineContinuation(rawLine) {
			rawLine = strings.TrimRight(rawLine, " \t")
			rawLine = rawLine[:len(rawLine)-1]
			lineCont = true
		}

		bufLines = append(bufLines, rawLine)
		combined := strings.Join(bufLines, "\n")
		if lineCont || console.IsUnclosedBlockJS(combined) {
			continue
		}

		bufLines = nil
		if strings.TrimSpace(combined) == "" {
			continue
		}

		if exitCode, stop := submitCode(combined); stop {
			return exitCode
		}
	}
}

func hasTrailingLineContinuation(line string) bool {
	trimmedRight := strings.TrimRight(line, " \t")
	if !strings.HasSuffix(trimmedRight, `\`) {
		return false
	}
	count := 0
	for i := len(trimmedRight) - 1; i >= 0 && trimmedRight[i] == '\\'; i-- {
		count++
	}
	return count%2 == 1
}
