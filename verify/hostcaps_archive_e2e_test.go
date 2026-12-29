package verify

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestHostCapsE2E_CrossConfigArchiveIsolation verifies over real stdio that
// cold archives are isolated by normalized HostCaps: the same workspace,
// archive dir and session name under a different capability configuration
// never wakes another configuration's archive, while an equivalent spelling
// (fs,exec == exec,fs == fs,exec,env) resolves to the same scope.
func TestHostCapsE2E_CrossConfigArchiveIsolation(t *testing.T) {
	bin := buildSharedDoroBinary(t)
	env := hostCapsIsolatedEnv(t)
	ws := t.TempDir()
	archive := t.TempDir()

	scopeOf := func(capArg string) (string, []any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		out, stderr, exit, err := runDoroCmd(ctx, bin, env, ws, "",
			"mcp", "--cap", capArg, "--workdir", ".", "--archive-dir", archive, "--show-config")
		if err != nil || exit != 0 {
			t.Fatalf("--show-config --cap %s exit=%d err=%v stderr=%q", capArg, exit, err, stderr)
		}
		var cfg struct {
			ArchiveScope *struct {
				ScopeID  string `json:"scope_id"`
				HostCaps []any  `json:"host_caps"`
			} `json:"archive_scope"`
		}
		if err := json.Unmarshal([]byte(out), &cfg); err != nil || cfg.ArchiveScope == nil || cfg.ArchiveScope.ScopeID == "" {
			t.Fatalf("--show-config --cap %s missing archive_scope: %v\n%s", capArg, err, out)
		}
		return cfg.ArchiveScope.ScopeID, cfg.ArchiveScope.HostCaps
	}

	readOnlyScope, _ := scopeOf("fs:read")
	fullScope, fullCaps := scopeOf("fs,exec")
	for _, alias := range []string{"exec,fs", "fs,exec,env"} {
		if got, _ := scopeOf(alias); got != fullScope {
			t.Fatalf("--cap %s scope %q != --cap fs,exec scope %q", alias, got, fullScope)
		}
	}
	if readOnlyScope == fullScope {
		t.Fatalf("fs:read and fs,exec must not share archive scope %q", fullScope)
	}
	t.Logf("scopes: fs:read=%s fs,exec=%s host_caps=%v", readOnlyScope, fullScope, fullCaps)

	type turn struct {
		status    string
		sessionID string
		result    any
		seq       int64
		gen       int
	}
	runOnce := func(capArg string, code string) turn {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		proc := startRealMCPSubprocess(t, ctx, bin, env, ws,
			"mcp", "--cap", capArg, "--workdir", ".", "--archive-dir", archive)
		reply, err := proc.session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "run_code",
			Arguments: map[string]any{"session": "iso", "code": code},
		})
		if err != nil {
			t.Fatalf("run_code --cap %s: %v", capArg, err)
		}
		out := decodeMCPOutput(t, reply)
		// Graceful shutdown archives the live named session.
		if err := proc.CloseGracefully(5 * time.Second); err != nil {
			t.Fatalf("close --cap %s: %v", capArg, err)
		}
		return turn{out.Status, out.SessionID, out.Result, out.TurnSeq, out.VMGeneration}
	}

	// 1. Seed and archive a session under fs:read.
	roSeed := runOnce("fs:read", `const marker = "ro"; marker`)
	if roSeed.status != "completed" || roSeed.result != "ro" || roSeed.seq != 1 || roSeed.sessionID == "" {
		t.Fatalf("seed fs:read: %+v", roSeed)
	}
	// 2. Same name under fs,exec starts fresh: no wake, no visible history, distinct SessionID.
	fresh := runOnce("fs,exec", `({ marker: typeof marker, turns: (await session.history()).length })`)
	if fresh.status != "completed" || fresh.seq != 1 || fresh.gen != 1 || fresh.sessionID == "" {
		t.Fatalf("fs,exec must not wake the fs:read archive: %+v", fresh)
	}
	if fresh.sessionID == roSeed.sessionID {
		t.Fatalf("fs,exec reused fs:read session_id %q", roSeed.sessionID)
	}
	if m, _ := fresh.result.(map[string]any); m["marker"] != "undefined" || m["turns"] != float64(0) {
		t.Fatalf("fs,exec leaked fs:read history or bindings: %+v", fresh.result)
	}
	// 3. Equivalent spelling exec,fs resumes the exact fs,exec SessionID (two-beat wake).
	if wake := runOnce("exec,fs", `1`); wake.status != "session_archived" || wake.gen != 2 || wake.sessionID != fresh.sessionID {
		t.Fatalf("exec,fs should wake the fs,exec archive (%q): %+v", fresh.sessionID, wake)
	}
	// 4. fs:read still owns its own archive and wakes its own SessionID independently.
	if wake := runOnce("fs:read", `1`); wake.status != "session_archived" || wake.gen != 2 || wake.sessionID != roSeed.sessionID {
		t.Fatalf("fs:read should wake its own archive (%q): %+v", roSeed.sessionID, wake)
	}
}
