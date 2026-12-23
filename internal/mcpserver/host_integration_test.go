package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPToolDescription_DynamicPresetsModulesAndDownstreamMCP(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("fs", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("exec", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("coding", map[string]any{}); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Config{
		TrustMode:       true,
		Presets:         []string{"coding"},
		MCPServerNames:  []string{"github", "linear"},
		Modules:         reg,
		HasLocalModules: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	listRes, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listRes.Tools) != 1 || listRes.Tools[0].Name != RunCodeToolName {
		t.Fatalf("unexpected tools: %+v", listRes.Tools)
	}
	desc := listRes.Tools[0].Description
	inst := cs.InitializeResult().Instructions

	for _, want := range []string{
		"presets (coding)",
		"mounted modules (coding, exec, fs)",
		"downstream MCP servers (github, linear)",
		"local virtual modules",
		`session: "new"`,
		"session.archive()",
		"session.restore()",
		"session.reset()",
		"session.close()",
		"help()",
		"require.available()",
		"subagent",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("tool description missing %q:\n%s", want, desc)
		}
	}
	if !strings.Contains(inst, "presets (coding)") || !strings.Contains(inst, "Subagent orchestration is intentionally disabled") {
		t.Errorf("server instructions missing capability or subagent policy: %q", inst)
	}
}

func TestServer_24ConcurrentSwarmSessionsAndNewAllocation(t *testing.T) {
	srv, err := New(Config{
		TrustMode: true,
		MaxHotVMs: DefaultMaxHotVMs, // 64
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs, spyStdout, cleanup := connectTestClient(t, srv)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const workers = 24
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		allocated = make(map[string]bool, workers)
		errs      = make(chan error, workers)
	)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			// Turn 1: pass session:"new" to allocate a collision-free swarm session name.
			r1, err := cs.CallTool(ctx, &mcp.CallToolParams{
				Name: RunCodeToolName,
				Arguments: map[string]any{
					"session": "new",
					"code":    fmt.Sprintf("let v = %d; v", idx*100),
				},
			})
			if err != nil || r1.IsError {
				errs <- fmt.Errorf("worker %d turn 1 failed: res=%+v err=%v", idx, r1, err)
				return
			}
			out1 := decodeRunCodeOutput(t, r1)
			if out1.Session == "" || out1.Session == "new" {
				errs <- fmt.Errorf("worker %d did not receive unique allocated session name: %+v", idx, out1)
				return
			}
			mu.Lock()
			if allocated[out1.Session] {
				mu.Unlock()
				errs <- fmt.Errorf("duplicate allocated session name %q", out1.Session)
				return
			}
			allocated[out1.Session] = true
			mu.Unlock()

			// Turn 2: continue on returned session name and verify state persisted.
			r2, err := cs.CallTool(ctx, &mcp.CallToolParams{
				Name: RunCodeToolName,
				Arguments: map[string]any{
					"session": out1.Session,
					"code":    "v + 7",
				},
			})
			if err != nil || r2.IsError {
				errs <- fmt.Errorf("worker %d turn 2 failed: res=%+v err=%v", idx, r2, err)
				return
			}
			out2 := decodeRunCodeOutput(t, r2)
			if out2.SessionID != out1.SessionID || out2.Result != float64(idx*100+7) {
				errs <- fmt.Errorf("worker %d turn 2 mismatch: %+v vs %+v", idx, out2, out1)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if srv.ActiveSessions() != workers {
		t.Fatalf("ActiveSessions = %d, want %d", srv.ActiveSessions(), workers)
	}
	spyStdout.assertAllLinesValidJSONRPC(t)
}

func TestServer_TwoBeatArchiveWakeCrossRestartAndInWindowSessionControl(t *testing.T) {
	archiveDir := t.TempDir()
	workDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// --- Server 1: create named session, run turn, then shut down (auto-archives to disk) ---
	srv1, err := New(Config{
		TrustMode:  true,
		WorkDirs:   []string{workDir},
		ArchiveDir: archiveDir,
		MaxHotVMs:  4,
	})
	if err != nil {
		t.Fatalf("New srv1: %v", err)
	}
	cs1, _, cleanup1 := connectTestClient(t, srv1)

	rSeed, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "pr-87",
			"code":    `const seedVal = 99; seedVal`,
		},
	})
	if err != nil || rSeed.IsError {
		t.Fatalf("seed failed: res=%+v err=%v", rSeed, err)
	}
	outSeed := decodeRunCodeOutput(t, rSeed)
	if outSeed.VMGeneration != 1 || outSeed.SessionID == "" {
		t.Fatalf("unexpected seed output: %+v", outSeed)
	}

	// Shut down server 1 cleanly -> persists "pr-87" to archiveDir.
	cleanup1()

	// --- Server 2: restart pointing at same ArchiveDir & WorkDirs ---
	srv2, err := New(Config{
		TrustMode:  true,
		WorkDirs:   []string{workDir},
		ArchiveDir: archiveDir,
		MaxHotVMs:  4,
	})
	if err != nil {
		t.Fatalf("New srv2: %v", err)
	}
	cs2, _, cleanup2 := connectTestClient(t, srv2)
	defer cleanup2()

	// Beat 1: hitting archived session MUST NOT execute code, returns non-error status "session_archived",
	// preserves logical SessionID, and increments VMGeneration to 2!
	rBeat1, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "pr-87",
			"code":    `throw new Error("must-not-execute-on-beat-1")`,
		},
	})
	if err != nil || rBeat1.IsError {
		t.Fatalf("beat 1 should be non-error warning receipt: res=%+v err=%v", rBeat1, err)
	}
	outBeat1 := decodeRunCodeOutput(t, rBeat1)
	if outBeat1.Status != "session_archived" || outBeat1.SessionID != outSeed.SessionID || outBeat1.VMGeneration != 2 || !strings.Contains(outBeat1.Notice, "archived") {
		t.Fatalf("beat 1 mismatch: %+v", outBeat1)
	}

	// Beat 2: executes directly under same SessionID; exercises require("session").archive()/history()/status().
	rBeat2, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "pr-87",
			"code": `
				const s = require("session");
				const arch = await s.archive();
				const hist = await s.history();
				const st = await s.status();
				({ hasArch: arch.has_archive, histLen: hist.length, gen: st.vm_generation, sid: st.session_id })
			`,
		},
	})
	if err != nil || rBeat2.IsError {
		t.Fatalf("beat 2 failed: res=%+v err=%v", rBeat2, err)
	}
	outBeat2 := decodeRunCodeOutput(t, rBeat2)
	if outBeat2.Status != "completed" || outBeat2.SessionID != outSeed.SessionID || outBeat2.VMGeneration != 2 {
		t.Fatalf("beat 2 output mismatch: %+v", outBeat2)
	}
	m2 := outBeat2.Result.(map[string]any)
	if m2["hasArch"] != true || m2["histLen"] != float64(1) || m2["gen"] != float64(2) || m2["sid"] != outSeed.SessionID {
		t.Fatalf("session module introspection mismatch: %+v", m2)
	}

	// In-window session.reset(): clears JS variables and bumps VMGeneration 2 -> 3.
	rReset, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "pr-87",
			"code":    `const ephemeralVar = 777; await require("session").reset()`,
		},
	})
	if err != nil || rReset.IsError {
		t.Fatalf("session.reset() failed: res=%+v err=%v", rReset, err)
	}
	outReset := decodeRunCodeOutput(t, rReset)
	if outReset.VMGeneration != 3 || outReset.SessionID != outSeed.SessionID {
		t.Fatalf("session.reset() did not advance VMGeneration: %+v", outReset)
	}
	rCheckReset, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "pr-87", "code": `typeof ephemeralVar`},
	})
	if err != nil || rCheckReset.IsError || decodeRunCodeOutput(t, rCheckReset).Result != "undefined" {
		t.Fatalf("variable survived session.reset(): res=%+v err=%v", rCheckReset, err)
	}

	// In-window session.close(): closes session cleanly and purges archive.
	rClose, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "pr-87", "code": `await require("session").close()`},
	})
	if err != nil || rClose.IsError {
		t.Fatalf("session.close() failed: res=%+v err=%v", rClose, err)
	}
	outClose := decodeRunCodeOutput(t, rClose)
	if !outClose.SessionClosed {
		t.Fatalf("expected SessionClosed=true after session.close(), got %+v", outClose)
	}
	if srv2.ActiveSessions() != 0 {
		t.Fatalf("expected 0 active sessions after session.close(), got %d", srv2.ActiveSessions())
	}
}

func TestServer_PoolBusyRetryableAndTruncationHint(t *testing.T) {
	s1Started := make(chan struct{})
	s1Release := make(chan struct{})

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("gate", map[string]any{
		"wait": mode.NewFunc("gate.wait", func(ctx context.Context, _ []any) (any, error) {
			close(s1Started)
			select {
			case <-s1Release:
				return "done", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Config{
		TrustMode:      true,
		Modules:        reg,
		MaxHotVMs:      1,
		MaxResultBytes: 128,
		DisableIdleTTL: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Occupy the single Hot VM slot with a busy foreground turn.
	busyDone := make(chan *mcp.CallToolResult, 1)
	go func() {
		r, _ := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:      RunCodeToolName,
			Arguments: map[string]any{"session": "busy1", "code": `await require("gate").wait()`},
		})
		busyDone <- r
	}()
	<-s1Started

	// Concurrent second session while all Hot slots are busy returns retryable status "pool_busy".
	rOverload, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "other", "code": `1 + 1`},
	})
	if err != nil || !rOverload.IsError {
		t.Fatalf("expected tool error pool_busy: res=%+v err=%v", rOverload, err)
	}
	outOverload := decodeRunCodeOutput(t, rOverload)
	if outOverload.Status != "pool_busy" {
		t.Fatalf("expected status pool_busy, got %+v", outOverload)
	}

	// Release busy1 -> busy1 finishes unharmed, and retry of "other" succeeds!
	close(s1Release)
	if r1 := <-busyDone; r1 == nil || r1.IsError || decodeRunCodeOutput(t, r1).Result != "done" {
		t.Fatalf("busy1 did not finish cleanly: %+v", r1)
	}

	rRetry, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "other", "code": `"z".repeat(400)`},
	})
	if err != nil || rRetry.IsError {
		t.Fatalf("retry after busy1 finished failed: res=%+v err=%v", rRetry, err)
	}
	outRetry := decodeRunCodeOutput(t, rRetry)
	if !outRetry.Truncated || !strings.Contains(outRetry.Notice, "_n") {
		t.Fatalf("expected truncated=true with _n slicing notice, got %+v", outRetry)
	}
}
