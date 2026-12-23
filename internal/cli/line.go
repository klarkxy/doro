package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/debuglog"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

const (
	// DefaultAgentMaxSteps is the default per-turn step budget for CLI agent runs.
	DefaultAgentMaxSteps = 32
)

// agentSessionRunner wraps an active *agent.SessionRunner so interactive line mode
// can rebuild a fresh *mode.Session if JS execution is destroyed by timeout or Ctrl+C.
type agentSessionRunner struct {
	opts     mode.Options
	debugRec *debuglog.Recorder

	mu     sync.Mutex
	runner *agent.SessionRunner
}

func newAgentSessionRunner(opts mode.Options, debugRec *debuglog.Recorder) (*agentSessionRunner, error) {
	sess, err := mode.New(opts)
	if err != nil {
		return nil, err
	}
	return &agentSessionRunner{
		opts:     opts,
		debugRec: debugRec,
		runner:   agent.NewSessionRunner(sess),
	}, nil
}

func (r *agentSessionRunner) Execute(ctx context.Context, req agent.ExecRequest) (agent.ExecResult, error) {
	var start time.Time
	if debuglog.Enabled && r.debugRec != nil {
		start = time.Now()
	}

	r.mu.Lock()
	cur := r.runner
	r.mu.Unlock()
	if cur == nil {
		out := agent.ExecResult{
			Status:            agent.StatusCapabilityMissing,
			SessionClosed:     true,
			CapabilityMissing: true,
			Error: &agent.ToolError{
				Status:  agent.StatusCapabilityMissing,
				Code:    "no_session",
				Message: "no runtime window is attached",
			},
		}
		if debuglog.Enabled && r.debugRec != nil {
			r.recordExec(start, req, out, agent.ErrCapabilityMissing)
		}
		return out, agent.ErrCapabilityMissing
	}
	out, err := cur.Execute(ctx, req)
	if debuglog.Enabled && r.debugRec != nil {
		r.recordExec(start, req, out, err)
	}
	return out, err
}

func (r *agentSessionRunner) recordExec(start time.Time, req agent.ExecRequest, out agent.ExecResult, execErr error) {
	ev := debuglog.Execution{
		SessionID:               out.SessionID,
		SessionRebuilt:          out.SessionRebuilt,
		SessionClosed:           out.SessionClosed,
		CallID:                  req.CallID,
		Interrupted:             out.Status == string(mode.StatusCanceled) || out.Status == string(mode.StatusInterrupted),
		Code:                    req.Code,
		Inputs:                  req.Inputs,
		Duration:                time.Since(start),
		Status:                  out.Status,
		IsError:                 execErr != nil,
		HasResult:               out.HasResult,
		Result:                  out.Value,
		IsNull:                  out.IsNull,
		IsUndefined:             out.IsUndefined,
		Preview:                 out.Preview,
		Truncated:               out.Truncated,
		LogsCount:               len(out.Logs),
		LogsTruncated:           out.LogsTruncated,
		LogsDropped:             out.LogsDropped,
		BackgroundLogsCount:     len(out.BackgroundLogs),
		BackgroundLogsTruncated: out.BackgroundLogsTruncated,
		BackgroundLogsDropped:   out.BackgroundLogsDropped,
		Notice:                  out.Notice,
	}
	if out.Error != nil {
		ev.ErrorStatus = out.Error.Status
		ev.ErrorMessage = out.Error.Message
		ev.ErrorFilename = out.Error.Filename
		ev.ErrorLine = out.Error.Line
		ev.ErrorColumn = out.Error.Column
	} else if execErr != nil {
		ev.ErrorMessage = execErr.Error()
	}
	r.debugRec.Record(ev)
}

func (r *agentSessionRunner) Closed() bool {
	r.mu.Lock()
	cur := r.runner
	r.mu.Unlock()
	return cur == nil || cur.Closed()
}

func (r *agentSessionRunner) Rebuild() error {
	sess, err := mode.New(r.opts)
	if err != nil {
		return err
	}
	r.mu.Lock()
	old := r.runner
	r.runner = agent.NewSessionRunner(sess)
	r.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

func (r *agentSessionRunner) Close() error {
	r.mu.Lock()
	old := r.runner
	r.runner = nil
	r.mu.Unlock()
	if old != nil {
		return old.Close()
	}
	return nil
}

type agentRunOptions struct {
	Mode          Mode
	Prompt        string
	JSON          bool
	Confirm       bool
	HistoryPath   string
	SystemExtra   string
	MaxSteps      int
	MaxToolCalls  int
	ToolTimeout   time.Duration
	ModelConfig   ModelConfig
	Effective     EffectiveConfig
	ModeOptions   mode.Options
	InterruptCh   <-chan struct{}
	DebugRecorder *debuglog.Recorder
}

func (a *App) defaultRunAgent(ctx context.Context, opts agentRunOptions) int {
	client := a.LLMClient
	modelName := strings.TrimSpace(opts.ModelConfig.Model)
	maxTokens := opts.ModelConfig.MaxTokens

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

	var initialHistory []llm.Message
	if opts.HistoryPath != "" {
		loaded, err := loadHistoryFile(opts.HistoryPath)
		if err != nil {
			fmt.Fprintf(a.stderr(), "doro: load --history %q: %v\n", opts.HistoryPath, err)
			return ExitSyntaxError
		}
		initialHistory = loaded
	}

	maxSteps := opts.MaxSteps
	if maxSteps < 0 {
		fmt.Fprintf(a.stderr(), "doro: invalid max-steps %d\n", maxSteps)
		return ExitSyntaxError
	}

	systemPrompt := buildAgentSystemPrompt(opts.Effective, opts.SystemExtra)

	// One-shot prompt mode (-p).
	if opts.Mode == ModePrompt {
		prompt := opts.Prompt
		if strings.TrimSpace(prompt) == "-" {
			raw, readErr := io.ReadAll(a.stdin())
			if readErr != nil {
				fmt.Fprintf(a.stderr(), "doro: read prompt from stdin: %v\n", readErr)
				return ExitSyntaxError
			}
			prompt = strings.TrimSpace(string(raw))
			if prompt == "" {
				fmt.Fprintln(a.stderr(), "doro: stdin prompt must not be empty")
				return ExitSyntaxError
			}
		}

		var emitJSON func(any) error
		if opts.JSON {
			emitJSON = jsonEncoderLine(a.stdout())
		}

		win, winRunner, err := buildPrintModeWindowRunner(ctx, opts.ModeOptions, opts.Effective, opts.JSON, emitJSON, opts.DebugRecorder)
		if err != nil {
			fmt.Fprintf(a.stderr(), "doro: create window: %v\n", err)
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

		loop, err := agent.NewLoop(agent.Config{
			Client:            client,
			Runner:            winRunner,
			Model:             modelName,
			System:            systemPrompt,
			MaxTokens:         maxTokens,
			ToolTimeout:       opts.ToolTimeout,
			Budget:            agent.Budget{MaxSteps: maxSteps, MaxToolCalls: opts.MaxToolCalls},
			PermissionDecider: decider,
			InitialHistory:    initialHistory,
		})
		if err != nil {
			fmt.Fprintf(a.stderr(), "doro: initialize agent loop: %v\n", err)
			return ExitRuntimeError
		}

		emitter := a.makeAgentEmitter(opts.JSON)
		if opts.JSON && emitJSON != nil {
			emitter = func(ev agent.Event) error {
				return emitJSON(ev)
			}
		}
		res, runErr := runAgentTurnWithInterrupt(ctx, opts.InterruptCh, loop, agent.TurnInput{UserMessage: prompt}, emitter, func() { _ = winRunner.Close() })
		if opts.HistoryPath != "" {
			if saveErr := saveHistoryFile(opts.HistoryPath, loop.History()); saveErr != nil {
				fmt.Fprintf(a.stderr(), "doro: save --history %q: %v\n", opts.HistoryPath, saveErr)
				return ExitRuntimeError
			}
		}
		if runErr != nil {
			fmt.Fprintf(a.stderr(), "doro: %v\n", runErr)
			return ExitRuntimeError
		}
		return exitCodeForStopReason(res.StopReason)
	}

	runner, err := newAgentSessionRunner(opts.ModeOptions, opts.DebugRecorder)
	if err != nil {
		fmt.Fprintf(a.stderr(), "doro: create session: %v\n", err)
		return ExitRuntimeError
	}
	defer func() { _ = runner.Close() }()

	// Interactive line mode (`doro`).
	interactive := a.AgentPrompt || isInteractiveInput(a.stdin())
	readDone := make(chan struct{})
	defer close(readDone)

	lineCh := make(chan replLine)
	go func() {
		defer close(lineCh)
		reader := bufio.NewReaderSize(a.stdin(), 64*1024)
		for {
			line, readErr := reader.ReadString('\n')
			if len(line) > 0 || readErr == nil {
				line = strings.TrimSuffix(line, "\n")
				line = strings.TrimSuffix(line, "\r")
				select {
				case lineCh <- replLine{text: line}:
				case <-readDone:
					return
				case <-ctx.Done():
					return
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					select {
					case lineCh <- replLine{err: readErr}:
					case <-readDone:
					case <-ctx.Done():
					}
				}
				return
			}
		}
	}()

	decider := a.PermissionDecider
	if decider == nil && opts.Confirm {
		decider = &inlineConfirmDecider{
			interactive: interactive,
			lineCh:      lineCh,
			stderr:      a.stderr(),
		}
	}

	loop, err := agent.NewLoop(agent.Config{
		Client:            client,
		Runner:            runner,
		Model:             modelName,
		System:            systemPrompt,
		MaxTokens:         maxTokens,
		ToolTimeout:       opts.ToolTimeout,
		Budget:            agent.Budget{MaxSteps: maxSteps, MaxToolCalls: opts.MaxToolCalls},
		PermissionDecider: decider,
		InitialHistory:    initialHistory,
	})
	if err != nil {
		fmt.Fprintf(a.stderr(), "doro: initialize agent loop: %v\n", err)
		return ExitRuntimeError
	}

	for {
		if interactive {
			fmt.Fprint(a.stderr(), "> ")
		}

		select {
		case <-ctx.Done():
			return ExitOK

		case <-opts.InterruptCh:
			fmt.Fprintln(a.stderr(), "doro: ^C (use .exit or Ctrl+D to quit)")
			continue

		case item, ok := <-lineCh:
			if !ok {
				return ExitOK
			}
			if item.err != nil {
				fmt.Fprintf(a.stderr(), "doro: read stdin: %v\n", item.err)
				return ExitRuntimeError
			}

			trimmed := strings.TrimSpace(item.text)
			if trimmed == "" {
				continue
			}

			switch trimmed {
			case ".exit", ".quit":
				if opts.HistoryPath != "" {
					if saveErr := saveHistoryFile(opts.HistoryPath, loop.History()); saveErr != nil {
						fmt.Fprintf(a.stderr(), "doro: save --history %q: %v\n", opts.HistoryPath, saveErr)
						return ExitRuntimeError
					}
				}
				return ExitOK

			case ".help":
				fmt.Fprintln(a.stderr(), "Commands: .reset (clear history and start fresh JS window), .exit / .quit (exit), .help")
				continue

			case ".reset":
				loop.SetHistory(nil)
				if err := runner.Rebuild(); err != nil {
					fmt.Fprintf(a.stderr(), "doro: reset session: %v\n", err)
					return ExitRuntimeError
				}
				fmt.Fprintln(a.stderr(), "doro: history cleared and JS window reset; started a fresh window")
				continue
			}

			res, runErr := runAgentTurnWithInterrupt(ctx, opts.InterruptCh, loop, agent.TurnInput{UserMessage: trimmed}, a.makeAgentEmitter(false), func() { _ = runner.Close() })
			if opts.HistoryPath != "" {
				if saveErr := saveHistoryFile(opts.HistoryPath, loop.History()); saveErr != nil {
					fmt.Fprintf(a.stderr(), "doro: save --history %q: %v\n", opts.HistoryPath, saveErr)
					return ExitRuntimeError
				}
			}
			if runErr != nil {
				fmt.Fprintf(a.stderr(), "doro: %v\n", runErr)
				return ExitRuntimeError
			}

			// If SIGTERM fired during the turn, exit cleanly.
			if ctx.Err() != nil {
				return ExitOK
			}

			// If JS execution destroyed the window (timeout or Ctrl+C during JS),
			// rebuild a fresh window immediately so the next turn starts cleanly.
			// When Ctrl+C canceled only model streaming, runner.Closed() is false
			// and the existing window + variables stay intact!
			if res.SessionClosed || runner.Closed() {
				if err := runner.Rebuild(); err != nil {
					fmt.Fprintf(a.stderr(), "doro: recreate session: %v\n", err)
					return ExitRuntimeError
				}
				fmt.Fprintln(a.stderr(), "doro: JS window was destroyed and previous variables were lost; started a fresh window")
			}
		}
	}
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

	select {
	case out := <-doneCh:
		return out.res, out.err
	case <-interruptCh:
		turnCancel()
		// First Ctrl+C requests a soft interrupt; a second Ctrl+C while still unwinding
		// escalates to closing the session window.
		select {
		case out := <-doneCh:
			return out.res, out.err
		case <-interruptCh:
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
	case <-rootCtx.Done():
		turnCancel()
		out := <-doneCh
		return out.res, out.err
	}
}

type inlineConfirmDecider struct {
	interactive bool
	lineCh      <-chan replLine
	stderr      io.Writer
}

func (d *inlineConfirmDecider) Decide(ctx context.Context, req agent.PermissionRequest) (agent.PermissionReply, error) {
	if !d.interactive {
		return agent.PermissionReply{
			Decision: agent.PermissionDeny,
			Reason:   "non-interactive stdin cannot prompt for y/n confirmation",
		}, nil
	}
	fmt.Fprintf(d.stderr, "Allow %s? [y/N]: ", req.ToolName)
	select {
	case <-ctx.Done():
		return agent.PermissionReply{
			Decision: agent.PermissionDeny,
			Reason:   "canceled while awaiting confirmation",
		}, ctx.Err()
	case item, ok := <-d.lineCh:
		if !ok {
			return agent.PermissionReply{
				Decision: agent.PermissionDeny,
				Reason:   "stdin closed while awaiting confirmation",
			}, nil
		}
		if item.err != nil {
			return agent.PermissionReply{
				Decision: agent.PermissionDeny,
				Reason:   item.err.Error(),
			}, item.err
		}
		ans := strings.ToLower(strings.TrimSpace(item.text))
		if ans == "y" || ans == "yes" {
			return agent.PermissionReply{Decision: agent.PermissionAllow}, nil
		}
		return agent.PermissionReply{
			Decision: agent.PermissionDeny,
			Reason:   "user declined confirmation",
		}, nil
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
			if tr.Notice != "" {
				fmt.Fprintf(r.stderr, "[notice] %s\n", tr.Notice)
			}
		}

	case agent.EventLimitReminder:
		r.finishTextLine()
		if lr := ev.LimitReminder; lr != nil {
			if lr.FinalStep {
				fmt.Fprintf(r.stderr, "[limit_reminder] final step (%d/%d): tools disabled, synthesizing final answer\n", lr.Step, lr.MaxSteps)
			} else {
				fmt.Fprintf(r.stderr, "[limit_reminder] step %d/%d (%d remaining): converging to final answer\n", lr.Step, lr.MaxSteps, lr.RemainingSteps)
			}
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

	case agent.EventTurnEnd:
		r.finishTextLine()
		if te := ev.TurnEnd; te != nil {
			if te.Usage != nil && !te.Usage.IsEmpty() {
				fmt.Fprintf(r.stderr, "[usage] %s\n", formatUsageSummary(te.Model, *te.Usage))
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
	if u.TotalTokens != nil {
		parts = append(parts, fmt.Sprintf("total=%d", *u.TotalTokens))
	}
	return strings.Join(parts, " ")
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

func buildAgentSystemPrompt(eff EffectiveConfig, extra string) string {
	var sections []string

	hasCoding := slices.Contains(eff.RegisteredModules, "fs") || slices.Contains(eff.RegisteredModules, "exec")
	hasMCP := slices.Contains(eff.RegisteredModules, "mcp")
	hasCustomModules := false
	for _, m := range eff.RegisteredModules {
		if m != "fs" && m != "exec" && m != "coding" && m != "mcp" && !strings.HasPrefix(m, "mcp/") {
			hasCustomModules = true
			break
		}
	}

	if hasCoding || hasMCP || hasCustomModules || eff.ModulesDir != "" {
		var sb strings.Builder
		sb.WriteString("You can call the run_code tool to execute JavaScript (with top-level await) in a persistent window.\n")
		sb.WriteString("Mounted modules available via require(...):\n")
		if hasCoding {
			wd := eff.WorkDir
			if wd == "" {
				wd = "."
			}
			var fsDesc string
			if eff.ConfineWorkDir {
				if len(eff.WorkDirs) > 1 {
					fsDesc = fmt.Sprintf("confined to workspaces %q", eff.WorkDirs)
				} else {
					fsDesc = fmt.Sprintf("confined to workspace %q", wd)
				}
			} else if len(eff.WorkDirs) > 1 {
				fsDesc = fmt.Sprintf("primary workspace %q, workspaces %q; cross-directory access allowed subject to sensitive-path guardrails", wd, eff.WorkDirs)
			} else {
				fsDesc = fmt.Sprintf("primary workspace %q; cross-directory access allowed subject to sensitive-path guardrails", wd)
			}
			sb.WriteString(fmt.Sprintf("- require(\"fs\") (%s; all methods return Promises, use await):\n", fsDesc))
			sb.WriteString("  - await fs.read(path, opts?) -> { path, content, bytes, truncated }\n")
			sb.WriteString("  - await fs.write(path, content) -> { path, bytes }\n")
			sb.WriteString("  - await fs.edit(path, target, replacement, opts?) -> { path, replacements }\n")
			sb.WriteString("  - await fs.list(dir?, opts?) -> [{ name, path, isDir, size }]\n")
			sb.WriteString("  - await fs.grep(pattern, opts?) -> [{ path, line, text }]\n")
			sb.WriteString("  - await fs.stat(path) -> { exists, isDir, size }\n")
			sb.WriteString("  - await fs.remove(path) -> { path, removed }\n")
			sb.WriteString("- require(\"exec\"):\n")
			sb.WriteString("  - await exec.run(cmd, args?, opts?) -> { exitCode, stdout, stderr, stdoutTruncated, stderrTruncated, timedOut, durationMs }\n")
			sb.WriteString("- require(\"coding\") -> { fs, exec, workdir }\n")
		}
		if hasMCP {
			sb.WriteString("- require(\"mcp\") -> { servers(), async tools(serverName), async call(serverName, toolName, args?) }\n")
			for _, srv := range eff.MCPServers {
				sb.WriteString(fmt.Sprintf("- require(\"mcp/%s\") -> { name, async tools(), async call(toolName, args?) }\n", srv.Name))
			}
		}
		if hasCustomModules {
			for _, m := range eff.RegisteredModules {
				if m != "fs" && m != "exec" && m != "coding" && m != "mcp" && !strings.HasPrefix(m, "mcp/") {
					sb.WriteString(fmt.Sprintf("- require(%q)\n", m))
				}
			}
		}
		if eff.ModulesDir != "" {
			sb.WriteString("- Virtual CommonJS modules from --modules-dir are also available via require(...).\n")
		}
		sections = append(sections, strings.TrimSpace(sb.String()))
	}

	if trimmed := strings.TrimSpace(extra); trimmed != "" {
		sections = append(sections, trimmed)
	}
	return strings.Join(sections, "\n\n")
}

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
