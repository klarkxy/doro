package host_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

func TestManager_BusyTurnCanceledBeforeVMClose(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"CloseSession", host.ErrSessionClosed},
		{"Close", host.ErrHostClosed},
		{"CallerCancel", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, done := make(chan struct{}), make(chan struct{})
			reg := mode.NewStaticRegistry(nil)
			if err := reg.RegisterNative("gate", map[string]any{
				"enter": mode.NewSyncFunc("gate.enter", func(context.Context, []any) (any, error) {
					close(entered)
					return nil, nil
				}),
			}); err != nil {
				t.Fatal(err)
			}
			factory := host.ModeVMFactory(mode.Options{Modules: reg})
			mgr, err := host.NewManager(host.Config{VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
				vm, err := factory(ctx, spec)
				if err != nil {
					return nil, err
				}
				// Let the real VM report cancellation before it sees Close.
				return &trackingVM{inner: vm, onClose: func() {
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("Submit did not drain on cancellation")
					}
				}}, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			key := host.SessionKey{Name: "busy"}
			var got host.SubmitResult
			var submitErr error
			go func() {
				defer close(done)
				got, submitErr = mgr.Submit(ctx, key, mode.Request{Code: `require("gate").enter(); while (true) {}`}, host.SubmitOptions{})
			}()
			select {
			case <-entered:
			case <-done:
				t.Fatalf("Submit returned before entering the gate: %v", submitErr)
			}
			switch tc.want {
			case host.ErrSessionClosed:
				err = mgr.CloseSession(t.Context(), key)
			case host.ErrHostClosed:
				err = mgr.Close()
			default:
				cancel()
			}
			if err != nil {
				t.Fatal(err)
			}
			<-done

			for _, want := range []error{mode.ErrInterrupted, mode.ErrCanceled, context.Canceled} {
				if !errors.Is(submitErr, want) {
					t.Errorf("Submit error %v lost %v", submitErr, want)
				}
			}
			var vmErr *mode.Error
			if !errors.As(submitErr, &vmErr) || vmErr != got.Result.Error || got.Result.Status != mode.StatusInterrupted || !got.Result.StatePartial {
				t.Errorf("lost original interruption: result=%+v err=%v", got.Result, submitErr)
			}
			for _, closed := range []error{host.ErrSessionClosed, host.ErrHostClosed, mode.ErrClosed} {
				want := tc.want == closed || (tc.want != nil && closed == mode.ErrClosed)
				if errors.Is(submitErr, closed) != want {
					t.Errorf("errors.Is(%v, %v) = %t, want %t", submitErr, closed, !want, want)
				}
			}
		})
	}
}

// Hold the VM response until Close has started and any late caller cancellation has fired.
type gatedCancelVM struct {
	ctxOnlyVM
	observed  chan struct{}
	release   chan struct{}
	cancelErr error
	cause     error
}

func (v *gatedCancelVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	res, err := v.ctxOnlyVM.Submit(ctx, req)
	v.cause = context.Cause(ctx)
	close(v.observed)
	<-v.release
	if v.cancelErr != nil {
		return res, v.cancelErr
	}
	return res, err
}

func submitAtCancelGate(t *testing.T, closeErr, callerCause, vmErr error) (submitErr, cause error) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	vm := &gatedCancelVM{
		ctxOnlyVM: ctxOnlyVM{id: "gated", entered: make(chan struct{})},
		observed:  make(chan struct{}),
		release:   make(chan struct{}),
		cancelErr: vmErr,
	}
	vm.closeFn = func() error {
		defer close(vm.release)
		select {
		case <-vm.observed:
			if vmErr == nil {
				// Cancel late, while Submit is still at the gate.
				cancel(context.Canceled)
			}
			return nil
		case <-time.After(5 * time.Second):
			cancel(nil)
			return errors.New("VM did not observe cancellation before Close")
		}
	}
	mgr, err := host.NewManager(host.Config{VMFactory: func(context.Context, host.VMSpec) (host.VM, error) {
		return vm, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	key := host.SessionKey{Name: "busy"}
	done := make(chan error, 1)
	go func() {
		_, err := mgr.Submit(ctx, key, mode.Request{Code: "1"}, host.SubmitOptions{})
		done <- err
	}()
	select {
	case <-vm.entered:
	case err := <-done:
		t.Fatalf("Submit returned before entering VM: %v", err)
	}
	if callerCause != nil {
		cancel(callerCause)
		select {
		case <-vm.observed:
		case <-time.After(5 * time.Second):
			t.Fatal("VM did not observe caller cancellation")
		}
	}
	if closeErr == host.ErrSessionClosed {
		err = mgr.CloseSession(t.Context(), key)
	} else {
		err = mgr.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	submitErr = <-done
	return submitErr, vm.cause
}

func TestManager_BusyTurnFirstCancellation(t *testing.T) {
	stopped := errors.New("evaluation aborted")
	custom := fmt.Errorf("custom VM: %w", stopped)
	for _, tc := range []struct {
		name        string
		closeErr    error
		callerCause error
		vmErr       error
	}{
		{"CloseSessionThenCaller", host.ErrSessionClosed, nil, nil},
		{"CloseThenCaller", host.ErrHostClosed, nil, nil},
		{"CallerThenCloseSession", host.ErrSessionClosed, host.ErrSessionClosed, nil},
		{"CallerThenClose", host.ErrHostClosed, host.ErrHostClosed, nil},
		{"CustomCloseSession", host.ErrSessionClosed, nil, custom},
		{"CustomClose", host.ErrHostClosed, nil, custom},
		{"CustomCallerThenCloseSession", host.ErrSessionClosed, host.ErrSessionClosed, custom},
		{"CustomCallerThenClose", host.ErrHostClosed, host.ErrHostClosed, custom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			submitErr, _ := submitAtCancelGate(t, tc.closeErr, tc.callerCause, tc.vmErr)
			if tc.vmErr == nil {
				if !errors.Is(submitErr, context.Canceled) {
					t.Errorf("Submit lost VM cancellation: %v", submitErr)
				}
			} else if !errors.Is(submitErr, custom) || !errors.Is(submitErr, stopped) {
				t.Errorf("Submit lost custom VM error chain: %v", submitErr)
			}
			for _, closed := range []error{host.ErrSessionClosed, host.ErrHostClosed, mode.ErrClosed} {
				want := tc.callerCause == nil && (closed == tc.closeErr || closed == mode.ErrClosed)
				if errors.Is(submitErr, closed) != want {
					t.Errorf("errors.Is(%v, %v) = %t, want %t", submitErr, closed, !want, want)
				}
			}
		})
	}

	t.Run("ForwardedCloseCause", func(t *testing.T) {
		// A caller may pass on a cancellation cause from another turn.
		_, cause := submitAtCancelGate(t, host.ErrSessionClosed, nil, custom)
		if !errors.Is(cause, context.Canceled) {
			t.Fatalf("VM cancellation cause = %v, want context.Canceled", cause)
		}
		err, _ := submitAtCancelGate(t, host.ErrHostClosed, cause, custom)
		if err != custom {
			t.Fatalf("forwarded caller cancellation reclassified as a local close: %v", err)
		}
	})
}
