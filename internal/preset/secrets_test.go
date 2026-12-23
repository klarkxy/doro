package preset

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestSecretScrubberEnvAndRedaction(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/bin",
		"UNRELATED_VAR=keep-me",
		"DORO_NESTED=1",
		"DORO_NESTING_DEPTH=2",
		"DORO_API_KEY=sk-doro-primary-secret",
		"ANTHROPIC_API_KEY=sk-ant-secret",
		"ANTHROPIC_AUTH_TOKEN=tok-ant-auth",
		"OPENAI_API_KEY=sk-openai-secret",
		"GEMINI_API_KEY=AIza-gemini-secret",
		"ALIAS_TOKEN=sk-config-only-secret",
	}

	scrubber := NewSecretScrubberFromEnv(baseEnv, "sk-config-only-secret", "sk-config")
	scrubbed := scrubber.ScrubEnv(baseEnv)

	joined := strings.Join(scrubbed, "\n")
	for _, forbidden := range []string{
		"DORO_API_KEY",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"ALIAS_TOKEN",
		"sk-doro-primary-secret",
		"sk-config-only-secret",
	} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("ScrubEnv failed to strip %q:\n%s", forbidden, joined)
		}
	}
	for _, kept := range []string{"PATH=/usr/bin", "UNRELATED_VAR=keep-me", "DORO_NESTED=1", "DORO_NESTING_DEPTH=2"} {
		if !strings.Contains(joined, kept) {
			t.Errorf("ScrubEnv unexpectedly removed %q:\n%s", kept, joined)
		}
	}

	// Longest-first redaction prevents partial leftovers when one secret is a prefix of another.
	sample := "key1=sk-doro-primary-secret key2=sk-config-only-secret short=sk-config ok=keep-me"
	redacted := scrubber.Redact(sample)
	want := "key1=*** key2=*** short=*** ok=keep-me"
	if redacted != want {
		t.Fatalf("Redact() = %q, want %q", redacted, want)
	}
}

func TestShortPlaceholderSecretPreservesNestingAndOrdinaryOutput(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/bin",
		"CI=1",
		"NODE_ENV=test",
		"DORO_NESTED=1",
		"DORO_NESTING_DEPTH=1",
		"DORO_API_KEY=1",
		"OPENAI_API_KEY=test",
	}

	scrubber := NewSecretScrubberFromEnv(baseEnv)
	scrubbed := scrubber.ScrubEnv(baseEnv)
	joined := strings.Join(scrubbed, "\n")

	for _, forbidden := range []string{"DORO_API_KEY=", "OPENAI_API_KEY="} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("ScrubEnv should still strip reserved var %q:\n%s", forbidden, joined)
		}
	}
	for _, kept := range []string{"CI=1", "NODE_ENV=test", "DORO_NESTED=1", "DORO_NESTING_DEPTH=1"} {
		if !strings.Contains(joined, kept) {
			t.Errorf("ScrubEnv corrupted unrelated/internal var %q:\n%s", kept, joined)
		}
	}
	if got := scrubber.Redact("version 1.1 latest"); got != "version 1.1 latest" {
		t.Fatalf("short env placeholder key corrupted ordinary output: %q", got)
	}

	// Short local gateway tokens (< MinRedactSecretLen) passed explicitly do NOT
	// corrupt ordinary text ("localhost") or unrelated env vars (NODE_ENV=test, CI=1).
	explicitShort := NewSecretScrubber("local", "1", "test")
	if got := explicitShort.Redact("http://localhost:3425 version 1.1 latest"); got != "http://localhost:3425 version 1.1 latest" {
		t.Fatalf("short explicit token corrupted ordinary output: %q", got)
	}
	scrubbedShort := explicitShort.ScrubEnv([]string{"DORO_API_KEY=local", "DORO_NESTED=1", "CI=1", "NODE_ENV=test"})
	joinedShort := strings.Join(scrubbedShort, "\n")
	if strings.Contains(joinedShort, "DORO_API_KEY=") || !strings.Contains(joinedShort, "DORO_NESTED=1") ||
		!strings.Contains(joinedShort, "CI=1") || !strings.Contains(joinedShort, "NODE_ENV=test") {
		t.Fatalf("short explicit token ScrubEnv unexpected: %q", joinedShort)
	}
}

func TestFsReadAndExecTruncateAfterSecretRedaction(t *testing.T) {
	wsDir := t.TempDir()
	const secret = "sk-boundary-secret-token-98765"
	// Single secret spanning maxBytes=20.
	if err := os.WriteFile(filepath.Join(wsDir, "cut.txt"), []byte("0123456789"+secret+"TAIL"), 0o600); err != nil {
		t.Fatalf("write cut.txt: %v", err)
	}
	// Two secrets where redacting the first shortens the buffer and pulls a second secret to the cut boundary.
	if err := os.WriteFile(filepath.Join(wsDir, "two.txt"), []byte(secret+strings.Repeat("A", 75)+secret+"END"), 0o600); err != nil {
		t.Fatalf("write two.txt: %v", err)
	}

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{secret},
	})
	defer cleanup()

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const fs = require("fs");
			const r1 = await fs.read("cut.txt", { maxBytes: 20 });
			const r2 = await fs.read("cut.txt", { startLine: 1, endLine: 1, maxBytes: 20 });
			const r3 = await fs.read("two.txt", { maxBytes: 100 });
			({ c1: r1.content, t1: r1.truncated, c2: r2.content, c3: r3.content })
		`,
	})
	if err != nil {
		t.Fatalf("boundary fs.read failed: %v (res=%+v)", err, res)
	}
	m := res.Value.(map[string]any)
	if m["c1"] != "0123456789***TAIL" || m["c2"] != "0123456789***TAIL" || m["t1"] != false {
		t.Fatalf("expected full redacted content without false truncation, got %#v", m)
	}
	if c3 := m["c3"].(string); strings.Contains(c3, secret[:8]) {
		t.Fatalf("two-secret truncation leaked prefix of second secret: %q", c3)
	}

	// Verify finalizeExecStream also scrubs a trailing partial secret prefix when capture buffer caps out.
	scrubber := NewSecretScrubber(secret)
	buf := &limitedBuffer{limit: 100}
	_, _ = buf.Write([]byte(secret + strings.Repeat("A", 55) + secret))
	out, trunc := finalizeExecStream(buf, 80, scrubber)
	if !trunc || strings.Contains(out, secret[:8]) {
		t.Fatalf("finalizeExecStream leaked partial secret prefix: trunc=%v out=%q", trunc, out)
	}
}

func TestExecRunStripsAPIKeysAndRedactsOutputAndWidensStreamCap(t *testing.T) {
	wsDir := t.TempDir()

	// Set env vars for this test process (restored automatically by t.Setenv).
	const (
		envDoroKey   = "sk-env-doro-secret-999"
		envOpenAIKey = "sk-env-openai-secret-888"
		cfgActiveKey = "sk-file-active-secret-777"
		unrelatedVal = "ordinary-value-visible"
	)
	t.Setenv("DORO_API_KEY", envDoroKey)
	t.Setenv("OPENAI_API_KEY", envOpenAIKey)
	t.Setenv("DORO_TEST_UNRELATED_VAR", unrelatedVal)

	helperGo := `package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	switch os.Args[1] {
	case "env":
		fmt.Printf("DORO=%s|OPENAI=%s|UNRELATED=%s|NESTED=%s",
			os.Getenv("DORO_API_KEY"),
			os.Getenv("OPENAI_API_KEY"),
			os.Getenv("DORO_TEST_UNRELATED_VAR"),
			os.Getenv("DORO_NESTED"),
		)
	case "echo-secret":
		fmt.Printf("out:%s:%s", os.Args[2], os.Args[3])
		fmt.Fprintf(os.Stderr, "err:%s", os.Args[3])
	case "large":
		// 512 KiB > old 256 KiB hardExecMaxOutput cap
		fmt.Print(strings.Repeat("X", 512*1024))
	}
}
`
	if err := os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte("module example.com/sechelper\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "main.go"), []byte(helperGo), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	binName := "sechelper"
	if runtime.GOOS == "windows" {
		binName = "sechelper.exe"
	}
	binPath := filepath.Join(wsDir, binName)

	sess, cleanup := buildCodingSessionWithOpts(t, ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{cfgActiveKey},
	})
	defer cleanup()
	ctx := context.Background()

	// Build helper binary.
	rBuild, err := sess.Submit(ctx, mode.Request{
		Code: `await require("exec").run("go", ["build", "-o", inputs.binName, "."])`,
		Inputs: map[string]any{
			"binName": binName,
		},
	})
	if err != nil || rBuild.Value.(map[string]any)["exitCode"] != int64(0) {
		t.Fatalf("build helper failed: val=%#v err=%v", rBuild.Value, err)
	}

	// 1. Child process does NOT see DORO_API_KEY or OPENAI_API_KEY, but DOES see unrelated vars + DORO_NESTED.
	rEnv, err := sess.Submit(ctx, mode.Request{
		Code:   `await require("exec").run(inputs.bin, ["env"])`,
		Inputs: map[string]any{"bin": binPath},
	})
	if err != nil {
		t.Fatalf("exec env failed: %v", err)
	}
	envOut := rEnv.Value.(map[string]any)["stdout"].(string)
	wantEnv := "DORO=|OPENAI=|UNRELATED=" + unrelatedVal + "|NESTED=1"
	if envOut != wantEnv {
		t.Fatalf("child env output = %q, want %q", envOut, wantEnv)
	}

	// 2. If a child prints a registered doro API key literal to stdout or stderr, it is redacted to "***".
	rRedact, err := sess.Submit(ctx, mode.Request{
		Code:   `await require("exec").run(inputs.bin, ["echo-secret", inputs.k1, inputs.k2])`,
		Inputs: map[string]any{"bin": binPath, "k1": envDoroKey, "k2": cfgActiveKey},
	})
	if err != nil {
		t.Fatalf("exec echo-secret failed: %v", err)
	}
	rm := rRedact.Value.(map[string]any)
	if rm["stdout"] != "out:***:*"+"**" || rm["stderr"] != "err:***" {
		t.Fatalf("expected redacted stdout/stderr, got stdout=%q stderr=%q", rm["stdout"], rm["stderr"])
	}

	// 3. Large stdout (512 KiB > old 256 KiB cap) succeeds untruncated inside the window by default,
	// and timeoutMs > 5m (e.g. 600000ms) is accepted without error.
	rLarge, err := sess.Submit(ctx, mode.Request{
		Code: `const res = await require("exec").run(inputs.bin, ["large"], { timeoutMs: 600000 }); ({ len: res.stdout.length, truncated: res.stdoutTruncated })`,
		Inputs: map[string]any{"bin": binPath},
	})
	if err != nil {
		t.Fatalf("exec large failed: %v (res=%+v)", err, rLarge)
	}
	lm := rLarge.Value.(map[string]any)
	if lm["truncated"] != false || lm["len"] != int64(512*1024) {
		t.Fatalf("expected 512 KiB untruncated stdout, got len=%v truncated=%v", lm["len"], lm["truncated"])
	}
}
