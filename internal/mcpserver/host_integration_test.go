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
	"github.com/klarkxy/doro/internal/preset"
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
	if err := reg.RegisterNative("coding", map[string]any{}); err != nil {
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
		"mounted modules (coding, exec, fs, mcp/github, mcp/linear)",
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

	// Unmounted Presets / MCPServerNames without backing registry entries MUST NOT be falsely advertised.
	fooOnlyReg := mode.NewStaticRegistry(nil)
	if err := fooOnlyReg.RegisterNative("foo", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	unmountedSrv, err := New(Config{
		TrustMode:      true,
		Presets:        []string{"coding"},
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
	if strings.Contains(desc2, "coding") || strings.Contains(desc2, "ghost") {
		t.Fatalf("unmounted capabilities falsely advertised in description: %q", desc2)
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
	if !outRetry.Truncated || !strings.Contains(outRetry.Notice, "named-session variable") || strings.Contains(outRetry.Notice, "_n") {
		t.Fatalf("expected truncated=true with honest variable slicing notice (no _n claim), got %+v", outRetry)
	}
}

func TestServer_RealSessionSlotArchiveAndRestore(t *testing.T) {
	archiveDir := t.TempDir()
	workDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// --- Server 1: define serializable + non-serializable bindings + hostile getter ---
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
				Object.defineProperty(globalThis, "trapGetter", {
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

	// Shut down server 1 cleanly -> InspectSlots captures real bindings without invoking trapGetter!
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

	// Beat 2: call global session.restore() directly (no require needed) and immediately read variables!
	rBeat2, err := cs2.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "restore-e2e",
			"code": `
				const arch = await session.archive();
				const rep = await session.restore();
				({
					restored: rep.restored,
					answer: answer,
					tag: payload.tag,
					count: payload.items.length,
					getterTriggered: getterTriggered,
					hasTrapDropped: arch.bindings.some(b => b.name === "trapGetter" && !b.restorable),
					hasFnDropped: arch.bindings.some(b => b.name === "helperFn" && !b.restorable)
				})
			`,
		},
	})
	if err != nil || rBeat2.IsError {
		t.Fatalf("beat 2 restore failed: res=%+v err=%v", rBeat2, err)
	}
	m2 := decodeRunCodeOutput(t, rBeat2).Result.(map[string]any)
	if m2["answer"] != float64(42) || m2["tag"] != "ok" || m2["count"] != float64(3) {
		t.Fatalf("restored bindings not bound into JS scope: %+v", m2)
	}
	if m2["getterTriggered"] != float64(0) {
		t.Fatalf("hostile getter was invoked during archive inspection! %+v", m2)
	}
	if m2["hasTrapDropped"] != true || m2["hasFnDropped"] != true {
		t.Fatalf("expected trapGetter and helperFn marked non-restorable: %+v", m2)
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

	// Real coding preset CWD materialization: per-session CWD controls relative fs.read("same.txt").
	codingReg := preset.NewRegistry()
	if err := codingReg.Register(preset.NewCodingPreset()); err != nil {
		t.Fatal(err)
	}
	buildRes, err := codingReg.Build(ctx, []string{"coding"}, preset.ApplyOptions{
		WorkDirs:       []string{wsA, wsB},
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatalf("codingReg.Build: %v", err)
	}
	defer buildRes.Close()

	cwdSrv, err := New(Config{
		TrustMode: true,
		Presets:   []string{"coding"},
		Modules:   buildRes.Registry,
		WorkDirs:  []string{wsA, wsB},
	})
	if err != nil {
		t.Fatalf("New cwdSrv: %v", err)
	}
	csCWD, _, cleanupCWD := connectTestClient(t, cwdSrv)
	defer cleanupCWD()

	rA, err := csCWD.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "cwd-test", "code": `(await require("fs").read("same.txt")).content`},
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
		Arguments: map[string]any{"session": "cwd-test", "code": `(await require("fs").read("same.txt")).content`},
	})
	if err != nil || rB.IsError || decodeRunCodeOutput(t, rB).Result != "from-B" {
		t.Fatalf("expected updated CWD wsB to read from-B: res=%+v err=%v", rB, err)
	}
}
