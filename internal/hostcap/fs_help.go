package hostcap

import (
	"fmt"

	"github.com/klarkxy/doro/mode"
)

// These notes travel with the actual HostFunc, including aliases on the
// workspace facade. Keep the shared one-line prompt signatures in readonly.go.
var resultBudgetHelp = fmt.Sprintf("The turn's preview/truncated flags describe output formatting (default %d bytes). Check the source result first, then keep it in a binding and return a count or slice.", mode.DefaultMaxResultBytes)

const sourceWarningHelp = " When present, source_warnings report partial or unverified calls even after aggregation. Check reason, hint and optional next_offset. source_warnings_dropped counts omitted warnings."

func entryLimitHelp() string {
	return fmt.Sprintf(`maxEntries bounds returned entries after filtering (positive integer, default %d, clamped to %d). Traversal skips sensitive paths, .git and node_modules directories.
Inspect the original array before slicing or serializing. If it has .complete, offset defaults to 0 and .offset and .maxEntries report the effective page. Repeat unchanged options with offset: page.nextOffset while .nextOffset is a number, on a stable tree. Only .complete === true verifies the end. .truncated is true for more entries, false at a verified end, null if unknown. If incomplete without a continuation, check .truncatedReason. Narrow the search on lookaheadLimit or fix access and restart on ioError.
Without .complete, treat coverage as unknown and do not assume offset support. Increase maxEntries or split by directory. Length alone cannot prove completeness.`, defaultListMaxEntries, hardListMaxEntries) + sourceWarningHelp
}

func fsHelpDetail(name string) string {
	switch name {
	case "fs.list":
		return `Read directory entries. dir defaults to "." (window cwd), recursive and includeHidden default to false. Each item has name, path, isDir and size in bytes.
` + entryLimitHelp() + "\n" + resultBudgetHelp + `
Example: const page = await require("fs").list(".", {recursive: true, maxEntries: 100}); ({count: page.length, complete: page.complete ?? null, nextOffset: page.nextOffset ?? null, reason: page.truncatedReason ?? null})`
	case "glob", "fs.glob":
		return `Find unique paths matching a nonempty pattern (*, ?, **, {a,b}). cwd defaults to the window directory and sets the base for returned paths. includeHidden defaults to false (explicit dot patterns can match). At most 64 brace expansions are considered. Offsets count unique matches in discovery order across brace alternatives. Each page is sorted independently. For maxPatterns or dedupLimit, page the alternatives separately and deduplicate.
` + entryLimitHelp() + "\n" + resultBudgetHelp + `
Example: const page = await require("fs").glob("**/*.go"); ({files: page.slice(0, 5), complete: page.complete ?? null, nextOffset: page.nextOffset ?? null, reason: page.truncatedReason ?? null})`
	case "fs.read":
		return fmt.Sprintf(`Read text from a permitted file. Use .content for the string, .bytes for returned bytes after redaction, and .version for the optimistic concurrency token to pass as expectedVersion to fs.write/fs.edit. startLine and endLine are inclusive, 1-based (default first through last). numbered defaults to false.
maxBytes is positive (default %d, clamped to %d). Ranges and numbered reads scan at most %d input bytes from the beginning. If .truncated, completeness is not guaranteed. Raise maxBytes or retry smaller line ranges for a byte limit. The scan ceiling still applies from the start even when startLine is later. Never use .bytes as a source offset.
%s
Example: const file = await require("fs").read("README.md", {endLine: 10}); ({text: file.content, version: file.version, partial: file.truncated})`, defaultReadMaxBytes, hardReadMaxBytes, maxLineScanFileBytes, resultBudgetHelp+sourceWarningHelp)
	case "fs.grep":
		return fmt.Sprintf(`Search lines under path (default ".", file or directory). Nonempty literal by default. regex (Go syntax), caseInsensitive and noIgnore default to false. glob optionally filters relative paths (up to %d expansions). noIgnore bypasses .gitignore and node_modules filtering. .git and path guards still apply during traversal.
mode defaults to "content" with {path, line, text} matches. context defaults to 0 (max %d). Positive context merges hunks into {path, startLine, endLine, matchLines, lines: [{line, text, match}]}. "files" returns paths and "count" returns {path, count} per matching file.
offset skips result items (default 0). maxMatches is positive (default %d, clamped to %d). Check .truncated and .truncatedReason. For maxMatches or maxOutput advance by matches.length, except maxOutput with context may cut a hunk. For a partial hunk, discard the page and retry the same offset with smaller maxMatches and unchanged context. If changing context, restart at offset 0 and replace earlier pages. Narrow path/glob on maxFiles or no progress. For maxFileBytes inspect large files separately with fs.read. If .ioError is true, even with maxMatches or maxOutput, check access, restart at offset 0 and replace earlier pages.
Budgets: %d files, %d bytes/file, %d output bytes, %d lines/hunk and %d context lines. Binary, oversized or unreadable files may be skipped. Text over %d bytes is clipped even if pagination ends. Check .textTruncated even when another limit also applies. Read full lines with fs.read.
%s
Example: const hits = await require("fs").grep("TODO", {glob: "**/*.go"}); ({sample: hits.matches.slice(0, 3), partial: hits.truncated, reason: hits.truncatedReason ?? null, textClipped: !!hits.textTruncated, ioError: !!hits.ioError})`,
			maxGrepGlobExpansions, maxGrepContext, defaultGrepMaxMatches, hardGrepMaxMatches,
			defaultGrepMaxFiles, maxGrepFileBytes, defaultGrepMaxOutputBytes, defaultGrepMaxHunkLines,
			defaultGrepMaxContextLines, maxGrepLineChars, resultBudgetHelp+sourceWarningHelp)
	case "fs.stat":
		return `Inspect a permitted path without reading its contents. size is in bytes. Missing paths return {exists: false, isDir: false, size: 0}.
Example: await require("fs").stat("README.md")`
	case "fs.diff":
		return `Inspect bounded, secret-redacted unified diffs for files modified in the current task. Pass no arguments for an array of all current-task changes, or a path for a single file's diff (null if unchanged). Each entry includes pre_task_git, additions, deletions, unified, can_undo, and external_drift.
Example: await require("fs").diff()`
	case "fs.write":
		return `Atomically create or overwrite a permitted file with string content (preserves existing permissions, UTF-8 BOM, and CRLF line endings; never truncates the original on cancel or error). Optional opts: { expectedVersion?, dryRun? }. Returns { path, bytes, version, changeType, additions, deletions, diff, diffTruncated, dryRun? }.
Example: await require("fs").write("notes.txt", "draft", { dryRun: true })`
	case "fs.edit":
		return fmt.Sprintf(`Atomically modify a permitted text file up to %d bytes (rejects binary files; normalizes CRLF/LF transparently while preserving file line endings and UTF-8 BOM). Supports single hunk fs.edit(path, target, replacement, { replaceAll?, expectedVersion?, dryRun? }?) or multi-hunk fs.edit(path, { edits: [{ target, replacement, replaceAll? }], expectedVersion?, dryRun? }). All hunks validate in memory before writing. Returns { path, replacements, version, additions, deletions, diff, diffTruncated, dryRun? }.
Example: await require("fs").edit("notes.txt", "draft", "final")`, maxEditFileBytes)
	case "fs.remove":
		return `Delete a permitted file or directory recursively. A link is unlinked without deleting its target. Regular files capture a pre-delete baseline for fs.diff(). Missing paths return removed: false.
Example: await require("fs").remove("notes.txt")`
	}
	return ""
}
