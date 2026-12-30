package cli

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (r *doctorReport) stdio() {
	exe, err := os.Executable()
	if err != nil {
		r.fail("mcp stdio", "Cannot locate this executable. Check the installation.")
		return
	}
	parent, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	// Resolve only our own binary. No shell, PATH lookup, user-supplied
	// options, presets, local modules or downstream MCP servers.
	cmd := exec.CommandContext(ctx, exe, "mcp", "--no-archive", "--timeout", "3s")
	r.probeMCP(ctx, cmd)
}

func (r *doctorReport) probeMCP(ctx context.Context, cmd *exec.Cmd) {
	dir, err := os.MkdirTemp("", "doro-doctor-*")
	if err != nil {
		r.fail("mcp stdio", "Check temporary directory permissions and free space.")
		return
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			r.fail("mcp cleanup", "Check temporary directory permissions and file locks.")
		}
	}()
	root, err := filepath.Abs(dir)
	if err != nil {
		r.fail("mcp stdio", "Use an absolute, accessible temporary directory.")
		return
	}
	cmd.Dir = root
	// An allowlist also excludes provider credentials, DORO_CONFIG, debug
	// logging and user-specific startup options. os/exec adds SYSTEMROOT
	// where Windows needs it. Child stderr is discarded by default.
	cmd.Env = []string{
		"HOME=" + root, "USERPROFILE=" + root, "APPDATA=" + root, "LOCALAPPDATA=" + root,
		"XDG_CONFIG_HOME=" + root, "TMPDIR=" + root, "TMP=" + root, "TEMP=" + root,
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "doro-doctor", Version: "1"},
		&mcp.ClientOptions{Logger: slog.New(slog.DiscardHandler)})
	// CommandTransport owns Wait, including on handshake failure. Closing
	// stdin allows normal shutdown. CommandContext also bounds a stuck child.
	transport := &mcp.CommandTransport{Command: cmd, TerminateDuration: 2 * time.Second}
	// Exercise initialize + initialized even on SDKs supporting server/discover.
	session, err := client.Connect(ctx, transport, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		r.mcpFailure(ctx, "mcp initialize", "Check subprocess permissions and ensure stdout carries only MCP frames.")
		r.skip("mcp tools / run_code / reuse", "Requires a successful handshake.")
		return
	}
	defer func() {
		if err := session.Close(); err != nil || ctx.Err() != nil {
			r.mcpFailure(ctx, "mcp shutdown", "Check whether the server exits cleanly on stdin EOF.")
		}
	}()
	init := session.InitializeResult()
	if init == nil || init.ServerInfo == nil || init.ServerInfo.Name != "doro" || init.ProtocolVersion == "" {
		r.fail("mcp initialize", "Unexpected server identity or protocol. Check this build.")
		r.skip("mcp tools / run_code / reuse", "Requires a successful handshake.")
		return
	}
	r.pass("mcp initialize", "Isolated stdio handshake completed.")

	tools, err := session.ListTools(ctx, nil)
	if err != nil || tools == nil || tools.NextCursor != "" || len(tools.Tools) != 1 ||
		tools.Tools[0] == nil || tools.Tools[0].Name != mcpserver.RunCodeToolName {
		r.mcpFailure(ctx, "mcp tools", "Expected exactly run_code. Check MCP tool registration in this build.")
		r.skip("mcp run_code / reuse", "Requires tool discovery.")
		return
	}
	r.pass("mcp tools", "Discovered only run_code.")
	first, ok := doctorTurn(ctx, session, `let count = 41; const avail = require.available(); const allowed = new Set(["session","assert","child_process","events","os","path","process","stream","string_decoder","timers","tty","url","util"]); avail.includes("session") && avail.every(n => allowed.has(n)) && count`, 41)
	if !ok || first.TurnSeq != 1 || first.VMGeneration != 1 {
		r.mcpFailure(ctx, "mcp run_code", "Check the default module set and structured run_code response.")
		r.skip("mcp reuse", "Requires a successful first turn.")
		return
	}
	r.pass("mcp run_code", "First turn succeeded without user modules.")
	second, ok := doctorTurn(ctx, session, "count + 1", 42)
	if !ok || second.SessionID != first.SessionID || second.VMGeneration != first.VMGeneration || second.TurnSeq != 2 {
		r.mcpFailure(ctx, "mcp reuse", "Check named window state, session identity and turn numbering.")
		return
	}
	r.pass("mcp reuse", "Same named window retained state across two turns.")
}

func (r *doctorReport) mcpFailure(ctx context.Context, check, remedy string) {
	if ctx.Err() != nil {
		remedy = "Timed out or interrupted. Check local startup latency and retry."
	}
	r.fail(check, remedy)
}

func doctorTurn(ctx context.Context, session *mcp.ClientSession, code string, want float64) (mcpserver.RunCodeOutput, bool) {
	var out mcpserver.RunCodeOutput
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      mcpserver.RunCodeToolName,
		Arguments: mcpserver.RunCodeInput{Code: code, Session: "doctor"},
	})
	if err != nil || result == nil || result.IsError {
		return out, false
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil || json.Unmarshal(data, &out) != nil {
		return out, false
	}
	return out, out.Session == "doctor" && out.SessionID != "" && out.Status == string(mode.StatusCompleted) &&
		out.Error == nil && out.HasResult && !out.IsNull && !out.IsUndefined && out.Result == want && !out.SessionRebuilt && !out.SessionClosed
}
