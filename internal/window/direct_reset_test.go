package window

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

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
