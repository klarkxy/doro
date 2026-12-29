package tui

import (
	"context"
	"fmt"
	"os"

	"github.com/klarkxy/doro/internal/secrets"
)

// hasExclusiveTTYSecretAccess reports whether stdin is a real TTY that is NOT
// shared with a background pre-reading ReaderEditor (e.g., redirected stdout or
// PlainMode), ensuring exclusive non-echoing ownership of terminal input.
func (t *TUI) hasExclusiveTTYSecretAccess() (*os.File, bool) {
	if t == nil {
		return nil, false
	}
	f, ok := t.stdin.(*os.File)
	if !ok || !IsTTYFile(f) {
		return nil, false
	}
	if _, isReaderEd := t.editor.(*ReaderEditor); isReaderEd {
		return nil, false
	}
	if !t.interactive && t.cfg.Editor == nil {
		return nil, false
	}
	return f, true
}

// SupportsProtectedSecretInput reports whether this TUI can collect a secret
// without terminal echo (either via an injected SecretReader or an exclusively
// owned real TTY stdin).
func (t *TUI) SupportsProtectedSecretInput() bool {
	if t == nil {
		return false
	}
	if t.cfg.SecretReader != nil {
		return true
	}
	_, ok := t.hasExclusiveTTYSecretAccess()
	return ok
}

// PromptSecret collects a protected non-echoing secret for
// `user.ask(question, { secret: true })` (#412).
//
// Security invariants:
//   - Fails closed with secrets.ErrSecretInputUnavailable BEFORE printing or
//     reading stdin when no exclusively owned non-echoing protected channel is
//     available (non-TTY / pipe / redirected stdout with ReaderEditor).
//   - On a real TTY, acquires exclusive terminal ownership with ctx cancellation,
//     re-checks prompt identity, disables terminal echo BEFORE announcing the
//     prompt banner, and owns sole terminal restoration strictly after the read
//     loop exits (including on SIGINT/SIGTERM/context timeout).
//   - NEVER appends the entered secret to JS history, AI history, scrollback,
//     or TranscriptSummary.
func (t *TUI) PromptSecret(ctx context.Context, fromActor string, floorDepth int, question string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !t.SupportsProtectedSecretInput() {
		return "", fmt.Errorf("%w (tui): non-interactive or shared stdin cannot read secret without echo", secrets.ErrSecretInputUnavailable)
	}

	p, err := t.beginPrompt(ctx, false)
	if err != nil {
		return "", err
	}
	floorDepth = max(1, floorDepth)
	prompt := t.renderer.FormatPrompt(t.actor, floorDepth)
	announce := func() error {
		return t.announceAsk(fromActor, floorDepth, question, true)
	}
	raw, readErr := t.readProtectedSecret(ctx, p, prompt, announce)

	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	if checkErr := t.promptErrorLocked(ctx, p, readErr); checkErr != nil {
		return "", checkErr
	}
	return raw, nil
}

func (t *TUI) readProtectedSecret(ctx context.Context, p *inputPrompt, prompt string, announce func() error) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if t.cfg.SecretReader != nil {
		if announce != nil {
			if err := announce(); err != nil {
				return "", err
			}
		}
		return t.cfg.SecretReader(ctx, prompt)
	}
	f, ok := t.hasExclusiveTTYSecretAccess()
	if !ok {
		return "", fmt.Errorf("%w (tui): non-interactive or shared stdin cannot read secret without echo", secrets.ErrSecretInputUnavailable)
	}
	pw := t.stdout
	if t.plain {
		pw = t.stderr
	}
	return t.withTerminalReadLock(ctx, func() (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if p != nil && t.promptGeneration.Load() != p {
			return "", errPromptSuperseded
		}
		return readTTYPasswordWithBanner(ctx, f, pw, prompt, announce)
	})
}
