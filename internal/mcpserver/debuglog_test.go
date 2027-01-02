package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPHostCallProfile(t *testing.T) {
	dir := t.TempDir()
	if err := writeFileForTest(dir, "input.txt", "synthetic text"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	rec := debuglog.Open(path, debuglog.Meta{Mode: "mcp"}, nil)
	defer rec.Close()
	build, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{WorkDir: dir, ConfineWorkDir: true, CompatLegacyFS: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer build.Close()
	srv, err := New(Config{
		TrustMode: true, DebugRecorder: rec, Modules: build.Registry, WorkDirs: []string{dir},
		BootstrapScripts: build.BootstrapScripts, DisableArchive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	for _, code := range []string{
		"await Promise.all([fs.read('input.txt'),fs.read('input.txt'),fs.read('absent.txt').catch(()=>false)]); 42",
		"6*7",
	} {
		_, out, err := srv.handleRunCode(t.Context(), nil, RunCodeInput{Session: "test", Code: code})
		if err != nil || out.Status != "completed" {
			t.Fatalf("run: %+v, %v", out, err)
		}
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	if !debuglog.Enabled {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("release must not write debug data: %v", err)
		}
		return
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	var first, second debuglog.Record
	for _, r := range []*debuglog.Record{&first, &second} {
		if err := dec.Decode(r); err != nil {
			t.Fatal(err)
		}
		if r.Profile == nil || r.Profile.ActiveUS < 0 || r.Profile.ActiveUS/1000 > r.DurationMS {
			t.Fatalf("invalid timing: %+v", r.Profile)
		}
	}
	calls := first.Profile.Operations["fs.read"]
	if len(first.Profile.Operations) != 1 || calls.Calls != 3 || calls.Errors != 1 || calls.Pending != 0 || calls.MaxUS > calls.TotalUS {
		t.Fatalf("first turn: %+v", first.Profile)
	}
	if len(second.Profile.Operations) != 0 || second.Profile.ActiveUS != 0 {
		t.Fatalf("leaked to next turn: %+v", second.Profile)
	}
}

func TestMCPDebugRecorderFollowsBuildTag(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "mcp-usage.jsonl")
	rec := debuglog.Open(logPath, debuglog.Meta{
		Mode:     "mcp",
		Version:  "test",
		HostCaps: []string{"fs", "exec", "env"},
	}, nil)
	defer func() { _ = rec.Close() }()

	srv, err := New(Config{
		TrustMode:     true,
		DebugRecorder: rec,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.ServeTransport(ctx, serverTransport)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	// 1. Ephemeral success
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"code":   "inputs.x + 1",
			"inputs": map[string]any{"x": 41},
		},
	}); err != nil {
		t.Fatalf("ephemeral CallTool: %v", err)
	}

	// 2. Named session runtime error
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "s1",
			"code":    `throw new Error("mcp boom")`,
		},
	}); err != nil {
		t.Fatalf("named error CallTool: %v", err)
	}

	cancel()
	err = <-serveErr
	_ = err
	_ = rec.Close()

	if !debuglog.Enabled {
		if _, err := os.Stat(logPath); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("release build must not write %q (err=%v)", logPath, err)
		}
		return
	}

	f, err := os.Open(logPath)
	if err != nil {
		t.Fatalf("open debug log: %v", err)
	}
	defer f.Close()

	var recs []debuglog.Record
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r debuglog.Record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("unmarshal record: %v", err)
		}
		recs = append(recs, r)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("got %d records, want 2", len(recs))
	}
	if recs[0].Mode != "mcp" || recs[0].Status != "completed" || recs[0].ResultPreview != "42" || !recs[0].SessionClosed {
		t.Fatalf("unexpected record[0]: %+v", recs[0])
	}
	if recs[1].Session != "s1" || !recs[1].IsError || recs[1].ErrorMessage != "Error: mcp boom" {
		t.Fatalf("unexpected record[1]: %+v", recs[1])
	}
}
