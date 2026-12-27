package host

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

type timerCloseVM struct {
	VM
	arm     chan struct{}
	changed chan struct{}
	fail    bool
}

func (v *timerCloseVM) Close() error {
	if v.arm != nil {
		close(v.arm)
		v.arm = nil
		select {
		case <-v.changed:
		case <-time.After(5 * time.Second):
			return errors.New("timer did not run during Close")
		}
		if v.fail {
			return errStillLive
		}
	}
	return v.VM.Close()
}

func TestWindowTimerDuringClose(t *testing.T) {
	for _, op := range []string{"archive", "reset", "close"} {
		for _, outcome := range []string{"live", "released"} {
			t.Run(op+"/"+outcome, func(t *testing.T) {
				root := windowFixtureRoot(t)
				key := SessionKey{Name: "timer"}
				armed, changed := make(chan struct{}), make(chan struct{})
				factory := PresetVMFactory(PresetVMConfig{
					Registry: preset.DefaultRegistry(), Presets: []string{"coding"}, TrustMode: true,
					SharedNativeModules: map[string]map[string]any{
						"probe": {
							"ready": mode.NewSyncFunc("probe.ready", func(context.Context, []any) (any, error) {
								select {
								case <-armed:
									return true, nil
								default:
									return false, nil
								}
							}),
							"changed": mode.NewSyncFunc("probe.changed", func(context.Context, []any) (any, error) {
								close(changed)
								return nil, nil
							}),
						},
					},
				})
				fail := outcome == "live"
				m := newWindowTestManager(t, Config{VMFactory: func(ctx context.Context, spec VMSpec) (VM, error) {
					vm, err := factory(ctx, spec)
					if err != nil || spec.VMGeneration != 1 {
						return vm, err
					}
					return &timerCloseVM{vm, armed, changed, fail}, nil
				}})
				first, err := m.Submit(t.Context(), key, mode.Request{Code: `
					const coding = require("coding"), probe = require("probe"), env = require("process").env
					env.DORO_DROP = "before"
					const tick = setInterval(() => {
						if (!probe.ready()) return
						clearInterval(tick)
						coding.cd("sub")
						env.DORO_TIMER = "after"
						delete env.DORO_DROP
						probe.changed()
					}, 5)
				`}, SubmitOptions{CWD: root})
				if err != nil {
					t.Fatal(err)
				}
				var reset SessionSnapshot
				switch op {
				case "archive":
					_, err = m.Archive(t.Context(), key, ArchiveReasonManual)
				case "reset":
					reset, err = m.Reset(t.Context(), key)
				case "close":
					err = m.CloseSession(t.Context(), key)
				}
				if fail {
					if !errors.Is(err, errStillLive) {
						t.Fatalf("expected live VM: %v", err)
					}
					snap, ok := m.Get(key)
					if !ok || snap.State != StateHot || snap.VMID != first.VMID || snap.CWD != filepath.Join(root, "sub") ||
						snap.Env["DORO_TIMER"] != "after" || !slices.Contains(snap.UnsetEnv, "DORO_DROP") {
						t.Fatalf("timer state lost: %+v", snap)
					}
					if op == "reset" {
						if reset.CWD != snap.CWD || reset.Env["DORO_TIMER"] != "after" {
							t.Fatalf("stale reset receipt: %+v", reset)
						}
						_, err = m.Reset(t.Context(), key)
					} else {
						_, err = m.Archive(t.Context(), key, ArchiveReasonManual)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				if op == "close" && !fail {
					if _, ok := m.Get(key); ok {
						t.Fatal("terminal session still visible")
					}
					return
				}
				want := filepath.ToSlash(root) + "||before"
				if fail {
					want = filepath.ToSlash(filepath.Join(root, "sub")) + "|after|"
				}
				next, err := m.Submit(t.Context(), key, mode.Request{Code: `[require("coding").pwd(),require("process").env.DORO_TIMER,require("process").env.DORO_DROP].join("|")`}, SubmitOptions{})
				if err != nil || next.VMGeneration != 2 || next.Result.Value != want {
					t.Fatalf("next window: got %+v err=%v want=%q", next, err, want)
				}
			})
		}
	}
}
