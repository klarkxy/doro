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
	cliScope, resolvedArchDir, protectedCommon := showApp.resolveMCPArchiveScope(common, pool)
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
		"fs:read":      sRO,
		"confine":      sConfine,
		"workdir A,B":  sAB,
		"mcp added":    s3,
		"explicit ns":  sNS,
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
