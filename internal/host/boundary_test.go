package host_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func TestArchiveBoundaryNormalizationAndEquivalence(t *testing.T) {
	wsA := t.TempDir()
	wsB := t.TempDir()
	wsC := t.TempDir()
	mod1 := t.TempDir()
	mod2 := t.TempDir()

	base := host.ArchiveBoundary{
		WorkDirs:       []string{wsA, wsB},
		HostCaps:       hostcap.HostCaps{FS: hostcap.FSReadWrite, Exec: true}, // fs,exec (implies env)
		ConfineWorkDir: true,
		Guardrails: host.GuardrailBoundary{
			ProtectedPaths:      []string{"secrets/**", ".private"},
			ProtectedWritePaths: []string{"prod/**"},
			AllowedPaths:        []string{"public/.env.example"},
		},
		ModulesDir: mod1,
		MCPServers: []host.MCPServerIdentity{
			host.NewHTTPMCPServerIdentity("github", "https://api.example.com/mcp?tenant=alpha&token=super_secret_http_token_999"),
			host.NewStdioMCPServerIdentity("local", "node", []string{"server.js", "--env", "prod", "--api-key=super_secret_stdio_flag_888"}),
		},
	}
	baseScope := host.DeriveArchiveScope("", base)

	// 1. Equivalent HostCaps: fs,exec == exec,fs == fs,exec,env.
	parsedExecFS, err := hostcap.Parse("exec,fs")
	if err != nil {
		t.Fatal(err)
	}
	parsedFull, err := hostcap.Parse("fs,exec,env")
	if err != nil {
		t.Fatal(err)
	}
	for _, caps := range []hostcap.HostCaps{parsedExecFS, parsedFull, hostcap.FullLocal()} {
		alt := base
		alt.HostCaps = caps
		got := host.DeriveArchiveScope("", alt)
		if got.BoundaryID != baseScope.BoundaryID || got.ScopeID != baseScope.ScopeID || got.PhysicalNamespace != baseScope.PhysicalNamespace {
			t.Fatalf("equivalent HostCaps %v produced different scope: %+v vs %+v", caps, got, baseScope)
		}
	}

	// 2. Secondary workspace order & duplicates, guardrail order & duplicates, MCP server order,
	//    and HTTP scheme/host casing must produce the exact same scope.
	reordered := host.ArchiveBoundary{
		WorkDirs:       []string{wsA, wsB, wsA},
		HostCaps:       hostcap.FullLocal(),
		ConfineWorkDir: true,
		Guardrails: host.GuardrailBoundary{
			ProtectedPaths:      []string{" .private ", "secrets/**", ".private"},
			ProtectedWritePaths: []string{"prod/**", "prod/**"},
			AllowedPaths:        []string{"public/.env.example"},
		},
		ModulesDir: mod1,
		MCPServers: []host.MCPServerIdentity{
			host.NewStdioMCPServerIdentity("local", "node", []string{"server.js", "--env", "prod", "--api-key=super_secret_stdio_flag_888"}),
			host.NewHTTPMCPServerIdentity("github", "HTTPS://API.EXAMPLE.COM/mcp?tenant=alpha&token=super_secret_http_token_999"),
		},
	}
	reorderedScope := host.DeriveArchiveScope("", reordered)
	if reorderedScope.PhysicalNamespace != baseScope.PhysicalNamespace || reorderedScope.BoundaryID != baseScope.BoundaryID {
		t.Fatalf("equivalent reordered boundary produced different scope: %+v vs %+v", reorderedScope, baseScope)
	}

	// Secondary workdir order [A, B, C] == [A, C, B], but primary swap [A, B] != [B, A].
	abc1 := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{wsA, wsB, wsC}})
	abc2 := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{wsA, wsC, wsB}})
	if abc1.PhysicalNamespace != abc2.PhysicalNamespace {
		t.Fatalf("secondary workdir order changed scope: %+v vs %+v", abc1, abc2)
	}
	ab := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{wsA, wsB}})
	ba := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{wsB, wsA}})
	if ab.PhysicalNamespace == ba.PhysicalNamespace || ab.BoundaryID == ba.BoundaryID {
		t.Fatalf("swapped PrimaryWorkDir [A,B] vs [B,A] must produce different scopes: %+v vs %+v", ab, ba)
	}

	// 3. Every boundary-affecting change MUST produce a distinct scope.
	mutations := []struct {
		name string
		edit func(*host.ArchiveBoundary)
	}{
		{"host_caps fs:read", func(b *host.ArchiveBoundary) { b.HostCaps = hostcap.ReadOnly() }},
		{"host_caps fs only", func(b *host.ArchiveBoundary) { b.HostCaps = hostcap.HostCaps{FS: hostcap.FSReadWrite} }},
		{"host_caps env only", func(b *host.ArchiveBoundary) { b.HostCaps = hostcap.HostCaps{Env: true} }},
		{"host_caps none", func(b *host.ArchiveBoundary) { b.HostCaps = hostcap.None() }},
		{"confine_workdir false", func(b *host.ArchiveBoundary) { b.ConfineWorkDir = false }},
		{"primary workdir swap", func(b *host.ArchiveBoundary) { b.WorkDirs = []string{wsB, wsA} }},
		{"extra workdir", func(b *host.ArchiveBoundary) { b.WorkDirs = []string{wsA, wsB, wsC} }},
		{"protected_paths change", func(b *host.ArchiveBoundary) {
			b.Guardrails.ProtectedPaths = append([]string(nil), b.Guardrails.ProtectedPaths...)
			b.Guardrails.ProtectedPaths = append(b.Guardrails.ProtectedPaths, "vault/**")
		}},
		{"protected_write_paths change", func(b *host.ArchiveBoundary) { b.Guardrails.ProtectedWritePaths = []string{"staging/**"} }},
		{"allowed_paths change", func(b *host.ArchiveBoundary) { b.Guardrails.AllowedPaths = nil }},
		{"modules_dir change", func(b *host.ArchiveBoundary) { b.ModulesDir = mod2 }},
		{"modules_dir removed", func(b *host.ArchiveBoundary) { b.ModulesDir = "" }},
		{"mcp http different host", func(b *host.ArchiveBoundary) {
			b.MCPServers = []host.MCPServerIdentity{
				host.NewHTTPMCPServerIdentity("github", "https://prod.example.com/mcp?tenant=alpha&token=super_secret_http_token_999"),
				b.MCPServers[1],
			}
		}},
		{"mcp http different query", func(b *host.ArchiveBoundary) {
			b.MCPServers = []host.MCPServerIdentity{
				host.NewHTTPMCPServerIdentity("github", "https://api.example.com/mcp?tenant=beta&token=super_secret_http_token_999"),
				b.MCPServers[1],
			}
		}},
		{"mcp stdio different arg", func(b *host.ArchiveBoundary) {
			b.MCPServers = []host.MCPServerIdentity{
				b.MCPServers[0],
				host.NewStdioMCPServerIdentity("local", "node", []string{"server.js", "--env", "staging", "--api-key=super_secret_stdio_flag_888"}),
			}
		}},
		{"mcp stdio swapped arg order", func(b *host.ArchiveBoundary) {
			b.MCPServers = []host.MCPServerIdentity{
				b.MCPServers[0],
				host.NewStdioMCPServerIdentity("local", "node", []string{"server.js", "prod", "--env", "--api-key=super_secret_stdio_flag_888"}),
			}
		}},
		{"mcp added server", func(b *host.ArchiveBoundary) {
			b.MCPServers = append([]host.MCPServerIdentity(nil), b.MCPServers...)
			b.MCPServers = append(b.MCPServers, host.NewHTTPMCPServerIdentity("extra", "https://extra.example.com/mcp"))
		}},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			m := base
			tc.edit(&m)
			got := host.DeriveArchiveScope("", m)
			if got.BoundaryID == baseScope.BoundaryID || got.PhysicalNamespace == baseScope.PhysicalNamespace {
				t.Fatalf("mutation %q did not change boundary/scope: %+v vs %+v", tc.name, got, baseScope)
			}
		})
	}

	// 4. Secret non-leakage: raw URLs, query tokens, and stdio flags must never appear in
	//    MCPServerIdentity, ArchiveBoundary, ArchiveScope, or their JSON representations.
	rawBoundary, _ := json.Marshal(base.Normalize())
	rawScope, _ := json.Marshal(baseScope)
	combined := string(rawBoundary) + "\n" + string(rawScope) + "\n" + baseScope.PhysicalNamespace + "\n" + baseScope.LogicalNamespace
	for _, secret := range []string{
		"super_secret_http_token_999",
		"super_secret_stdio_flag_888",
		"api.example.com",
		"server.js",
	} {
		if strings.Contains(combined, secret) {
			t.Fatalf("boundary/scope leaked sensitive MCP target detail %q: %s", secret, combined)
		}
	}
}

func TestDeriveArchiveScope_ExplicitNamespaceAndLegacyNonFallback(t *testing.T) {
	ws := t.TempDir()
	archiveDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:       archiveDir,
		Retention: 24 * time.Hour,
		Clock:     clk.Now,
	})
	if err != nil {
		t.Fatalf("NewFileArchiveStore: %v", err)
	}

	// Explicit --namespace review MUST still isolate by ArchiveBoundary.
	reviewExec := host.DeriveArchiveScope("review", host.ArchiveBoundary{
		WorkDirs: []string{ws},
		HostCaps: hostcap.FullLocal(),
	})
	reviewRO := host.DeriveArchiveScope("review", host.ArchiveBoundary{
		WorkDirs: []string{ws},
		HostCaps: hostcap.ReadOnly(),
	})
	auditRO := host.DeriveArchiveScope("audit", host.ArchiveBoundary{
		WorkDirs: []string{ws},
		HostCaps: hostcap.ReadOnly(),
	})
	defaultRO := host.DeriveArchiveScope("", host.ArchiveBoundary{
		WorkDirs: []string{ws},
		HostCaps: hostcap.ReadOnly(),
	})

	if reviewExec.LogicalNamespace != "review" || !reviewExec.ExplicitNamespace {
		t.Fatalf("expected explicit logical namespace review, got %+v", reviewExec)
	}
	if reviewExec.PhysicalNamespace == reviewRO.PhysicalNamespace {
		t.Fatalf("same explicit namespace with different HostCaps must isolate: %+v vs %+v", reviewExec, reviewRO)
	}
	if reviewRO.BoundaryID != auditRO.BoundaryID || reviewRO.PhysicalNamespace == auditRO.PhysicalNamespace {
		t.Fatalf("different logical namespaces with same boundary should share BoundaryID but differ in PhysicalNamespace: %+v vs %+v", reviewRO, auditRO)
	}
	if defaultRO.ExplicitNamespace || defaultRO.LogicalNamespace != host.NamespaceForWorkspaces(ws) {
		t.Fatalf("expected default workspace logical namespace, got %+v", defaultRO)
	}
	if defaultRO.PhysicalNamespace == reviewRO.PhysicalNamespace {
		t.Fatalf("default and explicit namespace must differ")
	}

	// Seed legacy unbounded archives (old ws_<hash> and bare "review").
	ctx := context.Background()
	legacyWSKey := host.SessionKey{Namespace: host.NamespaceForWorkspaces(ws), Name: "main"}
	legacyReviewKey := host.SessionKey{Namespace: "review", Name: "main"}
	for i, k := range []host.SessionKey{legacyWSKey, legacyReviewKey} {
		if _, err := store.Save(ctx, host.PersistedSession{
			SessionID:    "sess_legacy_" + string(rune('a'+i)),
			Key:          k,
			VMGeneration: 1,
			Archive:      host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
		}, nil); err != nil {
			t.Fatalf("Save legacy %v: %v", k, err)
		}
	}

	// New versioned scopes MUST NOT auto-load legacy archives.
	for _, scope := range []host.ArchiveScope{defaultRO, reviewRO, reviewExec} {
		if loaded, err := store.Load(ctx, host.SessionKey{Namespace: scope.PhysicalNamespace, Name: "main"}); err != nil || loaded != nil {
			t.Fatalf("scope %+v unexpectedly loaded legacy archive: loaded=%+v err=%v", scope, loaded, err)
		}
		if _, found, err := store.LookupSessionID(ctx, scope.PhysicalNamespace, "sess_legacy_a"); err != nil || found {
			t.Fatalf("LookupSessionID unexpectedly found legacy archive in %+v", scope)
		}
		if list, err := store.List(ctx, scope.PhysicalNamespace); err != nil || len(list) != 0 {
			t.Fatalf("List unexpectedly returned legacy archive in %+v: %+v", scope, list)
		}
	}

	// Legacy archives MUST still expire naturally under existing retention pruning.
	clk.Advance(25 * time.Hour)
	pruned, err := store.PruneExpired(ctx)
	if err != nil || pruned != 2 {
		t.Fatalf("PruneExpired = (%d, %v), want (2, nil)", pruned, err)
	}
}

func TestCountScopeArchives_ReadOnlyAndMatchesList(t *testing.T) {
	dir := t.TempDir()
	ws := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{
		Dir:               dir,
		Retention:         24 * time.Hour,
		AutoPruneInterval: 0,
		Clock:             clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	scopeA := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{ws}, HostCaps: hostcap.FullLocal()})
	scopeB := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{ws}, HostCaps: hostcap.ReadOnly()})
	ctx := context.Background()

	// 1 expired archive in scopeA
	if _, err := store.Save(ctx, host.PersistedSession{
		SessionID: "sess_old",
		Key:       host.SessionKey{Namespace: scopeA.PhysicalNamespace, Name: "old"},
		Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatal(err)
	}
	clk.Advance(30 * time.Hour)

	// 2 active archives in scopeA, 1 active archive in scopeB
	for _, name := range []string{"one", "two"} {
		if _, err := store.Save(ctx, host.PersistedSession{
			SessionID: "sess_" + name,
			Key:       host.SessionKey{Namespace: scopeA.PhysicalNamespace, Name: name},
			Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Save(ctx, host.PersistedSession{
		SessionID: "sess_b",
		Key:       host.SessionKey{Namespace: scopeB.PhysicalNamespace, Name: "only-b"},
		Archive:   host.ArchiveRecord{ArchivedAt: clk.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Read-only count on scopeA returns 2 without deleting the expired file!
	scopeADir := host.ArchiveScopeDir(dir, scopeA.PhysicalNamespace)
	entriesBefore, err := os.ReadDir(scopeADir)
	if err != nil || len(entriesBefore) != 3 {
		t.Fatalf("expected 3 files before CountScopeArchives, got %d (%v)", len(entriesBefore), err)
	}
	count, exists, err := host.CountScopeArchives(dir, scopeA.PhysicalNamespace, 24*time.Hour, clk.Now())
	if err != nil || !exists || count != 2 {
		t.Fatalf("CountScopeArchives(scopeA) = (%d, %t, %v), want (2, true, nil)", count, exists, err)
	}
	entriesAfter, err := os.ReadDir(scopeADir)
	if err != nil || len(entriesAfter) != 3 {
		t.Fatalf("CountScopeArchives modified disk files: before=%d after=%d err=%v", len(entriesBefore), len(entriesAfter), err)
	}

	// Non-existent scope returns (0, false, nil) and creates no directory.
	scopeC := host.DeriveArchiveScope("empty", host.ArchiveBoundary{WorkDirs: []string{ws}})
	countC, existsC, err := host.CountScopeArchives(dir, scopeC.PhysicalNamespace, 24*time.Hour, clk.Now())
	if err != nil || existsC || countC != 0 {
		t.Fatalf("CountScopeArchives(scopeC) = (%d, %t, %v), want (0, false, nil)", countC, existsC, err)
	}
	if _, statErr := os.Stat(host.ArchiveScopeDir(dir, scopeC.PhysicalNamespace)); !os.IsNotExist(statErr) {
		t.Fatalf("CountScopeArchives created scope directory for absent scope")
	}
}

type crossScopeStore struct {
	returned *host.PersistedSession
}

func (s *crossScopeStore) Save(_ context.Context, snap host.PersistedSession, _ host.VM) (*host.ArchiveRecord, error) {
	rec := snap.Archive
	return &rec, nil
}
func (s *crossScopeStore) Load(_ context.Context, _ host.SessionKey) (*host.PersistedSession, error) {
	return s.returned, nil
}
func (s *crossScopeStore) Delete(_ context.Context, _ host.SessionKey) error { return nil }

func TestRestorePolicy_PreLoadScopeGuardDiscardEnvAndCWDFallback(t *testing.T) {
	ctx := context.Background()
	ws := host.ResolveWorkspaceDir(t.TempDir())
	outside := host.ResolveWorkspaceDir(t.TempDir())
	sub := filepath.Join(ws, "sub")
	protectedDir := filepath.Join(ws, "secrets")
	for _, d := range []string{sub, protectedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	pg, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{
		ProtectedPaths: []string{"secrets/**"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pre-load scope check rejects cross-namespace record from custom store BEFORE
	//    loading History, manifest, bindings, CWD, or Env.
	scope := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{ws}, HostCaps: hostcap.ReadOnly(), ConfineWorkDir: true})
	foreign := &host.PersistedSession{
		SessionID:    "sess_foreign",
		Key:          host.SessionKey{Namespace: "other_scope", Name: "main"},
		VMGeneration: 5,
		CWD:          outside,
		Env:          map[string]string{"FOREIGN": "1"},
		History:      []host.TurnRecord{{Turn: 1, Code: "secret_history"}},
		Archive:      host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 5},
	}
	mgrMismatch, err := host.NewManager(host.Config{
		DisableReaper: true,
		DefaultCWD:    ws,
		ArchiveStore:  &crossScopeStore{returned: foreign},
		RestorePolicy: &host.RestorePolicy{
			ExpectedNamespace: scope.PhysicalNamespace,
			PathGuard:         pg,
			DiscardEnv:        true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgrMismatch.Close()

	acq, err := mgrMismatch.Acquire(ctx, host.SessionKey{Namespace: scope.PhysicalNamespace, Name: "main"}, host.AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if acq.WokeFromArchive || !acq.Created || acq.Session.SessionID == "sess_foreign" || len(acq.Session.History) != 0 || len(acq.Session.Env) != 0 || acq.Session.CWD != ws {
		t.Fatalf("foreign archive leaked into new session: %+v", acq)
	}

	// 2. Same-scope archive with DiscardEnv=true + invalid CWDs (deleted, outside, protected, non-dir)
	//    must drop archived Env/UnsetEnv and fall back to PrimaryRoot with a clear notice.
	fileAsDir := filepath.Join(ws, "notadir")
	if err := os.WriteFile(fileAsDir, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	deletedDir := filepath.Join(ws, "gone")
	cases := []struct {
		name string
		cwd  string
	}{
		{"deleted", deletedDir},
		{"outside confined workspace", outside},
		{"protected path", protectedDir},
		{"regular file instead of dir", fileAsDir},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := host.SessionKey{Namespace: scope.PhysicalNamespace, Name: "restore-case"}
			var gotSpec host.VMSpec
			mgr, err := host.NewManager(host.Config{
				DisableReaper: true,
				DefaultCWD:    ws,
				ArchiveStore: &crossScopeStore{returned: &host.PersistedSession{
					SessionID:    "sess_same_scope",
					Key:          key,
					VMGeneration: 1,
					InitialCWD:   tc.cwd,
					CWD:          tc.cwd,
					Env:          map[string]string{"STALE_ENV": "must-drop"},
					UnsetEnv:     []string{"BASE_KEY"},
					Archive:      host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
				}},
				VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
					gotSpec = spec
					return host.ModeVMFactory(mode.Options{})(ctx, spec)
				},
				RestorePolicy: &host.RestorePolicy{
					ExpectedNamespace: scope.PhysicalNamespace,
					PathGuard:         pg,
					DiscardEnv:        true,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()

			res, err := mgr.Submit(ctx, key, mode.Request{Code: "1"}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
			if err != nil {
				t.Fatal(err)
			}
			if !res.WokeFromArchive || res.Result.Status != host.StatusSessionArchived {
				t.Fatalf("expected two-beat archive wake, got %+v", res)
			}
			if !strings.Contains(res.Notice, "fell back to the current primary workspace") {
				t.Fatalf("expected CWD fallback notice, got %q", res.Notice)
			}
			if gotSpec.CWD != ws || gotSpec.InitialCWD != ws {
				t.Fatalf("expected fallback VMSpec CWD/InitialCWD = %q, got CWD=%q InitialCWD=%q", ws, gotSpec.CWD, gotSpec.InitialCWD)
			}
			if len(gotSpec.Env) != 0 || len(gotSpec.UnsetEnv) != 0 {
				t.Fatalf("DiscardEnv=true leaked archived env into VMSpec: env=%v unset=%v", gotSpec.Env, gotSpec.UnsetEnv)
			}
			snap, ok := mgr.Get(key)
			if !ok || snap.CWD != ws || len(snap.Env) != 0 || len(snap.UnsetEnv) != 0 {
				t.Fatalf("logical session did not sanitize CWD/Env on wake: %+v", snap)
			}
		})
	}
}

func TestModeVM_RestoreSlotsProtectsMountedHostModulesAndControls(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	buildRes, err := hostcap.Build(ctx, hostcap.FullLocal(), hostcap.ApplyOptions{
		WorkDir:        ws,
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer buildRes.Close()

	vm, err := host.ModeVMFactory(mode.Options{Modules: buildRes.Registry})(ctx, host.VMSpec{SessionID: "s1", VMGeneration: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	mvm := vm.(*host.ModeVM)

	protectedNames := []string{
		"fs", "workspace", "exec", "$", "process", "cd", "pwd", "glob",
		"session", "doro", "user", "show_view", "ask_view",
		"require", "help", "dir", "exit", "sleep", "_", "_1", "_error",
		"setTimeout", "__doro_internal",
	}
	payload := map[string]json.RawMessage{
		"safeData": json.RawMessage(`{"ok":true}`),
	}
	for _, name := range protectedNames {
		payload[name] = json.RawMessage(`"overwritten"`)
	}

	rep, err := mvm.RestoreSlots(ctx, payload)
	if err != nil {
		t.Fatalf("RestoreSlots: %v", err)
	}
	if len(rep.Restored) != 1 || rep.Restored[0] != "safeData" {
		t.Fatalf("expected only safeData restored, got %+v", rep)
	}
	if len(rep.Skipped) != len(protectedNames) {
		t.Fatalf("expected %d skipped protected globals, got %d: %+v", len(protectedNames), len(rep.Skipped), rep.Skipped)
	}
}
