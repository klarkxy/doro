package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPDebugRecorderFollowsBuildTag(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "mcp-usage.jsonl")
	rec := debuglog.Open(logPath, debuglog.Meta{
		Mode:    "mcp",
		Version: "test",
		Presets: []string{"coding"},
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
	<-serveErr
	_ = rec.Close()

	if !debuglog.Enabled {
		if _, err := os.Stat(logPath); !os.IsNotExist(err) {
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
