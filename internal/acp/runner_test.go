package acp

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

// Delay the host receipt until after Close, without changing the VM result.
type closingRunnerVM struct {
	host.VM
	finished chan mode.Result
	resume   func()
	wait     chan struct{}
}

func (v *closingRunnerVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	res, err := v.VM.Submit(ctx, req)
	v.finished <- res
	<-v.wait
	return res, err
}

func (v *closingRunnerVM) Close() error {
	defer v.resume()
	return v.VM.Close()
}

func TestHostSessionRunner_CloseAfterSoftInterrupt(t *testing.T) {
	for _, closer := range []string{"manager", "session"} {
		for _, status := range []mode.Status{mode.StatusInterrupted, mode.StatusTimeout} {
			t.Run(closer+"/"+string(status), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				reg := mode.NewStaticRegistry(nil)
				if err := reg.RegisterNative("probe", map[string]any{
					"cancel": mode.NewSyncFunc("probe.cancel", func(context.Context, []any) (any, error) { cancel(); return nil, nil }),
				}); err != nil {
					t.Fatal(err)
				}
				wait := make(chan struct{})
				resume := sync.OnceFunc(func() { close(wait) })
				finished := make(chan mode.Result, 1)
				factory := host.ModeVMFactory(mode.Options{Modules: reg})
				mgr, err := host.NewManager(host.Config{VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
					vm, err := factory(ctx, spec)
					if err != nil {
						return nil, err
					}
					return &closingRunnerVM{vm, finished, resume, wait}, nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				defer mgr.Close()
				defer resume()
				key := host.SessionKey{Name: "soft"}
				runner := newHostSessionRunner(mgr, key, t.TempDir(), nil)
				req := agent.ExecRequest{Code: "require('probe').cancel(); while(true){}"}
				if status == mode.StatusTimeout {
					req = agent.ExecRequest{Code: "while(true){}", Timeout: 100 * time.Millisecond}
				}
				done := make(chan agent.ExecResult, 1)
				go func() { out, _ := runner.Execute(ctx, req); done <- out }()
				select {
				case res := <-finished:
					if res.Status != status || res.SessionClosed || res.Error == nil || res.Error.SessionClosed {
						t.Fatalf("expected soft interruption: %+v", res)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("VM did not stop")
				}
				if closer == "manager" {
					err = mgr.Close()
				} else {
					err = mgr.CloseSession(t.Context(), key)
				}
				if err != nil {
					t.Fatal(err)
				}
				out := <-done
				if !out.SessionClosed || out.Index != 0 || out.Status != string(status) || !strings.Contains(out.Notice, "closed") ||
					strings.Contains(out.Notice, "grace") || strings.Contains(out.Notice, "preserved") {
					t.Fatalf("unexpected late close receipt: %+v", out)
				}
			})
		}
	}
}

func TestHostSessionRunner_ReportsRealGraceExpiry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release, finished := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"stall": mode.NewSyncFunc("probe.stall", func(context.Context, []any) (any, error) {
			defer close(finished)
			cancel()
			<-release
			return nil, nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	mgr, err := host.NewManager(host.Config{ModeOptions: mode.Options{Modules: reg, InterruptGrace: 60 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	runner := newHostSessionRunner(mgr, host.SessionKey{Name: "stuck"}, t.TempDir(), nil)
	out, err := runner.Execute(ctx, agent.ExecRequest{Code: "require('probe').stall()"})
	unblock()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled function did not exit")
	}
	if err == nil || !out.SessionClosed || out.Status != string(mode.StatusCanceled) || !strings.Contains(out.Notice, "grace") {
		t.Fatalf("lost real grace expiry: %+v %v", out, err)
	}
}

func TestHostSessionRunner_PostTurnResetClearsIndexAndMarksRebuilt(t *testing.T) {
	ctx := context.Background()
	key := host.SessionKey{Namespace: "acp", Name: "reset-test"}

	var mgr *host.Manager
	var err error
	mgr, err = host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory: func(vmCtx context.Context, spec host.VMSpec) (host.VM, error) {
			reg := mode.NewStaticRegistry(nil)
			if err := reg.RegisterNative("session", host.SessionModuleExports(mgr, spec.Key)); err != nil {
				return nil, err
			}
			sess, err := mode.New(mode.Options{
				Modules:        reg,
				MaxResultBytes: 64,
			})
			if err != nil {
				return nil, err
			}
			return host.NewModeVM(sess), nil
		},
	})
	if err != nil {
		t.Fatalf("host.NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	if _, err := mgr.Acquire(ctx, key, host.AcquireOptions{CWD: t.TempDir()}); err != nil {
		t.Fatalf("mgr.Acquire: %v", err)
	}

	runner := newHostSessionRunner(mgr, key, t.TempDir(), nil)

	// Turn 1: normal hot turn -> Index=1, VMGeneration=1, SessionRebuilt=false.
	r1, err := runner.Execute(ctx, agent.ExecRequest{
		CallID:   "c1",
		ToolName: agent.DefaultToolName,
		Code:     "'a'.repeat(200)",
	})
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	if r1.Index != 1 || r1.VMGeneration != 1 || r1.SessionRebuilt || !r1.Truncated {
		t.Fatalf("turn 1 unexpected result: %+v", r1)
	}

	// Turn 2: triggers post-turn session.reset() while returning oversized value.
	// Manager rebuilds VM to gen 2; runner MUST report SessionRebuilt=true and Index=0
	// so loop guard never suggests slicing old _2 in the fresh gen-2 VM.
	r2, err := runner.Execute(ctx, agent.ExecRequest{
		CallID:   "c2",
		ToolName: agent.DefaultToolName,
		Code:     "await require('session').reset(); 'b'.repeat(200)",
	})
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	if !r2.SessionRebuilt || r2.Index != 0 || r2.VMGeneration != 2 {
		t.Fatalf("turn 2 after post-turn reset unexpected result: %+v", r2)
	}

	// Turn 3: executes on fresh gen-2 VM -> Index=1, VMGeneration=2, SessionRebuilt=false.
	r3, err := runner.Execute(ctx, agent.ExecRequest{
		CallID:   "c3",
		ToolName: agent.DefaultToolName,
		Code:     "42",
	})
	if err != nil {
		t.Fatalf("turn 3 failed: %v", err)
	}
	if r3.Index != 1 || r3.VMGeneration != 2 || r3.SessionRebuilt {
		t.Fatalf("turn 3 unexpected result: %+v", r3)
	}

	// Pre-execution cancel must NOT misreport SessionRebuilt=true or "variables were cleared".
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	rCancel, cancelErr := runner.Execute(canceledCtx, agent.ExecRequest{
		CallID:   "c4",
		ToolName: agent.DefaultToolName,
		Code:     "42",
	})
	if cancelErr == nil {
		t.Fatalf("expected error on pre-canceled Submit, got res=%+v", rCancel)
	}
	if rCancel.SessionRebuilt || rCancel.SessionClosed || rCancel.VMGeneration != 2 {
		t.Fatalf("pre-exec cancel must preserve live VM state without false rebuild: %+v", rCancel)
	}
}

func TestHostSessionRunner_ArchivedAfterFailedResetDoesNotReportSessionClosed(t *testing.T) {
	ctx := context.Background()
	key := host.SessionKey{Namespace: "acp", Name: "archive-test"}

	var mgr *host.Manager
	var err error
	builds := 0
	mgr, err = host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory: func(vmCtx context.Context, spec host.VMSpec) (host.VM, error) {
			builds++
			if builds > 1 {
				return nil, context.DeadlineExceeded
			}
			reg := mode.NewStaticRegistry(nil)
			if err := reg.RegisterNative("session", host.SessionModuleExports(mgr, spec.Key)); err != nil {
				return nil, err
			}
			sess, err := mode.New(mode.Options{Modules: reg, MaxResultBytes: 64})
			if err != nil {
				return nil, err
			}
			return host.NewModeVM(sess), nil
		},
	})
	if err != nil {
		t.Fatalf("host.NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	if _, err := mgr.Acquire(ctx, key, host.AcquireOptions{CWD: t.TempDir()}); err != nil {
		t.Fatalf("mgr.Acquire: %v", err)
	}
	runner := newHostSessionRunner(mgr, key, t.TempDir(), nil)

	res, _ := runner.Execute(ctx, agent.ExecRequest{
		CallID:   "r-fail",
		ToolName: agent.DefaultToolName,
		Code:     "await require('session').reset(); 'x'.repeat(200)",
	})
	if res.SessionClosed {
		t.Fatalf("recoverable Archived state after failed reset must not set SessionClosed=true: %+v", res)
	}
	if res.Index != 0 {
		t.Fatalf("Archived state must clear Index to 0 so _n is never suggested: %+v", res)
	}
}

func TestHostSessionRunnerSourceWarnings(t *testing.T) {
	key := host.SessionKey{Namespace: "acp", Name: "coverage"}
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("fixture", map[string]any{
		"page": mode.NewFunc("page", func(context.Context, []any) (any, error) {
			return mode.HostResult{Value: []any{"first"}, SourceWarning: &mode.SourceWarning{
				Source: "fs.glob", Reason: "maxPatterns", Hint: "Narrow the pattern.",
			}}, nil
		}),
	}); err != nil {
		t.Fatal(err)
	}
	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory: func(context.Context, host.VMSpec) (host.VM, error) {
			sess, err := mode.New(mode.Options{Modules: reg})
			if err != nil {
				return nil, err
			}
			return host.NewModeVM(sess), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	runner := newHostSessionRunner(mgr, key, t.TempDir(), nil)
	for _, failed := range []bool{false, true} {
		code := `const page = await require("fixture").page(); return page.length`
		if failed {
			code = `await require("fixture").page(); throw Error("after page")`
		}
		got, err := runner.Execute(t.Context(), agent.ExecRequest{Code: code, ToolName: agent.DefaultToolName, CallID: "test"})
		if (err != nil) != failed || (got.Error != nil) != failed || !got.SourceTruncated || got.Truncated ||
			!strings.Contains(got.Notice, "fs.glob coverage is uncertain") || !strings.Contains(got.Notice, "Narrow the pattern.") {
			t.Fatalf("failed=%v: %+v, %v", failed, got, err)
		}
	}
}
