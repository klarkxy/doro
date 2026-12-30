package verify

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Run the published JS verbatim over stdio, then remove the source before
// asking the same named VM for a slice. No external service is needed.
func TestDoroModeLargeResults(t *testing.T) {
	bin, work := buildSharedDoroBinary(t), t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	p := startRealMCPSubprocess(t, ctx, bin, isolatedEnv(t), work,
		"mcp", "--cap", "fs:read", "--workdir", ".", "--confine-workdir", "--no-archive")
	run := func(session, code string) mcpserver.RunCodeOutput {
		t.Helper()
		res, err := p.session.CallTool(ctx, &mcp.CallToolParams{
			Name: "run_code", Arguments: map[string]any{"session": session, "code": code},
		})
		if err != nil {
			t.Fatal(err)
		}
		out := decodeMCPOutput(t, res)
		if res.IsError || out.Status != "completed" || !out.HasResult || out.Truncated || out.Preview ||
			out.SessionID == "" || (session != "new" && out.SessionID != session) {
			t.Fatalf("unexpected receipt: status=%s error=%v notice=%q", out.Status, out.Error, out.Notice)
		}
		return out
	}

	const n = 2048
	lines := make([]string, n)
	for i := range lines {
		level := "info"
		if i%8 == 0 {
			level = "error"
		}
		lines[i] = fmt.Sprintf(`{"id":%d,"score":1,"time":%d,"type":"read","level":%q}`, i, i, level)
	}
	write := func(name string, data []string) string {
		t.Helper()
		path := filepath.Join(work, name)
		if err := os.WriteFile(path, []byte(strings.Join(data, "\r\n")), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	check := func(file, name, example string, summary map[string]any, want []any) {
		t.Helper()
		path := write(name, lines)
		first := run("new", integrationExample(t, file, "js "+example+"-summary"))
		if first.TurnSeq != 1 || !reflect.DeepEqual(first.Result, summary) {
			t.Fatalf("%s summary: got %v, want %v", file, first.Result, summary)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		next := run(first.SessionID, integrationExample(t, file, "js "+example+"-slice"))
		if next.TurnSeq != 2 || next.VMGeneration != first.VMGeneration || !reflect.DeepEqual(next.Result, want) {
			t.Fatalf("%s readback: got %v, want %v", file, next.Result, want)
		}
	}
	sample := []any{float64(0), float64(1)}
	var scores, errors []any
	for i := 500; i < 503; i++ {
		scores = append(scores, map[string]any{"id": float64(i), "score": float64(1)})
	}
	for i := range 5 {
		errors = append(errors, map[string]any{"time": float64(i * 8), "type": "read"})
	}
	check("README.md", "events.jsonl", "results", map[string]any{
		"count": float64(n), "sum": float64(n), "sample": sample,
	}, scores)
	check("doro-mode/SKILL.md", "app.jsonl", "log", map[string]any{
		"total": float64(n), "errors": float64(n / 8), "sample": sample,
	}, errors)
	if err := p.CloseGracefully(5 * time.Second); err != nil {
		t.Fatal(err)
	}

	// Legacy line-range paging example in large-results.md exercises --compat-legacy-fs.
	p = startRealMCPSubprocess(t, ctx, bin, isolatedEnv(t), work,
		"mcp", "--cap", "fs:read", "--compat-legacy-fs", "--workdir", ".", "--confine-workdir", "--no-archive")

	// A line larger than a page must not poison its neighbours. The last
	// record has no newline and the requested final line is missing.
	lines[1024] = strings.Repeat("文", 10000)
	write("events.jsonl", lines[:n-1])
	example := integrationExample(t, "large-results.md", "js results-batch")
	batch := run("new", example)
	result, ok := batch.Result.(map[string]any)
	missing := []any{
		map[string]any{"first": float64(1025), "last": float64(1025)},
		map[string]any{"first": float64(n), "last": float64(n)},
	}
	if !ok || !reflect.DeepEqual(result["missing"], missing) || len(result) != 2 {
		t.Fatalf("expected just the page count and two missing ranges, got %v", batch.Result)
	}
	probe := run(batch.SessionID, `
		const accepted = batch.parts.flatMap(p => {
			if (p.text.endsWith("\r\n") !== (p.last < 2047))
				throw Error("wrong line ending at line "+p.last)
			const rows = p.text.replace(/\r?\n$/, "").split(/\r?\n/).map(s => JSON.parse(s))
			if (rows.length !== p.last-p.first+1 || rows.some((r,i) => r.id !== p.first+i-1))
				throw Error("wrong source range at line "+p.first)
			return rows
		})
		return batch.parts.length === _1.accepted && _1.accepted > 1 && accepted.length === 2046 &&
			accepted.every((row, i) => row.id === i + Number(i >= 1024))`)
	if probe.Result != true {
		t.Fatal("expected each complete record exactly once, in source order")
	}

	// The 2048-line request takes 11 splits down to line 1, then three
	// reads for [1,1], [2,2] and [3,4]. Only the last scans all 64 MiB.
	writePastScanLimit(t, filepath.Join(work, "events.jsonl"))
	scan := run("new", example)
	wantScan := map[string]any{
		"accepted": float64(1),
		"missing": []any{
			map[string]any{"first": float64(2), "last": float64(2)},
			map[string]any{"first": float64(3), "last": float64(n)},
		},
	}
	if !reflect.DeepEqual(scan.Result, wantScan) {
		t.Fatalf("scan limit: got %v, want %v", scan.Result, wantScan)
	}
	probe = run(scan.SessionID, `
		const tail = await readBatch("events.jsonl", 3, 2048)
		return { first: batch.parts[0], reads: batch.reads, tail }`)
	wantProbe := map[string]any{
		"first": map[string]any{"first": float64(1), "last": float64(1), "text": "{\"id\":0}\n"},
		"reads": float64(14),
		"tail": map[string]any{
			"reads": float64(1), "parts": []any{},
			"missing": []any{map[string]any{"first": float64(3), "last": float64(n)}},
		},
	}
	if !reflect.DeepEqual(probe.Result, wantProbe) {
		t.Fatalf("scan readback: got %v, want %v", probe.Result, wantProbe)
	}
	if err := p.CloseGracefully(5 * time.Second); err != nil {
		t.Fatal(err)
	}
}

// Put the third JSONL record beyond the line scan cap without allocating
// a 64 MiB string. Trailing whitespace keeps the second record valid JSON.
func writePastScanLimit(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	write := func(s string) {
		t.Helper()
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	write("{\"id\":0}\n{\"id\":1}")
	padding := strings.Repeat(" ", 1<<20)
	for range 64 {
		write(padding)
	}
	write("\n{\"id\":2}\n")
}
