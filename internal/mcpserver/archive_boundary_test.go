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
	"github.com/klarkxy/doro/mode"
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
		if len(cfg.BootstrapScripts) == 0 {
			cfg.BootstrapScripts = res.BootstrapScripts
		}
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
		buildRes, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			TrustMode:      true,
			InitialEnv:     []string{"DORO_BOUNDARY_BASE=base"},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer buildRes.Close()
		cfg := Config{
			HostCaps:                hostcap.ReadOnly(),
			Modules:                 buildRes.Registry,
			BootstrapScripts:        buildRes.BootstrapScripts,
			MisuseHints:             buildRes.MisuseHints,
			UnavailableCapabilities: buildRes.UnavailableCapabilities,
			WorkDirs:                []string{ws},
			ConfineWorkDir:          true,
			ArchiveDir:              archiveDir,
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
		buildRes, err := hostcap.Build(t.Context(), hostcap.FullLocal(), hostcap.ApplyOptions{
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			TrustMode:      true,
			InitialEnv:     []string{"DORO_BOUNDARY_BASE=base"},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer buildRes.Close()
		cfg := Config{
			HostCaps:                hostcap.FullLocal(),
			Modules:                 buildRes.Registry,
			BootstrapScripts:        buildRes.BootstrapScripts,
			MisuseHints:             buildRes.MisuseHints,
			UnavailableCapabilities: buildRes.UnavailableCapabilities,
			WorkDirs:                []string{ws},
			ConfineWorkDir:          true,
			ArchiveDir:              archiveDir,
		}
		scope := cfg.ResolveArchiveScope()
		store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: archiveDir})
		if err != nil {
			t.Fatal(err)
		}
		blocked := []string{"workspace", "session", "cd", "pwd", "exec", "$", "process"}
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
				typeof fs === "undefined",
				typeof require("node:fs/promises").readFile === "function",
				typeof glob === "undefined",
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
		`, "legit|$,cd,exec,process,pwd,session,workspace|true")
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
			String(res.count === 1 && typeof require("node:fs/promises").readFile === "function" && typeof $ === "function")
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
			[kept, String(res.count === 2), String(typeof require("node:fs/promises").readFile === "function"), String(typeof pwd === "function"), String(typeof $ === "function")].join("|")
		`, "after-lru|true|true|true|true")

		if gotInits := serverInstantiations.Load(); gotInits != initialInits {
			t.Fatalf("downstream MCP server was re-initialized across LRU eviction/wake: before=%d after=%d", initialInits, gotInits)
		}
	})
}

type opaqueCustomRegistry struct{}

func (opaqueCustomRegistry) LookupNative(string) (*mode.NativeModule, bool) { return nil, false }
func (opaqueCustomRegistry) LoadSource(string) ([]byte, error)              { return nil, mode.ErrModuleNotFound }
func (opaqueCustomRegistry) ListNative() []string                           { return nil }

func TestMCPArchiveBoundary_EmbeddedModulesAndFactoryDoNotCollideWithZeroModuleServer(t *testing.T) {
	ws := t.TempDir()
	archiveDir := t.TempDir()

	// 1. Embedder using hostcap.Build (like buildCodingServer) without duplicating
	//    HostCaps/ConfineWorkDir/ArchiveBoundary onto Config must stay isolated from
	//    both zero-module and narrower-cap servers while remaining deterministic across restarts.
	newBuildCoding := func(t *testing.T) windowClient {
		t.Helper()
		res, err := hostcap.Build(t.Context(), hostcap.FullLocal(), hostcap.ApplyOptions{
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			TrustMode:      true,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Close() })
		srv, err := New(Config{
			TrustMode:        true,
			Modules:          res.Registry,
			BootstrapScripts: res.BootstrapScripts,
			WorkDirs:         []string{ws},
			ArchiveDir:       archiveDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		cs, _, cleanup := connectTestClient(t, srv)
		return windowClient{srv: srv, cs: cs, close: cleanup}
	}

	cCoding1 := newBuildCoding(t)
	seed := cCoding1.run(t, "shared", `const secret = "coding-only"; secret`)
	cCoding1.close()

	cZero := openBoundaryClient(t, Config{
		WorkDirs:   []string{ws},
		ArchiveDir: archiveDir,
	})
	if cZero.srv.Namespace() == cCoding1.srv.Namespace() {
		t.Fatalf("embedded hostcap.Build server collided with zero-module server: %q", cZero.srv.Namespace())
	}
	zeroOut := cZero.run(t, "shared", `[typeof secret, (await session.history()).length].join("|")`)
	if zeroOut.Status != "completed" || zeroOut.Result != "undefined|0" {
		t.Fatalf("zero-module server unexpectedly loaded embedded coding archive: %+v", zeroOut)
	}
	cZero.close()

	// Restarting embedded hostcap.Build server deterministically recovers its own archive.
	cCoding2 := newBuildCoding(t)
	if cCoding2.srv.Namespace() != cCoding1.srv.Namespace() {
		t.Fatalf("embedded hostcap.Build namespace changed across restart: %q vs %q", cCoding2.srv.Namespace(), cCoding1.srv.Namespace())
	}
	wake := cCoding2.run(t, "shared", `1`)
	if wake.Status != "session_archived" || wake.SessionID != seed.SessionID {
		t.Fatalf("embedded hostcap.Build restart failed to wake its own archive: %+v", wake)
	}
	cCoding2.close()

	// Narrower hostcap.Build(ReadOnly) without Config.HostCaps also gets its own distinct scope.
	roRes, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
		WorkDirs:       []string{ws},
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer roRes.Close()
	roScope := (Config{Modules: roRes.Registry, WorkDirs: []string{ws}}).ResolveArchiveScope()
	if roScope.PhysicalNamespace == cCoding1.srv.Namespace() || roScope.PhysicalNamespace == cZero.srv.Namespace() {
		t.Fatalf("embedded ReadOnly registry collided with coding or zero scope: ro=%q coding=%q zero=%q",
			roScope.PhysicalNamespace, cCoding1.srv.Namespace(), cZero.srv.Namespace())
	}

	// 2. Custom StaticRegistry modules and opaque registries must not collide with zero-module or each other.
	regBilling := mode.NewStaticRegistry(nil)
	if err := regBilling.RegisterNative("billing", map[string]any{"ok": true}); err != nil {
		t.Fatal(err)
	}
	regAnalytics := mode.NewStaticRegistry(nil)
	if err := regAnalytics.RegisterNative("analytics", map[string]any{"ok": true}); err != nil {
		t.Fatal(err)
	}
	zeroScope := (Config{WorkDirs: []string{ws}}).ResolveArchiveScope()
	billingScope := (Config{Modules: regBilling, WorkDirs: []string{ws}}).ResolveArchiveScope()
	analyticsScope := (Config{Modules: regAnalytics, WorkDirs: []string{ws}}).ResolveArchiveScope()
	opaqueScope := (Config{Modules: opaqueCustomRegistry{}, WorkDirs: []string{ws}}).ResolveArchiveScope()
	factoryScope := (Config{
		WorkDirs: []string{ws},
		ModuleFactory: func(context.Context, host.VMSpec) (mode.ModuleRegistry, func() error, error) {
			return regBilling, nil, nil
		},
	}).ResolveArchiveScope()

	seen := map[string]string{
		zeroScope.PhysicalNamespace:      "zero",
		billingScope.PhysicalNamespace:   "billing",
		analyticsScope.PhysicalNamespace: "analytics",
		opaqueScope.PhysicalNamespace:    "opaque",
		factoryScope.PhysicalNamespace:   "factory",
	}
	if len(seen) != 5 {
		t.Fatalf("expected 5 distinct physical namespaces for zero/billing/analytics/opaque/factory, got %d: zero=%q billing=%q analytics=%q opaque=%q factory=%q",
			len(seen), zeroScope.PhysicalNamespace, billingScope.PhysicalNamespace, analyticsScope.PhysicalNamespace, opaqueScope.PhysicalNamespace, factoryScope.PhysicalNamespace)
	}
}

type foreignLookupArchiveStore struct {
	foreignKey host.SessionKey
	foreignID  string
	deletes    []host.SessionKey
}

func (s *foreignLookupArchiveStore) Save(_ context.Context, snap host.PersistedSession, _ host.VM) (*host.ArchiveRecord, error) {
	rec := snap.Archive
	return &rec, nil
}
func (s *foreignLookupArchiveStore) Load(_ context.Context, _ host.SessionKey) (*host.PersistedSession, error) {
	return nil, nil
}
func (s *foreignLookupArchiveStore) Delete(_ context.Context, key host.SessionKey) error {
	s.deletes = append(s.deletes, key.Normalize())
	return nil
}
func (s *foreignLookupArchiveStore) LookupSessionID(_ context.Context, _ string, id string) (host.SessionKey, bool, error) {
	if id == s.foreignID {
		return s.foreignKey, true, nil
	}
	return host.SessionKey{}, false, nil
}

type foreignListArchiveStore struct {
	foreignKey host.SessionKey
	foreignID  string
	deletes    []host.SessionKey
}

func (s *foreignListArchiveStore) Save(_ context.Context, snap host.PersistedSession, _ host.VM) (*host.ArchiveRecord, error) {
	rec := snap.Archive
	return &rec, nil
}
func (s *foreignListArchiveStore) Load(_ context.Context, _ host.SessionKey) (*host.PersistedSession, error) {
	return nil, nil
}
func (s *foreignListArchiveStore) Delete(_ context.Context, key host.SessionKey) error {
	s.deletes = append(s.deletes, key.Normalize())
	return nil
}
func (s *foreignListArchiveStore) List(_ context.Context, _ string) ([]host.PersistedSession, error) {
	return []host.PersistedSession{{SessionID: s.foreignID, Key: s.foreignKey}}, nil
}

func TestMCPArchiveBoundary_ForeignStoreKeyNeverDeletedOnReset(t *testing.T) {
	ws := t.TempDir()
	foreignKey := host.SessionKey{Namespace: "other", Name: "main"}
	const foreignID = "sess_foreign_123"

	cases := []struct {
		name      string
		makeStore func() (host.ArchiveStore, func() []host.SessionKey)
	}{
		{
			name: "LookupSessionID",
			makeStore: func() (host.ArchiveStore, func() []host.SessionKey) {
				st := &foreignLookupArchiveStore{foreignKey: foreignKey, foreignID: foreignID}
				return st, func() []host.SessionKey { return st.deletes }
			},
		},
		{
			name: "List",
			makeStore: func() (host.ArchiveStore, func() []host.SessionKey) {
				st := &foreignListArchiveStore{foreignKey: foreignKey, foreignID: foreignID}
				return st, func() []host.SessionKey { return st.deletes }
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, getDeletes := tc.makeStore()
			c := openBoundaryClient(t, Config{
				WorkDirs:     []string{ws},
				ArchiveStore: store,
			})
			defer c.close()

			out := c.run(t, foreignID, `await session.reset(); "ok"`)
			if out.Status != "completed" {
				t.Fatalf("run_code with session.reset() failed: %+v", out)
			}
			for _, delKey := range getDeletes() {
				if delKey.Namespace != c.srv.Namespace() {
					t.Fatalf("session.reset() deleted foreign archive key %+v (server namespace %q)", delKey, c.srv.Namespace())
				}
			}
		})
	}
}

type panickingProtectedGlobalsRegistry struct {
	*mode.StaticRegistry
}

func (r panickingProtectedGlobalsRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if name == "fs" {
		panic("boom in ProtectedGlobalsForRegistry")
	}
	return r.StaticRegistry.LookupNative(name)
}

func TestNewMCPSessionVM_PanicInProtectedGlobalsClosesVMAndRunsCleanup(t *testing.T) {
	cleanupCalled := false
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		_, _ = newMCPSessionVM(t.Context(), mcpVMBuildConfig{
			BaseRegistry: panickingProtectedGlobalsRegistry{StaticRegistry: mode.NewStaticRegistry(nil)},
			Cleanup: func() error {
				cleanupCalled = true
				return nil
			},
			Spec: host.VMSpec{SessionID: "s-panic", VMGeneration: 1},
		})
	}()
	if !panicked {
		t.Fatalf("expected panic from ProtectedGlobalsForRegistry")
	}
	if !cleanupCalled {
		t.Fatalf("expected vm.Close() / Cleanup to run when ProtectedGlobalsForRegistry panics after mode.New")
	}
}

func TestMCPArchiveBoundary_ModulesDirWhitespaceAndExplicitMismatchRejected(t *testing.T) {
	ws := t.TempDir()
	modsA := t.TempDir()
	modsB := t.TempDir()
	archDir := t.TempDir()

	// Whitespace-padded ModulesDir must derive the exact same scope as trimmed path (matching NewModuleMount).
	cClean := openBoundaryClient(t, Config{
		WorkDirs:   []string{ws},
		ModulesDir: modsA,
		ArchiveDir: archDir,
	})
	nsClean := cClean.srv.Namespace()
	cClean.close()

	cPadded := openBoundaryClient(t, Config{
		WorkDirs:   []string{ws},
		ModulesDir: " " + modsA + " ",
		ArchiveDir: archDir,
	})
	nsPadded := cPadded.srv.Namespace()
	cPadded.close()
	if nsClean != nsPadded {
		t.Fatalf("whitespace-padded ModulesDir diverged from trimmed ModulesDir: clean=%q padded=%q", nsClean, nsPadded)
	}

	// Pre-assembled ArchiveBoundary pointing to modsA must be rejected when runtime mounts modsB.
	staleBoundary := host.ArchiveBoundary{
		WorkDirs:   []string{ws},
		ModulesDir: modsA,
	}
	if _, err := New(Config{
		TrustMode:       true,
		WorkDirs:        []string{ws},
		ModulesDir:      modsB,
		ArchiveBoundary: &staleBoundary,
	}); err == nil {
		t.Fatalf("expected mcpserver.New to reject ArchiveBoundary with mismatched ModulesDir")
	}
}

func TestMCPArchiveBoundary_ReadOnlyLocalProcessPackageDoesNotBlockRestore(t *testing.T) {
	ws := t.TempDir()
	mods := t.TempDir()
	archDir := t.TempDir()
	for _, pkg := range []string{"process", "$"} {
		if err := os.MkdirAll(filepath.Join(mods, pkg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mods, pkg, "index.js"), []byte(`module.exports = { local: true };`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	newServer := func(t *testing.T) windowClient {
		t.Helper()
		mount, err := NewModuleMount(mods)
		if err != nil {
			t.Fatal(err)
		}
		loader, err := mount.Loader([]string{ws}, pathguard.PathGuardConfig{})
		if err != nil {
			mount.Close()
			t.Fatal(err)
		}
		res, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
		}, loader)
		if err != nil {
			mount.Close()
			t.Fatal(err)
		}
		res.PrependCleanup(mount.Close)
		t.Cleanup(func() { _ = res.Close() })
		return openBoundaryClient(t, Config{
			WorkDirs:        []string{ws},
			HostCaps:        hostcap.ReadOnly(),
			ConfineWorkDir:  true,
			Modules:         res.Registry,
			ModulesDir:      mods,
			HasLocalModules: true,
			ArchiveDir:      archDir,
		})
	}

	c1 := newServer(t)
	// Under Node-first (#428), built-in `process` is always mounted and must not be
	// hijacked by local mods/process/index.js; `$` is unmounted in ReadOnly so a local
	// mods/$/index.js must not falsely block user variable `$` from session.restore().
	out := c1.run(t, "proc-var", `const $ = 42; ({ dollar: $, builtInProc: typeof process === "object" && !process.local && Object.keys(process.env).length === 0 })`)
	if out.Status != "completed" {
		t.Fatalf("seed const $ = 42 failed: %+v", out)
	}
	seedMap, _ := out.Result.(map[string]any)
	if seedMap["dollar"] != float64(42) || seedMap["builtInProc"] != true {
		t.Fatalf("unexpected seed result: %+v", out.Result)
	}
	c1.close()

	c2 := newServer(t)
	defer c2.close()
	wake := c2.run(t, "proc-var", `1`)
	if wake.Status != "session_archived" {
		t.Fatalf("expected archive wake, got %+v", wake)
	}
	restored := c2.run(t, "proc-var", `const rep = await session.restore("$"); ({ restored: rep.restored || [], skipped: rep.skipped || [], val: $ })`)
	if restored.Status != "completed" {
		t.Fatalf("restore $ failed: %+v", restored)
	}
	m, _ := restored.Result.(map[string]any)
	if m["val"] != float64(42) {
		t.Fatalf("local mods/$/index.js falsely blocked session.restore('$'): %+v", restored.Result)
	}
}

func TestMCPArchiveBoundary_EmbeddedConfinedDefaultCWDIsolatedAcrossStartDirs(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	archDir := t.TempDir()

	buildInDir := func(t *testing.T, dir string) windowClient {
		t.Helper()
		t.Chdir(dir)
		res, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
			ConfineWorkDir: true,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Close() })
		return openBoundaryClient(t, Config{
			Modules:    res.Registry,
			ArchiveDir: archDir,
		})
	}

	cA := buildInDir(t, dirA)
	seed := cA.run(t, "main", `const fromA = "secret-A"; fromA`)
	if seed.Status != "completed" {
		t.Fatalf("seed in dirA failed: %+v", seed)
	}
	nsA := cA.srv.Namespace()
	cA.close()

	cB := buildInDir(t, dirB)
	defer cB.close()
	if cB.srv.Namespace() == nsA {
		t.Fatalf("embedded confined servers omitting WorkDirs collided across start dirs A and B: %q", nsA)
	}
	probe := cB.run(t, "main", `typeof fromA + "|" + (await session.history()).length`)
	if probe.Status != "completed" || probe.Result != "undefined|0" {
		t.Fatalf("dirB unexpectedly loaded dirA archive: %+v", probe)
	}
}

func TestMCPArchiveBoundary_EmbeddedHomeDirOverrideIsolatesTildeProtectedPaths(t *testing.T) {
	ws := t.TempDir()
	aliceHome := filepath.Join(ws, "alice")
	bobHome := filepath.Join(ws, "bob")
	archDir := t.TempDir()
	for _, d := range []string{filepath.Join(aliceHome, "vault"), filepath.Join(bobHome, "vault")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	buildWithHome := func(t *testing.T, home string) windowClient {
		t.Helper()
		res, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
			WorkDirs:       []string{ws},
			ConfineWorkDir: true,
			PathGuard: pathguard.PathGuardConfig{
				ProtectedPaths: []string{"~/vault/**"},
				HomeDir:        home,
			},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Close() })
		return openBoundaryClient(t, Config{
			Modules:    res.Registry,
			ArchiveDir: archDir,
		})
	}

	cAlice := buildWithHome(t, aliceHome)
	seed := cAlice.run(t, "vault-sess", `const secret = "bob-vault-data"; secret`)
	if seed.Status != "completed" {
		t.Fatalf("seed failed: %+v", seed)
	}
	nsAlice := cAlice.srv.Namespace()
	cAlice.close()

	cBob := buildWithHome(t, bobHome)
	defer cBob.close()
	if cBob.srv.Namespace() == nsAlice {
		t.Fatalf("HomeDir override change with ~/vault/** did not isolate archive scope: %q", nsAlice)
	}
	probe := cBob.run(t, "vault-sess", `typeof secret + "|" + (await session.history()).length`)
	if probe.Status != "completed" || probe.Result != "undefined|0" {
		t.Fatalf("bob server unexpectedly loaded alice archive: %+v", probe)
	}
}

func TestMCPArchiveBoundary_InferredMultiWorkDirsPreservesPrimaryOrder(t *testing.T) {
	base := t.TempDir()
	zProject := filepath.Join(base, "z-project")
	aReference := filepath.Join(base, "a-reference")
	for _, d := range []string{zProject, aReference} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wantPrimary := filepath.ToSlash(host.ResolveWorkspaceDir(zProject))

	// Case 1: Inferred from hostcap.Build Registry metadata (Config.WorkDirs omitted).
	res, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
		WorkDirs:       []string{zProject, aReference},
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()

	cMeta := openBoundaryClient(t, Config{
		Modules: res.Registry,
	})
	defer cMeta.close()
	outMeta := cMeta.run(t, "primary-meta", `require("workspace").pwd()`)
	if outMeta.Status != "completed" || outMeta.Result != wantPrimary {
		t.Fatalf("inferred multi-workdir pwd() = %#v (status=%s), want primary %q", outMeta.Result, outMeta.Status, wantPrimary)
	}

	// Case 2: Pre-assembled ArchiveBoundary with PrimaryWorkDir > secondary lexicographically.
	b := host.ArchiveBoundary{
		WorkDirs:       []string{zProject, aReference},
		HostCaps:       hostcap.ReadOnly(),
		ConfineWorkDir: true,
	}.Normalize()
	res2, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
		WorkDirs:       []string{zProject, aReference},
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res2.Close()

	cExplicit := openBoundaryClient(t, Config{
		Modules:         res2.Registry,
		ArchiveBoundary: &b,
	})
	defer cExplicit.close()
	outExplicit := cExplicit.run(t, "primary-explicit", `require("workspace").pwd()`)
	if outExplicit.Status != "completed" || outExplicit.Result != wantPrimary {
		t.Fatalf("explicit-boundary multi-workdir pwd() = %#v (status=%s), want primary %q", outExplicit.Result, outExplicit.Status, wantPrimary)
	}
}

func TestMCPArchiveBoundary_ExplicitBootstrapScriptGlobalsProtectedFromRestore(t *testing.T) {
	ws := t.TempDir()
	archDir := t.TempDir()

	// Seed an archive containing a restorable `readDoc` numeric binding inside the same scope.
	bootstrap := []string{`globalThis.readDoc = () => "host-shortcut"`}
	c1 := openBoundaryClient(t, Config{
		WorkDirs:         []string{ws},
		HostCaps:         hostcap.ReadOnly(),
		BootstrapScripts: bootstrap,
		ArchiveDir:       archDir,
	})
	ns := c1.srv.Namespace()
	c1.close()

	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: archDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(t.Context(), host.PersistedSession{
		SessionID:    "sess_boot_protect",
		Key:          host.SessionKey{Namespace: ns, Name: "boot-protect"},
		VMGeneration: 1,
		CWD:          ws,
		Archive: host.ArchiveRecord{
			ArchivedAt:   time.Now(),
			Reason:       host.ArchiveReasonManual,
			VMGeneration: 1,
			Bindings: []host.BindingSummary{
				{Name: "readDoc", Type: "number", Restorable: true},
				{Name: "userVal", Type: "number", Restorable: true},
			},
			Snapshots: map[string]json.RawMessage{
				"readDoc": json.RawMessage(`999`),
				"userVal": json.RawMessage(`7`),
			},
		},
	}, nil); err != nil {
		t.Fatal(err)
	}

	c2 := openBoundaryClient(t, Config{
		WorkDirs:         []string{ws},
		HostCaps:         hostcap.ReadOnly(),
		BootstrapScripts: bootstrap,
		ArchiveDir:       archDir,
	})
	defer c2.close()

	wake := c2.run(t, "boot-protect", `1`)
	if wake.Status != "session_archived" {
		t.Fatalf("expected archive wake, got %+v", wake)
	}
	out := c2.run(t, "boot-protect", `const rep = await session.restore(); ({ restored: rep.restored || [], skipped: (rep.skipped || []).map(s => s.name), fn: readDoc(), userVal })`)
	if out.Status != "completed" {
		t.Fatalf("restore failed: %+v", out)
	}
	m, _ := out.Result.(map[string]any)
	skipped, _ := m["skipped"].([]any)
	foundSkipped := false
	for _, s := range skipped {
		if s == "readDoc" {
			foundSkipped = true
		}
	}
	if !foundSkipped || m["fn"] != "host-shortcut" || m["userVal"] != float64(7) {
		t.Fatalf("explicit BootstrapScripts global readDoc was overwritten or not skipped: %+v", out.Result)
	}
}

func TestMCPArchiveBoundary_ModuleFactoryRequiresExplicitBoundaryAndValidatesRuntime(t *testing.T) {
	ws := t.TempDir()
	archDir := t.TempDir()

	roRes, err := hostcap.Build(t.Context(), hostcap.ReadOnly(), hostcap.ApplyOptions{
		WorkDirs:       []string{ws},
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer roRes.Close()

	codingRes, err := hostcap.Build(t.Context(), hostcap.HostCaps{FS: hostcap.FSReadWrite, Exec: true, Env: true}, hostcap.ApplyOptions{
		WorkDirs:  []string{ws},
		TrustMode: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer codingRes.Close()

	// 1. ModuleFactory with persistent archiving and no ArchiveBoundary must fail fast.
	if _, err := New(Config{
		TrustMode:  true,
		WorkDirs:   []string{ws},
		ArchiveDir: archDir,
		ModuleFactory: func(context.Context, host.VMSpec) (mode.ModuleRegistry, func() error, error) {
			return roRes.Registry, nil, nil
		},
	}); err == nil {
		t.Fatalf("expected New to reject persistent ModuleFactory without explicit ArchiveBoundary")
	}

	// 2. Two in-memory-only ModuleFactory servers without ArchiveBoundary must get distinct ephemeral scopes.
	sMem1, err := New(Config{
		TrustMode: true,
		WorkDirs:  []string{ws},
		ModuleFactory: func(context.Context, host.VMSpec) (mode.ModuleRegistry, func() error, error) {
			return roRes.Registry, nil, nil
		},
	})
	if err != nil {
		t.Fatalf("in-memory ModuleFactory 1 failed: %v", err)
	}
	defer sMem1.Close()
	sMem2, err := New(Config{
		TrustMode: true,
		WorkDirs:  []string{ws},
		ModuleFactory: func(context.Context, host.VMSpec) (mode.ModuleRegistry, func() error, error) {
			return codingRes.Registry, nil, nil
		},
	})
	if err != nil {
		t.Fatalf("in-memory ModuleFactory 2 failed: %v", err)
	}
	defer sMem2.Close()
	if sMem1.Namespace() == sMem2.Namespace() {
		t.Fatalf("distinct in-memory ModuleFactory servers collided on namespace %q", sMem1.Namespace())
	}

	// 3. Explicit ArchiveBoundary contradicting mounted Modules must be rejected by New.
	roBoundary := host.ArchiveBoundary{
		WorkDirs:       []string{ws},
		HostCaps:       hostcap.ReadOnly(),
		ConfineWorkDir: true,
	}
	if _, err := New(Config{
		TrustMode:       true,
		WorkDirs:        []string{ws},
		Modules:         codingRes.Registry,
		ArchiveBoundary: &roBoundary,
	}); err == nil {
		t.Fatalf("expected New to reject ArchiveBoundary(ReadOnly) paired with Coding registry")
	}

	// 4. ModuleFactory paired with explicit ArchiveBoundary(ReadOnly) must reject a Coding registry at VM creation.
	cMismatch := openBoundaryClient(t, Config{
		WorkDirs:        []string{ws},
		ArchiveDir:      archDir,
		ArchiveBoundary: &roBoundary,
		ModuleFactory: func(context.Context, host.VMSpec) (mode.ModuleRegistry, func() error, error) {
			return codingRes.Registry, nil, nil
		},
	})
	defer cMismatch.close()
	res, err := cMismatch.cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      RunCodeToolName,
		Arguments: map[string]any{"code": "1 + 1", "session": "bad-factory"},
	})
	if err == nil && !res.IsError {
		t.Fatalf("expected ModuleFactory returning Coding registry under ReadOnly ArchiveBoundary to be rejected, got %+v", res)
	}
}
