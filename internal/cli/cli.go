// Package cli implements the unified doro command-line dispatcher, shared
// preset/module wiring, trust-mode enforcement, and recursion guard.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

const (
	// DefaultVersion is reported by `doro version` when App.Version is unset.
	DefaultVersion = "v0.1.0-dev"
)

// AgentInvocation carries validated context into the Agent loop handler (#50/#51).
type AgentInvocation struct {
	Mode            Mode
	Prompt          string
	JSON            bool
	ModelConfig     ModelConfig
	EffectiveConfig EffectiveConfig
	ModeOptions     mode.Options
	ChildEnv        func(base []string) []string
	Stdin           io.Reader
	Stdout          io.Writer
	Stderr          io.Writer
}

// RunInvocation carries validated context into the `doro run` handler (#48).
type RunInvocation struct {
	ScriptPath      string
	InputsRaw       string
	JSON            bool
	EffectiveConfig EffectiveConfig
	ModeOptions     mode.Options
	Stdin           io.Reader
	Stdout          io.Writer
	Stderr          io.Writer
}

// REPLInvocation carries validated context into the `doro repl` handler (#48).
type REPLInvocation struct {
	EffectiveConfig EffectiveConfig
	ModeOptions     mode.Options
	Stdin           io.Reader
	Stdout          io.Writer
	Stderr          io.Writer
}

// App is the configurable doro CLI application.
type App struct {
	Version string
	Presets *preset.Registry
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer

	// WorkDir optionally overrides os.Getwd() for preset ApplyOptions.
	WorkDir string

	// Getenv optionally overrides os.Getenv (useful in tests).
	Getenv func(string) string

	// Hooks for follow-up issues (#48 run/repl, #50/#51 interactive agent & -p).
	AgentHandler func(ctx context.Context, inv AgentInvocation) int
	RunHandler   func(ctx context.Context, inv RunInvocation) int
	REPLHandler  func(ctx context.Context, inv REPLInvocation) int
}

// NewApp creates an App wired with default IO streams and the default empty preset registry.
func NewApp(version string, stdin io.Reader, stdout, stderr io.Writer) *App {
	if strings.TrimSpace(version) == "" {
		version = DefaultVersion
	}
	if stdin == nil {
		stdin = os.Stdin
	}
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	return &App{
		Version: version,
		Presets: preset.DefaultRegistry(),
		Stdin:   stdin,
		Stdout:  stdout,
		Stderr:  stderr,
		Getenv:  os.Getenv,
	}
}

func (a *App) version() string {
	if strings.TrimSpace(a.Version) != "" {
		return a.Version
	}
	return DefaultVersion
}

func (a *App) stdin() io.Reader {
	if a.Stdin != nil {
		return a.Stdin
	}
	return os.Stdin
}

func (a *App) stdout() io.Writer {
	if a.Stdout != nil {
		return a.Stdout
	}
	return os.Stdout
}

func (a *App) stderr() io.Writer {
	if a.Stderr != nil {
		return a.Stderr
	}
	return os.Stderr
}

func (a *App) getenv(key string) string {
	if a.Getenv != nil {
		return a.Getenv(key)
	}
	return os.Getenv(key)
}

func (a *App) presetRegistry() *preset.Registry {
	if a.Presets != nil {
		return a.Presets
	}
	return preset.DefaultRegistry()
}

func (a *App) workDir() string {
	if strings.TrimSpace(a.WorkDir) != "" {
		return a.WorkDir
	}
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return wd
}

func (a *App) applyOptions(trustMode bool) preset.ApplyOptions {
	return a.applyOptionsWithWorkDir(trustMode, "")
}

func (a *App) applyOptionsWithWorkDir(trustMode bool, overrideWorkDir string) preset.ApplyOptions {
	wd := strings.TrimSpace(overrideWorkDir)
	if wd == "" {
		wd = a.workDir()
	}
	return preset.ApplyOptions{
		WorkDir:   wd,
		TrustMode: trustMode,
		ChildEnv:  ChildEnv,
	}
}

// Run dispatches CLI arguments and returns the process exit code.
func (a *App) Run(args []string) int {
	if len(args) == 0 {
		return a.runAgent(nil)
	}

	switch args[0] {
	case "version", "-v", "--version":
		fmt.Fprintf(a.stdout(), "doro %s (%s, %s/%s)\n", a.version(), runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return 0

	case "help", "-h", "--help":
		a.printUsage(a.stdout())
		return 0

	case "smoke":
		if err := runSmoke(a.stdout()); err != nil {
			fmt.Fprintf(a.stderr(), "smoke failed: %v\n", err)
			return 1
		}
		return 0

	case "mcp":
		return a.runMCP(args[1:])

	case "run":
		return a.runScript(args[1:])

	case "repl":
		return a.runREPL(args[1:])

	default:
		if strings.HasPrefix(args[0], "-") {
			return a.runAgent(args)
		}
		fmt.Fprintf(a.stderr(), "unknown command %q\n", args[0])
		a.printUsage(a.stderr())
		return 2
	}
}

func (a *App) printUsage(w io.Writer) {
	fmt.Fprintln(w, "doro - session-resident JavaScript Code Mode host and minimal Agent")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  doro --trust-mode [flags]               Start interactive Agent (line mode; requires model config)")
	fmt.Fprintln(w, "  doro -p <prompt> --trust-mode [flags]   Run one-shot Agent task (--json for event stream)")
	fmt.Fprintln(w, "  doro run [flags] <file>                 Execute a JavaScript file in an ephemeral window (no model)")
	fmt.Fprintln(w, "  doro repl [flags]                       Interactive persistent JS session (no model)")
	fmt.Fprintln(w, "  doro mcp --trust-mode [flags]           Start the MCP stdio server exposing run_code (no model)")
	fmt.Fprintln(w, "  doro smoke                              Run the offline two-turn README example")
	fmt.Fprintln(w, "  doro version                            Print version and build metadata")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Common flags:")
	fmt.Fprintln(w, "  --preset <name>         Enable a registered preset (repeatable or comma-separated; default: zero modules)")
	fmt.Fprintln(w, "  --workdir <dir>         Workspace directory for presets such as coding (default: current directory)")
	fmt.Fprintln(w, "  --modules-dir <dir>     Mount a local directory as read-only virtual CommonJS modules")
	fmt.Fprintln(w, "  --mcp-server <n>=<url>  Mount a downstream MCP server as require(\"mcp\") / require(\"mcp/<n>\") (requires --trust-mode)")
	fmt.Fprintln(w, "  --trust-mode            Explicitly acknowledge trusted in-process JS execution")
	fmt.Fprintln(w, "  --show-config           Print effective configuration as JSON and exit")
}

func (a *App) runAgent(args []string) int {
	fs := flag.NewFlagSet("doro", flag.ContinueOnError)
	fs.SetOutput(a.stderr())

	common := DefaultCommonFlags()
	var presetsFlag presetListFlag
	registerCommonFlags(fs, &common, &presetsFlag)

	var promptVal string
	fs.StringVar(&promptVal, "p", "", "run a one-shot task with the given prompt")
	fs.StringVar(&promptVal, "prompt", "", "alias for -p")
	fs.BoolVar(&common.JSONOutput, "json", false, "emit newline-delimited JSON events (with -p)")
	fs.BoolVar(&common.AllowNested, "allow-nested", false, "explicitly allow starting doro Agent when DORO_NESTED=1 is detected")
	fs.StringVar(&common.ConfigPath, "config", "", "path to JSON model configuration file")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printUsage(a.stdout())
			return 0
		}
		return 2
	}

	if fs.NArg() > 0 {
		first := fs.Arg(0)
		switch first {
		case "mcp", "run", "repl", "smoke", "version":
			fmt.Fprintf(a.stderr(), "doro: place subcommand %q before flags (e.g. doro %s [flags])\n", first, first)
		default:
			fmt.Fprintf(a.stderr(), "doro: unexpected positional arguments: %v\n", fs.Args())
		}
		return 2
	}

	promptSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "p" || f.Name == "prompt" {
			promptSet = true
		}
	})

	m := ModeAgent
	if promptSet {
		m = ModePrompt
		if strings.TrimSpace(promptVal) == "" {
			fmt.Fprintln(a.stderr(), "doro: -p/--prompt must not be empty")
			return 2
		}
	}

	common.Presets = presetsFlag.Values()
	if err := common.Validate(m); err != nil {
		fmt.Fprintf(a.stderr(), "doro: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if common.ShowConfig {
		eff, err := a.EffectiveConfig(ctx, m, common)
		if err != nil {
			fmt.Fprintf(a.stderr(), "doro: %v\n", err)
			return 2
		}
		return a.writeEffectiveConfig(eff)
	}

	if m == ModeAgent && common.JSONOutput {
		fmt.Fprintln(a.stderr(), "doro: --json requires -p <prompt>")
		return 2
	}

	// 1. Recursion guard runs first so nested Agent startups fail fast before any preset or config work.
	if _, err := CheckNesting(m, common.AllowNested, a.getenv); err != nil {
		fmt.Fprintf(a.stderr(), "doro: %v\n", err)
		return 2
	}

	// 2. Validate presets (metadata only) and enforce unified trust-mode guard.
	resolvedPresets, err := a.presetRegistry().Resolve(common.Presets)
	if err != nil {
		fmt.Fprintf(a.stderr(), "doro: %v\n", err)
		return 2
	}
	if err := CheckTrustMode(m, common.TrustMode, resolvedPresets); err != nil {
		fmt.Fprintf(a.stderr(), "doro: %v\n", err)
		return 2
	}

	// 3. Model configuration check (only Agent modes touch model config).
	modelCfg, err := ResolveModelConfig(common.ConfigPath, a.getenv)
	if err != nil {
		fmt.Fprintf(a.stderr(), "doro: %v\n", err)
		return 2
	}

	// 4. Build unified module registry ONCE from presets + optional --modules-dir.
	buildRes, err := a.buildModules(ctx, common)
	if err != nil {
		fmt.Fprintf(a.stderr(), "doro: %v\n", err)
		return 1
	}
	defer buildRes.Close()

	eff := a.assembleEffectiveConfig(m, common, resolvedPresets, buildRes.Modules)
	modeOpts := buildModeOptions(common, buildRes.Registry)

	if a.AgentHandler != nil {
		return a.AgentHandler(ctx, AgentInvocation{
			Mode:            m,
			Prompt:          promptVal,
			JSON:            common.JSONOutput,
			ModelConfig:     modelCfg,
			EffectiveConfig: eff,
			ModeOptions:     modeOpts,
			ChildEnv:        ChildEnv,
			Stdin:           a.stdin(),
			Stdout:          a.stdout(),
			Stderr:          a.stderr(),
		})
	}

	fmt.Fprintf(a.stderr(), "doro: %s mode configuration validated (source=%s), but the agent loop is not attached yet (tracked in #50/#51)\n", m, modelCfg.Source)
	return 1
}

func (a *App) runScript(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(a.stderr())

	common := DefaultCommonFlags()
	var presetsFlag presetListFlag
	registerCommonFlags(fs, &common, &presetsFlag)

	inputsRaw := fs.String("inputs", "", "optional JSON object (or @file) passed as inputs")
	fs.BoolVar(&common.JSONOutput, "json", false, "output structured JSON execution result")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	common.Presets = presetsFlag.Values()
	if err := common.Validate(ModeRun); err != nil {
		fmt.Fprintf(a.stderr(), "run: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if common.ShowConfig {
		eff, err := a.EffectiveConfig(ctx, ModeRun, common)
		if err != nil {
			fmt.Fprintf(a.stderr(), "run: %v\n", err)
			return 2
		}
		return a.writeEffectiveConfig(eff)
	}

	if fs.NArg() != 1 {
		fmt.Fprintln(a.stderr(), "run: usage: doro run [flags] <file>")
		return 2
	}
	scriptPath := fs.Arg(0)

	resolvedPresets, err := a.presetRegistry().Resolve(common.Presets)
	if err != nil {
		fmt.Fprintf(a.stderr(), "run: %v\n", err)
		return 2
	}
	if err := CheckTrustMode(ModeRun, common.TrustMode, resolvedPresets); err != nil {
		fmt.Fprintf(a.stderr(), "run: %v\n", err)
		return 2
	}

	buildRes, err := a.buildModules(ctx, common)
	if err != nil {
		fmt.Fprintf(a.stderr(), "run: %v\n", err)
		return 1
	}
	defer buildRes.Close()

	eff := a.assembleEffectiveConfig(ModeRun, common, resolvedPresets, buildRes.Modules)
	modeOpts := buildModeOptions(common, buildRes.Registry)

	if a.RunHandler != nil {
		return a.RunHandler(ctx, RunInvocation{
			ScriptPath:      scriptPath,
			InputsRaw:       *inputsRaw,
			JSON:            common.JSONOutput,
			EffectiveConfig: eff,
			ModeOptions:     modeOpts,
			Stdin:           a.stdin(),
			Stdout:          a.stdout(),
			Stderr:          a.stderr(),
		})
	}

	return a.defaultRunScript(ctx, scriptPath, *inputsRaw, common.JSONOutput, modeOpts)
}

func (a *App) defaultRunScript(ctx context.Context, scriptPath, inputsRaw string, jsonOut bool, modeOpts mode.Options) int {
	var src []byte
	var err error
	if scriptPath == "-" {
		src, err = io.ReadAll(a.stdin())
	} else {
		src, err = os.ReadFile(scriptPath)
	}
	if err != nil {
		fmt.Fprintf(a.stderr(), "run: read %q: %v\n", scriptPath, err)
		return 1
	}

	var inputs map[string]any
	if strings.TrimSpace(inputsRaw) != "" {
		raw := []byte(inputsRaw)
		if path, ok := strings.CutPrefix(strings.TrimSpace(inputsRaw), "@"); ok {
			raw, err = os.ReadFile(path)
			if err != nil {
				fmt.Fprintf(a.stderr(), "run: read inputs %q: %v\n", path, err)
				return 2
			}
		}
		if err := json.Unmarshal(raw, &inputs); err != nil {
			fmt.Fprintf(a.stderr(), "run: parse --inputs JSON: %v\n", err)
			return 2
		}
	}

	res, runErr := mode.Run(ctx, modeOpts, mode.Request{
		Code:   string(src),
		Inputs: inputs,
	})

	if jsonOut {
		enc := json.NewEncoder(a.stdout())
		if err := enc.Encode(res); err != nil {
			fmt.Fprintf(a.stderr(), "run: encode JSON result: %v\n", err)
			return 1
		}
	} else {
		for _, entry := range res.Logs {
			fmt.Fprintln(a.stdout(), entry.Message)
		}
		if res.HasResult {
			writeResultValue(a.stdout(), res)
		}
		if res.Error != nil {
			fmt.Fprintf(a.stderr(), "run: %s: %s\n", res.Status, res.Error.Message)
		} else if runErr != nil {
			fmt.Fprintf(a.stderr(), "run: %v\n", runErr)
		}
	}

	return exitCodeForResult(res, runErr)
}

func (a *App) runREPL(args []string) int {
	fs := flag.NewFlagSet("repl", flag.ContinueOnError)
	fs.SetOutput(a.stderr())

	common := DefaultCommonFlags()
	var presetsFlag presetListFlag
	registerCommonFlags(fs, &common, &presetsFlag)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(a.stderr(), "repl: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	common.Presets = presetsFlag.Values()
	if err := common.Validate(ModeREPL); err != nil {
		fmt.Fprintf(a.stderr(), "repl: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if common.ShowConfig {
		eff, err := a.EffectiveConfig(ctx, ModeREPL, common)
		if err != nil {
			fmt.Fprintf(a.stderr(), "repl: %v\n", err)
			return 2
		}
		return a.writeEffectiveConfig(eff)
	}

	resolvedPresets, err := a.presetRegistry().Resolve(common.Presets)
	if err != nil {
		fmt.Fprintf(a.stderr(), "repl: %v\n", err)
		return 2
	}
	if err := CheckTrustMode(ModeREPL, common.TrustMode, resolvedPresets); err != nil {
		fmt.Fprintf(a.stderr(), "repl: %v\n", err)
		return 2
	}

	buildRes, err := a.buildModules(ctx, common)
	if err != nil {
		fmt.Fprintf(a.stderr(), "repl: %v\n", err)
		return 1
	}
	defer buildRes.Close()

	eff := a.assembleEffectiveConfig(ModeREPL, common, resolvedPresets, buildRes.Modules)
	modeOpts := buildModeOptions(common, buildRes.Registry)

	if a.REPLHandler != nil {
		return a.REPLHandler(ctx, REPLInvocation{
			EffectiveConfig: eff,
			ModeOptions:     modeOpts,
			Stdin:           a.stdin(),
			Stdout:          a.stdout(),
			Stderr:          a.stderr(),
		})
	}

	return a.defaultRunREPL(ctx, modeOpts)
}

func (a *App) defaultRunREPL(ctx context.Context, modeOpts mode.Options) int {
	sess, err := mode.New(modeOpts)
	if err != nil {
		fmt.Fprintf(a.stderr(), "repl: create session: %v\n", err)
		return 1
	}
	defer func() {
		if sess != nil {
			_ = sess.Close()
		}
	}()

	scanner := bufio.NewScanner(a.stdin())
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return 0
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if line == ".exit" || line == ".quit" {
			return 0
		}

		res, runErr := sess.Submit(ctx, mode.Request{Code: line})
		for _, entry := range res.Logs {
			fmt.Fprintln(a.stdout(), entry.Message)
		}
		if res.HasResult {
			writeResultValue(a.stdout(), res)
		}
		if res.Error != nil {
			fmt.Fprintf(a.stderr(), "repl: %s: %s\n", res.Status, res.Error.Message)
		} else if runErr != nil {
			fmt.Fprintf(a.stderr(), "repl: %v\n", runErr)
		}
		if res.SessionClosed {
			_ = sess.Close()
			fresh, err := mode.New(modeOpts)
			if err != nil {
				fmt.Fprintf(a.stderr(), "repl: recreate session: %v\n", err)
				return 1
			}
			sess = fresh
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(a.stderr(), "repl: read stdin: %v\n", err)
		return 1
	}
	return 0
}

func (a *App) runMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(a.stderr())

	common := DefaultCommonFlags()
	common.MaxSessions = mcpserver.DefaultMaxSessions
	var presetsFlag presetListFlag
	registerCommonFlags(fs, &common, &presetsFlag)
	fs.IntVar(&common.MaxSessions, "max-sessions", mcpserver.DefaultMaxSessions, "maximum number of concurrent named sessions")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(a.stderr(), "mcp: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	common.Presets = presetsFlag.Values()
	if err := common.Validate(ModeMCP); err != nil {
		fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if common.ShowConfig {
		eff, err := a.EffectiveConfig(ctx, ModeMCP, common)
		if err != nil {
			fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
			return 2
		}
		return a.writeEffectiveConfig(eff)
	}

	// Never touch model config in MCP mode; enforce trust mode before starting.
	resolvedPresets, err := a.presetRegistry().Resolve(common.Presets)
	if err != nil {
		fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
		return 2
	}
	if err := CheckTrustMode(ModeMCP, common.TrustMode, resolvedPresets); err != nil {
		fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
		return 2
	}

	buildRes, err := a.buildModules(ctx, common)
	if err != nil {
		fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
		return 1
	}
	defer buildRes.Close()

	var modulesReg mode.ModuleRegistry
	if buildRes.Registry != nil {
		modulesReg = buildRes.Registry
	}

	srv, err := mcpserver.New(mcpserver.Config{
		Version:        a.version(),
		TrustMode:      common.TrustMode,
		ModulesDir:     common.ModulesDir,
		Modules:        modulesReg,
		MaxSessions:    common.MaxSessions,
		Timeout:        common.Timeout,
		MaxResultBytes: common.MaxResultBytes,
		MaxLogBytes:    common.MaxLogBytes,
	})
	if err != nil {
		fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
		return 1
	}

	if err := srv.Serve(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
		return 1
	}
	return 0
}

func (a *App) buildModules(ctx context.Context, common CommonFlags) (*preset.BuildResult, error) {
	mcpSpecs, err := preset.ParseMCPServerSpecs(common.MCPServers)
	if err != nil {
		return nil, err
	}
	if len(mcpSpecs) > 0 && !common.TrustMode {
		return nil, fmt.Errorf("%w: --mcp-server requires --trust-mode because downstream MCP tools run without isolation or approval (#17)", ErrTrustModeRequired)
	}

	var loader mode.SourceLoader
	if strings.TrimSpace(common.ModulesDir) != "" {
		loader, err = mcpserver.NewDirSourceLoader(common.ModulesDir)
		if err != nil {
			return nil, err
		}
	}

	res, err := a.presetRegistry().Build(ctx, common.Presets, a.applyOptionsWithWorkDir(common.TrustMode, common.WorkDir), loader)
	if err != nil {
		return nil, err
	}

	if len(mcpSpecs) > 0 {
		bridge, err := preset.ConnectMCPBridge(ctx, mcpSpecs, ChildEnv)
		if err != nil {
			_ = res.Close()
			return nil, err
		}
		reg := res.EnsureRegistry(loader)
		if err := bridge.Register(reg); err != nil {
			_ = bridge.Close()
			_ = res.Close()
			return nil, err
		}
		res.AddCleanup(bridge.Close)
		res.RefreshModules()
	}

	return res, nil
}

func buildModeOptions(common CommonFlags, reg *mode.StaticRegistry) mode.Options {
	var modReg mode.ModuleRegistry
	if reg != nil {
		modReg = reg
	}
	return mode.Options{
		DefaultTimeout:        common.Timeout,
		Modules:               modReg,
		MaxResultBytes:        common.MaxResultBytes,
		MaxLogBytes:           common.MaxLogBytes,
		MaxBackgroundLogBytes: common.MaxLogBytes,
	}
}

func (a *App) writeEffectiveConfig(eff EffectiveConfig) int {
	enc := json.NewEncoder(a.stdout())
	enc.SetIndent("", "  ")
	if err := enc.Encode(eff); err != nil {
		fmt.Fprintf(a.stderr(), "encode effective config: %v\n", err)
		return 1
	}
	return 0
}

func writeResultValue(w io.Writer, res mode.Result) {
	if res.IsUndefined {
		fmt.Fprintln(w, "undefined")
		return
	}
	if res.IsNull {
		fmt.Fprintln(w, "null")
		return
	}
	if s, ok := res.Value.(string); ok && res.Preview {
		fmt.Fprintln(w, s)
		return
	}
	data, err := json.Marshal(res.Value)
	if err != nil {
		fmt.Fprintln(w, res.Value)
		return
	}
	fmt.Fprintln(w, string(data))
}

func exitCodeForResult(res mode.Result, runErr error) int {
	if runErr == nil && res.Status == mode.StatusCompleted {
		return 0
	}
	switch res.Status {
	case mode.StatusSyntaxError, mode.StatusInvalidInput:
		return 2
	case mode.StatusTimeout:
		return 124
	default:
		return 1
	}
}

func runSmoke(stdout io.Writer) error {
	sess, err := mode.New(mode.Options{
		DefaultTimeout: 5 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	defer sess.Close()

	ctx := context.Background()
	inputs := map[string]any{
		"rows": []map[string]any{
			{"name": "parser", "ok": false},
			{"name": "queue", "ok": true},
		},
	}

	r1, err := sess.Submit(ctx, mode.Request{
		Code:   "const failures = inputs.rows.filter(row => !row.ok)\nfailures.length",
		Inputs: inputs,
	})
	if err != nil {
		return fmt.Errorf("turn 1: %w", err)
	}

	r2, err := sess.Submit(ctx, mode.Request{
		Code: "failures.map(row => row.name)",
	})
	if err != nil {
		return fmt.Errorf("turn 2: %w", err)
	}

	payload := map[string]any{
		"turn1": map[string]any{
			"status":     r1.Status,
			"has_result": r1.HasResult,
			"result":     r1.Value,
		},
		"turn2": map[string]any{
			"status":     r2.Status,
			"has_result": r2.HasResult,
			"result":     r2.Value,
		},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal output: %w", err)
	}
	_, err = fmt.Fprintln(stdout, string(data))
	return err
}
