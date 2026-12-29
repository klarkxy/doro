package mcpserver

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/doro/internal/secrets"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPPreviewRedactsWholeKeys(t *testing.T) {
	const budget = 64
	const key = "fixture-sensitive-field"
	srv, err := New(Config{
		TrustMode: true, DisableArchive: true, MaxResultBytes: budget,
		Redact: func(s string) string {
			if s == key {
				return strings.Repeat("MASK", budget)
			}
			return s
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	for i, code := range []string{
		`({"fixture-sensitive-field": 1})`,               // only the redacted key exceeds the limit
		`[{"fixture-sensitive-field": "x".repeat(200)}]`, // conversion stops before a full snapshot
		`({"fixture-sensitive-field": undefined})`,       // non-JSON formatter
	} {
		_, out, err := srv.handleRunCode(t.Context(), nil, RunCodeInput{Session: "fields", Code: code})
		if err != nil || !out.HasResult || !out.Preview || !out.Truncated {
			t.Fatalf("code=%s: %+v (%v)", code, out, err)
		}
		wire, err := json.Marshal(out)
		if err != nil || strings.Contains(string(wire), "fixture") {
			t.Fatalf("unmasked field: %s (%v)", wire, err)
		}
		// The complete snapshot must show the replacement. A partial
		// sample may safely omit an oversized field altogether.
		if i == 0 && !strings.Contains(string(wire), "MASK") {
			t.Fatalf("missing snapshot mask: %s", wire)
		}
		if data, err := json.Marshal(out.Result); err != nil || len(data) > budget {
			t.Fatalf("result bytes=%d err=%v", len(data), err)
		}
	}
	_, out, err := srv.handleRunCode(t.Context(), nil, RunCodeInput{Session: "fields", Code: `_1["fixture-sensitive-field"]`})
	if err != nil || out.Result != int64(1) {
		t.Fatalf("live object changed: %+v (%v)", out, err)
	}
}

func TestMCPPreviewUsesFirstStringMask(t *testing.T) {
	const budget = 128
	const source = "private-fixture-😀"
	expanded := strings.Repeat("MASK", 40)
	for _, tc := range []struct{ code, mask string }{
		{"inputs.source", expanded},
		{"inputs.source", "MASK" + strings.Repeat("&", 24) + "MASK"},
		{`[inputs.source, "x".repeat(1000)]`, expanded}, // a later field stops preflight
	} {
		var calls atomic.Int32
		srv, err := New(Config{TrustMode: true, DisableArchive: true, MaxResultBytes: budget,
			Redact: func(s string) string {
				if s == source && calls.Add(1) == 1 {
					return tc.mask
				}
				return s
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		cs, _, closeClient := connectTestClient(t, srv)
		defer closeClient()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
			"session": "snapshot", "code": tc.code, "inputs": map[string]any{"source": source},
		}})
		if err != nil || res.IsError {
			t.Fatalf("run_code failed: %v (%v)", res, err)
		}
		out := decodeRunCodeOutput(t, res)
		wire, err := json.Marshal([]any{res.Content, res.StructuredContent})
		result, _ := json.Marshal(out.Result)
		if err != nil || calls.Load() != 1 || !out.HasResult || !out.Preview || !out.Truncated ||
			len(result) > budget || !strings.Contains(string(result), "MASK") || strings.Contains(string(wire), "private") {
			t.Fatalf("code=%s calls=%d output=%s (%v)", tc.code, calls.Load(), wire, err)
		}
		if tc.code == "inputs.source" && (!strings.Contains(out.Notice, "18 UTF-16 code units") ||
			!strings.Contains(out.Notice, "offsets unavailable")) {
			t.Fatalf("unexpected string coverage: %s", wire)
		}
	}
}

func TestMCPPreviewSecretWindowBoundaries(t *testing.T) {
	const budget = 256
	const left, right = "LEFT-RESIDUE!", "RIGHT-RESIDUE"
	const boundary = left + right
	block := strings.Repeat("Q", 270)
	// The raw windows end and start halfway through boundary. Replacing
	// the adjacent complete blocks pulls both partial matches into view.
	run := strings.Repeat(block, 16)
	pad := strings.Repeat(".", budget+4096-len(run)-len(left))
	middle := strings.Repeat("m", 100000)
	split := pad + run + boundary + middle + boundary + run + pad
	long := left + strings.Repeat("Z", 8192) + right
	shortKeys := secrets.NewSecretScrubber(boundary, block)
	longKey := secrets.NewSecretScrubber(long)
	// The tail window starts inside a run, out of phase with full-field matches.
	const periodic = "ZQZQZQZQZQ"
	repeated := "start-" + strings.Repeat(periodic, 1000) + "-end"
	periodicKey := secrets.NewSecretScrubber(periodic)
	for _, tc := range []struct {
		name, code, source string
		secrets            *secrets.SecretScrubber
	}{
		{"shrink", "inputs.source", split, shortKeys},
		{"periodic", "inputs.source", repeated, periodicKey},
		{"periodic-native", `"界" + inputs.source + "界"`, repeated, periodicKey},
		{"overlap", "inputs.source", middle + periodic + "ZZZZ-end", secrets.NewSecretScrubber(periodic, "ZQZQZZZZ")},
		{"native", `"界" + inputs.source + "界"`, split, shortKeys},
		{"long", "inputs.source", long + middle + long, longKey},
		{"nested", `({body: inputs.source})`, long + middle, longKey},
		{"opaque", "inputs.source", split, nil},
		{"normal", "inputs.source", "visible-" + boundary + middle + boundary + "-end", shortKeys},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{TrustMode: true, DisableArchive: true, MaxResultBytes: budget, Secrets: tc.secrets}
			if tc.secrets == nil {
				cfg.Redact = shortKeys.Redact // no way to inspect partial matches
			}
			srv, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			cs, _, closeClient := connectTestClient(t, srv)
			defer closeClient()
			res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
				"session": tc.name, "code": tc.code, "inputs": map[string]any{"source": tc.source},
			}})
			if err != nil || res.IsError {
				t.Fatalf("run_code failed: %v (%v)", res, err)
			}
			out := decodeRunCodeOutput(t, res)
			wire, err := json.Marshal([]any{res.Content, res.StructuredContent})
			result, _ := json.Marshal(out.Result)
			if err != nil || !out.HasResult || !out.Preview || !out.Truncated || len(result) > budget ||
				strings.Contains(string(wire), "RESID") || strings.ContainsAny(string(wire), "ZQ") {
				t.Fatalf("unsafe preview: %s (%v)", wire, err)
			}
			if tc.name != "nested" && !strings.Contains(out.Notice, "offsets unavailable") {
				t.Fatalf("unsafe offsets: %s", wire)
			}
			if tc.name == "periodic" && out.Result != "start-***... [truncated]***-end" {
				t.Fatalf("lost safe text around repeated matches: %s", wire)
			}
			if tc.name == "normal" {
				p := out.Result.(string)
				if !strings.HasPrefix(p, "visible-***") || !strings.HasSuffix(p, "***-end") {
					t.Fatalf("missing safe edges: %s", p)
				}
			}
		})
	}
}

func TestMCPPreviewOverlappingLiterals(t *testing.T) {
	const budget = 128
	const left, shared, right = "LEFT", "SYNTHETIC", "RIGHT"
	const overlap = left + shared + right
	const inner = "synthetic-inner-value"
	const edge = overlap + "/ABCD" + inner + "EFGH"
	srv, err := New(Config{TrustMode: true, DisableArchive: true, MaxResultBytes: budget,
		Secrets: secrets.NewSecretScrubber(left+shared, shared+right, inner, "ABCD***EFGH"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cs, _, closeClient := connectTestClient(t, srv)
	defer closeClient()
	for _, tc := range []struct {
		name, middle string
	}{
		{"whole", strings.Repeat("x", 500)},
		{"windows", strings.Repeat("x", 10000)},
		// Fits the raw budget and only overflows after escaping.
		{"encoded", strings.Repeat("&", 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := "start-" + edge + tc.middle + edge + "-end"
			if tc.name == "encoded" && len(source)+2 > budget {
				t.Fatal("fixture no longer reaches encoded overflow")
			}
			res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
				"session": tc.name, "code": "inputs.source", "inputs": map[string]any{"source": source},
			}})
			if err != nil || res.IsError {
				t.Fatalf("run_code failed: %v (%v)", res, err)
			}
			out := decodeRunCodeOutput(t, res)
			wire, err := json.Marshal([]any{res.Content, res.StructuredContent})
			result, _ := json.Marshal(out.Result)
			p, ok := out.Result.(string)
			if err != nil || !ok || !out.Truncated || !out.Preview || len(result) > budget ||
				!strings.HasPrefix(p, "start-***/***") || !strings.HasSuffix(p, "***/***-end") ||
				!strings.Contains(out.Notice, "offsets unavailable") {
				t.Fatalf("unexpected sample: %s (%v)", wire, err)
			}
			for _, residue := range []string{left, shared, right, "ABCD", "EFGH"} {
				if strings.Contains(string(wire), residue) {
					t.Fatalf("leaked %q: %s", residue, wire)
				}
			}
			next, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
				"session": tc.name, "code": "_1 === inputs.source", "inputs": map[string]any{"source": source},
			}})
			if err != nil || next.IsError || decodeRunCodeOutput(t, next).Result != true {
				t.Fatalf("live source changed: %v (%v)", next, err)
			}
		})
	}
}

func TestMCPPreviewCascadingMasks(t *testing.T) {
	const raw = "synthetic-key"
	// The middle mask creates a longer literal that sorts before it.
	// The second field forms two matches sharing the bytes between masks.
	const edge = "LEFTabc" + raw + "deRIGHT/START" + raw + "uv" + raw + "FINAL"
	srv, err := New(Config{TrustMode: true, DisableArchive: true, MaxResultBytes: 128,
		Secrets: secrets.NewSecretScrubber(raw, "abc***de", "LEFT***RIGHT", "START***uv", "uv***FINAL"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	for _, middle := range []string{"/", strings.Repeat("x", 10000)} {
		_, out, err := srv.handleRunCode(t.Context(), nil, RunCodeInput{
			Code:   "console.log(inputs.source); inputs.source",
			Inputs: map[string]any{"source": edge + middle + edge},
		})
		p, ok := out.Result.(string)
		if err != nil || !ok || !strings.HasPrefix(p, "***/***") || !strings.HasSuffix(p, "***/***") ||
			len(out.Logs) != 1 || out.Logs[0].Message != "***/***"+middle+"***/***" {
			t.Fatalf("middle=%d result=%q logs=%d err=%v", len(middle), p, len(out.Logs), err)
		}
	}
}

func TestMCPRedactsLargeLogsBeforeTruncation(t *testing.T) {
	const key = "synthetic-long-key"
	srv, err := New(Config{TrustMode: true, DisableArchive: true, MaxLogBytes: 64,
		Secrets: secrets.NewSecretScrubber(key),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	_, out, err := srv.handleRunCode(t.Context(), nil, RunCodeInput{
		Code:   `console.log(inputs.line); console.log(inputs.line); 1`,
		Inputs: map[string]any{"line": strings.Repeat("x", 40) + key + strings.Repeat("z", 1<<20)},
	})
	want := strings.Repeat("x", 40) + "***z... [truncated]"
	if err != nil || len(out.Logs) != 1 || out.Logs[0].Message != want || !out.LogsTruncated || out.LogsDropped != 1 {
		t.Fatalf("unexpected large log: %+v (%v)", out, err)
	}
}
