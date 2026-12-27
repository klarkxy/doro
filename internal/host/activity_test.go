package host

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/klarkxy/doro/mode"
)

type wrappedActivityVM struct {
	historyVM
	inner VM
}

func (v *wrappedActivityVM) UnwrapVM() VM { return v.inner }

func TestStatusNilActivityVM(t *testing.T) {
	for name, inner := range map[string]VM{
		"nil":           nil,
		"session":       (*mode.Session)(nil),
		"adapter":       (*ModeVM)(nil),
		"empty adapter": &ModeVM{},
		"wrapper":       (*wrappedActivityVM)(nil),
		"provider":      (*gatedActivityVM)(nil),
	} {
		t.Run(name, func(t *testing.T) {
			vm := newManagedVM(&wrappedActivityVM{inner: inner})
			if got := vm.backgroundActivity(); got != (mode.BackgroundActivity{State: "unknown"}) {
				t.Fatalf("unobservable VM: %+v", got)
			}
		})
	}
}

// The manager may retire this VM while a custom activity probe is blocked.
// Deliberately reuse historyVM's ID for the replacement.
type gatedActivityVM struct {
	historyVM
	beforeRead func()
	closed     bool
}

func (v *gatedActivityVM) Close() error { v.closed = true; return nil }

func (v *gatedActivityVM) BackgroundActivity() mode.BackgroundActivity {
	if v.beforeRead != nil {
		v.beforeRead()
	}
	if v.closed {
		return mode.BackgroundActivity{State: "stopped", UnconfirmedCalls: 1}
	}
	return mode.BackgroundActivity{State: "idle"}
}

func TestStatusDuringVMReplacement(t *testing.T) {
	for _, action := range []string{"archive", "reset", "reopen"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, resume := make(chan struct{}), make(chan struct{})
				first := &gatedActivityVM{beforeRead: func() {
					close(started)
					<-resume
				}}
				next := first
				m, err := NewManager(Config{DisableReaper: true, VMFactory: func(context.Context, VMSpec) (VM, error) {
					vm := next
					next = &gatedActivityVM{}
					return vm, nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer m.Close()
				key := SessionKey{Name: "probe"}
				if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); err != nil {
					t.Fatal(err)
				}
				ctrl := m.SessionControl(key)
				done := make(chan SessionStatusView, 1)
				go func() {
					st, err := ctrl.Status()
					if err != nil {
						t.Error(err)
					}
					done <- st
				}()
				<-started
				switch action {
				case "archive":
					_, err = m.Archive(t.Context(), key, ArchiveReasonManual)
				case "reset":
					_, err = m.Reset(t.Context(), key)
				case "reopen":
					if err = m.CloseSession(t.Context(), key); err == nil {
						_, err = m.Acquire(t.Context(), key, AcquireOptions{})
					}
				}
				close(resume)
				got := <-done
				if err != nil || !first.closed {
					t.Fatalf("failed to retire first VM: %v", err)
				}
				want, err := ctrl.Status()
				if err != nil || got != want {
					t.Fatalf("mixed status during %s: got %+v, want %+v, err=%v", action, got, want, err)
				}
			})
		})
	}
}

func TestStatusDuringMetadataChanges(t *testing.T) {
	vm := &gatedActivityVM{}
	m, err := NewManager(Config{DisableReaper: true, VMFactory: func(context.Context, VMSpec) (VM, error) {
		return vm, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	key := SessionKey{Name: "changing"}
	if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	// Re-enter the manager on every probe. Even an unchanged VM must not
	// pair activity with stale metadata or keep Status retrying forever.
	cwd := ""
	vm.beforeRead = func() {
		cwd += "x"
		if len(cwd) > 2 {
			t.Fatal("unbounded status retries")
		}
		if _, err := m.UpdateEnvironment(key, &cwd, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	st, err := m.SessionControl(key).Status()
	if err != nil || st.CWD != "xx" || st.BackgroundActivity != (mode.BackgroundActivity{State: "unknown"}) {
		t.Fatalf("unstable snapshot: %+v, err=%v", st, err)
	}
}

// A real mode VM has stopped by the time its cleanup runs, but the manager
// still owns the key and may not have detached the VM yet.
func TestStatusDuringSessionClose(t *testing.T) {
	for _, action := range []string{"CloseSession", "postTurnClose"} {
		t.Run(action, func(t *testing.T) {
			var ctrl *SessionControl
			key := SessionKey{Name: "closing"}
			var during SessionStatusView
			var statusErr error
			factory := ModeVMFactoryWithBuilder(func(context.Context, VMSpec) (mode.Options, func() error, error) {
				reg := mode.NewStaticRegistry(nil)
				err := reg.RegisterNative("control", ctrl.ModuleExports(mode.InputLimits{}))
				cleanup := func() error {
					during, statusErr = ctrl.Status()
					return nil
				}
				return mode.Options{Modules: reg}, cleanup, err
			})
			m := newWindowTestManager(t, Config{DisableReaper: true, VMFactory: factory})
			ctrl = m.SessionControl(key)
			if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); err != nil {
				t.Fatal(err)
			}
			var err error
			if action == "CloseSession" {
				err = m.CloseSession(t.Context(), key)
			} else {
				_, err = m.Submit(t.Context(), key, mode.Request{Code: `await require("control").close()`}, SubmitOptions{})
			}
			if err != nil {
				t.Fatal(err)
			}
			if !errors.Is(statusErr, ErrSessionNotFound) {
				t.Fatalf("status during cleanup: %+v, err=%v", during, statusErr)
			}
		})
	}
}

type cyclicActivityVM struct{ historyVM }

func (v *cyclicActivityVM) UnwrapVM() VM { return v }

func TestStatusWithoutObservableActivity(t *testing.T) {
	m, key := historyManager(t, 1)
	ctrl := m.SessionControl(key)
	check := func(state string) {
		t.Helper()
		got, err := ctrl.Status()
		if err != nil || got.BackgroundActivity != (mode.BackgroundActivity{State: state}) {
			t.Fatalf("expected %s, got %+v, err=%v", state, got, err)
		}
	}
	check("unknown") // a custom VM with no instrumentation
	if _, err := m.Archive(t.Context(), key, ArchiveReasonManual); err != nil {
		t.Fatal(err)
	}
	check("stopped") // the logical session has no attached VM
	if got := newManagedVM(&cyclicActivityVM{}).backgroundActivity(); got.State != "unknown" {
		t.Fatalf("cyclic wrapper: %+v", got)
	}
}
