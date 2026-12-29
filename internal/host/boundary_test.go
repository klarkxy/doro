package host_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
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
		"setTimeout", "setImmediate", "clearImmediate", "__doro_internal",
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

func TestModeVM_RestoreSlotsProtectsSetImmediateAndClearImmediate(t *testing.T) {
	for _, name := range []string{"setImmediate", "clearImmediate"} {
		if !host.IsReservedRuntimeBinding(name) {
			t.Fatalf("IsReservedRuntimeBinding(%q) = false, want true", name)
		}
	}
	ctx := context.Background()
	vm, err := host.ModeVMFactory(mode.Options{})(ctx, host.VMSpec{SessionID: "s-imm", VMGeneration: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	mvm := vm.(*host.ModeVM)

	rep, err := mvm.RestoreSlots(ctx, map[string]json.RawMessage{
		"setImmediate":   json.RawMessage(`42`),
		"clearImmediate": json.RawMessage(`43`),
		"safe":           json.RawMessage(`99`),
	})
	if err != nil {
		t.Fatalf("RestoreSlots: %v", err)
	}
	if len(rep.Restored) != 1 || rep.Restored[0] != "safe" {
		t.Fatalf("expected only safe restored, got %+v", rep)
	}
	if len(rep.Skipped) != 2 {
		t.Fatalf("expected 2 skipped bindings, got %+v", rep.Skipped)
	}
	res, err := mvm.Submit(ctx, mode.Request{Code: `[typeof setImmediate, typeof clearImmediate, safe].join("|")`})
	if err != nil || res.Status != mode.StatusCompleted || res.Value != "function|function|99" {
		t.Fatalf("setImmediate/clearImmediate overwritten: res=%+v err=%v", res, err)
	}
}

func createDirAliasForTest(t *testing.T, target, alias string) {
	t.Helper()
	if err := os.Symlink(target, alias); err == nil {
		return
	} else if runtime.GOOS == "windows" {
		if out, jErr := exec.Command("cmd", "/C", "mklink", "/J", alias, target).CombinedOutput(); jErr == nil {
			return
		} else {
			t.Skipf("cannot create directory symlink or junction: symlink=%v junction=%v (%s)", err, jErr, string(out))
		}
	} else {
		t.Fatalf("os.Symlink(%q, %q): %v", target, alias, err)
	}
}

func TestArchiveBoundary_SymlinkedModulesDirAliasIsolated(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	realMods := filepath.Join(root, "real-mods")
	alias1 := filepath.Join(root, "mount-a")
	alias2 := filepath.Join(root, "mount-b")
	for _, d := range []string{ws, realMods} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	createDirAliasForTest(t, realMods, alias1)
	createDirAliasForTest(t, realMods, alias2)

	guardrails := host.GuardrailBoundary{
		ProtectedPaths: []string{filepath.Join(alias1, "private.js")},
	}
	bAlias1 := host.ArchiveBoundary{WorkDirs: []string{ws}, ModulesDir: alias1, Guardrails: guardrails}
	bAlias1Dot := host.ArchiveBoundary{WorkDirs: []string{ws}, ModulesDir: alias1 + string(filepath.Separator) + ".", Guardrails: guardrails}
	bAlias2 := host.ArchiveBoundary{WorkDirs: []string{ws}, ModulesDir: alias2, Guardrails: guardrails}
	bReal := host.ArchiveBoundary{WorkDirs: []string{ws}, ModulesDir: realMods, Guardrails: guardrails}

	sAlias1 := host.DeriveArchiveScope("", bAlias1)
	sAlias1Dot := host.DeriveArchiveScope("", bAlias1Dot)
	sAlias2 := host.DeriveArchiveScope("", bAlias2)
	sReal := host.DeriveArchiveScope("", bReal)

	if sAlias1.PhysicalNamespace == sReal.PhysicalNamespace || sAlias1.BoundaryID == sReal.BoundaryID {
		t.Fatalf("symlinked modules-dir alias collided with real path: alias=%+v real=%+v", sAlias1, sReal)
	}
	if sAlias1.PhysicalNamespace == sAlias2.PhysicalNamespace || sAlias2.PhysicalNamespace == sReal.PhysicalNamespace {
		t.Fatalf("distinct symlinked modules-dir aliases collided: a1=%+v a2=%+v real=%+v", sAlias1, sAlias2, sReal)
	}
	if sAlias1.PhysicalNamespace != sAlias1Dot.PhysicalNamespace {
		t.Fatalf("lexically equivalent alias spelling changed scope: %+v vs %+v", sAlias1, sAlias1Dot)
	}
	norm1 := bAlias1.Normalize()
	if evalAlias, err := filepath.EvalSymlinks(alias1); err == nil && filepath.Clean(evalAlias) != filepath.Clean(alias1) {
		if norm1.ModulesDir == norm1.ModulesDirConfigured {
			t.Fatalf("expected distinct real (%q) and configured (%q) modules_dir", norm1.ModulesDir, norm1.ModulesDirConfigured)
		}
	}
	if norm2 := norm1.Normalize(); !reflect.DeepEqual(norm1, norm2) {
		t.Fatalf("ArchiveBoundary.Normalize() is not idempotent for symlinked modules-dir:\npass1=%+v\npass2=%+v", norm1, norm2)
	}

	// Also verify directly (including on Windows without SeCreateSymbolicLinkPrivilege)
	// that distinct ModulesDirConfigured with identical resolved ModulesDir isolates scopes.
	bExplicitAlias := host.ArchiveBoundary{
		WorkDirs:             []string{ws},
		ModulesDir:           realMods,
		ModulesDirConfigured: alias1,
		Guardrails:           guardrails,
	}
	sExplicitAlias := host.DeriveArchiveScope("", bExplicitAlias)
	if sExplicitAlias.PhysicalNamespace == sReal.PhysicalNamespace || sExplicitAlias.BoundaryID == sReal.BoundaryID {
		t.Fatalf("configured modules-dir alias with identical real target collided: alias=%+v real=%+v", sExplicitAlias, sReal)
	}
	normExplicit := bExplicitAlias.Normalize()
	if normExplicit.ModulesDir == normExplicit.ModulesDirConfigured {
		t.Fatalf("expected distinct real (%q) and configured (%q) modules_dir", normExplicit.ModulesDir, normExplicit.ModulesDirConfigured)
	}
	if !reflect.DeepEqual(normExplicit, normExplicit.Normalize()) {
		t.Fatalf("Normalize() not idempotent for explicit configured alias: %+v vs %+v", normExplicit, normExplicit.Normalize())
	}
}

func TestHTTPMCPServerIdentity_PreservesIPv6ZoneIDCase(t *testing.T) {
	upperZone := host.NewHTTPMCPServerIdentity("s", "http://[fe80::1%25LanA]:8000/mcp")
	lowerZone := host.NewHTTPMCPServerIdentity("s", "http://[fe80::1%25lana]:8000/mcp")
	if upperZone.TargetDigest == lowerZone.TargetDigest {
		t.Fatalf("case-sensitive IPv6 zone IDs collapsed to identical TargetDigest: %+v vs %+v", upperZone, lowerZone)
	}

	upperNoPort := host.NewHTTPMCPServerIdentity("s", "http://[fe80::1%25LanA]/mcp")
	lowerNoPort := host.NewHTTPMCPServerIdentity("s", "http://[fe80::1%25lana]/mcp")
	if upperNoPort.TargetDigest == lowerNoPort.TargetDigest {
		t.Fatalf("case-sensitive IPv6 zone IDs (no port) collapsed: %+v vs %+v", upperNoPort, lowerNoPort)
	}

	upperHex := host.NewHTTPMCPServerIdentity("s", "HTTP://[FE80::1%25LanA]:8000/mcp")
	if upperHex.TargetDigest != upperZone.TargetDigest {
		t.Fatalf("equivalent scheme/IPv6 hex casing with identical zone ID diverged: %+v vs %+v", upperHex, upperZone)
	}
}

func TestStdioMCPServerIdentity_DistinguishesMultiCallSymlinks(t *testing.T) {
	// 1. Directory alias / junction (runs without elevated symlink privileges on Windows too).
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	aliasA := filepath.Join(root, "admin-bin")
	aliasB := filepath.Join(root, "review-bin")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binInReal := filepath.Join(realDir, "multicall")
	if err := os.WriteFile(binInReal, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	createDirAliasForTest(t, realDir, aliasA)
	createDirAliasForTest(t, realDir, aliasB)

	cmdA := filepath.Join(aliasA, "multicall")
	cmdAClean := filepath.Join(aliasA, ".", "multicall")
	cmdB := filepath.Join(aliasB, "multicall")

	idA := host.NewStdioMCPServerIdentity("svc", cmdA, []string{"--serve"})
	idAClean := host.NewStdioMCPServerIdentity("svc", cmdAClean, []string{"--serve"})
	idB := host.NewStdioMCPServerIdentity("svc", cmdB, []string{"--serve"})
	idReal := host.NewStdioMCPServerIdentity("svc", binInReal, []string{"--serve"})

	if idA.TargetDigest == idB.TargetDigest {
		t.Fatalf("aliased stdio binaries A vs B collapsed to identical TargetDigest: %+v vs %+v", idA, idB)
	}
	if idA.TargetDigest == idReal.TargetDigest {
		t.Fatalf("aliased stdio binary A collapsed with direct target: %+v vs %+v", idA, idReal)
	}
	if idA.TargetDigest != idAClean.TargetDigest {
		t.Fatalf("lexically equivalent aliased stdio path diverged: %+v vs %+v", idA, idAClean)
	}

	// 2. Direct file symlinks (multi-call argv[0] dispatch on Unix / symlink-capable Windows).
	adminLink := filepath.Join(root, "admin")
	reviewLink := filepath.Join(root, "review")
	if err := os.Symlink(binInReal, adminLink); err == nil {
		if err := os.Symlink(binInReal, reviewLink); err != nil {
			t.Fatalf("os.Symlink review: %v", err)
		}
		idAdmin := host.NewStdioMCPServerIdentity("svc", adminLink, []string{"--serve"})
		idAdminClean := host.NewStdioMCPServerIdentity("svc", filepath.Join(root, ".", "admin"), []string{"--serve"})
		idReview := host.NewStdioMCPServerIdentity("svc", reviewLink, []string{"--serve"})

		if idAdmin.TargetDigest == idReview.TargetDigest {
			t.Fatalf("multi-call symlinks admin vs review collapsed to identical TargetDigest: %+v vs %+v", idAdmin, idReview)
		}
		if idAdmin.TargetDigest == idReal.TargetDigest {
			t.Fatalf("multi-call symlink admin collapsed with direct binary target: %+v vs %+v", idAdmin, idReal)
		}
		if idAdmin.TargetDigest != idAdminClean.TargetDigest {
			t.Fatalf("lexically equivalent symlink path diverged: %+v vs %+v", idAdmin, idAdminClean)
		}
	}
}

func TestArchiveBoundary_IdempotentNormalizeAndTrailingSpaces(t *testing.T) {
	b1 := host.ArchiveBoundary{
		WorkDirs: []string{filepath.Join(t.TempDir(), "data")},
	}
	b2 := host.ArchiveBoundary{
		WorkDirs: []string{b1.WorkDirs[0] + " "},
	}
	n1 := b1.Normalize()
	n2 := b2.Normalize()
	if !reflect.DeepEqual(n1, n1.Normalize()) {
		t.Fatalf("Normalize not idempotent for b1: %+v vs %+v", n1, n1.Normalize())
	}
	if !reflect.DeepEqual(n2, n2.Normalize()) {
		t.Fatalf("Normalize not idempotent for b2: %+v vs %+v", n2, n2.Normalize())
	}
	// On POSIX, trailing spaces are legal filename bytes and must never be stripped.
	// (On Windows, Win32 GetFullPathName strips trailing spaces in filepath.Abs by OS design.)
	if runtime.GOOS != "windows" {
		s1 := host.DeriveArchiveScope("", b1)
		s2 := host.DeriveArchiveScope("", b2)
		if s1.PhysicalNamespace == s2.PhysicalNamespace || s1.BoundaryID == s2.BoundaryID || s1.LogicalNamespace == s2.LogicalNamespace {
			t.Fatalf("trailing-space path collided with trimmed path: s1=%+v s2=%+v", s1, s2)
		}
	}
}

func TestGuardrailBoundary_NormalizesBackslashesOnAllPlatforms(t *testing.T) {
	ws := t.TempDir()
	gSlash := host.GuardrailBoundary{
		ProtectedPaths:      []string{"secrets/**"},
		ProtectedWritePaths: []string{"deploy/prod/**"},
		AllowedPaths:        []string{"public/.env.example"},
	}.Normalize()
	gBackslash := host.GuardrailBoundary{
		ProtectedPaths:      []string{`secrets\**`},
		ProtectedWritePaths: []string{`deploy\prod\**`},
		AllowedPaths:        []string{`public\.env.example`},
	}.Normalize()
	if !reflect.DeepEqual(gSlash, gBackslash) {
		t.Fatalf("backslash guardrail normalization mismatch:\nslash=%+v\nbackslash=%+v", gSlash, gBackslash)
	}
	s1 := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{ws}, Guardrails: gSlash})
	s2 := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{ws}, Guardrails: gBackslash})
	if s1.PhysicalNamespace != s2.PhysicalNamespace {
		t.Fatalf("backslash guardrail produced different scope: %+v vs %+v", s1, s2)
	}
}

func TestRestorePolicy_InvalidFallbackCWDReturnsErrorAndKeepsArchivedRetryable(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	ws = host.ResolveWorkspaceDir(ws)
	sub = host.ResolveWorkspaceDir(sub)

	pg, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	scope := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{ws}, HostCaps: hostcap.ReadOnly(), ConfineWorkDir: true})
	key := host.SessionKey{Namespace: scope.PhysicalNamespace, Name: "fallback-gone"}

	var vmCalls int
	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		DefaultCWD:    ws,
		ArchiveStore: &crossScopeStore{returned: &host.PersistedSession{
			SessionID:    "sess_fallback_gone",
			Key:          key,
			VMGeneration: 1,
			InitialCWD:   sub,
			CWD:          sub,
			Archive:      host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
		}},
		VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
			vmCalls++
			return host.ModeVMFactory(mode.Options{})(ctx, spec)
		},
		RestorePolicy: &host.RestorePolicy{
			ExpectedNamespace: scope.PhysicalNamespace,
			PathGuard:         pg,
			FallbackCWD:       ws,
			DiscardEnv:        true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Delete BOTH sub and primary fallback workspace ws at runtime.
	if err := os.RemoveAll(ws); err != nil {
		t.Fatal(err)
	}

	if _, err := mgr.Submit(ctx, key, mode.Request{Code: "1"}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat}); err == nil {
		t.Fatalf("expected error waking archived session when FallbackCWD was deleted")
	}
	if vmCalls != 0 {
		t.Fatalf("VMFactory was called %d times despite invalid FallbackCWD", vmCalls)
	}
	snap, ok := mgr.Get(key)
	if !ok || snap.State != host.StateArchived {
		t.Fatalf("archived session should remain StateArchived and retryable, got ok=%t snap=%+v", ok, snap)
	}

	// Restore primary workspace ws and retry wake -> must succeed cleanly!
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := mgr.Submit(ctx, key, mode.Request{Code: "1"}, host.SubmitOptions{WakePolicy: host.WakeTwoBeat})
	if err != nil {
		t.Fatalf("retry wake after recreating ws failed: %v", err)
	}
	if !res.WokeFromArchive || res.Result.Status != host.StatusSessionArchived || vmCalls != 1 {
		t.Fatalf("unexpected retry wake result: res=%+v vmCalls=%d", res, vmCalls)
	}
	snapAfter, ok := mgr.Get(key)
	if !ok || snapAfter.State != host.StateHot || snapAfter.CWD != ws {
		t.Fatalf("unexpected session after retry wake: %+v", snapAfter)
	}
}

type trackingArchiveStore struct {
	persisted *host.PersistedSession
	deletes   []host.SessionKey
}

func (s *trackingArchiveStore) Save(_ context.Context, snap host.PersistedSession, _ host.VM) (*host.ArchiveRecord, error) {
	cp := snap
	s.persisted = &cp
	rec := snap.Archive
	return &rec, nil
}
func (s *trackingArchiveStore) Load(_ context.Context, key host.SessionKey) (*host.PersistedSession, error) {
	if s.persisted != nil && s.persisted.Key.Normalize() == key.Normalize() {
		return s.persisted, nil
	}
	return nil, nil
}
func (s *trackingArchiveStore) Delete(_ context.Context, key host.SessionKey) error {
	s.deletes = append(s.deletes, key.Normalize())
	return nil
}

func TestManagerReset_FromArchivedSanitizesCWDAndDiscardsEnv(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	ws = host.ResolveWorkspaceDir(ws)
	sub = host.ResolveWorkspaceDir(sub)

	pg, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatal(err)
	}
	scope := host.DeriveArchiveScope("", host.ArchiveBoundary{WorkDirs: []string{ws}, HostCaps: hostcap.ReadOnly(), ConfineWorkDir: true})
	key := host.SessionKey{Namespace: scope.PhysicalNamespace, Name: "reset-archived"}
	busyKey := host.SessionKey{Namespace: scope.PhysicalNamespace, Name: "busy-holder"}

	store := &trackingArchiveStore{
		persisted: &host.PersistedSession{
			SessionID:    "sess_reset_archived",
			Key:          key,
			VMGeneration: 1,
			InitialCWD:   sub,
			CWD:          sub,
			Env:          map[string]string{"STALE_KEY": "must-discard"},
			UnsetEnv:     []string{"BASE_KEY"},
			Archive:      host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
		},
	}

	var specs []host.VMSpec
	blockCh := make(chan struct{})
	startedCh := make(chan struct{})
	mgr, err := host.NewManager(host.Config{
		MaxHotVMs:     1,
		DisableReaper: true,
		DefaultCWD:    ws,
		ArchiveStore:  store,
		VMFactory: func(ctx context.Context, spec host.VMSpec) (host.VM, error) {
			specs = append(specs, spec)
			reg := mode.NewStaticRegistry(nil)
			_ = reg.RegisterNative("gate", map[string]any{
				"wait": mode.NewFunc("gate.wait", func(ctx context.Context, _ []any) (any, error) {
					close(startedCh)
					select {
					case <-blockCh:
						return "done", nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}),
			})
			return host.ModeVMFactory(mode.Options{Modules: reg})(ctx, spec)
		},
		RestorePolicy: &host.RestorePolicy{
			ExpectedNamespace: scope.PhysicalNamespace,
			PathGuard:         pg,
			FallbackCWD:       ws,
			DiscardEnv:        true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Occupy the single hot VM slot with busyKey so loading key hits ErrPoolBusy,
	// leaving key hydrated in memory as StateArchived.
	doneBusy := make(chan error, 1)
	go func() {
		_, err := mgr.Submit(ctx, busyKey, mode.Request{Code: `await require("gate").wait()`}, host.SubmitOptions{})
		doneBusy <- err
	}()
	<-startedCh

	if _, err := mgr.Acquire(ctx, key, host.AcquireOptions{}); !errors.Is(err, host.ErrPoolBusy) {
		close(blockCh)
		<-doneBusy
		t.Fatalf("expected ErrPoolBusy while hot slot occupied, got %v", err)
	}
	close(blockCh)
	if err := <-doneBusy; err != nil {
		t.Fatalf("busyKey failed: %v", err)
	}

	// Verify key is now StateArchived in memory with the deleted CWD.
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	preSnap, ok := mgr.Get(key)
	if !ok || preSnap.State != host.StateArchived {
		t.Fatalf("expected StateArchived before Reset, got ok=%t snap=%+v", ok, preSnap)
	}

	// Subcase A: Invalid FallbackCWD during Reset from StateArchived returns error without deleting archive.
	if err := os.RemoveAll(ws); err != nil {
		t.Fatal(err)
	}
	specsBeforeBadReset := len(specs)
	if _, err := mgr.Reset(ctx, key); err == nil {
		t.Fatalf("expected Reset from StateArchived to fail when FallbackCWD is deleted")
	}
	if len(specs) != specsBeforeBadReset {
		t.Fatalf("VMFactory was called despite invalid FallbackCWD on Reset")
	}
	if len(store.deletes) != 0 {
		t.Fatalf("stale archive was deleted despite failed Reset sanitization: %+v", store.deletes)
	}
	if snap, ok := mgr.Get(key); !ok || snap.State != host.StateArchived {
		t.Fatalf("session did not remain StateArchived after failed Reset: ok=%t snap=%+v", ok, snap)
	}

	// Subcase B: Recreate ws (sub remains deleted) -> Reset from StateArchived sanitizes CWD & discards Env.
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	resetSnap, err := mgr.Reset(ctx, key)
	if err != nil {
		t.Fatalf("Reset from StateArchived failed: %v", err)
	}
	lastSpec := specs[len(specs)-1]
	if lastSpec.Key != key {
		t.Fatalf("last VMFactory spec key = %v, want %v", lastSpec.Key, key)
	}
	if lastSpec.CWD != ws || lastSpec.InitialCWD != ws {
		t.Fatalf("Reset VMFactory received unsanitized CWD=%q InitialCWD=%q, want %q", lastSpec.CWD, lastSpec.InitialCWD, ws)
	}
	if len(lastSpec.Env) != 0 || len(lastSpec.UnsetEnv) != 0 {
		t.Fatalf("Reset VMFactory leaked archived env=%v unset=%v", lastSpec.Env, lastSpec.UnsetEnv)
	}
	if resetSnap.CWD != ws || len(resetSnap.Env) != 0 || len(resetSnap.UnsetEnv) != 0 {
		t.Fatalf("Reset snapshot did not commit sanitized CWD/Env: %+v", resetSnap)
	}
	gotSnap, ok := mgr.Get(key)
	if !ok || gotSnap.CWD != ws || len(gotSnap.Env) != 0 || len(gotSnap.UnsetEnv) != 0 {
		t.Fatalf("mgr.Get after Reset did not commit sanitized CWD/Env: %+v", gotSnap)
	}
}
