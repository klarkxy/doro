package hostcap

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func (w *workspace) fsGrep(ctx context.Context, args []any) (res any, retErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx = w.withActiveCWD(ctx)
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: fs.grep(pattern, opts?) requires pattern", mode.ErrInvalidArgument)
	}
	pattern, ok := args[0].(string)
	if !ok || pattern == "" {
		return nil, fmt.Errorf("%w: fs.grep pattern must be a non-empty string", mode.ErrInvalidArgument)
	}

	searchPath := "."
	useRegex := false
	caseInsensitive := false
	maxMatches := defaultGrepMaxMatches
	grepMode := "content"
	contextLines := 0
	offset := 0
	noIgnore := false
	rawGlob := ""

	if len(args) >= 2 && args[1] != nil {
		opts, ok := args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: fs.grep opts must be an object", mode.ErrInvalidArgument)
		}
		if v, exists := opts["path"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: grep path must be a string", mode.ErrInvalidArgument)
			}
			if strings.TrimSpace(s) != "" {
				searchPath = s
			}
		}
		if v, exists := opts["regex"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: regex must be a boolean", mode.ErrInvalidArgument)
			}
			useRegex = b
		}
		if v, exists := opts["caseInsensitive"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: caseInsensitive must be a boolean", mode.ErrInvalidArgument)
			}
			caseInsensitive = b
		}
		if v, exists := opts["maxMatches"]; exists && v != nil {
			n, err := toPositiveInt64(v, "maxMatches")
			if err != nil {
				return nil, err
			}
			maxMatches = int(min(n, hardGrepMaxMatches))
		}
		if v, exists := opts["glob"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: glob must be a string", mode.ErrInvalidArgument)
			}
			if strings.ContainsRune(s, '\x00') {
				return nil, fmt.Errorf("%w: grep glob pattern contains NUL byte", pathguard.ErrPathGuardDenied)
			}
			rawGlob = s
		}
		if v, exists := opts["context"]; exists && v != nil {
			n, err := toNonNegativeInt(v, "context")
			if err != nil {
				return nil, err
			}
			if n > maxGrepContext {
				return nil, fmt.Errorf("%w: context must be between 0 and %d (got %d)", mode.ErrInvalidArgument, maxGrepContext, n)
			}
			contextLines = n
		}
		if v, exists := opts["mode"]; exists && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: grep mode must be a string", mode.ErrInvalidArgument)
			}
			switch s {
			case "content", "files", "count":
				grepMode = s
			default:
				return nil, fmt.Errorf("%w: grep mode must be one of \"content\", \"files\", \"count\"", mode.ErrInvalidArgument)
			}
		}
		if v, exists := opts["offset"]; exists && v != nil {
			n, err := toNonNegativeInt(v, "offset")
			if err != nil {
				return nil, err
			}
			offset = n
		}
		if v, exists := opts["noIgnore"]; exists && v != nil {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: noIgnore must be a boolean", mode.ErrInvalidArgument)
			}
			noIgnore = b
		}
	}

	var matcher func([]byte) bool
	if useRegex {
		expr := pattern
		if caseInsensitive {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			// syntax.Error.Error includes the caller's pattern.
			var parseErr *syntax.Error
			if errors.As(err, &parseErr) {
				return nil, fmt.Errorf("%w: invalid grep regex: %s", mode.ErrInvalidArgument, parseErr.Code)
			}
			return nil, fmt.Errorf("%w: invalid grep regex", mode.ErrInvalidArgument)
		}
		matcher = re.Match
	} else if caseInsensitive {
		lowerPat := strings.ToLower(pattern)
		matcher = func(line []byte) bool {
			return strings.Contains(strings.ToLower(string(line)), lowerPat)
		}
	} else {
		literal := []byte(pattern)
		matcher = func(line []byte) bool { return bytes.Contains(line, literal) }
	}
	globFilter, err := compileGrepGlob(rawGlob)
	if err != nil {
		return nil, err
	}

	activeCWD := w.readCWD(ctx)
	absTarget, displayTarget, hops, err := w.guard.ResolvePathFrom(activeCWD, searchPath, true)
	if err != nil {
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGrep, false, searchPath); rh != nil {
			rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		}
		return nil, err
	}
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGrep, false, displayTarget)
	if err := w.guard.CheckOperationWithHops(pathguard.PathOpGrep, searchPath, absTarget, displayTarget, hops); err != nil {
		rh.MarkDenied(receiptErrorCategory(err, "path_guard"), err.Error())
		return nil, err
	}
	if err := w.checkApproval(ctx, approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: w.isOutOfWorkspace(absTarget),
		Target:         displayTarget,
		Detail:         "fs.grep",
	}, rh); err != nil {
		return nil, err
	}
	rh.MarkStarted(nil)
	defer func() {
		if retErr != nil {
			rh.MarkFailed(receiptErrorCategory(retErr, "io_error"), retErr.Error(), nil)
		} else {
			rh.MarkCompleted(nil, nil)
		}
	}()

	info, err := os.Stat(absTarget)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("path not found: %q", displayTarget)
		}
		return nil, fmt.Errorf("cannot search %q", displayTarget)
	}

	p := grepPage{
		grepMode: grepMode, offset: offset, maxMatches: maxMatches, contextLines: contextLines,
		liveSecrets: w.liveSecrets(ctx), matcher: matcher, matches: make([]any, 0),
	}
	var buffers grepBuffers
	scannedFiles := 0
	scanFile := func(filePath, displayPath string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fi, err := os.Stat(filePath)
		if err != nil {
			p.ioError = true
			return nil
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		if fi.Size() > maxGrepFileBytes {
			p.oversized = true
			return nil
		}
		if scannedFiles >= grepMaxScannedFiles {
			p.truncated = true
			p.truncatedReason = "maxFiles"
			return errGrepLimitReached
		}
		scannedFiles++

		f, err := os.Open(filePath)
		if err != nil {
			p.ioError = true
			return nil
		}
		defer f.Close()
		return p.scanReader(ctx, &buffers, f, fi.Size(), displayPath)
	}

	if !info.IsDir() {
		// Match against filepath.Base(absTarget) — i.e., path relative to the target's
		// containing directory — for consistent, CWD-independent semantics with directory grep.
		if globFilter == nil || globFilter.Match(filepath.Base(absTarget)) {
			err := scanFile(absTarget, displayTarget)
			if err != nil && !errors.Is(err, errGrepLimitReached) {
				return nil, err
			}
		}
		return p.buildResult(), nil
	}

	var ignoreStack *pathguard.GitignoreStack
	if !noIgnore {
		ignoreStack = pathguard.LoadAncestorGitignores(w.guard, absTarget)
	}

	var walkDir func(dir string) error
	walkDir = func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		pushed := false
		if ignoreStack != nil {
			pushed = ignoreStack.PushDir(w.guard, dir)
		}
		if pushed {
			defer ignoreStack.Pop()
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			p.ioError = true
			return nil
		}
		// os.ReadDir sorts entries by lexical UTF-8 filename order, guaranteeing
		// stable deterministic traversal order across platforms.
		for _, d := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := d.Name()
			full := filepath.Join(dir, name)
			isDir := d.IsDir()

			// Always skip .git internals; skip node_modules by default unless noIgnore is set.
			if isDir && strings.EqualFold(name, ".git") {
				continue
			}
			if isDir && !noIgnore && strings.EqualFold(name, "node_modules") {
				continue
			}

			// PathGuard confinement and sensitive-path rules ALWAYS apply, even with noIgnore: true.
			if w.guard.IsSensitiveForTraversal(full) {
				continue
			}
			// Respect .gitignore rules (including nested .gitignore & negation) unless noIgnore is true.
			if ignoreStack != nil && ignoreStack.IsIgnored(full, isDir) {
				continue
			}

			if globFilter != nil {
				rel, relErr := filepath.Rel(absTarget, full)
				if relErr != nil {
					p.ioError = true
					continue
				}
				rel = filepath.ToSlash(rel)
				if (isDir && !globFilter.mayDescend(rel)) || (!isDir && !globFilter.Match(rel)) {
					continue
				}
			}

			allowed, guardErr := w.guard.CheckEntry(full, d)
			if guardErr != nil {
				p.ioError = true
				continue
			}
			if !allowed {
				continue
			}
			isLink := d.Type()&(os.ModeSymlink|fs.ModeIrregular) != 0
			if isLink {
				resolved, evalErr := filepath.EvalSymlinks(full)
				if evalErr != nil {
					// checkEntry already excluded protected destinations and
					// intermediate hops. Remaining failures invalidate offsets.
					p.ioError = true
					continue
				}
				if w.guard.IsSensitiveForTraversal(resolved) {
					continue
				}
			}

			if isDir {
				// Never descend into symlink/junction directories (matches filepath.WalkDir).
				if isLink {
					continue
				}
				if err := walkDir(full); err != nil {
					return err
				}
				continue
			}

			if err := scanFile(full, w.guard.DisplayPath(full, activeCWD)); err != nil {
				return err
			}
		}
		return nil
	}

	walkErr := walkDir(absTarget)
	if walkErr != nil && !errors.Is(walkErr, errGrepLimitReached) {
		return nil, walkErr
	}
	return p.buildResult(), nil
}

// Prune only anchored prefixes that cannot contain a matching file.
// A recursive ** or an unanchored basename still warrants a visit.
func (m *grepGlobMatcher) mayDescend(dir string) bool {
	parts := grepPathSegments(dir)
patterns:
	for _, p := range m.patterns {
		if !p.anchored {
			return true
		}
		for i, name := range parts {
			if i >= len(p.segs) {
				continue patterns
			}
			if p.segs[i] == "**" {
				return true
			}
			if !pathguard.FnmatchSegment(p.segs[i], name, m.fold, false) {
				continue patterns
			}
		}
		// A Unix filename made entirely of backslashes adds no segments
		// after Match normalizes it. A fully matched directory can still
		// contain a matching file on those platforms.
		if len(parts) < len(p.segs) || !os.IsPathSeparator('\\') {
			return true
		}
	}
	return false
}

// grepPage holds pagination and output budgets for one search, across files.
type grepPage struct {
	grepMode                         string
	offset, maxMatches, contextLines int
	matcher                          func([]byte) bool
	secrets                          *secrets.SecretScrubber
	liveSecrets                      *liveSecretScrubber

	matches                                      []any
	seenItems, emittedContextLines, emittedBytes int
	truncated                                    bool
	truncatedReason                              string
	ioError, oversized, textClipped              bool
}

func (p *grepPage) currentSecrets() *secrets.SecretScrubber {
	if p.liveSecrets != nil {
		return p.liveSecrets.current()
	}
	return p.secrets
}

var errGrepLimitReached = errors.New("grep match limit reached")

// emitItem applies deterministic offset/maxMatches pagination with lookahead-by-1
// so truncated is true if and only if at least one more result exists past the page.
func (p *grepPage) emitItem(item any, byteCost int) error {
	p.seenItems++
	if p.seenItems <= p.offset {
		return nil
	}
	if len(p.matches) >= p.maxMatches {
		p.truncated = true
		p.truncatedReason = "maxMatches"
		return errGrepLimitReached
	}
	if len(p.matches) > 0 && p.emittedBytes+byteCost > grepMaxOutputBytes {
		p.truncated = true
		p.truncatedReason = "maxOutput"
		return errGrepLimitReached
	}
	p.emittedBytes += byteCost
	p.matches = append(p.matches, item)
	return nil
}

func (p *grepPage) formatLine(line []byte) (string, bool) {
	scrubber := p.currentSecrets()
	if len(line) > maxGrepLineChars && scrubber.MaxSecretLen() == 0 {
		return string(secrets.TruncateUTF8Bytes(line, maxGrepLineChars)) + "...", true
	}
	text := scrubber.Redact(string(line))
	if len(text) > maxGrepLineChars {
		return secrets.TruncateUTF8Bytes(text, maxGrepLineChars) + "...", true
	}
	return text, false
}

// A page can contain clipped lines and also omit matches. Keep these
// signals separate, and never infer more matches from a scan limit alone.
func (p *grepPage) buildResult() any {
	reason := p.truncatedReason
	if reason == "" {
		switch {
		case p.ioError:
			reason = "ioError"
		case p.oversized:
			reason = "maxFileBytes"
		}
	}
	res := map[string]any{
		"mode": p.grepMode, "matches": p.matches, "offset": int64(p.offset),
		"truncated": p.truncated || p.ioError || p.oversized,
	}
	if reason != "" {
		res["truncatedReason"] = reason
	}
	if p.ioError {
		res["ioError"] = true
	}
	if p.textClipped {
		res["textTruncated"] = true
		if reason == "" {
			reason = "maxLineBytes"
		}
	}
	if reason == "" {
		return res
	}

	warning := &mode.SourceWarning{Source: "fs.grep", Reason: reason}
	switch reason {
	case "maxMatches", "maxOutput":
		warning.Truncated = true
		if p.ioError {
			// Restoring access can insert earlier hits and invalidate every offset.
			break
		}
		if reason == "maxOutput" && p.contextLines > 0 && p.grepMode == "content" {
			// A partial hunk counts as an item. Changing context can also
			// merge or split earlier hunks, invalidating every offset.
			warning.Hint = fmt.Sprintf("Discard this page. Retry the same offset (%d) with smaller maxMatches and unchanged context. If changing context, restart at offset 0 and replace earlier pages.", p.offset)
		} else {
			warning.NextOffset = p.offset + len(p.matches)
			warning.Hint = fmt.Sprintf("Repeat the search with offset: %d to continue.", warning.NextOffset)
		}
	case "maxFiles":
		warning.Hint = "Narrow path or glob and search the remaining files separately."
	case "maxLineBytes":
		warning.Truncated = true
	}
	if p.textClipped {
		warning.Truncated = true
		warning.Hint += " Match text was clipped. Use fs.read with startLine/endLine for complete lines."
	}
	if p.oversized {
		warning.Hint += " Large files exceeded the per-file scan limit. Inspect them separately with fs.read."
	}
	if p.ioError {
		warning.Hint += " Some files could not be read. Check access, restart at offset 0 and replace earlier pages."
	}
	warning.Hint = strings.TrimSpace(warning.Hint)
	return mode.HostResult{Value: res, SourceWarning: warning}
}

// Reuse buffers within one traversal. Probe only the first 8 KiB for binary
// data before scanning, then consume lines lazily. ScanLines agrees with
// the fs.grep convention of stripping LF and one trailing CR.
type grepBuffers struct {
	header    *bufio.Reader
	line      []byte
	multiline *multilineReader
}

// Both Peek and Scanner.Scan can issue multiple reads for a single probe
// or long line. Check cancellation between those reads as well as lines.
type grepInput struct {
	ctx context.Context
	io.LimitedReader
}

func (r *grepInput) Read(dst []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.LimitedReader.Read(dst)
	if err == nil && r.N == 0 {
		// Report the cap with the last bytes. An exactly full Scanner
		// buffer then needs no extra allocation just to detect EOF.
		err = io.EOF
	}
	return n, err
}

func (p *grepPage) scanReader(ctx context.Context, buffers *grepBuffers, r io.Reader, sizeHint int64, displayPath string) error {
	const probeSize = 8 * 1024
	limited := &grepInput{ctx: ctx, LimitedReader: io.LimitedReader{R: r, N: maxGrepFileBytes}}
	if buffers.header == nil {
		buffers.header = bufio.NewReaderSize(limited, probeSize)
	} else {
		buffers.header.Reset(limited)
	}
	header, err := buffers.header.Peek(probeSize)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err != nil && !errors.Is(err, io.EOF) {
		p.ioError = true
		return nil
	}
	if bytes.IndexByte(header, 0) >= 0 {
		return nil
	}
	var source io.Reader = buffers.header
	if p.secrets != nil || (p.liveSecrets != nil && p.liveSecrets.current() != nil) {
		// Start masking before matching as soon as a multiline value is
		// registered, even when the registration occurs after the probe.
		if buffers.multiline == nil {
			buffers.multiline = new(multilineReader)
		}
		buffers.multiline.resetForGrep(ctx, source, p.secrets, p.liveSecrets)
		source = buffers.multiline
	}
	// A small file doesn't need a full scan buffer. Grow once on the
	// first larger file and reuse that allocation for the rest of the walk.
	const maxInitial = 64 * 1024
	if buffers.line == nil && sizeHint < probeSize {
		buffers.line = make([]byte, probeSize)
	} else if len(buffers.line) < maxInitial && sizeHint >= int64(len(buffers.line)) {
		buffers.line = make([]byte, maxInitial)
	}
	lines := bufio.NewScanner(source)
	// Leave one byte for detecting EOF on a single line at the file cap.
	lines.Buffer(buffers.line, maxGrepFileBytes+1)
	before := *p
	if p.grepMode == "content" && p.contextLines > 0 {
		err = p.scanHunks(ctx, lines, displayPath)
	} else {
		err = p.scanMatches(ctx, lines, displayPath)
	}
	readErr := lines.Err()
	if readErr == nil && p.grepMode == "content" && errors.Is(err, errGrepLimitReached) {
		// A later offset can scan farther into the same file. Confirm the
		// remainder is readable before counting any partial page, without
		// allocating or matching its remaining lines.
		_, readErr = io.Copy(io.Discard, buffers.header)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// Stat is a hint. The file may have grown since it was opened. The
	// limited reader synthesizes EOF at the cap, so probe the original
	// source before committing this file's matches and page counters.
	oversized := false
	if readErr == nil && limited.N == 0 {
		var extra [1]byte
		n, probeErr := io.ReadFull(r, extra[:])
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		oversized = n != 0
		if probeErr != nil && !errors.Is(probeErr, io.EOF) {
			readErr = probeErr
		}
	}
	// A file-name search stops at its first match. Check the open
	// file itself without draining the rest into the matcher.
	if p.grepMode == "files" && p.seenItems != before.seenItems && readErr == nil && !oversized {
		if f, ok := r.(interface{ Stat() (fs.FileInfo, error) }); ok {
			fi, statErr := f.Stat()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if statErr != nil {
				readErr = statErr
			} else {
				oversized = fi.Size() > maxGrepFileBytes
			}
		}
	}
	if readErr != nil || oversized {
		// As with a failed whole-file read, discard this file's partial
		// results, including consumed offsets and output budgets.
		clear(p.matches[len(before.matches):])
		*p = before
		p.ioError = p.ioError || readErr != nil
		p.oversized = p.oversized || oversized
		return nil
	}
	return err
}

func (p *grepPage) scanMatches(ctx context.Context, lines *bufio.Scanner, displayPath string) error {
	var count int64
	for lineNo := 1; lines.Scan(); lineNo++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := lines.Bytes()
		if !p.matcher(line) {
			continue
		}
		switch p.grepMode {
		case "files":
			return p.emitItem(displayPath, len(displayPath)+16)
		case "count":
			count++
		default:
			// Avoid redacting, allocating a string and building a result
			// map for every match preceding a deep page.
			if p.seenItems < p.offset {
				p.seenItems++
				continue
			}
			text, clipped := p.formatLine(line)
			if err := p.emitItem(map[string]any{
				"path": displayPath, "line": int64(lineNo), "text": text,
			}, len(displayPath)+len(text)+48); err != nil {
				return err
			}
			// Ignore clipped lookahead lines that did not enter this page.
			p.textClipped = p.textClipped || clipped
		}
	}
	if count > 0 {
		return p.emitItem(map[string]any{"path": displayPath, "count": count}, len(displayPath)+32)
	}
	return nil
}

func (p *grepPage) scanHunks(ctx context.Context, lines *bufio.Scanner, displayPath string) error {
	// context > 0: stream lines in a single pass with O(contextLines) buffers,
	// merging overlapping/adjacent context ranges on the fly while bounding total
	// context lines and output bytes so large matching files never OOM or exceed
	// mode's cross-boundary InputLimits.
	type numberedRawLine struct {
		lineNo  int
		raw     []byte
		clipped bool
	}
	formatContext := func(line numberedRawLine) (string, bool) {
		if !line.clipped {
			return p.formatLine(line.raw)
		}
		// A value registered since caching may shorten the prefix or
		// straddle its cut. Mask that boundary and retain the ellipsis.
		var stream secrets.Stream
		text := stream.Finish(string(line.raw), p.currentSecrets(), false, true)
		return secrets.TruncateUTF8Bytes(text, maxGrepLineChars) + "...", true
	}
	prevBuf := make([]numberedRawLine, 0, p.contextLines)
	gapBuf := make([]numberedRawLine, 0, p.contextLines)

	inHunk := false
	hunkEmitting := false
	hunkLineCount := 0
	trailingRemaining := 0
	hunkStartLine := 0
	hunkEndLine := 0
	var hunkClipped bool
	var hunkMatchLines []any
	var hunkLines []any

	appendHunkLine := func(line numberedRawLine, isMatch bool) bool {
		ln := line.lineNo
		ft, clipped := formatContext(line)
		cost := len(ft) + 48
		if p.emittedContextLines >= grepMaxContextLines || p.emittedBytes+cost > grepMaxOutputBytes {
			return false
		}
		p.emittedContextLines++
		hunkClipped = hunkClipped || clipped
		p.emittedBytes += cost
		if hunkStartLine == 0 {
			hunkStartLine = ln
		}
		hunkEndLine = ln
		if isMatch {
			hunkMatchLines = append(hunkMatchLines, int64(ln))
		}
		hunkLines = append(hunkLines, map[string]any{
			"line":  int64(ln),
			"text":  ft,
			"match": isMatch,
		})
		return true
	}

	flushHunk := func() {
		if !inHunk {
			return
		}
		p.seenItems++
		if hunkEmitting && len(hunkMatchLines) > 0 {
			p.textClipped = p.textClipped || hunkClipped
			p.matches = append(p.matches, map[string]any{
				"path":       displayPath,
				"startLine":  int64(hunkStartLine),
				"endLine":    int64(hunkEndLine),
				"matchLines": hunkMatchLines,
				"lines":      hunkLines,
			})
		}
		inHunk = false
		hunkEmitting = false
		hunkLineCount = 0
		trailingRemaining = 0
		hunkStartLine = 0
		hunkEndLine = 0
		hunkClipped = false
		hunkMatchLines = nil
		hunkLines = nil
		gapBuf = gapBuf[:0]
	}

	hitOutputCap := func() error {
		if hunkEmitting && len(hunkMatchLines) > 0 {
			flushHunk()
		}
		p.truncated = true
		p.truncatedReason = "maxOutput"
		return errGrepLimitReached
	}

	openNewHunk := func(matchLineNo int, rawLine []byte, before []numberedRawLine) error {
		if p.seenItems >= p.offset && len(p.matches) >= p.maxMatches {
			p.truncated = true
			p.truncatedReason = "maxMatches"
			return errGrepLimitReached
		}
		inHunk = true
		hunkEmitting = p.seenItems >= p.offset
		hunkLineCount = len(before) + 1
		if hunkEmitting {
			p.emittedBytes += len(displayPath) + 64
			for _, pl := range before {
				if !appendHunkLine(pl, false) {
					return hitOutputCap()
				}
			}
			if !appendHunkLine(numberedRawLine{lineNo: matchLineNo, raw: rawLine}, true) {
				return hitOutputCap()
			}
		}
		trailingRemaining = p.contextLines
		return nil
	}

	lineNo := 0
	var retained [maxGrepContext + 1][]byte
	for lines.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		rawLine := lines.Bytes()
		lineNo++

		if p.matcher(rawLine) {
			if !inHunk {
				if err := openNewHunk(lineNo, rawLine, prevBuf); err != nil {
					return err
				}
				prevBuf = prevBuf[:0]
			} else if hunkLineCount+len(gapBuf)+1 > grepMaxHunkLines {
				// Deterministically split oversized merged hunks into consecutive
				// paginated hunks (applied identically while skipping offset and
				// while emitting) so callers can page through every match cleanly.
				savedGap := slices.Clone(gapBuf)
				flushHunk()
				if err := openNewHunk(lineNo, rawLine, savedGap); err != nil {
					return err
				}
			} else {
				// Merging into an already-open hunk (overlapping or directly adjacent).
				hunkLineCount += len(gapBuf) + 1
				if hunkEmitting {
					// Verify the bridged gap lines plus this match line fit within both
					// line and byte budgets so we never append orphan trailing gap lines.
					if p.emittedContextLines+len(gapBuf)+1 > grepMaxContextLines {
						return hitOutputCap()
					}
					formattedGap := make([]string, len(gapBuf))
					neededBytes := 0
					gapClipped := false
					for i, gl := range gapBuf {
						ft, clipped := formatContext(gl)
						gapClipped = gapClipped || clipped
						formattedGap[i] = ft
						neededBytes += len(ft) + 48
					}
					formattedMatch, matchClipped := p.formatLine(rawLine)
					neededBytes += len(formattedMatch) + 48
					if p.emittedBytes+neededBytes > grepMaxOutputBytes {
						return hitOutputCap()
					}
					hunkClipped = hunkClipped || gapClipped || matchClipped
					for i, gl := range gapBuf {
						p.emittedContextLines++
						p.emittedBytes += len(formattedGap[i]) + 48
						hunkEndLine = gl.lineNo
						hunkLines = append(hunkLines, map[string]any{
							"line":  int64(gl.lineNo),
							"text":  formattedGap[i],
							"match": false,
						})
					}
					p.emittedContextLines++
					p.emittedBytes += len(formattedMatch) + 48
					hunkEndLine = lineNo
					hunkMatchLines = append(hunkMatchLines, int64(lineNo))
					hunkLines = append(hunkLines, map[string]any{
						"line":  int64(lineNo),
						"text":  formattedMatch,
						"match": true,
					})
				}
				gapBuf = gapBuf[:0]
				trailingRemaining = p.contextLines
			}
			continue
		}

		// Scanner reuses its byte slice. Only an unmatched line can be
		// referenced on a later iteration by prevBuf or gapBuf. Keep the
		// preceding context plus the current line in reusable slots.
		slot := lineNo % (p.contextLines + 1)
		clipped := len(rawLine) > maxGrepLineChars+1 && p.currentSecrets().MaxSecretLen() == 0
		if clipped {
			rawLine = rawLine[:maxGrepLineChars+1]
		}
		retained[slot] = append(retained[slot][:0], rawLine...)
		cached := numberedRawLine{lineNo: lineNo, raw: retained[slot], clipped: clipped}
		if inHunk {
			if trailingRemaining > 0 && hunkLineCount < grepMaxHunkLines {
				hunkLineCount++
				if hunkEmitting {
					if !appendHunkLine(cached, false) {
						return hitOutputCap()
					}
				}
				trailingRemaining--
			} else if trailingRemaining > 0 {
				// Current hunk reached grepMaxHunkLines during trailing context:
				// close it cleanly and begin tracking prevBuf for any later match.
				flushHunk()
				prevBuf = append(prevBuf[:0], cached)
			} else if len(gapBuf) < p.contextLines {
				gapBuf = append(gapBuf, cached)
			} else {
				// More than contextLines non-matching lines after the open hunk's end:
				// any future match is guaranteed not to overlap or be adjacent.
				// Shift last contextLines of (gapBuf + current) into prevBuf before flushing.
				prevBuf = prevBuf[:0]
				if p.contextLines > 1 {
					prevBuf = append(prevBuf, gapBuf[1:]...)
				}
				prevBuf = append(prevBuf, cached)
				flushHunk()
			}
		} else {
			if len(prevBuf) == p.contextLines {
				copy(prevBuf, prevBuf[1:])
				prevBuf[p.contextLines-1] = cached
			} else {
				prevBuf = append(prevBuf, cached)
			}
		}
	}

	if inHunk {
		flushHunk()
	}
	return nil
}
