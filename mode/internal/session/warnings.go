package session

import "github.com/klarkxy/doro/mode/internal/engine"

type BackgroundSourceWarning = engine.BackgroundSourceWarning

// Collect before releasing the floor. A later turn may have awaited a saved
// value, or merely overlapped its delivery. Never infer a dependency.
func (s *Session) attachSourceWarnings(res *Result, exec engine.ExecResult, internal bool) {
	res.SourceWarnings = exec.SourceWarnings
	res.SourceWarningsDropped = exec.SourceWarningsDropped
	if !internal {
		res.BackgroundSourceWarnings, res.BackgroundSourceWarningsDropped = s.rt.DrainBackgroundSourceWarnings()
	}
	for i := range res.SourceWarnings {
		s.redactSourceWarning(&res.SourceWarnings[i])
	}
	for i := range res.BackgroundSourceWarnings {
		s.redactSourceWarning(&res.BackgroundSourceWarnings[i].SourceWarning)
	}
}

func (s *Session) redactSourceWarning(w *SourceWarning) {
	w.Source = s.redactWarningField(w.Source, engine.MaxSourceNameBytes)
	w.Reason = s.redactWarningField(w.Reason, engine.MaxSourceReasonBytes)
	w.Hint = s.redactWarningField(w.Hint, engine.MaxSourceHintBytes)
}
