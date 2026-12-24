package acp

import (
	"context"
	"testing"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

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
}
