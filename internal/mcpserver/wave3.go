package mcpserver

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

const (
	// StatusApprovalRequired is returned when a host action requires dispatch-time
	// approval under --approval mutating|all but doro mcp has no interactive human
	// confirmation channel (approval.ErrNoChannel; 0 side effects).
	StatusApprovalRequired = "approval_required"

	// StatusApprovalDenied is returned when a host action is rejected by an active
	// approval policy such as --approval readonly (0 side effects).
	StatusApprovalDenied = "approval_denied"

	defaultDiffSummaryMaxBytes = 8 * 1024
	defaultDiffSummaryMaxFiles = 64
)

// DiffFileSummary summarizes one file mutated during a run_code turn without
// embedding full unified diff bodies in the MCP response envelope.
// When a file is written, edited, or deleted multiple times within the same
// turn, Additions, Deletions, Binary, ChangeType, and Version reflect the
// latest cumulative tracker snapshot against the pre-task baseline (matching
// `await session.diff(path)` without double-counting).
type DiffFileSummary struct {
	Path       string `json:"path"`
	ChangeType string `json:"change_type"` // "created" | "modified" | "deleted"
	Additions  int    `json:"additions,omitempty"`
	Deletions  int    `json:"deletions,omitempty"`
	Binary     bool   `json:"binary,omitempty"`
	Version    string `json:"version,omitempty"`
	DiffID     string `json:"diff_id,omitempty"`
}

// DiffSummary provides a compact, bounded overview of files mutated during a
// run_code turn and directs callers to `await session.diff(path)` for unified diffs.
type DiffSummary struct {
	Files         []DiffFileSummary `json:"files,omitempty"`
	TotalFiles    int               `json:"total_files"`
	Truncated     bool              `json:"truncated,omitempty"`
	DrillDownHint string            `json:"drill_down_hint,omitempty"`
}

func receiptsBudgetForResultCap(maxResultBytes int) int {
	if maxResultBytes <= 0 || maxResultBytes >= 32*1024 {
		return receipts.DefaultMaxJSONBytes
	}
	budget := maxResultBytes / 2
	if budget < 256 {
		budget = 256
	}
	if budget > receipts.DefaultMaxJSONBytes {
		budget = receipts.DefaultMaxJSONBytes
	}
	return budget
}

func diffSummaryBudgetForResultCap(maxResultBytes int) int {
	if maxResultBytes <= 0 || maxResultBytes >= 32*1024 {
		return defaultDiffSummaryMaxBytes
	}
	budget := maxResultBytes / 4
	if budget < 256 {
		budget = 256
	}
	if budget > defaultDiffSummaryMaxBytes {
		budget = defaultDiffSummaryMaxBytes
	}
	return budget
}

func isEffectiveFileMutation(item receipts.Receipt) bool {
	if item.Status != receipts.StatusCompleted || !item.Mutating {
		return false
	}
	if item.Diff != nil {
		return true
	}
	return item.Kind == receipts.KindSessionSave
}

func isNoOpFileMutationReceipt(item receipts.Receipt) bool {
	if isEffectiveFileMutation(item) {
		return false
	}
	switch item.Kind {
	case receipts.KindFSWrite, receipts.KindFSEdit, receipts.KindFSRemove:
		return true
	default:
		return false
	}
}

func buildDiffSummary(summary receipts.TurnSummary, ephemeral bool, maxBytes int, redact func(string) string) *DiffSummary {
	if summary.Total == 0 {
		return nil
	}
	clean := func(s string) string {
		if redact != nil && s != "" {
			return redact(s)
		}
		return s
	}

	idxByKey := make(map[string]int)
	revertedByPath := make(map[string]int)
	revertedKeyByPath := make(map[string]string)
	seenMutatedPaths := make(map[string]struct{})
	seenNoOpMutationPaths := make(map[string]struct{})
	files := make([]DiffFileSummary, 0, len(summary.MutatedPaths))
	truncated := summary.Truncated

	for _, item := range summary.Items {
		if !isEffectiveFileMutation(item) {
			if isNoOpFileMutationReceipt(item) {
				if p := clean(strings.TrimSpace(item.Target)); p != "" {
					seenNoOpMutationPaths[p] = struct{}{}
				}
			}
			continue
		}
		path := clean(strings.TrimSpace(item.Target))
		if path == "" {
			continue
		}
		changeType := "modified"
		isUndoReceipt := false
		if item.Diff != nil && item.Diff.ChangeType != "" {
			switch item.Diff.ChangeType {
			case "removed_created_file":
				changeType = "deleted"
				isUndoReceipt = true
			case "restored":
				changeType = "modified"
				isUndoReceipt = true
			default:
				changeType = item.Diff.ChangeType
			}
		} else if item.Kind == receipts.KindFSRemove {
			changeType = "deleted"
		}
		entry := DiffFileSummary{
			Path:       path,
			ChangeType: changeType,
		}
		if item.Diff != nil {
			entry.Additions = max(0, item.Diff.Additions)
			entry.Deletions = max(0, item.Diff.Deletions)
			entry.Binary = item.Diff.Binary
			entry.Version = clean(item.Diff.Version)
			entry.DiffID = clean(item.Diff.DiffID)
		}

		// Tracker-generated diffs carry cumulative stats vs the pre-task baseline;
		// key by DiffID when available (so same-named files across cd() stay distinct
		// and re-edits after cd() merge cleanly), and replace with the latest snapshot
		// instead of summing repeated cumulative counts.
		key := path
		if entry.DiffID != "" {
			key = "id:" + entry.DiffID
		}
		seenMutatedPaths[path] = struct{}{}
		isRevertedEntry := isUndoReceipt || (item.Diff != nil && item.Diff.Reverted)

		if existingIdx, ok := idxByKey[key]; ok {
			cur := files[existingIdx]
			if item.Diff != nil {
				cur.Path = entry.Path
				cur.ChangeType = entry.ChangeType
				cur.Additions = entry.Additions
				cur.Deletions = entry.Deletions
				cur.Binary = entry.Binary
				cur.Version = entry.Version
				cur.DiffID = entry.DiffID
			} else {
				cur.Path = entry.Path
				cur.ChangeType = entry.ChangeType
			}
			files[existingIdx] = cur
			if isRevertedEntry {
				revertedByPath[path] = existingIdx
				revertedKeyByPath[path] = key
			} else {
				delete(revertedByPath, path)
				delete(revertedKeyByPath, path)
			}
			continue
		}
		// When a file was undone/reverted earlier in the turn and then re-written
		// with a fresh DiffID, replace the reverted slot in place so the same file
		// is never double-counted or left with stale stats.
		if revIdx, ok := revertedByPath[path]; ok {
			if oldKey, hasOld := revertedKeyByPath[path]; hasOld && oldKey != key {
				delete(idxByKey, oldKey)
			}
			files[revIdx] = entry
			idxByKey[key] = revIdx
			if isRevertedEntry {
				revertedKeyByPath[path] = key
			} else {
				delete(revertedByPath, path)
				delete(revertedKeyByPath, path)
			}
			continue
		}
		idx := len(files)
		idxByKey[key] = idx
		files = append(files, entry)
		if isRevertedEntry {
			revertedByPath[path] = idx
			revertedKeyByPath[path] = key
		}
	}

	// Include any overflow paths captured in MutatedPaths ONLY when item retention
	// actually truncated/dropped receipts, while never re-injecting paths observed
	// only as dry-run writes or missing-file removes.
	if summary.Truncated || summary.Dropped > 0 {
		for _, rawPath := range summary.MutatedPaths {
			path := clean(strings.TrimSpace(rawPath))
			if path == "" {
				continue
			}
			if _, exists := seenMutatedPaths[path]; exists {
				continue
			}
			if _, noOp := seenNoOpMutationPaths[path]; noOp {
				continue
			}
			seenMutatedPaths[path] = struct{}{}
			files = append(files, DiffFileSummary{
				Path:       path,
				ChangeType: "modified",
			})
		}
	}

	if len(files) == 0 {
		return nil
	}

	totalFiles := len(files)
	if len(files) > defaultDiffSummaryMaxFiles {
		files = files[:defaultDiffSummaryMaxFiles]
		truncated = true
	}

	hint := "Call await session.diff(path) inside run_code for bounded unified diffs and pre_task_git / external_drift details."
	if ephemeral {
		hint = "Ephemeral window closed; use a named session and call await session.diff(path) inside run_code for unified diffs."
	}

	ds := &DiffSummary{
		Files:         files,
		TotalFiles:    totalFiles,
		Truncated:     truncated,
		DrillDownHint: clean(hint),
	}
	return enforceDiffSummaryBudget(ds, maxBytes)
}

func enforceDiffSummaryBudget(ds *DiffSummary, maxBytes int) *DiffSummary {
	if ds == nil || maxBytes <= 0 {
		return ds
	}
	if raw, err := json.Marshal(ds); err == nil && len(raw) <= maxBytes {
		return ds
	}
	ds.Truncated = true
	orig := ds.Files
	lo, hi := 0, len(orig)
	best := 0
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := *ds
		cand.Files = orig[:mid]
		if raw, err := json.Marshal(&cand); err == nil && len(raw) <= maxBytes {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if best == 0 {
		ds.Files = nil
	} else {
		ds.Files = orig[:best]
	}
	return ds
}

func redactTurnSummary(in *receipts.TurnSummary, redact func(string) string) *receipts.TurnSummary {
	if in == nil {
		return nil
	}
	cp := *in
	clean := func(s string) string {
		if redact != nil && s != "" {
			return redact(s)
		}
		return s
	}
	if len(in.MutatedPaths) > 0 {
		cp.MutatedPaths = make([]string, len(in.MutatedPaths))
		for i, p := range in.MutatedPaths {
			cp.MutatedPaths[i] = clean(p)
		}
	}
	if len(in.UnknownPaths) > 0 {
		cp.UnknownPaths = make([]string, len(in.UnknownPaths))
		for i, p := range in.UnknownPaths {
			cp.UnknownPaths[i] = clean(p)
		}
	}
	if len(in.Items) > 0 {
		cp.Items = make([]receipts.Receipt, len(in.Items))
		for i, item := range in.Items {
			rec := item
			rec.Target = clean(rec.Target)
			rec.ErrorCategory = clean(rec.ErrorCategory)
			rec.ErrorBrief = clean(rec.ErrorBrief)
			if item.Diff != nil {
				d := *item.Diff
				d.Version = clean(d.Version)
				d.DiffID = clean(d.DiffID)
				rec.Diff = &d
			}
			if item.Command != nil {
				c := *item.Command
				c.Command = clean(c.Command)
				c.ProcessID = clean(c.ProcessID)
				if item.Command.ExitCode != nil {
					ec := *item.Command.ExitCode
					c.ExitCode = &ec
				}
				rec.Command = &c
			}
			cp.Items[i] = rec
		}
	}
	return &cp
}

func redactReconcileReport(in *host.ReconcileReport, maxBytes int, redact func(string) string) *host.ReconcileReport {
	if in == nil || in.IsEmpty() {
		return nil
	}
	cp := in.Clone()
	clean := func(s string) string {
		if redact != nil && s != "" {
			return redact(s)
		}
		return s
	}
	for i := range cp.Files {
		cp.Files[i].Path = clean(cp.Files[i].Path)
		cp.Files[i].Detail = clean(cp.Files[i].Detail)
	}
	for i := range cp.Unchanged {
		cp.Unchanged[i] = clean(cp.Unchanged[i])
	}
	for i := range cp.ExternallyModified {
		cp.ExternallyModified[i] = clean(cp.ExternallyModified[i])
	}
	for i := range cp.Missing {
		cp.Missing[i] = clean(cp.Missing[i])
	}
	for i := range cp.OutOfBounds {
		cp.OutOfBounds[i] = clean(cp.OutOfBounds[i])
	}
	for i := range cp.UnrecoveredBindings {
		cp.UnrecoveredBindings[i] = clean(cp.UnrecoveredBindings[i])
	}

	if maxBytes > 0 {
		if raw, err := json.Marshal(cp); err == nil && len(raw) > maxBytes {
			// Drop verbose per-file hash entries first, then trim path lists in
			// ascending priority order so Beat-1 reconcile strictly fits maxBytes.
			cp.Files = nil
			trimTargets := []*[]string{
				&cp.Unchanged,
				&cp.UnrecoveredBindings,
				&cp.OutOfBounds,
				&cp.Missing,
				&cp.ExternallyModified,
			}
			for _, listPtr := range trimTargets {
				if raw, err := json.Marshal(cp); err == nil && len(raw) <= maxBytes {
					break
				}
				for len(*listPtr) > 0 {
					*listPtr = (*listPtr)[:len(*listPtr)-1]
					if raw, err := json.Marshal(cp); err == nil && len(raw) <= maxBytes {
						break
					}
				}
			}
		}
	}
	return cp
}

// applyApprovalOutcome translates dispatch-time approval denials (ErrNoChannel
// under --approval mutating|all, or readonly policy denial) into explicit
// structured MCP status/error/notice fields while guaranteeing 0 side effects.
func applyApprovalOutcome(out *RunCodeOutput, summary receipts.TurnSummary, res mode.Result) (forceErr bool) {
	if out == nil {
		return false
	}

	var noChannelCount, readonlyCount int
	for _, item := range summary.Items {
		if item.Status != receipts.StatusDenied {
			continue
		}
		switch item.ErrorCategory {
		case "approval_unavailable":
			noChannelCount++
		case "readonly_policy":
			readonlyCount++
		}
	}

	errHasNoChannel := out.Error != nil && strings.Contains(out.Error.Message, approval.ErrNoChannel.Error())
	errHasDenied := out.Error != nil && strings.Contains(out.Error.Message, approval.ErrDenied.Error())

	if res.Status == mode.StatusRuntimeError && out.Error != nil {
		if errHasNoChannel || (noChannelCount > 0 && strings.Contains(strings.ToLower(out.Error.Message), "approval")) {
			out.Status = StatusApprovalRequired
			errCopy := *out.Error
			errCopy.Status = mode.Status(StatusApprovalRequired)
			out.Error = &errCopy
			appendNoticeField(&out.Notice, "Host action requires interactive approval (ErrNoChannel): doro mcp has no interactive human confirmation channel under the active --approval policy; 0 side effects were executed.")
			return true
		}
		if errHasDenied && readonlyCount > 0 {
			out.Status = StatusApprovalDenied
			errCopy := *out.Error
			errCopy.Status = mode.Status(StatusApprovalDenied)
			out.Error = &errCopy
			appendNoticeField(&out.Notice, "Host action was denied by the active readonly approval policy; 0 side effects were executed.")
			return true
		}
	}

	if noChannelCount > 0 {
		appendNoticeField(&out.Notice, fmt.Sprintf("%d host action(s) required interactive approval (approval_required / ErrNoChannel) and were denied with 0 side effects.", noChannelCount))
	} else if readonlyCount > 0 {
		appendNoticeField(&out.Notice, fmt.Sprintf("%d host action(s) were denied by the readonly approval policy with 0 side effects.", readonlyCount))
	}
	return false
}

func appendNoticeField(dst *string, addition string) {
	addition = strings.TrimSpace(addition)
	if dst == nil || addition == "" {
		return
	}
	if strings.TrimSpace(*dst) == "" {
		*dst = addition
		return
	}
	if strings.Contains(*dst, addition) {
		return
	}
	*dst = strings.TrimSpace(*dst) + " " + addition
}

// compactProjectContextForStatus builds a read-only, body-free diagnostic view
// for session.status() without duplicating full AGENTS.md contents.
func compactProjectContextForStatus(pc *projectctx.Context, confined bool, redact func(string) string) map[string]any {
	if pc == nil || pc.ProjectRoot == "" {
		return nil
	}
	clean := func(s string) string {
		if redact != nil && s != "" {
			return redact(s)
		}
		return s
	}
	cleanSlice := func(in []string) []any {
		if len(in) == 0 {
			return nil
		}
		out := make([]any, len(in))
		for i, s := range in {
			out[i] = clean(s)
		}
		return out
	}

	var instrPaths []any
	for _, src := range pc.Instructions {
		if src.Scope == "user" {
			continue
		}
		instrPaths = append(instrPaths, clean(src.Path))
	}

	out := map[string]any{
		"is_git_repo": pc.IsGitRepo,
	}
	if !confined {
		out["project_root"] = clean(filepath.ToSlash(pc.ProjectRoot))
	}
	if langs := cleanSlice(pc.Tooling.Languages); len(langs) > 0 {
		out["languages"] = langs
	}
	if tests := cleanSlice(pc.Tooling.TestHints); len(tests) > 0 {
		out["test_hints"] = tests
	}
	if len(instrPaths) > 0 {
		out["instruction_paths"] = instrPaths
	}
	if hint := clean(pc.MCPSummary()); hint != "" {
		out["hint"] = hint
	}
	if len(pc.Diagnostics) > 0 {
		out["diagnostics_count"] = int64(len(pc.Diagnostics))
	}
	return out
}

func hasReceiptFileMutation(summary receipts.TurnSummary) bool {
	var noOpPaths map[string]struct{}
	for _, item := range summary.Items {
		if isEffectiveFileMutation(item) {
			return true
		}
		if item.Mutating && (item.Status == receipts.StatusStarted || item.Status == receipts.StatusUnknown) {
			switch item.Kind {
			case receipts.KindFSWrite, receipts.KindFSEdit, receipts.KindFSRemove, receipts.KindSessionSave:
				return true
			}
		}
		if isNoOpFileMutationReceipt(item) {
			if p := strings.TrimSpace(item.Target); p != "" {
				if noOpPaths == nil {
					noOpPaths = make(map[string]struct{})
				}
				noOpPaths[p] = struct{}{}
			}
		}
	}
	if (summary.Truncated || summary.Dropped > 0) && len(summary.MutatedPaths) > 0 {
		for _, rawPath := range summary.MutatedPaths {
			p := strings.TrimSpace(rawPath)
			if p == "" {
				continue
			}
			if _, noOp := noOpPaths[p]; noOp {
				continue
			}
			return true
		}
	}
	return false
}

func hasReceiptBGProcActivity(summary receipts.TurnSummary) bool {
	for _, item := range summary.Items {
		if item.Kind == receipts.KindExecStart || item.Kind == receipts.KindExecRestart {
			return true
		}
		if item.Command != nil && item.Command.ProcessID != "" {
			return true
		}
	}
	return false
}

// summarizeReceiptsNotice appends unknown-write and runtime downstream failure
// cautions onto out.Notice without duplicating already-present text.
func summarizeReceiptsNotice(out *RunCodeOutput, summary receipts.TurnSummary, sources []DownstreamSourceStatus) {
	if out == nil || summary.Total == 0 {
		return
	}
	if summary.HasUnknownWrite {
		appendNoticeField(&out.Notice, "One or more mutating host or downstream operations were interrupted in flight with unknown outcome; inspect on-disk/downstream state before retrying mutating actions (no automatic retry was performed).")
	}
	if dsNotice := formatDownstreamFailureNotice(summary, sources); dsNotice != "" {
		appendNoticeField(&out.Notice, dsNotice)
	}
}

func sortStringsUnique(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}
