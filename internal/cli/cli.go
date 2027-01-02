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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/mcpbridge"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/internal/npmpkg"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/mode"
)

// AgentInvocation carries validated context into the Agent loop handler (#50/#51).
type AgentInvocation struct {
	Mode            Mode
	Prompt          string
	JSON            bool
	OutputPath      string
	OutputSchema    *llm.OutputSchema
	SystemPrompt    ResolvedSystemPrompt
	MaxDuration     time.Duration
	MaxTotalTokens  int64
	ModelConfig     ModelConfig
	EffectiveConfig EffectiveConfig
	ModeOptions     mode.Options
	ChildEnv        func(base []string) []string
	Stdin           io.Reader
	Stdout          io.Writer
	Stderr          io.Writer
}

// RunInvocation carries validated context into the `doro run` handler (#48/#78).
type RunInvocation struct {
	ScriptPath      string
	ScriptArgs      []string
	InputsRaw       string
	JSON            bool
	EffectiveConfig EffectiveConfig
	ModeOptions     mode.Options
	Interrupt       <-chan struct{}
	Stdin           io.Reader
	Stdout          io.Writer
	Stderr          io.Writer
}

// REPLInvocation carries validated context into the `doro repl` handler (#48).
type REPLInvocation struct {
	JSON            bool
	EffectiveConfig EffectiveConfig
	ModeOptions     mode.Options
	Interrupt       <-chan struct{}
	Stdin           io.Reader
	Stdout          io.Writer
	Stderr          io.Writer
}

// App is the configurable doro CLI application.
type App struct {
	Version   string
	Commit    string
	BuildDate string
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer

	// WorkDir optionally overrides os.Getwd() for hostcap ApplyOptions.
	WorkDir string

	// Getenv optionally overrides os.Getenv (useful in tests).
	Getenv func(string) string

	// REPLInterrupt optionally supplies a deterministic Ctrl+C interrupt channel
	// for `doro repl` (used in tests). When nil, `doro repl` listens for os.Interrupt.
	REPLInterrupt <-chan struct{}

	// RunInterrupt optionally supplies a deterministic Ctrl+C interrupt channel
	// for `doro run` (used in tests). When nil, `doro run` listens for os.Interrupt.
	RunInterrupt <-chan struct{}

	// REPLPrompt forces printing interactive prompts (`user › ` / `· `) even when
	// Stdin is not a terminal (useful for testing prompt behavior).
	REPLPrompt bool

	// LLMClient optionally injects a custom/mock llm.Client for `doro` / `doro -p`
	// (useful in tests and host embeddings). When nil, a real HTTP client is built
	// from resolved model configuration via llm.NewClient.
	LLMClient llm.Client

	// PermissionDecider optionally overrides tool approval in `doro` / `doro -p`.
	PermissionDecider agent.PermissionDecider

	// ActionDecider optionally handles dispatch-time per-action confirmation
	// prompts (#411) when --approval is mutating/all or --confirm is set.
	ActionDecider approval.Decider

	// AgentInterrupt optionally supplies a deterministic Ctrl+C interrupt channel
	// for `doro` / `doro -p` (used in tests). When nil, os.Interrupt is wired.
	AgentInterrupt <-chan struct{}

	// AgentPrompt forces printing interactive prompts (`user › ` / `· `) and enabling
	// inline y/n confirmation prompts in `doro` even when Stdin is not a TTY.
	AgentPrompt bool

	// ForceSetupPrompt forces the interactive first-run model setup wizard to run
	// when no model config is found, even when Stdin/Stdout are not a TTY (for tests).
	ForceSetupPrompt bool

	// SetupSecretReader optionally overrides non-echoing secret input during
	// first-run model setup (used in tests without a real PTY).
	SetupSecretReader func(prompt string) (string, error)

	// Frontend optionally replaces the terminal after the interactive window
	// is fully configured. The CLI owns and closes the host when Run returns.
	Frontend *WindowFrontend

	// ExtraNativeModules optionally registers additional embedder-supplied native
	// modules on top of built host capabilities (e.g. host integrations or test probes).
	// It is never exposed via CLI flags or config files.
	ExtraNativeModules []mode.NativeModule

	// Hooks for follow-up issues (#48 run/repl, #50/#51 interactive agent & -p).
	AgentHandler func(ctx context.Context, inv AgentInvocation) int
	RunHandler   func(ctx context.Context, inv RunInvocation) int
	REPLHandler  func(ctx context.Context, inv REPLInvocation) int
}

// NewApp creates an App wired with default IO streams.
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

func (a *App) approvalEngineForFlags(common CommonFlags, secretValues []string) *approval.Engine {
	mode := common.ApprovalMode
	if mode == "" || mode == approval.ModeYOLO {
		return nil
	}
	return &approval.Engine{
		Mode:     mode,
		Decider:  a.ActionDecider,
		Redactor: a.buildSecretScrubberForFlags(common, secretValues...),
	}
}

type cliPromptActionDecider struct {
	mu          sync.Mutex
	app         *App
	forcePrompt bool
	redactor    atomic.Pointer[secrets.SecretScrubber]
	reader      *bufio.Reader
}

func (d *cliPromptActionDecider) setRedactor(r *secrets.SecretScrubber) {
	if d == nil {
		return
	}
	d.redactor.Store(r)
}

func (d *cliPromptActionDecider) DecideAction(ctx context.Context, act approval.Action) (approval.Reply, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, err
		}
	}
	in := d.app.stdin()
	out := d.app.stderr()
	if !d.forcePrompt && !tui.IsInteractiveIO(in, out) {
		return approval.Reply{
			Decision: approval.DenyOnce,
			Reason:   "non-interactive terminal cannot prompt for action approval",
		}, approval.ErrNoChannel
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.reader == nil {
		d.reader = bufio.NewReader(in)
	}
	redactor := d.redactor.Load()
	redact := func(s string) string {
		if redactor != nil {
			return redactor.RedactOverlapping(s)
		}
		return s
	}
	target := redact(strings.TrimSpace(act.Target))
	detail := redact(strings.TrimSpace(act.Detail))
	secretSuffix := ""
	if len(act.SecretEnvNames) > 0 {
		names := make([]string, 0, len(act.SecretEnvNames))
		for _, n := range act.SecretEnvNames {
			names = append(names, redact(n))
		}
		secretSuffix = fmt.Sprintf(" [secretEnv: %s]", strings.Join(names, ", "))
	}
	if detail != "" {
		fmt.Fprintf(out, "Approve %s %q (%s)%s? [y/N]: ", act.Kind, target, detail, secretSuffix)
	} else {
		fmt.Fprintf(out, "Approve %s %q%s? [y/N]: ", act.Kind, target, secretSuffix)
	}

	type readRes struct {
		line string
		err  error
	}
	ch := make(chan readRes, 1)
	go func() {
		line, err := d.reader.ReadString('\n')
		ch <- readRes{line: line, err: err}
	}()

	var res readRes
	if ctx != nil {
		select {
		case <-ctx.Done():
			return approval.Reply{Decision: approval.DenyOnce, Reason: "canceled"}, ctx.Err()
		case res = <-ch:
		}
	} else {
		res = <-ch
	}
	if res.err != nil && strings.TrimSpace(res.line) == "" {
		return approval.Reply{Decision: approval.DenyOnce, Reason: "no confirmation input"}, approval.ErrNoChannel
	}

	switch strings.ToLower(strings.TrimSpace(res.line)) {
	case "y", "yes":
		return approval.Reply{Decision: approval.AllowOnce}, nil
	default:
		return approval.Reply{Decision: approval.DenyOnce, Reason: "denied by user"}, nil
	}
}

func (a *App) interactiveActionDecider(forcePrompt bool, redactor *secrets.SecretScrubber) approval.Decider {
	d := &cliPromptActionDecider{
		app:         a,
		forcePrompt: forcePrompt,
	}
	d.setRedactor(redactor)
	return d
}

func applyInteractiveActionDecider(ao *hostcap.ApplyOptions, decider approval.Decider) {
	if ao == nil || ao.Approval == nil || ao.Approval.Decider != nil || decider == nil {
		return
	}
	if pd, ok := decider.(*cliPromptActionDecider); ok && ao.Approval.Redactor != nil {
		pd.setRedactor(ao.Approval.Redactor)
	}
	ao.Approval.Decider = decider
}

func (a *App) applyOptionsForFlags(common CommonFlags, secretValues []string) hostcap.ApplyOptions {
	dirs := common.EffectiveWorkDirs(a.workDir())
	primary := ""
	if len(dirs) > 0 {
		primary = dirs[0]
	}
	return hostcap.ApplyOptions{
		WorkDir:            primary,
		WorkDirs:           dirs,
		ConfineWorkDir:     common.ConfineWorkDir,
		PathGuard:          common.Guardrails,
		SecretValues:       secretValues,
		ExtraSecretEnvVars: effectiveSecretEnvVars(common),
		Approval:           a.approvalEngineForFlags(common, secretValues),
		TrustMode:          common.TrustMode,
		CompatLegacyFS:     CompatLegacyFSEnabled(common),
		ChildEnv:           ChildEnv,
	}
}

// Run dispatches CLI arguments and returns the process exit code.
func (a *App) Run(args []string) int {
	if len(args) == 0 {
		return a.runAgent(nil)
	}

	switch args[0] {
	case "version", "-v", "--version":
		fmt.Fprintln(a.stdout(), a.versionString())
		return 0

	case "help", "-h", "--help":
		a.printUsage(a.stdout())
		return 0

	case "doctor":
		return a.runDoctor(args[1:])

	case "smoke":
		if err := runSmoke(a.stdout()); err != nil {
			fmt.Fprintf(a.stderr(), "smoke failed: %v\n", err)
			return 1
		}
		return 0

	case "mcp":
		return a.runMCP(args[1:])

	case "acp":
		return a.runACP(args[1:])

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
	fmt.Fprintln(w, "  doro [flags]                            Open IPython-style JS window (joins Agent when model configured; pure JS REPL otherwise)")
	fmt.Fprintln(w, "  doro -p <prompt> [flags]                Run one-shot Agent task (--json for event stream)")
	fmt.Fprintln(w, "  doro -p --help                         Show help locally (use -p=--help for a literal prompt)")
	fmt.Fprintln(w, "  doro run [flags] <file> [args...]       Execute a JavaScript file with coding host layer (no model)")
	fmt.Fprintln(w, "  doro repl [flags]                       Interactive persistent JS window without Agent (alias for pure JS window)")
	fmt.Fprintln(w, "  doro mcp [flags]                        Start the MCP stdio server exposing run_code (no model)")
	fmt.Fprintln(w, "  doro acp [flags]                        Start the ACP stdio server for editors/hosts (requires model config)")
	fmt.Fprintln(w, "  doro doctor [flags]                     Check local settings, JS and MCP offline (see doctor --help)")
	fmt.Fprintln(w, "  doro smoke                              Run the offline two-turn README example")
	fmt.Fprintln(w, "  doro version                            Print version and build metadata")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Common flags:")
	fmt.Fprintln(w, "  --cap <spec>            Enable built-in host capabilities: fs:read, fs, exec, env, or none (repeatable or comma-separated; replaces defaults/config; default: fs,exec,env for doro/repl/run, none for -p/mcp/acp)")
	fmt.Fprintln(w, "  --workdir <dir>         Workspace directory for fs/workspace/exec capabilities (repeatable or comma-separated; default: cwd)")
	fmt.Fprintln(w, "  --confine-workdir       Strictly confine fs.* and exec cwd to configured --workdir directories")
	fmt.Fprintln(w, "  --modules-dir <dir>     Mount a local directory as read-only virtual CommonJS modules")
	fmt.Fprintln(w, "  --mcp-server <n>=<url>  Mount a downstream MCP server as require(\"mcp\") / require(\"mcp/<n>\")")
	fmt.Fprintln(w, "  --trust-mode            Trusted in-process JS execution (default true / YOLO in v0.1; --trust-mode=false to refuse)")
	fmt.Fprintln(w, "  --approval <mode>       Per-action dispatch approval mode: yolo | mutating | all | readonly (default: yolo)")
	fmt.Fprintln(w, "  --secret-env <VAR>      Hide additional env var from process.env into per-window Vault (repeatable)")
	fmt.Fprintln(w, "  --show-config           Print effective configuration as JSON and exit")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Agent flags (doro / doro -p):")
	fmt.Fprintln(w, "  --config <path>                   Path to JSON model configuration file (or DORO_CONFIG)")
	fmt.Fprintln(w, "  --model <name>                    Override model name (or DORO_MODEL)")
	fmt.Fprintln(w, "  --base-url <url>                  Override model API base URL (or DORO_BASE_URL)")
	fmt.Fprintln(w, "  --protocol <name>                 Override API protocol: anthropic | openai | openai-responses | auto (or DORO_PROTOCOL)")
	fmt.Fprintln(w, "  --effort <level>                  Override reasoning effort: default | off | minimal | low | medium | high | xhigh (or DORO_EFFORT)")
	fmt.Fprintln(w, "  --context-window <n>              Override model context window in tokens (or DORO_CONTEXT_WINDOW)")
	fmt.Fprintln(w, "  --system-prompt <text>            Replace built-in base system prompt (mutually exclusive with --system-prompt-file)")
	fmt.Fprintln(w, "  --system-prompt-file <path>       Replace built-in base system prompt from UTF-8 file")
	fmt.Fprintln(w, "  --append-system-prompt <text>     Append text to system prompt in CLI order (repeatable; alias: --system)")
	fmt.Fprintln(w, "  --append-system-prompt-file <p>   Append UTF-8 file contents to system prompt in CLI order (repeatable)")
	fmt.Fprintln(w, "  -o, --output-last-message <path>  Write final answer text atomically as UTF-8 to file (with -p)")
	fmt.Fprintln(w, "  --output-schema <path>            Validate final answer against a local JSON Schema file (with -p)")
	fmt.Fprintln(w, "  --history <path>                  Load/save conversation history JSON for explicit continuation")
	fmt.Fprintln(w, "  --confirm                         Prompt inline y/n confirmation before each run_code call")
	fmt.Fprintln(w, "  --no-setup                        Skip interactive first-run model setup wizard and open pure JS REPL directly")
	fmt.Fprintln(w, "  --max-steps <n>                   Maximum model/tool steps per turn (default: 32; 0 = unlimited)")
	fmt.Fprintln(w, "  --max-duration <dur>              Maximum wall-clock duration per turn (e.g. 2m; 0 = unlimited)")
	fmt.Fprintln(w, "  --max-tokens-budget <n>           Maximum cumulative token budget per turn (0 = unlimited)")
}

func (a *App) runAgent(args []string) int {
	fs := flag.NewFlagSet("doro", flag.ContinueOnError)
	fs.SetOutput(a.stderr())

	common := DefaultCommonFlagsForMode(ModeAgent)
	var capsFlag capListFlag
	registerCommonFlags(fs, &common, &capsFlag)

	var (
		promptVal        string
		modelFlags       modelRunFlags
		historyPath      string
		confirmFlag      bool
		noSetupFlag      bool
		sysPromptFlags   systemPromptFlags
		outPathFlags     outputPathFlags
		outputSchemaPath string
		outputSchemaSet  bool
	)
	fs.StringVar(&promptVal, "p", "", "run a one-shot task with the given prompt (use '-' to read from stdin)")
	fs.StringVar(&promptVal, "prompt", "", "alias for -p")
	fs.BoolVar(&common.JSONOutput, "json", false, "emit newline-delimited JSON events (with -p)")
	fs.BoolVar(&common.AllowNested, "allow-nested", false, "explicitly allow starting doro Agent when DORO_NESTED=1 is detected")
	fs.StringVar(&common.ConfigPath, "config", "", "path to JSON model configuration file")
	modelFlags.register(fs)
	fs.StringVar(&historyPath, "history", "", "optional JSON file to load/save conversation history for explicit continuation")
	fs.BoolVar(&confirmFlag, "confirm", false, "require inline y/n confirmation before each run_code invocation")
	fs.BoolVar(&noSetupFlag, "no-setup", false, "skip first-run interactive model setup wizard and open pure JS REPL")
	sysPromptFlags.register(fs)
	outPathFlags.register(fs)
	fs.Var(funcFlagValue{
		get: func() string { return outputSchemaPath },
		set: func(v string) error {
			outputSchemaSet = true
			outputSchemaPath = v
			return nil
		},
	}, "output-schema", "validate final answer against a local JSON Schema file (with -p)")

	if err := parseFlagsWithLegacyPresetCheck(fs, args, a.stderr(), "doro", false); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			a.printUsage(a.stdout())
			return 0
		}
		if argsLookLikePromptJSON(fs, args) {
			emitCLIConfigErrorJSON(a.stdout(), err.Error())
		}
		return 2
	}

	if promptRequestsHelp(fs, args, promptVal) {
		a.printUsage(a.stdout())
		return ExitOK
	}

	promptSet := false
	timeoutExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "p" || f.Name == "prompt" {
			promptSet = true
		}
		if f.Name == "timeout" {
			timeoutExplicit = true
		}
	})
	markVisitedCommonFlags(fs, &common)
	capsFlag.ApplyTo(&common)

	m := ModeAgent
	if promptSet {
		m = ModePrompt
	}

	failConfig := func(format string, aArgs ...any) int {
		msg := fmt.Sprintf(format, aArgs...)
		fmt.Fprintf(a.stderr(), "doro: %s\n", msg)
		if m == ModePrompt && common.JSONOutput && !common.ShowConfig {
			emitCLIConfigErrorJSON(a.stdout(), msg)
		}
		return 2
	}

	if fs.NArg() > 0 {
		first := fs.Arg(0)
		switch first {
		case "mcp", "acp", "run", "repl", "smoke", "version":
			return failConfig("place subcommand %q before flags (e.g. doro %s [flags])", first, first)
		default:
			return failConfig("unexpected positional arguments: %v", fs.Args())
		}
	}

	if promptSet && strings.TrimSpace(promptVal) == "" {
		return failConfig("-p/--prompt must not be empty")
	}

	if err := common.Validate(m); err != nil {
		return failConfig("%v", err)
	}
	if confirmFlag && !common.ApprovalModeSet && (m == ModePrompt || a.ActionDecider != nil) {
		common.ApprovalMode = approval.ModeMutating
		common.ApprovalModeSet = true
	}

	parsedEffort, err := modelFlags.validate()
	if err != nil {
		return failConfig("%v", err)
	}
	if err := sysPromptFlags.validateSyntax(); err != nil {
		return failConfig("%v", err)
	}
	outputPath, outputPathSet, err := outPathFlags.resolve()
	if err != nil {
		return failConfig("%v", err)
	}
	if m == ModeAgent && outputPathSet {
		return failConfig("-o/--output-last-message requires -p <prompt>")
	}
	if outputSchemaSet && strings.TrimSpace(outputSchemaPath) == "" {
		return failConfig("--output-schema path must not be empty")
	}
	if m == ModeAgent && outputSchemaSet {
		return failConfig("--output-schema requires -p <prompt>")
	}

	// SIGTERM terminates cleanly; os.Interrupt (Ctrl+C) is routed separately so
	// interactive window soft-interrupts the active turn (preserving window &
	// variables on first Ctrl+C; escalating to destroy & rebuild only on second
	// Ctrl+C or if execution fails to stop within InterruptGrace).
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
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

	// 1. Resolve trusted workspace/user config (user-level host_caps, workdirs,
	// confine_workdir, guardrails, and <PrimaryWorkDir>/.doro.json) before applying
	// entry defaults and model config so CLI override + normalization + trust checks
	// follow the exact unified order.
	explicitCLIWD := common.PrimaryWorkDir("")
	if err := a.applyWorkspaceConfigWithOptions(m, &common, a.workDir(), a.LLMClient != nil); err != nil {
		return failConfig("%v", err)
	}
	resolvedCaps := common.finalizeHostCaps(m)
	effectiveWD := common.PrimaryWorkDir(a.workDir())

	// 3. Resolve model configuration.
	// - `doro -p` requires a model (or injected LLMClient) and fails with exit 2 if missing.
	// - Interactive `doro` joins the Agent when a model is configured, offers a skippable
	//   first-run setup wizard on interactive TTY when no user config exists, and falls back
	//   cleanly to pure JS REPL mode when unconfigured (no exit code 2).
	hasModel := false
	modelCfg, modelErr := ResolveModelConfigWithOptions(modelFlags.modelConfigOptions(
		common, explicitCLIWD, effectiveWD, a.getenv, parsedEffort, a.LLMClient != nil,
	))
	explicitConfigSet := strings.TrimSpace(common.ConfigPath) != "" || strings.TrimSpace(a.getenv(EnvConfigFile)) != ""
	switch {
	case modelErr == nil:
		hasModel = true
	case a.LLMClient != nil && (errors.Is(modelErr, ErrModelConfigMissing) || errors.Is(modelErr, os.ErrNotExist)):
		hasModel = true
		if errors.Is(modelErr, os.ErrNotExist) {
			var envErr error
			modelCfg, envErr = modelFlags.fallbackInjectedModelConfig(a.getenv, parsedEffort)
			if envErr != nil {
				return failConfig("%v", envErr)
			}
		}
		modelCfg.Source = "injected"
	case m == ModeAgent && !explicitConfigSet && errors.Is(modelErr, ErrModelConfigMissing):
		// Missing model config on interactive `doro` (with no explicit --config / DORO_CONFIG):
		// never exit 2. Offer first-run setup only when trusted interactive TTY & no user config yet.
		if common.TrustMode && a.shouldRunFirstRunSetup(noSetupFlag, common.ConfigPath) {
			setupCfg, configured, setupErr := a.runFirstRunSetup()
			if setupErr != nil {
				fmt.Fprintf(a.stderr(), "doro: first-run setup: %v\n", setupErr)
				return 2
			}
			if configured {
				modelCfg = setupCfg
				hasModel = true
			}
		}
	default:
		// Explicit --config / DORO_CONFIG missing file or missing api_key, invalid JSON,
		// workspace .doro.json forbidden api_key / base_url, invalid protocol, or `doro -p` without
		// model config all fail clearly with exit code 2.
		return failConfig("%v", modelErr)
	}

	// Unconfigured interactive `doro` (when not handled by a custom AgentHandler) is
	// the exact same pure JS window as `doro repl`: human submissions default to
	// unlimited timeout unless `--timeout` was explicitly passed.
	if m == ModeAgent && !hasModel && a.AgentHandler == nil && !timeoutExplicit {
		common.Timeout = 0
	}

	// 4. Enforce recursion guard and unified trust-mode guard.
	// Configured `doro` Agent, `doro -p`, and custom AgentHandler always enforce both
	// CheckNesting and CheckTrustMode(ModeAgent). Unconfigured pure JS `doro` behaves
	// identically to `doro repl` (human-authored, no Agent, exempt from Agent recursion
	// guard; degrades to zero-module pure JS under --trust-mode=false per CLI.md Boundary #4).
	if m == ModePrompt || hasModel || a.AgentHandler != nil {
		if _, err := CheckNesting(m, common.AllowNested, a.getenv); err != nil {
			return failConfig("%v", err)
		}
		if err := CheckTrustModeWithMCP(m, common.TrustMode, resolvedCaps, common.MCPServers); err != nil {
			return failConfig("%v", err)
		}
	} else {
		if err := CheckTrustModeWithMCP(ModeREPL, common.TrustMode, resolvedCaps, common.MCPServers); err != nil {
			return failConfig("%v", err)
		}
	}

	// 4b. Load and validate any referenced system prompt files and output schema
	// before building modules or issuing any model call (after --show-config and guardrails).
	resolvedSystemPrompt, err := sysPromptFlags.resolve()
	if err != nil {
		return failConfig("%v", err)
	}
	var compiledOutputSchema *llm.OutputSchema
	if outputSchemaSet {
		compiledOutputSchema, err = llm.LoadOutputSchemaFile(outputSchemaPath)
		if err != nil {
			return failConfig("%v", err)
		}
	}

	interruptCh, stopInterrupts := forwardInterrupts(a.AgentInterrupt, 2)
	defer stopInterrupts()

	debugRec := a.openDebugRecorder(m, common, effectiveWD)
	defer debugRec.Close()

	// Protect explicit --config / DORO_CONFIG file from being read or modified by
	// mounted presets, matching ACP and MCP path-guard enforcement.
	explicitCfgPath := strings.TrimSpace(common.ConfigPath)
	if explicitCfgPath == "" {
		explicitCfgPath = strings.TrimSpace(a.getenv(EnvConfigFile))
	}
	if explicitCfgPath != "" {
		workDirs := common.EffectiveWorkDirs(a.workDir())
		common.Guardrails.ProtectedPaths = appendUniqueStrings(
			common.Guardrails.ProtectedPaths,
			protectedPathVariants(explicitCfgPath, workDirs...)...,
		)
	}

	// Interactive window (`doro`) uses the unified IPython-style TUI + window.Window
	// (with HostBridge supporting session.reset / HardInterrupt VM rebuild).
	if m == ModeAgent && a.AgentHandler == nil {
		var secretValues []string
		if strings.TrimSpace(modelCfg.APIKey) != "" {
			secretValues = append(secretValues, modelCfg.APIKey)
		}
		// Pin any configured --npm-lockfile once before initialBuild & boundary digest
		// so every VM generation / session.reset() replays the same immutable snapshot
		// and only prompts once when VM Gen 1 mounts inside runInteractiveWindow.
		if common.NPM.Enabled() {
			if err := PinNPMLockfile(&common.NPM); err != nil {
				fmt.Fprintf(a.stderr(), "doro: %s\n", redactSecretErrorText(err.Error()))
				return 1
			}
		}
		// Build once and hand ownership to runInteractiveWindow for VM generation 1,
		// avoiding double preset/MCP-server initialization on startup.
		var interactiveDecider approval.Decider
		if a.ActionDecider == nil && a.Frontend == nil && common.ApprovalMode != "" && common.ApprovalMode != approval.ModeYOLO {
			interactiveDecider = a.interactiveActionDecider(a.AgentPrompt, nil)
		}
		initialCommon := common
		initialCommon.NPM = common.NPM.Clone()
		initialCommon.NPM.SkipLockfileSeed = true
		initialBuild, _, err := a.buildModulesAndMount(ctx, initialCommon, func(ao *hostcap.ApplyOptions) {
			applyInteractiveActionDecider(ao, interactiveDecider)
		}, secretValues...)
		if err != nil {
			fmt.Fprintf(a.stderr(), "doro: %v\n", err)
			return 1
		}
		eff := a.assembleEffectiveConfig(m, common, resolvedCaps, initialBuild.Modules)
		eff.taskIndex = catalog.CapabilitySummaryWithBudget(initialBuild.Registry, a.buildSecretScrubberForFlags(common, secretValues...).RedactOverlapping, eff.MaxSummaryBytes)
		if eff.WorkDir == "" {
			eff.WorkDir = effectiveWD
		}
		eff.ModelConfigUsed = hasModel

		return a.runInteractiveWindow(ctx, interactiveWindowOptions{
			Mode:           ModeAgent,
			Common:         common,
			Effective:      eff,
			HasModel:       hasModel,
			ModelConfig:    modelCfg,
			Confirm:        confirmFlag,
			HistoryPath:    strings.TrimSpace(historyPath),
			SystemPrompt:   resolvedSystemPrompt,
			MaxSteps:       modelFlags.maxSteps,
			MaxToolCalls:   modelFlags.maxToolCalls,
			MaxDuration:    modelFlags.maxDuration,
			MaxTotalTokens: modelFlags.maxTokensBudget,
			ToolTimeout:    common.Timeout,
			ForcePrompt:    a.AgentPrompt,
			ActionDecider:  interactiveDecider,
			InterruptCh:    interruptCh,
			DebugRecorder:  debugRec,
			InitialBuild:   initialBuild,
		})
	}

	// 5. Build unified module registry ONCE from presets + optional --modules-dir + --mcp-server + npm.
	var secretValues []string
	if strings.TrimSpace(modelCfg.APIKey) != "" {
		secretValues = append(secretValues, modelCfg.APIKey)
	}
	buildRes, _, npmRes, err := a.buildModulesWithNPM(ctx, common, nil, secretValues...)
	if err != nil {
		return failConfig("%v", err)
	}
	defer buildRes.Close()

	eff := a.assembleEffectiveConfig(m, common, resolvedCaps, buildRes.Modules)
	eff.taskIndex = catalog.CapabilitySummaryWithBudget(buildRes.Registry, a.buildSecretScrubberForFlags(common, secretValues...).RedactOverlapping, eff.MaxSummaryBytes)
	if eff.WorkDir == "" {
		eff.WorkDir = effectiveWD
	}
	modeOpts := a.buildModeOptionsWithNPM(common, buildRes, npmRes, secretValues...)

	if a.AgentHandler != nil {
		return a.AgentHandler(ctx, AgentInvocation{
			Mode:            m,
			Prompt:          promptVal,
			JSON:            common.JSONOutput,
			OutputPath:      outputPath,
			OutputSchema:    compiledOutputSchema,
			SystemPrompt:    resolvedSystemPrompt,
			MaxDuration:     modelFlags.maxDuration,
			MaxTotalTokens:  modelFlags.maxTokensBudget,
			ModelConfig:     modelCfg,
			EffectiveConfig: eff,
			ModeOptions:     modeOpts,
			ChildEnv:        ChildEnv,
			Stdin:           a.stdin(),
			Stdout:          a.stdout(),
			Stderr:          a.stderr(),
		})
	}

	return a.defaultRunAgent(ctx, agentRunOptions{
		Mode:             m,
		Prompt:           promptVal,
		JSON:             common.JSONOutput,
		OutputPath:       outputPath,
		OutputSchema:     compiledOutputSchema,
		Confirm:          confirmFlag,
		HistoryPath:      strings.TrimSpace(historyPath),
		SystemPrompt:     resolvedSystemPrompt,
		MaxSteps:         modelFlags.maxSteps,
		MaxToolCalls:     modelFlags.maxToolCalls,
		MaxDuration:      modelFlags.maxDuration,
		MaxTotalTokens:   modelFlags.maxTokensBudget,
		ToolTimeout:      common.Timeout,
		ModelConfig:      modelCfg,
		Effective:        eff,
		ModeOptions:      modeOpts,
		BootstrapScripts: buildRes.BootstrapScripts,
		InterruptCh:      interruptCh,
		DebugRecorder:    debugRec,
	})
}

// flag.StringVar consumes a following help switch as a string value. For
// these two ambiguous values, distinguish "-p --help" from "-p=--help".
// Walk only parsed options, skipping values of other flags and honoring
// the last prompt assignment, just as FlagSet does.
func promptRequestsHelp(fs *flag.FlagSet, args []string, value string) bool {
	if value != "-h" && value != "--help" {
		return false
	}
	show := false
	for i := 0; i < len(args)-fs.NArg(); i++ {
		name, _, assigned := strings.Cut(strings.TrimLeft(args[i], "-"), "=")
		f := fs.Lookup(name)
		if f == nil {
			break
		}
		if name == "p" || name == "prompt" {
			show = !assigned
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); !assigned && (!ok || !b.IsBoolFlag()) {
			i++
		}
	}
	return show
}

func argsLookLikePromptJSON(fs *flag.FlagSet, args []string) bool {
	hasPrompt := false
	hasJSON := false
	hasShowConfig := false
	prevUnknownFlag := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			if prevUnknownFlag {
				prevUnknownFlag = false
				continue
			}
			break
		}
		prevUnknownFlag = false
		numMinuses := 1
		if arg[1] == '-' {
			numMinuses = 2
		}
		nameVal := arg[numMinuses:]
		if len(nameVal) == 0 || nameVal[0] == '-' || nameVal[0] == '=' {
			continue
		}
		name, val, hasEq := strings.Cut(nameVal, "=")
		switch name {
		case "p", "prompt":
			hasPrompt = true
			if !hasEq {
				i++
			}
			continue
		case "json":
			if !hasEq {
				hasJSON = true
			} else if b, err := strconv.ParseBool(val); err == nil {
				hasJSON = b
			}
			continue
		case "show-config":
			if !hasEq {
				hasShowConfig = true
			} else if b, err := strconv.ParseBool(val); err == nil {
				hasShowConfig = b
			}
			continue
		case "preset":
			if !hasEq {
				i++
			}
			continue
		}
		if fs != nil {
			if f := fs.Lookup(name); f != nil {
				if !hasEq {
					if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
						i++
					}
				}
				continue
			}
		}
		if !hasEq {
			prevUnknownFlag = true
		}
	}
	return hasPrompt && hasJSON && !hasShowConfig
}

func (a *App) runScript(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(a.stderr())

	common := DefaultCommonFlagsForMode(ModeRun)
	var capsFlag capListFlag
	registerCommonFlags(fs, &common, &capsFlag)

	inputsRaw := fs.String("inputs", "", "optional JSON object (or @file) passed as inputs")
	fs.BoolVar(&common.JSONOutput, "json", false, "output structured JSON execution result")

	if err := parseFlagsWithLegacyPresetCheck(fs, args, a.stderr(), "run", false); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	markVisitedCommonFlags(fs, &common)
	capsFlag.ApplyTo(&common)
	if err := common.Validate(ModeRun); err != nil {
		fmt.Fprintf(a.stderr(), "run: %v\n", err)
		return 2
	}

	// SIGTERM terminates cleanly; os.Interrupt (Ctrl+C) is routed separately so
	// 1st Ctrl+C cancels execution & child process tree cleanly, and 2nd Ctrl+C forces close.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()

	if common.ShowConfig {
		eff, err := a.EffectiveConfig(ctx, ModeRun, common)
		if err != nil {
			fmt.Fprintf(a.stderr(), "run: %v\n", err)
			return 2
		}
		return a.writeEffectiveConfig(eff)
	}

	if fs.NArg() < 1 {
		fmt.Fprintln(a.stderr(), "run: usage: doro run [flags] <file> [args...]")
		return 2
	}
	scriptPath := fs.Arg(0)
	scriptArgs := fs.Args()[1:]

	if err := a.applyWorkspaceConfig(ModeRun, &common); err != nil {
		fmt.Fprintf(a.stderr(), "run: %v\n", err)
		return 2
	}
	resolvedCaps := common.finalizeHostCaps(ModeRun)
	if err := CheckTrustModeWithMCP(ModeRun, common.TrustMode, resolvedCaps, common.MCPServers); err != nil {
		fmt.Fprintf(a.stderr(), "run: %v\n", err)
		return 2
	}

	ctrl := newRunControl(a.stdout(), a.stderr())
	defer ctrl.closeOutput()
	argv := make([]string, 0, 2+len(scriptArgs))
	argv = append(argv, "doro", scriptPath)
	argv = append(argv, scriptArgs...)

	var scriptStdin io.Reader
	if scriptPath != "-" {
		scriptStdin = a.stdin()
	}

	liveStream := !common.JSONOutput && a.RunHandler == nil
	buildRes, _, npmRes, err := a.buildModulesWithNPM(ctx, common, func(opts *hostcap.ApplyOptions) {
		opts.RunMode = true
		opts.Argv = argv
		opts.Stdin = scriptStdin
		if liveStream {
			opts.OnExecOutput = func(stream, chunk string) {
				if stream == "stderr" {
					ctrl.writeStderr(chunk)
				} else {
					ctrl.writeStdout(chunk)
				}
			}
		}
	})
	if err != nil {
		fmt.Fprintf(a.stderr(), "run: %v\n", err)
		if errors.Is(err, ErrTrustModeRequired) {
			return 2
		}
		return 1
	}
	defer buildRes.Close()
	ctrl.setDrain(buildRes.DrainExec)

	eff := a.assembleEffectiveConfig(ModeRun, common, resolvedCaps, buildRes.Modules)
	modeOpts := a.buildModeOptionsWithNPM(common, buildRes, npmRes)
	if a.RunHandler == nil {
		modeOpts.OnExit = ctrl.onExit
		if liveStream {
			modeOpts.OnConsole = func(ev mode.ConsoleEvent) {
				if ev.Background {
					return
				}
				switch ev.Entry.Level {
				case "warn", "error":
					ctrl.writeStderr(ev.Entry.Message + "\n")
				default:
					ctrl.writeStdout(ev.Entry.Message + "\n")
				}
			}
		}
	}

	interruptCh, stopInterrupts := forwardInterrupts(a.RunInterrupt, 2)
	defer stopInterrupts()

	if a.RunHandler != nil {
		return a.RunHandler(ctx, RunInvocation{
			ScriptPath:      scriptPath,
			ScriptArgs:      scriptArgs,
			InputsRaw:       *inputsRaw,
			JSON:            common.JSONOutput,
			EffectiveConfig: eff,
			ModeOptions:     modeOpts,
			Interrupt:       interruptCh,
			Stdin:           a.stdin(),
			Stdout:          a.stdout(),
			Stderr:          a.stderr(),
		})
	}

	debugRec := a.openDebugRecorder(ModeRun, common, eff.WorkDir)
	defer debugRec.Close()

	return a.defaultRunScript(ctx, runScriptOptions{
		ScriptPath:       scriptPath,
		InputsRaw:        *inputsRaw,
		JSON:             common.JSONOutput,
		Timeout:          common.Timeout,
		ModeOptions:      modeOpts,
		BootstrapScripts: buildRes.BootstrapScripts,
		LiveConsole:      liveStream,
		Control:          ctrl,
		Interrupt:        interruptCh,
		DebugRecorder:    debugRec,
	})
}

func (a *App) runREPL(args []string) int {
	fs := flag.NewFlagSet("repl", flag.ContinueOnError)
	fs.SetOutput(a.stderr())

	common := DefaultCommonFlagsForMode(ModeREPL)
	var capsFlag capListFlag
	registerCommonFlags(fs, &common, &capsFlag)
	fs.BoolVar(&common.JSONOutput, "json", false, "output structured JSON execution result per turn")

	if err := parseFlagsWithLegacyPresetCheck(fs, args, a.stderr(), "repl", false); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(a.stderr(), "repl: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	markVisitedCommonFlags(fs, &common)
	capsFlag.ApplyTo(&common)
	if err := common.Validate(ModeREPL); err != nil {
		fmt.Fprintf(a.stderr(), "repl: %v\n", err)
		return 2
	}

	// SIGTERM exits the REPL process cleanly; os.Interrupt (Ctrl+C) is routed
	// separately so first Ctrl+C soft-interrupts active JS while preserving the
	// window and variables, and a second Ctrl+C (or grace expiry) destroys and
	// recreates a fresh window.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()

	if common.ShowConfig {
		eff, err := a.EffectiveConfig(ctx, ModeREPL, common)
		if err != nil {
			fmt.Fprintf(a.stderr(), "repl: %v\n", err)
			return 2
		}
		return a.writeEffectiveConfig(eff)
	}

	if err := a.applyWorkspaceConfig(ModeREPL, &common); err != nil {
		fmt.Fprintf(a.stderr(), "repl: %v\n", err)
		return 2
	}
	resolvedCaps := common.finalizeHostCaps(ModeREPL)
	if err := CheckTrustModeWithMCP(ModeREPL, common.TrustMode, resolvedCaps, common.MCPServers); err != nil {
		fmt.Fprintf(a.stderr(), "repl: %v\n", err)
		return 2
	}

	if common.NPM.Enabled() {
		if err := PinNPMLockfile(&common.NPM); err != nil {
			fmt.Fprintf(a.stderr(), "repl: %s\n", redactSecretErrorText(err.Error()))
			return 1
		}
	}
	var interactiveDecider approval.Decider
	if !common.JSONOutput && a.REPLHandler == nil && a.ActionDecider == nil && a.Frontend == nil &&
		common.ApprovalMode != "" && common.ApprovalMode != approval.ModeYOLO {
		interactiveDecider = a.interactiveActionDecider(a.REPLPrompt, nil)
	}
	startupCommon := common
	if !common.JSONOutput && a.REPLHandler == nil {
		// Interactive REPL rebuilds Gen 1 with genState + genEng inside
		// runInteractiveWindow; validate lockfile policy here without double-prompting.
		startupCommon.NPM = common.NPM.Clone()
		startupCommon.NPM.SkipLockfileSeed = true
	}
	buildRes, _, npmRes, err := a.buildModulesWithNPM(ctx, startupCommon, func(ao *hostcap.ApplyOptions) {
		applyInteractiveActionDecider(ao, interactiveDecider)
	})
	if err != nil {
		fmt.Fprintf(a.stderr(), "repl: %v\n", err)
		if errors.Is(err, ErrTrustModeRequired) {
			return 2
		}
		return 1
	}

	eff := a.assembleEffectiveConfig(ModeREPL, common, resolvedCaps, buildRes.Modules)
	modeOpts := a.buildModeOptionsWithNPM(common, buildRes, npmRes)

	interruptCh, stopInterrupts := forwardInterrupts(a.REPLInterrupt, 1)
	defer stopInterrupts()

	if a.REPLHandler != nil {
		defer buildRes.Close()
		return a.REPLHandler(ctx, REPLInvocation{
			JSON:            common.JSONOutput,
			EffectiveConfig: eff,
			ModeOptions:     modeOpts,
			Interrupt:       interruptCh,
			Stdin:           a.stdin(),
			Stdout:          a.stdout(),
			Stderr:          a.stderr(),
		})
	}

	debugRec := a.openDebugRecorder(ModeREPL, common, eff.WorkDir)
	defer debugRec.Close()

	if !common.JSONOutput {
		return a.runInteractiveWindow(ctx, interactiveWindowOptions{
			Mode:          ModeREPL,
			Common:        common,
			Effective:     eff,
			HasModel:      false,
			ForcePrompt:   a.REPLPrompt,
			ActionDecider: interactiveDecider,
			InterruptCh:   interruptCh,
			DebugRecorder: debugRec,
			InitialBuild:  buildRes,
		})
	}

	defer buildRes.Close()
	return a.defaultRunREPL(ctx, interruptCh, common.JSONOutput, common.Timeout, modeOpts, buildRes.BootstrapScripts, debugRec)
}

func (a *App) runMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(a.stderr())

	common := DefaultCommonFlagsForMode(ModeMCP)
	pool := DefaultMCPPoolFlags()
	common.MaxSessions = mcpserver.DefaultMaxHotVMs
	var capsFlag capListFlag
	registerCommonFlags(fs, &common, &capsFlag)
	fs.StringVar(&pool.ConfigPath, "config", "", "optional JSON config file for doro mcp (host_caps, workdirs, guardrails, hot VM pool, archive, budgets)")
	fs.IntVar(&pool.MaxHotVMs, "max-hot-vms", mcpserver.DefaultMaxHotVMs, "maximum number of simultaneously live Hot VMs (0 = unlimited)")
	fs.IntVar(&common.MaxSessions, "max-sessions", mcpserver.DefaultMaxHotVMs, "deprecated alias for --max-hot-vms (must be > 0; use --max-hot-vms 0 for unlimited)")
	fs.DurationVar(&pool.IdleTTL, "idle-ttl", mcpserver.DefaultIdleTTL, "idle duration after last foreground submit before demoting a Hot VM to Archived (0 = disabled)")
	fs.StringVar(&pool.ArchiveDir, "archive-dir", "", "directory for cold session archives (default ~/.doro/sessions)")
	fs.BoolVar(&pool.NoArchive, "no-archive", false, "disable disk persistence for cold session archives")
	fs.DurationVar(&pool.ArchiveRetention, "archive-retention", mcpserver.DefaultArchiveRetention, "retention duration for cold session archives (0 = keep indefinitely)")
	fs.StringVar(&pool.Namespace, "namespace", "", "optional explicit namespace for session archive scope isolation (defaults to workspace-set hash)")

	if err := parseFlagsWithLegacyPresetCheck(fs, args, a.stderr(), "mcp", false); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(a.stderr(), "mcp: unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
		switch f.Name {
		case "confine-workdir":
			common.ConfineWorkDirSet = true
		case "compat-legacy-fs":
			common.CompatLegacyFSSet = true
		case "npm-cache-dir":
			common.NPMCacheDirSet = true
			common.NPM.Configured = true
		case "npm-lockfile":
			common.NPMLockfileSet = true
			common.NPM.Configured = true
		case "npm-registry":
			common.NPMRegistrySet = true
			common.NPM.Configured = true
		case "npm-offline":
			common.NPMOfflineSet = true
			common.NPM.Configured = true
		case "npm-auto-fetch":
			common.NPMAutoFetchSet = true
			common.NPM.Configured = true
		case "max-hot-vms":
			pool.MaxHotVMsSet = true
		case "max-sessions":
			pool.MaxSessionsSet = true
		case "idle-ttl":
			pool.IdleTTLSet = true
		case "archive-dir":
			pool.ArchiveDirSet = true
		case "no-archive":
			pool.NoArchiveSet = true
		case "archive-retention":
			pool.ArchiveRetentionSet = true
		case "namespace":
			pool.NamespaceSet = true
		}
	})
	capsFlag.ApplyTo(&common)

	// Validate conflicting CLI flags before applying config file.
	if pool.MaxSessionsSet && common.MaxSessions <= 0 {
		fmt.Fprintf(a.stderr(), "mcp: --max-sessions must be > 0 (got %d; use --max-hot-vms 0 for unlimited)\n", common.MaxSessions)
		return 2
	}
	if pool.MaxHotVMsSet && pool.MaxSessionsSet && pool.MaxHotVMs != common.MaxSessions {
		fmt.Fprintf(a.stderr(), "mcp: conflicting flags --max-hot-vms (%d) and --max-sessions (%d)\n", pool.MaxHotVMs, common.MaxSessions)
		return 2
	}
	if pool.NoArchiveSet && pool.NoArchive && pool.ArchiveDirSet && strings.TrimSpace(pool.ArchiveDir) != "" {
		fmt.Fprintf(a.stderr(), "mcp: conflicting flags --no-archive and --archive-dir\n")
		return 2
	}
	if !pool.MaxHotVMsSet && pool.MaxSessionsSet {
		pool.MaxHotVMs = common.MaxSessions
	}

	// Load explicit `doro mcp --config <path>` (never touches model config / DORO_CONFIG).
	if strings.TrimSpace(pool.ConfigPath) != "" {
		mcpCfg, err := LoadMCPConfigFileForWorkDirs(pool.ConfigPath, common.EffectiveWorkDirs(a.workDir()))
		if err != nil {
			fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
			return 2
		}
		applyMCPConfigFile(mcpCfg, &common, &pool, visited)
	}

	if pool.MaxHotVMs < 0 {
		fmt.Fprintf(a.stderr(), "mcp: --max-hot-vms must be >= 0 (got %d)\n", pool.MaxHotVMs)
		return 2
	}
	if pool.IdleTTL < 0 {
		fmt.Fprintf(a.stderr(), "mcp: --idle-ttl must be >= 0 (got %s)\n", pool.IdleTTL)
		return 2
	}
	if pool.ArchiveRetention < 0 {
		fmt.Fprintf(a.stderr(), "mcp: --archive-retention must be >= 0 (got %s)\n", pool.ArchiveRetention)
		return 2
	}
	// Keep common.MaxSessions non-zero only for legacy CommonFlags.Validate when unlimited (0).
	if pool.MaxHotVMs > 0 {
		common.MaxSessions = pool.MaxHotVMs
	} else {
		common.MaxSessions = mcpserver.DefaultMaxHotVMs
	}

	if err := common.Validate(ModeMCP); err != nil {
		fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if common.ShowConfig {
		eff, resolvedCommon, err := a.effectiveConfigWithResolvedFlags(ctx, ModeMCP, common)
		if err != nil {
			fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
			return 2
		}
		var mount *mcpserver.ModuleMount
		if strings.TrimSpace(resolvedCommon.ModulesDir) != "" {
			mount, err = mcpserver.NewModuleMount(resolvedCommon.ModulesDir)
			if err != nil {
				fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
				return 2
			}
			defer mount.Close()
		}
		scope, _, _, err := a.resolveMCPArchiveScopeWithMount(resolvedCommon, pool, mount)
		if err != nil {
			fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
			return 2
		}
		eff.MaxSessions = pool.MaxHotVMs
		eff.ArchiveScope = effectiveArchiveScopeFromHost(scope, pool.NoArchive)
		return a.writeEffectiveConfig(eff)
	}

	// Never touch model config or user-level host_caps in MCP mode; load workspace
	// guardrails and enforce trust mode before starting.
	if err := a.applyWorkspaceConfig(ModeMCP, &common); err != nil {
		fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
		return 2
	}
	resolvedCaps := common.finalizeHostCaps(ModeMCP)
	if err := CheckTrustModeWithMCP(ModeMCP, common.TrustMode, resolvedCaps, common.MCPServers); err != nil {
		fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
		return 2
	}

	mcpSpecs, err := mcpbridge.ParseMCPServerSpecs(common.MCPServers)
	if err != nil {
		fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
		return 2
	}

	protectedCommon := cloneCommonGuardrails(common)
	archiveDir := a.protectMCPPaths(&protectedCommon, pool)
	workDirs := protectedCommon.EffectiveWorkDirs(a.workDir())

	// Keep the shared MCP base registry free of mutable per-window npm state:
	// validate npm upfront and mount a fresh isolated *npmpkg.Bridge per VM via
	// mcpserver.Config.NPMBridgeFactory so named sessions & session.reset() never
	// leak installed packages across windows (while sharing the immutable disk cache).
	if protectedCommon.NPM.Enabled() {
		if !protectedCommon.NPM.Offline && !protectedCommon.TrustMode {
			fmt.Fprintf(a.stderr(), "mcp: %v: online npm acquisition requires --trust-mode\n", ErrTrustModeRequired)
			return 2
		}
		if err := ValidateNPMConfig(protectedCommon.NPM); err != nil {
			fmt.Fprintf(a.stderr(), "mcp: %s\n", redactSecretErrorText(err.Error()))
			return 2
		}
		if lf := strings.TrimSpace(protectedCommon.NPM.Lockfile); lf != "" {
			if err := PinNPMLockfile(&protectedCommon.NPM); err != nil {
				fmt.Fprintf(a.stderr(), "mcp: %s\n", redactSecretErrorText(err.Error()))
				return 1
			}
			if _, _, err := BuildNPMBridge(ctx, protectedCommon.NPM, NPMBridgeBuildOptions{
				Getenv:   a.getenv,
				Scrubber: a.buildSecretScrubberForFlags(protectedCommon),
			}); err != nil {
				fmt.Fprintf(a.stderr(), "mcp: %s\n", redactSecretErrorText(err.Error()))
				return 1
			}
		}
	}

	baseNoNPM := protectedCommon
	baseNoNPM.ExtraSecretEnvVars = effectiveSecretEnvVars(protectedCommon)
	baseNoNPM.NPM = NPMConfig{}
	buildRes, mount, _, err := a.buildModulesWithNPM(ctx, baseNoNPM, nil)
	if err != nil {
		fmt.Fprintf(a.stderr(), "mcp: %s\n", redactSecretErrorText(err.Error()))
		return 1
	}
	defer buildRes.Close()

	scope, _, common, err := a.resolveMCPArchiveScopeWithMount(protectedCommon, pool, mount)
	if err != nil {
		fmt.Fprintf(a.stderr(), "mcp: %v\n", err)
		return 2
	}

	var modulesReg mode.ModuleRegistry
	if buildRes.Registry != nil {
		modulesReg = buildRes.Registry
	}

	mcpNames := make([]string, 0, len(mcpSpecs))
	for _, spec := range mcpSpecs {
		mcpNames = append(mcpNames, spec.Name)
	}

	debugRec := a.openDebugRecorder(ModeMCP, common, common.PrimaryWorkDir(a.workDir()))
	defer debugRec.Close()

	mcpScrubber := a.buildSecretScrubberForFlags(common)
	mcpApproval := a.approvalEngineForFlags(common, nil)
	var npmBridgeFactory func(context.Context, host.VMSpec) (*npmpkg.Bridge, *mode.PackageContext, error)
	var mcpStartupPkgCtx *mode.PackageContext
	if common.NPM.Enabled() {
		npmCfgCopy := common.NPM.Clone()
		if lockRaw := npmCfgCopy.PinnedLockfileRaw; len(lockRaw) > 0 {
			if lf, lErr := npmpkg.ParseLockfile(lockRaw); lErr == nil {
				mcpStartupPkgCtx = BridgePackageContext(lf)
			}
		} else if lfPath := strings.TrimSpace(npmCfgCopy.Lockfile); lfPath != "" {
			if data, rErr := os.ReadFile(lfPath); rErr == nil {
				if lf, lErr := npmpkg.ParseLockfile(data); lErr == nil {
					mcpStartupPkgCtx = BridgePackageContext(lf)
				}
			}
		}
		npmBridgeFactory = func(vmCtx context.Context, _ host.VMSpec) (*npmpkg.Bridge, *mode.PackageContext, error) {
			return BuildNPMBridge(vmCtx, npmCfgCopy, NPMBridgeBuildOptions{
				Getenv:   a.getenv,
				Approval: mcpApproval,
				Scrubber: mcpScrubber,
			})
		}
	}

	boundary := scope.Boundary
	srv, err := mcpserver.New(mcpserver.Config{
		Version:                 a.version(),
		TrustMode:               common.TrustMode,
		HostCaps:                resolvedCaps,
		BootstrapScripts:        buildRes.BootstrapScripts,
		MisuseHints:             buildRes.MisuseHints,
		UnavailableCapabilities: buildRes.UnavailableCapabilities,
		MCPServerNames:          mcpNames,
		MCPServerIdentities:     scope.Boundary.MCPServers,
		ModulesDir:              common.ModulesDir,
		Modules:                 modulesReg,
		HasLocalModules:         strings.TrimSpace(common.ModulesDir) != "",
		WorkDirs:                workDirs,
		ConfineWorkDir:          common.ConfineWorkDir,
		Guardrails:              common.Guardrails,
		Namespace:               pool.Namespace,
		ArchiveBoundary:         &boundary,
		MaxHotVMs:               pool.MaxHotVMs,
		UnlimitedHotVMs:         pool.MaxHotVMs == 0,
		IdleTTL:                 pool.IdleTTL,
		DisableIdleTTL:          pool.IdleTTL == 0,
		ArchiveDir:              archiveDir,
		DisableArchive:          pool.NoArchive,
		ArchiveRetention:        pool.ArchiveRetention,
		ArchiveNoExpiration:     pool.ArchiveRetention == 0,
		Timeout:                 common.Timeout,
		NoTimeout:               common.Timeout == 0,
		MaxResultBytes:          common.MaxResultBytes,
		MaxLogBytes:             common.MaxLogBytes,
		MaxSummaryBytes:         common.MaxSummaryBytes,
		InputLimits:             mode.InputLimits{MaxBytes: defaultCLIInputMaxBytes, MaxDepth: defaultCLIInputMaxDepth},
		Secrets:                 mcpScrubber,
		Approval:                mcpApproval,
		NPMBridgeFactory:        npmBridgeFactory,
		NPMPackageContext:       mcpStartupPkgCtx,
		NPMBoundaryDigest:       NPMBoundaryDigest(common.NPM, a.getenv),
		CompatLegacyFS:          common.CompatLegacyFS,
		DebugRecorder:           debugRec,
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

func (a *App) buildModules(ctx context.Context, common CommonFlags, secretValues ...string) (*hostcap.BuildResult, error) {
	res, _, err := a.buildModulesAndMount(ctx, common, nil, secretValues...)
	return res, err
}

type npmBuildAttachment struct {
	bridge *npmpkg.Bridge
	pkgCtx *mode.PackageContext
}

// The build owns the startup mount. ACP borrows it to rebuild workspace rules
// for each VM without resolving --modules-dir again.
func (a *App) buildModulesAndMount(ctx context.Context, common CommonFlags, hook func(*hostcap.ApplyOptions), secretValues ...string) (build *hostcap.BuildResult, shared *mcpserver.ModuleMount, err error) {
	build, shared, _, err = a.buildModulesWithNPM(ctx, common, hook, secretValues...)
	return build, shared, err
}

func (a *App) buildModulesWithNPM(ctx context.Context, common CommonFlags, hook func(*hostcap.ApplyOptions), secretValues ...string) (build *hostcap.BuildResult, shared *mcpserver.ModuleMount, npmAtt npmBuildAttachment, err error) {
	mcpSpecs, err := mcpbridge.ParseMCPServerSpecs(common.MCPServers)
	if err != nil {
		return nil, nil, npmBuildAttachment{}, err
	}
	if len(mcpSpecs) > 0 && !common.TrustMode {
		return nil, nil, npmBuildAttachment{}, fmt.Errorf("%w: --mcp-server requires --trust-mode because downstream MCP tools run without isolation or approval (#17)", ErrTrustModeRequired)
	}
	if common.NPM.Enabled() && !common.NPM.Offline && !common.TrustMode {
		return nil, nil, npmBuildAttachment{}, fmt.Errorf("%w: online npm acquisition requires --trust-mode (or pass --npm-offline with --npm-lockfile for offline replay)", ErrTrustModeRequired)
	}

	if err := common.HostCaps.Validate(); err != nil {
		return nil, nil, npmBuildAttachment{}, err
	}
	caps := common.HostCaps.Normalize()

	var mount *mcpserver.ModuleMount
	if strings.TrimSpace(common.ModulesDir) != "" {
		mount, err = mcpserver.NewModuleMount(common.ModulesDir)
		if err != nil {
			return nil, nil, npmBuildAttachment{}, err
		}
		defer func() {
			if build == nil {
				_ = mount.Close()
			} else {
				build.PrependCleanup(mount.Close)
			}
		}()
	}

	applyOpts := a.applyOptionsForFlags(common, secretValues)
	if hook != nil {
		hook(&applyOpts)
	}
	loader, err := mount.Loader(applyOpts.WorkDirs, applyOpts.PathGuard)
	if err != nil {
		return nil, nil, npmBuildAttachment{}, err
	}

	var npmBridge *npmpkg.Bridge
	var npmPkgCtx *mode.PackageContext
	if common.NPM.Enabled() {
		npmScrubber := a.buildSecretScrubberForFlags(common, secretValues...)
		if applyOpts.WindowState != nil && applyOpts.WindowState.Vault() != nil && applyOpts.WindowState.Vault().Scrubber() != nil {
			npmScrubber = applyOpts.WindowState.Vault().Scrubber()
		}
		npmBridge, npmPkgCtx, err = BuildNPMBridge(ctx, common.NPM, NPMBridgeBuildOptions{
			Getenv:   a.getenv,
			Approval: applyOpts.Approval,
			Scrubber: npmScrubber,
		})
		if err != nil {
			return nil, nil, npmBuildAttachment{}, err
		}
	}

	composedLoader := ComposeSourceLoader(loader, npmBridge)
	res, err := hostcap.Build(ctx, caps, applyOpts, composedLoader)
	if err != nil {
		return nil, nil, npmBuildAttachment{}, err
	}

	if npmBridge != nil {
		reg := res.EnsureRegistry(composedLoader)
		if err := npmpkg.RegisterNPMModule(reg, npmBridge); err != nil {
			_ = res.Close()
			return nil, nil, npmBuildAttachment{}, err
		}
		res.RefreshModules()
	}

	if len(common.CLI) > 0 {
		if err := addCLIMetadata(res.Static, common, a.buildSecretScrubberForFlags(common, secretValues...)); err != nil {
			_ = res.Close()
			return nil, nil, npmBuildAttachment{}, err
		}
	}
	if len(mcpSpecs) > 0 {
		scrubber := a.buildSecretScrubberForFlags(common, secretValues...)
		extraSecretVars := effectiveSecretEnvVars(common)
		mcpChildEnv := func(base []string) []string {
			return ChildEnv(secrets.CleanSubprocessEnv(base, scrubber, extraSecretVars))
		}
		bridge, err := mcpbridge.ConnectMCPBridgeWithOptions(ctx, mcpSpecs, mcpbridge.MCPBridgeOptions{
			ChildEnv: mcpChildEnv,
			Secrets:  scrubber,
			Approval: applyOpts.Approval,
		})
		if err != nil {
			_ = res.Close()
			return nil, nil, npmBuildAttachment{}, err
		}
		reg := res.EnsureRegistry(composedLoader)
		if err := bridge.Register(reg); err != nil {
			_ = bridge.Close()
			_ = res.Close()
			return nil, nil, npmBuildAttachment{}, err
		}
		res.AddCleanup(bridge.Close)
		if err := applyMCPHints(reg, common.MCPHints, scrubber); err != nil {
			_ = res.Close()
			return nil, nil, npmBuildAttachment{}, err
		}
		res.RefreshModules()
	}

	if len(a.ExtraNativeModules) > 0 {
		reg := res.EnsureRegistry(composedLoader)
		for _, mod := range a.ExtraNativeModules {
			if hostcap.IsReservedInternalModule(mod.Name) {
				_ = res.Close()
				return nil, nil, npmBuildAttachment{}, fmt.Errorf("%w: %q is reserved for internal host bindings", mode.ErrInvalidModuleName, strings.TrimSpace(mod.Name))
			}
			if err := reg.RegisterModule(mod); err != nil {
				_ = res.Close()
				return nil, nil, npmBuildAttachment{}, err
			}
		}
		res.RefreshModules()
	}

	return res, mount, npmBuildAttachment{bridge: npmBridge, pkgCtx: npmPkgCtx}, nil
}

func forwardInterrupts(override <-chan struct{}, bufSize int) (<-chan struct{}, func()) {
	if override != nil {
		return override, func() {}
	}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt)

	fwd := make(chan struct{}, bufSize)
	doneFwd := make(chan struct{})
	go func() {
		for {
			select {
			case <-sigCh:
				select {
				case fwd <- struct{}{}:
				default:
				}
			case <-doneFwd:
				return
			}
		}
	}()
	return fwd, func() {
		signal.Stop(sigCh)
		close(doneFwd)
	}
}

func (a *App) openDebugRecorder(m Mode, common CommonFlags, workDir string) *debuglog.Recorder {
	if !debuglog.Enabled {
		return nil
	}
	wd := strings.TrimSpace(workDir)
	if wd == "" {
		wd = strings.TrimSpace(common.WorkDir)
	}
	if wd == "" {
		wd = a.workDir()
	}
	return debuglog.OpenFromEnv(a.getenv, debuglog.Meta{
		Mode:     string(m),
		Version:  a.version(),
		WorkDir:  wd,
		HostCaps: common.HostCaps.Names(),
	}, a.stderr())
}

func executionFromModeResult(code string, inputs map[string]any, duration time.Duration, res mode.Result, runErr error, interrupted bool) debuglog.Execution {
	ev := debuglog.Execution{
		SessionID:               res.SessionID,
		SessionClosed:           res.SessionClosed,
		Interrupted:             interrupted,
		Code:                    code,
		Inputs:                  inputs,
		Duration:                duration,
		Status:                  string(res.Status),
		IsError:                 runErr != nil,
		HasResult:               res.HasResult,
		Result:                  res.Value,
		IsNull:                  res.IsNull,
		IsUndefined:             res.IsUndefined,
		Preview:                 res.Preview,
		Truncated:               res.Truncated,
		LogsCount:               len(res.Logs),
		LogsTruncated:           res.LogsTruncated,
		LogsDropped:             res.LogsDropped,
		BackgroundLogsCount:     len(res.BackgroundLogs),
		BackgroundLogsTruncated: res.BackgroundLogsTruncated,
		BackgroundLogsDropped:   res.BackgroundLogsDropped,
	}
	if res.Error != nil {
		ev.ErrorStatus = string(res.Error.Status)
		ev.ErrorMessage = res.Error.Message
		ev.ErrorFilename = res.Error.Filename
		ev.ErrorLine = res.Error.Line
		ev.ErrorColumn = res.Error.Column
	} else if runErr != nil {
		ev.ErrorMessage = runErr.Error()
	}
	return ev
}

const (
	// defaultCLIInputMaxBytes gives CLI sessions enough cross-boundary headroom
	// for widened preset ceilings (32 MiB fs.read, 2x32 MiB exec stdout+stderr,
	// 16 MiB downstream MCP results, plus map/struct envelope overhead) while
	// keeping exit preview budgets (MaxResultBytes / MaxLogBytes) decoupled.
	defaultCLIInputMaxBytes = 68 * 1024 * 1024
	defaultCLIInputMaxDepth = 128
)

func (a *App) buildSecretScrubber(secretValues ...string) *secrets.SecretScrubber {
	scrubber := secrets.NewSecretScrubberFromEnv(os.Environ(), secretValues...)
	for _, val := range secretValues {
		scrubber.RegisterValue(val)
	}
	if a != nil && a.Getenv != nil {
		for _, k := range secrets.DefaultSecretEnvVars {
			if v := a.Getenv(k); v != "" {
				scrubber.RegisterValue(v)
			}
		}
	}
	return scrubber
}

// buildSecretScrubberForFlags builds a scrubber populated with reserved model
// keys, explicit secretValues, detected developer secrets, --secret-env
// variables, and configured private npm registry auth_token_env variables
// (without mutating any shared global scrubber).
func (a *App) buildSecretScrubberForFlags(common CommonFlags, secretValues ...string) *secrets.SecretScrubber {
	scrubber := a.buildSecretScrubber(secretValues...)
	extraVars := effectiveSecretEnvVars(common)
	for _, entry := range os.Environ() {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || v == "" {
			continue
		}
		if secrets.ClassifyEnvVar(k, v, extraVars) != secrets.ClassNone {
			scrubber.RegisterValue(v)
		}
	}
	if a != nil && a.Getenv != nil {
		for _, k := range extraVars {
			if name := strings.TrimSpace(k); name != "" {
				if v := a.Getenv(name); v != "" {
					scrubber.RegisterValue(v)
				}
			}
		}
	}
	return scrubber
}

func (a *App) buildModeOptions(common CommonFlags, buildRes *hostcap.BuildResult, secretValues ...string) mode.Options {
	return a.buildModeOptionsWithNPM(common, buildRes, npmBuildAttachment{}, secretValues...)
}

func (a *App) buildModeOptionsWithNPM(common CommonFlags, buildRes *hostcap.BuildResult, npmAtt npmBuildAttachment, secretValues ...string) mode.Options {
	baseScrubber := a.buildSecretScrubberForFlags(common, secretValues...)
	scrubber := baseScrubber
	if buildRes != nil && buildRes.WindowState != nil {
		if vault := buildRes.WindowState.Vault(); vault != nil && vault.Scrubber() != nil {
			winScrubber := vault.Scrubber()
			winScrubber.CopyFrom(baseScrubber)
			scrubber = winScrubber
		}
	}
	opts := mode.Options{
		InputLimits:           mode.InputLimits{MaxBytes: defaultCLIInputMaxBytes, MaxDepth: defaultCLIInputMaxDepth},
		MaxResultBytes:        common.MaxResultBytes,
		MaxLogBytes:           common.MaxLogBytes,
		MaxBackgroundLogBytes: common.MaxLogBytes,
		Redact:                scrubber.RedactOverlapping,
		RedactPreviewEdge:     scrubber.RedactPreviewEdge,
	}
	opts = ApplyNPMModeOptions(opts, npmAtt.bridge, npmAtt.pkgCtx)
	return buildRes.ApplyModeOptions(opts)
}

// bootstrapModeSession silently executes preset convenience-global bootstrap
// scripts on a freshly created *mode.Session without incrementing turn_seq or
// binding _ / _<n> / _error. Centralized here so all CLI frontends share one
// silent bootstrap point.
func bootstrapModeSession(ctx context.Context, sess *mode.Session, scripts []string) (mode.Result, error) {
	if sess == nil || sess.Closed() || len(scripts) == 0 {
		return mode.Result{}, nil
	}
	for _, script := range scripts {
		if strings.TrimSpace(script) == "" {
			continue
		}
		if res, err := sess.Submit(ctx, mode.Request{Code: script, Internal: true}); err != nil {
			return res, err
		}
	}
	return mode.Result{}, nil
}

// makeBootstrapSessionHook wraps bootstrapModeSession as a window.Config.OnSessionReady hook.
func makeBootstrapSessionHook(scripts []string) func(context.Context, *mode.Session) error {
	if len(scripts) == 0 {
		return nil
	}
	copied := append([]string(nil), scripts...)
	return func(readyCtx context.Context, sess *mode.Session) error {
		_, err := bootstrapModeSession(readyCtx, sess, copied)
		return err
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

func runSmoke(stdout io.Writer) error {
	sess, err := mode.New(mode.Options{})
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
		Code:    "const failures = inputs.rows.filter(row => !row.ok)\nfailures.length",
		Inputs:  inputs,
		Timeout: 5 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("turn 1: %w", err)
	}

	r2, err := sess.Submit(ctx, mode.Request{
		Code:    "failures.map(row => row.name)",
		Timeout: 5 * time.Second,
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

// modelRunFlags holds the shared model, protocol, effort, and per-turn budget
// flags accepted by both `doro` (interactive/prompt) and `doro acp`.
type modelRunFlags struct {
	model           string
	baseURL         string
	protocol        string
	effort          string
	contextWindow   int
	maxTokens       int
	maxSteps        int
	maxToolCalls    int
	maxDuration     time.Duration
	maxTokensBudget int64
}

func (f *modelRunFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.model, "model", "", "override model name")
	fs.StringVar(&f.baseURL, "base-url", "", "override model API base URL")
	fs.StringVar(&f.protocol, "protocol", "", "override model API protocol (anthropic | openai | openai-responses | auto)")
	fs.StringVar(&f.effort, "effort", "", "override reasoning effort (default | off | minimal | low | medium | high | xhigh)")
	fs.IntVar(&f.contextWindow, "context-window", 0, "override model context window in tokens")
	fs.IntVar(&f.maxTokens, "max-tokens", 0, "optional per-step max output tokens")
	fs.IntVar(&f.maxSteps, "max-steps", DefaultAgentMaxSteps, "maximum model/tool steps per turn (0 = unlimited)")
	fs.IntVar(&f.maxToolCalls, "max-tool-calls", 0, "optional maximum tool calls per turn (0 = unlimited)")
	fs.DurationVar(&f.maxDuration, "max-duration", 0, "optional maximum wall-clock duration per turn (0 = unlimited)")
	fs.Int64Var(&f.maxTokensBudget, "max-tokens-budget", 0, "optional maximum cumulative token budget per turn (0 = unlimited)")
}

func (f *modelRunFlags) validate() (llm.ReasoningEffort, error) {
	if f.maxTokens < 0 {
		return "", fmt.Errorf("--max-tokens must be >= 0 (got %d)", f.maxTokens)
	}
	if f.contextWindow < 0 {
		return "", fmt.Errorf("--context-window must be >= 0 (got %d)", f.contextWindow)
	}
	parsedEffort, err := llm.ParseReasoningEffort(f.effort)
	if err != nil {
		return "", err
	}
	if f.maxSteps < 0 {
		return "", fmt.Errorf("--max-steps must be >= 0 (got %d)", f.maxSteps)
	}
	if f.maxToolCalls < 0 {
		return "", fmt.Errorf("--max-tool-calls must be >= 0 (got %d)", f.maxToolCalls)
	}
	if f.maxDuration < 0 {
		return "", fmt.Errorf("--max-duration must be >= 0 (got %s)", f.maxDuration)
	}
	if f.maxTokensBudget < 0 {
		return "", fmt.Errorf("--max-tokens-budget must be >= 0 (got %d)", f.maxTokensBudget)
	}
	return parsedEffort, nil
}

func (f *modelRunFlags) modelConfigOptions(common CommonFlags, explicitCLIWD, effectiveWD string, getenv func(string) string, parsedEffort llm.ReasoningEffort, skipEffortValidation bool) ModelConfigOptions {
	return ModelConfigOptions{
		ConfigPath:           common.ConfigPath,
		WorkDir:              explicitCLIWD,
		WorkDirs:             common.EffectiveWorkDirs(""),
		FallbackWorkDir:      effectiveWD,
		Getenv:               getenv,
		Protocol:             f.protocol,
		BaseURL:              f.baseURL,
		Model:                f.model,
		MaxTokens:            f.maxTokens,
		Effort:               string(parsedEffort),
		ContextWindow:        f.contextWindow,
		SkipEffortValidation: skipEffortValidation,
	}
}

func (f *modelRunFlags) fallbackInjectedModelConfig(getenv func(string) string, parsedEffort llm.ReasoningEffort) (ModelConfig, error) {
	var cfg ModelConfig
	if envErr := applyEnvModelConfig(&cfg, getenv, strings.ToLower(strings.TrimSpace(f.protocol))); envErr != nil {
		return ModelConfig{}, envErr
	}
	if v := strings.ToLower(strings.TrimSpace(f.protocol)); v != "" {
		cfg.Protocol = v
		cfg.Provider = v
	}
	if v := strings.TrimSpace(f.model); v != "" {
		cfg.Model = v
	}
	if v := strings.TrimSpace(f.baseURL); v != "" {
		cfg.BaseURL = v
	}
	if f.maxTokens > 0 {
		cfg.MaxTokens = f.maxTokens
		cfg.CLIMaxTokens = f.maxTokens
	}
	if parsedEffort != "" {
		cfg.Effort = parsedEffort
		cfg.CLIEffort = parsedEffort
	}
	if f.contextWindow > 0 {
		cfg.ContextWindow = f.contextWindow
		cfg.CLIContextWindow = f.contextWindow
	}
	return cfg, nil
}
