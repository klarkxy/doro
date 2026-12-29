package cli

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
	"github.com/klarkxy/doro/internal/mcpserver"
)

func TestCLI_UnifiedArchiveScope_ShowConfigDoctorAndServerMatch(t *testing.T) {
	app, _, _ := doctorFixture(t)
	ws1 := filepath.Join(app.WorkDir, "ws1")
	ws2 := filepath.Join(app.WorkDir, "ws2")
	modsDir := filepath.Join(app.WorkDir, "mods")
	archiveDir := filepath.Join(app.WorkDir, "archives")
	for _, d := range []string{ws1, ws2, modsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	const (
		secretNS    = "private-review-ns"
		secretToken = "super_secret_query_token_4242"
		secretFlag  = "super_secret_stdio_arg_7373"
	)
	confine := true
	cfgObj := MCPConfigFile{
		HostCaps:       json.RawMessage(`["fs","exec"]`),
		WorkDirs:       []string{ws1, ws2},
		ConfineWorkDir: &confine,
		Guardrails: &MCPGuardrailsJSON{
			ProtectedPaths: []string{"secrets/**"},
		},
		ModulesDir: modsDir,
		MCPServers: []string{
			"remote=https://mcp.example.com/v1?token=" + secretToken,
			"local=stdio:node server.js --token=" + secretFlag,
		},
		Namespace: secretNS,
		Archive:   &MCPArchiveJSON{Dir: archiveDir},
	}
	rawCfg, err := json.Marshal(cfgObj)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(app.WorkDir, "mcp.json")
	if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. `doro mcp --config mcp.json --show-config` computes ArchiveScope without leaking secrets.
	showOut := &strings.Builder{}
	showErr := &strings.Builder{}
	showApp := *app
	showApp.Stdout = showOut
	showApp.Stderr = showErr
	if code := showApp.Run([]string{"mcp", "--config", cfgPath, "--show-config"}); code != 0 {
		t.Fatalf("mcp --show-config failed: code=%d stderr=%q", code, showErr.String())
	}
	if strings.Contains(showOut.String(), secretToken) || strings.Contains(showOut.String(), secretFlag) {
		t.Fatalf("--show-config leaked downstream MCP secret: %s", showOut.String())
	}
	var eff EffectiveConfig
	if err := json.Unmarshal([]byte(showOut.String()), &eff); err != nil {
		t.Fatalf("unmarshal EffectiveConfig: %v", err)
	}
	if eff.ArchiveScope == nil {
		t.Fatalf("expected non-nil ArchiveScope in MCP --show-config")
	}
	if eff.ArchiveScope.LogicalNamespace != secretNS || !eff.ArchiveScope.ExplicitNamespace || eff.ArchiveScope.WorkDirsCount != 2 || !eff.ArchiveScope.ConfineWorkDir || !eff.ArchiveScope.HasModulesDir || eff.ArchiveScope.MCPServerCount != 2 {
		t.Fatalf("unexpected EffectiveConfig.ArchiveScope: %+v", eff.ArchiveScope)
	}

	// 2. Verify mcpserver.Config.ResolveArchiveScope derives the EXACT same physical scope.
	common := DefaultCommonFlagsForMode(ModeMCP)
	pool := DefaultMCPPoolFlags()
	pool.ConfigPath = cfgPath
	resolvedCfg, err := LoadMCPConfigFileForWorkDirs(cfgPath, common.EffectiveWorkDirs(app.workDir()))
	if err != nil {
		t.Fatal(err)
	}
	applyMCPConfigFile(resolvedCfg, &common, &pool, map[string]bool{})
	common.finalizeHostCaps(ModeMCP)
	cliScope, resolvedArchDir, protectedCommon, err := showApp.resolveMCPArchiveScope(common, pool)
	if err != nil {
		t.Fatalf("resolveMCPArchiveScope: %v", err)
	}
	srvCfg := mcpserver.Config{
		TrustMode:           true,
		HostCaps:            protectedCommon.HostCaps,
		WorkDirs:            protectedCommon.EffectiveWorkDirs(showApp.workDir()),
		ConfineWorkDir:      protectedCommon.ConfineWorkDir,
		Guardrails:          protectedCommon.Guardrails,
		ModulesDir:          protectedCommon.ModulesDir,
		MCPServerIdentities: cliScope.Boundary.MCPServers,
		Namespace:           pool.Namespace,
	}
	srvScope := srvCfg.ResolveArchiveScope()
	if srvScope.PhysicalNamespace != eff.ArchiveScope.PhysicalNamespace || srvScope.ScopeID != eff.ArchiveScope.ScopeID || srvScope.BoundaryID != eff.ArchiveScope.BoundaryID {
		t.Fatalf("mcpserver scope mismatch with --show-config: srv=%+v eff=%+v", srvScope, eff.ArchiveScope)
	}

	// 3. Seed 2 archives in this exact scope, 1 archive in a narrower fs:read scope,
	//    and 1 legacy unbounded archive under bare secretNS.
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: resolvedArchDir})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, name := range []string{"s1", "s2"} {
		if _, err := store.Save(ctx, host.PersistedSession{
			SessionID: "sess_" + name,
			Key:       host.SessionKey{Namespace: srvScope.PhysicalNamespace, Name: name},
			Archive:   host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
		}, nil); err != nil {
			t.Fatal(err)
		}
	}
	roScope := host.DeriveArchiveScope(secretNS, host.ArchiveBoundary{
		WorkDirs: []string{ws1, ws2},
		HostCaps: hostcap.ReadOnly(),
	})
	if _, err := store.Save(ctx, host.PersistedSession{
		SessionID: "sess_ro",
		Key:       host.SessionKey{Namespace: roScope.PhysicalNamespace, Name: "s1"},
		Archive:   host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(ctx, host.PersistedSession{
		SessionID: "sess_legacy",
		Key:       host.SessionKey{Namespace: secretNS, Name: "s1"},
		Archive:   host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// 4. `doro doctor --mcp-config mcp.json` MUST see the exact same scope_id, boundary_id,
	//    and report archives=2 (ignoring roScope and legacy), with zero secret/path leakage!
	docOut := &strings.Builder{}
	docErr := &strings.Builder{}
	docApp := *app
	docApp.Stdout = docOut
	docApp.Stderr = docErr
	if code := docApp.Run([]string{"doctor", "--mcp-config", cfgPath}); code != 0 || docErr.Len() != 0 {
		t.Fatalf("doctor failed: code=%d stdout=%s stderr=%s", code, docOut.String(), docErr.String())
	}
	report := docOut.String()
	for _, want := range []string{
		"PASS  storage  Session directory permissions allow access. No files written.",
		"namespace=explicit:" + srvScope.LogicalNamespaceDigest(),
		"scope=" + eff.ArchiveScope.ScopeID,
		"boundary=" + eff.ArchiveScope.BoundaryID,
		"host_caps=fs,exec,env",
		"workdirs=2",
		"confine=true",
		"mcp_servers=2",
		"archives=2",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("doctor report missing %q:\n%s", want, report)
		}
	}
	for _, forbidden := range []string{secretNS, secretToken, secretFlag, ws1, ws2, archiveDir, modsDir} {
		if strings.Contains(report, forbidden) {
			t.Fatalf("doctor report leaked private value %q:\n%s", forbidden, report)
		}
	}
}

func TestCLI_ShowConfig_ScopeInvariantsAndExclusions(t *testing.T) {
	wsA := t.TempDir()
	wsB := t.TempDir()
	archDir := t.TempDir()

	getScope := func(args ...string) EffectiveArchiveScope {
		t.Helper()
		app, out, stderr := newTestApp(wsA, mapEnv(map[string]string{"HOME": wsA, "USERPROFILE": wsA}))
		fullArgs := append([]string{"mcp", "--archive-dir", archDir, "--show-config"}, args...)
		if code := app.Run(fullArgs); code != 0 {
			t.Fatalf("mcp %v failed: code=%d stderr=%q", args, code, stderr.String())
		}
		var eff EffectiveConfig
		if err := json.Unmarshal(out.Bytes(), &eff); err != nil {
			t.Fatalf("decode EffectiveConfig: %v", err)
		}
		if eff.ArchiveScope == nil {
			t.Fatalf("missing archive_scope in %s", out.String())
		}
		return *eff.ArchiveScope
	}

	// Equivalent HostCaps and excluded runtime/budget/discovery flags produce IDENTICAL scopes.
	s1 := getScope("--workdir", wsA, "--cap", "fs,exec")
	s2 := getScope("--workdir", wsA, "--cap", "exec,fs", "--timeout", "5s", "--idle-ttl", "1m", "--max-hot-vms", "2", "--max-result-bytes", "4096", "--max-log-bytes", "4096", "--max-summary-bytes", "256", "--cli", "git=inspect history")
	s3 := getScope("--workdir", wsA, "--cap", "fs,exec,env", "--mcp-server", "s=https://example.com/mcp")
	s4 := getScope("--workdir", wsA, "--cap", "exec,fs", "--mcp-server", "s=https://example.com/mcp", "--mcp-hint", "s/find=locate docs")
	if s1.PhysicalNamespace != s2.PhysicalNamespace || s1.ScopeID != s2.ScopeID {
		t.Fatalf("excluded flags or equivalent HostCaps changed scope:\ns1=%+v\ns2=%+v", s1, s2)
	}
	if s3.PhysicalNamespace != s4.PhysicalNamespace {
		t.Fatalf("--mcp-hint changed scope:\ns3=%+v\ns4=%+v", s3, s4)
	}

	// Boundary changes produce DISTINCT scopes.
	sRO := getScope("--workdir", wsA, "--cap", "fs:read")
	sConfine := getScope("--workdir", wsA, "--cap", "fs,exec", "--confine-workdir")
	sAB := getScope("--workdir", wsA, "--workdir", wsB, "--cap", "fs,exec")
	sBA := getScope("--workdir", wsB, "--workdir", wsA, "--cap", "fs,exec")
	sMCPQuery := getScope("--workdir", wsA, "--cap", "fs,exec", "--mcp-server", "s=https://example.com/mcp?tenant=b")
	sNS := getScope("--workdir", wsA, "--cap", "fs,exec", "--namespace", "review")

	for name, other := range map[string]EffectiveArchiveScope{
		"fs:read":     sRO,
		"confine":     sConfine,
		"workdir A,B": sAB,
		"mcp added":   s3,
		"explicit ns": sNS,
	} {
		if other.PhysicalNamespace == s1.PhysicalNamespace {
			t.Fatalf("%s did not change scope vs base: %+v", name, other)
		}
	}
	if sAB.PhysicalNamespace == sBA.PhysicalNamespace {
		t.Fatalf("--workdir A,B vs B,A must produce distinct scopes: %+v vs %+v", sAB, sBA)
	}
	if s3.PhysicalNamespace == sMCPQuery.PhysicalNamespace {
		t.Fatalf("MCP URL query difference must produce distinct scopes: %+v vs %+v", s3, sMCPQuery)
	}
}

func TestCLI_DoctorSkipsStorageOnInvalidMCPServers(t *testing.T) {
	app, _, _ := doctorFixture(t)
	archDir := t.TempDir()

	// Seed an archive in the 0-MCP-server scope so a buggy fallback to 0 servers
	// would falsely report "PASS  storage ... archives=1".
	common0 := DefaultCommonFlagsForMode(ModeMCP)
	pool0 := DefaultMCPPoolFlags()
	pool0.ArchiveDir = archDir
	common0.finalizeHostCaps(ModeMCP)
	scope0, resolvedArchDir, _, err := app.resolveMCPArchiveScope(common0, pool0)
	if err != nil {
		t.Fatalf("resolveMCPArchiveScope(0 servers): %v", err)
	}
	store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: resolvedArchDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(context.Background(), host.PersistedSession{
		SessionID: "sess_zero_mcp",
		Key:       host.SessionKey{Namespace: scope0.PhysicalNamespace, Name: "main"},
		Archive:   host.ArchiveRecord{ArchivedAt: time.Now(), Reason: host.ArchiveReasonManual, VMGeneration: 1},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Direct check: resolveMCPArchiveScope must return ParseMCPServerSpecs error.
	badCommon := common0
	badCommon.MCPServers = []string{"a=stdio:one", "a=stdio:two"}
	if _, _, _, err := app.resolveMCPArchiveScope(badCommon, pool0); err == nil {
		t.Fatalf("resolveMCPArchiveScope silently ignored duplicate --mcp-server error")
	}

	// Doctor check: must FAIL mcp config and SKIP storage (not PASS storage archives=1).
	out := &strings.Builder{}
	stderr := &strings.Builder{}
	docApp := *app
	docApp.Stdout = out
	docApp.Stderr = stderr
	code := docApp.Run([]string{
		"doctor",
		"--archive-dir", archDir,
		"--mcp-server", "a=stdio:one",
		"--mcp-server", "a=stdio:two",
	})
	report := out.String()
	if code != 1 || stderr.Len() != 0 {
		t.Fatalf("expected exit 1 with empty stderr, got code=%d stderr=%q\n%s", code, stderr.String(), report)
	}
	if !strings.Contains(report, "FAIL  mcp config") || !strings.Contains(report, "SKIP  storage") {
		t.Fatalf("expected FAIL mcp config and SKIP storage, got:\n%s", report)
	}
	if strings.Contains(report, "PASS  storage") || strings.Contains(report, "archives=1") {
		t.Fatalf("doctor emitted bogus PASS storage on failed MCP server config:\n%s", report)
	}
}

func TestCLI_ShowConfigReusesSingleResolvedWorkspaceConfig(t *testing.T) {
	ws := t.TempDir()
	archDir := t.TempDir()
	baseEnv := mapEnv(map[string]string{"HOME": ws, "USERPROFILE": ws})

	// Capture ArchiveScope for the EXACT same workspace BEFORE adding .doro.json protected_paths
	// so the comparison proves workspace protected_paths itself alters BoundaryID.
	appBefore, outBefore, stderrBefore := newTestApp(ws, baseEnv)
	if code := appBefore.Run([]string{"mcp", "--workdir", ws, "--archive-dir", archDir, "--cap", "fs:read", "--show-config"}); code != 0 {
		t.Fatalf("mcp --show-config before .doro.json failed: code=%d stderr=%q", code, stderrBefore.String())
	}
	var effBefore EffectiveConfig
	if err := json.Unmarshal(outBefore.Bytes(), &effBefore); err != nil {
		t.Fatalf("decode effBefore: %v", err)
	}
	if effBefore.ArchiveScope == nil {
		t.Fatalf("missing archive_scope before .doro.json")
	}

	// Workspace .doro.json contributes protected_paths that must appear in both
	// EffectiveConfig and ArchiveScope from a single workspace config resolution.
	if err := os.WriteFile(filepath.Join(ws, ".doro.json"), []byte(`{"guardrails":{"protected_paths":["vault/**"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Count workspace-config lookups during a single ResolveWorkspaceConfig call
	// vs full `mcp --show-config` to prove applyWorkspaceConfig runs exactly once.
	singleCalls := 0
	if _, err := ResolveWorkspaceConfig(WorkspaceConfigOptions{
		WorkDir:         ws,
		WorkDirs:        []string{ws},
		FallbackWorkDir: ws,
		Getenv: func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				singleCalls++
			}
			return baseEnv(k)
		},
	}); err != nil {
		t.Fatalf("ResolveWorkspaceConfig: %v", err)
	}
	if singleCalls == 0 {
		t.Fatalf("expected ResolveWorkspaceConfig to probe XDG_CONFIG_HOME at least once")
	}

	showConfigCalls := 0
	app, out, stderr := newTestApp(ws, func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			showConfigCalls++
		}
		return baseEnv(k)
	})
	if code := app.Run([]string{"mcp", "--workdir", ws, "--archive-dir", archDir, "--cap", "fs:read", "--show-config"}); code != 0 {
		t.Fatalf("mcp --show-config failed: code=%d stderr=%q", code, stderr.String())
	}
	if showConfigCalls != singleCalls {
		t.Fatalf("mcp --show-config resolved workspace config %d times (XDG_CONFIG_HOME reads=%d vs single=%d)", showConfigCalls/singleCalls, showConfigCalls, singleCalls)
	}
	var eff EffectiveConfig
	if err := json.Unmarshal(out.Bytes(), &eff); err != nil {
		t.Fatalf("decode EffectiveConfig: %v", err)
	}
	if eff.ArchiveScope == nil {
		t.Fatalf("missing archive_scope")
	}

	// Compare the exact same workspace before vs after writing .doro.json protected_paths.
	if eff.ArchiveScope.BoundaryID == effBefore.ArchiveScope.BoundaryID ||
		eff.ArchiveScope.PhysicalNamespace == effBefore.ArchiveScope.PhysicalNamespace {
		t.Fatalf("workspace protected_paths did not affect --show-config archive_scope on same workspace: before=%+v after=%+v", effBefore.ArchiveScope, eff.ArchiveScope)
	}

	// Also verify effectiveConfigWithResolvedFlags resolves workspace config once and matches resolveMCPArchiveScope.
	common := DefaultCommonFlagsForMode(ModeMCP)
	common.WorkDir = ws
	common.WorkDirs = []string{ws}
	common.HostCaps = hostcap.ReadOnly()
	pool := DefaultMCPPoolFlags()
	pool.ArchiveDir = archDir
	_, resolvedCommon, err := app.effectiveConfigWithResolvedFlags(context.Background(), ModeMCP, common)
	if err != nil {
		t.Fatalf("effectiveConfigWithResolvedFlags: %v", err)
	}
	scope, _, _, err := app.resolveMCPArchiveScope(resolvedCommon, pool)
	if err != nil {
		t.Fatalf("resolveMCPArchiveScope: %v", err)
	}
	if scope.PhysicalNamespace != eff.ArchiveScope.PhysicalNamespace || scope.BoundaryID != eff.ArchiveScope.BoundaryID {
		t.Fatalf("single-pass resolved scope mismatch: %+v vs %+v", scope, eff.ArchiveScope)
	}
}

func TestCLI_DoctorInaccessibleWorkdirSkipsStorageCount(t *testing.T) {
	ws := t.TempDir()
	archDir := t.TempDir()
	badWS := filepath.Join(ws, "missing-subdir")
	app, out, stderr := doctorFixture(t)
	if code := app.Run([]string{"doctor", "--workdir", badWS, "--archive-dir", archDir, "--cap", "fs:read"}); code != 1 {
		t.Fatalf("expected exit 1 for inaccessible workdir, got %d (out=%s stderr=%s)", code, out.String(), stderr.String())
	}
	report := out.String()
	if !strings.Contains(report, "FAIL  mcp workdir") || !strings.Contains(report, "SKIP  storage") {
		t.Fatalf("expected FAIL mcp workdir and SKIP storage, got:\n%s", report)
	}
	if strings.Contains(report, "PASS  storage") {
		t.Fatalf("doctor emitted bogus PASS storage when workdir was inaccessible:\n%s", report)
	}
}

func TestCLI_ShowConfigModulesDirWhitespaceMatchesPinnedMount(t *testing.T) {
	ws := t.TempDir()
	mods := t.TempDir()
	archDir := t.TempDir()
	env := mapEnv(map[string]string{"HOME": ws, "USERPROFILE": ws})

	runShow := func(modFlag string) EffectiveConfig {
		t.Helper()
		app, out, stderr := newTestApp(ws, env)
		if code := app.Run([]string{"mcp", "--workdir", ws, "--archive-dir", archDir, "--modules-dir", modFlag, "--show-config"}); code != 0 {
			t.Fatalf("mcp --show-config --modules-dir %q failed: code=%d stderr=%q", modFlag, code, stderr.String())
		}
		var eff EffectiveConfig
		if err := json.Unmarshal(out.Bytes(), &eff); err != nil {
			t.Fatalf("decode EffectiveConfig: %v", err)
		}
		if eff.ArchiveScope == nil {
			t.Fatalf("missing archive_scope")
		}
		return eff
	}

	effClean := runShow(mods)
	effPadded := runShow("  " + mods + "  ")
	if effClean.ArchiveScope.PhysicalNamespace != effPadded.ArchiveScope.PhysicalNamespace ||
		effClean.ArchiveScope.BoundaryID != effPadded.ArchiveScope.BoundaryID {
		t.Fatalf("whitespace-padded --modules-dir diverged from trimmed mount: clean=%+v padded=%+v", effClean.ArchiveScope, effPadded.ArchiveScope)
	}
}
