package tui

import (
	"context"
	"fmt"
	"os"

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
//   - On a real TTY, reads with terminal echo disabled via a cancelable
//     platform TTY reader that owns sole terminal restoration strictly after the
//     read loop exits (including on SIGINT/SIGTERM/context timeout) and shares
//     terminal read ownership with ReadlineEditor.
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
	return t.withTerminalReadLock(func() (string, error) {
		return readTTYPassword(ctx, f, pw, prompt)
	})
}
