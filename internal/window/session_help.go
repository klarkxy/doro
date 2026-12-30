package window

import (
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

// The bootstrap mounts the original native object from this private
// export. A deferred window may attach after public turns have run.
func (*windowOverlayRegistry) HelpGlobalExport() (string, string) {
	return internalWindowModuleName, "session"
}

func (*deferredWindowOverlayRegistry) HelpGlobalExport() (string, string) {
	return internalWindowModuleName, "session"
}

// Both standalone windows and reattachable bridges expose the same global.
// Preserve the sync/async choice at each actual binding site.
func windowSessionFunc(member string, sync bool, handler mode.HostFuncHandler) *mode.HostFunc {
	summary, detail := windowSessionHelp(member)
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name: "session." + member, Sync: sync, Description: summary, Detail: detail,
	}, handler)
}

func windowSessionHelp(member string) (summary, detail string) {
	switch member {
	case "status":
		return "session.status() -> {session_id, state, vm_generation, turn_count, cwd, modules, host_caps, ...}",
			`Read the window's host_caps, modules, trust_mode, floor_depth, fold and color settings. has_archive is only present for a host-managed session.
Example: session.status().modules`
	case "history":
		return "session.history(limit?) -> [{turn_seq, actor, code, status, folded_result, ...}]",
			`Read public turns in order. limit selects recent turns (nonnegative integer, default 0 for all retained turns). value_available, preview and truncated describe the end of that turn. History survives a reset, but live _n bindings do not. Use session.show(turn_seq) for the recorded result.
Example: session.history(3)`
	case "show":
		return "session.show(n) -> {turn_seq, actor, code, status, result, logs, rendered, ...}",
			`Read one retained turn by positive turn number. result is the recorded output and may be a preview. has_result, value_available, preview and truncated describe that turn. Check the current VM before reusing _n. See logs_truncated, logs_dropped and error_message for diagnostics. Missing turns throw.
Example: session.show(1)`
	case "set":
		return "session.set(opts) -> {agent_code_fold, result_fold, color}",
			`Change display settings only. Omitted fields retain current settings. Integer fold sets both thresholds, then agent_code_fold and result_fold override individually. color is boolean. Trust and capabilities cannot be changed.
Example: session.set({result_fold: 10})`
	case "reset":
		return "session.reset() -> {action, scheduled, session_id, state, vm_generation}",
			`Schedule a fresh VM after the current turn. Live bindings are lost. A successful host-managed reset deletes the stored archive and clears its in-memory record. Save needed values first. session.restore() cannot recover them afterward. The returned generation precedes the reset.
Example: session.reset()`
	case "close":
		return "session.close() -> {action, scheduled, session_id, state, vm_generation}",
			`Schedule session closure after the current turn. Live state is discarded. A host-managed close also deletes the persisted archive.
Example: session.close()`
	case "archive", "restore":
		return host.SessionHelp(member)
	case "diff":
		return "await session.diff(path?) -> FileDiff | FileDiff[] | null",
			`Inspect current-task file diffs with bounded unified output, pre-task Git status, and external-drift detection.
Example: await session.diff("src/app.ts")`
	case "undo":
		return "await session.undo(path?) -> UndoResult | {undone, conflicts}",
			`Revert current-task file modifications for one path or all tracked files. Refuses to overwrite files modified externally after doro's edit.
Example: await session.undo("src/app.ts")`
	}
	return "", ""
}

func (r *deferredWindowOverlayRegistry) HelpGlobalAttached(name string) bool {
	if name != "session" {
		return true
	}
	if r.bridge == nil {
		return false
	}
	_, err := r.bridge.activeWindow()
	return err == nil
}
