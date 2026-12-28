package verify

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Exercise the published snippet over stdio, including the empty window.
// A CLI declaration is descriptive only and requires an actual exec mount.
func TestDoroModeCatalogExamples(t *testing.T) {
	bin := buildSharedDoroBinary(t)
	example := integrationExample(t, "doro-mode/SKILL.md", "js discovery")
	resolve := integrationExample(t, "doro-mode/SKILL.md", "js resolve")
	for _, file := range []string{"doro-plugin/skills/doro-mode/SKILL.md", "../API.md"} {
		if integrationExample(t, file, "js discovery") != example || integrationExample(t, file, "js resolve") != resolve {
			t.Fatalf("discovery example differs in %s", file)
		}
	}
	helper, _, ok := strings.Cut(example, "const query = ")
	if !ok {
		t.Fatal("missing example query")
	}
	// Subtest names stay comma/colon-free: t.TempDir embeds them and --workdir splits on commas.
	for _, scope := range []string{"empty", "fs_read", "fs_exec"} {
		t.Run(scope, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			work := t.TempDir()
			args := []string{"mcp", "--workdir", work, "--cli", "doro_catalog_17=封面转换"}
			switch scope {
			case "fs_read":
				args = append(args, "--cap", "fs:read")
			case "fs_exec":
				args = append(args, "--cap", "fs,exec")
			}
			env := isolatedEnv(t, "APPDATA="+t.TempDir(), "LOCALAPPDATA="+t.TempDir(), "PATH="+t.TempDir())
			p := startRealMCPSubprocess(t, ctx, bin, env, work, args...)
			defer func() {
				if err := p.CloseGracefully(5 * time.Second); err != nil {
					t.Error(err)
				}
			}()
			run := func(src string) any {
				t.Helper()
				reply, err := p.session.CallTool(ctx, &mcp.CallToolParams{Name: "run_code", Arguments: map[string]any{"code": src}})
				if err != nil {
					t.Fatal(err)
				}
				out := decodeMCPOutput(t, reply)
				if reply.IsError || out.Status != "completed" || !out.HasResult || out.Truncated || out.Preview {
					t.Fatalf("discovery reply: %+v", out)
				}
				return out.Result
			}
			resolved := run(resolve)
			if scope == "empty" {
				if resolved != nil {
					t.Fatalf("unexpected module in empty window: %v", resolved)
				}
			} else if detail, ok := resolved.(string); !ok || !strings.Contains(detail, `help("fs")`) || !strings.Contains(detail, `require("fs")`) {
				t.Fatalf("unexpected resolved help: %v", resolved)
			}
			got := run(example)
			if scope == "empty" {
				page, ok := got.(map[string]any)
				if !ok || page["total"] != float64(0) || page["partial"] != false {
					t.Fatalf("unexpected empty page: %+v", got)
				}
			} else if detail, ok := got.(string); !ok || !strings.Contains(detail, `require("fs")["read"]`) || !strings.Contains(detail, ".content") {
				t.Fatalf("unexpected fs.read help: %v", got)
			}
			result := run(helper + `
				const ids=new Set()
				const first=help.search("")
				let page=first
				for(let i=0;page && i<20;i++){
					for(const row of page.matches) ids.add(row.id)
					page=nextSearchPage("",page)
				}
				const cli=help.search("封面转换").matches[0]
				if(page!==null || ids.size!==first.total || !ids.has("builtin::help.search")) throw Error("pagination")
				if(ids.has("function:fs:write")!==Boolean(cli)) throw Error("scope mismatch")
				return cli ? [cli.id, cli.status].join(" ") : "absent"
			`)
			want := "absent"
			if scope == "fs_exec" {
				want = "cli:exec:doro_catalog_17 not_found"
			}
			if result != want {
				t.Fatalf("CLI visibility: %v, want %q", result, want)
			}
			t.Logf("%s: discovery sample and pagination passed, CLI=%s", scope, result)
		})
	}
}
