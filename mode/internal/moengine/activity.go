package moengine

// BackgroundActivity is a fixed-size snapshot for one physical VM. Only
// registered work is observable. A JS Promise alone need not have a producer.
type BackgroundActivity struct {
	// State is running, idle or stopped. Hosts without visibility may use unknown.
	State        string `json:"state"`
	Timers       int    `json:"timers"`
	PendingCalls int    `json:"pending_calls"`
	// UnconfirmedCalls counts async calls whose settlement was abandoned
	// on interrupt, VM error or teardown. External effects may have happened.
	UnconfirmedCalls int `json:"unconfirmed_calls"`
}

// Counters live under EventLoop.mu. A live turn owns its own counts. Once
// it leaves, all its remaining work belongs to one shared background bucket.
// A snapshot never walks timers, queued jobs, past turns or the JS heap.
type scopeActivity struct {
	timers int
	calls  int
}

func (l *EventLoop) activityLocked(scope int64) *scopeActivity {
	if live := l.liveScopes[scope]; live != nil {
		return &live.activity
	}
	return &l.background
}

func (l *EventLoop) registerTimerLocked(entry *timerEntry) {
	l.timers[entry.id] = entry
	l.activityLocked(entry.ownerScope).timers++
}

// A queued timer can also be cleared explicitly or canceled with its turn.
func (l *EventLoop) removeTimerLocked(id int64) {
	if entry := l.timers[id]; entry != nil {
		delete(l.timers, id)
		l.activityLocked(entry.ownerScope).timers--
	}
}

// Track from dispatch through delivery on the original loop, including the
// time a finished handler spends queued behind another job.
func (l *EventLoop) beginHostCall(scope int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing || l.closed || l.isScopeCanceledLocked(scope) {
		return false
	}
	l.activityLocked(scope).calls++
	return true
}

func (l *EventLoop) endHostCall(scope int64) {
	l.finishHostCall(scope, true)
}

func (l *EventLoop) finishHostCall(scope int64, delivered bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing || l.closed || l.isScopeCanceledLocked(scope) {
		return false // cancellation already removed the pending calls
	}
	l.activityLocked(scope).calls--
	if !delivered {
		l.unconfirmedCalls++
	}
	return true
}

func (l *EventLoop) abandonCallsLocked(a *scopeActivity) {
	l.unconfirmedCalls += a.calls
	a.calls = 0
}

// BackgroundActivity is safe from any goroutine, including a synchronous
// session.status() on the loop. It neither enqueues a job nor drains logs.
func (l *EventLoop) BackgroundActivity() BackgroundActivity {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := BackgroundActivity{
		State: "idle", Timers: l.background.timers,
		PendingCalls: l.background.calls, UnconfirmedCalls: l.unconfirmedCalls,
	}
	if l.closing || l.closed {
		a.State = "stopped"
	} else if a.Timers > 0 || a.PendingCalls > 0 {
		a.State = "running"
	}
	return a
}

// Only discard work from the failed initializer, not other host calls from
// the same turn. A canceled scope or closed loop already retired its calls.
func (l *EventLoop) abandonReloadCalls(pending map[int64]int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing || l.closed {
		return
	}
	for scope, n := range pending {
		if !l.isScopeCanceledLocked(scope) {
			l.activityLocked(scope).calls -= n
			l.unconfirmedCalls += n
		}
	}
}
