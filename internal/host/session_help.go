package host

import "github.com/klarkxy/doro/mode"

// SessionHelp describes the asynchronous controls in a named MCP session.
// The interactive window reuses the same archive and restore contracts.
func SessionHelp(member string) (summary, detail string) {
	switch member {
	case "status":
		return "await session.status() -> {session_id, name, state, vm_generation, turn_count, has_archive, ...}",
			`Read logical session metadata without changing it. namespace, vm_id, cwd and archived_at may be absent. A new vm_generation means prior live bindings may be gone.
Example: (await session.status()).turn_count`
	case "history":
		return "await session.history(limit?) -> [{turn_seq, vm_generation, code, status, ...}]",
			`Read public turns across VM generations, oldest first. limit is a nonnegative integer selecting the newest turns (default 0 means all retained turns). Rows include turn, timestamp (an RFC 3339 string) and duration (nanoseconds). actor, participant, has_result, result_summary and error_message may be absent. Summaries do not preserve live values.
Example: await session.history(3)`
	case "archive":
		return "await session.archive() -> {session_id, name, has_archive, history_count, bindings?, ...}",
			`Inspect the last archive manifest without creating one. Check has_archive before reading optional archived_at, reason, vm_generation or bindings. Each binding has name, type, restorable and possibly unarchived_reason. Requires a host-managed session.
Example: (await session.archive()).has_archive`
	case "restore":
		return "await session.restore(names?) -> {restored, skipped?, values?}",
			`Restore archived JSON bindings into the live window, best effort. Pass one nonempty name or an array of names. Omit names or pass [] for all restorable bindings. Restoring a binding replaces the current value and its let/const mutability. Check skipped for failures. Requires a host-managed session.
Example: await session.restore(["rows"])`
	case "reset":
		return "await session.reset() -> {action, scheduled, session_id, state, vm_generation}",
			`Schedule a fresh VM after this turn. Live bindings are lost. A successful reset deletes the stored archive and clears its in-memory record. Save needed values before resetting. session.restore() cannot recover them afterward. Logical identity, cwd, environment and public history persist. The returned generation precedes the reset.
Example: await session.reset()`
	case "close":
		return "await session.close() -> {action, scheduled, session_id, state, vm_generation}",
			`Schedule termination after this turn. This discards live state and deletes the stored session archive. Save needed results first.
Example: await session.close()`
	case "diff":
		return "await session.diff(path?) -> FileDiff | FileDiff[]",
			`Inspect bounded current-task unified diffs (for one file or all tracked files when omitted) with pre_task_git, can_undo, and external_drift metadata.
Example: await session.diff("src/app.ts")`
	case "undo":
		return "await session.undo(path?) -> {path, action, new_version} | {undone, conflicts}",
			`Revert current-task file edits tracked in this session (one file when path is given, or all tracked files in reverse order when omitted), preserving pre-task Git state and rejecting externally modified files with conflict errors.
Example: await session.undo("src/app.ts")`
	}
	return "", ""
}

func sessionModuleFunc(member string, handler mode.HostFuncHandler) *mode.HostFunc {
	summary, detail := SessionHelp(member)
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name: "session." + member, Description: summary, Detail: detail,
	}, handler)
}
