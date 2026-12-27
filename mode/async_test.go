package mode_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
)

func pendingHostCall() (*mode.HostFunc, <-chan context.Context) {
	started := make(chan context.Context, 1)
	wait := mode.NewFunc("wait", func(ctx context.Context, _ []any) (any, error) {
		started <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	})
	return wait, started
}

func TestBackgroundCallKeepsOriginalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		type key struct{}
		caller, cancel := context.WithTimeout(context.WithValue(t.Context(), key{}, "caller"), time.Minute)
		defer cancel()
		deadline, _ := caller.Deadline()
		wait, started := pendingHostCall()
		_, err = s.Submit(caller, mode.Request{
			Code:    `const pending = inputs.wait().catch(e => String(e))`,
			Inputs:  map[string]any{"wait": wait},
			Timeout: time.Hour,
		})
		if err != nil {
			t.Fatal(err)
		}
		cancel() // The request is over. Its earlier deadline still bounds the host call.
		call := <-started
		if got, ok := call.Deadline(); !ok || !got.Equal(deadline) || call.Value(key{}) != "caller" || call.Err() != nil {
			t.Fatalf("call after submit: deadline=%v, value=%v, err=%v", got, call.Value(key{}), call.Err())
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if !errors.Is(call.Err(), context.DeadlineExceeded) {
			t.Fatalf("call after deadline: %v", call.Err())
		}
		got, err := s.Submit(t.Context(), mode.Request{Code: `(await pending).includes("deadline exceeded")`})
		if err != nil || got.Value != true || len(got.BackgroundLogs) != 0 {
			t.Fatalf("late rejection: %+v, err=%v", got, err)
		}
	})
}

func TestForegroundCallCannotCatchItsOwnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		wait := mode.NewFunc("wait", func(ctx context.Context, _ []any) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		got, err := s.Submit(t.Context(), mode.Request{
			Code:    `let handled = false; try { await inputs.wait() } catch { handled = true }`,
			Inputs:  map[string]any{"wait": wait},
			Timeout: time.Second,
		})
		if !errors.Is(err, mode.ErrTimeout) || got.SessionClosed {
			t.Fatalf("expected a soft timeout, got %+v, err=%v", got, err)
		}
		got, err = s.Submit(t.Context(), mode.Request{Code: "handled"})
		if err != nil || got.Value != false || len(got.BackgroundLogs) != 0 {
			t.Fatalf("aborted continuation resumed: %+v, err=%v", got, err)
		}
	})
}

// The host timer observes the advertised deadline before the parent delivers
// Done. This makes the race with the eval watcher deterministic.
type delayedDeadline struct {
	context.Context
	at time.Time
}

func (c delayedDeadline) Deadline() (time.Time, bool) { return c.at, true }

func TestHostDeadlineBeforeEvalCancellation(t *testing.T) {
	for _, path := range []string{"async", "sync", "capture"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				parent, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				ctx := delayedDeadline{parent, time.Now().Add(time.Second)}
				opts := mode.HostFuncOptions{Name: "work", Sync: path == "sync"}
				if path == "capture" {
					opts.CaptureContext = func(ctx context.Context) context.Context {
						<-ctx.Done()
						return nil
					}
				}
				work := mode.NewHostFunc(opts, func(ctx context.Context, _ []any) (any, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				})
				got, err := s.Submit(ctx, mode.Request{
					Inputs: map[string]any{"work": work},
					Code: `let resumed = false;
						try {
							const pending = inputs.work();
							await Promise.race([pending, sleep(1500)]);
						} catch { resumed = true } finally { resumed = true }`,
				})
				if !errors.Is(err, mode.ErrTimeout) || got.SessionClosed || parent.Err() != nil {
					t.Fatalf("expected soft timeout before parent cancellation, got %+v, err=%v", got, err)
				}
				got, err = s.Submit(t.Context(), mode.Request{Code: "resumed"})
				if err != nil || got.Value != false || len(got.BackgroundLogs) != 0 {
					t.Fatalf("resumed after deadline: %+v, err=%v", got, err)
				}
			})
		})
	}
}

func TestFailedTurnCancelsOutstandingCalls(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, fail := range []string{"throw Error('failed')", "return Promise.reject('failed')"} {
		wait, started := pendingHostCall()
		var call context.Context
		_, err := s.Submit(t.Context(), mode.Request{
			Code: "const saved = inputs.wait().catch(() => 'canceled'); inputs.started(); " + fail,
			Inputs: map[string]any{"wait": wait, "started": mode.NewSyncFunc("started", func(ctx context.Context, _ []any) (any, error) {
				select {
				case call = <-started:
					return nil, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})}, Timeout: time.Second,
		})
		if !errors.Is(err, mode.ErrRuntime) {
			t.Fatalf("%s: %v", fail, err)
		}
		if call == nil || call.Err() != context.Canceled {
			t.Fatalf("%s did not cancel the running host call: %v", fail, call)
		}
		got, err := s.Submit(t.Context(), mode.Request{Code: "await saved", Timeout: time.Second})
		if err != nil || got.Value != "canceled" {
			t.Fatalf("saved call after %s: %+v, err=%v", fail, got, err)
		}
	}
}

func TestBorrowedCallLifetime(t *testing.T) {
	for _, action := range []string{"release", "interrupt"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				wait, started := pendingHostCall()
				var call context.Context
				ask := mode.NewFunc("ask", func(ctx context.Context, _ []any) (any, error) {
					return s.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "child"}, func(frame context.Context) (any, error) {
						req, cancel := context.WithCancel(frame)
						_, err := s.Submit(req, mode.Request{
							Actor: "child", Code: "const p = inputs.wait().catch(() => {})",
							Inputs: map[string]any{"wait": wait},
						})
						cancel()
						if err != nil {
							return nil, err
						}
						call = <-started
						if _, err := s.Submit(frame, mode.Request{Actor: "child", Code: "await sleep(1)"}); err != nil {
							return nil, err
						}
						if call.Err() != nil {
							return nil, errors.New("call canceled between child turns")
						}
						if action == "interrupt" {
							s.InterruptTop()
							synctest.Wait()
							if call.Err() == nil {
								return nil, errors.New("call survived interrupted frame")
							}
						}
						return "done", nil
					})
				})
				got, err := s.Submit(t.Context(), mode.Request{Code: "await inputs.ask()", Inputs: map[string]any{"ask": ask}})
				synctest.Wait()
				if err != nil || got.Value != "done" || call.Err() != context.Canceled {
					t.Fatalf("after %s: %+v, err=%v, call=%v", action, got, err, call)
				}
			})
		})
	}
}

func TestInterruptedSubscriberLeavesSharedHostPromiseIntact(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		work := mode.NewFunc("work", func(ctx context.Context, _ []any) (any, error) {
			time.Sleep(2 * time.Second)
			return "ok", ctx.Err()
		})
		wait, _ := pendingHostCall()
		_, err = s.Submit(t.Context(), mode.Request{
			Code: `const p = inputs.work(), late = inputs.wait();
				const first = p.then(v => v + "1");
				let touched = 0;`,
			Inputs: map[string]any{"work": work, "wait": wait}, Timeout: 3 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}

		mark := mode.NewSyncFunc("mark", func(context.Context, []any) (any, error) {
			t.Error("interrupted subscriber invoked host")
			return nil, nil
		})
		_, err = s.Submit(t.Context(), mode.Request{
			Code: `late.catch(() => touched++);
				p.finally(() => touched++);
				eval("p.then(() => touched++)");
				await p.then(() => { touched++; inputs.mark() });`,
			Inputs: map[string]any{"mark": mark}, Timeout: time.Second,
		})
		if !errors.Is(err, mode.ErrTimeout) {
			t.Fatalf("subscriber: %v", err)
		}
		got, err := s.Submit(t.Context(), mode.Request{
			Code: `const last = p.then(v => v + "3");
				const values = await Promise.all([first, p, last, late.catch(() => "late")]);
				[...values, touched].join("|")`,
			Timeout: 5 * time.Second,
		})
		if err != nil || got.Value != "ok1|ok|ok3|late|0" || len(got.BackgroundLogs) != 0 {
			t.Fatalf("remaining subscribers: %+v, err=%v", got, err)
		}
	})
}

func TestCapturedHostDeadlineBeforeCancellation(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	work := mode.NewHostFunc(mode.HostFuncOptions{
		Name: "work", CaptureContext: func(ctx context.Context) context.Context {
			return delayedDeadline{ctx, time.Now().Add(-time.Second)}
		},
	}, func(context.Context, []any) (any, error) {
		t.Error("entered handler past the captured deadline")
		return nil, nil
	})
	got, err := s.Submit(t.Context(), mode.Request{
		Code:   `try { await inputs.work() } catch (e) { return String(e).includes("deadline exceeded") }`,
		Inputs: map[string]any{"work": work}, Timeout: time.Second,
	})
	if err != nil || got.Value != true || got.SessionClosed {
		t.Fatalf("expected a local rejection, got %+v, err=%v", got, err)
	}
}
