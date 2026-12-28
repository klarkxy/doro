package window

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/mode"
)

func TestDirectResetDuringStaleBootstrap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts atomic.Int32
		resume := make(chan struct{})
		w, err := New(Config{OnSessionReady: func(_ context.Context, sess *mode.Session) error {
			if attempts.Add(1) == 2 {
				<-resume
			}
			return nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		// Hold one candidate in its ready hook while a second publishes.
		stale := make(chan error, 1)
		go func() { stale <- w.initStandaloneSession(true) }()
		synctest.Wait()
		if err := w.initStandaloneSession(true); err != nil {
			close(resume)
			t.Fatal(err)
		}
		published := w.Session()
		_, err = published.Submit(t.Context(), mode.Request{Code: `const marker = 1; session.reset()`})
		synctest.Wait()
		close(resume)
		if staleErr := <-stale; !errors.Is(staleErr, mode.ErrBusy) || err != nil {
			t.Fatalf("stale candidate: %v, direct reset: %v", staleErr, err)
		}
		got, err := w.Session().Submit(t.Context(), mode.Request{Code: `
			[session.status().vm_generation, typeof marker].join("|")
		`})
		if err != nil || got.Value != "3|undefined" || !published.Closed() {
			t.Fatalf("first turn after reset: %+v, err=%v", got, err)
		}
	})
}

func TestDirectResetUsesFirstPublishedCandidate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := make(chan struct{}), make(chan struct{})
		w, err := New(Config{})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		// Gate only future VMs. Pause the first replacement before bootstrap
		// so both direct turns end before either candidate can publish.
		var building, ready atomic.Int32
		w.cfg.ModeOptions.WithHostContext = func(ctx context.Context) context.Context {
			if building.Add(1) == 1 {
				<-first
			}
			return ctx
		}
		w.cfg.OnSessionReady = func(context.Context, *mode.Session) error {
			if ready.Add(1) == 1 { // The later candidate reaches its hook first.
				<-second
			}
			return nil
		}
		old := w.Session()
		for range 2 {
			if _, err := old.Submit(t.Context(), mode.Request{Code: `session.reset()`}); err != nil {
				close(first)
				close(second)
				t.Fatal(err)
			}
			synctest.Wait()
		}
		close(first)
		synctest.Wait()
		winner := w.Session()
		if winner == old || ready.Load() != 2 {
			close(second)
			t.Fatal("expected a published replacement and a blocked candidate")
		}

		done := make(chan error, 1)
		go func() {
			out, err := w.Submit(t.Context(), console.SubmitRequest{Code: `const kept = 42`}, nil)
			if out.SessionClosed {
				t.Errorf("usable window reported closed: %v", err)
			}
			done <- err
		}()
		synctest.Wait()
		if len(done) == 0 {
			t.Error("submission waited for a superseded candidate")
		}
		close(second)
		if err := <-done; err != nil {
			t.Errorf("submission on winner: %v", err)
		}
		synctest.Wait()
		got, err := w.Session().Submit(t.Context(), mode.Request{Code: `kept`})
		if err != nil || got.Value != int64(42) || w.Session() != winner {
			t.Fatalf("winner after conflict: %+v, err=%v", got, err)
		}
	})
}

func TestDirectResetReportsFailureOnlyAfterLastCandidate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, err := New(Config{})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		old := w.Session()
		rejected := errors.New("ready hook rejected")
		release := make(chan struct{}, 2)
		w.cfg.OnSessionReady = func(context.Context, *mode.Session) error {
			<-release
			return rejected
		}
		for range 2 {
			if _, err := old.Submit(t.Context(), mode.Request{Code: `session.reset()`}); err != nil {
				close(release)
				t.Fatal(err)
			}
			synctest.Wait()
		}
		done := make(chan error, 1)
		go func() { done <- w.waitPendingAsyncAction(t.Context()) }()
		synctest.Wait()
		release <- struct{}{}
		synctest.Wait()
		if len(done) != 0 {
			t.Error("first failure released the waiter while another candidate could still publish")
		}
		close(release)
		if err := <-done; !errors.Is(err, rejected) || w.Session() != old || old.Closed() {
			t.Fatalf("failed reset did not preserve the original VM and error: %v", err)
		}
	})
}
