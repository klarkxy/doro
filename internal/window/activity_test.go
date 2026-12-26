package window

import (
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

func TestWindowBackgroundActivity(t *testing.T) {
	for _, kind := range []string{"standalone", "bridge"} {
		t.Run(kind, func(t *testing.T) {
			cfg := Config{}
			if kind == "bridge" {
				key := host.SessionKey{Name: "status"}
				bridge := NewHostBridge(key, mode.Options{})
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
				_, err := w.Submit(t.Context(), tui.SubmitRequest{Actor: "user", Code: code}, func(ev tui.WindowEvent) error {
					if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
						got = ev.ToolResult.Result
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			run(`const interval = setInterval(() => {}, 60000)`)
			if got := run(`const a = session.status().background_activity;
				[a.state, a.timers, a.pending_calls, a.unconfirmed_calls].join("|")`); got != "running|1|0|0" {
				t.Fatalf("background interval: %v", got)
			}
			if got := run(`clearInterval(interval); session.status().background_activity.state`); got != "idle" {
				t.Fatalf("after clear: %v", got)
			}
		})
	}
}
