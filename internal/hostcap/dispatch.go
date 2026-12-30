package hostcap

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

const execBoundaryNote = "subprocess runs with host-user privileges (no OS sandbox); PathGuard applies to cwd checks only"

func (w *workspace) approvalEngine(ctx context.Context) *approval.Engine {
	if eng := approval.FromContext(ctx); eng != nil {
		return eng
	}
	if st := w.activeState(ctx); st != nil {
		if eng := st.ApprovalEngine(); eng != nil {
			return eng
		}
	}
	return w.approval
}

func (w *workspace) checkApproval(ctx context.Context, act approval.Action, rh *receipts.Handle) error {
	eng := w.approvalEngine(ctx)
	if eng == nil {
		return nil
	}
	return eng.Check(ctx, act, rh)
}

func (w *workspace) isOutOfWorkspace(absPath string) bool {
	if w.guard == nil || absPath == "" {
		return false
	}
	_, ok := w.guard.MatchRoot(absPath)
	return !ok
}

func (w *workspace) activeTracker(ctx context.Context) *filediff.Tracker {
	if st := w.activeState(ctx); st != nil && st.Tracker() != nil {
		return st.Tracker()
	}
	if w.state != nil {
		return w.state.Tracker()
	}
	return nil
}

func (w *workspace) activeVault(ctx context.Context) *secrets.Vault {
	if st := w.activeState(ctx); st != nil && st.Vault() != nil {
		return st.Vault()
	}
	if w.state != nil {
		return w.state.Vault()
	}
	return nil
}

func (w *workspace) activeBGProc(ctx context.Context) *bgproc.Manager {
	st := w.activeState(ctx)
	if st != nil && st != w.state {
		if mgr := st.BGProc(); mgr != nil {
			return mgr
		}
	}
	if w.buildBGProc != nil {
		return w.buildBGProc
	}
	if st != nil {
		if mgr := st.BGProc(); mgr != nil {
			return mgr
		}
	}
	if w.state != nil {
		return w.state.BGProc()
	}
	return nil
}

func (w *workspace) activeBGSecrets(ctx context.Context) *bgSecretStore {
	st := w.activeState(ctx)
	if st != nil && st != w.state && st.BGSecrets() != nil {
		return st.BGSecrets()
	}
	if w.buildBGSecrets != nil {
		return w.buildBGSecrets
	}
	if st != nil && st.BGSecrets() != nil {
		return st.BGSecrets()
	}
	if w.state != nil {
		return w.state.BGSecrets()
	}
	return nil
}

func (w *workspace) resolveSecretEnv(ctx context.Context, raw map[string]any, scrubber *secrets.SecretScrubber) (map[string]string, []string, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	vault := w.activeVault(ctx)
	state := w.activeState(ctx)

	keys := slices.Sorted(maps.Keys(raw))
	if state != nil && state.CaseFold() {
		seen := make(map[string]string, len(keys))
		for _, k := range keys {
			if err := validateEnvKey(k); err != nil {
				return nil, nil, err
			}
			ck := canonicalEnvKey(k, true)
			if _, dup := seen[ck]; dup {
				return nil, nil, fmt.Errorf("%w: conflicting secretEnv variable names differing only in case", mode.ErrInvalidArgument)
			}
			seen[ck] = k
		}
	}

	resolved := make(map[string]string, len(keys))
	names := make([]string, 0, len(keys))
	for _, targetName := range keys {
		if err := validateEnvKey(targetName); err != nil {
			return nil, nil, err
		}
		if secrets.IsSecretEnvVar(targetName) {
			return nil, nil, secrets.ErrModelKeyForbidden
		}
		if secrets.IsProtectedInternalEnvVar(targetName) {
			return nil, nil, fmt.Errorf("%w: refusing to override protected internal environment variable via secretEnv", mode.ErrInvalidArgument)
		}

		ref, err := extractSecretRef(raw[targetName])
		if err != nil {
			return nil, nil, err
		}
		if secrets.IsSecretEnvVar(ref) {
			return nil, nil, secrets.ErrModelKeyForbidden
		}
		if vault == nil {
			return nil, nil, fmt.Errorf("%w: secret vault unavailable for secretEnv", mode.ErrInvalidArgument)
		}
		val, ok, err := vault.ResolveForSubprocess(ref)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return nil, nil, fmt.Errorf("%w: secretEnv variable could not be resolved from window vault", mode.ErrInvalidArgument)
		}
		if w.modelKeySecrets != nil && (w.modelKeySecrets.MatchesValue(val) || (w.modelKeySecrets.MaxSecretLen() > 0 && w.modelKeySecrets.RedactOverlapping(val) != val)) {
			return nil, nil, secrets.ErrModelKeyForbidden
		}
		if scrubber != nil {
			scrubber.RegisterValue(val)
		}
		if state != nil && state.Secrets() != nil && state.Secrets() != scrubber {
			state.Secrets().RegisterValue(val)
		}
		resolved[targetName] = val
		names = append(names, targetName)
	}
	return resolved, names, nil
}

func extractSecretRef(rawVal any) (string, error) {
	switch v := rawVal.(type) {
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return "", fmt.Errorf("%w: secretEnv reference must be non-empty", mode.ErrInvalidArgument)
		}
		return s, nil
	case map[string]any:
		marker, hasMarker := v["__doro_secret"].(bool)
		id, hasID := v["id"].(string)
		if !hasMarker || !marker || !hasID || strings.TrimSpace(id) == "" {
			return "", fmt.Errorf("%w: secretEnv object must be a valid SecretHandle ({ __doro_secret: true, id })", mode.ErrInvalidArgument)
		}
		return strings.TrimSpace(id), nil
	default:
		return "", fmt.Errorf("%w: secretEnv value must be a secret env name string or SecretHandle object", mode.ErrInvalidArgument)
	}
}

// injectSecretEnv returns a copy of base with authorized secretEnv bindings
// applied for a single subprocess launch. It never mutates base or WindowState.
func injectSecretEnv(base []string, secretValues map[string]string, caseFold bool) []string {
	if len(secretValues) == 0 {
		return base
	}
	overrideKeys := make(map[string]struct{}, len(secretValues))
	for k := range secretValues {
		overrideKeys[canonicalEnvKey(k, caseFold)] = struct{}{}
	}
	out := make([]string, 0, len(base)+len(secretValues))
	for _, entry := range base {
		if k, _, ok := strings.Cut(entry, "="); ok {
			if _, replaced := overrideKeys[canonicalEnvKey(k, caseFold)]; replaced {
				continue
			}
		}
		out = append(out, entry)
	}
	for _, k := range slices.Sorted(maps.Keys(secretValues)) {
		out = append(out, k+"="+secretValues[k])
	}
	return out
}

// FileDiffToJSMap converts a filediff.FileDiff into the canonical JS object
// returned by session.diff() and legacy fs.diff(), optionally applying redact.
func FileDiffToJSMap(d filediff.FileDiff, redact func(string) string) map[string]any {
	clean := func(s string) string {
		if redact != nil && s != "" {
			return redact(s)
		}
		return s
	}
	m := map[string]any{
		"id":             clean(d.ID),
		"path":           clean(d.Path),
		"change_type":    d.ChangeType,
		"pre_task_git":   string(d.PreTaskGit),
		"additions":      int64(d.Additions),
		"deletions":      int64(d.Deletions),
		"binary":         d.Binary,
		"truncated":      d.Truncated,
		"unified":        clean(d.Unified),
		"old_version":    clean(d.OldVersion),
		"new_version":    clean(d.NewVersion),
		"can_undo":       d.CanUndo,
		"external_drift": d.ExternalDrift,
	}
	if d.UndoBlockedWhy != "" {
		m["undo_blocked_why"] = clean(d.UndoBlockedWhy)
	}
	return m
}

func fileDiffToJSMap(d filediff.FileDiff) map[string]any {
	return FileDiffToJSMap(d, nil)
}

func commandBasename(cmdName string) string {
	s := strings.TrimSpace(cmdName)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	b := filepath.Base(s)
	if b == "." || b == "/" {
		return s
	}
	return b
}

func (w *workspace) safeDisplayDir(ctx context.Context, absDir string) string {
	if absDir == "" {
		return ""
	}
	if w.guard != nil && w.guard.Confined() {
		return w.guard.DisplayPath(absDir, w.guard.EffectiveCWD(ctx))
	}
	return filepath.ToSlash(absDir)
}

func (w *workspace) safeDisplayExecTarget(ctx context.Context, execTarget string) string {
	if execTarget == "" {
		return ""
	}
	if w.guard != nil && w.guard.Confined() && filepath.IsAbs(execTarget) {
		if _, inWS := w.guard.MatchRoot(execTarget); inWS {
			return w.guard.DisplayPath(execTarget, w.guard.EffectiveCWD(ctx))
		}
	}
	return filepath.ToSlash(execTarget)
}

func formatExecApprovalDetail(execTarget string, args []string, displayCWD string, scrubber *secrets.SecretScrubber) string {
	targetDisp := filepath.ToSlash(strings.TrimSpace(execTarget))
	if scrubber != nil {
		targetDisp = scrubber.RedactOverlapping(targetDisp)
		displayCWD = scrubber.RedactOverlapping(displayCWD)
	}

	var argsBuf strings.Builder
	argsBuf.WriteByte('[')
	const maxArgsSummaryBytes = 256
	truncatedArgs := false
	for i, a := range args {
		if i > 0 {
			argsBuf.WriteString(", ")
		}
		redactedArg := a
		if scrubber != nil {
			redactedArg = scrubber.RedactOverlapping(redactedArg)
		}
		quoted := strconv.Quote(redactedArg)
		if len(quoted) > 96 {
			quoted = secrets.TruncateUTF8Bytes(quoted, 92) + `..."`
		}
		if argsBuf.Len()+len(quoted) > maxArgsSummaryBytes {
			truncatedArgs = true
			if i > 0 {
				fmt.Fprintf(&argsBuf, "+%d more", len(args)-i)
			} else {
				argsBuf.WriteString(secrets.TruncateUTF8Bytes(quoted, maxArgsSummaryBytes-16))
				argsBuf.WriteString("...")
			}
			break
		}
		argsBuf.WriteString(quoted)
	}
	argsBuf.WriteByte(']')
	_ = truncatedArgs

	detail := fmt.Sprintf("bin=%s args=%s cwd=%s", targetDisp, argsBuf.String(), filepath.ToSlash(displayCWD))
	if scrubber != nil {
		detail = scrubber.RedactOverlapping(detail)
	}
	if len(detail) > 512 {
		detail = secrets.TruncateUTF8Bytes(detail, 509) + "..."
	}
	return detail
}

func receiptErrorCategory(err error, fallback string) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, approval.ErrDenied), errors.Is(err, approval.ErrNoChannel):
		return "permission_denied"
	case errors.Is(err, pathguard.ErrPathGuardDenied):
		return "path_guard"
	case errors.Is(err, filediff.ErrConcurrentModification), errors.Is(err, filediff.ErrUndoConflict), errors.Is(err, approval.ErrWriteConflict):
		return "conflict"
	case errors.Is(err, filediff.ErrBinaryFile):
		return "binary_file"
	case errors.Is(err, secrets.ErrModelKeyForbidden):
		return "secret_forbidden"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return fallback
	}
}
