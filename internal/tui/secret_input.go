package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"golang.org/x/term"

	"github.com/klarkxy/doro/internal/secrets"
)

// SupportsProtectedSecretInput reports whether this TUI can collect a secret
// without terminal echo (either via an injected SecretReader or a real TTY stdin).
func (t *TUI) SupportsProtectedSecretInput() bool {
	if t == nil {
		return false
	}
	if t.cfg.SecretReader != nil {
		return true
	}
	f, ok := t.stdin.(*os.File)
	return ok && IsTTYFile(f)
}

// PromptSecret collects a protected non-echoing secret for
// `user.ask(question, { secret: true })` (#412).
//
// Security invariants:
//   - Fails closed with secrets.ErrSecretInputUnavailable BEFORE printing or
//     reading stdin when no non-echoing protected channel is available (non-TTY / pipe).
//   - On a real TTY, reads with terminal echo disabled via term.ReadPassword and
//     restores terminal state even on SIGINT/SIGTERM/cancellation.
//   - NEVER appends the entered secret to JS history, AI history, scrollback,
//     or TranscriptSummary.
func (t *TUI) PromptSecret(ctx context.Context, fromActor string, floorDepth int, question string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !t.SupportsProtectedSecretInput() {
		return "", fmt.Errorf("%w (tui): non-interactive stdin cannot read secret without echo", secrets.ErrSecretInputUnavailable)
	}

	p, err := t.beginPrompt(ctx, false)
	if err != nil {
		return "", err
	}
	floorDepth = max(1, floorDepth)
	if err := t.announceAsk(fromActor, floorDepth, question, true); err != nil {
		return "", err
	}

	prompt := t.renderer.FormatPrompt(t.actor, floorDepth)
	raw, readErr := t.readProtectedSecret(ctx, prompt)

	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	if checkErr := t.promptErrorLocked(ctx, p, readErr); checkErr != nil {
		return "", checkErr
	}
	return raw, nil
}

func (t *TUI) readProtectedSecret(ctx context.Context, prompt string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if t.cfg.SecretReader != nil {
		return t.cfg.SecretReader(ctx, prompt)
	}
	f, ok := t.stdin.(*os.File)
	if !ok || !IsTTYFile(f) {
		return "", fmt.Errorf("%w (tui): non-interactive stdin cannot read secret without echo", secrets.ErrSecretInputUnavailable)
	}
	pw := t.stdout
	if t.plain {
		pw = t.stderr
	}
	return readTTYPassword(ctx, f, pw, prompt)
}

func readTTYPassword(ctx context.Context, f *os.File, pw io.Writer, prompt string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	fd := int(f.Fd())
	oldState, stateErr := term.GetState(fd)
	if _, err := io.WriteString(pw, prompt); err != nil {
		return "", err
	}

	var restoreOnce sync.Once
	restoreTerm := func() {
		restoreOnce.Do(func() {
			if stateErr == nil && oldState != nil {
				_ = term.Restore(fd, oldState)
			}
		})
	}

	// Only restore terminal state asynchronously on OS termination/interrupt signals
	// (SIGINT/SIGTERM). Never restore on ctx.Done() while term.ReadPassword is still
	// blocked on fd, which would re-enable terminal echo and expose typed characters.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-sigCh:
			restoreTerm()
		case <-stopWatch:
		}
	}()

	raw, err := term.ReadPassword(fd)
	signal.Stop(sigCh)
	close(stopWatch)
	<-watchDone
	restoreTerm()
	_, _ = io.WriteString(pw, "\n")
	if err != nil {
		clear(raw)
		if errors.Is(err, syscall.EINTR) || ctx.Err() != nil {
			return "", ErrInterrupted
		}
		return "", err
	}
	if ctx.Err() != nil {
		clear(raw)
		return "", ErrInterrupted
	}
	secret := string(raw)
	clear(raw)
	return secret, nil
}
