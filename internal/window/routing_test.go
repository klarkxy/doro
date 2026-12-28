package window

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

func TestDirectPromptDoesNotBorrowAnnouncedSubmission(t *testing.T) {
	var prompt, request, announced console.SubmissionID
	w, err := New(Config{UserAsker: JSONEventUserAsker(func(ev console.WindowEvent) error {
		prompt = ev.Submission
		return nil
	}, func(_ context.Context, r UserAskRequest) (UserAskReply, error) {
		request = r.Submission
		return UserAskReply{HasDirectValue: true, DirectValue: 42}, nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	_, err = w.Submit(t.Context(), console.SubmitRequest{Code: "1"}, func(ev console.WindowEvent) error {
		if ev.Type == console.EventInput {
			announced = ev.Submission
			res, e := w.Session().Submit(t.Context(), mode.Request{Actor: "doro", Code: "await user.ask('n')"})
			if e != nil || res.Value != int64(42) {
				t.Errorf("direct: %+v, %v", res, e)
			}
		}
		return nil
	})
	if err != nil || request.Window == 0 || request == announced || request != prompt || request.Number != 0 {
		t.Fatalf("request=%+v prompt=%+v submit=%+v err=%v", request, prompt, announced, err)
	}
}

func TestSubmitWithFailedHostReplacement(t *testing.T) {
	key := host.SessionKey{Name: "replace"}
	b := NewHostBridge(key, mode.Options{})
	mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: b.VMFactory()})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	if _, err = mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	original := b.CurrentSession()
	w, err := New(Config{HostBridge: b, HostSessionControl: mgr.SessionControl(key),
		OnSessionReady: func(_ context.Context, s *mode.Session) error {
			if s != original {
				return errors.New("replacement rejected")
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	out, err := w.Submit(t.Context(), console.SubmitRequest{Code: "session.reset()"}, nil)
	if err == nil || !out.SessionClosed || !original.Closed() {
		t.Fatalf("failed replacement %+v err=%v", out, err)
	}
}

func TestFailedStandaloneResetDoesNotRetireBindings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, err := New(Config{})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		original := w.Session()
		ready := make(chan struct{})
		fail := errors.New("replacement rejected")
		w.cfg.OnSessionReady = func(context.Context, *mode.Session) error { <-ready; return fail }
		if _, err := original.Submit(t.Context(), mode.Request{Code: "const retained=42;session.reset()"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.AfterFunc(time.Millisecond, func() { close(ready) })
		out, err := w.Submit(t.Context(), console.SubmitRequest{Code: "1"}, nil)
		if !errors.Is(err, fail) || out.SessionClosed || out.VMGeneration != 1 || w.Session() != original {
			t.Fatalf("failed reset %+v err=%v", out, err)
		}
		r, err := original.Submit(t.Context(), mode.Request{Code: "retained"})
		if err != nil || r.Value != int64(42) {
			t.Fatalf("original binding: %+v, %v", r, err)
		}
	})
}

func TestPromptConsumerBlockedPastSubmit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prompts := make(chan *Prompt)
		w, err := New(Config{UserAsker: PromptAsker(prompts)})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		blocked, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		returned := false
		go func() {
			defer close(done)
			_, _ = w.Submit(ctx, console.SubmitRequest{Actor: "doro", Code: "await user.ask('n')"}, func(ev console.WindowEvent) error {
				if ev.Type == console.EventInput && ev.FloorDepth > 0 {
					close(blocked)
					<-resume
				} else if returned {
					t.Errorf("late event: %s", ev.Type)
				}
				return nil
			})
		}()
		select {
		case p := <-prompts:
			p.Reply(p.Request.Submission, UserAskReply{EvaluateAsJS: true, RawInput: "42"})
		case <-done:
			t.Fatal("ended before prompt")
		}
		<-blocked
		cancel()
		select {
		case <-done:
			returned = true
		case <-time.After(5 * time.Second):
			close(resume)
			t.Fatal("submit could not unwind")
		}
		close(resume)
		synctest.Wait()
	})
}
