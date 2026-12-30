// Package timings runs fixed, offline run_code workloads against a real doro binary.
package timings

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const protocol = "2025-11-25"

// A Call covers one request, including JSON encoding and receipt decoding.
// WaitReadUS overlaps server work. Neither it nor its residual is wire latency.
type Call struct {
	ID            string       `json:"id"`
	Status        string       `json:"status"`
	ElapsedUS     int64        `json:"elapsed_us"`
	EncodeUS      int64        `json:"encode_us"`
	WriteUS       int64        `json:"write_us"`
	MarkerWaitUS  int64        `json:"marker_wait_us,omitempty"`
	WaitReadUS    int64        `json:"wait_read_us"`
	DecodeUS      int64        `json:"decode_us"`
	Sent          int64        `json:"sent_bytes"`
	Received      int64        `json:"received_bytes"`
	Truncated     bool         `json:"truncated"`
	TurnSeq       int64        `json:"turn_seq"`
	Generation    int          `json:"vm_generation"`
	ProfileStatUS *int64       `json:"profile_stat_us,omitempty"`
	Debug         *observation `json:"debug,omitempty"`

	// Private reference data for pairing logs and external host receipts.
	logEnd    int64
	expected  *int
	sessionID string
}

type client struct {
	in        io.Writer
	out       *bufio.Reader
	startupUS int64
	calls     map[string]*Call
	logPath   string
	logEnd    int64
}

func removeLog(path string) error {
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// One isolated process per cold start or archive restart. Only the fixture
// directory is mounted. Never inherit a user's DORO_DEBUG_LOG, keys or config.
func withServer(ctx context.Context, bin *measuredBinary, dir string, profile bool, run func(*client) error) (err error) {
	if err := bin.check(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	work := filepath.Join(dir, "work")
	cmd := exec.CommandContext(ctx, bin.path, "mcp", "--cap", "fs,exec", "--compat-legacy-fs", "--confine-workdir",
		"--workdir", ".", "--archive-dir", filepath.Join(dir, "archive"))
	cmd.Dir = work
	cmd.Env = []string{"HOME=" + dir, "USERPROFILE=" + dir, "APPDATA=" + dir, "XDG_CONFIG_HOME=" + dir,
		"TEMP=" + dir, "TMP=" + dir, "TMPDIR=" + dir}
	var logPath string
	if profile {
		logPath = filepath.Join(dir, "debug.jsonl")
		// The recorder appends. Discard any stale private log before launch
		// and clean up after Wait, including failed exchanges and joins.
		if err := removeLog(logPath); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, removeLog(logPath)) }()
		cmd.Env = append(cmd.Env, debuglog.EnvDebugLog+"="+logPath)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	start := now()
	if err := cmd.Start(); err != nil {
		return err
	}
	c := &client{in: in, out: bufio.NewReader(out), calls: make(map[string]*Call), logPath: logPath}
	err = c.initialize()
	c.startupUS = now().Sub(start).Microseconds()
	if err == nil {
		err = bin.check()
	}
	if err == nil {
		err = run(c)
	}
	// EOF triggers a graceful archive. On a failed exchange, do not hang on
	// a full pipe or a JS turn that is still running.
	if err != nil {
		cancel()
	}
	_ = in.Close()
	waitErr := cmd.Wait()
	if err != nil {
		return err
	}
	if waitErr != nil {
		return fmt.Errorf("doro mcp exit: %w", waitErr)
	}
	if !profile {
		return nil
	}
	f, err := os.Open(logPath)
	if err != nil {
		return errors.New("missing MCP profile: build doro with -tags debug")
	}
	return errors.Join(join(f, cmd.Process.Pid, c.calls), f.Close())
}

// The benchmark is single-flight. Use the SDK parameter types but frame
// these two RPCs directly to own the ID, clocks and exact newline byte counts.
type frame struct {
	Version string `json:"jsonrpc"`
	ID      string `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type reply struct {
	Version string              `json:"jsonrpc"`
	ID      string              `json:"id"`
	Error   *struct{ Code int } `json:"error"`
	Result  struct {
		Protocol string                  `json:"protocolVersion"`
		Output   mcpserver.RunCodeOutput `json:"structuredContent"`
		IsError  bool                    `json:"isError"`
	} `json:"result"`
}

func (c *client) initialize() error {
	args := mcp.InitializeParams{
		ProtocolVersion: protocol, Capabilities: &mcp.ClientCapabilities{},
		ClientInfo: &mcp.Implementation{Name: "doro-timings", Version: "1"},
	}
	r, err := c.exchange(&Call{ID: "init"}, "initialize", args, nil)
	if err != nil {
		return err
	}
	if r.Error != nil || r.Result.Protocol != protocol {
		return errors.New("MCP initialization failed or protocol mismatch")
	}
	return c.send(&Call{}, "", "notifications/initialized", struct{}{})
}

func (c *client) send(m *Call, id, method string, params any) error {
	start := now()
	b, err := json.Marshal(frame{"2.0", id, method, params})
	if err != nil {
		return err
	}
	b = append(b, '\n')
	encoded := now()
	n, err := c.in.Write(b)
	m.EncodeUS += encoded.Sub(start).Microseconds()
	m.WriteUS += now().Sub(encoded).Microseconds()
	m.Sent += int64(n)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}

func (c *client) exchange(m *Call, method string, params any, afterWrite func(*Call) error) (reply, error) {
	var r reply
	start := now()
	if err := c.send(m, m.ID, method, params); err != nil {
		return r, err
	}
	if afterWrite != nil {
		if err := afterWrite(m); err != nil {
			return r, err
		}
	}
	wait := now()
	b, err := c.out.ReadBytes('\n')
	received := now()
	if err != nil {
		return r, fmt.Errorf("read %s response: %w", method, err)
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, errors.New("invalid MCP response")
	}
	end := now()
	if r.Version != "2.0" || r.ID != m.ID {
		return r, errors.New("unexpected MCP response ID or version")
	}
	m.Received = int64(len(b))
	m.WaitReadUS = received.Sub(wait).Microseconds()
	m.DecodeUS = end.Sub(received).Microseconds()
	m.ElapsedUS = end.Sub(start).Microseconds()
	return r, nil
}

// call accepts the fixture's explicit named sessions only. A wake notice
// need not have a result, so each scenario checks its own output contract.
func (c *client) call(id string, args mcpserver.RunCodeInput, afterWrite func(*Call) error) (*Call, mcpserver.RunCodeOutput, error) {
	m := &Call{ID: id}
	if c.calls[id] != nil {
		return nil, mcpserver.RunCodeOutput{}, errors.New("duplicate call ID")
	}
	r, err := c.exchange(m, "tools/call", mcp.CallToolParams{Name: mcpserver.RunCodeToolName, Arguments: args}, afterWrite)
	out := r.Result.Output
	if err != nil {
		return nil, out, err
	}
	if r.Error != nil {
		return nil, out, fmt.Errorf("%s: RPC error %d", id, r.Error.Code)
	}
	if out.Session != args.Session || out.SessionID == "" || out.Status == "" ||
		r.Result.IsError != (out.Status != "completed" && out.Status != "session_archived") {
		return nil, out, fmt.Errorf("%s: inconsistent run_code receipt", id)
	}
	// #148 appends the record synchronously before returning the RPC.
	// No next request can start until we capture this ID's exact log end.
	// Keep this instrumentation outside the RPC clock and off by default.
	if c.logPath != "" {
		start := now()
		info, err := os.Stat(c.logPath)
		statUS := now().Sub(start).Microseconds()
		m.ProfileStatUS = &statUS
		if err != nil {
			return nil, out, errors.New("missing MCP profile: build doro with -tags debug")
		}
		if info.Size() <= c.logEnd {
			return nil, out, fmt.Errorf("%s: debug log did not advance", id)
		}
		c.logEnd = info.Size()
		m.logEnd = c.logEnd
	}
	m.Status, m.Truncated, m.sessionID = out.Status, out.Truncated, out.SessionID
	m.TurnSeq, m.Generation = out.TurnSeq, out.VMGeneration
	c.calls[id] = m
	return m, out, nil
}
