package mode_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestBorrowedContinuationHostLifetime(t *testing.T) {
	for _, action := range []string{"release", "interrupt", "deadline"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				release := make(chan struct{})
				first := mode.NewFunc("first", func(ctx context.Context, _ []any) (any, error) {
					select {
					case <-release:
						return "ready", nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				})
				started := make(chan context.Context, 1)
				next := mode.NewFunc("next", func(ctx context.Context, _ []any) (any, error) {
					_, err := s.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "other"}, func(context.Context) (any, error) {
						return nil, nil
					})
					if !errors.Is(err, mode.ErrBusy) || !strings.Contains(err.Error(), "background") {
						t.Errorf("continuation acquired foreground rights: %v", err)
					}
					started <- ctx
					<-ctx.Done()
					return nil, ctx.Err()
				})
				retry := mode.NewSyncFunc("retry", func(context.Context, []any) (any, error) {
					t.Error("host work started after the frame ended or expired")
					return nil, nil
				})
				var call context.Context
				var deadline time.Time
				ask := mode.NewFunc("ask", func(ctx context.Context, _ []any) (any, error) {
					return s.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "child"}, func(frame context.Context) (any, error) {
						req, cancel := context.WithTimeout(frame, time.Minute)
						deadline, _ = req.Deadline()
						_, err := s.Submit(req, mode.Request{
							Actor: "child", Inputs: map[string]any{"first": first, "next": next, "retry": retry},
							Code: `const saved = inputs.first().then(async () => {
								await Promise.resolve();
								return inputs.next();
							}).catch(e => {
								try { inputs.retry() } catch { return String(e) }
							});`,
						})
						cancel()
						if err != nil {
							return nil, err
						}
						// Settle during another live turn with a much shorter timeout.
						unblock := mode.NewSyncFunc("unblock", func(context.Context, []any) (any, error) {
							close(release)
							return nil, nil
						})
						_, err = s.Submit(frame, mode.Request{
							Actor: "child", Code: "inputs.unblock(); await sleep(1)",
							Inputs: map[string]any{"unblock": unblock}, Timeout: time.Second,
						})
						if err != nil {
							return nil, err
						}
						select {
						case call = <-started:
						default:
							return nil, errors.New("continuation never started")
						}
						if call.Err() != nil {
							return nil, errors.New("continuation canceled by request cleanup")
						}
						switch action {
						case "interrupt":
							s.InterruptTop()
							synctest.Wait()
							if call.Err() == nil {
								return nil, errors.New("continuation survived frame interruption")
							}
						case "deadline":
							time.Sleep(time.Until(deadline))
							synctest.Wait()
							if call.Err() != context.DeadlineExceeded {
								return nil, errors.New("continuation survived original deadline")
							}
						}
						return "done", nil
					})
				})
				got, err := s.Submit(t.Context(), mode.Request{Code: "await inputs.ask()", Inputs: map[string]any{"ask": ask}})
				synctest.Wait()
				if err != nil || got.Value != "done" || call == nil {
					t.Fatalf("after %s: %+v, err=%v", action, got, err)
				}
				if d, ok := call.Deadline(); !ok || !d.Equal(deadline) || call.Err() == nil {
					t.Fatalf("after %s: deadline=%v, want %v, err=%v", action, d, deadline, call.Err())
				}
				got, err = s.Submit(t.Context(), mode.Request{Code: `(await saved).includes("context")`, Timeout: time.Second})
				if err != nil || got.Value != true || len(got.BackgroundLogs) != 0 {
					t.Fatalf("saved rejection: %+v, err=%v", got, err)
				}
			})
		})
	}
}

func TestFailedTimerCannotRestartHostWhileMappingError(t *testing.T) {
	for _, timer := range []string{"setImmediate", "setTimeout"} {
		t.Run(timer, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				work := mode.NewSyncFunc("work", func(context.Context, []any) (any, error) {
					t.Error("restarted host work during exception mapping")
					return nil, nil
				})
				_, err = s.Submit(t.Context(), mode.Request{
					Code: `const seen = [];
					` + timer + `(() => { throw {toString() {
						try { inputs.work() } catch { seen.push("blocked") }
						setImmediate(() => { try { inputs.work() } catch { seen.push("later") } });
						return "timer failed"
					}} }, 5);
					throw Error("failed")`,
					Inputs: map[string]any{"work": work},
				})
				if !errors.Is(err, mode.ErrRuntime) {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Millisecond)
				synctest.Wait()
				got, err := s.Submit(t.Context(), mode.Request{Code: `seen.join("|")`, Timeout: time.Second})
				if err != nil || got.Value != "blocked|later" || len(got.BackgroundLogs) != 1 || !strings.Contains(got.BackgroundLogs[0].Message, "timer failed") {
					t.Fatalf("timer error: %+v err=%v", got, err)
				}
			})
		})
	}
}

func TestFailedContinuationCannotRestartHost(t *testing.T) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	release, started := make(chan struct{}), make(chan struct{})
	first := mode.NewFunc("first", func(ctx context.Context, _ []any) (any, error) {
		close(started)
		<-ctx.Done()
		<-release // do not deliver the rejection until the failed scope has left
		return nil, ctx.Err()
	})
	var calls atomic.Int32
	work := func(context.Context, []any) (any, error) {
		calls.Add(1)
		return "ran", nil
	}
	retry := mode.NewHostFunc(mode.HostFuncOptions{
		Name: "retry",
		CaptureContext: func(ctx context.Context) context.Context {
			calls.Add(1)
			return ctx
		},
	}, work)
	_, err = s.Submit(t.Context(), mode.Request{
		Code: `const saved = inputs.first().catch(async e => {
				const seen = [String(e).includes("canceled")];
				try { inputs.sync() } catch { seen.push("sync") }
				try { await inputs.retry() } catch { seen.push("async") }
				await new Promise(resolve => setImmediate(() => {
					inputs.retry().catch(() => seen.push("late")).then(resolve)
				}));
				await new Promise(resolve => setTimeout(() => {
					try { inputs.sync() } catch { seen.push("timer") }
					resolve()
				}, 0));
				return seen.join("|");
			});
			inputs.started();
			throw Error("failed")`,
		Inputs: map[string]any{"first": first, "sync": mode.NewSyncFunc("sync", work), "retry": retry,
			"started": mode.NewSyncFunc("started", func(ctx context.Context, _ []any) (any, error) {
				select {
				case <-started:
					return nil, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})}, Timeout: time.Second,
	})
	close(release)
	if !errors.Is(err, mode.ErrRuntime) {
		t.Fatal(err)
	}
	got, err := s.Submit(t.Context(), mode.Request{Code: "await saved", Timeout: time.Second})
	if err != nil || calls.Load() != 0 || got.Value != "true|sync|async|late|timer" || len(got.BackgroundLogs) != 0 {
		t.Fatalf("failed turn retried host work: %+v, err=%v, calls=%d", got, err, calls.Load())
	}
}
