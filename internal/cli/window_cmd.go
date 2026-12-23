package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/internal/tui"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

type interactiveWindowOptions struct {
	Mode          Mode
	Common        CommonFlags
	Effective     EffectiveConfig
	HasModel      bool
	ModelConfig   ModelConfig
	Confirm       bool
	HistoryPath   string
	SystemExtra   string
	MaxSteps      int
	MaxToolCalls  int
	ToolTimeout   time.Duration
	ForcePrompt   bool
	InterruptCh   <-chan struct{}
	DebugRecorder *debuglog.Recorder
}

// runInteractiveWindow runs the unified IPython-style scrolling terminal window
// shared by `doro` (both with configured model and pure REPL) and `doro repl`.
func (a *App) runInteractiveWindow(ctx context.Context, opts interactiveWindowOptions) int {
	var (
		client         llm.Client
		modelName      string
		allowedModels  []string
		maxTokens      int
		initialHistory []llm.Message
		secretValues   []string
	)

	if opts.HasModel {
		if strings.TrimSpace(opts.ModelConfig.APIKey) != "" {
			secretValues = append(secretValues, opts.ModelConfig.APIKey)
		}
		client = a.LLMClient
		modelName = strings.TrimSpace(opts.ModelConfig.Model)
		allowedModels = opts.ModelConfig.AllowedModels()
		maxTokens = opts.ModelConfig.MaxTokens

		if client == nil {
			llmCfg := opts.ModelConfig.ToLLMConfig()
			c, err := llm.NewClient(llmCfg)
			if err != nil {
				fmt.Fprintf(a.stderr(), "doro: %v\n", err)
				return ExitSyntaxError
			}
			client = c
			modelName = llmCfg.Model
			maxTokens = llmCfg.MaxTokens
		}
		if modelName == "" && len(allowedModels) > 0 {
			modelName = allowedModels[0]
		}
		if modelName == "" {
			modelName = "injected"
		}
		if len(allowedModels) == 0 {
			allowedModels = []string{modelName}
		}

		if opts.HistoryPath != "" {
			loaded, err := loadHistoryFile(opts.HistoryPath)
			if err != nil {
				fmt.Fprintf(a.stderr(), "doro: load --history %q: %v\n", opts.HistoryPath, err)
				return ExitSyntaxError
			}
			initialHistory = loaded
		}
	}

	hasCoding := hasCodingPreset(opts.Effective.Presets)
	var saveFunc func(context.Context, string, []byte) (string, error)
	if hasCoding && opts.Common.TrustMode {
		workDirs := opts.Common.EffectiveWorkDirs(a.workDir())
		guard, err := preset.NewPathGuard(workDirs, opts.Common.ConfineWorkDir, opts.Common.Guardrails)
		if err != nil {
			fmt.Fprintf(a.stderr(), "doro: init path guard: %v\n", err)
			return ExitRuntimeError
		}
		saveFunc = window.PathGuardedSaveFileFunc(guard)
	}

	sessionKey := host.SessionKey{Namespace: "tui", Name: "main"}
	bridge := window.NewHostBridgeWithConfig(window.HostBridgeConfig{
		Key:        sessionKey,
		HumanActor: "user",
		BuildModeOptions: func(vmCtx context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
			genCommon := opts.Common
			if strings.TrimSpace(spec.CWD) != "" && len(genCommon.WorkDirs) == 0 && strings.TrimSpace(genCommon.WorkDir) == "" {
				genCommon.WorkDir = spec.CWD
			}
			buildRes, err := a.buildModules(vmCtx, genCommon, secretValues...)
			if err != nil {
				return mode.Options{}, nil, err
			}
			mOpts := buildModeOptions(genCommon, buildRes.Registry)
			return mOpts, buildRes.Close, nil
		},
	})

	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
		DefaultCWD:    opts.Effective.WorkDir,
	})
	if err != nil {
		fmt.Fprintf(a.stderr(), "doro: init host manager: %v\n", err)
		return ExitRuntimeError
	}
	defer func() { _ = mgr.Close() }()

	if _, err := mgr.Acquire(ctx, sessionKey, host.AcquireOptions{CWD: opts.Effective.WorkDir}); err != nil {
		fmt.Fprintf(a.stderr(), "doro: acquire window session: %v\n", err)
		return ExitRuntimeError
	}

	// Bootstrap coding globals (`$`, `cd`, `pwd`, `glob`, `process`) on the initial VM
	// and on any subsequent VM generation created by reset/HardInterrupt.
	var bootstrapCodingMu sync.Mutex
	var lastCodingSess *mode.Session
	ensureCodingGlobals := func(sess *mode.Session) error {
		if !hasCoding || sess == nil || sess.Closed() {
			return nil
		}
		bootstrapCodingMu.Lock()
		defer bootstrapCodingMu.Unlock()
		if lastCodingSess == sess {
			return nil
		}
		if _, err := sess.Submit(ctx, mode.Request{Code: preset.CodingGlobalsBootstrapJS}); err != nil {
			return err
		}
		lastCodingSess = sess
		return nil
	}
	if err := ensureCodingGlobals(bridge.CurrentSession()); err != nil {
		fmt.Fprintf(a.stderr(), "doro: bootstrap coding globals: %v\n", err)
		return ExitRuntimeError
	}

	lookupEnv := func(key string) (string, bool) {
		val := a.getenv(key)
		return val, val != ""
	}
	interactive := tui.IsInteractiveIO(a.stdin(), a.stdout())
	noColor := tui.NoColorEnabled(lookupEnv)
	plain := !interactive
	color := !plain && !noColor

	// Single shared *tui.Renderer passed to BOTH *window.Window and *tui.TUI so
	// `session.set({ fold, result_fold, agent_code_fold, color })` updates both
	// terminal scrollback and Agent context identically.
	sharedRenderer := tui.NewRenderer(a.stdout(), tui.RenderConfig{
		Color:      color,
		HumanActor: "user",
	})

	var ui *tui.TUI
	userAsker := window.TUIUserAskerWithRequest(func(askCtx context.Context, req window.UserAskRequest) (string, error) {
		if ui == nil {
			return "", window.ErrUnattended
		}
		return ui.PromptAskFrom(askCtx, req.FromActor, req.FloorDepth, req.Question, req.Secret)
	})

	var doroCfg *window.DoroConfig
	if opts.HasModel && client != nil {
		decider := a.PermissionDecider
		if decider == nil && opts.Confirm {
			decider = agent.PermissionDeciderFunc(func(pCtx context.Context, req agent.PermissionRequest) (agent.PermissionReply, error) {
				if ui == nil || (!interactive && !opts.ForcePrompt) {
					return agent.PermissionReply{
						Decision: agent.PermissionDeny,
						Reason:   "non-interactive window cannot prompt for y/n confirmation",
					}, nil
				}
				question := fmt.Sprintf("Allow run_code? [y/N]\n%s", strings.TrimSpace(req.Code))
				ans, err := ui.PromptAskFrom(pCtx, "doro", 1, question, false)
				if err != nil {
					if errors.Is(err, tui.ErrInterrupted) || errors.Is(err, context.Canceled) {
						return agent.PermissionReply{Decision: agent.PermissionDeny, Reason: "interrupted"}, err
					}
					return agent.PermissionReply{Decision: agent.PermissionDeny, Reason: err.Error()}, nil
				}
				ans = strings.ToLower(strings.TrimSpace(ans))
				if ans == "y" || ans == "yes" {
					return agent.PermissionReply{Decision: agent.PermissionAllow, Reason: "approved-once"}, nil
				}
				return agent.PermissionReply{Decision: agent.PermissionDeny, Reason: "denied by user"}, nil
			})
		}

		systemPrompt := buildAgentSystemPrompt(opts.Effective, opts.SystemExtra)
		doroCfg = &window.DoroConfig{
			Name:               "doro",
			Client:             client,
			Model:              modelName,
			AllowedModels:      allowedModels,
			System:             systemPrompt,
			InitialHistory:     initialHistory,
			MaxTokens:          maxTokens,
			MaxSteps:           opts.MaxSteps,
			MaxToolCalls:       opts.MaxToolCalls,
			ToolTimeout:        opts.ToolTimeout,
			DisableToolTimeout: opts.ToolTimeout == 0,
			PermissionDecider:  decider,
		}
	}

	ctrl := mgr.SessionControl(sessionKey)
	win, err := window.New(window.Config{
		HumanActor:         "user",
		UserAsker:          userAsker,
		Agent:              doroCfg,
		Renderer:           sharedRenderer,
		WorkDir:            opts.Effective.WorkDir,
		Presets:            opts.Effective.Presets,
		Capabilities:       opts.Effective.RegisteredModules,
		RegisteredModules:  opts.Effective.RegisteredModules,
		TrustMode:          opts.Common.TrustMode,
		HostBridge:         bridge,
		HostSessionControl: ctrl,
		SaveFileFunc:       saveFunc,
	})
	if err != nil {
		fmt.Fprintf(a.stderr(), "doro: init window: %v\n", err)
		return ExitRuntimeError
	}
	defer func() { _ = win.Close() }()

	// Wrap win so coding globals re-bootstrap after reset/HardInterrupt and
	// debuglog records completed executions without ever logging API keys.
	backend := &cliWindowBackend{
		win:                 win,
		ensureCodingGlobals: ensureCodingGlobals,
		turnTimeout:         opts.Common.Timeout,
		applyHumanTimeout:   opts.Mode == ModeREPL && opts.Common.Timeout > 0,
		debugRec:            opts.DebugRecorder,
	}

	showPrompt := interactive || opts.ForcePrompt
	tuiCfg := tui.Config{
		Backend:     backend,
		Actor:       "user",
		Stdin:       a.stdin(),
		Stdout:      a.stdout(),
		Stderr:      a.stderr(),
		InterruptCh: opts.InterruptCh,
		PlainMode:   plain,
		ShowPrompt:  &showPrompt,
		LookupEnv:   lookupEnv,
		Renderer:    sharedRenderer,
	}
	ui = tui.New(tuiCfg)
	defer func() { _ = ui.Close() }()

	runErr := ui.Run(ctx)

	if opts.HasModel && opts.HistoryPath != "" && win.Doro() != nil {
		if saveErr := saveHistoryFile(opts.HistoryPath, win.Doro().History()); saveErr != nil {
			fmt.Fprintf(a.stderr(), "doro: save --history %q: %v\n", opts.HistoryPath, saveErr)
			return ExitRuntimeError
		}
	}

	if runErr != nil {
		fmt.Fprintf(a.stderr(), "doro: %v\n", runErr)
		return ExitRuntimeError
	}
	if ui.Exited() {
		return ui.LastExitCode()
	}
	return ExitOK
}

type cliWindowBackend struct {
	win                 *window.Window
	ensureCodingGlobals func(*mode.Session) error
	turnTimeout         time.Duration
	applyHumanTimeout   bool
	debugRec            *debuglog.Recorder
}

func (b *cliWindowBackend) Submit(ctx context.Context, req tui.SubmitRequest, emit func(tui.WindowEvent) error) (tui.SubmitOutcome, error) {
	if s := b.win.Session(); s != nil && !s.Closed() {
		if err := b.ensureCodingGlobals(s); err != nil {
			return tui.SubmitOutcome{}, err
		}
	}

	submitCtx := ctx
	var cancel context.CancelFunc
	if b.applyHumanTimeout && b.turnTimeout > 0 {
		submitCtx, cancel = context.WithTimeout(ctx, b.turnTimeout)
		defer cancel()
	}

	var start time.Time
	if debuglog.Enabled && b.debugRec != nil {
		start = time.Now()
	}

	wrappedEmit := emit
	if debuglog.Enabled && b.debugRec != nil {
		wrappedEmit = func(ev tui.WindowEvent) error {
			if ev.Type == tui.EventToolCallResult && ev.ToolResult != nil {
				tr := ev.ToolResult
				sessID := ""
				if s := b.win.Session(); s != nil {
					sessID = s.ID()
				}
				rec := debuglog.Execution{
					SessionID:               sessID,
					SessionClosed:           tr.SessionClosed,
					Interrupted:             tr.Status == string(mode.StatusCanceled) || tr.Status == string(mode.StatusInterrupted),
					Code:                    ev.SourceCode,
					Duration:                time.Since(start),
					Status:                  tr.Status,
					IsError:                 tr.IsError,
					HasResult:               tr.HasResult,
					Result:                  tr.Result,
					IsNull:                  tr.IsNull,
					IsUndefined:             tr.IsUndefined,
					Preview:                 tr.Preview,
					Truncated:               tr.Truncated,
					LogsCount:               len(tr.Logs),
					LogsTruncated:           tr.LogsTruncated,
					LogsDropped:             tr.LogsDropped,
					BackgroundLogsCount:     0,
					BackgroundLogsTruncated: false,
					BackgroundLogsDropped:   0,
				}
				if tr.Error != nil {
					rec.ErrorStatus = tr.Error.Status
					rec.ErrorMessage = tr.Error.Message
					rec.ErrorFilename = tr.Error.Filename
					rec.ErrorLine = tr.Error.Line
					rec.ErrorColumn = tr.Error.Column
				}
				b.debugRec.Record(rec)
			}
			if emit != nil {
				return emit(ev)
			}
			return nil
		}
	}

	out, err := b.win.Submit(submitCtx, req, wrappedEmit)
	// Ensure newly created VM (after reset or HardInterrupt rebuild) gets coding globals.
	if s := b.win.Session(); s != nil && !s.Closed() {
		_ = b.ensureCodingGlobals(s)
	}
	return out, err
}

func (b *cliWindowBackend) HardInterrupt() error {
	return b.win.HardInterrupt()
}

// buildPrintModeWindowRunner creates a *window.Window wired for unattended
// `doro -p` / `doro -p --json` so `session`/`user` are mounted identically to
// TUI and ACP, and `user.ask()` emits a structured ask_prompt NDJSON event
// (in `--json` mode) before throwing a catchable ErrUnattended error.
func buildPrintModeWindowRunner(
	ctx context.Context,
	modeOpts mode.Options,
	eff EffectiveConfig,
	jsonMode bool,
	emitJSON func(any) error,
	debugRec *debuglog.Recorder,
) (*window.Window, *printModeWindowRunner, error) {
	var asker window.UserAsker = window.UnattendedUserAsker("-p")
	if jsonMode && emitJSON != nil {
		asker = window.JSONEventUserAsker(func(ev tui.WindowEvent) error {
			return emitJSON(ev)
		}, nil)
	}

	win, err := window.New(window.Config{
		HumanActor:        "user",
		UserAsker:         asker,
		ModeOptions:       modeOpts,
		WorkDir:           eff.WorkDir,
		Presets:           eff.Presets,
		Capabilities:      eff.RegisteredModules,
		RegisteredModules: eff.RegisteredModules,
		TrustMode:         eff.TrustMode,
	})
	if err != nil {
		return nil, nil, err
	}
	if hasCodingPreset(eff.Presets) && win.Session() != nil {
		if _, err := win.Session().Submit(ctx, mode.Request{Code: preset.CodingGlobalsBootstrapJS}); err != nil {
			_ = win.Close()
			return nil, nil, fmt.Errorf("bootstrap coding globals: %w", err)
		}
	}
	return win, &printModeWindowRunner{win: win, debugRec: debugRec}, nil
}

type printModeWindowRunner struct {
	win      *window.Window
	debugRec *debuglog.Recorder
}

func (r *printModeWindowRunner) Closed() bool {
	return r.win == nil || r.win.Closed() || r.win.Session() == nil || r.win.Session().Closed()
}

func (r *printModeWindowRunner) Close() error {
	if r.win != nil {
		return r.win.Close()
	}
	return nil
}

func (r *printModeWindowRunner) Execute(ctx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
	var start time.Time
	if debuglog.Enabled && r.debugRec != nil {
		start = time.Now()
	}
	sess := r.win.Session()
	if sess == nil || sess.Closed() {
		return agent.ExecResult{
			Status:            agent.StatusCapabilityMissing,
			SessionClosed:     true,
			CapabilityMissing: true,
			Error: &agent.ToolError{
				Status:  agent.StatusCapabilityMissing,
				Code:    "no_session",
				Message: "no runtime window is attached",
			},
		}, agent.ErrCapabilityMissing
	}

	res, err := sess.Submit(ctx, mode.Request{
		Actor:   "doro",
		Code:    req.Code,
		Inputs:  req.Inputs,
		Timeout: req.Timeout,
	})
	out := agent.ExecResult{
		SessionID:               res.SessionID,
		Status:                  string(res.Status),
		HasResult:               res.HasResult,
		Value:                   res.Value,
		Preview:                 res.Preview,
		Truncated:               res.Truncated,
		IsNull:                  res.IsNull,
		IsUndefined:             res.IsUndefined,
		Logs:                    res.Logs,
		LogsTruncated:           res.LogsTruncated,
		LogsDropped:             res.LogsDropped,
		BackgroundLogs:          res.BackgroundLogs,
		BackgroundLogsTruncated: res.BackgroundLogsTruncated,
		BackgroundLogsDropped:   res.BackgroundLogsDropped,
		StatePartial:            res.StatePartial,
		SessionClosed:           res.SessionClosed || sess.Closed(),
	}
	if res.Error != nil {
		out.Error = &agent.ToolError{
			Status:   string(res.Error.Status),
			Message:  res.Error.Message,
			Filename: res.Error.Filename,
			Line:     res.Error.Line,
			Column:   res.Error.Column,
			Stack:    res.Error.Stack,
		}
	} else if err != nil {
		out.Error = &agent.ToolError{
			Status:  out.Status,
			Message: err.Error(),
		}
	}

	if debuglog.Enabled && r.debugRec != nil {
		ev := executionFromModeResult(req.Code, req.Inputs, time.Since(start), res, err,
			out.Status == string(mode.StatusCanceled) || out.Status == string(mode.StatusInterrupted))
		ev.CallID = req.CallID
		ev.Notice = out.Notice
		r.debugRec.Record(ev)
	}
	return out, err
}

func jsonEncoderLine(w io.Writer) func(any) error {
	var mu sync.Mutex
	enc := json.NewEncoder(w)
	return func(v any) error {
		mu.Lock()
		defer mu.Unlock()
		return enc.Encode(v)
	}
}
