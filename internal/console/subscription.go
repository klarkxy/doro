package console

import "sync"

// Subscription lets an asynchronous frontend detach from a submission without
// cancelling it. Each delivery runs on the producer's goroutine. Keep callbacks
// short and queue work for the view's own thread.
type Subscription struct {
	mu      sync.Mutex
	send    func(WindowEvent) error
	active  int
	drained chan struct{}
}

func Subscribe(send func(WindowEvent) error) *Subscription {
	return &Subscription{send: send}
}

// Emit drops events after detach. A callback already in flight may still be
// running. No application code runs while the subscription lock is held.
func (s *Subscription) Emit(ev WindowEvent) error {
	s.mu.Lock()
	f := s.send
	if f == nil {
		s.mu.Unlock()
		return nil
	}
	s.active++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.active--
		if s.active == 0 && s.drained != nil {
			close(s.drained)
		}
		s.mu.Unlock()
	}()
	return f(ev)
}

// Detach revokes new deliveries immediately. Wait for the returned channel
// before freeing resources used by in-flight callbacks. Do not wait inside
// a callback. Work already enqueued by the view needs its own lifetime check.
func (s *Subscription) Detach() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drained == nil {
		s.send = nil
		s.drained = make(chan struct{})
		if s.active == 0 {
			close(s.drained)
		}
	}
	return s.drained
}
