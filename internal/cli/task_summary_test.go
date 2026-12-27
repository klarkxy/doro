package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/klarkxy/doro/internal/llm"
)

func TestCapabilitySummaryHonorsSystemOverride(t *testing.T) {
	a := &App{}
	eff := EffectiveConfig{RegisteredModules: []string{"mcp/svc_a"}, taskIndex: "Task index: mcp/svc_a [查询章节]"}
	if s := a.buildAgentSystemPromptWithConfig(eff, ResolvedSystemPrompt{}, ""); !strings.Contains(s, eff.taskIndex) {
		t.Fatal(s)
	}
	if s := a.buildAgentSystemPromptWithConfig(eff, ResolvedSystemPrompt{ReplaceBase: true, BaseText: "custom"}, ""); s != "custom" {
		t.Fatal(s)
	}
}

func TestSummaryBudgetConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	write := func(n int) {
		t.Helper()
		data := fmt.Sprintf(`{"max_summary_bytes":%d,"max_result_bytes":2048,"max_log_bytes":512}`, n)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	show := func(want int, args ...string) EffectiveConfig {
		t.Helper()
		app, stdout, stderr := newTestApp("", emptyEnv)
		if rc := app.Run(append(args, "--show-config")); rc != ExitOK {
			t.Fatalf("%v: exit %d, %s", args, rc, stderr)
		}
		var cfg EffectiveConfig
		if err := json.Unmarshal(stdout.Bytes(), &cfg); err != nil || cfg.MaxSummaryBytes != want || strings.Contains(stdout.String(), "Task index:") {
			t.Fatalf("%v: expected max_summary_bytes=%d, got %s (%v)", args, want, stdout, err)
		}
		return cfg
	}
	for _, args := range [][]string{nil, {"-p", "hi"}, {"acp"}, {"mcp"}, {"run"}, {"repl"}} {
		show(1024, args...)
		show(64, append(args, "--max-summary-bytes", "64")...)
	}
	if err := os.WriteFile(path, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	show(1024, "mcp", "--config", path)
	for _, raw := range []string{`"64"`, "64.5", "true"} {
		if err := os.WriteFile(path, []byte(`{"max_summary_bytes":`+raw+`}`), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadMCPConfigFile(path); err == nil || !strings.Contains(err.Error(), "max_summary_bytes") {
			t.Errorf("non-integer config %s: %v", raw, err)
		}
	}
	write(16384)
	show(16384, "mcp", "--config", path)
	got := show(1024, "mcp", "--config", path, "--max-summary-bytes", "1024")
	if got.MaxResultBytes != 2048 || got.MaxLogBytes != 512 {
		t.Fatalf("summary changed other limits: %+v", got)
	}
	for _, n := range []int{-1, 0, 63, 16385} {
		app, _, stderr := newTestApp("", emptyEnv)
		if rc := app.Run([]string{"mcp", "--max-summary-bytes", fmt.Sprint(n), "--show-config"}); rc != 2 || !strings.Contains(stderr.String(), "--max-summary-bytes") {
			t.Fatalf("bad flag %d: exit %d, %s", n, rc, stderr)
		}
		write(n)
		if _, err := LoadMCPConfigFile(path); err == nil || !strings.Contains(err.Error(), "max_summary_bytes") {
			t.Fatalf("bad config %d: %v", n, err)
		}
	}
}

func TestSummaryBudgetRejectsNull(t *testing.T) {
	doctor, out, _ := doctorFixture(t)
	path := filepath.Join(doctor.WorkDir, "mcp.json")
	if err := os.WriteFile(path, []byte(`{"max_summary_bytes":null}`), 0600); err != nil {
		t.Fatal(err)
	}
	app, _, stderr := newTestApp("", emptyEnv)
	if rc := app.Run([]string{"mcp", "--config", path, "--show-config"}); rc != 2 || !strings.Contains(stderr.String(), "max_summary_bytes") {
		t.Errorf("mcp accepted null or missed field name: exit %d, %s", rc, stderr)
	}
	if rc := doctor.Run([]string{"doctor", "--mcp-config", path}); rc != 1 || !strings.Contains(out.String(), "FAIL  mcp config") {
		t.Errorf("doctor failed to diagnose null: exit %d, %s", rc, out)
	}
}

func TestSummaryBudgetInAgentPrompts(t *testing.T) {
	for _, entry := range []string{"interactive", "prompt", "acp-pinned", "acp-dynamic"} {
		t.Run(entry, func(t *testing.T) {
			wd := t.TempDir()
			model := llm.NewMockClient(func(context.Context, llm.Request, func(llm.Event) error) (llm.Response, error) {
				return llm.Response{Content: "ok", StopReason: llm.StopReasonEndTurn}, nil
			})
			args := []string{"--preset", "coding", "--max-summary-bytes", "64"}
			if strings.HasPrefix(entry, "acp-") {
				if entry == "acp-pinned" {
					args = append(args, "--workdir", wd)
				}
				_, conn, stop := startCLITestACP(t, append([]string{"acp"}, args...), emptyEnv, wd, model)
				defer func() {
					if rc, stderr := stop(); rc != ExitOK {
						t.Errorf("acp exit %d: %s", rc, stderr)
					}
				}()
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				if _, err := conn.Initialize(ctx, acpsdk.InitializeRequest{ProtocolVersion: acpsdk.ProtocolVersionNumber}); err != nil {
					t.Fatal(err)
				}
				s, err := conn.NewSession(ctx, acpsdk.NewSessionRequest{Cwd: wd, McpServers: []acpsdk.McpServer{}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := conn.Prompt(ctx, acpsdk.PromptRequest{SessionId: s.SessionId, Prompt: []acpsdk.ContentBlock{acpsdk.TextBlock("hi")}}); err != nil {
					t.Fatal(err)
				}
			} else {
				app, _, stderr := newTestApp("// hi\nexit()\n", emptyEnv)
				app.LLMClient, app.WorkDir = model, wd
				if entry == "prompt" {
					args = append(args, "-p", "hi")
				}
				if rc := app.Run(args); rc != ExitOK {
					t.Fatalf("exit %d: %s", rc, stderr)
				}
			}
			requests := model.Requests()
			if len(requests) != 1 {
				t.Fatalf("got %d model requests", len(requests))
			}
			system := requests[0].System
			prefix := "Task index:"
			if entry == "acp-dynamic" {
				prefix = "Capabilities vary by workspace."
				if strings.Contains(system, "Task index:") {
					t.Fatal("advertised startup registry for dynamic ACP")
				}
			}
			_, tail, found := strings.Cut(system, prefix)
			line, _, _ := strings.Cut(tail, "\n")
			if !found || len(prefix)+len(line) > 64 || !strings.Contains(line, "help.search(query)") {
				t.Fatalf("missing or oversized summary: %q", system)
			}
		})
	}
}
