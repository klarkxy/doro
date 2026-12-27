// Baseline module reload state for Wave 1 (#348).
// TODO(#350): complete transactional require.reload() implementation in #350.
package moengine

type reloadAttempt struct {
	owner *evalScope
}

func (l *EventLoop) reloadAborted() bool {
	return l.execScope.reload != nil && l.execScope.reload.aborted.Load()
}
