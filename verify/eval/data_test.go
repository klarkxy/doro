package eval

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Reference path: a direct, stateless scan per request. No JS, model, or
// implicit cache. Count the selected records, failures, latency and ID sum.
func directStats(t *testing.T, path, service string, minimum int) [4]int64 {
	t.Helper()
	f, err := os.Open(path)
	check(t, err)
	defer f.Close()
	var total [4]int64
	lines := bufio.NewScanner(f)
	var n int64
	for lines.Scan() {
		var row struct {
			ID, Status int64
			Service    string
			Latency    int64 `json:"latency_ms"`
		}
		check(t, json.Unmarshal(lines.Bytes(), &row))
		n++
		if row.ID != n {
			t.Fatalf("line %d has ID %d", n, row.ID)
		}
		if (service != "" && row.Service != service) || row.Latency < int64(minimum) {
			continue
		}
		total[0]++
		if row.Status >= 500 {
			total[1]++
		}
		total[2] += row.Latency
		total[3] += row.ID
	}
	check(t, lines.Err())
	equal(t, n, 100_000)
	return total
}

func TestJSONLAndRefilter(t *testing.T) {
	root, s := logs().workspace(t)
	const load = `
		const rows = await (async () => {
			const file = await require("fs").read("requests.jsonl", {maxBytes: 8*1024*1024});
			if (file.truncated || !file.content.endsWith("\n")) throw Error("partial file");
			return file.content.trimEnd().split("\n").map(JSON.parse);
		})();
		if (rows.length !== 100000 || rows.some((r,i) => r.id !== i+1)) throw Error("row gap");
	`
	const query = `
		rows.filter(r => (!inputs.service || inputs.service === r.service) && r.latency_ms >= inputs.min)
			.reduce((a,r) => [a[0]+1, a[1]+(r.status >= 500), a[2]+r.latency_ms, a[3]+r.id], [0,0,0,0])
	`
	for i, q := range []struct {
		service string
		min     int
		want    [4]int64
	}{
		{"", 0, [4]int64{100000, 14286, 50496772, 5000050000}},
		{"billing", 500, [4]int64{12637, 1809, 9477897, 631853090}},
		{"search", 900, [4]int64{2548, 361, 2420543, 127451464}},
		{"orders", 1001, [4]int64{}},
	} {
		direct := directStats(t, filepath.Join(root, "requests.jsonl"), q.service, q.min)
		equal(t, direct, q.want)
		code := query
		if i == 0 {
			code = load + query
		}
		window := turn(t, s, code, map[string]any{"service": q.service, "min": q.min})
		equal(t, window, direct)
		t.Logf("turn %d service=%q min=%d direct=window=%v", i+1, q.service, q.min, direct)
	}
}

func TestDirectory(t *testing.T) {
	root, s := inventory().workspace(t)
	entries, err := os.ReadDir(root)
	check(t, err)
	var csv, allBytes, csvBytes int64
	for _, entry := range entries {
		info, err := entry.Info()
		check(t, err)
		allBytes += info.Size()
		if strings.HasSuffix(entry.Name(), ".csv") {
			csv++
			csvBytes += info.Size()
		}
	}
	direct := []int64{int64(len(entries)), csv, allBytes, csvBytes}
	equal(t, direct, []int{5000, 1000, 27500, 3500})
	window := turn(t, s, `
		const items = await require("fs").list(".", {maxEntries: 5001});
		items.sort((a,b) => a.name < b.name ? -1 : a.name > b.name ? 1 : 0);
		const totals = [0,0,0,0];
		items.forEach((e,i) => {
			const csv = i%5 === 0;
			const name = "job-" + String(i).padStart(4,"0") + (csv ? ".csv" : ".log");
			if (e.isDir || e.name !== name || e.size !== i%10+1) throw Error("bad entry "+i);
			totals[0]++; totals[2] += e.size;
			if (csv) { totals[1]++; totals[3] += e.size; }
		});
		totals
	`, nil)
	equal(t, window, direct)
	t.Logf("direct=window=%v", direct)
}

func TestSourceBatch(t *testing.T) {
	root, s := sources().workspace(t)
	tree := os.DirFS(root)
	names, err := fs.Glob(tree, "svc*/*.go")
	check(t, err)
	equal(t, len(names), 96)
	patterns := []string{"ReadJob(", "WriteJob(", "DeleteJob("}
	direct := make([]map[string]int, len(patterns))
	for i, pattern := range patterns {
		hits := map[string]int{}
		for _, name := range names {
			src, err := fs.ReadFile(tree, name)
			check(t, err)
			for line := range strings.Lines(string(src)) {
				if strings.Contains(line, pattern) {
					hits[name]++
				}
			}
		}
		direct[i] = hits
	}
	window := turn(t, s, `
		const fs = require("fs");
		await Promise.all(inputs.patterns.map(async pattern => {
			const hits = {};
			for (let offset=0; offset<100; offset+=17) {
				const page = await fs.grep(pattern, {glob:"**/*.go",mode:"count",maxMatches:17,offset});
				for (const m of page.matches) {
					if (m.path in hits) throw Error("duplicate path");
					hits[m.path] = m.count;
				}
				if (!page.truncated) return hits;
				if (page.truncatedReason !== "maxMatches" || page.matches.length !== 17) throw Error("partial page");
			}
			throw Error("pagination did not terminate");
		}))
	`, map[string]any{"patterns": patterns})
	equal(t, window, direct)
	counts := []int{len(direct[0]), len(direct[1]), len(direct[2])}
	equal(t, counts, []int{64, 48, 0})
	t.Logf("matching files direct=window=%v (all per-file counts checked)", counts)
}
