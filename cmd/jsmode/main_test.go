package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestCLIVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"version"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("version exit = %d, stderr = %q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "jsmode ") {
		t.Fatalf("unexpected version output: %q", stdout.String())
	}
}

func TestCLISmoke(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"smoke"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("smoke exit = %d, stderr = %q", code, stderr.String())
	}

	var parsed struct {
		Turn1 struct {
			Status    string  `json:"status"`
			HasResult bool    `json:"has_result"`
			Result    float64 `json:"result"`
		} `json:"turn1"`
		Turn2 struct {
			Status    string   `json:"status"`
			HasResult bool     `json:"has_result"`
			Result    []string `json:"result"`
		} `json:"turn2"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal smoke output %q: %v", stdout.String(), err)
	}
	if parsed.Turn1.Status != "completed" || !parsed.Turn1.HasResult || parsed.Turn1.Result != 1 {
		t.Fatalf("turn1 mismatch: %+v", parsed.Turn1)
	}
	if parsed.Turn2.Status != "completed" || !parsed.Turn2.HasResult || len(parsed.Turn2.Result) != 1 || parsed.Turn2.Result[0] != "parser" {
		t.Fatalf("turn2 mismatch: %+v", parsed.Turn2)
	}
}

func TestCLIServeStub(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"serve"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit for unimplemented serve stub")
	}
	if !strings.Contains(stderr.String(), "#43") {
		t.Fatalf("expected serve stub message referencing #43, got: %q", stderr.String())
	}
}
