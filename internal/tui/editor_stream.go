package tui

import (
	"io"
)

// DraftPreservingWriter coordinates concurrent scrollback output with an active
// interactive LineEditor prompt so incoming streaming output or tool results
// never wipe or corrupt an in-progress user draft or cursor position.
type DraftPreservingWriter interface {
	WritePreservingDraft(fn func() error) error
}

// WritePreservingDraft executes fn while temporarily clearing any active
// interactive prompt + draft, then cleanly redrawing the prompt, intact draft
// buffer, and exact cursor position below the newly written output.
func (e *ReadlineEditor) WritePreservingDraft(fn func() error) error {
	if fn == nil {
		return nil
	}
	return e.WithPreservedDraft(func(bool) error {
		return fn()
	})
}

// WithPreservedDraft runs fn while coordinating with any active waiting prompt.
// The callback receives draftActive=true when an in-progress draft was cleared
// for output and will be repainted immediately after fn returns.
func (e *ReadlineEditor) WithPreservedDraft(fn func(draftActive bool) error) error {
	if fn == nil {
		return nil
	}
	if e == nil {
		return fn(false)
	}
	e.activeMu.Lock()
	p := e.activePrompt
	if p == nil {
		e.activeMu.Unlock()
		return fn(false)
	}
	p.mu.Lock()
	e.activeMu.Unlock()
	defer p.mu.Unlock()

	return p.writePreservingDraftLocked(fn)
}

// ActiveDraft snapshots the current in-progress draft text and cursor cell
// index if a ReadLine prompt is actively waiting for input.
func (e *ReadlineEditor) ActiveDraft() (text string, cursor int, active bool) {
	if e == nil {
		return "", -1, false
	}
	e.activeMu.Lock()
	p := e.activePrompt
	if p == nil {
		e.activeMu.Unlock()
		return "", -1, false
	}
	p.mu.Lock()
	e.activeMu.Unlock()
	defer p.mu.Unlock()

	if !p.waiting || p.buffer == nil {
		return "", -1, false
	}
	return p.buffer.String(), p.buffer.Cursor, true
}

func (e *ReadlineEditor) setActivePrompt(p *promptTTY) {
	if e == nil {
		return
	}
	e.activeMu.Lock()
	e.activePrompt = p
	e.activeMu.Unlock()
}

// writePreservingDraftLocked runs with t.mu held.
func (t *promptTTY) writePreservingDraftLocked(fn func(draftActive bool) error) error {
	if !t.waiting || t.buffer == nil {
		return fn(false)
	}

	// Clear the active prompt and in-progress draft without mutating t.buffer.
	t.clearPrompt(t.width)
	_ = t.out.Flush()

	err := fn(true)

	// Repaint the prompt and exact draft buffer + cursor cleanly underneath.
	if t.feedback != nil {
		t.showSearch()
	} else {
		if t.wrapped {
			_, _ = io.WriteString(t.buffer.Out, "\r"+t.labelLine())
		}
		t.buffer.RepaintAll()
		_ = t.buffer.Out.Flush()
	}
	return err
}
