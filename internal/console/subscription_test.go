package console

import "testing"

func TestDetachDrainsOnlyInflightMessages(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	s := Subscribe(func(WindowEvent) error { close(started); <-release; return nil })
	go func() { _ = s.Emit(WindowEvent{}) }()
	<-started
	drained := s.Detach()
	select {
	case <-drained:
		t.Fatal("released active callback")
	default:
	}
	if err := s.Emit(WindowEvent{}); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-drained
	if s.Detach() != drained {
		t.Fatal("detach not idempotent")
	}
}
