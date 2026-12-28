package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/mcpbridge"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func openBoundaryClient(t *testing.T, cfg Config) windowClient {
	t.Helper()
	if !cfg.HostCaps.IsEmpty() && cfg.Modules == nil {
		res, err := hostcap.Build(t.Context(), cfg.HostCaps, hostcap.ApplyOptions{
			WorkDirs:       cfg.WorkDirs,
			ConfineWorkDir: cfg.ConfineWorkDir,
			PathGuard:      cfg.Guardrails,
			TrustMode:      true,
			InitialEnv:     []string{"DORO_BOUNDARY_BASE=base"},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Close() })
		cfg.Modules = res.Registry
		cfg.BootstrapScripts = res.BootstrapScripts
		cfg.MisuseHints = res.MisuseHints
		cfg.UnavailableCapabilities = res.UnavailableCapabilities
	}
	cfg.TrustMode = true
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cs, _, cleanup := connectTestClient(t, srv)
	return windowClient{srv: srv, cs: cs, close: cleanup}
}

func TestMCPArchiveBoundary_SameWorkspaceAndExplicitNamespaceIsolation(t *testing.T) {
	for _, explicitNS := range []string{"", "review"} {
		label := "default-workspace-ns"
		if explicitNS != "" {
			label = "explicit-ns-" + explicitNS
		}
		t.Run(label, func(t *testing.T) {
			ws := t.TempDir()
			archiveDir := t.TempDir()

			// 1. Start with fs,exec and create named session "shared".
			cExec := openBoundaryClient(t, Config{
				HostCaps:       hostcap.FullLocal(),
				WorkDirs:       []string{ws},
				ConfineWorkDir: true,
				Namespace:      explicitNS,
				ArchiveDir:     archiveDir,
			})
			seedExec := cExec.run(t, "shared", `const fromExec = "wide-secret"; fromExec`)
			execID := seedExec.SessionID
			if execID == "" || seedExec.VMGeneration != 1 {
				t.Fatalf("unexpected seedExec: %+v", seedExec)
			}
			cExec.close()

			// 2. Start with fs:read on the same workspace (and same explicit namespace if set).
			//    Must NOT see "shared" by name OR by execID!
			cRO := openBoundaryClient(t, Config{
				HostCaps:       hostcap.ReadOnly(),
				WorkDirs:       []string{ws},
				ConfineWorkDir: true,
				Namespace:      explicitNS,
				ArchiveDir:     archiveDir,
			})
			if cRO.srv.Namespace() == cExec.srv.Namespace() {
				t.Fatalf("fs:read and fs,exec shared physical namespace %q", cRO.srv.Namespace())
			}
			roFirst := cRO.run(t, "shared", `const fromRO = "ro-only"; [typeof fromExec, (await session.history()).length].join("|")`)
			if roFirst.Status != "completed" || roFirst.VMGeneration != 1 || roFirst.SessionID == execID || roFirst.Result != "undefined|0" {
				t.Fatalf("fs:read unexpectedly loaded fs,exec archive by name: %+v", roFirst)
			}
			// Passing execID into fs:read must NOT wake the fs,exec archive either.
			roByID := cRO.run(t, execID, `[typeof fromExec, (await session.history()).length].join("|")`)
			if roByID.Status != "completed" || roByID.VMGeneration != 1 || roByID.SessionID == execID || roByID.Result != "undefined|0" {
				t.Fatalf("fs:read unexpectedly woke fs,exec archive by session_id: %+v", roByID)
			}
			roID := roFirst.SessionID
			cRO.close()

			// 3. Switch back to fs,exec (using equivalent unordered flags exec,fs) -> recovers
			//    original archived session by BOTH session_id and name!
			capsExecFS, err := hostcap.Parse("exec,fs")
			if err != nil {
				t.Fatal(err)
			}
			cExec2 := openBoundaryClient(t, Config{
				HostCaps:       capsExecFS,
				WorkDirs:       []string{ws},
				ConfineWorkDir: true,
				Namespace:      explicitNS,
				ArchiveDir:     archiveDir,
			})
			wakeExec := cExec2.run(t, execID, `throw new Error("must not run on beat 1")`)
			if wakeExec.Status != "session_archived" || wakeExec.SessionID != execID || wakeExec.Session != "shared" || wakeExec.VMGeneration != 2 {
				t.Fatalf("switching back to fs,exec did not recover original session by session_id: %+v", wakeExec)
			}
			cExec2.want(t, "shared", `await session.restore(); [fromExec, typeof fromRO].join("|")`, "wide-secret|undefined")
			cExec2.close()

			// 4. Switch back to fs:read -> recovers its own archived session independently!
			cRO2 := openBoundaryClient(t, Config{
				HostCaps:       hostcap.ReadOnly(),
				WorkDirs:       []string{ws},
				ConfineWorkDir: true,
				Namespace:      explicitNS,
				ArchiveDir:     archiveDir,
			})
			defer cRO2.close()
			wakeRO := cRO2.run(t, roID, `throw new Error("must not run on beat 1")`)
			if wakeRO.Status != "session_archived" || wakeRO.SessionID != roID || wakeRO.Session != "shared" || wakeRO.VMGeneration != 2 {
				t.Fatalf("switching back to fs:read did not recover its archived session: %+v", wakeRO)
			}
			cRO2.want(t, "shared", `await session.restore(); [fromRO, typeof fromExec].join("|")`, "ro-only|undefined")
		})
	}
}

func TestMCPArchiveBoundary_MCPServersGuardrailsAndExcludedSettings(t *testing.T) {
	wsA := t.TempDir()
	wsB := t.TempDir()
	archiveDir := t.TempDir()

	baseCfg := Config{
		HostCaps:       hostcap.FullLocal(),
		WorkDirs:       []string{wsA, wsB},
		ConfineWorkDir: true,
		Guardrails:     pathguard.PathGuardConfig{ProtectedPaths: []string{"secrets/**"}},
		MCPServerIdentities: []host.MCPServerIdentity{
			host.NewHTTPMCPServerIdentity("inventory", "https://staging.example.com/mcp?tenant=a"),
		},
		ArchiveDir:      archiveDir,
		MaxHotVMs:       4,
		IdleTTL:         10 * time.Minute,
		Timeout:         30 * time.Second,
		MaxResultBytes:  32 * 1024,
		MaxLogBytes:     16 * 1024,
		MaxSummaryBytes: 512,
	}

	c1 := openBoundaryClient(t, baseCfg)
	seed := c1.run(t, "work", `const tag = "original-scope"; tag`)
	c1.close()

	// Changing excluded runtime/scheduling/budget settings + equivalent HostCaps MUST reuse the same scope!
	sameScopeCfg := baseCfg
	sameScopeCfg.HostCaps = hostcap.HostCaps{FS: hostcap.FSReadWrite, Exec: true} // fs,exec == fs,exec,env
	sameScopeCfg.MaxHotVMs = 32
	sameScopeCfg.IdleTTL = 45 * time.Minute
	sameScopeCfg.ArchiveRetention = 48 * time.Hour
	sameScopeCfg.Timeout = 120 * time.Second
	sameScopeCfg.MaxResultBytes = 64 * 1024
	sameScopeCfg.MaxLogBytes = 32 * 1024
	sameScopeCfg.MaxSummaryBytes = 1024

	cSame := openBoundaryClient(t, sameScopeCfg)
	if cSame.srv.Namespace() != c1.srv.Namespace() {
		t.Fatalf("excluded settings changed physical scope: %q vs %q", cSame.srv.Namespace(), c1.srv.Namespace())
	}
	wake := cSame.run(t, "work", `1`)
	if wake.Status != "session_archived" || wake.SessionID != seed.SessionID {
		t.Fatalf("excluded settings failed to wake original archive: %+v", wake)
	}
	cSame.want(t, "work", `await session.restore(); tag`, "original-scope")
	cSame.close()

	// Changing MCP server URL/query, stdio args, guardrails, or primary workdir order MUST switch scopes!
	diverging := []struct {
		name string
		edit func(*Config)
	}{
		{"same-name MCP different URL", func(c *Config) {
			c.MCPServerIdentities = []host.MCPServerIdentity{
				host.NewHTTPMCPServerIdentity("inventory", "https://prod.example.com/mcp?tenant=a"),
			}
		}},
		{"same-name MCP different query", func(c *Config) {
			c.MCPServerIdentities = []host.MCPServerIdentity{
				host.NewHTTPMCPServerIdentity("inventory", "https://staging.example.com/mcp?tenant=b"),
			}
		}},
		{"stdio MCP different args", func(c *Config) {
			c.MCPServerIdentities = []host.MCPServerIdentity{
				host.NewStdioMCPServerIdentity("inventory", "node", []string{"mcp.js", "--prod"}),
			}
		}},
		{"guardrails changed", func(c *Config) {
			c.Guardrails = pathguard.PathGuardConfig{ProtectedPaths: []string{"secrets/**", "vault/**"}}
		}},
		{"primary workdir swapped", func(c *Config) {
			c.WorkDirs = []string{wsB, wsA}
		}},
	}
	for _, tc := range diverging {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseCfg
			tc.edit(&cfg)
			cOther := openBoundaryClient(t, cfg)
			defer cOther.close()
			if cOther.srv.Namespace() == c1.srv.Namespace() {
				t.Fatalf("%s did not switch scope", tc.name)
			}
			out := cOther.run(t, "work", `[typeof tag, (await session.history()).length].join("|")`)
			if out.Status != "completed" || out.VMGeneration != 1 || out.SessionID == seed.SessionID || out.Result != "undefined|0" {
				t.Fatalf("%s unexpectedly loaded original archive: %+v", tc.name, out)
			}
		})
	}
}

func TestMCPArchiveBoundary_LegacyArchiveNotAutoLoaded(t *testing.T) {
	ws := t.TempDir()
	archiveDir := t.TempDir()
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: archiveDir})
	if err != nil {
		t.Fatal(err)
	}
	// Seed legacy unbounded workspace archive and legacy bare explicit namespace archive.
	for _, legacy := range []host.SessionKey{
		{Namespace: host.NamespaceForWorkspaces(ws), Name: "legacy"},
		{Namespace: "review", Name: "legacy"},
	} {
		if _, err := store.Save(t.Context(), host.PersistedSession{
			SessionID:    "sess_legacy_" + legacy.Namespace,
			Key:          legacy,
			VMGeneration: 1,
			History:      []host.TurnRecord{{Turn: 1, Code: "const legacyVal = 1"}},
			Archive: host.ArchiveRecord{
				ArchivedAt:   time.Now(),
				Reason:       host.ArchiveReasonManual,
				VMGeneration: 1,
				Bindings:     []host.BindingSummary{{Name: "legacyVal", Type: "number", Restorable: true}},
				Snapshots:    map[string]json.RawMessage{"legacyVal": json.RawMessage(`1`)},
			},
		}, nil); err != nil {
			t.Fatal(err)
		}
	}

	for _, ns := range []string{"", "review"} {
		c := openBoundaryClient(t, Config{
			HostCaps:   hostcap.ReadOnly(),
			WorkDirs:   []string{ws},
			Namespace:  ns,
			ArchiveDir: archiveDir,
		})
		out := c.run(t, "legacy", `(await session.history()).length`)
		if out.Status != "completed" || out.VMGeneration != 1 || out.Result != float64(0) {
			t.Fatalf("ns=%q unexpectedly auto-loaded legacy archive: %+v", ns, out)
		}
		c.close()
	}
}

func TestMCPArchiveBoundary_SameScopeSafeRestore(t *testing.T) {
	t.Run("deleted CWD falls back to primary workspace with notice", func(t *testing.T) {
		ws := host.ResolveWorkspaceDir(t.TempDir())
		archiveDir := t.TempDir()
		sub := filepath.Join(ws, "ephemeral-sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}

		c1 := openBoundaryClient(t, Config{
			HostCaps:       hostcap.FullLocal(),
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			ArchiveDir:     archiveDir,
		})
		c1.want(t, "cwd-sess", `cd("ephemeral-sub"); pwd().endsWith("/ephemeral-sub").toString()`, "true")
		c1.close()

		// Remove the archived CWD before restarting.
		if err := os.RemoveAll(sub); err != nil {
			t.Fatal(err)
		}

		c2 := openBoundaryClient(t, Config{
			HostCaps:       hostcap.FullLocal(),
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			ArchiveDir:     archiveDir,
		})
		defer c2.close()
		wake := c2.run(t, "cwd-sess", `1`)
		if wake.Status != "session_archived" || !strings.Contains(wake.Notice, "fell back to the current primary workspace") {
			t.Fatalf("expected CWD fallback notice on wake beat 1, got %+v", wake)
		}
		wantCWD := filepath.ToSlash(ws)
		c2.want(t, "cwd-sess", `[pwd(), (await session.status()).cwd.replace(/\\/g, "/")].join("|")`, wantCWD+"|"+wantCWD)
	})

	t.Run("escaped or symlink-escaped CWD falls back with notice", func(t *testing.T) {
		ws := host.ResolveWorkspaceDir(t.TempDir())
		outside := host.ResolveWorkspaceDir(t.TempDir())
		archiveDir := t.TempDir()
		sub := filepath.Join(ws, "link-sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}

		c1 := openBoundaryClient(t, Config{
			HostCaps:       hostcap.ReadOnly(),
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			ArchiveDir:     archiveDir,
		})
		c1.want(t, "link-sess", `cd("link-sub"); pwd().endsWith("/link-sub").toString()`, "true")
		c1.close()

		if err := os.RemoveAll(sub); err != nil {
			t.Fatal(err)
		}
		// Prefer replacing with a symlink pointing outside; if OS disallows symlinks,
		// test replacing with a regular file so confinement/validation always runs.
		if err := os.Symlink(outside, sub); err != nil {
			if wErr := os.WriteFile(sub, []byte("not-a-dir"), 0o600); wErr != nil {
				t.Fatal(wErr)
			}
		}

		c2 := openBoundaryClient(t, Config{
			HostCaps:       hostcap.ReadOnly(),
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			ArchiveDir:     archiveDir,
		})
		defer c2.close()
		wake := c2.run(t, "link-sess", `1`)
		if wake.Status != "session_archived" || !strings.Contains(wake.Notice, "fell back to the current primary workspace") {
			t.Fatalf("expected fallback notice for replaced/escaped CWD, got %+v", wake)
		}
		c2.want(t, "link-sess", `pwd()`, filepath.ToSlash(ws))
	})

	t.Run("env disabled drops archived Env and UnsetEnv", func(t *testing.T) {
		ws := host.ResolveWorkspaceDir(t.TempDir())
		archiveDir := t.TempDir()
		cfg := Config{
			HostCaps:       hostcap.ReadOnly(),
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			ArchiveDir:     archiveDir,
		}
		scope := cfg.ResolveArchiveScope()
		store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: archiveDir})
		if err != nil {
			t.Fatal(err)
		}
		key := host.SessionKey{Namespace: scope.PhysicalNamespace, Name: "no-env"}
		if _, err := store.Save(t.Context(), host.PersistedSession{
			SessionID:    "sess_no_env",
			Key:          key,
			VMGeneration: 1,
			CWD:          ws,
			Env:          map[string]string{"INJECTED_VAR": "must-not-load"},
			UnsetEnv:     []string{"SOME_BASE"},
			Archive:      host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
		}, nil); err != nil {
			t.Fatal(err)
		}

		c := openBoundaryClient(t, cfg)
		defer c.close()
		wake := c.run(t, "no-env", `1`)
		if wake.Status != "session_archived" || wake.SessionID != "sess_no_env" {
			t.Fatalf("expected wake, got %+v", wake)
		}
		snap, ok := c.srv.HostManager().Get(key)
		if !ok {
			t.Fatalf("session not found after wake")
		}
		if len(snap.Env) != 0 || len(snap.UnsetEnv) != 0 {
			t.Fatalf("disabled env capability retained archived env=%v unset=%v", snap.Env, snap.UnsetEnv)
		}
	})

	t.Run("session.restore refuses to overwrite mounted host modules and controls", func(t *testing.T) {
		ws := host.ResolveWorkspaceDir(t.TempDir())
		archiveDir := t.TempDir()
		cfg := Config{
			HostCaps:       hostcap.FullLocal(),
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			ArchiveDir:     archiveDir,
		}
		scope := cfg.ResolveArchiveScope()
		store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: archiveDir})
		if err != nil {
			t.Fatal(err)
		}
		blocked := []string{"fs", "workspace", "session", "glob", "cd", "pwd", "exec", "$", "process"}
		bindings := []host.BindingSummary{{Name: "legit", Type: "number", Restorable: true}}
		snapshots := map[string]json.RawMessage{"legit": json.RawMessage(`42`)}
		for _, name := range blocked {
			bindings = append(bindings, host.BindingSummary{Name: name, Type: "string", Restorable: true})
			snapshots[name] = json.RawMessage(`"clobbered"`)
		}
		if _, err := store.Save(t.Context(), host.PersistedSession{
			SessionID:    "sess_clobber_guard",
			Key:          host.SessionKey{Namespace: scope.PhysicalNamespace, Name: "guard"},
			VMGeneration: 1,
			CWD:          ws,
			Archive: host.ArchiveRecord{
				ArchivedAt:   time.Now(),
				Reason:       host.ArchiveReasonManual,
				VMGeneration: 1,
				Bindings:     bindings,
				Snapshots:    snapshots,
			},
		}, nil); err != nil {
			t.Fatal(err)
		}

		c := openBoundaryClient(t, cfg)
		defer c.close()
		wake := c.run(t, "guard", `1`)
		if wake.Status != "session_archived" {
			t.Fatalf("expected wake beat 1, got %+v", wake)
		}
		c.want(t, "guard", `
			const rep = await session.restore();
			const skippedNames = (rep.skipped || []).map(s => s.name).sort().join(",");
			const intact = [
				fs === require("fs"),
				typeof fs.read === "function",
				typeof glob === "function",
				typeof cd === "function",
				typeof pwd === "function",
				typeof exec.run === "function",
				typeof $ === "function",
				typeof process.env === "object",
				typeof session.status === "function",
				typeof workspace === "undefined",
				legit === 42
			].every(Boolean);
			[rep.restored.join(","), skippedNames, String(intact)].join("|")
		`, "legit|$,cd,exec,fs,glob,process,pwd,session,workspace|true")
	})

	t.Run("hot VM LRU eviction and wake rebuilds globals without respawning downstream MCP", func(t *testing.T) {
		ws := host.ResolveWorkspaceDir(t.TempDir())
		archiveDir := t.TempDir()

		var serverInstantiations atomic.Int64
		var toolCalls atomic.Int64
		httpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
			serverInstantiations.Add(1)
			s := mcp.NewServer(&mcp.Implementation{Name: "downstream-counter", Version: "1.0.0"}, nil)
			mcp.AddTool(s, &mcp.Tool{Name: "ping", Description: "return call count"}, func(_ context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, map[string]any, error) {
				n := toolCalls.Add(1)
				return nil, map[string]any{"count": n}, nil
			})
			return s
		}, nil)
		ts := httptest.NewServer(httpHandler)
		defer ts.Close()

		buildRes, err := hostcap.Build(t.Context(), hostcap.FullLocal(), hostcap.ApplyOptions{
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			TrustMode:      true,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer buildRes.Close()

		spec := mcpbridge.MCPServerSpec{Name: "counter", URL: ts.URL}
		bridge, err := mcpbridge.ConnectMCPBridge(t.Context(), []mcpbridge.MCPServerSpec{spec}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer bridge.Close()
		if err := bridge.Register(buildRes.Static); err != nil {
			t.Fatal(err)
		}

		// Record downstream server creation count right after initial MCPBridge connect.
		initialInits := serverInstantiations.Load()
		if initialInits == 0 {
			t.Fatalf("expected downstream MCP server to be initialized once on connect")
		}

		c := openBoundaryClient(t, Config{
			HostCaps:                hostcap.FullLocal(),
			Modules:                 buildRes.Registry,
			BootstrapScripts:        buildRes.BootstrapScripts,
			MisuseHints:             buildRes.MisuseHints,
			UnavailableCapabilities: buildRes.UnavailableCapabilities,
			MCPServerNames:          []string{"counter"},
			MCPServerIdentities:     []host.MCPServerIdentity{host.NewHTTPMCPServerIdentity("counter", ts.URL)},
			WorkDirs:                []string{ws},
			ConfineWorkDir:          true,
			ArchiveDir:              archiveDir,
			MaxHotVMs:               1, // Forces LRU eviction when a second session runs.
			DisableIdleTTL:          true,
		})
		defer c.close()

		// Session "alpha" calls downstream MCP and defines a restorable variable.
		c.want(t, "alpha", `
			const kept = "after-lru";
			const res = await require("mcp/counter").call("ping", {});
			String(res.count === 1 && typeof fs.read === "function" && typeof $ === "function")
		`, "true")

		// Session "beta" forces LRU eviction of "alpha" (VM 1 closed + archived).
		c.run(t, "beta", `1 + 1`)
		if stats := c.srv.HostManager().Stats(); stats.TotalLRUDemotions < 1 {
			t.Fatalf("expected LRU demotion of alpha, stats=%+v", stats)
		}

		// Wake "alpha" -> Beat 1 notice -> Beat 2 rebuilds globals & reuses the exact same MCPBridge!
		wake := c.run(t, "alpha", `1`)
		if wake.Status != "session_archived" || wake.VMGeneration != 2 {
			t.Fatalf("expected LRU-evicted alpha to wake as gen 2, got %+v", wake)
		}
		c.want(t, "alpha", `
			await session.restore("kept");
			const res = await require("mcp/counter").call("ping", {});
			[kept, String(res.count === 2), String(fs === require("fs")), String(typeof pwd === "function"), String(typeof $ === "function")].join("|")
		`, "after-lru|true|true|true|true")

		if gotInits := serverInstantiations.Load(); gotInits != initialInits {
			t.Fatalf("downstream MCP server was re-initialized across LRU eviction/wake: before=%d after=%d", initialInits, gotInits)
		}
	})
}
