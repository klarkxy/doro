package mcpserver

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Only ranks and unscored ranges may leave this calculation. In particular,
// using inputs for the query must not silently enable a second copy in
// debug JSONL. Keep the articles local to the function, out of saved slots.
func TestMCPArticleRankingOutput(t *testing.T) {
	const queryMarker = "private-query-6941"
	const sourceMarker = "private-candidate-7162"
	root := t.TempDir()
	for name, body := range map[string]string{
		"a": "chapter window " + sourceMarker,
		"b": "chapter other " + sourceMarker,
		"c": strings.Repeat(sourceMarker, 1000),
	} {
		if err := os.WriteFile(filepath.Join(root, name+".txt"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(t.TempDir(), "usage.jsonl")
	rec := debuglog.Open(logPath, debuglog.Meta{Mode: "mcp"}, nil)
	defer rec.Close()
	reg := preset.DefaultRegistry()
	presets := []string{"readonly"}
	built, err := reg.Build(t.Context(), presets, preset.ApplyOptions{WorkDir: root, ConfineWorkDir: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()
	srv, err := New(Config{
		TrustMode: true, Modules: built.Registry, Presets: presets,
		BootstrapScripts: reg.BootstrapScripts(presets), WorkDirs: []string{root},
		ArchiveDir: t.TempDir(), DebugRecorder: rec, MaxResultBytes: 256,
	})
	if err != nil {
		t.Fatal(err)
	}
	cs, wire, closeClient := connectTestClient(t, srv)
	defer closeClient()

	const code = `await (async()=>{
		const terms = new Set(inputs.query.split(" "));
		const ranked=[], missing=[];
		for(const id of ["b","c","a"]){
			const page=await fs.read(id+".txt",{startLine:1,endLine:1,maxBytes:128});
			if(page.truncated){
				missing.push({id,from:1,to:1});
				continue;
			}
			const score=page.content.split(" ").filter(word=>terms.has(word)).length;
			ranked.push({id,score});
		}
		ranked.sort((a,b)=>b.score-a.score);
		return {ranked,missing};
	})()`
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
		"session": "articles", "code": code,
		"inputs": map[string]any{"query": queryMarker + " chapter window " + strings.Repeat("material ", 10000)},
	}})
	if err != nil || res.IsError {
		t.Fatalf("ranking call failed: %v", err)
	}
	out := decodeRunCodeOutput(t, res)
	want := map[string]any{
		"ranked":  []any{map[string]any{"id": "a", "score": float64(2)}, map[string]any{"id": "b", "score": float64(1)}},
		"missing": []any{map[string]any{"id": "c", "from": float64(1), "to": float64(1)}},
	}
	if !reflect.DeepEqual(out.Result, want) || out.Truncated || out.Preview || len(out.Logs)+len(out.BackgroundLogs) != 0 {
		t.Fatal("expected just the two scores and unscored range")
	}
	assertPrivate := func(channel string, b []byte) {
		t.Helper()
		if bytes.Contains(b, []byte(queryMarker)) || bytes.Contains(b, []byte(sourceMarker)) {
			t.Errorf("%s copied source text", channel)
		}
	}
	wire.mu.Lock()
	assertPrivate("MCP", wire.buf.Bytes())
	wire.mu.Unlock()

	state, err := srv.HostManager().Archive(t.Context(), host.SessionKey{Namespace: srv.Namespace(), Name: "articles"}, host.ArchiveReasonManual)
	if err != nil || state.LastArchive == nil || len(state.History) != 1 {
		t.Fatalf("archive: %v", err)
	}
	// A manager snapshot contains only archive metadata. Read back the
	// saved payload as well, including every restorable binding.
	saved, err := srv.archiveStore.Load(t.Context(), state.Key)
	if err != nil || saved == nil || len(saved.History) != 1 {
		t.Fatalf("load archive: %v", err)
	}
	b, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	assertPrivate("history and saved bindings", b)
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logPath)
	if !debuglog.Enabled {
		if !os.IsNotExist(err) {
			t.Fatalf("release build wrote diagnostics: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	assertPrivate("debug", data)
	var entry debuglog.Record
	if err := json.Unmarshal(data, &entry); err != nil || entry.InputsPreview != "" ||
		len(entry.InputKeys) != 0 || entry.InputsBytes != 0 || entry.Profile == nil ||
		entry.Profile.Operations["fs.read"].Calls != 3 || entry.ResultPreview == "" {
		t.Fatalf("expected three reads and ranked summary only: %v", err)
	}
}

func recordingClient(t *testing.T, rec *debuglog.Recorder, redact func(string) string) windowClient {
	t.Helper()
	srv, err := New(Config{TrustMode: true, DisableArchive: true, DebugRecorder: rec, Redact: redact})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, closeClient := connectTestClient(t, srv)
	t.Cleanup(closeClient)
	return windowClient{srv, cs, closeClient}
}

func TestMCPDebugRequestRedaction(t *testing.T) {
	if !debuglog.Enabled {
		t.Skip("requires -tags debug")
	}
	path := filepath.Join(t.TempDir(), "debug.jsonl")
	rec := debuglog.Open(path, debuglog.Meta{Mode: "mcp"}, nil)
	defer rec.Close()
	const secret = "fixture-token-371"
	c := recordingClient(t, rec, func(s string) string {
		return strings.ReplaceAll(s, secret, "***")
	})
	c.want(t, secret, `const token = "fixture-token-371"; "done"`, "done")
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || bytes.Contains(b, []byte(secret)) || !bytes.Contains(b, []byte("***")) {
		t.Fatalf("debug session and code must be masked: %v", err)
	}
}

// Exercise the shared recording path on every side of execution, including
// rejection before a VM exists. The fields used to correlate profiles and
// the safe diagnostic text must survive removing the request payload.
func TestMCPDebugRequestOutcomes(t *testing.T) {
	if !debuglog.Enabled {
		t.Skip("requires -tags debug")
	}
	const secret = "registered-token-955"
	const privateKey, privateValue = "private-key-630", "private-value-910"
	path := filepath.Join(t.TempDir(), "outcomes.jsonl")
	rec := debuglog.Open(path, debuglog.Meta{Mode: "mcp"}, nil)
	defer rec.Close()
	c := recordingClient(t, rec, preset.NewSecretScrubber(secret).Redact)
	invalid := int64(-1)
	cases := []struct {
		session, code, status string
		timeout               *int64
	}{
		{"", `inputs ? 42 : 0`, "completed", nil},
		{secret, `throw Error("registered-token-955")`, "runtime_error", nil},
		{secret, `"registered-token-955"`, "invalid_input", &invalid},
	}
	for _, tc := range cases {
		_, out, err := c.srv.handleRunCode(t.Context(), nil, RunCodeInput{
			Code: tc.code, Session: tc.session, TimeoutMS: tc.timeout,
			Inputs: map[string]any{privateKey: map[string]any{"query": privateValue}, "timing_id": privateValue},
		})
		if err != nil || out.Status != tc.status {
			t.Fatalf("expected status %s, got %s (%v)", tc.status, out.Status, err)
		}
	}
	if err := rec.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{secret, privateKey, privateValue, `"input_keys":`, `"inputs_preview":`, `"inputs_bytes":`} {
		if bytes.Contains(data, []byte(forbidden)) {
			t.Fatal("request data or unmasked credential in debug log")
		}
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) != len(cases) {
		t.Fatalf("expected a record per call, got %d", len(lines))
	}
	for i, tc := range cases {
		var row debuglog.Record
		wantCode := strings.ReplaceAll(tc.code, secret, preset.SecretMask)
		if err := json.Unmarshal(lines[i], &row); err != nil || row.Mode != "mcp" || row.PID <= 0 || row.Profile == nil ||
			row.Status != tc.status || row.IsError != (tc.status != "completed") || row.DurationMS < 0 ||
			row.Session != strings.ReplaceAll(tc.session, secret, preset.SecretMask) || row.Code != wantCode || row.CodeBytes != len(wantCode) {
			t.Fatalf("lost safe diagnostics for %s: %v", tc.status, err)
		}
		switch tc.status {
		case "completed":
			if !row.SessionClosed || row.SessionID == "" || row.ResultPreview != "42" {
				t.Fatal("lost ephemeral receipt")
			}
		case "runtime_error":
			if row.SessionID == "" || row.ErrorMessage != "Error: ***" {
				t.Fatal("missing session identity or masked error")
			}
		case "invalid_input":
			if row.SessionID != "" || !strings.Contains(row.ErrorMessage, "timeout_ms") {
				t.Fatal("lost validation diagnostic")
			}
		}
	}
}
