package subagent

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/doro/mode"
)

// ModuleName is the CommonJS specifier exposed ONLY on GUI/TUI hosts.
const ModuleName = "subagent"

// NewNativeModule constructs the discoverable `require("subagent")` native
// module with full help() metadata and structured error semantics.
func NewNativeModule(mgr *Manager) mode.NativeModule {
	ops := subagentOperations()
	scopedWrites := mgr.AllowsScopedWrites()
	modDesc := "Dispatch and manage isolated read-only subagent tasks in independent Sessions and VMs without polluting main-window variables or _/_n."
	spawnDetail := `Dispatch an isolated read-only subagent in an independent Session, VM, transcript, and cancel scope.
Provide either {code, inputs?} (JS task) or {prompt, model?, inputs?} (Agent task using single run_code tool).
Optional caps (bounded by host budget): title, timeoutMs, maxSteps, maxToolCalls, maxResultBytes.
Write capabilities, secrets/secret handles, cross-VM mutable references, recursive subagent dispatch, and DORO_NESTED bypasses are rejected.
Example: const t = subagent.spawn({title: "sum", code: "inputs.nums.reduce((a, b) => a + b, 0)", inputs: {nums: [1, 2, 3]}})`
	if scopedWrites {
		modDesc = "Dispatch and manage isolated subagent tasks (read-only by default, or host-approved scoped writes) in independent Sessions and VMs without polluting main-window variables or _/_n."
		spawnDetail = `Dispatch an isolated subagent in an independent Session, VM, transcript, and cancel scope.
Provide either {code, inputs?} (JS task) or {prompt, model?, inputs?} (Agent task using single run_code tool).
Tasks default to read-only. For scoped writes, pass {mode: "write", writePaths: [...]} or {mode: "write", isolatedWorkspace: true}; every mutating action requires host approval and cannot exceed parent HostCaps.
Optional caps (bounded by host budget): title, timeoutMs, maxSteps, maxToolCalls, maxResultBytes.
Secrets/secret handles, cross-VM mutable references, recursive subagent dispatch, and DORO_NESTED bypasses are rejected.
Example: const t = subagent.spawn({title: "sum", code: "inputs.nums.reduce((a, b) => a + b, 0)", inputs: {nums: [1, 2, 3]}})`
	}
	return mode.NativeModule{
		Name:        ModuleName,
		Description: modDesc,
		Discover: func() []mode.Operation {
			return slices.Clone(ops)
		},
		Exports: map[string]any{
			"spawn": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "subagent.spawn",
				Sync:        true,
				MinArgs:     1,
				MaxArgs:     1,
				Description: "subagent.spawn(opts) -> {id, title, status, mode, readonly, created_at, budget}",
				Detail:      spawnDetail,
			}, func(ctx context.Context, args []any) (any, error) {
				req, err := parseSpawnOptions(args[0])
				if err != nil {
					return nil, err
				}
				snap, err := mgr.Spawn(ctx, req)
				if err != nil {
					return nil, err
				}
				out := snapshotToJS(snap)
				b := mgr.Budget()
				out["budget"] = map[string]any{
					"max_concurrent":   b.MaxConcurrent,
					"max_steps":        b.MaxSteps,
					"max_tool_calls":   b.MaxToolCalls,
					"max_duration_ms":  b.MaxDuration.Milliseconds(),
					"max_result_bytes": b.MaxResultBytes,
				}
				return out, nil
			}),

			"list": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "subagent.list",
				Sync:        true,
				MaxArgs:     1,
				Description: "subagent.list(opts?) -> [{id, title, status, readonly, ...}]",
				Detail: `List tracked subagent tasks (and read-only archived task snapshots) without modifying main-window state.
Optional opts: {status?: "running"|"completed"|"failed"|"canceled"|"timeout", includeArchived?: boolean}.
Example: subagent.list({status: "running"})`,
			}, func(_ context.Context, args []any) (any, error) {
				var filterStatus string
				includeArchived := true
				if len(args) == 1 && args[0] != nil {
					opts, ok := args[0].(map[string]any)
					if !ok {
						return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", "list(opts?) expects an object")
					}
					for k, v := range opts {
						switch k {
						case "status":
							s, ok := v.(string)
							if !ok {
								return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", "list opts.status must be a string")
							}
							filterStatus = strings.ToLower(strings.TrimSpace(s))
						case "includeArchived", "include_archived":
							b, ok := v.(bool)
							if !ok {
								return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", "list opts.includeArchived must be a boolean")
							}
							includeArchived = b
						default:
							return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("unknown list option %q", k))
						}
					}
				}
				snaps := mgr.List()
				items := make([]any, 0, len(snaps))
				for _, snap := range snaps {
					if !includeArchived && snap.Archived {
						continue
					}
					if filterStatus != "" && string(snap.Status) != filterStatus {
						continue
					}
					items = append(items, snapshotToJS(snap))
				}
				return items, nil
			}),

			"status": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "subagent.status",
				Sync:        true,
				MinArgs:     1,
				MaxArgs:     1,
				Description: "subagent.status(id) -> {id, title, status, readonly, duration_ms, ...}",
				Detail: `Query the current immutable status snapshot of one subagent task by id (or task handle object).
Example: subagent.status(t.id)`,
			}, func(_ context.Context, args []any) (any, error) {
				id, err := extractTaskID(args[0])
				if err != nil {
					return nil, err
				}
				snap, err := mgr.Status(id)
				if err != nil {
					return nil, err
				}
				return snapshotToJS(snap), nil
			}),

			"open": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "subagent.open",
				Sync:        true,
				MinArgs:     1,
				MaxArgs:     1,
				Description: "subagent.open(id) -> {id, title, status, opened, transcript_count, ...}",
				Detail: `Request the host GUI/TUI to open the subagent task's independent sub-window transcript view and return its current status summary.
Example: subagent.open(t.id)`,
			}, func(_ context.Context, args []any) (any, error) {
				id, err := extractTaskID(args[0])
				if err != nil {
					return nil, err
				}
				snap, opened, err := mgr.Open(id)
				if err != nil {
					return nil, err
				}
				out := snapshotToJS(snap)
				out["opened"] = opened
				return out, nil
			}),

			"transcript": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "subagent.transcript",
				Sync:        true,
				MinArgs:     1,
				MaxArgs:     2,
				Description: "subagent.transcript(id, opts?) -> {id, status, total, offset, limit, entries: [...]}",
				Detail: `Read bounded, read-only transcript entries from a subagent's isolated sub-window without printing them into the main window.
Optional opts: {offset?: number, limit?: number}.
Example: subagent.transcript(t.id, {limit: 20})`,
			}, func(_ context.Context, args []any) (any, error) {
				id, err := extractTaskID(args[0])
				if err != nil {
					return nil, err
				}
				offset := 0
				limit := 0
				if len(args) == 2 && args[1] != nil {
					opts, ok := args[1].(map[string]any)
					if !ok {
						return nil, newError(CodeInvalidArgument, ErrInvalidArgument, id, "transcript opts must be an object")
					}
					for k, v := range opts {
						switch k {
						case "offset":
							n, err := parseNonNegInt(v, "offset")
							if err != nil {
								return nil, err
							}
							offset = n
						case "limit":
							n, err := parseNonNegInt(v, "limit")
							if err != nil {
								return nil, err
							}
							limit = n
						default:
							return nil, newError(CodeInvalidArgument, ErrInvalidArgument, id, fmt.Sprintf("unknown transcript option %q", k))
						}
					}
				}
				entries, total, snap, err := mgr.Transcript(id, offset, limit)
				if err != nil {
					return nil, err
				}
				jsEntries := make([]any, 0, len(entries))
				for _, e := range entries {
					item := map[string]any{
						"seq":       e.Seq,
						"timestamp": e.Timestamp.UTC().Format(time.RFC3339Nano),
						"kind":      e.Kind,
						"text":      e.Text,
					}
					if e.Actor != "" {
						item["actor"] = e.Actor
					}
					if e.Status != "" {
						item["status"] = e.Status
					}
					if e.Duration > 0 {
						item["duration_ms"] = e.Duration
					}
					jsEntries = append(jsEntries, item)
				}
				effLimit := limit
				if effLimit <= 0 {
					effLimit = mgr.Budget().MaxTranscriptItems
				}
				return map[string]any{
					"id":       snap.ID,
					"title":    snap.Title,
					"status":   string(snap.Status),
					"readonly": snap.ReadOnly,
					"archived": snap.Archived,
					"total":    total,
					"offset":   offset,
					"limit":    effLimit,
					"entries":  jsEntries,
				}, nil
			}),

			"wait": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "subagent.wait",
				Sync:        false,
				MinArgs:     1,
				MaxArgs:     2,
				Description: "await subagent.wait(id, opts?) -> {id, status, ok, value, has_result, error, ...}",
				Detail: `Await a subagent task until completion, failure, cancellation, timeout, or optional opts.timeoutMs.
Returns the bounded JSON result once as a normal parent-turn value without mutating unrelated parent variables.
Example: const r = await subagent.wait(t.id, {timeoutMs: 10000})`,
			}, func(ctx context.Context, args []any) (any, error) {
				id, err := extractTaskID(args[0])
				if err != nil {
					return nil, err
				}
				var timeout time.Duration
				if len(args) == 2 && args[1] != nil {
					opts, ok := args[1].(map[string]any)
					if !ok {
						return nil, newError(CodeInvalidArgument, ErrInvalidArgument, id, "wait opts must be an object")
					}
					for k, v := range opts {
						switch k {
						case "timeoutMs", "timeout_ms":
							ms, err := parseNonNegInt(v, k)
							if err != nil {
								return nil, err
							}
							timeout = time.Duration(ms) * time.Millisecond
						default:
							return nil, newError(CodeInvalidArgument, ErrInvalidArgument, id, fmt.Sprintf("unknown wait option %q", k))
						}
					}
				}
				res, err := mgr.Wait(ctx, id, timeout)
				if err != nil {
					return nil, err
				}
				return taskResultToJS(res), nil
			}),

			"result": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "subagent.result",
				Sync:        true,
				MinArgs:     1,
				MaxArgs:     1,
				Description: "subagent.result(id) -> {id, status, ok, value, has_result, error, ...}",
				Detail: `Explicitly retrieve the bounded JSON result of a finished subagent task without blocking.
Throws subagent[task_not_ready] if the task is still running.
Example: const r = subagent.result(t.id)`,
			}, func(_ context.Context, args []any) (any, error) {
				id, err := extractTaskID(args[0])
				if err != nil {
					return nil, err
				}
				res, err := mgr.Result(id)
				if err != nil {
					return nil, err
				}
				return taskResultToJS(res), nil
			}),

			"cancel": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "subagent.cancel",
				Sync:        true,
				MinArgs:     1,
				MaxArgs:     2,
				Description: "subagent.cancel(id, opts?) -> {id, previous_status, status, canceled}",
				Detail: `Cancel one subagent task's independent cancel scope without affecting sibling tasks or the parent VM.
Optional second arg: reason string or {reason?: string}.
Example: subagent.cancel(t.id, {reason: "no longer needed"})`,
			}, func(_ context.Context, args []any) (any, error) {
				id, err := extractTaskID(args[0])
				if err != nil {
					return nil, err
				}
				reason := ""
				if len(args) == 2 && args[1] != nil {
					switch r := args[1].(type) {
					case string:
						reason = r
					case map[string]any:
						for k, v := range r {
							if k == "reason" {
								s, ok := v.(string)
								if !ok {
									return nil, newError(CodeInvalidArgument, ErrInvalidArgument, id, "cancel opts.reason must be a string")
								}
								reason = s
							} else {
								return nil, newError(CodeInvalidArgument, ErrInvalidArgument, id, fmt.Sprintf("unknown cancel option %q", k))
							}
						}
					default:
						return nil, newError(CodeInvalidArgument, ErrInvalidArgument, id, "cancel second argument must be a string or {reason}")
					}
				}
				prev, cur, canceled, err := mgr.Cancel(id, reason)
				if err != nil {
					return nil, err
				}
				return map[string]any{
					"id":              id,
					"previous_status": string(prev),
					"status":          string(cur),
					"canceled":        canceled,
				}, nil
			}),
		},
	}
}

func subagentOperations() []mode.Operation {
	return []mode.Operation{
		{
			Source:   ModuleName,
			Name:     "spawn",
			Summary:  "subagent.spawn(opts) -> {id, title, status, mode, readonly, created_at, budget}",
			Keywords: []string{"subagent", "spawn", "dispatch", "task", "parallel", "readonly"},
			Detail:   "Dispatch an isolated read-only subagent in an independent Session, VM, transcript, and cancel scope.",
		},
		{
			Source:   ModuleName,
			Name:     "list",
			Summary:  "subagent.list(opts?) -> [{id, title, status, readonly, ...}]",
			Keywords: []string{"subagent", "list", "tasks", "query"},
			Detail:   "List tracked subagent tasks and read-only archived task snapshots without modifying main-window state.",
		},
		{
			Source:   ModuleName,
			Name:     "status",
			Summary:  "subagent.status(id) -> {id, title, status, readonly, duration_ms, ...}",
			Keywords: []string{"subagent", "status", "query", "task"},
			Detail:   "Query the current immutable status snapshot of one subagent task.",
		},
		{
			Source:   ModuleName,
			Name:     "open",
			Summary:  "subagent.open(id) -> {id, title, status, opened, transcript_count, ...}",
			Keywords: []string{"subagent", "open", "inspect", "subwindow", "transcript"},
			Detail:   "Open the subagent task's independent sub-window transcript view in the host GUI/TUI.",
		},
		{
			Source:   ModuleName,
			Name:     "transcript",
			Summary:  "subagent.transcript(id, opts?) -> {id, status, total, offset, limit, entries}",
			Keywords: []string{"subagent", "transcript", "logs", "inspect"},
			Detail:   "Read bounded, read-only transcript entries from a subagent's isolated sub-window.",
		},
		{
			Source:   ModuleName,
			Name:     "wait",
			Summary:  "await subagent.wait(id, opts?) -> {id, status, ok, value, has_result, error, ...}",
			Keywords: []string{"subagent", "wait", "await", "result"},
			Detail:   "Await a subagent task until completion, failure, cancellation, timeout, or opts.timeoutMs.",
		},
		{
			Source:   ModuleName,
			Name:     "result",
			Summary:  "subagent.result(id) -> {id, status, ok, value, has_result, error, ...}",
			Keywords: []string{"subagent", "result", "retrieve", "output"},
			Detail:   "Explicitly retrieve the bounded JSON result of a completed subagent task without blocking.",
		},
		{
			Source:   ModuleName,
			Name:     "cancel",
			Summary:  "subagent.cancel(id, opts?) -> {id, previous_status, status, canceled}",
			Keywords: []string{"subagent", "cancel", "abort", "stop"},
			Detail:   "Cancel one subagent task's independent cancel scope without affecting sibling tasks or the parent VM.",
		},
	}
}

func parseSpawnOptions(raw any) (SpawnRequest, error) {
	opts, ok := raw.(map[string]any)
	if !ok || opts == nil {
		return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "spawn(opts) requires a plain options object")
	}
	var req SpawnRequest
	var sawPrompt, sawTask bool
	for k, v := range opts {
		switch k {
		case "title":
			s, ok := v.(string)
			if !ok {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.title must be a string")
			}
			req.Title = s
		case "code":
			s, ok := v.(string)
			if !ok {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.code must be a string")
			}
			req.Code = s
		case "prompt":
			s, ok := v.(string)
			if !ok {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.prompt must be a string")
			}
			if sawTask {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "specify either opts.prompt or opts.task, not both")
			}
			sawPrompt = true
			req.Prompt = s
		case "task":
			s, ok := v.(string)
			if !ok {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.task must be a string")
			}
			if sawPrompt {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "specify either opts.prompt or opts.task, not both")
			}
			sawTask = true
			req.Prompt = s
		case "model":
			s, ok := v.(string)
			if !ok {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.model must be a string")
			}
			req.Model = s
		case "inputs":
			if v == nil {
				continue
			}
			m, ok := v.(map[string]any)
			if !ok {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.inputs must be a plain JSON object")
			}
			req.Inputs = m
		case "mode":
			s, ok := v.(string)
			if !ok {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.mode must be a string")
			}
			req.Mode = CapabilityMode(strings.ToLower(strings.TrimSpace(s)))
		case "capabilities":
			arr, ok := v.([]any)
			if !ok {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.capabilities must be an array of strings")
			}
			caps := make([]string, 0, len(arr))
			for _, item := range arr {
				s, ok := item.(string)
				if !ok {
					return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.capabilities entries must be strings")
				}
				caps = append(caps, s)
			}
			req.RequestedCaps = caps
		case "writePaths", "write_paths":
			arr, ok := v.([]any)
			if !ok {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.writePaths must be an array of strings")
			}
			paths := make([]string, 0, len(arr))
			for _, item := range arr {
				s, ok := item.(string)
				if !ok {
					return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.writePaths entries must be strings")
				}
				paths = append(paths, s)
			}
			req.WritePaths = paths
		case "isolatedWorkspace", "isolated_workspace":
			b, ok := v.(bool)
			if !ok {
				return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "opts.isolatedWorkspace must be a boolean")
			}
			req.IsolatedWorkspace = b
		case "timeoutMs", "timeout_ms":
			ms, err := parseNonNegInt(v, k)
			if err != nil {
				return SpawnRequest{}, err
			}
			req.Timeout = time.Duration(ms) * time.Millisecond
		case "maxSteps", "max_steps":
			n, err := parseNonNegInt(v, k)
			if err != nil {
				return SpawnRequest{}, err
			}
			req.MaxSteps = n
		case "maxToolCalls", "max_tool_calls":
			n, err := parseNonNegInt(v, k)
			if err != nil {
				return SpawnRequest{}, err
			}
			req.MaxToolCalls = n
		case "maxResultBytes", "max_result_bytes":
			n, err := parseNonNegInt(v, k)
			if err != nil {
				return SpawnRequest{}, err
			}
			req.MaxResultBytes = n

		// Explicit anti-escalation & nesting-bypass rejections:
		case "allowNested", "allow_nested", "bypassNesting", "bypass_nesting", "DORO_NESTED", "DORO_NESTING_DEPTH":
			return SpawnRequest{}, newError(CodeNestingForbidden, ErrNestingForbidden, "", fmt.Sprintf("option %q cannot bypass DORO_NESTED recursion guards", k))
		case "write", "allowWrite", "allow_write":
			if b, ok := v.(bool); ok && !b {
				continue
			}
			return SpawnRequest{}, newError(CodeReadOnlyViolation, ErrReadOnlyViolation, "", fmt.Sprintf("option %q is forbidden in read-only subagent mode", k))
		case "secretEnv", "secret_env", "secrets":
			return SpawnRequest{}, newError(CodeSecretRejected, ErrSecretRejected, "", fmt.Sprintf("option %q cannot transfer secrets across subagent VM boundary", k))
		case "trustMode", "trust_mode", "approval", "unlimited", "inheritParentVM", "inherit_parent_vm", "shareVM", "share_vm", "env":
			return SpawnRequest{}, newError(CodeEscalationDenied, ErrEscalationDenied, "", fmt.Sprintf("option %q is forbidden: subagents cannot escalate host authority or inherit parent VM/env", k))
		default:
			return SpawnRequest{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("unknown spawn option %q", k))
		}
	}
	return req, nil
}

func extractTaskID(raw any) (string, error) {
	switch v := raw.(type) {
	case string:
		id := strings.TrimSpace(v)
		if id == "" {
			return "", newError(CodeInvalidArgument, ErrInvalidArgument, "", "task id must be a non-empty string")
		}
		return id, nil
	case map[string]any:
		idVal, ok := v["id"].(string)
		if !ok || strings.TrimSpace(idVal) == "" {
			return "", newError(CodeInvalidArgument, ErrInvalidArgument, "", "task handle object must contain a non-empty string id")
		}
		return strings.TrimSpace(idVal), nil
	default:
		return "", newError(CodeInvalidArgument, ErrInvalidArgument, "", "task id must be a string or task handle object")
	}
}

func parseNonNegInt(raw any, field string) (int, error) {
	switch n := raw.(type) {
	case int:
		if n < 0 {
			return 0, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("%s must be non-negative", field))
		}
		return n, nil
	case int64:
		if n < 0 || n > math.MaxInt32 {
			return 0, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("%s out of valid range", field))
		}
		return int(n), nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < 0 || n > math.MaxInt32 {
			return 0, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("%s must be a non-negative integer", field))
		}
		return int(n), nil
	default:
		return 0, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("%s must be a non-negative integer", field))
	}
}

func snapshotToJS(s TaskSnapshot) map[string]any {
	out := map[string]any{
		"id":               s.ID,
		"title":            s.Title,
		"mode":             string(s.Mode),
		"readonly":         s.ReadOnly,
		"status":           string(s.Status),
		"created_at":       s.CreatedAt.UTC().Format(time.RFC3339Nano),
		"duration_ms":      s.DurationMs,
		"steps":            s.Steps,
		"tool_calls":       s.ToolCalls,
		"transcript_count": s.TranscriptCount,
		"has_result":       s.HasResult,
		"archived":         s.Archived,
	}
	if s.Dispatcher != "" {
		out["dispatcher"] = s.Dispatcher
	}
	if s.ParentSessionID != "" {
		out["parent_session_id"] = s.ParentSessionID
	}
	if s.ChildSessionID != "" {
		out["child_session_id"] = s.ChildSessionID
	}
	if s.Model != "" {
		out["model"] = s.Model
	}
	if !s.StartedAt.IsZero() {
		out["started_at"] = s.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	if !s.EndedAt.IsZero() {
		out["ended_at"] = s.EndedAt.UTC().Format(time.RFC3339Nano)
	}
	if s.ResultPreview != "" {
		out["result_preview"] = s.ResultPreview
	}
	if s.Error != nil {
		out["error"] = map[string]any{
			"code":    string(s.Error.Code),
			"message": s.Error.Message,
		}
	}
	return out
}

func taskResultToJS(r TaskResult) map[string]any {
	out := map[string]any{
		"id":          r.ID,
		"title":       r.Title,
		"status":      string(r.Status),
		"ok":          r.OK,
		"readonly":    r.ReadOnly,
		"has_result":  r.HasResult,
		"truncated":   r.Truncated,
		"duration_ms": r.DurationMs,
		"steps":       r.Steps,
		"tool_calls":  r.ToolCalls,
	}
	if r.HasResult {
		out["value"] = r.Value
		out["value_bytes"] = r.ValueBytes
	} else {
		out["value"] = nil
	}
	if r.Error != nil {
		out["error"] = map[string]any{
			"code":    string(r.Error.Code),
			"message": r.Error.Message,
		}
	} else {
		out["error"] = nil
	}
	return out
}

// --- Registry overlays (GUI/TUI opt-in mount + child recursive deny) ---

// NewRegistryOverlay wraps base to expose `require("subagent")` with full
// discovery & help() metadata. Only GUI and TUI hosts should apply this overlay;
// MCP and ACP hosts MUST NOT call it.
func NewRegistryOverlay(base mode.ModuleRegistry, mgr *Manager) mode.ModuleRegistry {
	if mgr == nil {
		return base
	}
	mod := NewNativeModule(mgr)
	return &subagentOverlayRegistry{
		base: base,
		mod:  mod,
	}
}

type subagentOverlayRegistry struct {
	base mode.ModuleRegistry
	mod  mode.NativeModule
}

func (r *subagentOverlayRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if name == ModuleName {
		cp := r.mod
		return &cp, true
	}
	if r.base != nil {
		return r.base.LookupNative(name)
	}
	return nil, false
}

func (r *subagentOverlayRegistry) LoadSource(virtualPath string) ([]byte, error) {
	if r.base != nil {
		return r.base.LoadSource(virtualPath)
	}
	return nil, mode.ErrModuleNotFound
}

func (r *subagentOverlayRegistry) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	return mode.LoadSourceWithOrigin(r.base, virtualPath)
}

func (r *subagentOverlayRegistry) ListNative() []string {
	var out []string
	if r.base != nil {
		out = append(out, r.base.ListNative()...)
	}
	if !slices.Contains(out, ModuleName) {
		out = append(out, ModuleName)
	}
	slices.Sort(out)
	return out
}

func (r *subagentOverlayRegistry) ListAvailable() []mode.ModuleInfo {
	var out []mode.ModuleInfo
	if r.base != nil {
		out = append(out, mode.ModuleCandidates(r.base)...)
	}
	has := false
	for _, info := range out {
		if info.Name == ModuleName && info.Kind == "native" {
			has = true
			break
		}
	}
	if !has {
		out = append(out, mode.ModuleInfo{
			Name:        ModuleName,
			Kind:        "native",
			Description: r.mod.Description,
		})
	}
	slices.SortFunc(out, func(a, b mode.ModuleInfo) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.Kind, b.Kind)
	})
	return out
}

func (r *subagentOverlayRegistry) UnwrapModuleSources() mode.ModuleRegistry { return r.base }
func (r *subagentOverlayRegistry) UnwrapInMemoryHelp() mode.ModuleRegistry  { return r.base }
func (r *subagentOverlayRegistry) CatalogNativeSource(owner mode.ModuleRegistry, name string) mode.ModuleRegistry {
	if owner != r || name == ModuleName {
		return nil
	}
	return r.base
}

// DenySubagentRegistry wraps base so a child subagent VM can NEVER load,
// discover, or enumerate the "subagent" module (structural anti-recursion).
func DenySubagentRegistry(base mode.ModuleRegistry) mode.ModuleRegistry {
	if base == nil {
		return nil
	}
	if _, already := base.(*subagentDenyRegistry); already {
		return base
	}
	return &subagentDenyRegistry{base: base}
}

type subagentDenyRegistry struct {
	base mode.ModuleRegistry
}

func (r *subagentDenyRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	if name == ModuleName {
		return nil, false
	}
	return r.base.LookupNative(name)
}

func (r *subagentDenyRegistry) LoadSource(virtualPath string) ([]byte, error) {
	return r.base.LoadSource(virtualPath)
}

func (r *subagentDenyRegistry) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	return mode.LoadSourceWithOrigin(r.base, virtualPath)
}

func (r *subagentDenyRegistry) ListNative() []string {
	var out []string
	for _, name := range r.base.ListNative() {
		if name != ModuleName {
			out = append(out, name)
		}
	}
	return out
}

func (r *subagentDenyRegistry) ListAvailable() []mode.ModuleInfo {
	var out []mode.ModuleInfo
	for _, info := range mode.ModuleCandidates(r.base) {
		if info.Name == ModuleName {
			continue
		}
		out = append(out, info)
	}
	return out
}

func (r *subagentDenyRegistry) UnwrapModuleSources() mode.ModuleRegistry { return r.base }
func (r *subagentDenyRegistry) UnwrapInMemoryHelp() mode.ModuleRegistry  { return r.base }
func (r *subagentDenyRegistry) CatalogNativeSource(owner mode.ModuleRegistry, name string) mode.ModuleRegistry {
	if owner != r || name == ModuleName {
		return nil
	}
	return r.base
}
