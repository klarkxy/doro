package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// jsonRPCValidatorWriter wraps a pipe writer and captures every written line
// so tests can verify server stdout contains strictly valid JSON-RPC frames.
type jsonRPCValidatorWriter struct {
	w   io.WriteCloser
	mu  sync.Mutex
	buf bytes.Buffer
}

func (v *jsonRPCValidatorWriter) Write(p []byte) (int, error) {
	v.mu.Lock()
	v.buf.Write(p)
	v.mu.Unlock()
	return v.w.Write(p)
}

func (v *jsonRPCValidatorWriter) Close() error {
	return v.w.Close()
}

func (v *jsonRPCValidatorWriter) assertAllLinesValidJSONRPC(t *testing.T) {
	t.Helper()
	v.mu.Lock()
	data := append([]byte(nil), v.buf.Bytes()...)
	v.mu.Unlock()

	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lines := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		lines++
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("non-JSON line written to MCP stdout: %q (err=%v)", line, err)
		}
		if frame["jsonrpc"] != "2.0" {
			t.Fatalf("non-JSON-RPC 2.0 frame on MCP stdout: %q", line)
		}
	}
	if lines == 0 {
		t.Fatalf("expected at least one JSON-RPC frame on server stdout")
	}
}

func connectTestClient(t *testing.T, srv *Server) (*mcp.ClientSession, *jsonRPCValidatorWriter, func()) {
	t.Helper()

	clientToServerR, clientToServerW := io.Pipe()
	serverToClientR, serverToClientW := io.Pipe()
	spyStdout := &jsonRPCValidatorWriter{w: serverToClientW}

	ctx, cancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.ServeTransport(ctx, &mcp.IOTransport{
			Reader: clientToServerR,
			Writer: spyStdout,
		})
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, &mcp.IOTransport{
		Reader: serverToClientR,
		Writer: clientToServerW,
	}, nil)
	if err != nil {
		cancel()
		_ = clientToServerW.Close()
		_ = serverToClientR.Close()
		t.Fatalf("client.Connect: %v", err)
	}

	cleanup := func() {
		_ = cs.Close()
		_ = clientToServerW.Close()
		_ = serverToClientR.Close()
		select {
		case <-srvDone:
		case <-time.After(3 * time.Second):
			cancel()
			t.Errorf("server did not exit cleanly after client close")
		}
		cancel()
	}
	return cs, spyStdout, cleanup
}

func decodeRunCodeOutput(t *testing.T, res *mcp.CallToolResult) RunCodeOutput {
	t.Helper()
	if res == nil {
		t.Fatalf("nil CallToolResult")
	}
	if res.StructuredContent == nil {
		t.Fatalf("expected StructuredContent to be populated, got nil (content=%+v)", res.Content)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal StructuredContent: %v", err)
	}
	var out RunCodeOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal RunCodeOutput from %s: %v", string(raw), err)
	}
	return out
}

func TestServerIcon(t *testing.T) {
	srv, err := New(Config{TrustMode: true})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	defer cleanup()

	info := cs.InitializeResult().ServerInfo
	if info == nil || len(info.Icons) == 0 {
		t.Fatal("missing server icon")
	}
	icon := info.Icons[0]
	data, ok := strings.CutPrefix(icon.Source, "data:image/png;base64,")
	if !ok || icon.MIMEType != "image/png" || !reflect.DeepEqual(icon.Sizes, []string{"64x64"}) {
		t.Fatal("expected an inline 64x64 PNG icon")
	}
	img, err := png.Decode(base64.NewDecoder(base64.StdEncoding, strings.NewReader(data)))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 64 || img.Bounds().Dy() != 64 {
		t.Fatalf("unexpected icon bounds: %v", img.Bounds())
	}
}

func TestNew_RequiresTrustMode(t *testing.T) {
	if _, err := New(Config{}); !errors.Is(err, ErrTrustModeRequired) {
		t.Fatalf("New(TrustMode:false) err = %v, want ErrTrustModeRequired", err)
	}
}

func TestServer_E2E_EphemeralNamedTimeoutRebuildAndErrors(t *testing.T) {
	runtime.GC()
	baselineGoroutines := runtime.NumGoroutine()

	srv, err := New(Config{
		Version:        "v0.1.0-test",
		TrustMode:      true,
		MaxSessions:    2,
		Timeout:        120 * time.Millisecond,
		MaxResultBytes: 256,
		MaxLogBytes:    2048,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	cs, spyStdout, cleanup := connectTestClient(t, srv)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Verify exactly one tool ("run_code") is exposed.
	listRes, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listRes.Tools) != 1 || listRes.Tools[0].Name != RunCodeToolName {
		t.Fatalf("unexpected tools list: %+v", listRes.Tools)
	}

	// 2. Ephemeral execution (omitted session): state does not persist across calls, ActiveSessions stays 0.
	eph1, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"code": "const tmp = 123; tmp"},
	})
	if err != nil || eph1.IsError {
		t.Fatalf("ephemeral 1 failed: res=%+v err=%v", eph1, err)
	}
	outEph1 := decodeRunCodeOutput(t, eph1)
	if outEph1.Status != "completed" || !outEph1.HasResult || outEph1.Result != float64(123) || !outEph1.SessionClosed {
		t.Fatalf("ephemeral 1 mismatch: %+v", outEph1)
	}
	eph2, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"code": "typeof tmp"},
	})
	if err != nil || eph2.IsError {
		t.Fatalf("ephemeral 2 failed: res=%+v err=%v", eph2, err)
	}
	outEph2 := decodeRunCodeOutput(t, eph2)
	if outEph2.Result != "undefined" || outEph2.SessionID == outEph1.SessionID {
		t.Fatalf("ephemeral 2 should be isolated: %+v vs %+v", outEph2, outEph1)
	}
	if srv.ActiveSessions() != 0 {
		t.Fatalf("ephemeral calls should leave 0 active named sessions, got %d", srv.ActiveSessions())
	}

	// 3. Named session two-turn README analysis.
	t1, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "analysis",
			"code":    "const failures = inputs.rows.filter(r => !r.ok)\nfailures.length",
			"inputs": map[string]any{
				"rows": []map[string]any{
					{"name": "parser", "ok": false},
					{"name": "queue", "ok": true},
				},
			},
		},
	})
	if err != nil || t1.IsError {
		t.Fatalf("named turn 1 failed: res=%+v err=%v", t1, err)
	}
	outT1 := decodeRunCodeOutput(t, t1)
	if outT1.Session != "analysis" || outT1.SessionID == "" || outT1.SessionRebuilt || outT1.Result != float64(1) {
		t.Fatalf("named turn 1 mismatch: %+v", outT1)
	}

	t2, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "analysis",
			"code":    "failures.map(r => r.name)",
		},
	})
	if err != nil || t2.IsError {
		t.Fatalf("named turn 2 failed: res=%+v err=%v", t2, err)
	}
	outT2 := decodeRunCodeOutput(t, t2)
	if outT2.SessionID != outT1.SessionID || !reflect.DeepEqual(outT2.Result, []any{"parser"}) {
		t.Fatalf("named turn 2 mismatch: %+v", outT2)
	}

	// 4. Preview, truncation, and background_logs surfaced through run_code.
	tPrev, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "analysis",
			"code": `
				setTimeout(() => console.log("bg-mcp-log"), 15);
				Promise.reject(new Error("bg-mcp-rej"));
				new Map([["k", 1]]);
			`,
		},
	})
	if err != nil || tPrev.IsError {
		t.Fatalf("preview turn failed: res=%+v err=%v", tPrev, err)
	}
	outPrev := decodeRunCodeOutput(t, tPrev)
	if !outPrev.Preview || !strings.Contains(outPrev.Result.(string), "Map") {
		t.Fatalf("expected preview:true Map string, got %+v", outPrev)
	}

	time.Sleep(50 * time.Millisecond)
	tBg, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "analysis",
			"code":    `"x".repeat(400)`,
		},
	})
	if err != nil || tBg.IsError {
		t.Fatalf("bg/trunc turn failed: res=%+v err=%v", tBg, err)
	}
	outBg := decodeRunCodeOutput(t, tBg)
	if !outBg.Truncated {
		t.Fatalf("expected truncated:true on >256B result, got %+v", outBg)
	}
	var sawBgLog, sawBgRej bool
	for _, entry := range outBg.BackgroundLogs {
		if strings.Contains(entry.Message, "bg-mcp-log") {
			sawBgLog = true
		}
		if strings.Contains(entry.Message, "bg-mcp-rej") {
			sawBgRej = true
		}
	}
	if !sawBgLog || !sawBgRej {
		t.Fatalf("expected bg timer log and rejection in background_logs, got %+v", outBg.BackgroundLogs)
	}

	// 5. Script errors (syntax + runtime) are structured tool errors (IsError:true), not protocol errors,
	// and keep the named session alive.
	tSyn, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "analysis",
			"code":    "const a = 1\nconst b = ;",
		},
	})
	if err != nil || !tSyn.IsError {
		t.Fatalf("syntax error should be tool IsError:true (no protocol err): res=%+v err=%v", tSyn, err)
	}
	outSyn := decodeRunCodeOutput(t, tSyn)
	if outSyn.Status != "syntax_error" || outSyn.Error == nil || outSyn.Error.Line != 2 || outSyn.Error.Column != 11 {
		t.Fatalf("syntax error details mismatch: %+v", outSyn)
	}

	tRun, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "analysis",
			"code":    "const ok = 1\nthrow new Error('script-boom')",
		},
	})
	if err != nil || !tRun.IsError {
		t.Fatalf("runtime error should be tool IsError:true: res=%+v err=%v", tRun, err)
	}
	outRun := decodeRunCodeOutput(t, tRun)
	if outRun.Status != "runtime_error" || outRun.Error == nil || outRun.Error.Line != 2 || !strings.Contains(outRun.Error.Message, "script-boom") {
		t.Fatalf("runtime error details mismatch: %+v", outRun)
	}

	// Schema validation errors (missing required `code`, wrong argument type) fail BEFORE reaching JS
	// with IsError:true and nil StructuredContent (never returning script RunCodeOutput);
	// unknown tool returns an MCP protocol-level error (err != nil).
	rMissing, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "analysis"},
	})
	if err != nil || !rMissing.IsError || rMissing.StructuredContent != nil {
		t.Fatalf("missing required 'code' should fail schema validation (IsError:true, nil StructuredContent): res=%+v err=%v", rMissing, err)
	}
	rBadType, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"code": 12345},
	})
	if err != nil || !rBadType.IsError || rBadType.StructuredContent != nil {
		t.Fatalf("non-string 'code' should fail schema validation (IsError:true, nil StructuredContent): res=%+v err=%v", rBadType, err)
	}
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "nonexistent_tool",
		Arguments: map[string]any{},
	}); err == nil {
		t.Fatalf("expected MCP protocol error for unknown tool")
	}

	// 6. Timeout destroys named session; next call on same name rebuilds with session_rebuilt:true and notice!
	tTO, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "analysis",
			"code":    "while (true) {}",
		},
	})
	if err != nil || !tTO.IsError {
		t.Fatalf("timeout should return tool IsError:true: res=%+v err=%v", tTO, err)
	}
	outTO := decodeRunCodeOutput(t, tTO)
	if outTO.Status != "timeout" || !outTO.SessionClosed || outTO.SessionID != outT1.SessionID {
		t.Fatalf("timeout output mismatch: %+v", outTO)
	}
	if srv.ActiveSessions() != 0 {
		t.Fatalf("timed-out session should be evicted, got ActiveSessions=%d", srv.ActiveSessions())
	}

	tRebuild, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "analysis",
			"code":    "typeof failures",
		},
	})
	if err != nil || tRebuild.IsError {
		t.Fatalf("post-timeout rebuild call failed: res=%+v err=%v", tRebuild, err)
	}
	outRebuild := decodeRunCodeOutput(t, tRebuild)
	if !outRebuild.SessionRebuilt || outRebuild.SessionID == "" || outRebuild.SessionID == outT1.SessionID ||
		outRebuild.Result != "undefined" || !strings.Contains(strings.ToLower(outRebuild.Notice), "lost") {
		t.Fatalf("rebuild output mismatch: %+v", outRebuild)
	}

	// Subsequent call after rebuild clears session_rebuilt and notice.
	tAfter, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "analysis",
			"code":    "1 + 1",
		},
	})
	if err != nil || tAfter.IsError {
		t.Fatalf("post-rebuild call failed: res=%+v err=%v", tAfter, err)
	}
	outAfter := decodeRunCodeOutput(t, tAfter)
	if outAfter.SessionRebuilt || outAfter.Notice != "" || outAfter.SessionID != outRebuild.SessionID {
		t.Fatalf("post-rebuild follow-up mismatch: %+v", outAfter)
	}

	// 7. --max-sessions cap (MaxSessions=2): "analysis" is #1, "second" is #2, "third" must fail cleanly.
	if r2, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "second", "code": "2"},
	}); err != nil || r2.IsError {
		t.Fatalf("second session failed: res=%+v err=%v", r2, err)
	}
	r3, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"session": "third", "code": "3"},
	})
	if err != nil || !r3.IsError {
		t.Fatalf("third session should fail with max_sessions_exceeded: res=%+v err=%v", r3, err)
	}
	outR3 := decodeRunCodeOutput(t, r3)
	if outR3.Status != "max_sessions_exceeded" {
		t.Fatalf("expected status max_sessions_exceeded, got %+v", outR3)
	}

	// 8. Omitted --modules-dir exposes zero modules.
	rNoMod, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"code": `require("helper")`},
	})
	if err != nil || !rNoMod.IsError {
		t.Fatalf("expected error requiring module when --modules-dir is omitted: res=%+v err=%v", rNoMod, err)
	}

	// Verify server stdout carried strictly valid JSON-RPC frames and zero stray logs.
	spyStdout.assertAllLinesValidJSONRPC(t)

	// 9. Clean shutdown closes all active sessions with zero leaked goroutines.
	cleanup()
	if srv.ActiveSessions() != 0 {
		t.Fatalf("expected 0 active sessions after shutdown, got %d", srv.ActiveSessions())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baselineGoroutines+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("possible goroutine leak after server shutdown: baseline=%d current=%d", baselineGoroutines, runtime.NumGoroutine())
}

func TestServer_ModulesDirMountAndSecurity(t *testing.T) {
	outerDir := t.TempDir()
	secretFile := filepath.Join(outerDir, "secret.js")
	if err := os.WriteFile(secretFile, []byte(`exports.secret = "leaked";`), 0o600); err != nil {
		t.Fatalf("write secret.js: %v", err)
	}

	modsDir := filepath.Join(outerDir, "mods")
	if err := os.MkdirAll(filepath.Join(modsDir, "greeter"), 0o755); err != nil {
		t.Fatalf("mkdir greeter: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(modsDir, "node_modules", "mathlib"), 0o755); err != nil {
		t.Fatalf("mkdir mathlib: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modsDir, "greeter", "index.js"), []byte(`
		const fmt = require("./fmt");
		exports.hello = (n) => fmt.wrap(n);
		exports.file = __filename;
	`), 0o600); err != nil {
		t.Fatalf("write greeter/index.js: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modsDir, "greeter", "fmt.js"), []byte(`
		exports.wrap = (n) => "hi:" + n;
	`), 0o600); err != nil {
		t.Fatalf("write greeter/fmt.js: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modsDir, "node_modules", "mathlib", "index.js"), []byte(`
		exports.add = (a, b) => a + b;
	`), 0o600); err != nil {
		t.Fatalf("write mathlib/index.js: %v", err)
	}

	// Optionally create an escaping symlink to verify symlink escape rejection when OS permits symlinks.
	symlinkCreated := false
	symlinkPath := filepath.Join(modsDir, "escape.js")
	if err := os.Symlink(secretFile, symlinkPath); err == nil {
		symlinkCreated = true
	}

	srv, err := New(Config{
		TrustMode:  true,
		ModulesDir: modsDir,
	})
	if err != nil {
		t.Fatalf("New with ModulesDir: %v", err)
	}
	cs, spyStdout, cleanup := connectTestClient(t, srv)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Both direct (<modsDir>/greeter) and <modsDir>/node_modules/mathlib resolve cleanly in virtual path space.
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"code": `
				const g = require("greeter");
				const m = require("mathlib");
				({ msg: g.hello("world"), file: g.file, sum: m.add(20, 22) })
			`,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("mounted modules failed: res=%+v err=%v", res, err)
	}
	out := decodeRunCodeOutput(t, res)
	want := map[string]any{
		"msg":  "hi:world",
		"file": "/node_modules/greeter/index.js",
		"sum":  float64(42),
	}
	if !reflect.DeepEqual(out.Result, want) {
		t.Fatalf("mounted modules result = %#v, want %#v", out.Result, want)
	}

	// Forbidden host paths must fail and NEVER leak the real host modsDir path.
	for _, bad := range []string{`/etc/passwd`, `C:\Windows\win.ini`, `../secret`} {
		rBad, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:      RunCodeToolName,
			Arguments: map[string]any{"code": "require(" + strconvQuote(bad) + ")"},
		})
		if err != nil || !rBad.IsError {
			t.Fatalf("expected error for require(%q): res=%+v err=%v", bad, rBad, err)
		}
		outBad := decodeRunCodeOutput(t, rBad)
		if outBad.Error == nil {
			t.Fatalf("expected structured error for %q", bad)
		}
		if strings.Contains(outBad.Error.Message, outerDir) || strings.Contains(outBad.Error.Message, modsDir) {
			t.Fatalf("error leaked host OS path for %q: %q", bad, outBad.Error.Message)
		}
	}

	if symlinkCreated {
		rSym, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:      RunCodeToolName,
			Arguments: map[string]any{"code": `require("escape")`},
		})
		if err != nil || !rSym.IsError {
			t.Fatalf("escaping symlink must be rejected: res=%+v err=%v", rSym, err)
		}
		outSym := decodeRunCodeOutput(t, rSym)
		if outSym.Error == nil || strings.Contains(outSym.Error.Message, outerDir) {
			t.Fatalf("symlink rejection missing error or leaked host path: %+v", outSym.Error)
		}
	}

	// Verify unit-level symlink/path confinement helper directly on all OSes.
	if isWithinDir(modsDir, secretFile) {
		t.Fatalf("isWithinDir(%q, %q) = true, want false", modsDir, secretFile)
	}
	if !isWithinDir(modsDir, filepath.Join(modsDir, "greeter", "index.js")) {
		t.Fatalf("isWithinDir should accept child path")
	}

	spyStdout.assertAllLinesValidJSONRPC(t)
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestEvictNamedSession_DoesNotMarkTimedOutIfAlreadyReplaced(t *testing.T) {
	srv, err := New(Config{TrustMode: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer srv.Close()

	s1, _, _, err := srv.acquireNamedSession("work")
	if err != nil {
		t.Fatalf("acquire s1: %v", err)
	}
	// Close s1 before evictNamedSession runs, then acquire a replacement s2.
	_ = s1.Close()
	s2, rebuilt, _, err := srv.acquireNamedSession("work")
	if err != nil || rebuilt || s2 == s1 {
		t.Fatalf("acquire s2: s2=%v rebuilt=%v err=%v", s2, rebuilt, err)
	}

	// Late eviction of stale s1 must neither evict s2 nor mark "work" as timedOut.
	srv.evictNamedSession("work", s1, true)
	if srv.ActiveSessions() != 1 {
		t.Fatalf("stale evict removed active replacement s2")
	}
	srv.mu.Lock()
	isMarked := srv.timedOut["work"]
	srv.mu.Unlock()
	if isMarked {
		t.Fatalf("stale evict marked replaced session 'work' as timedOut")
	}
}
