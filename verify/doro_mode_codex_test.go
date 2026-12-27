package verify

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/mcpserver"
)

var codexBinary = flag.String("codex-bin", "", "absolute path to Codex CLI for the offline stdio test")

// A new CODEX_HOME, local-only endpoints and file credential stores keep
// this independent of sign-in. No turn/start, exec, login or daemon calls.
const offlineCodex = `model_provider = "fixture"
model = "offline-model"
chatgpt_base_url = "http://127.0.0.1:1/"
cli_auth_credentials_store = "file"
mcp_oauth_credentials_store = "file"
check_for_update_on_startup = false
[model_providers.fixture]
name = "fixture"
base_url = "http://127.0.0.1:1/v1"
wire_api = "responses"
[analytics]
enabled = false
[features]
apps = false
`

func TestDoroModeCodex(t *testing.T) {
	if *codexBinary == "" {
		t.Skip("opt in with -args -codex-bin <absolute native executable>")
	}
	for _, initial := range []string{modeSkill, legacyModeSkill} {
		t.Run(initial, func(t *testing.T) {
			h := newModeHost(t, *codexBinary, "codex-bin")
			addShopStub(t, filepath.Dir(h.bin))
			root := filepath.Join(h.home, ".codex")
			if runtime.GOOS == "windows" {
				// The CLI can leave a transient sharing violation on the
				// empty home beyond testing.TempDir's short retry period.
				t.Cleanup(func() {
					deadline := time.Now().Add(12 * time.Second)
					for {
						err := os.RemoveAll(root)
						if err == nil {
							return
						}
						if time.Now().After(deadline) {
							t.Errorf("clean temporary Codex home: %v", err)
							return
						}
						time.Sleep(100 * time.Millisecond)
					}
				})
			}
			config := filepath.Join(root, "config.toml")
			// Check that this CLI actually honors CODEX_HOME before the first
			// mutating subcommand. The sentinel is never enabled or launched.
			h.write(config, offlineCodex+"\n[mcp_servers.doro_fixture]\nenabled = false\ncommand = "+strconv.Quote(h.bin)+"\n")
			checkCodexRegistrations(h, false, "doro_fixture")
			h.write(config, offlineCodex)
			register := func(name string, withCLI bool) {
				t.Helper()
				// Avoid archive wake-ups when repeating the published window
				// name through several short-lived app-server instances.
				args := []string{"--no-daemon", "mcp", "add", name, "--", h.bin, "mcp", "--preset", "coding", "--no-archive"}
				if withCLI {
					args = append(args, "--cli", shopCLIHint)
				}
				h.run(args...)
			}
			register("doro", false)
			saved := h.read(config)
			skills := filepath.Join(root, "skills")
			global, project := filepath.Join(root, "AGENTS.md"), filepath.Join(h.work, "AGENTS.md")
			h.write(filepath.Join(skills, initial, "SKILL.md"), h.skill(initial))
			h.write(global, "Synthetic global convention. Use $"+initial)
			h.write(project, "Synthetic project convention. Use $"+initial)
			checkCodexHost(h, initial, codexReady)
			if initial == legacyModeSkill {
				backup := t.TempDir()
				old := filepath.Join(skills, legacyModeSkill)
				next := filepath.Join(skills, modeSkill)
				h.must(os.CopyFS(filepath.Join(backup, "original"), os.DirFS(old)))
				rules := map[string]string{global: h.read(global), project: h.read(project)}
				h.must(os.Rename(old, next))
				h.write(filepath.Join(next, "SKILL.md"), h.skill(modeSkill))
				for rule, text := range rules {
					h.write(rule, strings.ReplaceAll(text, legacyModeSkill, modeSkill))
				}
				checkCodexHost(h, modeSkill, codexReady)
				h.must(os.Rename(next, filepath.Join(backup, "upgraded")))
				h.must(os.Rename(filepath.Join(backup, "original"), old))
				for rule, text := range rules {
					h.write(rule, text)
				}
				checkCodexHost(h, legacyModeSkill, codexReady)
				if h.read(config) != saved {
					t.Fatal("Skill migration changed the server registration")
				}
				return
			}

			// A repeated name updates a registration. An alias creates a second one.
			register("doro", false)
			checkCodexRegistrations(h, true, "doro")
			register("doro_copy", false)
			checkCodexHost(h, modeSkill, codexDuplicate)
			h.run("--no-daemon", "mcp", "remove", "doro_copy")
			// Verify removal before restoring the single-server snapshot.
			checkCodexRegistrations(h, true, "doro")
			const table = "[mcp_servers.doro]"
			h.write(config, strings.Replace(saved, table, table+"\nenabled = false", 1))
			checkCodexHost(h, modeSkill, codexDisabled)
			h.write(config, strings.Replace(saved, table, table+"\ndisabled_tools = [\"run_code\"]", 1))
			checkCodexHost(h, modeSkill, codexToolDisabled)
			h.write(config, saved)
			checkCodexHost(h, modeSkill, codexReady)
			register("doro", true)
			checkCodexHost(h, modeSkill, codexDeclaredCLI)
			h.run("--no-daemon", "mcp", "remove", "doro")
			checkCodexRegistrations(h, false)
		})
	}
}

func checkCodexRegistrations(h *modeHost, enabled bool, names ...string) {
	h.t.Helper()
	var servers []struct {
		Name      string
		Enabled   bool
		Transport struct{ Type, Command string }
	}
	h.inventory(&servers, "--no-daemon", "mcp", "list", "--json")
	var found []string
	for _, s := range servers {
		if s.Enabled != enabled || s.Transport.Type != "stdio" || s.Transport.Command != h.bin {
			h.t.Fatal("unexpected Codex registration, refusing to start app-server")
		}
		found = append(found, s.Name)
	}
	slices.Sort(found)
	if servers == nil || !slices.Equal(found, names) {
		h.t.Fatalf("expected Codex registrations %v", names)
	}
	h.t.Logf("codex mcp list: %v enabled=%t", names, enabled)
}

// Only a single request is in flight. Ignore notifications unrelated to our
// synthetic server and stop on ANY server request, including approvals.
type codexProbe struct {
	h       *modeHost
	in      *json.Encoder
	out     *json.Decoder
	id      int
	startup []string
}

func (p *codexProbe) call(method string, params, result any) {
	p.h.t.Helper()
	p.id++
	p.h.must(p.in.Encode(map[string]any{"id": p.id, "method": method, "params": params}))
	p.h.must(p.readResponse(method, result))
}

func (p *codexProbe) readResponse(method string, result any) error {
	for {
		var frame struct {
			ID     json.RawMessage
			Method string
			Params json.RawMessage
			Result json.RawMessage
			Error  *struct{ Code int }
		}
		if err := p.out.Decode(&frame); err != nil {
			return fmt.Errorf("read Codex %s response: %w", method, err)
		}
		// An RPC error can have a null or missing ID. Do not wait for another frame.
		if frame.Error != nil {
			return fmt.Errorf("Codex %s returned RPC error %d", method, frame.Error.Code)
		}
		if frame.ID == nil && frame.Method != "" {
			if frame.Method == "mcpServer/startupStatus/updated" {
				var event struct{ Name, Status string }
				if err := json.Unmarshal(frame.Params, &event); err != nil {
					return err
				}
				if event.Name == "doro" {
					p.startup = append(p.startup, event.Status)
				}
			}
			continue
		}
		if frame.Method != "" || string(frame.ID) != strconv.Itoa(p.id) {
			return fmt.Errorf("unexpected server request or response during %s, stopping", method)
		}
		return json.Unmarshal(frame.Result, result)
	}
}

func TestCodexProbeReadResponse(t *testing.T) {
	const success = `{"id":1,"result":"ok"}`
	const rpcError = "Codex initialize returned RPC error -32600"
	const unexpected = "unexpected server request or response during initialize, stopping"
	for _, tc := range []struct{ name, frame, want string }{
		{"null id", `{"id":null,"error":{"code":-32600,"message":"private"}}`, rpcError},
		{"missing id", `{"error":{"code":-32600}}`, rpcError},
		{"matching id", `{"id":1,"error":{"code":-32600}}`, rpcError},
		{"wrong id", `{"id":2,"result":"wrong"}`, unexpected},
		{"server request", `{"id":1,"method":"requestApproval"}`, unexpected},
		{"missing response id", `{"result":"wrong"}`, unexpected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A following success must never mask an error or a server request.
			p := codexProbe{id: 1, out: json.NewDecoder(strings.NewReader(tc.frame + "\n" + success))}
			var result string
			if err := p.readResponse("initialize", &result); err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}

	const notifications = `{"method":"other"}
{"method":"mcpServer/startupStatus/updated","params":{"name":"doro_copy","status":"starting"}}
{"method":"mcpServer/startupStatus/updated","params":{"name":"doro","status":"ready"}}
`
	p := codexProbe{id: 1, out: json.NewDecoder(strings.NewReader(notifications + success))}
	var result string
	if err := p.readResponse("initialize", &result); err != nil || result != "ok" || !slices.Equal(p.startup, []string{"ready"}) {
		t.Fatalf("response=%q startup=%v err=%v", result, p.startup, err)
	}
}

type codexState string

const (
	codexReady        codexState = "default"
	codexDuplicate    codexState = "duplicate"
	codexDisabled     codexState = "disabled server"
	codexToolDisabled codexState = "disabled tool"
	codexDeclaredCLI  codexState = "declared CLI"
)

func checkCodexHost(h *modeHost, id string, state codexState) {
	t := h.t
	t.Helper()
	servers := []string{"doro"}
	if state == codexDuplicate {
		servers = append(servers, "doro_copy")
	}
	checkCodexRegistrations(h, state != codexDisabled, servers...)
	// This command only renders the input list. Its output is not the
	// tool catalog. Check our markers without printing any of that list.
	input := h.run("--no-daemon", "debug", "prompt-input")
	for _, token := range []string{"Synthetic global convention. Use $" + id, "Synthetic project convention. Use $" + id, "/" + id + "/SKILL.md"} {
		if !strings.Contains(input, token) {
			t.Fatalf("debug prompt-input missing fixture marker %q", token)
		}
	}
	for _, other := range []string{modeSkill, legacyModeSkill} {
		if other != id && (strings.Contains(input, "convention. Use $"+other) || strings.Contains(input, "/"+other+"/SKILL.md")) {
			t.Fatal("stale doro reference in rendered input")
		}
	}
	t.Logf("debug prompt-input: both rules and %s listed, task index present=%t", id, strings.Contains(input, "Task index:"))

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := h.command(ctx, "--no-daemon", "app-server", "--stdio")
	stdin, err := cmd.StdinPipe()
	h.must(err)
	stdout, err := cmd.StdoutPipe()
	h.must(err)
	h.must(cmd.Start())
	defer func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("app-server exit: %v", err)
		}
	}()
	p := codexProbe{h: h, in: json.NewEncoder(stdin), out: json.NewDecoder(stdout)}
	var init struct{ CodexHome string }
	p.call("initialize", map[string]any{"clientInfo": map[string]string{"name": "doro_verify", "version": "0.1.0"}}, &init)
	root := filepath.Join(h.home, ".codex")
	if filepath.Clean(init.CodexHome) != root {
		t.Fatal("app-server did not use the temporary CODEX_HOME")
	}
	h.must(p.in.Encode(map[string]any{"method": "initialized", "params": struct{}{}}))
	p.checkSkill(root, id)
	var started struct {
		ModelProvider string
		Thread        struct{ ID string }
	}
	p.call("thread/start", map[string]any{"cwd": h.work, "ephemeral": true, "sandbox": "read-only"}, &started)
	thread := started.Thread.ID
	if thread == "" || started.ModelProvider != "fixture" {
		t.Fatal("expected a fresh thread with the offline provider")
	}
	if !p.checkTools(thread, servers, state) {
		return
	}
	call := func(args map[string]any) mcpserver.RunCodeOutput {
		t.Helper()
		var response struct {
			IsError           bool
			StructuredContent mcpserver.RunCodeOutput
		}
		p.call("mcpServer/tool/call", map[string]any{"threadId": thread, "server": "doro", "tool": "run_code", "arguments": args}, &response)
		if response.IsError {
			t.Fatal("Codex returned an MCP error")
		}
		return response.StructuredContent
	}
	checkModeWindow(t, call)
	checkModeSearch(t, call, state == codexDeclaredCLI)
}

func (p *codexProbe) checkSkill(root, id string) {
	h := p.h
	h.t.Helper()
	var inventory struct {
		Data []struct {
			Skills []struct {
				Name, Description, Path, Scope string
				Enabled                        bool
			}
		}
	}
	p.call("skills/list", map[string]any{"cwds": []string{h.work}, "forceReload": true}, &inventory)
	found := 0
	for _, wd := range inventory.Data {
		for _, s := range wd.Skills {
			if s.Name != modeSkill && s.Name != legacyModeSkill {
				continue
			}
			found++
			if !s.Enabled || s.Scope != "user" || s.Name != id ||
				filepath.Clean(s.Path) != filepath.Join(root, "skills", id, "SKILL.md") ||
				!strings.Contains(s.Description, "run_code") || h.read(s.Path) != h.skill(id) {
				h.t.Fatalf("expected enabled %s only at the temporary Skill path", id)
			}
		}
	}
	if found != 1 {
		h.t.Fatalf("expected exactly one doro Skill, got %d", found)
	}
}

type codexInventory struct {
	Data []struct {
		Name, RuntimeStatus, ToolsError string
		Instructions                    json.RawMessage
		ServerInfo                      struct{ Name string }
		Tools                           map[string]struct{ Name, Description string }
	}
	NextCursor string
}

func (s codexInventory) validate() error {
	// Only an explicit [] proves an empty inventory. A null result, missing
	// data or null data all leave the slice nil.
	if s.Data == nil {
		return errors.New("mcpServerStatus/list: expected a data array")
	}
	if s.NextCursor != "" {
		return errors.New("unexpected paginated server inventory")
	}
	return nil
}

func codexInstructionsState(raw json.RawMessage) (string, error) {
	if raw == nil {
		return "absent", nil
	}
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}
	if value == nil {
		return "null", nil
	}
	if *value == "" {
		return "empty", nil
	}
	return "nonempty", nil
}

func TestCodexInventory(t *testing.T) {
	for _, result := range []string{`null`, `{}`, `{"data":null}`, `{"data":[],"nextCursor":"more"}`} {
		var status codexInventory
		if err := json.Unmarshal([]byte(result), &status); err != nil {
			t.Fatal(err)
		}
		if status.validate() == nil {
			t.Errorf("accepted incomplete inventory %s", result)
		}
	}
	var empty codexInventory
	if err := json.Unmarshal([]byte(`{"data":[]}`), &empty); err != nil || empty.validate() != nil {
		t.Fatal("expected an explicit empty inventory to be valid")
	}

	var status codexInventory
	const result = `{"data":[{},{"instructions":null},{"instructions":""},{"instructions":"private"},{"instructions":false}]}`
	if err := json.Unmarshal([]byte(result), &status); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"absent", "null", "empty", "nonempty"} {
		if got, err := codexInstructionsState(status.Data[i].Instructions); err != nil || got != want {
			t.Errorf("instructions[%d]: got %q, %v, want %q", i, got, err, want)
		}
	}
	if _, err := codexInstructionsState(status.Data[4].Instructions); err == nil {
		t.Error("accepted non-string instructions")
	}
}

// thread/start can finish while MCP servers are still starting. Repeat only
// the read-only list call, never a tool call or a failed RPC.
func (p *codexProbe) listServers(thread string, servers []string, state codexState) codexInventory {
	t := p.h.t
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var status codexInventory
		p.call("mcpServerStatus/list", map[string]string{"threadId": thread}, &status)
		p.h.must(status.validate())
		if state == codexDisabled && len(status.Data) == 0 {
			return status
		}
		var actual []string
		starting := false
		for _, server := range status.Data {
			actual = append(actual, server.Name)
			if state == codexDisabled {
				continue
			}
			if server.ToolsError != "" {
				t.Fatal("Codex reported a tool inventory error")
			}
			switch server.RuntimeStatus {
			case "starting":
				starting = true
			case "connected":
			default:
				t.Fatalf("unexpected Codex server status %q", server.RuntimeStatus)
			}
		}
		slices.Sort(actual)
		if !slices.Equal(actual, servers) {
			t.Fatalf("expected runtime registrations %v", servers)
		}
		if !starting {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatal("Codex MCP server still starting after 10s")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestCodexProbeStartup(t *testing.T) {
	const replies = `{"id":1,"result":{"data":[{"name":"doro","runtimeStatus":"starting"}]}}
{"method":"mcpServer/startupStatus/updated","params":{"name":"doro","status":"ready"}}
{"id":2,"result":{"data":[{"name":"doro","runtimeStatus":"connected","serverInfo":{"name":"doro"},"tools":{}}]}}`
	var requests strings.Builder
	p := codexProbe{h: &modeHost{t: t}, in: json.NewEncoder(&requests), out: json.NewDecoder(strings.NewReader(replies))}
	if p.checkTools("fixture", []string{"doro"}, codexToolDisabled) {
		t.Fatal("disabled tool marked callable")
	}
	if p.id != 2 || strings.Count(requests.String(), `"method":"mcpServerStatus/list"`) != 2 || !slices.Equal(p.startup, []string{"ready"}) {
		t.Fatal("expected only two inventory reads and a ready notification")
	}
}

// Return true only for a single enabled tool. Never probe a disabled tool
// by trying to execute it or auto-approving a request.
func (p *codexProbe) checkTools(thread string, servers []string, state codexState) bool {
	t := p.h.t
	t.Helper()
	status := p.listServers(thread, servers, state)
	if state == codexDisabled && len(status.Data) == 0 {
		t.Log("disabled doro absent from runtime inventory")
		return false
	}
	for _, server := range status.Data {
		instructions, err := codexInstructionsState(server.Instructions)
		p.h.must(err)
		switch state {
		case codexDisabled:
			if server.RuntimeStatus != "disabled" || len(server.Tools) != 0 {
				t.Fatal("disabled doro still available")
			}
			t.Log("disabled doro has no tools")
			continue
		case codexToolDisabled:
			if server.ServerInfo.Name != "doro" || len(server.Tools) != 0 {
				t.Fatal("expected connected doro with run_code filtered out")
			}
			t.Log("doro connected, disabled_tools removed run_code")
			continue
		}
		tool := server.Tools["run_code"]
		if server.ServerInfo.Name != "doro" || len(server.Tools) != 1 || tool.Name != "run_code" {
			t.Fatal("expected connected doro with only run_code")
		}
		checkModeDescription(t, "Codex run_code.description", tool.Description, state == codexDeclaredCLI)
		t.Logf("pre-call: %s connected, run_code listed, instructions in status=%s", server.Name, instructions)
	}
	t.Logf("%s: doro startup=%v", state, p.startup)
	return state == codexReady || state == codexDeclaredCLI
}
