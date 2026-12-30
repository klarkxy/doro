package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func writeFileForTest(root, rel, content string) error {
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, []byte(content), 0o600)
}

func TestMCPToolDescription_DynamicPresetsModulesAndDownstreamMCP(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("fs", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("exec", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("workspace", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("mcp/github", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterNative("mcp/linear", map[string]any{}); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Config{
		TrustMode:       true,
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
		"mounted modules (exec, fs, mcp/github, mcp/linear, workspace)",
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
	if !strings.Contains(inst, "mounted modules (exec, fs, mcp/github, mcp/linear, workspace)") || !strings.Contains(inst, "Subagent orchestration is intentionally disabled") {
		t.Errorf("server instructions missing capability or subagent policy: %q", inst)
	}

	// Unmounted HostCaps / MCPServerNames without backing registry entries MUST NOT be falsely advertised.
	fooOnlyReg := mode.NewStaticRegistry(nil)
	if err := fooOnlyReg.RegisterNative("foo", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	unmountedSrv, err := New(Config{
		TrustMode:      true,
		HostCaps:       hostcap.FullLocal(),
		MCPServerNames: []string{"ghost"},
		Modules:        fooOnlyReg,
	})
	if err != nil {
		t.Fatalf("New unmountedSrv: %v", err)
	}
	cs2, _, cleanup2 := connectTestClient(t, unmountedSrv)
	defer cleanup2()
	listRes2, err := cs2.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools unmounted: %v", err)
	}
	desc2 := listRes2.Tools[0].Description
	inst2 := cs2.InitializeResult().Instructions
	for label, text := range map[string]string{"description": desc2, "instructions": inst2} {
		if !strings.Contains(text, "mounted modules (foo)") {
			t.Fatalf("unmounted test %s missing exact mounted modules (foo): %q", label, text)
		}
		for _, forbidden := range []string{
			"mounted modules (exec",
			"mounted modules (fs",
			"fs, workspace",
			"workspace",
			"ghost",
			"coding",
			"downstream MCP servers",
		} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("unmounted capabilities falsely advertised (%q) in %s: %q", forbidden, label, text)
			}
		}
	}

	// F13: Named MCP sessions must return normalized host_caps and modules in session.status().
	wsDir := t.TempDir()
	buildRes, err := hostcap.Build(ctx, hostcap.FullLocal(), hostcap.ApplyOptions{
		WorkDirs:  []string{wsDir},
		TrustMode: true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()
	capSrv, err := New(Config{
		TrustMode:        true,
		HostCaps:         hostcap.FullLocal(),
		WorkDirs:         []string{wsDir},
		Modules:          buildRes.Registry,
		BootstrapScripts: buildRes.BootstrapScripts,
	})
	if err != nil {
		t.Fatalf("New capSrv: %v", err)
	}
	csCap, _, cleanupCap := connectTestClient(t, capSrv)
	defer cleanupCap()
	callRes, err := csCap.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "status-caps",
			"code":    `const s = await session.status(); ({ host_caps: s.host_caps, modules: s.modules })`,
		},
	})
	if err != nil || callRes.IsError {
		t.Fatalf("session.status() call failed: res=%+v err=%v", callRes, err)
	}
	statusOut := decodeRunCodeOutput(t, callRes)
	m, ok := statusOut.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected object result, got %#v", statusOut.Result)
	}
	gotCaps := fmt.Sprint(m["host_caps"])
	gotMods := fmt.Sprint(m["modules"])
	if gotCaps != "[fs exec env]" || gotMods != "[exec workspace]" {
		t.Fatalf("MCP session.status() host_caps=%s modules=%s, want [fs exec env] / [exec workspace]", gotCaps, gotMods)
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
	if !outRetry.Truncated || !strings.Contains(outRetry.Notice, "available in _") {
		t.Fatalf("expected truncated=true with _ slicing notice, got %+v", outRetry)
	}
	// Verify full untruncated value is actually accessible in _ on the next turn.
	rSlice, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "other", "code": `({ len: _.length, head: _.slice(0, 4) })`},
	})
	if err != nil || rSlice.IsError {
		t.Fatalf("slicing _ on follow-up turn failed: res=%+v err=%v", rSlice, err)
	}
	ms := decodeRunCodeOutput(t, rSlice).Result.(map[string]any)
	if ms["len"] != float64(400) || ms["head"] != "zzzz" {
		t.Fatalf("unexpected _ slice result: %+v", ms)
	}
}

func TestServer_RealSessionSlotArchiveAndRestore(t *testing.T) {
	archiveDir := t.TempDir()
	workDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// --- Server 1: define serializable const/let + non-serializable bindings + hostile getter ---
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
			"session": "restore-e2e",
			"code": `
				const answer = 42;
				let payload = { tag: "ok", items: [1, 2, 3] };
				const helperFn = (x) => x + 1;
				let getterTriggered = 0;
				const trapObj = {};
				Object.defineProperty(trapObj, "x", {
					enumerable: true,
					configurable: true,
					get() { getterTriggered++; return "boom"; }
				});
				({ answer, getterTriggered })
			`,
		},
	})
	if err != nil || rSeed.IsError {
		t.Fatalf("seed failed: res=%+v err=%v", rSeed, err)
	}
	outSeed := decodeRunCodeOutput(t, rSeed)

	// Shut down server 1 cleanly -> native InspectBindings captures real bindings without invoking getter!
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

	// Beat 1: notice lists real archived bindings and dropped bindings.
	rBeat1, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "restore-e2e",
			"code":    `answer`,
		},
	})
	if err != nil || rBeat1.IsError {
		t.Fatalf("beat 1 failed: res=%+v err=%v", rBeat1, err)
	}
	outBeat1 := decodeRunCodeOutput(t, rBeat1)
	if outBeat1.Status != "session_archived" || outBeat1.SessionID != outSeed.SessionID || outBeat1.VMGeneration != 2 {
		t.Fatalf("beat 1 mismatch: %+v", outBeat1)
	}
	if !strings.Contains(outBeat1.Notice, "answer") || !strings.Contains(outBeat1.Notice, "payload") {
		t.Fatalf("beat 1 notice missing archived variable names: %q", outBeat1.Notice)
	}

	// Beat 2: call global session.restore() directly (no require needed) and verify const/let semantics!
	rBeat2, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "restore-e2e",
			"code": `
				const arch = await session.archive();
				const rep = await session.restore();
				let constProtected = false;
				try {
					answer = 99;
				} catch (e) {
					constProtected = e instanceof TypeError;
				}
				payload.tag = "updated";
				({
					restored: rep.restored,
					answer: answer,
					constProtected: constProtected,
					tag: payload.tag,
					count: payload.items.length,
					getterTriggered: getterTriggered,
					hasTrapDropped: arch.bindings.some(b => b.name === "trapObj" && !b.restorable),
					hasFnDropped: arch.bindings.some(b => b.name === "helperFn" && !b.restorable)
				})
			`,
		},
	})
	if err != nil || rBeat2.IsError {
		t.Fatalf("beat 2 restore failed: res=%+v err=%v", rBeat2, err)
	}
	m2 := decodeRunCodeOutput(t, rBeat2).Result.(map[string]any)
	if m2["answer"] != float64(42) || m2["tag"] != "updated" || m2["count"] != float64(3) {
		t.Fatalf("restored bindings not bound into JS scope: %+v", m2)
	}
	if m2["constProtected"] != true {
		t.Fatalf("const binding `answer` was not protected after restore: %+v", m2)
	}
	if m2["getterTriggered"] != float64(0) {
		t.Fatalf("hostile getter was invoked during archive inspection! %+v", m2)
	}
	if m2["hasTrapDropped"] != true || m2["hasFnDropped"] != true {
		t.Fatalf("expected trapObj and helperFn marked non-restorable: %+v", m2)
	}

	// Turn 3: verify restored variables persist into subsequent turns too.
	rTurn3, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "restore-e2e", "code": `answer + payload.items.length`},
	})
	if err != nil || rTurn3.IsError || decodeRunCodeOutput(t, rTurn3).Result != float64(45) {
		t.Fatalf("restored bindings did not persist to next turn: res=%+v err=%v", rTurn3, err)
	}
}

func TestServer_LocalCJSModuleSessionRestoreWritesGlobals(t *testing.T) {
	archiveDir := t.TempDir()
	workDir := t.TempDir()
	modDir := t.TempDir()
	// Local CommonJS module captures restore via its lexical localRequire("session") at top level,
	// bypassing globalThis.require completely.
	if err := writeFileForTest(modDir, "restorer.js", `
		const { restore } = require("session");
		module.exports = { doRestore: () => restore() };
	`); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	srv1, err := New(Config{
		TrustMode:  true,
		WorkDirs:   []string{workDir},
		ArchiveDir: archiveDir,
		ModulesDir: modDir,
	})
	if err != nil {
		t.Fatalf("New srv1: %v", err)
	}
	cs1, _, cleanup1 := connectTestClient(t, srv1)
	if r, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "cjs-restore", "code": `const secretNum = 1234; secretNum`},
	}); err != nil || r.IsError {
		t.Fatalf("seed failed: res=%+v err=%v", r, err)
	}
	cleanup1()

	srv2, err := New(Config{
		TrustMode:  true,
		WorkDirs:   []string{workDir},
		ArchiveDir: archiveDir,
		ModulesDir: modDir,
	})
	if err != nil {
		t.Fatalf("New srv2: %v", err)
	}
	cs2, _, cleanup2 := connectTestClient(t, srv2)
	defer cleanup2()

	// Beat 1 wakes the session.
	if r, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "cjs-restore", "code": `1`},
	}); err != nil || r.IsError || decodeRunCodeOutput(t, r).Status != "session_archived" {
		t.Fatalf("expected beat 1 session_archived: res=%+v err=%v", r, err)
	}

	// Beat 2 NEVER touches global session or top-level require("session"); it only calls restorer.js!
	r2, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "cjs-restore",
			"code": `
				const rep = await require("restorer").doRestore();
				({ restored: rep.restored, secretNum: typeof secretNum === "number" ? secretNum : null })
			`,
		},
	})
	if err != nil || r2.IsError {
		t.Fatalf("beat 2 via local CJS module failed: res=%+v err=%v", r2, err)
	}
	m := decodeRunCodeOutput(t, r2).Result.(map[string]any)
	if m["secretNum"] != float64(1234) {
		t.Fatalf("local CJS module session.restore() did not bind secretNum onto globalThis: %+v", m)
	}
}

func TestServer_RuntimeIntrospectionHelpAndRequireHelpers(t *testing.T) {
	modDir := t.TempDir()
	if err := writeFileForTest(modDir, "helper.js", `module.exports = { greet: (n) => "hi " + n };`); err != nil {
		t.Fatal(err)
	}
	if err := writeFileForTest(modDir, "sideeffect.js", `globalThis.__sideEffectRan = true; module.exports = { ok: true };`); err != nil {
		t.Fatal(err)
	}
	if err := writeFileForTest(modDir, "node_modules/coolpkg/index.js", `module.exports = { ok: true };`); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Config{
		TrustMode:  true,
		ModulesDir: modDir,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Ensure tools/list description mentions virtual modules without leaking host OS path.
	listRes, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	desc := listRes.Tools[0].Description
	if strings.Contains(desc, modDir) {
		t.Fatalf("tool description leaked host modules dir path %q: %s", modDir, desc)
	}

	// Inside window: require.available(), require.list(), help(), help("helper") all work safely.
	r, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "introspect",
			"code": `
				const avail = require.available();
				const before = require.list();
				const unloadedHelp = help("sideeffect");
				const sideEffectRan = !!globalThis.__sideEffectRan;
				const h = require("helper");
				const after = require.list();
				const overview = help();
				const modHelp = help("helper");
				({
					avail,
					before,
					after,
					unloadedHelp,
					sideEffectRan,
					greeted: h.greet("doro"),
					overview,
					modHelp
				})
			`,
		},
	})
	if err != nil || r.IsError {
		t.Fatalf("introspection turn failed: res=%+v err=%v", r, err)
	}
	m := decodeRunCodeOutput(t, r).Result.(map[string]any)
	if m["greeted"] != "hi doro" {
		t.Fatalf("helper module call failed: %+v", m)
	}
	if m["sideEffectRan"] != false {
		t.Fatalf("help(\"sideeffect\") executed unloaded local module top-level code! %+v", m)
	}
	if uh, _ := m["unloadedHelp"].(string); !strings.Contains(uh, "not yet loaded") {
		t.Fatalf("expected read-only unloaded notice from help(\"sideeffect\"), got %q", uh)
	}
	overview, _ := m["overview"].(string)
	modHelp, _ := m["modHelp"].(string)
	if strings.Contains(overview, modDir) || strings.Contains(modHelp, modDir) {
		t.Fatalf("help() leaked host modules dir path %q: overview=%q modHelp=%q", modDir, overview, modHelp)
	}
	if !strings.Contains(overview, "helper") || !strings.Contains(overview, "coolpkg") || !strings.Contains(overview, "session") {
		t.Fatalf("help() missing expected modules: %q", overview)
	}
	if !strings.Contains(modHelp, "greet") {
		t.Fatalf("help(\"helper\") missing exported greet: %q", modHelp)
	}
	availList, _ := m["avail"].([]any)
	availStrs := make([]string, 0, len(availList))
	for _, item := range availList {
		if s, ok := item.(string); ok {
			availStrs = append(availStrs, s)
		}
	}
	for _, want := range []string{"helper", "coolpkg", "sideeffect", "session"} {
		if !slices.Contains(availStrs, want) {
			t.Fatalf("require.available() = %v, missing %q", availStrs, want)
		}
	}
	beforeList, _ := m["before"].([]any)
	for _, item := range beforeList {
		if s, _ := item.(string); strings.Contains(s, "helper") || strings.Contains(s, "sideeffect") {
			t.Fatalf("require.list() before loading should not contain helper/sideeffect: %+v", beforeList)
		}
	}
	afterList, _ := m["after"].([]any)
	var hasHelper, hasSideEffect bool
	for _, item := range afterList {
		s, _ := item.(string)
		if s == "helper" || s == "/node_modules/helper.js" {
			hasHelper = true
		}
		if strings.Contains(s, "sideeffect") {
			hasSideEffect = true
		}
	}
	if !hasHelper || hasSideEffect {
		t.Fatalf("require.list() after loading helper = %+v, want helper loaded without sideeffect", afterList)
	}
}

func TestServer_ResumeBySessionIDAcrossRestart(t *testing.T) {
	archiveDir := t.TempDir()
	workDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	srv1, err := New(Config{
		TrustMode:  true,
		WorkDirs:   []string{workDir},
		ArchiveDir: archiveDir,
	})
	if err != nil {
		t.Fatalf("New srv1: %v", err)
	}
	cs1, _, cleanup1 := connectTestClient(t, srv1)

	r1, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "new", "code": `let token = "alpha"; token`},
	})
	if err != nil || r1.IsError {
		t.Fatalf("turn 1 failed: res=%+v err=%v", r1, err)
	}
	out1 := decodeRunCodeOutput(t, r1)

	// Pass out1.SessionID back in `session` field while hot -> must resume exact logical session!
	r2, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": out1.SessionID, "code": `token += "-beta"; token`},
	})
	if err != nil || r2.IsError {
		t.Fatalf("resume by session_id while hot failed: res=%+v err=%v", r2, err)
	}
	out2 := decodeRunCodeOutput(t, r2)
	if out2.Session != out1.Session || out2.SessionID != out1.SessionID || out2.Result != "alpha-beta" {
		t.Fatalf("resume by session_id mismatch: out2=%+v out1=%+v", out2, out1)
	}

	// Shut down server 1 -> archives session to disk.
	cleanup1()

	// Restart server 2 and resume using out1.SessionID -> must find archived session on disk!
	srv2, err := New(Config{
		TrustMode:  true,
		WorkDirs:   []string{workDir},
		ArchiveDir: archiveDir,
	})
	if err != nil {
		t.Fatalf("New srv2: %v", err)
	}
	cs2, _, cleanup2 := connectTestClient(t, srv2)
	defer cleanup2()

	rBeat1, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": out1.SessionID, "code": `1`},
	})
	if err != nil || rBeat1.IsError {
		t.Fatalf("cross-restart resume by session_id failed: res=%+v err=%v", rBeat1, err)
	}
	outBeat1 := decodeRunCodeOutput(t, rBeat1)
	if outBeat1.Status != "session_archived" || outBeat1.Session != out1.Session || outBeat1.SessionID != out1.SessionID || outBeat1.VMGeneration != 2 {
		t.Fatalf("cross-restart resume by session_id mismatch: %+v vs %+v", outBeat1, out1)
	}
}

func TestServer_ConcurrentSameKeyBusyAndCWDMaterialization(t *testing.T) {
	wsA := t.TempDir()
	wsB := t.TempDir()
	if err := writeFileForTest(wsA, "same.txt", "from-A"); err != nil {
		t.Fatal(err)
	}
	if err := writeFileForTest(wsB, "same.txt", "from-B"); err != nil {
		t.Fatal(err)
	}

	gateStarted := make(chan struct{})
	gateRelease := make(chan struct{})
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("gate", map[string]any{
		"hold": mode.NewFunc("gate.hold", func(ctx context.Context, _ []any) (any, error) {
			close(gateStarted)
			select {
			case <-gateRelease:
				return "released", nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Config{
		TrustMode: true,
		Modules:   reg,
		WorkDirs:  []string{wsA, wsB},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Concurrent same-key call must immediately return status: "busy".
	firstDone := make(chan *mcp.CallToolResult, 1)
	go func() {
		r, _ := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:      RunCodeToolName,
			Arguments: map[string]any{"session": "shared", "code": `await require("gate").hold()`},
		})
		firstDone <- r
	}()
	<-gateStarted

	rBusy, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "shared", "code": `1 + 1`},
	})
	if err != nil || !rBusy.IsError {
		t.Fatalf("expected busy error on concurrent same-key call: res=%+v err=%v", rBusy, err)
	}
	if outBusy := decodeRunCodeOutput(t, rBusy); outBusy.Status != "busy" {
		t.Fatalf("expected status busy, got %+v", outBusy)
	}
	close(gateRelease)
	if r1 := <-firstDone; r1 == nil || r1.IsError || decodeRunCodeOutput(t, r1).Result != "released" {
		t.Fatalf("first call did not complete cleanly: %+v", r1)
	}

	// Real FullLocal hostcap CWD materialization: per-session CWD controls relative fs.read("same.txt").
	buildRes, err := hostcap.Build(ctx, hostcap.FullLocal(), hostcap.ApplyOptions{
		WorkDirs:       []string{wsA, wsB},
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer buildRes.Close()

	cwdSrv, err := New(Config{
		TrustMode:        true,
		Modules:          buildRes.Registry,
		BootstrapScripts: buildRes.BootstrapScripts,
		WorkDirs:         []string{wsA, wsB},
	})
	if err != nil {
		t.Fatalf("New cwdSrv: %v", err)
	}
	csCWD, _, cleanupCWD := connectTestClient(t, cwdSrv)
	defer cleanupCWD()

	rA, err := csCWD.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "cwd-test", "code": `await require("node:fs/promises").readFile("same.txt", "utf8")`},
	})
	if err != nil || rA.IsError || decodeRunCodeOutput(t, rA).Result != "from-A" {
		t.Fatalf("expected default CWD wsA to read from-A: res=%+v err=%v", rA, err)
	}

	// Switch logical session CWD to wsB -> Reset VM -> next turn reads from-B!
	key := host.SessionKey{Namespace: cwdSrv.Namespace(), Name: "cwd-test"}
	if _, err := cwdSrv.HostManager().UpdateEnvironment(key, &wsB, nil, nil); err != nil {
		t.Fatalf("UpdateEnvironment: %v", err)
	}
	if _, err := cwdSrv.HostManager().Reset(ctx, key); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	rB, err := csCWD.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "cwd-test", "code": `await require("node:fs/promises").readFile("same.txt", "utf8")`},
	})
	if err != nil || rB.IsError || decodeRunCodeOutput(t, rB).Result != "from-B" {
		t.Fatalf("expected updated CWD wsB to read from-B: res=%+v err=%v", rB, err)
	}
}

// TestMCP_V01_CompletionCriterion3_And_LimitsE2E verifies #72 Completion Criterion #3
// and #92 safety-valve decoupling end-to-end over MCP without TUI:
//   - 20+ concurrent swarm sessions via hot VM pool (`session: "new"`)
//   - soft interrupt preserving session variables
//   - native #76 builtins (`help()`, `require.available()`, `_`, `_n`)
//   - #92 multi-MB in-window processing (`fs.read` > 768 KiB) + bounded LLM egress truncation + `_` slicing
//   - #92 call stack depth 1024 (medium recursion passes, infinite recursion recovers with RangeError)
//   - cross-restart two-beat archive wake-up + `session.restore()` preserving const/let
func TestMCP_V01_CompletionCriterion3_And_LimitsE2E(t *testing.T) {
	ws := t.TempDir()
	archiveDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Seed a ~1.5 MiB log file (> old 768 KiB cap) containing a few ERROR markers.
	var logBuilder strings.Builder
	for i := range 20000 {
		if i%5000 == 0 {
			fmt.Fprintf(&logBuilder, "ERROR line=%d payload=%s\n", i, strings.Repeat("x", 60))
		} else {
			fmt.Fprintf(&logBuilder, "INFO  line=%d payload=%s\n", i, strings.Repeat("a", 60))
		}
	}
	if logBuilder.Len() < 1024*1024 {
		t.Fatalf("expected >1 MiB test log, got %d bytes", logBuilder.Len())
	}
	if err := writeFileForTest(ws, "big.log", logBuilder.String()); err != nil {
		t.Fatal(err)
	}

	buildCodingServer := func(t *testing.T) (*Server, func()) {
		t.Helper()
		buildRes, err := hostcap.Build(ctx, hostcap.FullLocal(), hostcap.ApplyOptions{
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			TrustMode:      true,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		srv, err := New(Config{
			TrustMode:        true,
			Modules:          buildRes.Registry,
			BootstrapScripts: buildRes.BootstrapScripts,
			WorkDirs:         []string{ws},
			ArchiveDir:       archiveDir,
			MaxHotVMs:        DefaultMaxHotVMs,
		})
		if err != nil {
			_ = buildRes.Close()
			t.Fatalf("mcpserver.New: %v", err)
		}
		return srv, func() { _ = buildRes.Close() }
	}

	srv1, closePresets1 := buildCodingServer(t)
	defer closePresets1()
	cs1, _, cleanup1 := connectTestClient(t, srv1)

	// 1. 20 concurrent swarm sessions via session:"new"
	const swarmCount = 20
	var wg sync.WaitGroup
	errs := make(chan error, swarmCount)
	for i := range swarmCount {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r, err := cs1.CallTool(ctx, &mcp.CallToolParams{
				Name:      RunCodeToolName,
				Arguments: map[string]any{"session": "new", "code": fmt.Sprintf("const wid = %d; wid", idx)},
			})
			if err != nil || r.IsError {
				errs <- fmt.Errorf("swarm worker %d failed: res=%+v err=%v", idx, r, err)
				return
			}
			out := decodeRunCodeOutput(t, r)
			if out.Result != float64(idx) {
				errs <- fmt.Errorf("swarm worker %d result = %v, want %d", idx, out.Result, idx)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	// 2. Native #76 introspection + #92 multi-MB in-window fs.read + compact summary + call stack depth
	rWork, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "v01-e2e",
			"code": `
				const kept = "alive";
				let counter = 10;
				const fsp = require("node:fs/promises");
				const avail = require.available();
				const h = help();
				const content = await fsp.readFile("big.log", "utf8");
				const errorLines = content.split("\n").filter(l => l.startsWith("ERROR"));
				function recurse(n) { return n <= 0 ? 0 : 1 + recurse(n - 1); }
				const depth400 = recurse(400);
				({
					bytes: content.length,
					errorCount: errorLines.length,
					depth400,
					hasFs: avail.includes("fs") && typeof fsp.readFile === "function",
					hasHelp: typeof h === "string" && h.includes("fs")
				})
			`,
		},
	})
	if err != nil || rWork.IsError {
		t.Fatalf("multi-MB & introspection turn failed: res=%+v err=%v", rWork, err)
	}
	outWork := decodeRunCodeOutput(t, rWork)
	mw := outWork.Result.(map[string]any)
	if mw["bytes"].(float64) < 1024*1024 || mw["errorCount"] != float64(4) || mw["depth400"] != float64(400) || mw["hasFs"] != true || mw["hasHelp"] != true {
		t.Fatalf("unexpected multi-MB/introspection summary: %+v", mw)
	}

	// 3. Infinite recursion returns recoverable RangeError while keeping session alive.
	rStack, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "v01-e2e", "code": `function boom() { return 1 + boom(); } boom()`},
	})
	if err != nil || !rStack.IsError {
		t.Fatalf("expected stack overflow runtime_error: res=%+v err=%v", rStack, err)
	}
	outStack := decodeRunCodeOutput(t, rStack)
	if outStack.Status != "runtime_error" || outStack.SessionClosed {
		t.Fatalf("expected recoverable runtime_error with SessionClosed=false, got %+v", outStack)
	}

	// 4. Soft interrupt via per-call timeout_ms preserves session and variables!
	rTimeout, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session":    "v01-e2e",
			"timeout_ms": 80,
			"code":       `while (true) {}`,
		},
	})
	if err != nil || !rTimeout.IsError {
		t.Fatalf("expected soft timeout error: res=%+v err=%v", rTimeout, err)
	}
	outTimeout := decodeRunCodeOutput(t, rTimeout)
	if outTimeout.Status != "timeout" || outTimeout.SessionClosed {
		t.Fatalf("expected soft timeout preserving session (SessionClosed=false), got %+v", outTimeout)
	}

	// 5. Large return value (> 64 KiB) is truncated at MCP egress while full value stays in _ for slicing!
	rBigOut, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "v01-e2e", "code": `"HEAD:" + "Q".repeat(90000) + ":TAIL"`},
	})
	if err != nil || rBigOut.IsError {
		t.Fatalf("large output turn failed: res=%+v err=%v", rBigOut, err)
	}
	outBig := decodeRunCodeOutput(t, rBigOut)
	if !outBig.Truncated || !strings.Contains(outBig.Notice, "available in _") {
		t.Fatalf("expected truncated=true with _ slicing hint, got %+v", outBig)
	}

	rVerifyAfter, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "v01-e2e",
			"code":    `({ kept, counter, fullLen: _.length, tail: _.slice(-5) })`,
		},
	})
	if err != nil || rVerifyAfter.IsError {
		t.Fatalf("post-timeout & _ slice turn failed: res=%+v err=%v", rVerifyAfter, err)
	}
	ma := decodeRunCodeOutput(t, rVerifyAfter).Result.(map[string]any)
	if ma["kept"] != "alive" || ma["counter"] != float64(10) || ma["fullLen"] != float64(90010) || ma["tail"] != ":TAIL" {
		t.Fatalf("post-timeout variables or _ slicing mismatch: %+v", ma)
	}

	// 6. Restart server -> Beat 1 archive notice -> Beat 2 session.restore() preserves const & let!
	cleanup1()

	srv2, closePresets2 := buildCodingServer(t)
	defer closePresets2()
	cs2, _, cleanup2 := connectTestClient(t, srv2)
	defer cleanup2()

	rWake1, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "v01-e2e", "code": `kept`},
	})
	if err != nil || rWake1.IsError {
		t.Fatalf("wake beat 1 failed: res=%+v err=%v", rWake1, err)
	}
	outWake1 := decodeRunCodeOutput(t, rWake1)
	if outWake1.Status != "session_archived" || outWake1.SessionID != outWork.SessionID || outWake1.VMGeneration != 2 {
		t.Fatalf("unexpected wake beat 1: %+v", outWake1)
	}

	rWake2, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "v01-e2e",
			"code": `
				await session.restore(["kept", "counter"]);
				let keptIsConst = false;
				try { kept = "mutated"; } catch (e) { keptIsConst = e instanceof TypeError; }
				counter = 20;
				({ kept, counter, keptIsConst })
			`,
		},
	})
	if err != nil || rWake2.IsError {
		t.Fatalf("wake beat 2 restore failed: res=%+v err=%v", rWake2, err)
	}
	mw2 := decodeRunCodeOutput(t, rWake2).Result.(map[string]any)
	if mw2["kept"] != "alive" || mw2["counter"] != float64(20) || mw2["keptIsConst"] != true {
		t.Fatalf("unexpected restored state on beat 2: %+v", mw2)
	}
}

func TestMCP_CodingPresetGlobals_NamedEphemeralResetAndWake(t *testing.T) {
	ws := t.TempDir()
	archiveDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := writeFileForTest(ws, "hello.txt", "coding-globals-ok"); err != nil {
		t.Fatal(err)
	}

	buildSrv := func(explicitBootstrap bool) (*Server, func()) {
		t.Helper()
		buildRes, err := hostcap.Build(ctx, hostcap.FullLocal(), hostcap.ApplyOptions{
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			TrustMode:      true,
		}, nil)
		if err != nil {
			t.Fatalf("hostcap.Build: %v", err)
		}
		var boot []string
		if explicitBootstrap {
			boot = buildRes.BootstrapScripts
		}
		srv, err := New(Config{
			TrustMode:        true,
			HostCaps:         hostcap.FullLocal(),
			BootstrapScripts: boot,
			Modules:          buildRes.Registry,
			WorkDirs:         []string{ws},
			ArchiveDir:       archiveDir,
			MaxHotVMs:        DefaultMaxHotVMs,
		})
		if err != nil {
			_ = buildRes.Close()
			t.Fatalf("mcpserver.New: %v", err)
		}
		return srv, func() { _ = buildRes.Close() }
	}

	checkGlobalsCode := `({
		dollar: typeof $,
		cd: typeof cd,
		pwd: typeof pwd,
		glob: typeof glob,
		proc: typeof process,
		fs: typeof fs,
		exec: typeof exec,
		cwd: pwd(),
		files: await Array.fromAsync(require("node:fs/promises").glob("*.txt"))
	})`

	assertGlobals := func(t *testing.T, label string, res *mcp.CallToolResult, err error) {
		t.Helper()
		if err != nil || res.IsError {
			t.Fatalf("%s failed: res=%+v err=%v", label, res, err)
		}
		m, ok := decodeRunCodeOutput(t, res).Result.(map[string]any)
		if !ok {
			t.Fatalf("%s unexpected result type: %#v", label, decodeRunCodeOutput(t, res).Result)
		}
		if m["dollar"] != "function" || m["cd"] != "function" || m["pwd"] != "function" || m["glob"] != "undefined" || m["proc"] != "object" || m["fs"] != "undefined" || m["exec"] != "object" {
			t.Fatalf("%s unexpected coding globals (Node-first omits global fs/glob): %+v", label, m)
		}
		if cwdStr, _ := m["cwd"].(string); strings.TrimSpace(cwdStr) == "" {
			t.Fatalf("%s pwd() returned empty string: %+v", label, m)
		}
		if files, _ := m["files"].([]any); len(files) != 1 || files[0] != "hello.txt" {
			t.Fatalf("%s node:fs/promises.glob('*.txt') = %#v, want [hello.txt]", label, m["files"])
		}
	}

	// 1. Test explicit BootstrapScripts wiring (matches CLI `doro mcp --preset coding`):
	//    ephemeral, named, after session.reset(), and after archive + wake-up.
	srv1, close1 := buildSrv(true)
	defer close1()
	cs1, _, cleanup1 := connectTestClient(t, srv1)

	rEph, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"code": checkGlobalsCode},
	})
	assertGlobals(t, "ephemeral", rEph, err)

	rNamed, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "coding-globals", "code": checkGlobalsCode},
	})
	assertGlobals(t, "named", rNamed, err)

	if rReset, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "coding-globals", "code": `await session.reset()`},
	}); err != nil || rReset.IsError {
		t.Fatalf("session.reset failed: res=%+v err=%v", rReset, err)
	}

	rAfterReset, err := cs1.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "coding-globals", "code": checkGlobalsCode},
	})
	assertGlobals(t, "after-reset", rAfterReset, err)

	// Shut down srv1 (archives session) and restart srv2 WITHOUT explicit BootstrapScripts
	// to verify both fallback preset bootstrap and archive wake-up rebuild.
	cleanup1()

	srv2, close2 := buildSrv(false)
	defer close2()
	cs2, _, cleanup2 := connectTestClient(t, srv2)
	defer cleanup2()

	// Beat 1: archive wake notice.
	rWake1, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "coding-globals", "code": `typeof $`},
	})
	if err != nil || rWake1.IsError || decodeRunCodeOutput(t, rWake1).Status != "session_archived" {
		t.Fatalf("expected beat-1 session_archived, got res=%+v err=%v", rWake1, err)
	}

	// Beat 2: woken VM has all coding globals mounted.
	rWake2, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "coding-globals", "code": checkGlobalsCode},
	})
	assertGlobals(t, "after-archive-wake", rWake2, err)
}

func TestMCP_TurnSeqReceiptAndSessionHistoryConsistency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	srv, err := New(Config{
		TrustMode: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	defer cleanup()

	// 1. Ephemeral call includes positive turn_seq.
	rEph, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"code": "1 + 2"},
	})
	if err != nil || rEph.IsError {
		t.Fatalf("ephemeral call failed: res=%+v err=%v", rEph, err)
	}
	outEph := decodeRunCodeOutput(t, rEph)
	if outEph.TurnSeq != 1 {
		t.Fatalf("expected turn_seq=1 on ephemeral run_code receipt, got %+v", outEph)
	}

	// 2. Named session truncated turn exposes turn_seq=1 matching `_1` with zero bootstrap offset.
	rBig, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "seq-hist", "code": `"HEAD:" + "Q".repeat(90000) + ":END99"`},
	})
	if err != nil || rBig.IsError {
		t.Fatalf("truncated call failed: res=%+v err=%v", rBig, err)
	}
	outBig := decodeRunCodeOutput(t, rBig)
	if !outBig.Truncated || outBig.TurnSeq != 1 {
		t.Fatalf("expected truncated=true and turn_seq=1, got %+v", outBig)
	}

	// Reference `_<turn_seq>` directly using outBig.TurnSeq and inspect `session.history()`.
	rFollow, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "seq-hist",
			"code": fmt.Sprintf(`({
				tail: _%d.slice(-6),
				len: _%d.length,
				hist: await session.history()
			})`, outBig.TurnSeq, outBig.TurnSeq),
		},
	})
	if err != nil || rFollow.IsError {
		t.Fatalf("follow-up call failed: res=%+v err=%v", rFollow, err)
	}
	outFollow := decodeRunCodeOutput(t, rFollow)
	if outFollow.TurnSeq != outBig.TurnSeq+1 {
		t.Fatalf("expected monotonic turn_seq %d -> %d, got %+v", outBig.TurnSeq, outBig.TurnSeq+1, outFollow)
	}
	m, ok := outFollow.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected follow-up result: %#v", outFollow.Result)
	}
	if m["tail"] != ":END99" || m["len"] != float64(90011) {
		t.Fatalf("_%d lookup mismatch: %+v", outBig.TurnSeq, m)
	}
	hist, ok := m["hist"].([]any)
	if !ok || len(hist) != 1 {
		t.Fatalf("expected 1 history entry, got %#v", m["hist"])
	}
	entry, ok := hist[0].(map[string]any)
	if !ok {
		t.Fatalf("unexpected history entry: %#v", hist[0])
	}
	if entry["turn_seq"] != float64(1) || entry["turn"] != float64(1) {
		t.Fatalf("expected session.history() entry to expose both turn_seq=1 and turn=1, got %+v", entry)
	}
	if entry["actor"] != "mcp" || entry["participant"] != "mcp" {
		t.Fatalf("expected session.history() entry to expose actor=mcp and participant=mcp, got %+v", entry)
	}
}
