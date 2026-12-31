// Package subagent implements independent, isolated subagent execution for
// GUI and TUI hosts (#456).
//
// Each subagent runs in its own *mode.Session, JS VM, transcript, and cancel
// scope. In #456 (Phase 1), subagent tasks are strictly read-only; clean
// WritePolicy and ApprovalBridge extension points are provided so #457 can
// enable cross-task approvals and file-write conflict protection without
// breaking the JS API or Manager contracts.
//
// Security invariants enforced across the VM boundary:
//   - Only pure JSON / structured-clone values cross input and result boundaries.
//   - Mutable cross-VM references (functions, Symbols, Proxies, host handles),
//     secret handles/markers, and registered secret literals are rejected.
//   - Recursive subagent dispatch is structurally forbidden (child VMs never
//     receive the "subagent" module).
//   - DORO_NESTED / DORO_NESTING_DEPTH recursion guards cannot be bypassed.
package subagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// Default and hard-cap budget constants for subagent execution.
const (
	DefaultMaxConcurrent      = 4
	HardMaxConcurrent         = 16
	DefaultMaxSteps           = 12
	HardMaxSteps              = 64
	DefaultMaxToolCalls       = 24
	HardMaxToolCalls          = 128
	DefaultMaxDuration        = 2 * time.Minute
	HardMaxDuration           = 10 * time.Minute
	DefaultToolTimeout        = 30 * time.Second
	DefaultMaxInputBytes      = 64 * 1024
	DefaultMaxInputDepth      = 16
	DefaultMaxResultBytes     = mode.DefaultMaxResultBytes // 64 KiB
	DefaultMaxResultDepth     = 16
	DefaultMaxLogBytes        = 32 * 1024
	DefaultMaxTranscriptItems = 256
	DefaultMaxTasksRetained   = 64
)

// EnvNested and EnvNestingDepth mirror internal/cli nesting guard markers so
// internal/subagent has zero dependency cycle with internal/cli.
const (
	EnvNested       = "DORO_NESTED"
	EnvNestingDepth = "DORO_NESTING_DEPTH"
)

// Sentinel error categories for structured JS and Go error semantics.
var (
	ErrInvalidArgument    = errors.New("subagent: invalid argument")
	ErrTaskNotFound       = errors.New("subagent: task not found")
	ErrTaskNotReady       = errors.New("subagent: task not ready")
	ErrConcurrencyLimit   = errors.New("subagent: concurrency limit reached")
	ErrReadOnlyViolation  = errors.New("subagent: write capability rejected in read-only mode")
	ErrEscalationDenied   = errors.New("subagent: authority escalation denied")
	ErrSecretRejected     = errors.New("subagent: secret or secret handle cannot cross VM boundary")
	ErrRecursionForbidden = errors.New("subagent: recursive subagent dispatch is forbidden")
	ErrNestingForbidden   = errors.New("subagent: nested dispatch blocked by DORO_NESTED guard")
	ErrBudgetExceeded     = errors.New("subagent: budget exceeded")
	ErrResultTooLarge     = errors.New("subagent: result exceeds maximum byte budget")
	ErrManagerClosed      = errors.New("subagent: manager closed")
	ErrNoModelConfigured  = errors.New("subagent: no model configured for prompt task")
	ErrWaitTimeout        = errors.New("subagent: wait timed out")
	ErrStaleApproval      = errors.New("subagent: stale or mismatched approval rejected")
	ErrApprovalRevoked    = errors.New("subagent: approval request revoked")
	ErrNoApprovalChannel  = errors.New("subagent: no host approval channel available")
	ErrWriteConflict      = errors.New("subagent: concurrent file write conflict detected")
)

// ErrorCode identifies a machine-readable structured error code exposed to JS.
type ErrorCode string

const (
	CodeInvalidArgument    ErrorCode = "invalid_argument"
	CodeTaskNotFound       ErrorCode = "task_not_found"
	CodeTaskNotReady       ErrorCode = "task_not_ready"
	CodeConcurrencyLimit   ErrorCode = "concurrency_limit"
	CodeReadOnlyViolation  ErrorCode = "readonly_violation"
	CodeEscalationDenied   ErrorCode = "escalation_denied"
	CodeSecretRejected     ErrorCode = "secret_rejected"
	CodeRecursionForbidden ErrorCode = "recursion_forbidden"
	CodeNestingForbidden   ErrorCode = "nesting_forbidden"
	CodeBudgetExceeded     ErrorCode = "budget_exceeded"
	CodeResultTooLarge     ErrorCode = "result_too_large"
	CodeManagerClosed      ErrorCode = "manager_closed"
	CodeNoModelConfigured  ErrorCode = "no_model_configured"
	CodeWaitTimeout        ErrorCode = "wait_timeout"
	CodeTaskFailed         ErrorCode = "task_failed"
	CodeTaskCanceled       ErrorCode = "task_canceled"
	CodeTaskTimeout        ErrorCode = "task_timeout"
	CodeStaleApproval      ErrorCode = "stale_approval"
	CodeApprovalRevoked    ErrorCode = "approval_revoked"
	CodeNoApprovalChannel  ErrorCode = "no_approval_channel"
	CodeWriteConflict      ErrorCode = "write_conflict"
)

// Error is a structured subagent error that preserves Go sentinel unwrapping
// and surfaces a stable machine-readable code in JS error messages.
type Error struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
	TaskID  string    `json:"task_id,omitempty"`
	Cause   error     `json:"-"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.TaskID != "" {
		return fmt.Sprintf("subagent[%s] (%s): %s", e.Code, e.TaskID, e.Message)
	}
	return fmt.Sprintf("subagent[%s]: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func newError(code ErrorCode, cause error, taskID, msg string) *Error {
	return &Error{
		Code:    code,
		Message: msg,
		TaskID:  taskID,
		Cause:   cause,
	}
}

// CapabilityMode controls the requested execution privilege mode for a subagent.
type CapabilityMode string

const (
	// CapabilityReadOnly restricts the subagent to strictly read-only capabilities.
	// This is the sole mode enabled by default in #456.
	CapabilityReadOnly CapabilityMode = "readonly"

	// CapabilityWrite requests write capabilities, gated by WritePolicy and
	// ApprovalBridge (disabled by default in #456; wired in #457).
	CapabilityWrite CapabilityMode = "write"
)

// WritePolicyRequest describes a subagent's requested write/capability scope
// evaluated by WritePolicy before spawning the child VM (#457 hook point).
type WritePolicyRequest struct {
	TaskID            string
	ParentSessionID   string
	Dispatcher        string
	RequestedMode     CapabilityMode
	RequestedCaps     []string
	WritePaths        []string
	IsolatedWorkspace bool
}

// WritePolicyDecision is the host policy verdict returned by WritePolicy.
type WritePolicyDecision struct {
	Allowed              bool
	Reason               string
	AllowedWritePaths    []string
	IsolatedWorkspaceDir string
	ApprovalRequired     bool
}

// WritePolicy governs whether a subagent may acquire write capabilities.
//
// In #456, ReadOnlyWritePolicy is used by default and rejects all write or
// mutating capability requests. Issue #457 plugs in cross-task write-conflict
// detection and scoped workspace isolation via this interface without changing
// Manager or JS API signatures.
type WritePolicy interface {
	EvaluateWrite(ctx context.Context, req WritePolicyRequest) (WritePolicyDecision, error)
}

// WritePolicyFunc adapts a function to WritePolicy.
type WritePolicyFunc func(ctx context.Context, req WritePolicyRequest) (WritePolicyDecision, error)

// EvaluateWrite invokes f.
func (f WritePolicyFunc) EvaluateWrite(ctx context.Context, req WritePolicyRequest) (WritePolicyDecision, error) {
	return f(ctx, req)
}

// ReadOnlyWritePolicy is the default #456 Phase-1 WritePolicy: it permits only
// strictly read-only subagent tasks and rejects all write/mutating requests
// until #457 wires cross-task approval and file-write conflict protection.
type ReadOnlyWritePolicy struct{}

// EvaluateWrite rejects any non-readonly mode, write paths, isolated workspace, or mutating caps.
func (ReadOnlyWritePolicy) EvaluateWrite(_ context.Context, req WritePolicyRequest) (WritePolicyDecision, error) {
	if req.RequestedMode == "" || req.RequestedMode == CapabilityReadOnly {
		if len(req.WritePaths) == 0 && len(req.RequestedCaps) == 0 && !req.IsolatedWorkspace {
			return WritePolicyDecision{Allowed: true, Reason: "read-only mode"}, nil
		}
		for _, capName := range req.RequestedCaps {
			if !isReadOnlyCapabilityName(capName) {
				return WritePolicyDecision{
					Allowed: false,
					Reason:  fmt.Sprintf("capability %q is forbidden in read-only subagent mode (write capabilities require #457 write policy)", capName),
				}, nil
			}
		}
		if len(req.WritePaths) > 0 {
			return WritePolicyDecision{
				Allowed: false,
				Reason:  "writePaths cannot be granted in read-only subagent mode (requires #457 write policy)",
			}, nil
		}
		if req.IsolatedWorkspace {
			return WritePolicyDecision{
				Allowed: false,
				Reason:  "isolatedWorkspace cannot be granted in read-only subagent mode (requires #457 write policy)",
			}, nil
		}
		return WritePolicyDecision{Allowed: true, Reason: "read-only mode"}, nil
	}
	return WritePolicyDecision{
		Allowed: false,
		Reason:  fmt.Sprintf("mode %q is disabled: subagents are restricted to read-only tasks until #457 cross-task approval and write-conflict protection are enabled", req.RequestedMode),
	}, nil
}

// TaskApprovalRequest binds a dispatch-time child action to its originating
// subagent task, dispatcher, VM generation, target path, impact scope, args
// hash, and captured file/scope precondition (#457).
type TaskApprovalRequest struct {
	RequestID        string            `json:"request_id,omitempty"`
	TaskID           string            `json:"task_id"`
	TaskTitle        string            `json:"task_title,omitempty"`
	ParentSessionID  string            `json:"parent_session_id,omitempty"`
	Dispatcher       string            `json:"dispatcher,omitempty"`
	VMGeneration     int               `json:"vm_generation"`
	Action           approval.Action   `json:"action"`
	TargetPath       string            `json:"target_path,omitempty"`
	ResolvedPath     string            `json:"-"`
	ImpactScope      string            `json:"impact_scope,omitempty"`
	ArgsHash         string            `json:"args_hash,omitempty"`
	Precondition     string            `json:"precondition,omitempty"`
	AllowedScope     []string          `json:"allowed_scope,omitempty"`
	FilePrecondition *FilePrecondition `json:"file_precondition,omitempty"`
}

// ApprovalBridge forwards dispatch-time subagent approvals to the host
// independently of whether the parent VM is blocked in await subagent.wait() (#457).
//
// In #456, a nil ApprovalBridge causes any mutating dispatch inside a child VM
// to fail closed under approval.ModeReadOnly.
type ApprovalBridge interface {
	DecideTaskAction(ctx context.Context, req TaskApprovalRequest) (approval.Reply, error)
}

// ApprovalBridgeFunc adapts a function to ApprovalBridge.
type ApprovalBridgeFunc func(ctx context.Context, req TaskApprovalRequest) (approval.Reply, error)

// DecideTaskAction invokes f.
func (f ApprovalBridgeFunc) DecideTaskAction(ctx context.Context, req TaskApprovalRequest) (approval.Reply, error) {
	return f(ctx, req)
}

// Budget configures strict resource and execution caps for subagents.
type Budget struct {
	MaxConcurrent      int
	MaxSteps           int
	MaxToolCalls       int
	MaxDuration        time.Duration
	ToolTimeout        time.Duration
	MaxInputBytes      int
	MaxInputDepth      int
	MaxResultBytes     int
	MaxResultDepth     int
	MaxLogBytes        int
	MaxTranscriptItems int
	MaxTasksRetained   int
}

// DefaultBudget returns safe default subagent budgets.
func DefaultBudget() Budget {
	return Budget{
		MaxConcurrent:      DefaultMaxConcurrent,
		MaxSteps:           DefaultMaxSteps,
		MaxToolCalls:       DefaultMaxToolCalls,
		MaxDuration:        DefaultMaxDuration,
		ToolTimeout:        DefaultToolTimeout,
		MaxInputBytes:      DefaultMaxInputBytes,
		MaxInputDepth:      DefaultMaxInputDepth,
		MaxResultBytes:     DefaultMaxResultBytes,
		MaxResultDepth:     DefaultMaxResultDepth,
		MaxLogBytes:        DefaultMaxLogBytes,
		MaxTranscriptItems: DefaultMaxTranscriptItems,
		MaxTasksRetained:   DefaultMaxTasksRetained,
	}
}

// Normalize fills zero defaults and clamps fields within hard upper bounds.
func (b Budget) Normalize() Budget {
	def := DefaultBudget()
	if b.MaxConcurrent <= 0 {
		b.MaxConcurrent = def.MaxConcurrent
	}
	if b.MaxConcurrent > HardMaxConcurrent {
		b.MaxConcurrent = HardMaxConcurrent
	}
	if b.MaxSteps <= 0 {
		b.MaxSteps = def.MaxSteps
	}
	if b.MaxSteps > HardMaxSteps {
		b.MaxSteps = HardMaxSteps
	}
	if b.MaxToolCalls <= 0 {
		b.MaxToolCalls = def.MaxToolCalls
	}
	if b.MaxToolCalls > HardMaxToolCalls {
		b.MaxToolCalls = HardMaxToolCalls
	}
	if b.MaxDuration <= 0 {
		b.MaxDuration = def.MaxDuration
	}
	if b.MaxDuration > HardMaxDuration {
		b.MaxDuration = HardMaxDuration
	}
	if b.ToolTimeout <= 0 {
		b.ToolTimeout = def.ToolTimeout
	}
	if b.ToolTimeout > b.MaxDuration {
		b.ToolTimeout = b.MaxDuration
	}
	if b.MaxInputBytes <= 0 {
		b.MaxInputBytes = def.MaxInputBytes
	}
	if b.MaxInputDepth <= 0 {
		b.MaxInputDepth = def.MaxInputDepth
	}
	if b.MaxResultBytes <= 0 {
		b.MaxResultBytes = def.MaxResultBytes
	}
	if b.MaxResultDepth <= 0 {
		b.MaxResultDepth = def.MaxResultDepth
	}
	if b.MaxLogBytes <= 0 {
		b.MaxLogBytes = def.MaxLogBytes
	}
	if b.MaxTranscriptItems <= 0 {
		b.MaxTranscriptItems = def.MaxTranscriptItems
	}
	if b.MaxTasksRetained <= 0 {
		b.MaxTasksRetained = def.MaxTasksRetained
	}
	return b
}

// ClampHostCapsForSubagent derives child HostCaps from parentCaps without ever
// escalating authority. When allowWrite is false (#456 default), all write,
// exec, and env capabilities are stripped, leaving at most hostcap.FSRead.
func ClampHostCapsForSubagent(parentCaps hostcap.HostCaps, allowWrite bool) hostcap.HostCaps {
	p := parentCaps.Normalize()
	if !allowWrite {
		if p.HasFS() {
			return hostcap.ReadOnly()
		}
		return hostcap.None()
	}
	// Even when #457 permits writes, never grant caps the parent does not hold.
	return hostcap.HostCaps{
		FS:   p.FS,
		Exec: false, // exec remains explicitly disallowed unless #457 opts in separately
		Env:  false,
	}.Normalize()
}

func isReadOnlyCapabilityName(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "readonly", "read_only", "fs_read", "fs:read":
		return true
	default:
		return false
	}
}

func isForbiddenCapabilityName(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "subagent", "subagents", "spawn", "recursive":
		return true
	default:
		return false
	}
}

// NestingInfo describes the recursion-guard state observed from an environment.
type NestingInfo struct {
	Nested bool
	Depth  int
}

// DetectNesting inspects getenv for DORO_NESTED and DORO_NESTING_DEPTH.
// Non-zero or malformed depth markers fail closed as nested.
func DetectNesting(getenv func(string) string) NestingInfo {
	if getenv == nil {
		getenv = os.Getenv
	}
	var info NestingInfo
	if rawDepth := strings.TrimSpace(getenv(EnvNestingDepth)); rawDepth != "" {
		if d, err := strconv.Atoi(rawDepth); err == nil {
			if d > 0 {
				info.Nested = true
				info.Depth = d
			}
		} else {
			info.Nested = true
			info.Depth = 1
		}
	}
	if rawFlag := strings.TrimSpace(getenv(EnvNested)); isTruthyNestingValue(rawFlag) {
		info.Nested = true
		if info.Depth < 1 {
			info.Depth = 1
		}
	}
	return info
}

// ChildNestingEnv returns a copy of base with DORO_NESTED=1 and incremented
// DORO_NESTING_DEPTH enforced, stripping any attempt to clear or lower them.
func ChildNestingEnv(base []string, parentDepth int) []string {
	lookup := func(key string) string {
		val := ""
		for _, entry := range base {
			k, v, ok := strings.Cut(entry, "=")
			if ok && strings.EqualFold(k, key) {
				val = v
			}
		}
		return val
	}
	cur := DetectNesting(lookup)
	depth := max(cur.Depth, parentDepth)
	nextDepth := depth + 1
	if nextDepth < 1 {
		nextDepth = 1
	}
	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && (strings.EqualFold(k, EnvNested) || strings.EqualFold(k, EnvNestingDepth)) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out,
		EnvNested+"=1",
		EnvNestingDepth+"="+strconv.Itoa(nextDepth),
	)
	return out
}

func isTruthyNestingValue(v string) bool {
	if v == "" {
		return false
	}
	switch strings.ToLower(v) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// forbiddenMarkerKeys are object keys identifying non-transferable host
// handles, secret handles, or implicit capability tokens.
var forbiddenMarkerKeys = map[string]error{
	"__doro_secret":      ErrSecretRejected,
	"__doro_host_handle": ErrEscalationDenied,
	"__doro_capability":  ErrEscalationDenied,
	"__doro_window":      ErrEscalationDenied,
	"__doro_session":     ErrEscalationDenied,
	"__doro_vm":          ErrEscalationDenied,
	"__doro_vault":       ErrSecretRejected,
}

// SanitizeTransferValue validates and deeply clones a value crossing a VM
// boundary (parent -> subagent input or subagent -> parent result).
//
// It enforces:
//   - Pure JSON / structured-clone data types only (no functions, HostFuncs,
//     SecretHandles, channels, arbitrary structs, NaN/Inf, unsafe integers).
//   - Rejects secret handle markers (`__doro_secret`) and host handle markers.
//   - Rejects strings containing any registered secret literal known to scrubber.
//   - Enforces maxDepth and serialized JSON maxBytes.
func SanitizeTransferValue(val any, maxDepth, maxBytes int, scrubber *secrets.SecretScrubber, direction string) (any, int, error) {
	if maxDepth <= 0 {
		maxDepth = DefaultMaxInputDepth
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResultBytes
	}
	cloned, err := cloneAndValidateValue(val, 0, maxDepth, scrubber, direction)
	if err != nil {
		return nil, 0, err
	}
	raw, err := json.Marshal(cloned)
	if err != nil {
		return nil, 0, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("%s is not JSON-serializable: %v", direction, err))
	}
	if len(raw) > maxBytes {
		if direction == "result" {
			return nil, len(raw), newError(CodeResultTooLarge, ErrResultTooLarge, "", fmt.Sprintf("subagent result size %d bytes exceeds limit of %d bytes", len(raw), maxBytes))
		}
		return nil, len(raw), newError(CodeBudgetExceeded, ErrBudgetExceeded, "", fmt.Sprintf("subagent %s size %d bytes exceeds limit of %d bytes", direction, len(raw), maxBytes))
	}
	return cloned, len(raw), nil
}

func cloneAndValidateValue(v any, depth, maxDepth int, scrubber *secrets.SecretScrubber, direction string) (any, error) {
	if depth > maxDepth {
		return nil, newError(CodeBudgetExceeded, ErrBudgetExceeded, "", fmt.Sprintf("subagent %s nesting depth exceeds limit of %d", direction, maxDepth))
	}
	if v == nil {
		return nil, nil
	}

	switch x := v.(type) {
	case bool:
		return x, nil
	case string:
		if containsRegisteredSecret(x, scrubber) {
			return nil, newError(CodeSecretRejected, ErrSecretRejected, "", fmt.Sprintf("subagent %s contains a registered secret value", direction))
		}
		return strings.Clone(x), nil
	case int:
		if int64(x) > mode.MaxSafeInteger || int64(x) < mode.MinSafeInteger {
			return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("subagent %s integer out of JS safe range", direction))
		}
		return int64(x), nil
	case int8:
		return int64(x), nil
	case int16:
		return int64(x), nil
	case int32:
		return int64(x), nil
	case int64:
		if x > mode.MaxSafeInteger || x < mode.MinSafeInteger {
			return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("subagent %s integer out of JS safe range", direction))
		}
		return x, nil
	case uint:
		if uint64(x) > uint64(mode.MaxSafeInteger) {
			return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("subagent %s unsigned integer out of JS safe range", direction))
		}
		return int64(x), nil
	case uint8:
		return int64(x), nil
	case uint16:
		return int64(x), nil
	case uint32:
		return int64(x), nil
	case uint64:
		if x > uint64(mode.MaxSafeInteger) {
			return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("subagent %s unsigned integer out of JS safe range", direction))
		}
		return int64(x), nil
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("subagent %s float must be finite", direction))
		}
		return f, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("subagent %s float must be finite", direction))
		}
		return x, nil
	case json.Number:
		if i, err := x.Int64(); err == nil {
			if i > mode.MaxSafeInteger || i < mode.MinSafeInteger {
				return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("subagent %s integer out of JS safe range", direction))
			}
			return i, nil
		}
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("subagent %s number is invalid", direction))
		}
		return f, nil
	case secrets.SecretHandle, *secrets.SecretHandle:
		return nil, newError(CodeSecretRejected, ErrSecretRejected, "", fmt.Sprintf("secret handle cannot be passed across VM boundary in %s", direction))
	case *mode.HostFunc:
		return nil, newError(CodeEscalationDenied, ErrEscalationDenied, "", fmt.Sprintf("host function reference cannot be passed across VM boundary in %s", direction))
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			c, err := cloneAndValidateValue(elem, depth+1, maxDepth, scrubber, direction)
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, elem := range x {
			if cause, forbidden := forbiddenMarkerKeys[k]; forbidden {
				code := CodeEscalationDenied
				if errors.Is(cause, ErrSecretRejected) {
					code = CodeSecretRejected
				}
				return nil, newError(code, cause, "", fmt.Sprintf("forbidden marker %q cannot cross VM boundary in %s", k, direction))
			}
			if containsRegisteredSecret(k, scrubber) {
				return nil, newError(CodeSecretRejected, ErrSecretRejected, "", fmt.Sprintf("subagent %s key contains a registered secret value", direction))
			}
			c, err := cloneAndValidateValue(elem, depth+1, maxDepth, scrubber, direction)
			if err != nil {
				return nil, err
			}
			out[k] = c
		}
		return out, nil
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Func:
			return nil, newError(CodeEscalationDenied, ErrEscalationDenied, "", fmt.Sprintf("function reference cannot cross VM boundary in %s", direction))
		case reflect.Chan, reflect.UnsafePointer:
			return nil, newError(CodeEscalationDenied, ErrEscalationDenied, "", fmt.Sprintf("mutable handle %T cannot cross VM boundary in %s", v, direction))
		case reflect.Slice:
			if rv.IsNil() {
				return nil, nil
			}
			out := make([]any, rv.Len())
			for i := 0; i < rv.Len(); i++ {
				c, err := cloneAndValidateValue(rv.Index(i).Interface(), depth+1, maxDepth, scrubber, direction)
				if err != nil {
					return nil, err
				}
				out[i] = c
			}
			return out, nil
		default:
			return nil, newError(CodeInvalidArgument, ErrInvalidArgument, "", fmt.Sprintf("unsupported non-JSON type %T in subagent %s", v, direction))
		}
	}
}

func containsRegisteredSecret(s string, scrubber *secrets.SecretScrubber) bool {
	if scrubber == nil || s == "" {
		return false
	}
	return scrubber.MatchesValue(s) || scrubber.Redact(s) != s
}
