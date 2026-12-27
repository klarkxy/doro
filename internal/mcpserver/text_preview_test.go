package mcpserver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPTextPreviewReadOnce(t *testing.T) {
	root := t.TempDir()
	const unit = "中😀\n"
	source := strings.Repeat(unit, 25000)
	path := filepath.Join(root, "article.txt")
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	c := openWindowClient(t, root, "", "readonly")
	defer c.close()
	out := c.run(t, "text", `const file = await fs.read("article.txt"); if(file.truncated) throw Error("partial"); file.content`)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(out.Result)
	if err != nil || !out.Preview || !out.Truncated || len(raw) > 64<<10 || !strings.Contains(out.Notice, "_1.slice(start, end)") {
		t.Fatalf("bytes=%d notice=%q err=%v", len(raw), out.Notice, err)
	}
	var n, head, start, end int
	if _, err := fmt.Sscanf(out.Notice, "Result preview truncated. JS string: %d UTF-16 code units. Samples [0,%d) and [%d,%d).", &n, &head, &start, &end); err != nil || n != 100000 || n != end || head <= 0 || head >= start || start >= n {
		t.Fatalf("coverage: %q (%v)", out.Notice, err)
	}
	// Reproduce both samples from the reported JS offsets on the next
	// turn. Check the omitted middle after another result has replaced _.
	check := fmt.Sprintf(`[_1.slice(0,%d), _1.slice(%d)].join("... [truncated]")`, head, start)
	c.want(t, out.SessionID, check, out.Result.(string))
	c.want(t, out.SessionID, `[_1.length, _1.split("\n").length-1, _1.slice(50000,50004)].join("|")`, "100000|25000|"+unit)
}

func TestMCPTextPreviewMaskedOffsets(t *testing.T) {
	srv, err := New(Config{TrustMode: true, DisableArchive: true, MaxResultBytes: 64,
		Redact: func(s string) string { return strings.ReplaceAll(s, "fixture-private", "***") }})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	_, out, err := srv.handleRunCode(t.Context(), nil, RunCodeInput{Session: "masked", Code: `"fixture-private"+"A".repeat(1000)+"fixture-private"`})
	if err != nil || !out.Truncated || !strings.Contains(out.Notice, "offsets unavailable") ||
		strings.Contains(out.Notice, "Samples [") || strings.Contains(out.Result.(string), "private") {
		t.Fatal(out, err)
	}
}

func TestMCPEmptyPreviewBudget(t *testing.T) {
	const emptyError = `Object.assign(new Error(), {name: "", toString() {throw Error("must not run")}})`
	for _, budget := range []int{1, 2} {
		srv, err := New(Config{TrustMode: true, DisableArchive: true, MaxResultBytes: budget,
			Redact: func(s string) string { return strings.ReplaceAll(s, "undefined", "") }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { srv.Close() })
		for _, code := range []string{"undefined", emptyError, `""`, "42"} {
			_, out, err := srv.handleRunCode(t.Context(), nil, RunCodeInput{Session: "tiny", Code: code})
			if err != nil || !out.HasResult || out.IsUndefined != (code == "undefined") {
				t.Fatalf("budget=%d code=%s: %+v, %v", budget, code, out, err)
			}
			raw, err := json.Marshal(out)
			var wire map[string]json.RawMessage
			if err != nil || json.Unmarshal(raw, &wire) != nil {
				t.Fatalf("invalid MCP output: %s (%v)", raw, err)
			}
			result, present := wire["result"]
			if budget == 1 {
				if present || !out.Preview || !out.Truncated {
					t.Fatalf("budget=%d code=%s: %s", budget, code, raw)
				}
			} else {
				want := `""`
				if code == "42" {
					want = "42"
				}
				if !present || string(result) != want || out.Truncated || out.Preview != (out.IsUndefined || code == emptyError) {
					t.Fatalf("budget=%d code=%s: %s", budget, code, raw)
				}
			}
		}
	}
}

func TestMCPErrorPreviewUsesDataFields(t *testing.T) {
	srv, err := New(Config{TrustMode: true, DisableArchive: true, MaxResultBytes: 64,
		Redact: func(s string) string { return strings.ReplaceAll(s, "private-name", "") }})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	for code, want := range map[string]string{
		`Object.assign(new Error(), {toString: () => ""})`:                                           "Error",
		`Object.assign(new Error("message"), {name: ""})`:                                            "message",
		`Object.assign(new Error("message"), {name: "private-name"})`:                                "message",
		`Object.defineProperty(new Error("message"), "name", {get() {throw Error("must not run")}})`: "Error: message",
	} {
		_, out, err := srv.handleRunCode(t.Context(), nil, RunCodeInput{Session: "metadata", Code: code})
		if err != nil || !out.HasResult || !out.Preview || out.Truncated || out.IsUndefined || out.Result != want {
			t.Fatalf("code=%s: %+v, %v", code, out, err)
		}
	}
}
