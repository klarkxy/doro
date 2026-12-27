package mode_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
)

func checkActivity(t *testing.T, s *mode.Session, want mode.BackgroundActivity) {
	t.Helper()
	synctest.Wait()
	if got := s.BackgroundActivity(); got != want {
		t.Fatalf("activity: %+v, want %+v", got, want)
	}
}

func TestBackgroundActivityClearingRunningOneShot(t *testing.T) {
	for _, schedule := range []string{"setImmediate", "setTimeout"} {
		t.Run(schedule, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				var seen mode.BackgroundActivity
				inspect := mode.NewSyncFunc("inspect", func(context.Context, []any) (any, error) {
					seen = s.BackgroundActivity()
					return nil, nil
				})
				_, err = s.Submit(t.Context(), mode.Request{
					Inputs: map[string]any{"inspect": inspect},
					Code: `const id = ` + schedule + `(() => {
						clearImmediate(id);
						clearTimeout(id);
						inputs.inspect();
					});`,
				})
				if err != nil {
					t.Fatal(err)
				}
				checkActivity(t, s, mode.BackgroundActivity{State: "idle"})
				if seen != (mode.BackgroundActivity{State: "running", Timers: 1}) {
					t.Fatalf("inside cleared callback: %+v", seen)
				}
			})
		})
	}
}

func TestBackgroundActivityTimerToHostCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		release := make(chan struct{})
		work := mode.NewFunc("work", func(ctx context.Context, _ []any) (any, error) {
			select {
			case <-release:
				return nil, errors.New("work failed")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		_, err = s.Submit(t.Context(), mode.Request{Inputs: map[string]any{"work": work}, Code: `
			const inert = new Promise(() => {});
			const timers = Array.from({length: 256}, () => setInterval(() => {}, 60000));
			const delay = sleep(200);
			let task;
			setTimeout(() => {
				task = inputs.work().catch(e => String(e));
			}, 100);
			clearImmediate(setImmediate(() => { throw Error("cleared") }));
		`})
		if err != nil {
			t.Fatal(err)
		}
		checkActivity(t, s, mode.BackgroundActivity{State: "running", Timers: 258})
		time.Sleep(150 * time.Millisecond)
		checkActivity(t, s, mode.BackgroundActivity{State: "running", Timers: 257, PendingCalls: 1})
		_, err = s.Submit(t.Context(), mode.Request{Code: `
			timers.forEach(clearInterval);
			timers.forEach(clearInterval);
			await delay;
		`})
		if err != nil {
			t.Fatal(err)
		}
		checkActivity(t, s, mode.BackgroundActivity{State: "running", PendingCalls: 1})
		close(release)
		got, err := s.Submit(t.Context(), mode.Request{Code: `(await task).includes("work failed")`})
		if err != nil || got.Value != true || len(got.BackgroundLogs) != 0 {
			t.Fatalf("background rejection: %+v, %v", got, err)
		}
		checkActivity(t, s, mode.BackgroundActivity{State: "idle"})
	})
}

func TestBackgroundActivityDuringHostGetter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var seen []mode.BackgroundActivity
		inspect := mode.NewSyncFunc("inspect", func(context.Context, []any) (any, error) {
			seen = append(seen, s.BackgroundActivity())
			return nil, nil
		})
		page := mode.NewFunc("page", func(context.Context, []any) (any, error) {
			time.Sleep(time.Millisecond)
			return []any{42}, nil
		})
		_, err = s.Submit(t.Context(), mode.Request{
			Inputs: map[string]any{"inspect": inspect, "page": page},
			Code: `Object.defineProperty(Array.prototype, "then", { get() { inputs.inspect() } });
				const saved = inputs.page().then(() => inputs.inspect());`,
		})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
		checkActivity(t, s, mode.BackgroundActivity{State: "idle"})
		if len(seen) != 2 || seen[0] != (mode.BackgroundActivity{State: "running", PendingCalls: 1}) ||
			seen[1] != (mode.BackgroundActivity{State: "idle"}) {
			t.Fatalf("getter and reaction activity: %+v", seen)
		}
	})
}

func TestBackgroundActivityHostDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, getter          string
		unconfirmed, warnings int
	}{
		{"exit in getter", "exit(7)", 1, 0},
		{"interrupt in getter", "inputs.pause()", 1, 0},
		{"close in getter", "inputs.pause()", 1, 0},
		{"exit after fulfillment", "return 0", 0, 1},
		{"exit after rejection", "throw Error('rejected')", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				paused := make(chan struct{})
				pause := mode.NewSyncFunc("pause", func(ctx context.Context, _ []any) (any, error) {
					close(paused)
					<-ctx.Done()
					return nil, ctx.Err()
				})
				page := mode.NewFunc("page", func(context.Context, []any) (any, error) {
					return mode.HostResult{Value: []any{1}, SourceWarning: &mode.SourceWarning{Source: "page"}}, nil
				})
				var got mode.Result
				done := make(chan error, 1)
				go func() {
					var err error
					got, err = s.Submit(t.Context(), mode.Request{
						Inputs: map[string]any{"page": page, "pause": pause}, Timeout: time.Second,
						Code: `Object.defineProperty(Array.prototype, "then", {
							get() { ` + tc.getter + ` }
						});
						try { await inputs.page() } catch {}
						exit(7);`,
					})
					done <- err
				}()
				want := mode.BackgroundActivity{State: "idle", UnconfirmedCalls: tc.unconfirmed}
				var wantErr error
				switch tc.name {
				case "interrupt in getter":
					<-paused
					if !s.InterruptTop() {
						t.Fatal("no active turn")
					}
					wantErr = mode.ErrInterrupted
				case "close in getter":
					<-paused
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					want.State, wantErr = "stopped", mode.ErrClosed
				}
				if err := <-done; !errors.Is(err, wantErr) || (wantErr == nil && (!got.ExitRequested || got.ExitCode != 7)) ||
					len(got.SourceWarnings) != tc.warnings || len(got.BackgroundSourceWarnings) != 0 {
					t.Fatalf("delivery: %+v, err=%v", got, err)
				}
				checkActivity(t, s, want)
			})
		})
	}
}

func TestBackgroundActivityInterruptAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		started := make(chan context.Context, 2)
		release := make(chan struct{})
		finish := sync.OnceFunc(func() { close(release) })
		defer finish()
		var callbacks atomic.Int32
		inputs := map[string]any{
			"work": mode.NewFunc("work", func(ctx context.Context, _ []any) (any, error) {
				started <- ctx
				<-release // simulate external work ignoring cancellation
				return "late", nil
			}),
			"mark": mode.NewSyncFunc("mark", func(context.Context, []any) (any, error) {
				callbacks.Add(1)
				return nil, nil
			}),
		}
		_, err = s.Submit(t.Context(), mode.Request{Inputs: inputs, Code: `
			const saved = inputs.work().then(inputs.mark);
			setInterval(inputs.mark, 1000);
			setTimeout(inputs.mark, 1500);
		`})
		if err != nil {
			t.Fatal(err)
		}
		older := <-started
		want := mode.BackgroundActivity{State: "running", Timers: 2, PendingCalls: 1}
		checkActivity(t, s, want)

		done := make(chan error, 1)
		go func() {
			_, err := s.Submit(t.Context(), mode.Request{Inputs: inputs, Code: `
				setInterval(inputs.mark, 10);
				await inputs.work().then(inputs.mark);
			`})
			done <- err
		}()
		current := <-started
		checkActivity(t, s, want) // live foreground work is excluded
		if !s.InterruptTop() {
			t.Fatal("foreground turn was not active")
		}
		if err := <-done; !errors.Is(err, mode.ErrInterrupted) {
			t.Fatal(err)
		}
		want.UnconfirmedCalls = 1
		checkActivity(t, s, want)
		if current.Err() == nil || older.Err() != nil {
			t.Fatalf("wrong call canceled: current=%v older=%v", current.Err(), older.Err())
		}
		time.Sleep(100 * time.Millisecond)
		checkActivity(t, s, want)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		stopped := mode.BackgroundActivity{State: "stopped", UnconfirmedCalls: 2}
		checkActivity(t, s, stopped)
		if older.Err() == nil {
			t.Fatal("background host context survived close")
		}
		finish()
		time.Sleep(2 * time.Second)
		checkActivity(t, s, stopped)
		if got := callbacks.Load(); got != 0 {
			t.Fatalf("%d callbacks after interrupt or close", got)
		}
	})
}

// A new loop job may run before Submit has received the previous outcome.
// It must already see the timer as background work and use the original inputs.
func TestBackgroundActivityImmediateAfterOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		inspect := mode.NewSyncFunc("inspect", func(context.Context, []any) (any, error) {
			a := s.BackgroundActivity()
			return []any{a.State, a.Timers}, nil
		})
		first, err := s.Submit(t.Context(), mode.Request{
			Inputs: map[string]any{"inspect": inspect, "name": "Alice"},
			Code: `
				let seen;
				setImmediate(() => {
					seen = inputs.inspect();
					console.log(inputs.name);
				});
				"committed"
			`,
		})
		if err != nil || first.Value != "committed" || len(first.Logs) != 0 {
			t.Fatalf("foreground: %+v, err=%v", first, err)
		}
		checkActivity(t, s, mode.BackgroundActivity{State: "idle"})
		next, err := s.Submit(t.Context(), mode.Request{
			Inputs: map[string]any{"name": "Bob"},
			Code:   `[...seen, inputs.name].join("|")`,
		})
		if err != nil || next.Value != "running|1|Bob" || len(next.BackgroundLogs) != 1 || next.BackgroundLogs[0].Message != "Alice" {
			t.Fatalf("immediate: %+v, err=%v", next, err)
		}
	})
}
