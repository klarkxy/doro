// Package approval implements dispatch-time per-action confirmation policies
// and single-use confirmation gates for doro host operations (#411).
//
// Core security invariants:
//   - Evaluation runs at actual Go HostFunc dispatch time on resolved, redacted
//     targets and arguments — never bypassable by JS closures, Promise.all,
//     saved function references, or outer run_code approval.
//   - HostCaps (--cap) and PathGuard remain the hard upper bound: approval can
//     never authorize an unmounted capability or a PathGuard-blocked target.
//   - Every confirmation request carries a monotonic RequestID and settles at
//     most once via sync.Once; duplicate, stale, denied, canceled, or timed-out
//     requests return an error and mark the paired receipt Denied (0 side effects).
package approval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
)

const (
	maxTargetBytes = 256
	maxDetailBytes = 512
)

var (
	// ErrInvalidMode indicates an unrecognized approval mode name.
	ErrInvalidMode = errors.New("approval: invalid mode")
	// ErrDenied indicates the host policy or user rejected the operation.
	ErrDenied = errors.New("approval: action denied")
	// ErrNoChannel indicates confirmation is required but no interactive channel is wired.
	ErrNoChannel = errors.New("approval: no interactive confirmation channel available")
	// ErrDuplicateReply indicates a confirmation gate has already been settled or canceled.
	ErrDuplicateReply = errors.New("approval: request already settled")
	// ErrStaleApproval indicates an approval decision failed binding or precondition
	// re-verification (e.g. target path, permission scope, VM generation, args, or
	// file version/hash changed since request).
	ErrStaleApproval = errors.New("approval: stale or mismatched approval rejected")
	// ErrApprovalRevoked indicates an approval request was revoked (e.g. by task
	// cancellation, human takeover, or host shutdown).
	ErrApprovalRevoked = errors.New("approval: approval request revoked")
	// ErrWriteConflict indicates concurrent or stale-version conflicting writes to
	// the same canonical file path.
	ErrWriteConflict = errors.New("approval: concurrent file write conflict detected")
)

// Mode controls which host actions require dispatch-time confirmation.
type Mode string

const (
	// ModeYOLO auto-allows all operations permitted by HostCaps and PathGuard.
	ModeYOLO Mode = "yolo"
	// ModeMutating auto-allows in-workspace reads without secretEnv and requires
	// per-action confirmation for writes, edits, deletes, out-of-workspace reads,
	// exec/background commands, secretEnv passing, and downstream MCP calls.
	ModeMutating Mode = "mutating"
	// ModeAll requires per-action confirmation for every host action.
	ModeAll Mode = "all"
	// ModeReadOnly allows in-workspace reads and denies all mutating, out-of-workspace,
	// secretEnv, exec, and MCP actions without prompting.
	ModeReadOnly Mode = "readonly"
)

// ParseMode parses a CLI or config approval mode string.
func ParseMode(raw string) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(raw))) {
	case ModeYOLO:
		return ModeYOLO, nil
	case ModeMutating:
		return ModeMutating, nil
	case ModeAll:
		return ModeAll, nil
	case ModeReadOnly:
		return ModeReadOnly, nil
	default:
		return "", fmt.Errorf("%w: %q (valid: yolo, mutating, all, readonly)", ErrInvalidMode, strings.TrimSpace(raw))
	}
}

// ActionKind classifies a host operation at dispatch time.
type ActionKind string

const (
	ActionFSRead      ActionKind = "fs.read"
	ActionFSWrite     ActionKind = "fs.write"
	ActionFSEdit      ActionKind = "fs.edit"
	ActionFSDelete    ActionKind = "fs.delete"
	ActionExecRun     ActionKind = "exec.run"
	ActionExecStart   ActionKind = "exec.start"
	ActionExecStop    ActionKind = "exec.stop"
	ActionExecRestart ActionKind = "exec.restart"
	ActionMCPCall     ActionKind = "mcp.call"
	ActionSessionSave ActionKind = "session.save"
)

// IsMutating reports whether k is inherently mutating or executes external code.
func (k ActionKind) IsMutating() bool {
	return k != ActionFSRead
}

// IsExec reports whether k launches or controls host OS subprocesses.
func (k ActionKind) IsExec() bool {
	switch k {
	case ActionExecRun, ActionExecStart, ActionExecStop, ActionExecRestart:
		return true
	default:
		return false
	}
}

// Action describes one concrete, resolved, redacted host operation awaiting decision.
type Action struct {
	RequestID      string     `json:"request_id"`
	Kind           ActionKind `json:"kind"`
	Mutating       bool       `json:"mutating"`
	OutOfWorkspace bool       `json:"out_of_workspace,omitempty"`
	Target         string     `json:"target"`
	Detail         string     `json:"detail,omitempty"`
	SecretEnvNames []string   `json:"secret_env_names,omitempty"`
	BoundaryNote   string     `json:"boundary_note,omitempty"`

	// Optional cross-task approval binding & presentation metadata (#457).
	// All JSON fields are omitempty so existing single-window JSON output stays unchanged.
	TaskID       string `json:"task_id,omitempty"`
	TaskTitle    string `json:"task_title,omitempty"`
	Dispatcher   string `json:"dispatcher,omitempty"`
	ImpactScope  string `json:"impact_scope,omitempty"`
	VMGeneration int    `json:"vm_generation,omitempty"`
	ArgsHash     string `json:"args_hash,omitempty"`
	Precondition string `json:"precondition,omitempty"`
	// ResolvedPath holds the canonical host path for server-side binding and
	// precondition verification; omitted from JSON so confined hosts never leak
	// absolute filesystem paths into transcripts or event streams.
	ResolvedPath string `json:"-"`
	// ResolvedPaths optionally holds all affected canonical host paths for
	// multi-path mutating operations (such as rename source + destination).
	ResolvedPaths []string `json:"-"`
}

// CanonicalArgsHash computes a deterministic SHA-256 hex digest over an action's
// kind, canonical target, and resolved argument components for strict approval binding.
func CanonicalArgsHash(kind ActionKind, target string, parts ...string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(target))
	for _, p := range parts {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(p))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Decision represents a single-use approval outcome.
type Decision string

const (
	AllowOnce Decision = "allow_once"
	DenyOnce  Decision = "deny_once"
)

// Reply is returned by a Decider for one Action.
type Reply struct {
	Decision Decision
	Reason   string
}

// Decider handles interactive confirmation prompts for a frontend surface
// (TUI, Desktop GUI, ACP session/request_permission, etc.).
type Decider interface {
	DecideAction(ctx context.Context, act Action) (Reply, error)
}

// DeciderFunc adapts a function into a Decider.
type DeciderFunc func(ctx context.Context, act Action) (Reply, error)

// DecideAction invokes f.
func (f DeciderFunc) DecideAction(ctx context.Context, act Action) (Reply, error) {
	return f(ctx, act)
}

// DeniedError wraps ErrDenied with structured action metadata.
type DeniedError struct {
	Action Action
	Reason string
}

func (e *DeniedError) Error() string {
	reason := strings.TrimSpace(e.Reason)
	if reason == "" {
		return fmt.Sprintf("%s: %s on %q", ErrDenied.Error(), e.Action.Kind, e.Action.Target)
	}
	return fmt.Sprintf("%s: %s on %q (%s)", ErrDenied.Error(), e.Action.Kind, e.Action.Target, reason)
}

func (e *DeniedError) Unwrap() error { return ErrDenied }

// PromptGate enforces single-use settlement for asynchronous UI confirmation
// adapters (TUI, Desktop GUI, ACP). Duplicate or post-cancellation replies are
// rejected with ErrDuplicateReply and can never authorize a request.
type PromptGate struct {
	action Action
	once   sync.Once
	ch     chan Reply
	closed atomic.Bool
}

// NewPromptGate constructs a single-use PromptGate for act.
func NewPromptGate(act Action) *PromptGate {
	return &PromptGate{
		action: act,
		ch:     make(chan Reply, 1),
	}
}

// Action returns the sanitized Action associated with this gate.
func (g *PromptGate) Action() Action { return g.action }

// Resolve settles the gate once. Subsequent calls return ErrDuplicateReply.
func (g *PromptGate) Resolve(reply Reply) error {
	if g == nil {
		return ErrDuplicateReply
	}
	settled := false
	g.once.Do(func() {
		g.closed.Store(true)
		g.ch <- reply
		close(g.ch)
		settled = true
	})
	if !settled {
		return ErrDuplicateReply
	}
	return nil
}

// Cancel closes the gate with DenyOnce if it has not yet been settled.
func (g *PromptGate) Cancel() {
	if g == nil {
		return
	}
	g.once.Do(func() {
		g.closed.Store(true)
		close(g.ch)
	})
}

// Wait blocks until either Resolve/Cancel occurs or ctx is done.
// If ctx cancels first, the gate is permanently canceled so any late Resolve
// returns ErrDuplicateReply and cannot authorize execution.
func (g *PromptGate) Wait(ctx context.Context) (Reply, error) {
	if g == nil {
		return Reply{Decision: DenyOnce}, ErrDuplicateReply
	}
	select {
	case <-ctx.Done():
		g.Cancel()
		return Reply{Decision: DenyOnce, Reason: "canceled"}, ctx.Err()
	case reply, ok := <-g.ch:
		if !ok {
			return Reply{Decision: DenyOnce, Reason: "canceled"}, context.Canceled
		}
		if err := ctx.Err(); err != nil {
			return Reply{Decision: DenyOnce, Reason: "canceled"}, err
		}
		return reply, nil
	}
}

// Engine evaluates dispatch-time confirmation policy and invokes Decider with
// single-use RequestIDs, secret redaction, and receipt correlation.
type Engine struct {
	Mode     Mode
	Decider  Decider
	Redactor *secrets.SecretScrubber

	seq atomic.Uint64
}

// Check enforces the engine's policy for act.
// A nil *Engine is a no-op (passthrough). An Engine with an empty Mode fails
// closed as ModeMutating.
//
// On denial, cancellation, missing channel, or decider error, Check records
// rh.MarkDenied(...) (when rh != nil) and returns a non-nil error so the
// calling HostFunc performs zero side effects.
func (e *Engine) Check(ctx context.Context, act Action, rh *receipts.Handle) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	sanitized := e.sanitizeAction(act)

	// Fail immediately if the turn context is already canceled/expired.
	if err := ctx.Err(); err != nil {
		rh.MarkDenied("canceled", "context canceled before confirmation")
		return err
	}

	mode := e.Mode
	if mode == "" {
		mode = ModeMutating
	}

	switch mode {
	case ModeYOLO:
		return nil

	case ModeReadOnly:
		if isSafeLocalRead(sanitized) {
			return nil
		}
		reason := "blocked by readonly approval policy"
		rh.MarkDenied("readonly_policy", reason)
		return &DeniedError{Action: sanitized, Reason: reason}

	case ModeMutating:
		if isSafeLocalRead(sanitized) {
			return nil
		}
		return e.prompt(ctx, sanitized, rh)

	case ModeAll:
		return e.prompt(ctx, sanitized, rh)

	default:
		reason := fmt.Sprintf("invalid approval mode %q", mode)
		rh.MarkDenied("invalid_policy", reason)
		return &DeniedError{Action: sanitized, Reason: reason}
	}
}

func isSafeLocalRead(act Action) bool {
	return act.Kind == ActionFSRead && !act.Mutating && !act.OutOfWorkspace && len(act.SecretEnvNames) == 0
}

func (e *Engine) prompt(ctx context.Context, act Action, rh *receipts.Handle) error {
	if e.Decider == nil {
		rh.MarkDenied("approval_unavailable", ErrNoChannel.Error())
		return fmt.Errorf("%w: %s on %q", ErrNoChannel, act.Kind, act.Target)
	}

	act.RequestID = fmt.Sprintf("act_%d", e.seq.Add(1))

	// Guard against misbehaving deciders or racing context cancellation via a
	// single-use gate so a stale or late response can never slip through.
	gate := NewPromptGate(act)
	var deciderErr error
	var errMu sync.Mutex

	go func() {
		reply, err := e.Decider.DecideAction(ctx, act)
		if err != nil {
			errMu.Lock()
			deciderErr = err
			errMu.Unlock()
			gate.Cancel()
			return
		}
		_ = gate.Resolve(reply)
	}()

	reply, waitErr := gate.Wait(ctx)
	if waitErr != nil {
		errMu.Lock()
		dErr := deciderErr
		errMu.Unlock()
		if ctxErr := ctx.Err(); ctxErr != nil {
			rh.MarkDenied("canceled", "confirmation canceled")
			return ctxErr
		}
		if dErr != nil {
			rh.MarkDenied("approval_error", dErr.Error())
			return dErr
		}
		rh.MarkDenied("canceled", "confirmation canceled")
		return waitErr
	}

	// Re-verify ctx after receiving reply so an AllowOnce racing with cancel
	// never authorizes a canceled turn.
	if err := ctx.Err(); err != nil {
		rh.MarkDenied("canceled", "context canceled during confirmation")
		return err
	}

	if reply.Decision != AllowOnce {
		reason := sanitizeApprovalText(reply.Reason, e.Redactor, maxTargetBytes)
		if reason == "" {
			reason = "rejected by user"
		}
		rh.MarkDenied("permission_denied", reason)
		return &DeniedError{Action: act, Reason: reason}
	}

	return nil
}

func (e *Engine) sanitizeAction(act Action) Action {
	out := act
	out.Mutating = act.Mutating || act.Kind.IsMutating()
	out.Target = sanitizeApprovalText(act.Target, e.Redactor, maxTargetBytes)
	out.Detail = sanitizeApprovalText(act.Detail, e.Redactor, maxDetailBytes)
	out.BoundaryNote = sanitizeApprovalText(act.BoundaryNote, e.Redactor, maxTargetBytes)
	out.TaskID = sanitizeApprovalText(act.TaskID, e.Redactor, 128)
	out.TaskTitle = sanitizeApprovalText(act.TaskTitle, e.Redactor, 160)
	out.Dispatcher = sanitizeApprovalText(act.Dispatcher, e.Redactor, 128)
	out.ImpactScope = sanitizeApprovalText(act.ImpactScope, e.Redactor, maxTargetBytes)
	out.Precondition = sanitizeApprovalText(act.Precondition, e.Redactor, maxDetailBytes)
	if out.Kind.IsExec() && out.BoundaryNote == "" {
		out.BoundaryNote = "subprocess runs with host-user privileges (PathGuard is not an OS sandbox)"
	}
	if len(act.SecretEnvNames) > 0 {
		names := make([]string, 0, len(act.SecretEnvNames))
		seen := make(map[string]struct{}, len(act.SecretEnvNames))
		for _, raw := range act.SecretEnvNames {
			n := sanitizeApprovalText(raw, e.Redactor, 128)
			if n == "" {
				continue
			}
			if _, ok := seen[n]; ok {
				continue
			}
			seen[n] = struct{}{}
			names = append(names, n)
		}
		slices.Sort(names)
		out.SecretEnvNames = names
	} else {
		out.SecretEnvNames = nil
	}
	return out
}

func sanitizeApprovalText(raw string, redactor *secrets.SecretScrubber, maxBytes int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if redactor != nil {
		s = redactor.RedactOverlapping(s)
	}
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if len(cleaned) <= maxBytes {
		return cleaned
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return secrets.TruncateUTF8Bytes(cleaned, maxBytes)
	}
	return secrets.TruncateUTF8Bytes(cleaned, maxBytes-len(ellipsis)) + ellipsis
}
