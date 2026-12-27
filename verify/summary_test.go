package verify

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Match the coding mount in verify/timings and check both paths into the
// real stdio server, including a flag explicitly restoring the default.
func TestMCPStartupSummaryBudget(t *testing.T) {
	bin, dir := buildSharedDoroBinary(t), t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte(`{"max_summary_bytes":64}`), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(extra ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		args := []string{"mcp", "--preset", "coding", "--workdir", ".", "--confine-workdir", "--no-archive"}
		proc := startRealMCPSubprocess(t, ctx, bin, isolatedEnv(t), dir, append(args, extra...)...)
		list, err := proc.session.ListTools(ctx, nil)
		if err != nil || len(list.Tools) != 1 {
			t.Fatalf("tools/list: %+v, %v", list, err)
		}
		index, _, ok := strings.Cut(list.Tools[0].Description, " Execute JavaScript")
		if !ok || !strings.Contains(index, "help.search(query)") || !strings.HasPrefix(proc.session.InitializeResult().Instructions, index+" ") {
			t.Fatalf("missing startup summary: %q", index)
		}
		if err := proc.CloseGracefully(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		return index
	}
	full := run()
	small := run("--config", path)
	override := run("--config", path, "--max-summary-bytes", "1024")
	t.Logf("coding: default=%d bytes, budget=64 emitted=%d bytes", len(full), len(small))
	if len(full) <= 64 || len(full) > 1024 || len(small) > 64 || full != override {
		t.Fatalf("default %q, file %q, override %q", full, small, override)
	}
}
