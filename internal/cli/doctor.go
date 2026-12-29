package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/mcpbridge"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/mode"
)

// Only fixed diagnostics, build metadata and counts belong in a report.
// Parser errors, flag values and subprocess output may all contain credentials.
type doctorReport struct {
	out      io.Writer
	exit     int
	writeErr error
}

// Write keeps the first failure, including a short write without an error.
// Never print the underlying error, which can contain the destination path.
func (r *doctorReport) Write(p []byte) (int, error) {
	if r.writeErr != nil {
		return 0, r.writeErr
	}
	n, err := r.out.Write(p)
	if n != len(p) && err == nil {
		err = io.ErrShortWrite
	}
	r.writeErr = err
	return n, err
}

func (r *doctorReport) finish(stderr io.Writer) int {
	if r.writeErr != nil {
		fmt.Fprintln(stderr, "doctor: cannot write report. Check output permissions and free space.")
		return 1
	}
	return r.exit
}

func (r *doctorReport) pass(check, message string) {
	fmt.Fprintf(r, "PASS  %s  %s\n", check, message)
}

func (r *doctorReport) fail(check, remedy string) {
	r.exit = 1
	fmt.Fprintf(r, "FAIL  %s  %s\n", check, remedy)
}

func (r *doctorReport) skip(check, reason string) {
	fmt.Fprintf(r, "SKIP  %s  %s\n", check, reason)
}

func (a *App) runDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // flag errors echo the offending argument
	common := DefaultCommonFlagsForMode(ModeMCP)
	pool := DefaultMCPPoolFlags()
	var capsFlag capListFlag
	fs.Var(&capsFlag, "cap", "check MCP built-in host capabilities: fs:read, fs, exec, env, or none (repeatable)")
	fs.Func("cli", "inspect command metadata: name=purpose (repeatable, replaces file list; PATH lookup only with exec.run)", common.declareCLI)
	fs.StringVar(&common.ModulesDir, "modules-dir", "", "inspect local module names without loading code")
	fs.Var((*mcpServerListFlag)(&common.MCPServers), "mcp-server", "validate a downstream name=URL or name=stdio:command without connecting (repeatable)")
	fs.StringVar(&common.ConfigPath, "config", "", "user/model JSON file (default: DORO_CONFIG or normal discovery)")
	fs.StringVar(&pool.ConfigPath, "mcp-config", "", "inspect a doro mcp --config file offline (the stdio probe uses isolated defaults, see DOCTOR.md)")
	fs.Var(&workdirListFlag{dst: &common}, "workdir", "workspace to check (repeatable)")
	fs.BoolVar(&common.ConfineWorkDir, "confine-workdir", false, "check confined workspace boundary as for doro mcp --confine-workdir")
	fs.BoolVar(&common.TrustMode, "trust-mode", true, "inspect MCP trust policy")
	fs.Func("approval", "inspect dispatch-time approval mode: yolo | mutating | all | readonly", func(raw string) error {
		parsed, err := approval.ParseMode(raw)
		if err != nil {
			return approval.ErrInvalidMode
		}
		common.ApprovalMode = parsed
		common.ApprovalModeSet = true
		return nil
	})
	fs.Func("secret-env", "validate additional secret env var name without echoing it (repeatable)", func(raw string) error {
		name := strings.TrimSpace(raw)
		if name == "" || strings.ContainsRune(name, '=') || strings.ContainsRune(name, '\x00') {
			return errors.New("invalid secret env var name")
		}
		common.ExtraSecretEnvVars = appendUniqueStrings(common.ExtraSecretEnvVars, name)
		return nil
	})
	fs.IntVar(&common.MaxSummaryBytes, "max-summary-bytes", common.MaxSummaryBytes,
		fmt.Sprintf("offline task index size in UTF-8 bytes (%d-%d)", catalog.MinSummaryBytes, catalog.MaxSummaryBytes))
	fs.StringVar(&pool.ArchiveDir, "archive-dir", "", "check session directory permissions without writing")
	fs.BoolVar(&pool.NoArchive, "no-archive", false, "skip session storage as for doro mcp --no-archive")
	fs.DurationVar(&pool.ArchiveRetention, "archive-retention", mcpserver.DefaultArchiveRetention, "retention window for counting active cold archives (0 = keep indefinitely)")
	fs.StringVar(&pool.Namespace, "namespace", "", "inspect an explicit logical session namespace scope without echoing its name")
	r := &doctorReport{out: a.stdout()}
	err := parseFlagsWithLegacyPresetCheck(fs, args, nil, "doctor", true)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(r, "Usage: doro doctor [flags]\nOffline checks only. No model requests, user scripts or downstream services.")
		fmt.Fprintln(r, "Exit 0 for no failures, 1 for a failed check, 2 for invalid arguments.")
		fs.SetOutput(r)
		fs.PrintDefaults()
		return r.finish(a.stderr())
	}
	var legacyErr errLegacyPresetFlag
	if errors.As(err, &legacyErr) {
		fmt.Fprintf(a.stderr(), "doctor: %s. See doro doctor --help.\n", legacyErr.msg)
		return 2
	}
	if err != nil || fs.NArg() != 0 || catalog.ValidateSummaryBytes(common.MaxSummaryBytes) != nil ||
		pool.ArchiveRetention < 0 ||
		(pool.NoArchive && strings.TrimSpace(pool.ArchiveDir) != "") {
		fmt.Fprintln(a.stderr(), "doctor: invalid arguments. See doro doctor --help.")
		return 2
	}

	r.pass("version", a.versionString())
	a.doctorModel(r, common)
	capsFlag.ApplyTo(&common)
	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	common.ConfineWorkDirSet = visited["confine-workdir"]
	pool.ArchiveDirSet = visited["archive-dir"]
	pool.NoArchiveSet = visited["no-archive"]
	pool.ArchiveRetentionSet = visited["archive-retention"]
	pool.NamespaceSet = visited["namespace"]
	a.doctorMCPConfig(r, common, pool, visited)
	r.runtime()
	r.stdio()
	r.skip("external host", "Check in your client whether it loaded doro and selected run_code.")
	return r.finish(a.stderr())
}

func (a *App) doctorModel(r *doctorReport, common CommonFlags) {
	explicitWD := common.PrimaryWorkDir("")
	var model ModelConfig
	err := a.applyWorkspaceConfig(ModeAgent, &common)
	if err == nil {
		model, err = ResolveModelConfigWithOptions(ModelConfigOptions{
			ConfigPath: common.ConfigPath, Getenv: a.getenv, WorkDir: explicitWD,
			WorkDirs: common.EffectiveWorkDirs(""), FallbackWorkDir: common.PrimaryWorkDir(a.workDir()),
		})
	}
	if err != nil && !errors.Is(err, ErrModelConfigMissing) {
		switch {
		case errors.Is(err, ErrWorkspaceAPIKeyNotAllowed), errors.Is(err, ErrWorkspaceBaseURLNotAllowed):
			r.fail("config", "Move credentials and gateway settings out of workspace .doro.json into user config.")
		case errors.Is(err, ErrWorkspaceConfinementNotAllowed), errors.Is(err, ErrWorkspaceAllowlistNotAllowed):
			r.fail("config", "Remove workspace overrides of workdirs, confinement and allowed paths.")
		case errors.Is(err, ErrWorkspaceHostCapsNotAllowed), errors.Is(err, ErrWorkspaceTrustEscalationNotAllowed), errors.Is(err, ErrWorkspaceExternalServiceNotAllowed):
			r.fail("config", "Remove workspace overrides of host_caps, trust_mode, external services, or local modules.")
		case errors.Is(err, ErrLegacyPresetsConfig):
			r.fail("config", `Field "presets" was removed. Migrate user config to per-entry "host_caps" (e.g. "host_caps": {"interactive": ["fs", "exec"], "prompt": ["fs:read"]}).`)
		default:
			r.fail("config", "Check user and workspace JSON, --config, DORO_CONFIG and model environment settings.")
		}
		r.skip("workdir", "Fix configuration to resolve workspace settings.")
		r.skip("model", "Fix configuration first.")
		return
	}
	r.pass("config", "User and workspace configuration parsed.")
	r.workdirs("workdir", common.EffectiveWorkDirs(a.workDir()))
	switch {
	case errors.Is(err, ErrModelConfigMissing) && (strings.TrimSpace(common.ConfigPath) != "" || strings.TrimSpace(a.getenv(EnvConfigFile)) != ""):
		r.fail("model", "Explicit model configuration requires an API key. Check user configuration or provider environment settings.")
	case errors.Is(err, ErrModelConfigMissing):
		r.skip("model", "No model configured. A pure JS window is supported.")
	case model.ToLLMConfig().Validate() != nil:
		r.fail("model", "Check the model name, protocol and gateway URL in user config or environment.")
	default:
		r.pass("model", "Configured locally. Credentials and connectivity untested.")
	}
}

func (a *App) doctorMCPConfig(r *doctorReport, common CommonFlags, pool MCPPoolFlags, visited map[string]bool) {
	if strings.TrimSpace(pool.ConfigPath) != "" {
		cfg, err := LoadMCPConfigFileForWorkDirs(pool.ConfigPath, common.EffectiveWorkDirs(a.workDir()))
		if err != nil {
			switch {
			case errors.Is(err, ErrWorkspaceHostCapsNotAllowed), errors.Is(err, ErrWorkspaceTrustEscalationNotAllowed), errors.Is(err, ErrWorkspaceApprovalNotAllowed), errors.Is(err, ErrWorkspaceSecretEnvNotAllowed), errors.Is(err, ErrWorkspaceExternalServiceNotAllowed), errors.Is(err, ErrWorkspaceConfinementNotAllowed), errors.Is(err, ErrWorkspaceAllowlistNotAllowed):
				r.fail("mcp config", "Do not pass workspace .doro.json with host_caps, trust_mode, approval, extra_secret_env_vars, external services, workdir confinement, or local modules to --mcp-config.")
			case errors.Is(err, ErrLegacyPresetsConfig):
				r.fail("mcp config", `Field "presets" was removed. Replace "presets" with "host_caps" in the MCP config file (e.g. "host_caps": ["fs", "exec"] or ["fs:read"]).`)
			default:
				r.fail("mcp config", "Check --mcp-config readability, JSON fields, budget limits, CLI names and aliases, and conflicting settings.")
			}
			r.skip("mcp workdir / storage / trust / capabilities", "Fix MCP configuration first.")
			r.skip("summary", "Fix MCP configuration first.")
			return
		}
		applyMCPConfigFile(cfg, &common, &pool, visited)
	}
	mcpConfigOK := true
	if problem := a.doctorMCPSettings(common, pool); problem != "" {
		mcpConfigOK = false
		r.fail("mcp config", problem)
	} else {
		r.pass("mcp config", "Local settings parsed.")
	}
	if err := a.applyWorkspaceConfig(ModeMCP, &common); err != nil {
		r.fail("mcp workdir", "Check workspace JSON and user-level workdir settings.")
		r.skip("storage", "Resolve workspace settings to select the session namespace.")
		r.skip("capabilities", "Resolve workspace settings before inspecting module visibility.")
		r.skip("summary", "Resolve workspace settings first.")
		r.skip("project context", "Resolve workspace settings first.")
	} else {
		common.finalizeHostCaps(ModeMCP)
		dirs := common.EffectiveWorkDirs(a.workDir())
		workdirsOK := r.workdirs("mcp workdir", dirs)
		var mount *mcpserver.ModuleMount
		if mcpConfigOK && strings.TrimSpace(common.ModulesDir) != "" {
			if m, mErr := mcpserver.NewModuleMount(common.ModulesDir); mErr == nil {
				mount = m
				defer mount.Close()
			}
		}
		scope, archiveDir, protectedCommon, scopeErr := a.resolveMCPArchiveScopeWithMount(common, pool, mount)
		if !mcpConfigOK || scopeErr != nil {
			r.skip("storage", "Fix MCP configuration to resolve the session archive scope.")
		} else if !workdirsOK {
			r.skip("storage", "Fix inaccessible workspace directories to resolve the session archive scope.")
		} else {
			r.storage(pool, archiveDir, scope)
		}
		r.capabilities(a.readDoctorCapabilities(protectedCommon))
		a.doctorProjectContext(r, protectedCommon)
	}
	if CheckTrustMode(ModeMCP, common.TrustMode, hostcap.None()) != nil {
		r.pass("trust", "Disabled. doro mcp will refuse to start. Enable only for trusted callers.")
	} else {
		r.pass("trust", "Enabled. In-process MCP execution requires a trusted caller.")
	}
	r.approvalPolicy(common.ApprovalMode)
}

// Use the same side-effect-free checks as runMCP. EffectiveConfig and
// buildModules can apply presets or connect downstream services.
func (a *App) doctorMCPSettings(common CommonFlags, pool MCPPoolFlags) string {
	common.MaxSessions = pool.MaxHotVMs
	if common.MaxSessions == 0 { // unlimited, but Validate requires a positive legacy limit
		common.MaxSessions = mcpserver.DefaultMaxHotVMs
	}
	if _, err := mcpbridge.ParseMCPServerSpecs(common.MCPServers); err != nil {
		return "Check downstream declarations and use a unique name for each MCP server."
	}
	if err := validateMCPHints(common.MCPHints, common.MCPServers); err != nil {
		return "Check mcp_hints. Use a configured MCP server, unique tool names and public keywords."
	}
	if err := common.Validate(ModeMCP); err != nil {
		return "Check limits, CLI declarations and unique downstream MCP names."
	}
	if err := common.HostCaps.Validate(); err != nil {
		return "Check host capability names in the MCP configuration."
	}
	if err := validateModulesDir(common.ModulesDir); err != nil {
		return "Check that the configured modules directory exists and is accessible."
	}
	return ""
}

type doctorAccess int

const (
	doctorListWorkspace doctorAccess = iota
	doctorCreateDirectory
	doctorCreateFile
)

func (r *doctorReport) workdirs(check string, dirs []string) bool {
	for i, dir := range dirs {
		dir = host.ResolveWorkspaceDir(dir)
		if st, err := os.Stat(dir); err != nil || !st.IsDir() || !doctorDirectoryAccess(dir, doctorListWorkspace) {
			r.fail(check, fmt.Sprintf("Check directory #%d exists and permits listing and traversal.", i+1))
			return false
		}
	}
	if len(dirs) == 0 {
		r.fail(check, "Set --workdir to an accessible directory.")
		return false
	}
	r.pass(check, fmt.Sprintf("%d accessible.", len(dirs)))
	return true
}

func (r *doctorReport) approvalPolicy(mode approval.Mode) {
	if mode == "" {
		mode = approval.ModeYOLO
	}
	switch mode {
	case approval.ModeYOLO:
		r.pass("approval", "Policy=yolo (dispatch-time confirmation disabled).")
	case approval.ModeMutating:
		r.pass("approval", "Policy=mutating (doro mcp has no interactive channel; mutating, exec, out-of-workspace, and downstream MCP actions return approval_required with 0 side effects).")
	case approval.ModeAll:
		r.pass("approval", "Policy=all (doro mcp has no interactive channel; all host actions return approval_required with 0 side effects).")
	case approval.ModeReadOnly:
		r.pass("approval", "Policy=readonly (in-workspace reads allowed; mutating, exec, and downstream MCP actions denied with 0 side effects).")
	default:
		r.fail("approval", "Check --approval or MCP config approval value (valid: yolo, mutating, all, readonly).")
	}
}

func (a *App) doctorProjectContext(r *doctorReport, common CommonFlags) {
	dirs := common.EffectiveWorkDirs(a.workDir())
	if len(dirs) == 0 {
		r.skip("project context", "No workspace directory configured.")
		return
	}
	pg, err := pathguard.NewPathGuard(dirs, common.ConfineWorkDir, common.Guardrails)
	if err != nil {
		r.skip("project context", "Fix workspace guardrails to inspect static project hints.")
		return
	}
	pc := projectctx.Resolve(projectctx.ResolveOptions{
		ActiveDir:         dirs[0],
		WorkDirs:          dirs,
		ConfineWorkDir:    common.ConfineWorkDir,
		Guard:             pg,
		DisableUserGlobal: true,
	})
	if pc == nil {
		r.skip("project context", "No project metadata discovered.")
		return
	}
	langs := "none"
	if len(pc.Tooling.Languages) > 0 {
		langs = strings.Join(pc.Tooling.Languages, ",")
	}
	r.pass("project context", fmt.Sprintf(
		"git=%t, languages=%s, instructions=%d, omitted=%d, diagnostics=%d, test_hints=%d (static discovery; no scripts executed).",
		pc.IsGitRepo,
		langs,
		len(pc.Instructions),
		len(pc.Omitted),
		len(pc.Diagnostics),
		len(pc.Tooling.TestHints),
	))
}

func formatDoctorArchiveScope(scope host.ArchiveScope) string {
	nsLabel := "default"
	if scope.ExplicitNamespace {
		nsLabel = "explicit:" + scope.LogicalNamespaceDigest()
	} else if scope.LogicalNamespace != "" {
		nsLabel = "default:" + scope.LogicalNamespace
	}
	return fmt.Sprintf(
		"namespace=%s, scope=%s, boundary=%s, host_caps=%s, workdirs=%d, confine=%t, mcp_servers=%d",
		nsLabel,
		scope.ScopeID,
		scope.BoundaryID,
		scope.Boundary.HostCaps.String(),
		len(scope.Boundary.WorkDirs),
		scope.Boundary.ConfineWorkDir,
		len(scope.Boundary.MCPServers),
	)
}

func (r *doctorReport) storage(pool MCPPoolFlags, dir string, scope host.ArchiveScope) {
	if pool.NoArchive {
		r.skip("storage", "Session archiving disabled.")
		return
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = strings.TrimSpace(pool.ArchiveDir)
	}
	if dir == "" {
		dir, _ = host.DefaultArchiveDir()
	}
	// Save writes a temporary file in the physical scope directory itself. An
	// existing parent only needs to allow directory creation if that scope is missing.
	scopeDir := host.ArchiveScopeDir(dir, scope.PhysicalNamespace)
	for path := scopeDir; dir != ""; path = filepath.Dir(path) {
		st, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) && filepath.Dir(path) != path {
			if _, linkErr := os.Lstat(path); errors.Is(linkErr, os.ErrNotExist) {
				continue
			}
		}
		access := doctorCreateDirectory
		if path == scopeDir {
			access = doctorCreateFile
		}
		if err != nil || !st.IsDir() || !doctorDirectoryAccess(path, access) {
			break
		}
		if path == scopeDir {
			archives, _, countErr := host.CountScopeArchives(dir, scope.PhysicalNamespace, pool.ArchiveRetention, time.Now())
			if countErr != nil {
				break
			}
			r.pass("storage", fmt.Sprintf("Session directory permissions allow access. No files written. (%s, archives=%d)", formatDoctorArchiveScope(scope), archives))
		} else {
			r.pass("storage", fmt.Sprintf("Not created yet. Parent permits directory creation. (%s, archives=0)", formatDoctorArchiveScope(scope)))
		}
		return
	}
	r.fail("storage", "Check session directory permissions or choose a writable --archive-dir.")
}

func (r *doctorReport) runtime() {
	reg := mode.NewStaticRegistry(nil)
	moduleErr := reg.RegisterSource("/node_modules/doctor/index.js", []byte("module.exports = n => n + 1"))
	sess, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		r.fail("javascript", "Cannot create a JS window. Check the installation and available memory.")
		r.skip("commonjs", "Requires a working JS window.")
		return
	}
	defer sess.Close()
	check := func(code string) bool {
		res, err := sess.Submit(context.Background(), mode.Request{Code: code, Timeout: 3 * time.Second})
		return err == nil && res.Status == mode.StatusCompleted && res.HasResult && res.Value == int64(42)
	}
	if !check("6 * 7") {
		r.fail("javascript", "Built-in expression failed. Check or reinstall this build.")
	} else {
		r.pass("javascript", "JS evaluation succeeded.")
	}
	if moduleErr != nil || !check(`require("doctor")(41)`) {
		r.fail("commonjs", "In-memory module load failed. Check or reinstall this build.")
	} else {
		r.pass("commonjs", "Loaded an in-memory CommonJS module.")
	}
}
