package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/internal/window"
	"github.com/klarkxy/doro/mode"
)

const (
	// DefaultAgentMaxSteps is the default per-turn step budget for CLI agent runs.
	DefaultAgentMaxSteps = 32
)

type agentRunOptions struct {
	Mode             Mode
	Prompt           string
	JSON             bool
	OutputPath       string
	OutputSchema     *llm.OutputSchema
	Confirm          bool
	HistoryPath      string
	SystemPrompt     ResolvedSystemPrompt
	SystemExtra      string
	MaxSteps         int
	MaxToolCalls     int
	MaxDuration      time.Duration
	MaxTotalTokens   int64
	ToolTimeout      time.Duration
	ModelConfig      ModelConfig
	Effective        EffectiveConfig
	ModeOptions      mode.Options
	BootstrapScripts []string
	InterruptCh      <-chan struct{}
	DebugRecorder    *debuglog.Recorder
}

func (a *App) defaultRunAgent(ctx context.Context, opts agentRunOptions) int {
	failConfig := func(format string, args ...any) int {
		msg := fmt.Sprintf(format, args...)
		fmt.Fprintf(a.stderr(), "doro: %s\n", msg)
		if opts.JSON {
			emitCLIConfigErrorJSON(a.stdout(), msg)
		}
		return ExitSyntaxError
	}

	client := a.LLMClient
	modelName := strings.TrimSpace(opts.ModelConfig.Model)

	var (
		maxTokens    int
		effort       llm.ReasoningEffort
		historyProto llm.Protocol
		caps         llm.Capabilities
		compat       llm.CompatConfig
	)
	if client == nil {
		llmCfg := opts.ModelConfig.ToLLMConfig()
		c, err := llm.NewClient(llmCfg)
		if err != nil {
			return failConfig("%v", err)
		}
		client = c
		modelName = llmCfg.Model
		maxTokens = llmCfg.MaxTokens
		effort = llmCfg.Effort
		historyProto = llmCfg.ResolvedProtocol()
		caps = llmCfg.Capabilities
		compat = llmCfg.Compat
	} else {
		historyProto = resolveInjectedHistoryProtocol(client, opts.ModelConfig)
		if resolved, err := opts.ModelConfig.ResolveForModelWithClient(modelName, client, true); err != nil {
			return failConfig("%v", err)
		} else {
			maxTokens = resolved.MaxTokens
			effort = resolved.Effort
			caps = resolved.Capabilities
			compat = resolved.Compat
		}
	}

	var (
		rawInitialHistory []llm.Message
		initialHistory    []llm.Message
	)
	if opts.HistoryPath != "" {
		rawLoaded, err := loadHistoryFile(opts.HistoryPath)
		if err != nil {
			return failConfig("load --history %q: %v", opts.HistoryPath, err)
		}
		rawInitialHistory = rawLoaded
		initialHistory = llm.FilterMessagesForProtocol(rawLoaded, historyProto)
	}

	maxSteps := opts.MaxSteps
	if maxSteps < 0 {
		return failConfig("invalid max-steps %d", maxSteps)
	}

	systemPrompt := a.buildAgentSystemPromptWithConfig(opts.Effective, opts.SystemPrompt, opts.SystemExtra)

	// One-shot prompt mode (-p). Interactive `doro` runs via runInteractiveWindow.
	prompt := opts.Prompt
	if strings.TrimSpace(prompt) == "-" {
		raw, readErr := io.ReadAll(a.stdin())
		if readErr != nil {
			return failConfig("read prompt from stdin: %v", readErr)
		}
		prompt = strings.TrimSpace(string(raw))
		if prompt == "" {
			return failConfig("stdin prompt must not be empty")
		}
	}

	var emitJSON func(any) error
	if opts.JSON {
		emitJSON = jsonEncoderLine(a.stdout())
	}

	bootstrapScripts := opts.BootstrapScripts
	if len(bootstrapScripts) == 0 && len(opts.Effective.HostCaps) > 0 {
		if resolvedCaps, err := hostcap.ParseList(opts.Effective.HostCaps); err == nil {
			if script := hostcap.GlobalsBootstrapJS(resolvedCaps, false); script != "" {
				bootstrapScripts = []string{script}
			}
		}
	}
	win, winRunner, err := buildPrintModeWindowRunner(ctx, opts.ModeOptions, opts.Effective, bootstrapScripts, opts.JSON, emitJSON, opts.DebugRecorder)
	if err != nil {
		msg := fmt.Sprintf("create window: %v", err)
		fmt.Fprintf(a.stderr(), "doro: %s\n", msg)
		if opts.JSON {
			emitCLITerminalErrorJSON(a.stdout(), agent.OutcomeStreamError, msg)
		}
		return ExitRuntimeError
	}
	defer func() { _ = win.Close() }()

	decider := a.PermissionDecider
	if decider == nil && opts.Confirm {
		// Non-interactive -p mode never blocks waiting for interactive stdin.
		decider = agent.PermissionDeciderFunc(func(_ context.Context, _ agent.PermissionRequest) (agent.PermissionReply, error) {
			return agent.PermissionReply{
				Decision: agent.PermissionDeny,
				Reason:   "non-interactive -p mode cannot prompt for y/n confirmation",
			}, nil
		})
	}

	var compactor agent.Compactor = &agent.DevCompactor{
		Thinking: agent.NewThinkingPruner(agent.ThinkingPrunerConfig{}),
		State:    win.TaskStateProvider(),
		Redact:   opts.ModeOptions.Redact,
	}
	if opts.ModelConfig.EnvContextWindowSet && opts.ModelConfig.EnvContextWindow == 0 && opts.ModelConfig.CLIContextWindow == 0 {
		// Explicit DORO_CONTEXT_WINDOW=0 marks context_window unknown -> skip automatic percentage pruning.
		compactor = nil
	}

	var systemPromptProvider func(context.Context) string
	if !opts.SystemPrompt.ReplaceBase {
		ws := hostcap.WindowStateForRegistry(opts.ModeOptions.Modules)
		systemPromptProvider = func(stepCtx context.Context) string {
			stepEff := opts.Effective
			liveDir := ""
			if ws != nil {
				liveDir = strings.TrimSpace(ws.EffectiveCWD(stepCtx))
			}
			if liveDir == "" {
				liveDir = strings.TrimSpace(win.WorkDir())
			}
			if liveDir != "" {
				stepEff.WorkDir = liveDir
			}
			return a.buildAgentSystemPromptWithConfig(stepEff, opts.SystemPrompt, opts.SystemExtra)
		}
	}

	loop, err := agent.NewLoop(agent.Config{
		Client:               client,
		Runner:               winRunner,
		Model:                modelName,
		Protocol:             historyProto,
		System:               systemPrompt,
		SystemPromptProvider: systemPromptProvider,
		MaxTokens:            maxTokens,
		Effort:               effort,
		OutputSchema:         opts.OutputSchema,
		Capabilities:         caps,
		Compat:               compat,
		ToolTimeout:          opts.ToolTimeout,
		Budget:               agent.Budget{MaxSteps: maxSteps, MaxToolCalls: opts.MaxToolCalls, MaxDuration: opts.MaxDuration, MaxTotalTokens: opts.MaxTotalTokens},
		Compactor:            compactor,
		PermissionDecider:    decider,
		InitialHistory:       initialHistory,
	})
	if err != nil {
		return failConfig("initialize agent loop: %v", err)
	}

	baseEmitter := a.makeAgentEmitter(opts.JSON)
	if opts.JSON && emitJSON != nil {
		baseEmitter = func(ev agent.Event) error {
			return emitJSON(ev)
		}
	}

	// Hold the single authoritative turn_end event until post-turn CLI output
	// validation and atomic -o publication complete, guaranteeing exactly one
	// authoritative turn_end event per RunTurn without ever emitting two.
	var (
		bufferedTurnEnd *agent.Event
		emitFailed      bool
	)
	emitter := func(ev agent.Event) error {
		if ev.Type == agent.EventTurnEnd {
			cp := ev
			if ev.TurnEnd != nil {
				te := *ev.TurnEnd
				cp.TurnEnd = &te
			}
			bufferedTurnEnd = &cp
			return nil
		}
		if err := baseEmitter(ev); err != nil {
			emitFailed = true
			return err
		}
		return nil
	}
	flushTurnEnd := func() {
		if bufferedTurnEnd != nil {
			_ = baseEmitter(*bufferedTurnEnd)
			bufferedTurnEnd = nil
		}
	}

	res, runErr := runAgentTurnWithInterrupt(ctx, opts.InterruptCh, loop, agent.TurnInput{UserMessage: prompt}, emitter, func() { _ = winRunner.Close() })

	// 1. Handle unexpected RunTurn errors (e.g. compactor failure) first while still
	//    persisting history if requested and guaranteeing one terminal turn_end in --json.
	if runErr != nil {
		if opts.HistoryPath != "" {
			toSave := mergePreservedHistoryPrefix(rawInitialHistory, loop.History())
			if saveErr := saveHistoryFile(opts.HistoryPath, toSave); saveErr != nil {
				fmt.Fprintf(a.stderr(), "doro: save --history %q: %v\n", opts.HistoryPath, saveErr)
			}
		}
		if bufferedTurnEnd != nil {
			flushTurnEnd()
		} else if opts.JSON && !emitFailed {
			emitCLITerminalErrorJSON(a.stdout(), agent.OutcomeStreamError, runErr.Error())
		}
		fmt.Fprintf(a.stderr(), "doro: %v\n", runErr)
		return ExitRuntimeError
	}

	// 2. Publish -o / --output-last-message independently of --history save so a
	//    completed turn's validated answer is never lost to an unrelated history write error.
	//    Never write or overwrite -o when output validation failed (OutcomeOutputInvalid).
	exitCode := exitCodeForTurnResult(res)
	if opts.OutputPath != "" && res.StopReason == agent.StopCompleted && res.Outcome == agent.OutcomeCompleted {
		if !utf8.ValidString(res.FinalText) {
			errMsg := "final output is not valid UTF-8"
			if bufferedTurnEnd != nil && bufferedTurnEnd.TurnEnd != nil {
				bufferedTurnEnd.TurnEnd.Outcome = agent.OutcomeOutputInvalid
				bufferedTurnEnd.TurnEnd.ErrorCategory = agent.OutcomeOutputInvalid
				bufferedTurnEnd.TurnEnd.Error = errMsg
			}
			if opts.JSON || bufferedTurnEnd == nil {
				fmt.Fprintf(a.stderr(), "doro: [%s] %s\n", agent.OutcomeOutputInvalid, errMsg)
			}
			exitCode = ExitRuntimeError
		} else if writeErr := writeAtomicUTF8File(opts.OutputPath, res.FinalText); writeErr != nil {
			errMsg := fmt.Sprintf("write output file %q: %v", opts.OutputPath, writeErr)
			if bufferedTurnEnd != nil && bufferedTurnEnd.TurnEnd != nil {
				bufferedTurnEnd.TurnEnd.Outcome = agent.OutcomeOutputWriteError
				bufferedTurnEnd.TurnEnd.ErrorCategory = agent.OutcomeOutputWriteError
				bufferedTurnEnd.TurnEnd.Error = errMsg
			}
			if opts.JSON || bufferedTurnEnd == nil {
				fmt.Fprintf(a.stderr(), "doro: [%s] %s\n", agent.OutcomeOutputWriteError, errMsg)
			}
			exitCode = ExitRuntimeError
		}
	}

	// 3. Save --history if requested. Preserve any existing non-completed turn_end
	//    outcome/error (e.g. stream_error, budget_exhausted, canceled, output_write_error)
	//    rather than overwriting the real turn result.
	if opts.HistoryPath != "" {
		toSave := mergePreservedHistoryPrefix(rawInitialHistory, loop.History())
		if saveErr := saveHistoryFile(opts.HistoryPath, toSave); saveErr != nil {
			errMsg := fmt.Sprintf("save --history %q: %v", opts.HistoryPath, saveErr)
			if bufferedTurnEnd != nil && bufferedTurnEnd.TurnEnd != nil && bufferedTurnEnd.TurnEnd.Outcome == agent.OutcomeCompleted {
				bufferedTurnEnd.TurnEnd.Outcome = agent.OutcomeOutputWriteError
				bufferedTurnEnd.TurnEnd.ErrorCategory = agent.OutcomeOutputWriteError
				bufferedTurnEnd.TurnEnd.Error = errMsg
				if opts.JSON {
					fmt.Fprintf(a.stderr(), "doro: [%s] %s\n", agent.OutcomeOutputWriteError, errMsg)
				}
			} else {
				fmt.Fprintf(a.stderr(), "doro: %s\n", errMsg)
			}
			exitCode = ExitRuntimeError
		}
	}

	flushTurnEnd()
	return exitCode
}

type agentTurnOutcome struct {
	res agent.TurnResult
	err error
}

func runAgentTurnWithInterrupt(
	rootCtx context.Context,
	interruptCh <-chan struct{},
	loop *agent.Loop,
	input agent.TurnInput,
	emit func(agent.Event) error,
	onHardInterrupt func(),
) (agent.TurnResult, error) {
	drainInterrupts(interruptCh)
	turnCtx, turnCancel := context.WithCancel(rootCtx)
	defer turnCancel()

	doneCh := make(chan agentTurnOutcome, 1)
	go func() {
		res, err := loop.RunTurn(turnCtx, input, emit)
		doneCh <- agentTurnOutcome{res: res, err: err}
	}()

	for {
		select {
		case out := <-doneCh:
			return out.res, out.err
		case _, ok := <-interruptCh:
			if !ok {
				interruptCh = nil
				continue
			}
			turnCancel()
			// First Ctrl+C requests a soft interrupt; a second Ctrl+C while still unwinding
			// escalates to closing the session window.
			for {
				select {
				case out := <-doneCh:
					return out.res, out.err
				case _, ok := <-interruptCh:
					if !ok {
						interruptCh = nil
						continue
					}
					if onHardInterrupt != nil {
						onHardInterrupt()
					}
					out := <-doneCh
					return out.res, out.err
				case <-rootCtx.Done():
					if onHardInterrupt != nil {
						onHardInterrupt()
					}
					out := <-doneCh
					return out.res, out.err
				}
			}
		case <-rootCtx.Done():
			turnCancel()
			out := <-doneCh
			return out.res, out.err
		}
	}
}

func (a *App) makeAgentEmitter(jsonOut bool) func(agent.Event) error {
	if jsonOut {
		enc := json.NewEncoder(a.stdout())
		return func(ev agent.Event) error {
			return enc.Encode(ev)
		}
	}
	r := &lineEventRenderer{
		stdout: a.stdout(),
		stderr: a.stderr(),
	}
	return r.Handle
}

type lineEventRenderer struct {
	stdout      io.Writer
	stderr      io.Writer
	wroteText   bool
	endsNewline bool
}

func (r *lineEventRenderer) finishTextLine() {
	if r.wroteText && !r.endsNewline {
		fmt.Fprintln(r.stdout)
		r.endsNewline = true
	}
}

func (r *lineEventRenderer) Handle(ev agent.Event) error {
	switch ev.Type {
	case agent.EventTextDelta:
		if ev.Text != "" {
			if _, err := io.WriteString(r.stdout, ev.Text); err != nil {
				return err
			}
			r.wroteText = true
			r.endsNewline = strings.HasSuffix(ev.Text, "\n")
		}

	case agent.EventToolCallStart:
		r.finishTextLine()
		if ev.ToolCall != nil {
			fmt.Fprintf(r.stderr, "--- [%s] ---\n", ev.ToolCall.ToolName)
			if strings.TrimSpace(ev.ToolCall.Code) != "" {
				fmt.Fprintln(r.stderr, ev.ToolCall.Code)
			}
			if len(ev.ToolCall.Inputs) > 0 {
				if raw, err := json.Marshal(ev.ToolCall.Inputs); err == nil {
					fmt.Fprintf(r.stderr, "inputs: %s\n", string(raw))
				}
			}
			fmt.Fprintln(r.stderr, "---")
		}

	case agent.EventPermissionRequest:
		r.finishTextLine()
		if ev.PermissionRequest != nil {
			fmt.Fprintf(r.stderr, "[permission request] %s (%s)\n", ev.PermissionRequest.ToolName, ev.PermissionRequest.RequestID)
		}

	case agent.EventPermissionReply:
		if ev.PermissionReply != nil {
			if ev.PermissionReply.Reason != "" {
				fmt.Fprintf(r.stderr, "[permission] %s: %s\n", ev.PermissionReply.Decision, ev.PermissionReply.Reason)
			} else {
				fmt.Fprintf(r.stderr, "[permission] %s\n", ev.PermissionReply.Decision)
			}
		}

	case agent.EventBackgroundLogs:
		r.finishTextLine()
		if ev.BackgroundLogs != nil {
			for _, entry := range ev.BackgroundLogs.Entries {
				if entry.Level != "" && entry.Level != "log" {
					fmt.Fprintf(r.stderr, "[background:%s] %s\n", entry.Level, entry.Message)
				} else {
					fmt.Fprintf(r.stderr, "[background] %s\n", entry.Message)
				}
			}
			if ev.BackgroundLogs.Truncated {
				fmt.Fprintf(r.stderr, "[background_logs truncated: %d dropped]\n", ev.BackgroundLogs.Dropped)
			}
		}

	case agent.EventToolCallResult:
		r.finishTextLine()
		if tr := ev.ToolResult; tr != nil {
			for _, entry := range tr.Logs {
				if entry.Level != "" && entry.Level != "log" {
					fmt.Fprintf(r.stderr, "[log:%s] %s\n", entry.Level, entry.Message)
				} else {
					fmt.Fprintf(r.stderr, "[log] %s\n", entry.Message)
				}
			}
			if tr.LogsTruncated {
				fmt.Fprintf(r.stderr, "[logs truncated: %d dropped]\n", tr.LogsDropped)
			}
			if tr.HasResult {
				fmt.Fprint(r.stderr, "[result] ")
				writeResultValue(r.stderr, mode.Result{
					HasResult:   tr.HasResult,
					Value:       tr.Result,
					Preview:     tr.Preview,
					Truncated:   tr.Truncated,
					IsNull:      tr.IsNull,
					IsUndefined: tr.IsUndefined,
				})
				switch {
				case tr.Preview && tr.Truncated:
					fmt.Fprintln(r.stderr, "[preview, truncated]")
				case tr.Preview:
					fmt.Fprintln(r.stderr, "[preview]")
				case tr.Truncated:
					fmt.Fprintln(r.stderr, "[truncated]")
				}
			} else if tr.Status == agent.StatusCompleted {
				fmt.Fprintln(r.stderr, "[has_result: false]")
			}
			if tr.Error != nil {
				if tr.Error.Line > 0 {
					fmt.Fprintf(r.stderr, "[error] %s: %s (%s:%d:%d)\n", tr.Status, tr.Error.Message, tr.Error.Filename, tr.Error.Line, tr.Error.Column)
				} else {
					fmt.Fprintf(r.stderr, "[error] %s: %s\n", tr.Status, tr.Error.Message)
				}
			}
			if notice := tr.DisplayNotice(); notice != "" {
				fmt.Fprintf(r.stderr, "[notice] %s\n", notice)
			}
		}

	case agent.EventLimitReminder:
		r.finishTextLine()
		if lr := ev.LimitReminder; lr != nil {
			isPureStep := len(lr.Reasons) <= 1 && (lr.Reason == "" || lr.Reason == agent.LimitReminderReasonStepLimit || lr.Reason == "max_steps") && lr.MaxSteps > 0
			isPureContext := len(lr.Reasons) <= 1 && lr.Reason == agent.LimitReminderReasonContextLimit
			switch {
			case isPureContext:
				fmt.Fprintf(r.stderr, "[context_limit] %s\n", lr.Message)
			case isPureStep && lr.FinalStep:
				fmt.Fprintf(r.stderr, "[limit_reminder] final step (%d/%d): tools disabled, synthesizing final answer\n", lr.Step, lr.MaxSteps)
			case isPureStep:
				fmt.Fprintf(r.stderr, "[limit_reminder] step %d/%d (%d remaining): converging to final answer\n", lr.Step, lr.MaxSteps, lr.RemainingSteps)
			default:
				fmt.Fprintf(r.stderr, "[limit_reminder] %s\n", lr.Message)
			}
		}

	case agent.EventContextPruned:
		r.finishTextLine()
		if cp := ev.ContextPruned; cp != nil {
			if cp.EstimatedTokensBefore != nil && cp.EstimatedTokensAfter != nil {
				fmt.Fprintf(r.stderr, "[context_pruned] step %d: removed %d thinking block(s) (~%d -> ~%d tokens, source=%s)\n",
					cp.Step, cp.RemovedBlocks, *cp.EstimatedTokensBefore, *cp.EstimatedTokensAfter, cp.Source)
			} else {
				fmt.Fprintf(r.stderr, "[context_pruned] step %d: removed %d thinking block(s) (source=%s)\n",
					cp.Step, cp.RemovedBlocks, cp.Source)
			}
		}

	case agent.EventLoopGuard:
		r.finishTextLine()
		if lg := ev.LoopGuard; lg != nil && lg.Message != "" {
			fmt.Fprintf(r.stderr, "[loop_guard] %s\n", lg.Message)
		}

	case agent.EventStreamRetry:
		r.finishTextLine()
		if sr := ev.StreamRetry; sr != nil {
			if sr.HadPartialOutput {
				fmt.Fprintf(r.stderr, "[stream_retry %d/%d] retrying in %dms (discarding partial output: %s)\n", sr.Attempt, sr.MaxRetries, sr.DelayMs, sr.Error)
			} else {
				fmt.Fprintf(r.stderr, "[stream_retry %d/%d] retrying in %dms (%s)\n", sr.Attempt, sr.MaxRetries, sr.DelayMs, sr.Error)
			}
		}

	case agent.EventOutputValidationFailed:
		r.finishTextLine()
		if ov := ev.OutputValidationFailed; ov != nil {
			if ov.WillRepair {
				fmt.Fprintf(r.stderr, "[output_validation_failed] attempt %d: %s (triggering single tool-disabled repair)\n", ov.Attempt, ov.Error)
			} else if ov.SkipReason != "" {
				fmt.Fprintf(r.stderr, "[output_validation_failed] attempt %d: %s (repair skipped: %s)\n", ov.Attempt, ov.Error, ov.SkipReason)
			} else {
				fmt.Fprintf(r.stderr, "[output_validation_failed] attempt %d: %s\n", ov.Attempt, ov.Error)
			}
		}

	case agent.EventTurnEnd:
		r.finishTextLine()
		if te := ev.TurnEnd; te != nil {
			if te.Usage != nil && !te.Usage.IsEmpty() {
				summary := formatUsageSummary(te.Model, *te.Usage)
				if te.UsageCoverage != nil && te.UsageCoverage.Status == agent.UsageCoveragePartial {
					summary += fmt.Sprintf(" coverage=partial(%d/%d)", te.UsageCoverage.ReportedSteps, te.UsageCoverage.TotalSteps)
				}
				fmt.Fprintf(r.stderr, "[usage] %s\n", summary)
			}
			if te.Notice != "" {
				fmt.Fprintf(r.stderr, "[notice] %s\n", te.Notice)
			}
			if te.StopReason != agent.StopCompleted {
				if te.Error != "" {
					fmt.Fprintf(r.stderr, "[%s] %s\n", te.StopReason, te.Error)
				} else {
					fmt.Fprintf(r.stderr, "[%s]\n", te.StopReason)
				}
			} else if te.ErrorCategory != "" {
				if te.Error != "" {
					fmt.Fprintf(r.stderr, "[%s] %s\n", te.ErrorCategory, te.Error)
				} else {
					fmt.Fprintf(r.stderr, "[%s]\n", te.ErrorCategory)
				}
			}
		}
	}
	return nil
}

func formatUsageSummary(model string, u llm.Usage) string {
	var parts []string
	if model != "" {
		parts = append(parts, "model="+model)
	}
	if u.InputTokens != nil {
		parts = append(parts, fmt.Sprintf("in=%d", *u.InputTokens))
	}
	if u.OutputTokens != nil {
		parts = append(parts, fmt.Sprintf("out=%d", *u.OutputTokens))
	}
	if u.CacheReadTokens != nil {
		parts = append(parts, fmt.Sprintf("cache_read=%d", *u.CacheReadTokens))
	}
	if u.CacheWriteTokens != nil {
		parts = append(parts, fmt.Sprintf("cache_write=%d", *u.CacheWriteTokens))
	}
	if u.ReasoningTokens != nil {
		parts = append(parts, fmt.Sprintf("reasoning=%d", *u.ReasoningTokens))
	}
	if u.TotalTokens != nil {
		parts = append(parts, fmt.Sprintf("total=%d", *u.TotalTokens))
	}
	return strings.Join(parts, " ")
}

func exitCodeForTurnResult(res agent.TurnResult) int {
	if res.StopReason == agent.StopCompleted && res.Outcome != "" && res.Outcome != agent.OutcomeCompleted {
		return ExitRuntimeError
	}
	return exitCodeForStopReason(res.StopReason)
}

func exitCodeForStopReason(reason agent.StopReason) int {
	switch reason {
	case agent.StopCompleted:
		return ExitOK
	case agent.StopCanceled:
		return ExitTimeout
	default:
		return ExitRuntimeError
	}
}

func (a *App) buildAgentSystemPromptWithConfig(eff EffectiveConfig, sp ResolvedSystemPrompt, legacyExtra string) string {
	if sp.IsZero() {
		return buildAgentSystemPrompt(eff, legacyExtra)
	}
	defaultBase := ""
	if !sp.ReplaceBase {
		defaultBase = buildAgentSystemPrompt(eff, "")
	}
	if trimmed := strings.TrimSpace(legacyExtra); trimmed != "" {
		cp := sp
		cp.Appends = append(slices.Clone(sp.Appends), trimmed)
		return cp.Build(defaultBase)
	}
	return sp.Build(defaultBase)
}

func resolvedHostCapsForPrompt(eff EffectiveConfig) hostcap.HostCaps {
	if len(eff.HostCaps) == 0 {
		return hostcap.None()
	}
	caps, err := hostcap.ParseList(eff.HostCaps)
	if err != nil {
		return hostcap.None()
	}
	return caps
}

type effectiveBoundaryRegistry struct {
	*mode.StaticRegistry
	boundary hostcap.BoundaryMetadata
}

func (r effectiveBoundaryRegistry) HostCapBoundary() hostcap.BoundaryMetadata {
	return r.boundary
}

func buildDiscoveryCardForEffectiveConfig(eff EffectiveConfig, caps hostcap.HostCaps, mcpSubModules, customModules []string, hasOtherCaps bool) string {
	reg := mode.NewStaticRegistry(nil)
	// When eff.taskIndex was already generated from the real registry with the
	// effective --max-summary-bytes budget, do not register custom/MCP modules
	// into this synthetic registry so RenderCapabilityCard never emits a second
	// unbudgeted Task index alongside eff.taskIndex.
	if eff.taskIndex == "" {
		for _, m := range mcpSubModules {
			_ = reg.RegisterModule(mode.NativeModule{Name: m})
		}
		for _, m := range customModules {
			_ = reg.RegisterModule(mode.NativeModule{Name: m})
		}
	}
	workDirs := slices.Clone(eff.WorkDirs)
	if len(workDirs) == 0 && strings.TrimSpace(eff.WorkDir) != "" {
		workDirs = []string{eff.WorkDir}
	}
	wrapped := effectiveBoundaryRegistry{
		StaticRegistry: reg,
		boundary: hostcap.BoundaryMetadata{
			Caps:           caps.Normalize(),
			WorkDirs:       workDirs,
			ConfineWorkDir: eff.ConfineWorkDir,
			RunMode:        eff.Mode == ModeRun,
		},
	}
	summaryBudget := eff.MaxSummaryBytes
	if summaryBudget <= 0 {
		summaryBudget = catalog.DefaultDiscoverySummaryBytes
	}
	discOpts := catalog.DiscoveryOptions{
		SummaryBytes:   summaryBudget,
		HasOtherCaps:   hasOtherCaps,
		DynamicWorkDir: eff.Mode == modeACP && strings.TrimSpace(eff.WorkDir) == "",
	}
	if eff.Mode == modeACP {
		noSession := false
		discOpts.HasSessionControls = &noSession
	}
	snap := catalog.BuildDiscoverySnapshot(wrapped, discOpts)
	return strings.TrimSpace(snap.RenderCapabilityCard())
}

func buildAgentSystemPrompt(eff EffectiveConfig, extra string) string {
	var sections []string

	// Core persistent JS window guidance (always present, including zero-module mode).
	sections = append(sections, strings.Join([]string{
		"You have one tool: `run_code({ code, inputs? })`, executing JavaScript (with top-level `await`, ESM `await import(...)`, and CJS `require(...)`) in a persistent window.",
		"- Window state: top-level bindings persist across turns; `_` is the previous return value and `_<n>` references turn `n`'s untruncated value; `inputs` carries structured JSON arguments.",
		"- Process, filter, and aggregate large data inside the window before returning concise results; use `help(name)` / `help.search(query)` only for unfamiliar MCP/local modules or uncommon options.",
		"- Errors or interrupts may leave partial state from statements that ran before the failure—check existing bindings before retrying mutating steps.",
	}, "\n"))

	caps := resolvedHostCapsForPrompt(eff)

	// Determine actually mounted MCP modules from RegisteredModules (do not advertise
	// require("mcp") solely from MCPServers metadata when the module is not mounted).
	hasMCPHub := slices.Contains(eff.RegisteredModules, "mcp")
	var mcpSubModules []string
	for _, m := range eff.RegisteredModules {
		if strings.HasPrefix(m, "mcp/") {
			mcpSubModules = append(mcpSubModules, m)
		}
	}
	if hasMCPHub {
		for _, srv := range eff.MCPServers {
			mod := "mcp/" + srv.Name
			if !slices.Contains(mcpSubModules, mod) {
				mcpSubModules = append(mcpSubModules, mod)
			}
		}
	}
	slices.Sort(mcpSubModules)
	mcpSubModules = slices.Compact(mcpSubModules)
	hasMCP := hasMCPHub || len(mcpSubModules) > 0
	hasModulesDir := strings.TrimSpace(eff.ModulesDir) != ""

	ownedModules := make(map[string]bool)
	for _, m := range caps.NativeModules() {
		ownedModules[m] = true
	}

	var customModules []string
	for _, m := range eff.RegisteredModules {
		if ownedModules[m] || m == "mcp" || strings.HasPrefix(m, "mcp/") {
			continue
		}
		customModules = append(customModules, m)
	}
	slices.Sort(customModules)
	customModules = slices.Compact(customModules)
	hasOtherCaps := hasMCP || len(customModules) > 0 || hasModulesDir

	// Unified single-source #439 compact Capability Card (skip duplicate card
	// in pure zero-cap mode where the explicit zero-cap guidance below applies).
	var capParts []string
	if !caps.IsEmpty() || hasOtherCaps {
		if card := buildDiscoveryCardForEffectiveConfig(eff, caps, mcpSubModules, customModules, hasOtherCaps); card != "" {
			capParts = append(capParts, card)
		}
	}
	if eff.taskIndex != "" {
		capParts = append(capParts, eff.taskIndex)
	}

	if hasMCP {
		var sb strings.Builder
		sb.WriteString("MCP modules:")
		if hasMCPHub {
			sb.WriteString("\n- require(\"mcp\") -> { servers(), async tools(serverName), async call(serverName, toolName, args?) }")
		}
		for i, m := range mcpSubModules {
			if i >= 8 {
				sb.WriteString("\n- More MCP sources via help.search(query).")
				break
			}
			fmt.Fprintf(&sb, "\n- require(%q) -> { name, async tools(), async call(toolName, args?) }", m)
		}
		capParts = append(capParts, sb.String())
	}

	if len(customModules) > 0 || hasModulesDir {
		var sb strings.Builder
		sb.WriteString("Additional mounted modules:")
		for i, m := range customModules {
			if i >= 8 {
				sb.WriteString("\n- More modules via help.search(query).")
				break
			}
			fmt.Fprintf(&sb, "\n- require(%q)", m)
		}
		if hasModulesDir {
			sb.WriteString("\n- Virtual modules from --modules-dir can be loaded directly via `await import(\"<pkg>\")` or `require(\"<pkg>\")`.")
		}
		capParts = append(capParts, sb.String())
	}

	if caps.HasFSWrite() || caps.Exec {
		capParts = append(capParts, "- Workspace hygiene: for analysis, inspection, or review tasks, do not modify tracked files or leave temporary/untracked files in the workspace (keep scratch data in JS window memory; delete any temporary files before finishing).")
	}
	if !caps.IsEmpty() {
		capParts = append(capParts, "- Reporting discipline: report only concrete issues and conclusions verified against code paths or execution evidence; stay scoped to the requested task or changes rather than flagging unrelated pre-existing code, intentional design trade-offs, or speculative style preferences as defects.")
	}

	if caps.IsEmpty() && !hasOtherCaps {
		capParts = append(capParts, "Mounted capabilities: none (pure in-window JavaScript only; no host filesystem, command, environment, or MCP modules are mounted). If the user asks to read/edit files, run commands, or inspect host environment variables, explain that those host capabilities are not enabled in this window and tell them to rerun with the needed `--cap` flag (for example `--cap fs:read`, `--cap fs`, `--cap exec`, `--cap fs,exec`, or `--cap env`).")
	} else if caps.IsEmpty() && eff.Mode == ModePrompt {
		capParts = append([]string{zeroCapPromptNotice(customModules)}, capParts...)
	}
	if len(capParts) > 0 {
		sections = append(sections, strings.Join(capParts, "\n"))
	}

	// Read-only project root, cascading AGENTS.md, and static tooling discovery (#409).
	if caps.HasFS() && strings.TrimSpace(eff.WorkDir) != "" {
		workDirs := slices.Clone(eff.WorkDirs)
		if len(workDirs) == 0 {
			workDirs = []string{eff.WorkDir}
		}
		guard, _ := pathguard.NewPathGuard(workDirs, eff.ConfineWorkDir, eff.guardrails)
		pc := projectctx.Resolve(projectctx.ResolveOptions{
			ActiveDir:      eff.WorkDir,
			WorkDirs:       workDirs,
			UserConfigDir:  eff.userConfigDir,
			HomeDir:        eff.homeDir,
			ConfineWorkDir: eff.ConfineWorkDir,
			Guard:          guard,
		})
		if sec := window.RenderProjectContextPromptSection(pc, caps.Exec); sec != "" {
			sections = append(sections, sec)
		}
	}

	// Default coding Agent guidance (#57/#439) tailored strictly to mounted capabilities.
	if caps.HasFSWrite() || caps.Exec {
		var workflow []string
		workflow = append(workflow, "Coding workflow:")
		workflow = append(workflow, "- Inspect the project structure, conventions, and any pre-existing user changes before modifying files.")
		if caps.HasFSWrite() {
			if eff.Mode == modeACP {
				workflow = append(workflow, "- Read files with `node:fs/promises` (`readFile`) before editing; prefer `doro/edit` or `writeFile` (atomic, conflict-checked, BOM/CRLF-preserving).")
			} else {
				workflow = append(workflow, "- Read files with `node:fs/promises` (`readFile`) before editing; prefer `doro/edit` or `writeFile` (atomic, conflict-checked, BOM/CRLF-preserving) and review changes with `session.diff()`.")
			}
		}
		if caps.Exec {
			workflow = append(workflow, "- Run relevant build, lint, or test checks after edits; if checks fail, diagnose and iterate until verified or report the exact remaining failure.")
		}
		workflow = append(workflow, "- Report strictly from observed receipts, diffs, and command outputs; never fabricate or claim unverified edits or test results.")
		sections = append(sections, strings.Join(workflow, "\n"))
	}

	if trimmed := strings.TrimSpace(extra); trimmed != "" {
		sections = append(sections, trimmed)
	}
	return strings.Join(sections, "\n\n")
}

func zeroCapPromptNotice(customModules []string) string {
	shadowFS := slices.Contains(customModules, "fs")
	shadowExec := slices.Contains(customModules, "exec")
	shadowProcess := slices.Contains(customModules, "process")

	var shadowed []string
	if shadowFS {
		shadowed = append(shadowed, "fs")
	}
	if shadowExec {
		shadowed = append(shadowed, "exec")
	}
	if shadowProcess {
		shadowed = append(shadowed, "process")
	}

	if len(shadowed) == 0 {
		return "Built-in host capabilities: none (no local filesystem, command, or environment modules are mounted; unless an already-mounted MCP or custom module below can handle the request, explain that local file, command, or host env access is not enabled and suggest rerunning with `--cap fs:read`, `--cap fs,exec`, or `--cap env`)."
	}

	var capHints []string
	if !shadowFS {
		capHints = append(capHints, "`--cap fs:read`")
	}
	if !shadowFS && !shadowExec {
		capHints = append(capHints, "`--cap fs,exec`")
	} else if !shadowExec {
		capHints = append(capHints, "`--cap exec`")
	}
	if !shadowProcess {
		capHints = append(capHints, "`--cap env`")
	}

	var b strings.Builder
	b.WriteString("Built-in host capabilities: none (custom module")
	if len(shadowed) > 1 {
		b.WriteString("s")
	}
	b.WriteString(" ")
	b.WriteString(strings.Join(shadowed, ", "))
	b.WriteString(" already occupy the corresponding built-in module name")
	if len(shadowed) > 1 {
		b.WriteString("s")
	}
	b.WriteString(" and will not be replaced by enabling those built-in `--cap` flags; unless an already-mounted MCP or custom module below can handle the request, explain that the needed built-in host capability is not enabled")
	if len(capHints) > 0 {
		b.WriteString(" and, for non-shadowed capabilities, suggest rerunning with ")
		if len(capHints) == 1 {
			b.WriteString(capHints[0])
		} else {
			b.WriteString(strings.Join(capHints[:len(capHints)-1], ", "))
			b.WriteString(" or ")
			b.WriteString(capHints[len(capHints)-1])
		}
	}
	b.WriteString(").")
	return b.String()
}

// resolveInjectedHistoryProtocol determines the concrete wire protocol for
// history filtering when an in-process llm.Client was injected (e.g. tests or
// embedders). It prefers the client's declared ProtocolProvider, then falls
// back only to an explicit known wire protocol on mc.Protocol (never treating
// arbitrary provider labels like "deepseek"/"gemini" as wire protocols).
func resolveInjectedHistoryProtocol(client llm.Client, mc ModelConfig) llm.Protocol {
	if pp, ok := client.(llm.ProtocolProvider); ok {
		if p := llm.NormalizeProtocol(pp.Protocol()); llm.IsConcreteProtocol(p) {
			return p
		}
	}
	if p := llm.NormalizeProtocol(llm.Protocol(mc.Protocol)); llm.IsKnownWireProtocol(p) {
		return p
	}
	return ""
}

// mergePreservedHistoryPrefix preserves protocol-scoped payloads from rawLoaded
// on corresponding prefix messages when saving history back to disk, so running
// a cross-protocol turn against an existing --history file never destroys prior
// turns' provider payloads while still respecting compaction, thinking pruning,
// or doro.forget().
func mergePreservedHistoryPrefix(rawLoaded, current []llm.Message) []llm.Message {
	merged := llm.CloneMessages(current)
	if len(rawLoaded) == 0 || len(merged) < len(rawLoaded) {
		return merged
	}
	exactPortable := make([]bool, len(rawLoaded))
	for i := range rawLoaded {
		if messagesEqualPortable(rawLoaded[i], merged[i]) {
			exactPortable[i] = true
			continue
		}
		if !messagesEqualNonThinkingPortable(rawLoaded[i], merged[i]) {
			return merged
		}
	}
	for i := range rawLoaded {
		if !rawLoaded[i].HasProviderPayloads() && !hasThinkingSignature(rawLoaded[i]) {
			continue
		}
		if exactPortable[i] {
			// Unchanged message: restore full rawLoaded message if current has no newer same-protocol payloads.
			if !merged[i].HasProviderPayloads() && !hasThinkingSignature(merged[i]) {
				merged[i] = rawLoaded[i].Clone()
			}
			continue
		}
		// Thinking blocks were pruned on this prefix message: keep the pruned
		// thinking state (do NOT resurrect deleted thinking), while restoring
		// stripped foreign BlockProvider payloads in their original relative
		// positions so protocol-specific metadata (e.g. Responses reasoning and
		// message_meta, Anthropic redacted_thinking) stays intact.
		if rawLoaded[i].HasProviderPayloads() && !merged[i].HasProviderPayloads() {
			merged[i].Blocks = mergePrunedMessageBlocks(rawLoaded[i].Blocks, merged[i].Blocks)
		}
	}
	return merged
}

// mergePrunedMessageBlocks reconstructs a thinking-pruned message's blocks by
// preserving rawBlocks' BlockProvider entries in their original relative slots
// around the matching non-thinking, non-provider anchor blocks while keeping
// currentBlocks' surviving thinking state untouched.
func mergePrunedMessageBlocks(rawBlocks, currentBlocks []llm.ContentBlock) []llm.ContentBlock {
	isAnchor := func(b llm.ContentBlock) bool {
		return b.Type != llm.BlockThinking && b.Type != llm.BlockProvider
	}
	out := make([]llm.ContentBlock, 0, len(currentBlocks)+len(rawBlocks))
	ri, ci := 0, 0
	for {
		afterAnchor := ri > 0
		if afterAnchor {
			for ri < len(rawBlocks) && !isAnchor(rawBlocks[ri]) {
				if rawBlocks[ri].Type == llm.BlockProvider && rawBlocks[ri].Provider != nil {
					out = append(out, rawBlocks[ri].Clone())
				}
				ri++
			}
			for ci < len(currentBlocks) && !isAnchor(currentBlocks[ci]) {
				if currentBlocks[ci].Type == llm.BlockThinking {
					out = append(out, currentBlocks[ci].Clone())
				}
				ci++
			}
		} else {
			for ci < len(currentBlocks) && !isAnchor(currentBlocks[ci]) {
				if currentBlocks[ci].Type == llm.BlockThinking {
					out = append(out, currentBlocks[ci].Clone())
				}
				ci++
			}
			for ri < len(rawBlocks) && !isAnchor(rawBlocks[ri]) {
				if rawBlocks[ri].Type == llm.BlockProvider && rawBlocks[ri].Provider != nil {
					out = append(out, rawBlocks[ri].Clone())
				}
				ri++
			}
		}
		if ci >= len(currentBlocks) || ri >= len(rawBlocks) {
			break
		}
		out = append(out, currentBlocks[ci].Clone())
		ci++
		ri++
	}
	for ; ri < len(rawBlocks); ri++ {
		if rawBlocks[ri].Type == llm.BlockProvider && rawBlocks[ri].Provider != nil {
			out = append(out, rawBlocks[ri].Clone())
		}
	}
	for ; ci < len(currentBlocks); ci++ {
		if currentBlocks[ci].Type != llm.BlockProvider {
			out = append(out, currentBlocks[ci].Clone())
		}
	}
	return out
}

func messagesEqualNonThinkingPortable(a, b llm.Message) bool {
	if a.Role != b.Role {
		return false
	}
	strip := func(m llm.Message) llm.Message {
		out := llm.Message{Role: m.Role}
		for _, blk := range m.Blocks {
			if blk.Type == llm.BlockThinking || blk.Type == llm.BlockProvider {
				continue
			}
			out.Blocks = append(out.Blocks, blk.Clone())
		}
		return out
	}
	rawA, errA := json.Marshal(strip(a))
	rawB, errB := json.Marshal(strip(b))
	return errA == nil && errB == nil && string(rawA) == string(rawB)
}

func hasThinkingSignature(m llm.Message) bool {
	for _, b := range m.Blocks {
		if b.Type == llm.BlockThinking && b.Thinking != nil && b.Thinking.Signature != "" {
			return true
		}
	}
	return false
}

func messagesEqualPortable(a, b llm.Message) bool {
	sa := a.StripProviderPayloads()
	sb := b.StripProviderPayloads()
	rawA, errA := json.Marshal(sa)
	rawB, errB := json.Marshal(sb)
	return errA == nil && errB == nil && string(rawA) == string(rawB)
}

// loadHistoryFile decodes a conversation history JSON file in either the
// canonical ContentBlock format or legacy flat (content/tool_calls/tool_result)
// format and verifies tool_call/tool_result pairing invariants.
func loadHistoryFile(path string) ([]llm.Message, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, nil
	}
	var msgs []llm.Message
	if err := json.Unmarshal(data, &msgs); err != nil {
		return nil, fmt.Errorf("invalid history JSON: %w", err)
	}
	if err := agent.ValidateMessagePairs(msgs); err != nil {
		return nil, fmt.Errorf("corrupted history pairing: %w", err)
	}
	return msgs, nil
}

func saveHistoryFile(path string, msgs []llm.Message) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(msgs, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmpFile, err := os.CreateTemp(dir, ".doro-history-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
