package window

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

func TestWindowStatusOverlappingBootstrap(t *testing.T) {
	var attempts atomic.Int32
	started := make(chan *mode.Session)
	resume := make(chan struct{})
	w, err := New(Config{OnSessionReady: func(_ context.Context, sess *mode.Session) error {
		if attempts.Add(1) == 2 {
			started <- sess
			<-resume
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Both candidates start from generation 1. Only one may publish as 2.
	done := make(chan error, 1)
	go func() { done <- w.initStandaloneSession(true) }()
	stale := <-started
	err = w.initStandaloneSession(true)
	published := w.Session()
	close(resume)
	staleErr := <-done
	if err != nil || !errors.Is(staleErr, mode.ErrBusy) || !stale.Closed() || w.Session() != published || published.Closed() {
		t.Fatalf("overlapping reset: published err=%v, stale err=%v", err, staleErr)
	}
	got, err := published.Submit(t.Context(), mode.Request{Code: `session.status().vm_generation`})
	if err != nil || got.Value != int64(2) {
		t.Fatalf("published generation: %+v, err=%v", got, err)
	}
}

// During reset the ready hook is allowed to fail. Its JS sees the candidate
// VM, while readers of the published window keep seeing the original VM.
func TestWindowStatusFailedBootstrap(t *testing.T) {
	var w *Window
	var candidate *mode.Session
	rejected := errors.New("reject candidate")
	cfg := Config{OnSessionReady: func(ctx context.Context, sess *mode.Session) error {
		if w == nil {
			return nil
		}
		candidate = sess
		if err := sess.Bootstrap(ctx, `
			const s = session.status();
			if (s.vm_generation !== 2 || s.background_activity.state !== "idle") throw Error("wrong VM")
		`); err != nil {
			return err
		}
		st, err := w.sessionStatus()
		if err != nil || st["vm_generation"] != 1 || w.Session() == sess {
			t.Errorf("premature publication: %+v, err=%v", st, err)
		}
		return rejected
	}}
	var err error
	w, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	old := w.Session()
	if err := old.Bootstrap(t.Context(), `const timer = setInterval(() => {}, 60000)`); err != nil {
		t.Fatal(err)
	}
	if err := w.initStandaloneSession(true); !errors.Is(err, rejected) {
		t.Fatalf("reset error: %v", err)
	}
	if candidate == nil || !candidate.Closed() || w.Session() != old || old.Closed() {
		t.Fatal("failed reset must close only the candidate")
	}
	got, err := old.Submit(t.Context(), mode.Request{Code: `
		const s = session.status();
		[s.vm_generation, s.background_activity.state, s.background_activity.timers].join("|")
	`})
	if err != nil || got.Value != "1|running|1" {
		t.Fatalf("original VM after failed reset: %+v, err=%v", got, err)
	}
}

func TestWindowBackgroundActivity(t *testing.T) {
	for _, kind := range []string{"standalone", "bridge"} {
		t.Run(kind, func(t *testing.T) {
			cfg := Config{OnSessionReady: func(ctx context.Context, sess *mode.Session) error {
				return sess.Bootstrap(ctx, `globalThis.atReady = session.status()`)
			}}
			if kind == "bridge" {
				key := host.SessionKey{Name: "status"}
				bridge := NewHostBridgeWithConfig(HostBridgeConfig{
					Key: key,
					BuildModeOptions: func(_ context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
						reg := mode.NewStaticRegistry(nil)
						err := reg.RegisterNative("generation"+strconv.Itoa(spec.VMGeneration), map[string]any{})
						return mode.Options{Modules: reg}, nil, err
					},
				})
				mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: bridge.VMFactory()})
				if err != nil {
					t.Fatal(err)
				}
				defer mgr.Close()
				if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
					t.Fatal(err)
				}
				cfg.HostBridge, cfg.HostSessionControl = bridge, mgr.SessionControl(key)
			}
			w, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			run := func(code string) any {
				t.Helper()
				var got any
				_, err := w.Submit(t.Context(), console.SubmitRequest{Actor: "user", Code: code}, func(ev console.WindowEvent) error {
					if ev.Type == console.EventToolCallResult && ev.ToolResult != nil {
						got = ev.ToolResult.Result
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			const readReady = `
				[atReady.session_id === session.status().session_id, atReady.vm_generation,
				 atReady.state, atReady.background_activity.state, atReady.background_activity.timers].join("|")
			`
			if got := run(readReady); got != "true|1|hot|idle|0" {
				t.Errorf("initial bootstrap: %v", got)
			}
			run(`const interval = setInterval(() => {}, 60000)`)
			if got := run(`const a = session.status().background_activity;
				[a.state, a.timers, a.pending_calls, a.unconfirmed_calls].join("|")`); got != "running|1|0|0" {
				t.Fatalf("background interval: %v", got)
			}
			if got := run(`clearInterval(interval); session.status().background_activity.state`); got != "idle" {
				t.Fatalf("after clear: %v", got)
			}
			run(`const priorTimer = setInterval(() => {}, 60000)`)
			run(`session.reset()`)
			if got := run(readReady); got != "true|2|hot|idle|0" {
				t.Errorf("reset bootstrap: %v", got)
			}
			if kind == "bridge" {
				if got := run(`atReady.modules.join("|")`); got != "generation2" {
					t.Errorf("reset bootstrap modules: %v", got)
				}
			}
		})
	}
}
