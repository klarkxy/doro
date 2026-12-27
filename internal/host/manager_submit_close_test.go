package host_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

// Gate either inside Submit or in the manager's subsequent Closed check.
// Both paths let the VM close before the manager releases the busy slot.
type submitCloseVM struct {
	result                  mode.Result
	err                     error
	afterReturn             bool
	ready, canceled, closed chan struct{}
	once                    sync.Once
}

func (v *submitCloseVM) ID() string { return "submit-close" }

func (v *submitCloseVM) Submit(ctx context.Context, _ mode.Request) (mode.Result, error) {
	if !v.afterReturn {
		close(v.ready)
		<-ctx.Done()
		close(v.canceled)
		<-v.closed
	}
	return v.result, v.err
}

func (v *submitCloseVM) Closed() bool {
	if v.afterReturn {
		close(v.ready)
		<-v.closed
	}
	select {
	case <-v.closed:
		return true
	default:
		return false
	}
}

func (v *submitCloseVM) Close() error {
	v.once.Do(func() { close(v.closed) })
	return nil
}

func TestManager_SubmitCloseResult(t *testing.T) {
	canceled := &mode.Error{Status: mode.StatusCanceled, Cause: fmt.Errorf("VM stopped: %w", context.Canceled)}
	interrupted := &mode.Error{Status: mode.StatusInterrupted, Cause: context.Canceled}
	timeout := &mode.Error{Status: mode.StatusTimeout, Cause: context.DeadlineExceeded}
	custom := &mode.Error{Message: "stop", Cause: errors.New("custom VM interruption")}
	success := mode.Result{Status: mode.StatusCompleted, HasResult: true, Value: 42}
	for _, closer := range []struct {
		name  string
		err   error
		state host.SessionState
	}{
		{"CloseSession", host.ErrSessionClosed, host.StateClosed},
		{"Close", host.ErrHostClosed, host.StateArchived},
	} {
		for _, tc := range []struct {
			name                     string
			result                   mode.Result
			vmErr                    error
			afterReturn, callerFirst bool
			want                     error
		}{
			{"ResultCanceled", mode.Result{Status: mode.StatusCanceled, Error: canceled}, nil, false, false, mode.ErrCanceled},
			{"ResultInterrupted", mode.Result{Status: mode.StatusInterrupted, Error: interrupted, StatePartial: true}, nil, false, false, mode.ErrInterrupted},
			{"StatusOnly", mode.Result{Status: mode.StatusCanceled}, nil, false, false, mode.ErrCanceled},
			{"ErrorOnly", mode.Result{Error: canceled}, nil, false, false, mode.ErrCanceled},
			{"CustomCause", mode.Result{Status: mode.StatusCanceled, Error: custom}, nil, false, false, mode.ErrCanceled},
			{"ResultClosed", mode.Result{Status: mode.StatusClosed}, nil, false, false, mode.ErrClosed},
			{"CallerFirst", mode.Result{Status: mode.StatusCanceled, Error: canceled}, nil, false, true, nil},
			{"Completed", success, nil, false, false, nil},
			{"LateCloseTimeout", mode.Result{Status: mode.StatusTimeout, Error: timeout, StatePartial: true}, timeout, true, false, mode.ErrTimeout},
			{"LateCloseSuccess", success, nil, true, false, nil},
		} {
			t.Run(closer.name+"/"+tc.name, func(t *testing.T) {
				vm := &submitCloseVM{
					result: tc.result, err: tc.vmErr, afterReturn: tc.afterReturn,
					ready: make(chan struct{}), canceled: make(chan struct{}), closed: make(chan struct{}),
				}
				mgr, err := host.NewManager(host.Config{VMFactory: func(context.Context, host.VMSpec) (host.VM, error) {
					return vm, nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer mgr.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				key := host.SessionKey{Name: "review"}
				done := make(chan struct{})
				var got host.SubmitResult
				var submitErr error
				go func() {
					defer close(done)
					got, submitErr = mgr.Submit(ctx, key, mode.Request{Code: "42"}, host.SubmitOptions{})
				}()
				select {
				case <-vm.ready:
				case <-done:
					t.Fatalf("Submit missed gate: %v", submitErr)
				case <-time.After(5 * time.Second):
					t.Fatal("VM did not reach gate")
				}
				if tc.callerFirst {
					cancel()
					select {
					case <-vm.canceled:
					case <-time.After(5 * time.Second):
						t.Fatal("VM did not observe caller cancellation")
					}
				}
				if closer.err == host.ErrSessionClosed {
					err = mgr.CloseSession(t.Context(), key)
				} else {
					err = mgr.Close()
				}
				if err != nil {
					t.Fatal(err)
				}
				<-done
				if got.State != closer.state || !got.Result.SessionClosed {
					t.Errorf("unavailable window reported as reusable: state=%v closed=%v", got.State, got.Result.SessionClosed)
				}
				if got.Result.Status != tc.result.Status || got.Result.Error != tc.result.Error || got.Result.StatePartial != tc.result.StatePartial ||
					got.Result.HasResult != tc.result.HasResult || got.Result.Value != tc.result.Value || !got.CodeExecuted {
					t.Fatalf("VM outcome changed: %+v", got)
				}
				if tc.want == nil {
					if submitErr != nil {
						t.Fatalf("unexpected Go error: %v", submitErr)
					}
					return
				}
				if !errors.Is(submitErr, tc.want) || !errors.Is(submitErr, closer.err) ||
					errors.Is(submitErr, host.ErrHostClosed) == errors.Is(submitErr, host.ErrSessionClosed) ||
					errors.Is(submitErr, mode.ErrClosed) != !tc.afterReturn {
					t.Errorf("wrong cancellation or late close classification: %v", submitErr)
				}
				if original := tc.result.Error; original != nil {
					var typed *mode.Error
					if !errors.As(submitErr, &typed) || typed != original || !errors.Is(submitErr, original.Cause) || original.SessionClosed {
						t.Errorf("lost or mutated VM error: %v", submitErr)
					}
				}
			})
		}
	}
}
