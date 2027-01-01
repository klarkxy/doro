package subagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
)

// FilePrecondition captures an immutable snapshot of a target file's canonical
// path, disk existence, size, modification timestamp, SHA-256 content hash, and
// allowed permission scope at the moment a cross-task approval is requested (#457).
type FilePrecondition struct {
	CanonicalPath string   `json:"-"`
	Exists        bool     `json:"exists"`
	IsDir         bool     `json:"is_dir,omitempty"`
	Size          int64    `json:"size"`
	ModTimeNano   int64    `json:"mtime_nano,omitempty"`
	SHA256        string   `json:"sha256"`
	VersionToken  string   `json:"version_token,omitempty"`
	AllowedScope  []string `json:"allowed_scope,omitempty"`
}

// CaptureFilePrecondition inspects absPath on disk and records its canonical
// path, file version/mtime/size/sha256, and normalized allowed scope.
func CaptureFilePrecondition(absPath string, allowedScope []string) (FilePrecondition, error) {
	canonical := canonicalScopePath(absPath)
	if canonical == "" {
		return FilePrecondition{}, newError(CodeInvalidArgument, ErrInvalidArgument, "", "target path is required for file precondition")
	}
	normScope := normalizeAllowedScope(allowedScope)
	pre := FilePrecondition{
		CanonicalPath: canonical,
		SHA256:        "missing",
		VersionToken:  "missing",
		AllowedScope:  normScope,
	}

	linfo, err := os.Lstat(absPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return pre, nil
		}
		return FilePrecondition{}, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		// Follow symlink only if resolved canonical path was already checked by PathGuard.
		info, statErr := os.Stat(absPath)
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				return pre, nil
			}
			return FilePrecondition{}, statErr
		}
		linfo = info
	}
	pre.Exists = true
	pre.IsDir = linfo.IsDir()
	pre.Size = linfo.Size()
	pre.ModTimeNano = linfo.ModTime().UTC().UnixNano()
	if pre.IsDir {
		dirSHA, dirTok, dErr := hashDirectoryTreeMetadata(absPath)
		if dErr != nil {
			return FilePrecondition{}, dErr
		}
		pre.SHA256 = dirSHA
		pre.VersionToken = dirTok
		return pre, nil
	}
	if !linfo.Mode().IsRegular() {
		pre.SHA256 = "nonregular"
		pre.VersionToken = "nonregular"
		return pre, nil
	}
	sumHex, verTok, hErr := hashFileSHA256(absPath)
	if hErr != nil {
		return FilePrecondition{}, hErr
	}
	pre.SHA256 = sumHex
	pre.VersionToken = verTok
	return pre, nil
}

// Digest returns a compact, deterministic fingerprint of the precondition
// suitable for UI display and strict binding verification.
func (p FilePrecondition) Digest() string {
	scopeHash := sha256.Sum256([]byte(strings.Join(normalizeAllowedScope(p.AllowedScope), "\x00")))
	shortScope := hex.EncodeToString(scopeHash[:4])
	if !p.Exists {
		return fmt.Sprintf("missing scope=%s", shortScope)
	}
	shortSHA := p.SHA256
	if len(shortSHA) > 16 {
		shortSHA = shortSHA[:16]
	}
	return fmt.Sprintf("exists size=%d mtime=%d sha256=%s scope=%s", p.Size, p.ModTimeNano, shortSHA, shortScope)
}

// Verify re-checks the target path, permission scope, and live disk file state
// against the captured precondition. Any mismatch rejects the stale approval.
func (p FilePrecondition) Verify(liveAbsPath string, currentAllowedScope []string) error {
	if strings.TrimSpace(liveAbsPath) == "" {
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), "", "stale approval: empty live target path")
	}
	liveCanonical := canonicalScopePath(liveAbsPath)
	if !sameScopePath(p.CanonicalPath, liveCanonical) {
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), "", "stale approval: target path changed since approval request")
	}
	wantScope := normalizeAllowedScope(p.AllowedScope)
	gotScope := normalizeAllowedScope(currentAllowedScope)
	if !slices.Equal(wantScope, gotScope) {
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), "", "stale approval: allowed write scope changed since approval request")
	}
	if len(gotScope) > 0 && !IsPathWithinAllowedScope(liveCanonical, gotScope) {
		return newError(CodeEscalationDenied, errors.Join(ErrEscalationDenied, approval.ErrStaleApproval), "", "stale approval: target path is no longer within allowed write scope")
	}
	livePre, err := CaptureFilePrecondition(liveAbsPath, gotScope)
	if err != nil {
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval, err), "", fmt.Sprintf("stale approval: failed to re-verify target file: %v", err))
	}
	if livePre.Exists != p.Exists || livePre.IsDir != p.IsDir {
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), "", "stale approval: target file existence or type changed since approval request")
	}
	if livePre.Size != p.Size || livePre.SHA256 != p.SHA256 || livePre.ModTimeNano != p.ModTimeNano {
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), "", fmt.Sprintf(
			"stale approval: target file changed since approval request (expected sha256=%s size=%d mtime=%d, live sha256=%s size=%d mtime=%d)",
			shortHex(p.SHA256), p.Size, p.ModTimeNano, shortHex(livePre.SHA256), livePre.Size, livePre.ModTimeNano,
		))
	}
	return nil
}

func hashDirectoryTreeMetadata(rootDir string) (shaHex, verToken string, err error) {
	const maxDirPrecondEntries = 1024
	type entryMeta struct {
		rel   string
		mode  uint32
		size  int64
		mtime int64
	}
	var entries []entryMeta
	walkErr := filepath.WalkDir(rootDir, func(cur string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if cur == rootDir {
			return nil
		}
		if len(entries) >= maxDirPrecondEntries {
			return filepath.SkipAll
		}
		rel, rErr := filepath.Rel(rootDir, cur)
		if rErr != nil {
			return rErr
		}
		info, iErr := d.Info()
		if iErr != nil {
			return iErr
		}
		entries = append(entries, entryMeta{
			rel:   filepath.ToSlash(rel),
			mode:  uint32(info.Mode()),
			size:  info.Size(),
			mtime: info.ModTime().UTC().UnixNano(),
		})
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		return nil
	})
	if walkErr != nil {
		return "", "", walkErr
	}
	slices.SortFunc(entries, func(a, b entryMeta) int {
		return strings.Compare(a.rel, b.rel)
	})
	h := sha256.New()
	_, _ = h.Write([]byte("dir-v1\x00"))
	for _, e := range entries {
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00%d\x00%d\n", e.rel, e.mode, e.size, e.mtime)
	}
	sumHex := hex.EncodeToString(h.Sum(nil))
	return "dir:" + sumHex, "dir:" + sumHex[:16], nil
}

func hashFileSHA256(absPath string) (shaHex, verToken string, err error) {
	f, err := os.Open(absPath)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", "", err
	}
	sum := h.Sum(nil)
	fullHex := hex.EncodeToString(sum)
	return fullHex, fmt.Sprintf("v1:%s:%d", hex.EncodeToString(sum[:8]), n), nil
}

func shortHex(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// ScopedWritePolicyConfig configures host-enforced write permissions for
// subagent tasks without ever escalating beyond parent authorization (#457).
type ScopedWritePolicyConfig struct {
	ParentHostCaps hostcap.HostCaps
	WorkDirs       []string
	ConfineWorkDir bool
	PathGuard      *pathguard.PathGuard
	PathGuardCfg   pathguard.PathGuardConfig
	// IsolatedRoot is the parent directory under which per-task isolated
	// workspaces are created when a subagent requests IsolatedWorkspace: true.
	IsolatedRoot string
}

// ScopedWritePolicy implements WritePolicy for #457:
//   - Permits read-only tasks unconditionally.
//   - Permits write tasks ONLY when parent holds FSReadWrite (zero privilege escalation),
//     disallows exec/env/subagent caps, and confines writes to either explicitly
//     validated WritePaths or an isolated per-task workspace directory.
//   - Always sets ApprovalRequired: true for write tasks.
type ScopedWritePolicy struct {
	cfg   ScopedWritePolicyConfig
	guard *pathguard.PathGuard
}

// NewScopedWritePolicy constructs a ScopedWritePolicy from cfg.
func NewScopedWritePolicy(cfg ScopedWritePolicyConfig) (*ScopedWritePolicy, error) {
	cfg.ParentHostCaps = cfg.ParentHostCaps.Normalize()
	g := cfg.PathGuard
	if g == nil && len(cfg.WorkDirs) > 0 {
		var err error
		g, err = pathguard.NewPathGuard(cfg.WorkDirs, cfg.ConfineWorkDir, cfg.PathGuardCfg)
		if err != nil {
			return nil, err
		}
	}
	return &ScopedWritePolicy{
		cfg:   cfg,
		guard: g,
	}, nil
}

// EvaluateWrite validates a subagent spawn request's write scope without ever
// exceeding parent host capabilities.
func (p *ScopedWritePolicy) EvaluateWrite(ctx context.Context, req WritePolicyRequest) (WritePolicyDecision, error) {
	if p == nil {
		return ReadOnlyWritePolicy{}.EvaluateWrite(ctx, req)
	}
	for _, capName := range req.RequestedCaps {
		if isForbiddenCapabilityName(capName) {
			return WritePolicyDecision{
				Allowed: false,
				Reason:  fmt.Sprintf("capability %q is forbidden for subagents", capName),
			}, newError(CodeRecursionForbidden, ErrRecursionForbidden, req.TaskID, fmt.Sprintf("capability %q is forbidden", capName))
		}
		norm := strings.ToLower(strings.TrimSpace(capName))
		if norm == "exec" || norm == "env" || strings.HasPrefix(norm, "exec:") {
			return WritePolicyDecision{
				Allowed: false,
				Reason:  fmt.Sprintf("capability %q cannot be escalated to a subagent", capName),
			}, newError(CodeEscalationDenied, ErrEscalationDenied, req.TaskID, fmt.Sprintf("capability %q cannot be escalated", capName))
		}
	}

	isWrite := req.RequestedMode == CapabilityWrite || len(req.WritePaths) > 0 || req.IsolatedWorkspace
	for _, capName := range req.RequestedCaps {
		if !isReadOnlyCapabilityName(capName) {
			isWrite = true
		}
	}
	if !isWrite {
		return WritePolicyDecision{Allowed: true, Reason: "read-only mode"}, nil
	}

	// Hard ceiling: NEVER escalate beyond parent authorization!
	if !p.cfg.ParentHostCaps.HasFSWrite() {
		msg := "subagent write denied: parent window does not hold fs write capability (no privilege escalation)"
		return WritePolicyDecision{Allowed: false, Reason: msg}, newError(CodeEscalationDenied, ErrEscalationDenied, req.TaskID, msg)
	}

	// Option A: dedicated per-task isolated workspace directory.
	if req.IsolatedWorkspace {
		isoRoot := strings.TrimSpace(p.cfg.IsolatedRoot)
		if isoRoot == "" && len(p.cfg.WorkDirs) > 0 {
			isoRoot = filepath.Join(p.cfg.WorkDirs[0], ".doro-subagent-work")
		}
		if isoRoot == "" {
			msg := "isolatedWorkspace requested but no isolated workspace root is configured"
			return WritePolicyDecision{Allowed: false, Reason: msg}, newError(CodeEscalationDenied, ErrEscalationDenied, req.TaskID, msg)
		}
		safeID := sanitizeTaskPathComponent(req.TaskID)
		isoDir := filepath.Join(isoRoot, safeID)
		if p.guard != nil && p.cfg.ConfineWorkDir {
			if _, inRoot := p.guard.MatchRoot(isoDir); !inRoot {
				msg := fmt.Sprintf("isolated workspace %q escapes parent workspace confinement", isoDir)
				return WritePolicyDecision{Allowed: false, Reason: msg}, newError(CodeEscalationDenied, ErrEscalationDenied, req.TaskID, msg)
			}
		}
		canonDir := canonicalScopePath(isoDir)
		return WritePolicyDecision{
			Allowed:              true,
			Reason:               "isolated workspace write scope",
			AllowedWritePaths:    []string{canonDir},
			IsolatedWorkspaceDir: canonDir,
			ApprovalRequired:     true,
		}, nil
	}

	// Option B: explicit scoped writePaths confined within parent workspace & PathGuard.
	if len(req.WritePaths) == 0 {
		msg := "subagent write mode requires explicit writePaths or isolatedWorkspace: true"
		return WritePolicyDecision{Allowed: false, Reason: msg}, newError(CodeEscalationDenied, ErrEscalationDenied, req.TaskID, msg)
	}

	allowed := make([]string, 0, len(req.WritePaths))
	for _, raw := range req.WritePaths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			msg := "writePaths entries must be non-empty"
			return WritePolicyDecision{Allowed: false, Reason: msg}, newError(CodeInvalidArgument, ErrInvalidArgument, req.TaskID, msg)
		}
		var abs string
		if p.guard != nil {
			resolved, disp, hops, err := p.guard.ResolvePathWithHopsCtx(ctx, trimmed, false)
			if err != nil {
				msg := fmt.Sprintf("writePath %q rejected by path guard: %v", trimmed, err)
				return WritePolicyDecision{Allowed: false, Reason: msg}, newError(CodeEscalationDenied, ErrEscalationDenied, req.TaskID, msg)
			}
			if err := p.guard.CheckOperationWithHops(pathguard.PathOpWrite, trimmed, resolved, disp, hops); err != nil {
				msg := fmt.Sprintf("writePath %q rejected by path guard: %v", trimmed, err)
				return WritePolicyDecision{Allowed: false, Reason: msg}, newError(CodeEscalationDenied, ErrEscalationDenied, req.TaskID, msg)
			}
			if p.cfg.ConfineWorkDir {
				if _, ok := p.guard.MatchRoot(resolved); !ok {
					msg := fmt.Sprintf("writePath %q escapes parent workspace", trimmed)
					return WritePolicyDecision{Allowed: false, Reason: msg}, newError(CodeEscalationDenied, ErrEscalationDenied, req.TaskID, msg)
				}
			}
			abs = resolved
		} else {
			if filepath.IsAbs(trimmed) {
				abs = filepath.Clean(trimmed)
			} else if len(p.cfg.WorkDirs) > 0 {
				abs = filepath.Clean(filepath.Join(p.cfg.WorkDirs[0], trimmed))
			} else {
				abs = filepath.Clean(trimmed)
			}
		}
		allowed = append(allowed, canonicalScopePath(abs))
	}
	allowed = normalizeAllowedScope(allowed)
	return WritePolicyDecision{
		Allowed:           true,
		Reason:            fmt.Sprintf("explicit write scope (%d path(s))", len(allowed)),
		AllowedWritePaths: allowed,
		ApprovalRequired:  true,
	}, nil
}

// IsPathWithinAllowedScope reports whether targetAbs equals or sits beneath at
// least one canonical allowed path/directory in allowedScope.
func IsPathWithinAllowedScope(targetAbs string, allowedScope []string) bool {
	if strings.TrimSpace(targetAbs) == "" || len(allowedScope) == 0 {
		return false
	}
	target := canonicalScopePath(targetAbs)
	for _, entry := range allowedScope {
		allowed := canonicalScopePath(entry)
		if allowed == "" {
			continue
		}
		if sameScopePath(target, allowed) {
			return true
		}
		// Allow files strictly inside an allowed directory scope.
		if isPathUnderDir(allowed, target) {
			return true
		}
	}
	return false
}

func isPathUnderDir(dirAbs, candidateAbs string) bool {
	a := dirAbs
	b := candidateAbs
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		a = strings.ToLower(a)
		b = strings.ToLower(b)
	}
	rel, err := filepath.Rel(a, b)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func canonicalScopePath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	clean := filepath.Clean(trimmed)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	// If leaf doesn't exist yet, resolve existing ancestor symlinks so symlinked
	// parent directories canonicalize identically before and after file creation.
	cur := clean
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil && resolved != "" {
			slices.Reverse(tail)
			parts := append([]string{filepath.Clean(resolved)}, tail...)
			return filepath.Join(parts...)
		}
	}
	return clean
}

func sameScopePath(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func normalizeAllowedScope(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		c := canonicalScopePath(p)
		if c != "" {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func sanitizeTaskPathComponent(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "task"
	}
	return b.String()
}

// --- Atomic Cross-Task Approval State Machine & Coordinator (#457) ---

// ApprovalState represents the terminal or pending state of a single cross-task
// approval ticket.
type ApprovalState string

const (
	ApprovalPending       ApprovalState = "pending"
	ApprovalApproved      ApprovalState = "approved"
	ApprovalDenied        ApprovalState = "denied"
	ApprovalRevoked       ApprovalState = "revoked"
	ApprovalRejectedStale ApprovalState = "rejected_stale"
)

// IsTerminal reports whether s is a settled approval state.
func (s ApprovalState) IsTerminal() bool {
	return s != ApprovalPending
}

// ApprovalBinding binds an approval decision strictly to its originating task,
// request ID, VM generation, canonical resolved args hash, target path, and
// captured file/scope precondition.
type ApprovalBinding struct {
	TaskID             string              `json:"task_id"`
	TaskTitle          string              `json:"task_title,omitempty"`
	RequestID          string              `json:"request_id"`
	ParentSessionID    string              `json:"parent_session_id,omitempty"`
	Dispatcher         string              `json:"dispatcher,omitempty"`
	VMGeneration       int                 `json:"vm_generation"`
	ActionKind         approval.ActionKind `json:"action_kind"`
	TargetPath         string              `json:"target_path"`
	ResolvedPath       string              `json:"-"`
	ImpactScope        string              `json:"impact_scope,omitempty"`
	ArgsHash           string              `json:"args_hash"`
	PreconditionDigest string              `json:"precondition_digest"`
	AllowedScope       []string            `json:"allowed_scope,omitempty"`
}

// VerifyMatch enforces strict equality of every bound field before accepting
// an approval decision.
func (b ApprovalBinding) VerifyMatch(other ApprovalBinding) error {
	switch {
	case b.TaskID != other.TaskID:
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), b.TaskID,
			fmt.Sprintf("stale approval: task_id mismatch (want %q, got %q)", b.TaskID, other.TaskID))
	case b.RequestID != other.RequestID:
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), b.TaskID,
			fmt.Sprintf("stale approval: request_id mismatch (want %q, got %q)", b.RequestID, other.RequestID))
	case b.VMGeneration != other.VMGeneration:
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), b.TaskID,
			fmt.Sprintf("stale approval: vm_generation mismatch (want %d, got %d)", b.VMGeneration, other.VMGeneration))
	case b.ActionKind != other.ActionKind:
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), b.TaskID,
			fmt.Sprintf("stale approval: action kind mismatch (want %q, got %q)", b.ActionKind, other.ActionKind))
	case b.TargetPath != other.TargetPath:
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), b.TaskID,
			fmt.Sprintf("stale approval: target path mismatch (want %q, got %q)", b.TargetPath, other.TargetPath))
	case b.ArgsHash != other.ArgsHash:
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), b.TaskID,
			"stale approval: resolved arguments hash mismatch")
	case b.PreconditionDigest != other.PreconditionDigest:
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), b.TaskID,
			"stale approval: file/scope precondition mismatch")
	case b.ResolvedPath != "" && other.ResolvedPath != "" && !sameScopePath(b.ResolvedPath, other.ResolvedPath):
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), b.TaskID,
			"stale approval: canonical target path mismatch")
	}
	return nil
}

// ApprovalEvent notifies host UI observers when a cross-task approval opens or settles.
type ApprovalEvent struct {
	Kind    string              `json:"kind"` // "requested", "approved", "denied", "revoked", "rejected_stale"
	Request TaskApprovalRequest `json:"request"`
	State   ApprovalState       `json:"state"`
	Reason  string              `json:"reason,omitempty"`
}

// ApprovalTicketSnapshot is an immutable audit view of an ApprovalTicket.
type ApprovalTicketSnapshot struct {
	Request   TaskApprovalRequest `json:"request"`
	Binding   ApprovalBinding     `json:"binding"`
	State     ApprovalState       `json:"state"`
	Reply     approval.Reply      `json:"reply"`
	CreatedAt time.Time           `json:"created_at"`
	SettledAt time.Time           `json:"settled_at,omitempty"`
}

// ApprovalTicket enforces an atomic, exactly-once state machine for one
// cross-task approval request so concurrent approve vs revoke races can NEVER
// mis-approve or double-execute an operation.
type ApprovalTicket struct {
	mu        sync.Mutex
	request   TaskApprovalRequest
	binding   ApprovalBinding
	state     ApprovalState
	reply     approval.Reply
	createdAt time.Time
	settledAt time.Time
	done      chan struct{}
	onSettle  func(ApprovalState, string)
}

// Request returns the immutable TaskApprovalRequest for this ticket.
func (t *ApprovalTicket) Request() TaskApprovalRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.request
}

// Binding returns the immutable ApprovalBinding for this ticket.
func (t *ApprovalTicket) Binding() ApprovalBinding {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.binding
}

// State returns the current state of the ticket.
func (t *ApprovalTicket) State() ApprovalState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state
}

// Done returns a channel that closes as soon as the ticket leaves ApprovalPending.
func (t *ApprovalTicket) Done() <-chan struct{} {
	return t.done
}

// Resolve atomically transitions a pending ticket to Approved or Denied.
// If the ticket was already revoked or settled, Resolve rejects cleanly without
// modifying state. If expected != nil, binding fields are strictly verified.
func (t *ApprovalTicket) Resolve(reply approval.Reply, expected *ApprovalBinding) (ApprovalState, error) {
	t.mu.Lock()
	if t.state != ApprovalPending {
		st := t.state
		t.mu.Unlock()
		if st == ApprovalRevoked {
			return st, newError(CodeApprovalRevoked, errors.Join(ErrApprovalRevoked, approval.ErrApprovalRevoked), t.binding.TaskID, "approval already revoked")
		}
		return st, approval.ErrDuplicateReply
	}
	if expected != nil {
		if err := t.binding.VerifyMatch(*expected); err != nil {
			t.state = ApprovalRejectedStale
			t.reply = approval.Reply{Decision: approval.DenyOnce, Reason: err.Error()}
			t.settledAt = time.Now().UTC()
			cb := t.onSettle
			close(t.done)
			t.mu.Unlock()
			if cb != nil {
				cb(ApprovalRejectedStale, err.Error())
			}
			return ApprovalRejectedStale, err
		}
	}
	next := ApprovalDenied
	if reply.Decision == approval.AllowOnce {
		next = ApprovalApproved
	}
	t.state = next
	t.reply = reply
	t.settledAt = time.Now().UTC()
	cb := t.onSettle
	close(t.done)
	t.mu.Unlock()
	if cb != nil {
		cb(next, reply.Reason)
	}
	return next, nil
}

// Revoke atomically cancels a pending ticket. Returns true if this call
// transitioned the ticket from Pending to Revoked (winning any race with Resolve).
func (t *ApprovalTicket) Revoke(reason string) bool {
	t.mu.Lock()
	if t.state != ApprovalPending {
		t.mu.Unlock()
		return false
	}
	if strings.TrimSpace(reason) == "" {
		reason = "revoked"
	}
	t.state = ApprovalRevoked
	t.reply = approval.Reply{Decision: approval.DenyOnce, Reason: reason}
	t.settledAt = time.Now().UTC()
	cb := t.onSettle
	close(t.done)
	t.mu.Unlock()
	if cb != nil {
		cb(ApprovalRevoked, reason)
	}
	return true
}

// MarkStale records that a ticket failed post-approval disk/scope verification
// and was rejected before execution.
func (t *ApprovalTicket) MarkStale(reason string) {
	t.mu.Lock()
	wasPending := t.state == ApprovalPending
	if wasPending || t.state == ApprovalApproved {
		t.state = ApprovalRejectedStale
		t.reply = approval.Reply{Decision: approval.DenyOnce, Reason: reason}
		t.settledAt = time.Now().UTC()
		if wasPending {
			close(t.done)
		}
	}
	cb := t.onSettle
	t.mu.Unlock()
	if cb != nil {
		cb(ApprovalRejectedStale, reason)
	}
}

// Wait blocks until the ticket settles or ctx cancels (which revokes it).
func (t *ApprovalTicket) Wait(ctx context.Context) (ApprovalState, approval.Reply, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-t.done:
		t.mu.Lock()
		st, rep := t.state, t.reply
		t.mu.Unlock()
		switch st {
		case ApprovalRevoked:
			return st, rep, newError(CodeApprovalRevoked, errors.Join(ErrApprovalRevoked, approval.ErrApprovalRevoked), t.binding.TaskID, rep.Reason)
		case ApprovalRejectedStale:
			return st, rep, newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), t.binding.TaskID, rep.Reason)
		default:
			return st, rep, nil
		}
	case <-ctx.Done():
		t.Revoke("context canceled")
		t.mu.Lock()
		st, rep := t.state, t.reply
		t.mu.Unlock()
		return st, rep, ctx.Err()
	}
}

// Snapshot returns an immutable copy of the ticket state.
func (t *ApprovalTicket) Snapshot() ApprovalTicketSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return ApprovalTicketSnapshot{
		Request:   t.request,
		Binding:   t.binding,
		State:     t.state,
		Reply:     t.reply,
		CreatedAt: t.createdAt,
		SettledAt: t.settledAt,
	}
}

// ApprovalCoordinator tracks all cross-task approval tickets for a Manager and
// provides host-independent lookup, resolution, and atomic revocation.
type ApprovalCoordinator struct {
	mu      sync.RWMutex
	seq     atomic.Uint64
	tickets map[string]*ApprovalTicket
	order   []string
	onEvent func(ApprovalEvent)
}

// NewApprovalCoordinator creates a new ApprovalCoordinator.
func NewApprovalCoordinator(onEvent func(ApprovalEvent)) *ApprovalCoordinator {
	return &ApprovalCoordinator{
		tickets: make(map[string]*ApprovalTicket),
		onEvent: onEvent,
	}
}

// NextRequestID returns a unique monotonic cross-task approval request ID.
func (c *ApprovalCoordinator) NextRequestID(taskID string) string {
	n := c.seq.Add(1)
	if taskID != "" {
		return fmt.Sprintf("subapr_%s_%d", taskID, n)
	}
	return fmt.Sprintf("subapr_%d", n)
}

// Open registers a new pending ApprovalTicket bound to req and binding.
// Duplicate or empty RequestIDs are always assigned a unique coordinator-owned
// ID under lock so concurrent subagents can never overwrite each other (#463).
func (c *ApprovalCoordinator) Open(req TaskApprovalRequest, binding ApprovalBinding) *ApprovalTicket {
	c.mu.Lock()
	if strings.TrimSpace(req.RequestID) == "" {
		req.RequestID = c.NextRequestID(req.TaskID)
	}
	for {
		if _, exists := c.tickets[req.RequestID]; !exists {
			break
		}
		req.RequestID = c.NextRequestID(req.TaskID)
	}
	binding.RequestID = req.RequestID
	req.Action.RequestID = req.RequestID

	t := &ApprovalTicket{
		request:   req,
		binding:   binding,
		state:     ApprovalPending,
		createdAt: time.Now().UTC(),
		done:      make(chan struct{}),
	}
	t.onSettle = func(st ApprovalState, reason string) {
		c.emit(ApprovalEvent{
			Kind:    string(st),
			Request: req,
			State:   st,
			Reason:  reason,
		})
	}

	c.tickets[req.RequestID] = t
	c.order = append(c.order, req.RequestID)
	// Keep bounded history of settled tickets.
	if len(c.order) > 256 {
		keep := make([]string, 0, len(c.order))
		excess := len(c.order) - 256
		for _, id := range c.order {
			if excess > 0 {
				if existing, ok := c.tickets[id]; ok && existing.State().IsTerminal() {
					delete(c.tickets, id)
					excess--
					continue
				}
			}
			keep = append(keep, id)
		}
		c.order = keep
	}
	c.mu.Unlock()

	c.emit(ApprovalEvent{
		Kind:    "requested",
		Request: req,
		State:   ApprovalPending,
	})
	return t
}

// Resolve settles a pending ticket by requestID with optional strict binding check.
func (c *ApprovalCoordinator) Resolve(requestID string, reply approval.Reply, expected *ApprovalBinding) error {
	if c == nil {
		return approval.ErrDuplicateReply
	}
	c.mu.RLock()
	t := c.tickets[strings.TrimSpace(requestID)]
	c.mu.RUnlock()
	if t == nil {
		return newError(CodeStaleApproval, errors.Join(ErrStaleApproval, approval.ErrStaleApproval), "", fmt.Sprintf("unknown or expired approval request %q", requestID))
	}
	_, err := t.Resolve(reply, expected)
	return err
}

// Revoke revokes a single pending ticket by requestID.
func (c *ApprovalCoordinator) Revoke(requestID, reason string) bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	t := c.tickets[strings.TrimSpace(requestID)]
	c.mu.RUnlock()
	if t == nil {
		return false
	}
	return t.Revoke(reason)
}

// RevokeTask revokes all pending tickets belonging to taskID and returns the count.
func (c *ApprovalCoordinator) RevokeTask(taskID, reason string) int {
	if c == nil || strings.TrimSpace(taskID) == "" {
		return 0
	}
	c.mu.RLock()
	var targets []*ApprovalTicket
	for _, t := range c.tickets {
		if t.binding.TaskID == taskID && t.State() == ApprovalPending {
			targets = append(targets, t)
		}
	}
	c.mu.RUnlock()

	revoked := 0
	for _, t := range targets {
		if t.Revoke(reason) {
			revoked++
		}
	}
	return revoked
}

// RevokeAll revokes all currently pending tickets across all tasks.
func (c *ApprovalCoordinator) RevokeAll(reason string) int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	var targets []*ApprovalTicket
	for _, t := range c.tickets {
		if t.State() == ApprovalPending {
			targets = append(targets, t)
		}
	}
	c.mu.RUnlock()

	revoked := 0
	for _, t := range targets {
		if t.Revoke(reason) {
			revoked++
		}
	}
	return revoked
}

// Pending returns an ordered snapshot of all currently pending cross-task approvals.
func (c *ApprovalCoordinator) Pending() []TaskApprovalRequest {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []TaskApprovalRequest
	for _, id := range c.order {
		if t := c.tickets[id]; t != nil && t.State() == ApprovalPending {
			out = append(out, t.Request())
		}
	}
	return out
}

// Get returns the immutable snapshot for requestID.
func (c *ApprovalCoordinator) Get(requestID string) (ApprovalTicketSnapshot, bool) {
	if c == nil {
		return ApprovalTicketSnapshot{}, false
	}
	c.mu.RLock()
	t := c.tickets[strings.TrimSpace(requestID)]
	c.mu.RUnlock()
	if t == nil {
		return ApprovalTicketSnapshot{}, false
	}
	return t.Snapshot(), true
}

func (c *ApprovalCoordinator) emit(ev ApprovalEvent) {
	if c != nil && c.onEvent != nil {
		c.onEvent(ev)
	}
}
