package verify

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/verify/evidence"
)

var (
	sharedDoroOnce  sync.Once
	sharedDoroBytes []byte
	sharedDoroErr   error
)

// verifyRepoRoot locates the repository root directory from verify/.
func verifyRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	root := filepath.Dir(wd)
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at repo root %q: %v", root, err)
	}
	return root
}

// buildSharedDoroBinary compiles the real doro CLI binary ONCE per test process
// with CGO_ENABLED=0 into a temporary directory, caches the compiled bytes in
// memory (immediately removing the build temp dir), and materializes a per-test
// copy inside t.TempDir() so nothing is ever left in the repository or leaked in
// the OS temp directory.
func buildSharedDoroBinary(t *testing.T) string {
	t.Helper()

	root := verifyRepoRoot(t)
	exeExt := ""
	if runtime.GOOS == "windows" {
		exeExt = ".exe"
	}

	sharedDoroOnce.Do(func() {
		tmpDir, err := os.MkdirTemp("", "doro-verify-build-*")
		if err != nil {
			sharedDoroErr = fmt.Errorf("mkdirtemp for doro build: %w", err)
			return
		}
		defer os.RemoveAll(tmpDir)

		outPath := filepath.Join(tmpDir, "doro"+exeExt)
		cmd := exec.Command("go", "build", "-o", outPath, ".")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			sharedDoroErr = fmt.Errorf("go build (CGO_ENABLED=0) failed: %w\n%s", err, string(out))
			return
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			sharedDoroErr = fmt.Errorf("read built doro binary: %w", err)
			return
		}
		sharedDoroBytes = raw
	})

	if sharedDoroErr != nil {
		t.Fatalf("buildSharedDoroBinary: %v", sharedDoroErr)
	}

	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "doro"+exeExt)
	if err := os.WriteFile(binPath, sharedDoroBytes, 0o755); err != nil {
		t.Fatalf("materialize doro binary into t.TempDir: %v", err)
	}
	return binPath
}

// isolatedEnv constructs a subprocess environment stripped of host API keys,
// DORO_* settings, proxy overrides, and user home config directories so tests
// never depend on or leak host credentials.
func isolatedEnv(t *testing.T, extra ...string) []string {
	t.Helper()
	fakeHome := t.TempDir()
	blockedPrefixes := []string{
		"DORO_",
		"OPENAI_",
		"ANTHROPIC_",
		"GEMINI_",
		"GOOGLE_API_KEY",
		"DEEPSEEK_",
		"OPENROUTER_",
		"AZURE_OPENAI_",
		"HTTP_PROXY=",
		"HTTPS_PROXY=",
		"ALL_PROXY=",
		"HOME=",
		"USERPROFILE=",
		"XDG_CONFIG_HOME=",
	}

	var env []string
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		skip := false
		for _, pfx := range blockedPrefixes {
			if strings.HasPrefix(upper, pfx) {
				skip = true
				break
			}
		}
		if !skip {
			env = append(env, kv)
		}
	}

	env = append(env,
		"HOME="+fakeHome,
		"USERPROFILE="+fakeHome,
		"XDG_CONFIG_HOME="+fakeHome,
		"NO_PROXY=127.0.0.1,localhost",
	)
	env = append(env, extra...)
	return env
}

// runDoroCmd runs the built doro binary with isolated environment and captures
// stdout, stderr, and exit code.
func runDoroCmd(ctx context.Context, bin string, env []string, dir, stdin string, args ...string) (stdout, stderr string, exitCode int, err error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	if dir != "" {
		cmd.Dir = dir
	}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	runErr := cmd.Run()
	if runErr != nil {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			return outBuf.String(), errBuf.String(), ee.ExitCode(), nil
		}
		return outBuf.String(), errBuf.String(), -1, runErr
	}
	return outBuf.String(), errBuf.String(), 0, nil
}

// syncBytesBuffer is a goroutine-safe bytes.Buffer for capturing subprocess streams.
type syncBytesBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBytesBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBytesBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBytesBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

// teeReadCloser wraps an io.ReadCloser and records all read bytes into dst.
type teeReadCloser struct {
	rc  io.ReadCloser
	dst *syncBytesBuffer
}

func (r *teeReadCloser) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	if n > 0 && r.dst != nil {
		_, _ = r.dst.Write(p[:n])
	}
	return n, err
}

func (r *teeReadCloser) Close() error {
	return r.rc.Close()
}

// assertPureJSONRPCStdout verifies every non-empty line emitted on stdout is a
// valid JSON-RPC 2.0 frame (zero non-protocol leakage on stdout).
func assertPureJSONRPCStdout(t *testing.T, raw []byte, label string) int {
	t.Helper()
	scanner := bufio.NewScanner(bytes.NewReader(raw))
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
			t.Fatalf("%s stdout line %d is not valid JSON: %v\nline=%q", label, lines, err, line)
		}
		if frame["jsonrpc"] != "2.0" {
			t.Fatalf("%s stdout line %d missing jsonrpc=2.0: %q", label, lines, line)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("%s scan stdout: %v", label, err)
	}
	if lines == 0 {
		t.Fatalf("%s expected at least 1 JSON-RPC frame on stdout", label)
	}
	return lines
}

// mcpSubprocess manages a real `doro mcp` subprocess connected to a local Go
// MCP stdio client with full raw stdout and stderr capture.
type mcpSubprocess struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    *teeReadCloser
	rawStdout *syncBytesBuffer
	stderr    *syncBytesBuffer
	client    *mcp.Client
	session   *mcp.ClientSession
	closed    bool
}

func startRealMCPSubprocess(t *testing.T, ctx context.Context, bin string, env []string, dir string, args ...string) *mcpSubprocess {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	if dir != "" {
		cmd.Dir = dir
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("mcp StdinPipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("mcp StdoutPipe: %v", err)
	}
	rawOut := &syncBytesBuffer{}
	stderrBuf := &syncBytesBuffer{}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start doro mcp subprocess: %v", err)
	}

	teeOut := &teeReadCloser{rc: stdoutPipe, dst: rawOut}
	client := mcp.NewClient(&mcp.Implementation{Name: "doro-verify-mcp-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, &mcp.IOTransport{
		Reader: teeOut,
		Writer: stdinPipe,
	}, nil)
	if err != nil {
		_ = stdinPipe.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("MCP client.Connect failed: %v (stderr=%q)", err, stderrBuf.String())
	}

	proc := &mcpSubprocess{
		cmd:       cmd,
		stdin:     stdinPipe,
		stdout:    teeOut,
		rawStdout: rawOut,
		stderr:    stderrBuf,
		client:    client,
		session:   cs,
	}
	t.Cleanup(func() {
		if !proc.closed {
			_ = proc.CloseGracefully(5 * time.Second)
		}
	})
	return proc
}

func (p *mcpSubprocess) CloseGracefully(timeout time.Duration) error {
	if p.closed {
		return nil
	}
	p.closed = true
	_ = p.session.Close()
	_ = p.stdin.Close()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- p.cmd.Wait()
	}()
	select {
	case err := <-waitCh:
		return err
	case <-time.After(timeout):
		_ = p.cmd.Process.Kill()
		err := <-waitCh
		_ = err
		return fmt.Errorf("doro mcp subprocess did not exit within %s", timeout)
	}
}

func decodeMCPOutput(t *testing.T, res *mcp.CallToolResult) mcpserver.RunCodeOutput {
	t.Helper()
	if res == nil {
		t.Fatal("nil CallToolResult")
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal StructuredContent: %v", err)
	}
	var out mcpserver.RunCodeOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal RunCodeOutput from %s: %v", string(raw), err)
	}
	return out
}

// verifyACPClient is an independent ACP client implementing acpsdk.Client
// for verifying `doro acp` subprocesses and in-process ACP parity.
type verifyACPClient struct {
	mu              sync.Mutex
	updates         []acpsdk.SessionNotification
	permissionReqs  []acpsdk.RequestPermissionRequest
	elicitationReqs []acpsdk.CreateElicitationRequest
	onPermission    func(ctx context.Context, req acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error)
	onElicitation   func(ctx context.Context, req acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error)
	onUpdate        func(n acpsdk.SessionNotification)
}

var _ acpsdk.Client = (*verifyACPClient)(nil)

func (c *verifyACPClient) SessionUpdate(_ context.Context, params acpsdk.SessionNotification) error {
	c.mu.Lock()
	c.updates = append(c.updates, params)
	cb := c.onUpdate
	c.mu.Unlock()
	if cb != nil {
		cb(params)
	}
	return nil
}

func (c *verifyACPClient) RequestPermission(ctx context.Context, params acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
	c.mu.Lock()
	c.permissionReqs = append(c.permissionReqs, params)
	fn := c.onPermission
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, params)
	}
	return acpsdk.RequestPermissionResponse{
		Outcome: acpsdk.RequestPermissionOutcome{
			Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: "allow_once"},
		},
	}, nil
}

func (c *verifyACPClient) CreateElicitation(ctx context.Context, params acpsdk.CreateElicitationRequest) (acpsdk.CreateElicitationResponse, error) {
	c.mu.Lock()
	c.elicitationReqs = append(c.elicitationReqs, params)
	fn := c.onElicitation
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, params)
	}
	return acpsdk.CreateElicitationResponse{
		Decline: &acpsdk.CreateElicitationDecline{Action: "decline"},
	}, nil
}

func (c *verifyACPClient) CompleteElicitation(context.Context, acpsdk.CompleteElicitationNotification) error {
	return nil
}

func (c *verifyACPClient) ReadTextFile(context.Context, acpsdk.ReadTextFileRequest) (acpsdk.ReadTextFileResponse, error) {
	return acpsdk.ReadTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsReadTextFile)
}

func (c *verifyACPClient) WriteTextFile(context.Context, acpsdk.WriteTextFileRequest) (acpsdk.WriteTextFileResponse, error) {
	return acpsdk.WriteTextFileResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodFsWriteTextFile)
}

func (c *verifyACPClient) CreateTerminal(context.Context, acpsdk.CreateTerminalRequest) (acpsdk.CreateTerminalResponse, error) {
	return acpsdk.CreateTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalCreate)
}

func (c *verifyACPClient) KillTerminal(context.Context, acpsdk.KillTerminalRequest) (acpsdk.KillTerminalResponse, error) {
	return acpsdk.KillTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalKill)
}

func (c *verifyACPClient) TerminalOutput(context.Context, acpsdk.TerminalOutputRequest) (acpsdk.TerminalOutputResponse, error) {
	return acpsdk.TerminalOutputResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalOutput)
}

func (c *verifyACPClient) ReleaseTerminal(context.Context, acpsdk.ReleaseTerminalRequest) (acpsdk.ReleaseTerminalResponse, error) {
	return acpsdk.ReleaseTerminalResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalRelease)
}

func (c *verifyACPClient) WaitForTerminalExit(context.Context, acpsdk.WaitForTerminalExitRequest) (acpsdk.WaitForTerminalExitResponse, error) {
	return acpsdk.WaitForTerminalExitResponse{}, acpsdk.NewMethodNotFound(acpsdk.ClientMethodTerminalWaitForExit)
}

func (c *verifyACPClient) snapshotUpdates() []acpsdk.SessionNotification {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]acpsdk.SessionNotification(nil), c.updates...)
}

func (c *verifyACPClient) text() string {
	var b strings.Builder
	for _, n := range c.snapshotUpdates() {
		if n.Update.AgentMessageChunk != nil && n.Update.AgentMessageChunk.Content.Text != nil {
			b.WriteString(n.Update.AgentMessageChunk.Content.Text.Text)
		}
	}
	return b.String()
}

func (c *verifyACPClient) resetUpdates() {
	c.mu.Lock()
	c.updates = nil
	c.mu.Unlock()
}

// acpSubprocess manages a real `doro acp` stdio subprocess connected to a local
// acp-go-sdk ClientSideConnection with raw stdout and stderr capture.
type acpSubprocess struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    *teeReadCloser
	rawStdout *syncBytesBuffer
	stderr    *syncBytesBuffer
	client    *verifyACPClient
	conn      *acpsdk.ClientSideConnection
	closed    bool
}

func startRealACPSubprocess(t *testing.T, bin string, env []string, dir string, args ...string) *acpSubprocess {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	if dir != "" {
		cmd.Dir = dir
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("acp StdinPipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("acp StdoutPipe: %v", err)
	}
	rawOut := &syncBytesBuffer{}
	stderrBuf := &syncBytesBuffer{}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start doro acp subprocess: %v", err)
	}

	teeOut := &teeReadCloser{rc: stdoutPipe, dst: rawOut}
	client := &verifyACPClient{}
	conn := acpsdk.NewClientSideConnection(client, stdinPipe, teeOut)
	conn.SetLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

	proc := &acpSubprocess{
		cmd:       cmd,
		stdin:     stdinPipe,
		stdout:    teeOut,
		rawStdout: rawOut,
		stderr:    stderrBuf,
		client:    client,
		conn:      conn,
	}
	t.Cleanup(func() {
		if !proc.closed {
			_ = proc.CloseAndWait(5 * time.Second)
		}
	})
	return proc
}

func (p *acpSubprocess) CloseAndWait(timeout time.Duration) error {
	if p.closed {
		return nil
	}
	p.closed = true
	_ = p.stdin.Close()
	_ = p.stdout.Close()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- p.cmd.Wait()
	}()
	select {
	case err := <-waitCh:
		return err
	case <-time.After(timeout):
		_ = p.cmd.Process.Kill()
		err := <-waitCh
		_ = err
		return fmt.Errorf("doro acp subprocess did not exit within %s (stderr=%q)", timeout, p.stderr.String())
	}
}

func decodeNDJSONEvents(t *testing.T, raw string) []agent.Event {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	events := make([]agent.Event, 0, len(lines))
	for i, line := range lines {
		var ev agent.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("NDJSON line %d invalid JSON %q: %v", i, line, err)
		}
		events = append(events, ev)
	}
	return events
}

func assertSingleTurnEnd(t *testing.T, events []agent.Event) *agent.TurnEndEvent {
	t.Helper()
	var found []*agent.TurnEndEvent
	for _, ev := range events {
		if ev.Type == agent.EventTurnEnd {
			if ev.TurnEnd == nil {
				t.Fatalf("turn_end event missing TurnEnd payload: %+v", ev)
			}
			found = append(found, ev.TurnEnd)
		}
	}
	if len(found) != 1 {
		t.Fatalf("turn_end count = %d, want exactly 1 (events=%+v)", len(found), events)
	}
	return found[0]
}

// Helper builders for OpenAI Responses SSE steps on httptest.Server.
func responsesToolCallStep(respID, callID, jsCode string, inTok, outTok int64) llm.MockStep {
	argsJSON, _ := json.Marshal(map[string]string{"code": jsCode})
	argsEscaped, _ := json.Marshal(string(argsJSON))
	completed := fmt.Sprintf(
		`{"type":"response.completed","response":{"id":%q,"model":"gpt-5","status":"completed","usage":{"input_tokens":%d,"output_tokens":%d}}}`,
		respID, inTok, outTok,
	)
	return llm.MockStep{
		Chunks: []llm.MockChunk{
			{Event: "response.output_item.added", Data: fmt.Sprintf(`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_%s","type":"function_call","status":"in_progress","call_id":%q,"name":"run_code","arguments":""}}`, callID, callID)},
			{Event: "response.function_call_arguments.done", Data: fmt.Sprintf(`{"type":"response.function_call_arguments.done","item_id":"fc_%s","output_index":0,"arguments":%s}`, callID, string(argsEscaped))},
			{Event: "response.output_item.done", Data: fmt.Sprintf(`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_%s","type":"function_call","status":"completed","call_id":%q,"name":"run_code","arguments":%s}}`, callID, callID, string(argsEscaped))},
			{Event: "response.completed", Data: completed},
		},
	}
}

func responsesTextStep(respID, text string, inTok, outTok int64) llm.MockStep {
	deltaEscaped, _ := json.Marshal(text)
	completed := fmt.Sprintf(
		`{"type":"response.completed","response":{"id":%q,"model":"gpt-5","status":"completed","usage":{"input_tokens":%d,"output_tokens":%d}}}`,
		respID, inTok, outTok,
	)
	return llm.MockStep{
		Chunks: []llm.MockChunk{
			{Event: "response.output_text.delta", Data: fmt.Sprintf(`{"type":"response.output_text.delta","item_id":"msg_%s","output_index":0,"content_index":0,"delta":%s}`, respID, string(deltaEscaped))},
			{Event: "response.completed", Data: completed},
		},
	}
}

func responsesThinkingAndToolCallStep(respID, callID, thinking, prefixText, jsCode string, inTok, outTok int64) llm.MockStep {
	argsJSON, _ := json.Marshal(map[string]string{"code": jsCode})
	argsEscaped, _ := json.Marshal(string(argsJSON))
	thinkEscaped, _ := json.Marshal(thinking)
	prefixEscaped, _ := json.Marshal(prefixText)
	completed := fmt.Sprintf(
		`{"type":"response.completed","response":{"id":%q,"model":"gpt-5","status":"completed","usage":{"input_tokens":%d,"output_tokens":%d}}}`,
		respID, inTok, outTok,
	)
	return llm.MockStep{
		Chunks: []llm.MockChunk{
			{Event: "response.reasoning_summary_text.delta", Data: fmt.Sprintf(`{"type":"response.reasoning_summary_text.delta","item_id":"rs_%s","output_index":0,"summary_index":0,"delta":%s}`, respID, string(thinkEscaped))},
			{Event: "response.output_text.delta", Data: fmt.Sprintf(`{"type":"response.output_text.delta","item_id":"msg_%s","output_index":1,"content_index":0,"delta":%s}`, respID, string(prefixEscaped))},
			{Event: "response.output_item.added", Data: fmt.Sprintf(`{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_%s","type":"function_call","status":"in_progress","call_id":%q,"name":"run_code","arguments":""}}`, callID, callID)},
			{Event: "response.function_call_arguments.done", Data: fmt.Sprintf(`{"type":"response.function_call_arguments.done","item_id":"fc_%s","output_index":2,"arguments":%s}`, callID, string(argsEscaped))},
			{Event: "response.output_item.done", Data: fmt.Sprintf(`{"type":"response.output_item.done","output_index":2,"item":{"id":"fc_%s","type":"function_call","status":"completed","call_id":%q,"name":"run_code","arguments":%s}}`, callID, callID, string(argsEscaped))},
			{Event: "response.completed", Data: completed},
		},
	}
}

// startDynamicResponsesServer starts a local httptest.Server speaking OpenAI
// Responses SSE where each incoming request body can be inspected dynamically
// (e.g., to echo back the latest function_call_output from the wire request).
func startDynamicResponsesServer(t *testing.T, fn func(step int, rawBody []byte, w http.ResponseWriter)) (*httptest.Server, *[]json.RawMessage) {
	t.Helper()
	var (
		mu       sync.Mutex
		step     int
		recorded []json.RawMessage
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		step++
		cur := step
		recorded = append(recorded, append(json.RawMessage(nil), body...))
		mu.Unlock()
		fn(cur, body, w)
	}))
	t.Cleanup(srv.Close)
	return srv, &recorded
}

func writeSSEChunks(w http.ResponseWriter, chunks []llm.MockChunk) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for _, ch := range chunks {
		if ch.Event != "" {
			_, _ = fmt.Fprintf(w, "event: %s\n", ch.Event)
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", ch.Data)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// extractLastResponsesToolOutput pulls the most recent function_call_output
// payload from an OpenAI Responses API JSON request body.
func extractLastResponsesToolOutput(rawBody []byte) string {
	var parsed struct {
		Input []struct {
			Type   string `json:"type"`
			Output string `json:"output"`
		} `json:"input"`
	}
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return ""
	}
	for i := len(parsed.Input) - 1; i >= 0; i-- {
		if parsed.Input[i].Type == "function_call_output" {
			return parsed.Input[i].Output
		}
	}
	return ""
}

// startLocalDownstreamHTTPMCPServer starts a local Streamable HTTP MCP server
// for C10 downstream `--mcp-server` verification.
func startLocalDownstreamHTTPMCPServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "verify-downstream-calc",
		Version: "1.0.0",
	}, nil)

	type addArgs struct {
		A int `json:"a"`
		B int `json:"b"`
	}
	type addOut struct {
		Sum int `json:"sum"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "add",
		Description: "Add two integers",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in addArgs) (*mcp.CallToolResult, addOut, error) {
		return nil, addOut{Sum: in.A + in.B}, nil
	})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts
}

// recordProtocolEvidence records a sanitized evidence entry into evidence.Default().
// If the test failed, Status is automatically downgraded to StatusFail.
func recordProtocolEvidence(t *testing.T, rec evidence.Record) {
	t.Helper()
	if rec.Status == "" {
		rec.Status = evidence.StatusPass
	}
	if t.Failed() {
		rec.Status = evidence.StatusFail
		if rec.Attribution == nil {
			rec.Attribution = &evidence.AttributionRecord{
				Category: evidence.AttrUnknown,
				Summary:  fmt.Sprintf("%s failed during verification (%s)", rec.ID, t.Name()),
			}
		}
	}
	evidence.Default().Record(rec)
}

// guardCanonicalEvidence registers a t.Cleanup fallback so that if a test or
// subtest terminates early via t.Fatalf before recording an explicit evidence
// entry, a StatusFail record (with AttrUnknown) is still written to the report.
func guardCanonicalEvidence(t *testing.T, id string, layer evidence.Layer, runIndex int, entry, expected string) {
	t.Helper()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		if evidence.Default().HasFailedRecord(id, layer, runIndex, entry) {
			return
		}
		repro := fmt.Sprintf("go test -count=1 ./verify -run '^TestVerify_%s$'", id)
		if layer == evidence.LayerL2 {
			repro = fmt.Sprintf("DORO_VERIFY_LIVE=1 DORO_VERIFY_LIVE_SCENARIOS=%s go test -count=1 ./verify -run '^TestVerify_L2_LiveEvaluation$'", id)
		}
		evidence.Default().Record(evidence.Record{
			ID:           id,
			Layer:        layer,
			RunIndex:     runIndex,
			Status:       evidence.StatusFail,
			Env:          evidence.EnvSnapshot{Entry: entry},
			Expected:     expected,
			Actual:       fmt.Sprintf("%s aborted early via test failure (%s)", id, t.Name()),
			ReproCommand: repro,
			Attribution: &evidence.AttributionRecord{
				Category: evidence.AttrUnknown,
				Summary:  fmt.Sprintf("%s failed before emitting explicit evidence record (%s)", id, t.Name()),
			},
		})
	})
}
