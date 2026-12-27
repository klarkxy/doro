package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleModelsDevJSON = `{
  "openrouter": {
    "id": "openrouter",
    "api": "https://openrouter.ai/api/v1",
    "models": {
      "gpt-4o": {
        "id": "gpt-4o",
        "reasoning": true,
        "tool_call": false,
        "structured_output": false,
        "limit": { "context": 999, "output": 999 },
        "cost": { "input": 100, "output": 200 }
      }
    }
  },
  "openai": {
    "id": "openai",
    "npm": "@ai-sdk/openai",
    "env": ["OPENAI_API_KEY"],
    "models": {
      "shared-model": {
        "id": "shared-model",
        "reasoning": false,
        "tool_call": true,
        "structured_output": true,
        "limit": { "context": 128000, "output": 16384 },
        "cost": { "input": 2.5, "output": 10 }
      },
      "gpt-partial": {
        "id": "gpt-partial",
        "reasoning": true,
        "limit": { "context": 64000 }
      },
      "text-embedding-3-large": {
        "id": "text-embedding-3-large",
        "type": "embedding",
        "reasoning": false,
        "tool_call": false,
        "limit": { "context": 8191, "output": 3072 }
      },
      "gpt-image-2": {
        "id": "gpt-image-2",
        "type": "image",
        "modalities": { "input": ["text"], "output": ["image"] },
        "limit": { "context": 0, "output": 0 }
      },
      "audio-only": {
        "id": "audio-only",
        "modalities": { "input": ["text"], "output": ["audio"] },
        "limit": { "context": 4096, "output": 1024 }
      }
    }
  },
  "deepseek": {
    "id": "deepseek",
    "api": "https://api.deepseek.com",
    "models": {
      "shared-model": {
        "id": "shared-model",
        "reasoning": true,
        "tool_call": true,
        "limit": { "context": 1048576, "output": 393216 }
      }
    }
  },
  "anthropic": {
    "id": "anthropic",
    "models": {
      "claude-opus-4-6": {
        "id": "claude-opus-4-6",
        "reasoning": true,
        "tool_call": true,
        "structured_output": true,
        "limit": { "context": 1000000, "output": 128000 }
      }
    }
  }
}`

func TestGenModels_RepeatableDeterministicAndFiltered(t *testing.T) {
	dir := t.TempDir()
	inPath := filepath.Join(dir, "sample.json")
	if err := os.WriteFile(inPath, []byte(sampleModelsDevJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	out1 := filepath.Join(dir, "snap1.json")
	out2 := filepath.Join(dir, "snap2.json")

	stats1, err := run(generateOptions{InPath: inPath, OutPath: out1})
	if err != nil {
		t.Fatalf("run #1: %v", err)
	}
	stats2, err := run(generateOptions{InPath: inPath, OutPath: out2})
	if err != nil {
		t.Fatalf("run #2: %v", err)
	}
	if stats1 != stats2 {
		t.Fatalf("stats differ across runs: %+v vs %+v", stats1, stats2)
	}
	if stats1.Providers != 3 || stats1.Models != 4 {
		t.Fatalf("unexpected stats = %+v, want 3 providers / 4 models", stats1)
	}

	b1, err := os.ReadFile(out1)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := os.ReadFile(out2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("non-deterministic output:\n--- run 1 ---\n%s\n--- run 2 ---\n%s", b1, b2)
	}

	// Verify local HTTP -url produces exact byte-identical output to -in.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(sampleModelsDevJSON))
	}))
	defer srv.Close()

	outHTTP := filepath.Join(dir, "snap_http.json")
	if _, err := run(generateOptions{
		URL:        srv.URL,
		Source:     defaultSourceURL,
		OutPath:    outHTTP,
		HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("run HTTP: %v", err)
	}
	bHTTP, err := os.ReadFile(outHTTP)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b1, bHTTP) {
		t.Fatalf("HTTP and local file outputs differ")
	}

	// Verify excluded providers, non-LLM types, and non-consumed fields never appear.
	rawStr := string(b1)
	for _, forbidden := range []string{
		`"openrouter"`,
		`"text-embedding-3-large"`,
		`"gpt-image-2"`,
		`"audio-only"`,
		`"cost"`,
		`"api"`,
		`"env"`,
		`"npm"`,
		`"modalities"`,
	} {
		if strings.Contains(rawStr, forbidden) {
			t.Fatalf("snapshot unexpectedly contains %s:\n%s", forbidden, rawStr)
		}
	}

	var snap snapshotFile
	if err := json.Unmarshal(b1, &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if snap.SchemaVersion != snapshotSchemaVer || snap.Source != defaultSourceURL || len(snap.InputSHA256) != 64 {
		t.Fatalf("unexpected snapshot metadata: %+v", snap)
	}

	// Providers must be deterministically sorted: anthropic, deepseek, openai.
	gotProvs := []string{snap.Providers[0].ID, snap.Providers[1].ID, snap.Providers[2].ID}
	wantProvs := []string{"anthropic", "deepseek", "openai"}
	for i := range wantProvs {
		if gotProvs[i] != wantProvs[i] {
			t.Fatalf("provider order = %v, want %v", gotProvs, wantProvs)
		}
	}

	// Check missing fields stay omitted (nil / 0), NOT coerced to false.
	openaiModels := snap.Providers[2].Models
	if len(openaiModels) != 2 || openaiModels[0].ID != "gpt-partial" || openaiModels[1].ID != "shared-model" {
		t.Fatalf("unexpected openai models order: %+v", openaiModels)
	}
	partial := openaiModels[0]
	if partial.Context != 64000 || partial.Output != 0 || partial.Reasoning == nil || !*partial.Reasoning || partial.ToolCall != nil || partial.StructuredOutput != nil {
		t.Fatalf("gpt-partial did not preserve missing fields as unknown/nil: %+v", partial)
	}

	// Same model name across deepseek vs openai kept strictly separate.
	dsShared := snap.Providers[1].Models[0]
	oaiShared := openaiModels[1]
	if dsShared.ID != "shared-model" || dsShared.Context != 1048576 || dsShared.Output != 393216 || dsShared.Reasoning == nil || !*dsShared.Reasoning || dsShared.StructuredOutput != nil {
		t.Fatalf("unexpected deepseek/shared-model: %+v", dsShared)
	}
	if oaiShared.ID != "shared-model" || oaiShared.Context != 128000 || oaiShared.Output != 16384 || oaiShared.Reasoning == nil || *oaiShared.Reasoning || oaiShared.StructuredOutput == nil || !*oaiShared.StructuredOutput {
		t.Fatalf("unexpected openai/shared-model: %+v", oaiShared)
	}
}

func TestGenModels_InvalidOrEmptyInputNeverOverwritesExistingSnapshot(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "models_snapshot.json")
	sentinel := []byte("{\"schema_version\":1,\"source\":\"sentinel\",\"providers\":[{\"id\":\"openai\",\"models\":[{\"id\":\"keep-me\",\"context\":1000}]}]}\n")
	if err := os.WriteFile(outPath, sentinel, 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "empty", raw: []byte("")},
		{name: "whitespace", raw: []byte("   \n\t ")},
		{name: "invalid utf8", raw: []byte{0xff, 0xfe, '{', '}'}},
		{name: "malformed json", raw: []byte(`{"openai":`)},
		{name: "trailing json", raw: []byte(`{"openai":{"models":{"m":{"id":"m","limit":{"context":100}}}}} {"extra":1}`)},
		{name: "root array", raw: []byte(`[]`)},
		{name: "empty object", raw: []byte(`{}`)},
		{name: "no matching official providers", raw: []byte(`{"openrouter":{"models":{"gpt-4o":{"id":"gpt-4o","limit":{"context":128000}}}}}`)},
		{name: "zero usable models", raw: []byte(`{"openai":{"models":{"emb":{"id":"emb","type":"embedding","limit":{"context":8192}}}}}`)},
		{name: "negative context", raw: []byte(`{"openai":{"models":{"bad":{"id":"bad","limit":{"context":-10,"output":100}}}}}`)},
		{name: "negative output", raw: []byte(`{"openai":{"models":{"bad":{"id":"bad","limit":{"context":100,"output":-1}}}}}`)},
		{name: "null model record", raw: []byte(`{"openai":{"models":{"bad":null}}}`)},
		{name: "duplicate case-folded model id", raw: []byte(`{"openai":{"models":{"Foo":{"id":"Foo","limit":{"context":100}},"foo":{"id":"foo","limit":{"context":200}}}}}`)},
		{name: "duplicate exact provider key", raw: []byte(`{"openai":{"models":{"a":{"id":"a","limit":{"context":100}}}},"openai":{"models":{"b":{"id":"b","limit":{"context":200}}}}}`)},
		{name: "duplicate exact model key", raw: []byte(`{"openai":{"models":{"m":{"limit":{"context":-1}},"m":{"limit":{"context":100}}}}}`)},
		{name: "duplicate field inside model", raw: []byte(`{"openai":{"models":{"m":{"id":"m","limit":{"context":100,"context":200}}}}}`)},
		{name: "case-folded duplicate field inside limit", raw: []byte(`{"openai":{"models":{"m":{"id":"m","limit":{"context":-1,"CONTEXT":128000}}}}}`)},
		{name: "whitespace-only model key with nested id", raw: []byte(`{"openai":{"models":{"   ":{"id":"gpt-4o","limit":{"context":1}}}}}`)},
		{name: "malformed provider object", raw: []byte(`{"openai":"not-an-object"}`)},
		{name: "null whitelisted provider alongside valid provider", raw: []byte(`{"openai":null,"anthropic":{"models":{"m":{"id":"m","limit":{"context":100}}}}}`)},
		{name: "empty whitelisted provider object alongside valid provider", raw: []byte(`{"openai":{},"anthropic":{"models":{"m":{"id":"m","limit":{"context":100}}}}}`)},
		{name: "null models map on whitelisted provider", raw: []byte(`{"openai":{"models":null},"anthropic":{"models":{"m":{"id":"m","limit":{"context":100}}}}}`)},
		{name: "empty models map on whitelisted provider", raw: []byte(`{"openai":{"models":{}},"anthropic":{"models":{"m":{"id":"m","limit":{"context":100}}}}}`)},
		{name: "mismatched provider id field", raw: []byte(`{"openai":{"id":"openrouter","models":{"m":{"id":"m","limit":{"context":100}}}}}`)},
		{name: "mismatched model id field", raw: []byte(`{"openai":{"models":{"m1":{"id":"m2","limit":{"context":100}}}}}`)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inPath := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".json")
			if err := os.WriteFile(inPath, tc.raw, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := run(generateOptions{InPath: inPath, OutPath: outPath}); err == nil {
				t.Fatalf("expected error for invalid input %q, got nil", tc.name)
			}
			after, err := os.ReadFile(outPath)
			if err != nil {
				t.Fatalf("read existing snapshot after failed run: %v", err)
			}
			if !bytes.Equal(after, sentinel) {
				t.Fatalf("existing snapshot was modified on invalid input %q:\ngot:  %s\nwant: %s", tc.name, after, sentinel)
			}
		})
	}

	// Large JSON numbers and distinct case-sensitive keys in unconsumed metadata
	// must not fail refresh (only consumed struct fields reject case-folded duplicates).
	t.Run("unconsumed metadata large numbers and distinct-case keys tolerated", func(t *testing.T) {
		inPath := filepath.Join(dir, "large_unconsumed_num.json")
		outLarge := filepath.Join(dir, "snap_large_num.json")
		payload := `{"openai":{"models":{"m":{"id":"m","limit":{"context":128000,"output":4096},"cost":{"input":1e400},"experimental":{"foo":1,"Foo":2}}}}}`
		if err := os.WriteFile(inPath, []byte(payload), 0o644); err != nil {
			t.Fatal(err)
		}
		stats, err := run(generateOptions{InPath: inPath, OutPath: outLarge})
		if err != nil {
			t.Fatalf("unconsumed metadata should succeed: %v", err)
		}
		if stats.Providers != 1 || stats.Models != 1 {
			t.Fatalf("unexpected stats: %+v", stats)
		}
	})

	// Non-official third-party providers must be rejected even via -providers.
	t.Run("non-official provider rejected via -providers", func(t *testing.T) {
		inPath := filepath.Join(dir, "sample_for_providers.json")
		if err := os.WriteFile(inPath, []byte(sampleModelsDevJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := run(generateOptions{
			InPath:       inPath,
			OutPath:      outPath,
			ProvidersCSV: "openrouter",
		}); err == nil {
			t.Fatalf("expected error when -providers includes non-official provider openrouter")
		}
		after, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, sentinel) {
			t.Fatalf("existing snapshot overwritten when -providers rejected openrouter")
		}
	})

	// HTTP non-200 error must also never overwrite existing snapshot.
	t.Run("http 500 error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		}))
		defer srv.Close()
		if _, err := run(generateOptions{
			URL:        srv.URL,
			OutPath:    outPath,
			HTTPClient: srv.Client(),
		}); err == nil {
			t.Fatalf("expected error on HTTP 500")
		}
		after, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, sentinel) {
			t.Fatalf("existing snapshot overwritten after HTTP 500")
		}
	})
}
