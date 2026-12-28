package mcpserver

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestServer_TimeoutOverridesSoftInterruptAndStuckRebuild(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("probe", map[string]any{
		"hang": mode.NewSyncFunc("probe.hang", func(context.Context, []any) (any, error) {
			close(started)
			defer close(finished)
			<-release
			return "late", nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	// Verify server defaults: 120s timeout and 32 KiB log budget (#92).
	defaultSrv, err := New(Config{TrustMode: true})
	if err != nil {
		t.Fatalf("New default: %v", err)
	}
	defer defaultSrv.Close()
	if defaultSrv.defaultTimeout != 120*time.Second {
		t.Fatalf("defaultTimeout = %v, want 120s", defaultSrv.defaultTimeout)
	}
	if defaultSrv.modeOpts.MaxLogBytes != 32*1024 {
		t.Fatalf("default MaxLogBytes = %d, want 32768", defaultSrv.modeOpts.MaxLogBytes)
	}

	// Verify NoTimeout (--timeout 0) disables default timeout.
	srv, err := New(Config{
		TrustMode:      true,
		Modules:        reg,
		NoTimeout:      true,
		InterruptGrace: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New NoTimeout: %v", err)
	}
	defer srv.Close()
	if srv.defaultTimeout != 0 {
		t.Fatalf("NoTimeout server defaultTimeout = %v, want 0", srv.defaultTimeout)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t1, t2 := mcp.NewInMemoryTransports()
	srvErr := make(chan error, 1)
	go func() { srvErr <- srv.ServeTransport(ctx, t1) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	cs, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer cs.Close()

	// 1. Seed named session with NoTimeout active.
	rSeed, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "work",
			"code":    `const kept = "alive"; kept`,
		},
	})
	if err != nil || rSeed.IsError {
		t.Fatalf("seed failed: res=%+v err=%v", rSeed, err)
	}
	outSeed := decodeRunCodeOutput(t, rSeed)

	// 2. Per-call timeout_ms override soft-interrupts infinite loop while preserving session & vars!
	rShort, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session":    "work",
			"timeout_ms": 50,
			"code":       `while (true) {}`,
		},
	})
	if err != nil || !rShort.IsError {
		t.Fatalf("timeout_ms=50 should fail with IsError:true: res=%+v err=%v", rShort, err)
	}
	outShort := decodeRunCodeOutput(t, rShort)
	if outShort.Status != "timeout" || outShort.SessionClosed || !outShort.StatePartial || outShort.SessionID != outSeed.SessionID {
		t.Fatalf("soft timeout_ms output mismatch: %+v", outShort)
	}

	// 3. Per-call timeout_ms=0 runs without timeout and sees preserved variable `kept`.
	rZero, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session":    "work",
			"timeout_ms": 0,
			"code":       `await new Promise(r => setTimeout(() => r(kept), 60))`,
		},
	})
	if err != nil || rZero.IsError {
		t.Fatalf("timeout_ms=0 call failed: res=%+v err=%v", rZero, err)
	}
	outZero := decodeRunCodeOutput(t, rZero)
	if outZero.Result != "alive" || outZero.SessionID != outSeed.SessionID {
		t.Fatalf("timeout_ms=0 result mismatch: %+v", outZero)
	}

	// 3b. Overflowing timeout_ms (math.MaxInt64) is rejected cleanly as invalid_input instead of wrapping negative.
	rHuge, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session":    "work",
			"timeout_ms": math.MaxInt64,
			"code":       `1 + 1`,
		},
	})
	if err != nil || !rHuge.IsError {
		t.Fatalf("overflowing timeout_ms should fail with IsError:true: res=%+v err=%v", rHuge, err)
	}
	outHuge := decodeRunCodeOutput(t, rHuge)
	if outHuge.Status != string(mode.StatusInvalidInput) {
		t.Fatalf("overflowing timeout_ms status = %q, want invalid_input", outHuge.Status)
	}

	// 4. Stuck sync host call exceeding grace destroys named session (both on cancel and timeout);
	// next call rebuilds with SessionRebuilt: true and accurate notice!
	rStuck, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session":    "work",
			"timeout_ms": 150,
			"code":       `require("probe").hang()`,
		},
	})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("probe.hang was never entered")
	}
	if err != nil || !rStuck.IsError {
		t.Fatalf("stuck call should fail with IsError:true: res=%+v err=%v", rStuck, err)
	}
	outStuck := decodeRunCodeOutput(t, rStuck)
	if outStuck.Status != "timeout" || !outStuck.SessionClosed {
		t.Fatalf("stuck call should destroy session: %+v", outStuck)
	}
	if srv.ActiveSessions() != 0 {
		t.Fatalf("destroyed session should be evicted, got ActiveSessions=%d", srv.ActiveSessions())
	}

	rRebuilt, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "work",
			"code":    `[typeof kept, 21 * 2]`,
		},
	})
	if err != nil || rRebuilt.IsError {
		t.Fatalf("rebuild call failed: res=%+v err=%v", rRebuilt, err)
	}
	outRebuilt := decodeRunCodeOutput(t, rRebuilt)
	if !outRebuilt.SessionRebuilt || outRebuilt.SessionID == outSeed.SessionID ||
		!strings.Contains(strings.ToLower(outRebuilt.Notice), "lost") ||
		!reflect.DeepEqual(outRebuilt.Result, []any{"undefined", float64(42)}) {
		t.Fatalf("rebuild output mismatch: %+v", outRebuilt)
	}

	close(release)
	<-finished
	_ = cs.Close()
	err = <-srvErr
	_ = err
}

func TestMCPWindowResetAfterHardTimeout(t *testing.T) {
	release := make(chan struct{})
	reg := mode.NewStaticRegistry(nil)
	err := reg.RegisterNative("probe", map[string]any{"block": mode.NewSyncFunc("probe.block", func(context.Context, []any) (any, error) { <-release; return nil, nil })})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{TrustMode: true, Modules: reg, DisableArchive: true, InterruptGrace: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	defer cleanup()
	defer close(release)
	c := windowClient{srv, cs, cleanup}
	seed := c.run(t, "reset-hard", "const beforeReset=1")
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
		"session": "reset-hard", "timeout_ms": 250, "code": `await session.reset(); require("probe").block()`,
	}})
	if err != nil || !res.IsError {
		t.Fatalf("expected hard timeout: %v %v", res, err)
	}
	out := decodeRunCodeOutput(t, res)
	if out.Status != "timeout" || !out.SessionRebuilt || out.SessionClosed || out.VMGeneration != seed.VMGeneration+1 || out.SessionID != seed.SessionID {
		t.Errorf("conflicting receipt: %+v", out)
	}
	c.want(t, seed.SessionID, "typeof beforeReset", "undefined")
}
