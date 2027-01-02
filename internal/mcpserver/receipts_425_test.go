package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestFix425_MCPRunCodeReceiptsAndBeat1Omission(t *testing.T) {
	wsDir := t.TempDir()
	const synthSecret = "mcp-rcpt-secret-token-778899"
	scrubber := secrets.NewSecretScrubber(synthSecret)

	built, err := hostcap.Build(context.Background(), hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		TrustMode:      true,
		SecretValues:   []string{synthSecret},
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	// Mount a slow mutating native helper on the static registry to trigger a deterministic timeout unknown write.
	sr := built.Static
	if sr == nil {
		t.Fatalf("expected non-nil Static from hostcap.Build")
	}
	if err := sr.RegisterNative("slowmut", map[string]any{
		"hang": mode.NewFunc("slowmut.hang", func(ctx context.Context, _ []any) (any, error) {
			h := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, "secret_"+synthSecret+".txt")
			h.MarkStarted(nil)
			<-ctx.Done()
			return nil, ctx.Err()
		}),
	}); err != nil {
		t.Fatalf("RegisterNative slowmut: %v", err)
	}

	srv, err := New(Config{
		TrustMode:      true,
		HostCaps:       hostcap.HostCaps{FS: hostcap.FSReadWrite},
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		Modules:        built.Registry,
		ArchiveDir:     t.TempDir(),
		DisableReaper:  true,
		InterruptGrace: 200 * time.Millisecond,
		Secrets:        scrubber,
	})
	if err != nil {
		t.Fatalf("mcpserver.New: %v", err)
	}
	defer srv.Close()

	client, spyStdout, cleanup := connectTestClient(t, srv)
	defer func() {
		cleanup()
		spyStdout.assertAllLinesValidJSONRPC(t)
	}()

	// 1. Ephemeral run_code returns receipts with mutated_paths.
	ephRes, err := client.CallTool(context.Background(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"code": `const fsp = require("node:fs/promises"); await fsp.writeFile("ephemeral.txt", "hello", "utf8"); "ok"`,
		},
	})
	if err != nil {
		t.Fatalf("ephemeral CallTool: %v", err)
	}
	ephOut := decodeRunCodeOutput(t, ephRes)
	if ephOut.Receipts == nil || ephOut.Receipts.Total == 0 {
		t.Fatalf("expected non-empty receipts on ephemeral fs.write, got %+v", ephOut)
	}
	if len(ephOut.Receipts.MutatedPaths) == 0 {
		t.Fatalf("expected mutated_paths on ephemeral fs.write, got %+v", ephOut.Receipts)
	}

	// 2. Named session fs.write returns receipts.
	namedRes, err := client.CallTool(context.Background(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "work",
			"code":    `const fsp = require("node:fs/promises"); await fsp.writeFile("named.txt", "v1", "utf8"); "saved"`,
		},
	})
	if err != nil {
		t.Fatalf("named CallTool: %v", err)
	}
	namedOut := decodeRunCodeOutput(t, namedRes)
	if namedOut.Receipts == nil || len(namedOut.Receipts.MutatedPaths) == 0 {
		t.Fatalf("expected receipts with mutated_paths on named fs.write, got %+v", namedOut)
	}

	// 3. Named session timeout during in-flight mutating op sets HasUnknownWrite, redacts secrets, and adds notice.
	shortMS := int64(120)
	toRes, err := client.CallTool(context.Background(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session":    "work",
			"timeout_ms": shortMS,
			"code":       `const sm = require("slowmut"); await sm.hang();`,
		},
	})
	if err != nil {
		t.Fatalf("timeout CallTool: %v", err)
	}
	toOut := decodeRunCodeOutput(t, toRes)
	if toOut.Receipts == nil || !toOut.Receipts.HasUnknownWrite {
		t.Fatalf("expected HasUnknownWrite receipt on timed-out mutating op, got %+v", toOut)
	}
	rawJSON, _ := json.Marshal(toOut)
	if strings.Contains(string(rawJSON), synthSecret) {
		t.Fatalf("secret leaked in MCP receipts output: %s", string(rawJSON))
	}
	if !strings.Contains(toOut.Notice, "unknown outcome") {
		t.Fatalf("expected unknown outcome notice on timed-out mutating op, got %q", toOut.Notice)
	}

	// 4. Archive named session, externally edit arch.txt, and verify Beat-1 session_archived wake has Receipts == nil
	//    AND surfaces reconciliation notice!
	archWriteRes, err := client.CallTool(context.Background(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "arch",
			"code":    `await require("node:fs/promises").writeFile("arch.txt", "v1", "utf8"); "ok"`,
		},
	})
	if err != nil || archWriteRes.IsError {
		t.Fatalf("arch write CallTool: err=%v res=%+v", err, archWriteRes)
	}
	archKey := host.SessionKey{Namespace: srv.namespace, Name: "arch"}
	srv.hostMgr.MarkUnknownReceipt(archKey)
	if _, err := srv.hostMgr.Archive(context.Background(), archKey, host.ArchiveReasonManual); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "arch.txt"), []byte("external-v2"), 0o600); err != nil {
		t.Fatalf("external edit arch.txt: %v", err)
	}

	beat1Res, err := client.CallTool(context.Background(), &mcp.CallToolParams{
		Name: RunCodeToolName,
		Arguments: map[string]any{
			"session": "arch",
			"code":    `await require("node:fs/promises").writeFile("should_not_run.txt", "x", "utf8");`,
		},
	})
	if err != nil {
		t.Fatalf("Beat-1 CallTool: %v", err)
	}
	beat1Out := decodeRunCodeOutput(t, beat1Res)
	if beat1Out.Status != string(host.StatusSessionArchived) {
		t.Fatalf("expected session_archived Beat-1 status, got %+v", beat1Out)
	}
	if beat1Out.Receipts != nil {
		t.Fatalf("Beat-1 session_archived wake must omit Receipts (zero code executed), got %+v", beat1Out.Receipts)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "should_not_run.txt")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("Beat-1 wake unexpectedly executed user code!")
	}
	if !strings.Contains(beat1Out.Notice, "arch.txt") {
		t.Fatalf("expected Beat-1 notice to report reconciled external edit to arch.txt, got %q", beat1Out.Notice)
	}
}
