package engine

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moejs/syntax"
)

type extractedImport struct {
	start        int
	end          int
	blankedStart int
	blankedEnd   int
	decl         *syntax.ImportDecl
}

type importSpan struct {
	start int
	end   int
}

// extractTopLevelImports scans userCode for top-level static `import`
// declarations, validates each declaration with MoeJS's own module parser
// (syntax.ParseModule), and replaces each span with a line/column-preserving
// empty statement placeholder (";" + spaces/newlines) so the rest of the turn
// can be parsed as a normal async interactive turn (preserving top-level
// `return`, `await`, trailing expressions, and sloppy-mode body semantics).
func extractTopLevelImports(filename, userCode string) (string, []extractedImport, *EvalError) {
	spans := scanTopLevelImportSpans(userCode)
	if len(spans) == 0 {
		return userCode, nil, nil
	}

	imports := make([]extractedImport, 0, len(spans))
	var edits []textEdit
	offsetDelta := 0
	for i, sp := range spans {
		slice := userCode[sp.start:sp.end]
		mod, err := syntax.ParseModule(filename, slice, syntax.Options{})
		if err != nil {
			return "", nil, mapImportSliceSyntaxError(filename, userCode, sp.start, err)
		}
		var decl *syntax.ImportDecl
		for _, stmt := range mod.Body {
			if _, isEmpty := stmt.(*syntax.EmptyStmt); isEmpty {
				continue
			}
			imp, ok := stmt.(*syntax.ImportDecl)
			if !ok || decl != nil {
				line, col := byteOffsetLineCol(userCode, sp.start)
				return "", nil, &EvalError{
					Kind:     ErrKindSyntax,
					Message:  "invalid import declaration",
					Filename: filename,
					Line:     line,
					Column:   col,
				}
			}
			decl = imp
		}
		if decl == nil || decl.Source == nil {
			line, col := byteOffsetLineCol(userCode, sp.start)
			return "", nil, &EvalError{
				Kind:     ErrKindSyntax,
				Message:  "invalid import declaration",
				Filename: filename,
				Line:     line,
				Column:   col,
			}
		}

		// Replace the declaration with "{}" followed by spaces/newlines so:
		// 1. Original line & column numbers of all following statements are preserved.
		// 2. Any ASI-preceded statement (`const a = 1\nimport ...`) terminates cleanly
		//    before `{}` instead of consuming a leading semicolon.
		// 3. Post-parse validation can verify this BlockStmt sits directly inside
		//    the top-level turn body (rejecting `if (cond) import ...`, labels, etc.).
		placeholder := "{}" + blankNonNewlines(userCode[sp.start+2:sp.end])
		blankedStart := sp.start + offsetDelta
		blankedEnd := blankedStart + len(placeholder)
		offsetDelta += len(placeholder) - (sp.end - sp.start)

		imports = append(imports, extractedImport{
			start:        sp.start,
			end:          sp.end,
			blankedStart: blankedStart,
			blankedEnd:   blankedEnd,
			decl:         decl,
		})
		edits = append(edits, textEdit{
			pos:  sp.start,
			end:  sp.end,
			text: placeholder,
			seq:  i + 1,
		})
	}

	blanked := applyEdits(userCode, 0, len(userCode), edits)
	return blanked, imports, nil
}

func mapImportSliceSyntaxError(filename, userCode string, spanStart int, err error) *EvalError {
	ev := mapSyntaxErrorWithPrefix(filename, countUserLines(userCode), 0, err)
	// mapSyntaxErrorWithPrefix subtracts 1 line assuming wrapperHeader; recompute
	// directly from raw syntax error coordinates against spanStart in userCode.
	rawLine, rawCol := 1, 1
	if sse, ok := err.(*syntax.Error); ok {
		rawLine, rawCol = sse.Line, sse.Col
	} else if ev.Line > 0 {
		rawLine, rawCol = ev.Line, ev.Column
	}
	baseLine, baseCol := byteOffsetLineCol(userCode, spanStart)
	ev.Line = baseLine + max(0, rawLine-1)
	if rawLine <= 1 {
		ev.Column = baseCol + max(0, rawCol-1)
	} else {
		ev.Column = max(1, rawCol)
	}
	return ev
}

func isReservedInteractiveImportName(name string) bool {
	if name == "__proto__" || isReservedHistoryVarName(name) {
		return true
	}
	switch name {
	case "inputs", "arguments", "__doro_def", "__doro_var", "__doro_no_result", "__doro_await":
		return true
	}
	return false
}

func blankedOffsetToUserOffset(blankedPos int, imports []extractedImport) int {
	if blankedPos < 0 {
		return 0
	}
	delta := 0
	for _, imp := range imports {
		if blankedPos < imp.blankedStart {
			break
		}
		if blankedPos < imp.blankedEnd {
			return imp.start + (blankedPos - imp.blankedStart)
		}
		delta += (imp.end - imp.start) - (imp.blankedEnd - imp.blankedStart)
	}
	return blankedPos + delta
}

// validateTopLevelImports verifies that:
//  1. Every extracted import placeholder sits directly inside the top-level turn
//     body (rejecting `if (cond) import ...`, `lbl: import ...`, etc.).
//  2. No local identifier is imported more than once in the same turn, and no
//     imported local name collides with interactive wrapper parameters / history names.
//  3. No imported local identifier collides with any top-level declaration
//     (`const`, `let`, `var`, `function`, `class`, or hoisted `var`) in the same turn.
func validateTopLevelImports(filename, userCode string, body []syntax.Stmt, imports []extractedImport) *EvalError {
	topBlockPos := make(map[int]struct{}, len(body))
	for _, stmt := range body {
		if bs, ok := stmt.(*syntax.BlockStmt); ok && len(bs.Body) == 0 {
			topBlockPos[bs.Pos] = struct{}{}
		}
	}

	headerOffset := len(wrapperHeader)
	seenImports := make(map[string]int, len(imports)*2)

	recordImportBinding := func(name string, pos int) *EvalError {
		if isReservedInteractiveImportName(name) {
			line, col := byteOffsetLineCol(userCode, pos)
			return &EvalError{
				Kind:     ErrKindSyntax,
				Message:  fmt.Sprintf("Identifier '%s' is reserved in interactive turns and cannot be used as an import binding", name),
				Filename: filename,
				Line:     line,
				Column:   col,
			}
		}
		if _, dup := seenImports[name]; dup {
			line, col := byteOffsetLineCol(userCode, pos)
			return &EvalError{
				Kind:     ErrKindSyntax,
				Message:  fmt.Sprintf("Identifier '%s' has already been declared", name),
				Filename: filename,
				Line:     line,
				Column:   col,
			}
		}
		seenImports[name] = pos
		return nil
	}

	for _, imp := range imports {
		if _, isTop := topBlockPos[headerOffset+imp.blankedStart]; !isTop {
			line, col := byteOffsetLineCol(userCode, imp.start)
			return &EvalError{
				Kind:     ErrKindSyntax,
				Message:  "import declarations may only appear at top level of a turn",
				Filename: filename,
				Line:     line,
				Column:   col,
			}
		}
		d := imp.decl
		if d.Default != nil {
			if ev := recordImportBinding(d.Default.Name, imp.start+d.Default.Pos); ev != nil {
				return ev
			}
		}
		if d.Namespace != nil {
			if ev := recordImportBinding(d.Namespace.Name, imp.start+d.Namespace.Pos); ev != nil {
				return ev
			}
		}
		for _, sp := range d.Specs {
			if sp != nil && sp.Local != nil {
				if ev := recordImportBinding(sp.Local.Name, imp.start+sp.Local.Pos); ev != nil {
					return ev
				}
			}
		}
	}

	checkConflict := func(name string, wrappedPos int) *EvalError {
		if _, exists := seenImports[name]; !exists {
			return nil
		}
		userOffset := blankedOffsetToUserOffset(wrappedPos-headerOffset, imports)
		line, col := byteOffsetLineCol(userCode, userOffset)
		return &EvalError{
			Kind:     ErrKindSyntax,
			Message:  fmt.Sprintf("Identifier '%s' has already been declared", name),
			Filename: filename,
			Line:     line,
			Column:   col,
		}
	}

	for _, stmt := range body {
		switch s := stmt.(type) {
		case *syntax.VarDecl:
			for _, d := range s.Decls {
				for _, id := range syntax.BoundNames(d.Target) {
					if ev := checkConflict(id.Name, id.Pos); ev != nil {
						return ev
					}
				}
			}
		case *syntax.FuncDecl:
			if s.Func != nil && s.Func.Name != nil {
				if ev := checkConflict(s.Func.Name.Name, s.Func.Name.Pos); ev != nil {
					return ev
				}
			}
		case *syntax.ClassDecl:
			if s.Class != nil && s.Class.Name != nil {
				if ev := checkConflict(s.Class.Name.Name, s.Class.Name.Pos); ev != nil {
					return ev
				}
			}
		default:
			if ev := checkNestedVarConflicts(stmt, checkConflict); ev != nil {
				return ev
			}
		}
	}
	return nil
}

func checkNestedVarConflicts(stmt syntax.Stmt, check func(name string, pos int) *EvalError) *EvalError {
	if stmt == nil {
		return nil
	}
	var found *EvalError
	syntax.Inspect(stmt, func(n syntax.Node) bool {
		if found != nil || n == nil {
			return false
		}
		switch node := n.(type) {
		case *syntax.Function, *syntax.Class:
			return false
		case *syntax.VarDecl:
			if node.Kind == syntax.DeclVar {
				for _, d := range node.Decls {
					for _, id := range syntax.BoundNames(d.Target) {
						if ev := check(id.Name, id.Pos); ev != nil {
							found = ev
							return false
						}
					}
				}
			}
		}
		return true
	})
	return found
}

// appendHoistedImports emits the hoisted interactive import prologue:
//  1. All static `await <guard>.impStatic(spec, s => import(s))` calls run
//     before any bindings are committed (passing Dynamic: false strictly as a
//     private parameter to that generated call, with no shared mutable flag).
//  2. All namespaces, requested exports, and globalThis target configurability /
//     extensibility are verified and committed atomically in a single private
//     `<guard>.commitLiveImports(...)` call (unreachable from user JS / arguments).
func appendHoistedImports(b *strings.Builder, rw *turnRewriter, imports []extractedImport) {
	if len(imports) == 0 {
		return
	}

	// 1. Evaluate all imports into lexical temporaries via the private static helper.
	// When multiple imports appear in one turn, start all independent static
	// imports before awaiting so a later module can unblock an earlier module's
	// top-level await (matching native ESM static graph evaluation), while
	// short-circuiting immediately if an earlier import rejected synchronously
	// and suppressing premature unhandled-rejection reports while awaiting.
	if len(imports) == 1 {
		fmt.Fprintf(b, "const %s_0=await %s.impStatic(%s,%s=>import(%s));",
			rw.impPrefix, rw.impGuardIdent, strconv.Quote(imports[0].decl.Source.Value), rw.impArgIdent, rw.impArgIdent)
	} else {
		b.WriteString("const ")
		for i, imp := range imports {
			if i > 0 {
				b.WriteByte(',')
			}
			if i == 0 {
				fmt.Fprintf(b, "%s_p_%d=%s.impStatic(%s,%s=>import(%s))",
					rw.impPrefix, i, rw.impGuardIdent, strconv.Quote(imp.decl.Source.Value), rw.impArgIdent, rw.impArgIdent)
			} else {
				fmt.Fprintf(b, "%s_p_%d=%s.isRejected(%s_p_%d)?%s_p_%d:%s.impStatic(%s,%s=>import(%s))",
					rw.impPrefix, i, rw.impGuardIdent, rw.impPrefix, i-1, rw.impPrefix, i-1, rw.impGuardIdent, strconv.Quote(imp.decl.Source.Value), rw.impArgIdent, rw.impArgIdent)
			}
		}
		b.WriteByte(';')
		fmt.Fprintf(b, "%s.silence(", rw.impGuardIdent)
		for i := range imports {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(b, "%s_p_%d", rw.impPrefix, i)
		}
		b.WriteString(");")
		for i := range imports {
			fmt.Fprintf(b, "const %s_%d=await %s_p_%d;", rw.impPrefix, i, rw.impPrefix, i)
		}
	}

	// 2. Verify namespaces/exports and commit all live read-only bindings atomically.
	// Exclude side-effect-only declarations (no bindings) from namespace validation
	// so modules exporting a callable `then` do not fail unrelated bindings.
	hasAnyBinding := false
	for _, imp := range imports {
		d := imp.decl
		if d.Default != nil || d.Namespace != nil || len(d.Specs) > 0 {
			hasAnyBinding = true
			break
		}
	}
	if !hasAnyBinding {
		return
	}
	fmt.Fprintf(b, "%s.commitLiveImports([", rw.impGuardIdent)
	batchItem := 0
	for i, imp := range imports {
		d := imp.decl
		if d.Default == nil && d.Namespace == nil && len(d.Specs) == 0 {
			continue
		}
		if batchItem > 0 {
			b.WriteByte(',')
		}
		batchItem++
		fmt.Fprintf(b, "[%s,%s_%d,[", strconv.Quote(d.Source.Value), rw.impPrefix, i)
		first := true
		writeBinding := func(localName, exportName string, isNS bool) {
			if !first {
				b.WriteByte(',')
			}
			first = false
			fmt.Fprintf(b, "[%s,%s,%t]", strconv.Quote(localName), strconv.Quote(exportName), isNS)
		}
		if d.Default != nil {
			writeBinding(d.Default.Name, "default", false)
		}
		if d.Namespace != nil {
			writeBinding(d.Namespace.Name, "", true)
		}
		for _, sp := range d.Specs {
			if sp != nil && sp.Imported != nil && sp.Local != nil {
				writeBinding(sp.Local.Name, sp.Imported.Name, false)
			}
		}
		b.WriteString("]]")
	}
	b.WriteString("]);")
}

// --- Lexical scanner for locating top-level static `import` declaration spans ---

func scanTopLevelImportSpans(src string) []importSpan {
	n := len(src)
	i := 0
	var spans []importSpan

	braceDepth := 0
	parenDepth := 0
	bracketDepth := 0
	var templateBraceDepths []int
	var parenControlStack []bool

	atStmtStart := true
	prevWasDot := false
	regexAllowed := true
	lastIdentWord := ""

	scanTemplateChunk := func(pos int) (next int, enteredExpr bool) {
		for pos < n {
			if src[pos] == '\\' {
				pos += 2
				continue
			}
			if src[pos] == '`' {
				return pos + 1, false
			}
			if src[pos] == '$' && pos+1 < n && src[pos+1] == '{' {
				return pos + 2, true
			}
			pos++
		}
		return n, false
	}

	for i < n {
		c := src[i]
		if step, ok := lineTerminatorAt(src, i); ok {
			if parenDepth == 0 && bracketDepth == 0 {
				atStmtStart = true
			}
			i += step
			continue
		}
		if step, ok := isJSInlineWS(src, i); ok {
			i += step
			continue
		}
		if c == '/' {
			if i+1 < n && src[i+1] == '/' {
				i = skipLineComment(src, i)
				continue
			}
			if i+1 < n && src[i+1] == '*' {
				nextPos, sawNL := skipBlockComment(src, i)
				if sawNL && parenDepth == 0 && bracketDepth == 0 {
					atStmtStart = true
				}
				i = nextPos
				continue
			}
			if regexAllowed {
				i = skipRegexLiteral(src, i)
				atStmtStart = false
				prevWasDot = false
				regexAllowed = false
				lastIdentWord = ""
				continue
			}
			atStmtStart = false
			prevWasDot = false
			regexAllowed = true
			lastIdentWord = ""
			i++
			continue
		}
		if c == '\'' || c == '"' {
			i = skipStringLiteral(src, i)
			atStmtStart = false
			prevWasDot = false
			regexAllowed = false
			lastIdentWord = ""
			continue
		}
		if c == '`' {
			nextPos, enteredExpr := scanTemplateChunk(i + 1)
			i = nextPos
			if enteredExpr {
				templateBraceDepths = append(templateBraceDepths, braceDepth)
				braceDepth++
				atStmtStart = false
				prevWasDot = false
				regexAllowed = true
			} else {
				atStmtStart = false
				prevWasDot = false
				regexAllowed = false
			}
			lastIdentWord = ""
			continue
		}
		if c == ';' {
			atStmtStart = true
			prevWasDot = false
			regexAllowed = true
			lastIdentWord = ""
			i++
			continue
		}
		if c == '{' {
			braceDepth++
			atStmtStart = true
			prevWasDot = false
			regexAllowed = true
			lastIdentWord = ""
			i++
			continue
		}
		if c == '}' {
			if braceDepth > 0 {
				braceDepth--
			}
			if len(templateBraceDepths) > 0 && braceDepth == templateBraceDepths[len(templateBraceDepths)-1] {
				templateBraceDepths = templateBraceDepths[:len(templateBraceDepths)-1]
				nextPos, enteredExpr := scanTemplateChunk(i + 1)
				i = nextPos
				if enteredExpr {
					templateBraceDepths = append(templateBraceDepths, braceDepth)
					braceDepth++
					atStmtStart = false
					prevWasDot = false
					regexAllowed = true
				} else {
					atStmtStart = false
					prevWasDot = false
					regexAllowed = false
				}
				lastIdentWord = ""
				continue
			}
			atStmtStart = true
			prevWasDot = false
			regexAllowed = true
			lastIdentWord = ""
			i++
			continue
		}
		if c == '(' {
			parenDepth++
			isControl := lastIdentWord == "if" || lastIdentWord == "while" || lastIdentWord == "for" || lastIdentWord == "with"
			parenControlStack = append(parenControlStack, isControl)
			atStmtStart = false
			prevWasDot = false
			regexAllowed = true
			lastIdentWord = ""
			i++
			continue
		}
		if c == ')' {
			if parenDepth > 0 {
				parenDepth--
			}
			wasControl := false
			if len(parenControlStack) > 0 {
				wasControl = parenControlStack[len(parenControlStack)-1]
				parenControlStack = parenControlStack[:len(parenControlStack)-1]
			}
			atStmtStart = false
			prevWasDot = false
			regexAllowed = wasControl
			lastIdentWord = ""
			i++
			continue
		}
		if c == '[' {
			bracketDepth++
			atStmtStart = false
			prevWasDot = false
			regexAllowed = true
			lastIdentWord = ""
			i++
			continue
		}
		if c == ']' {
			if bracketDepth > 0 {
				bracketDepth--
			}
			atStmtStart = false
			prevWasDot = false
			regexAllowed = false
			lastIdentWord = ""
			i++
			continue
		}
		if c == '.' {
			if i+2 < n && src[i+1] == '.' && src[i+2] == '.' {
				atStmtStart = false
				prevWasDot = false
				regexAllowed = true
				lastIdentWord = ""
				i += 3
				continue
			}
			atStmtStart = false
			prevWasDot = true
			regexAllowed = false
			lastIdentWord = ""
			i++
			continue
		}
		if isJSIdentStart(src, i) {
			start := i
			i = scanJSIdentEnd(src, i)
			word := src[start:i]
			if word == "import" && braceDepth == 0 && parenDepth == 0 && bracketDepth == 0 && atStmtStart && !prevWasDot {
				next := skipWSAndCommentsAll(src, i)
				if next < n {
					nc := src[next]
					// Static import declaration: NOT import(...) and NOT import.meta.
					if nc != '(' && nc != '.' && (nc == '"' || nc == '\'' || nc == '{' || nc == '*' || isJSIdentStart(src, next)) {
						end := scanStaticImportEnd(src, start, next)
						spans = append(spans, importSpan{start: start, end: end})
						i = end
						atStmtStart = true
						prevWasDot = false
						regexAllowed = true
						lastIdentWord = ""
						continue
					}
				}
			}
			if !prevWasDot {
				lastIdentWord = word
			} else {
				lastIdentWord = ""
			}
			atStmtStart = false
			prevWasDot = false
			switch word {
			case "return", "throw", "case", "in", "of", "typeof", "void", "delete", "new", "yield", "await", "else", "do":
				regexAllowed = true
			default:
				regexAllowed = false
			}
			continue
		}
		atStmtStart = false
		prevWasDot = false
		lastIdentWord = ""
		switch c {
		case '+', '-':
			regexAllowed = true
		case ',', ':', '=', '!', '?', '&', '|', '^', '~', '*', '%', '<', '>':
			regexAllowed = true
		default:
			regexAllowed = false
		}
		i++
	}
	return spans
}

// scanStaticImportEnd scans from a top-level `import` keyword (with first
// non-whitespace token at afterImport) to the end of the static import
// declaration (including optional import attributes and trailing `;`).
func scanStaticImportEnd(src string, start, afterImport int) int {
	n := len(src)
	pos := afterImport

	consumeTrailingAttrsAndSemi := func(p int) int {
		// Optional import attributes (`with { ... }` / `assert { ... }`) on same line.
		wsEnd := skipHorizontalWSAndComments(src, p)
		if wsEnd < n && isJSIdentStart(src, wsEnd) {
			wEnd := scanJSIdentEnd(src, wsEnd)
			w := src[wsEnd:wEnd]
			if w == "with" || w == "assert" {
				bracePos := skipWSAndCommentsAll(src, wEnd)
				if bracePos < n && src[bracePos] == '{' {
					p = skipBalancedBraces(src, bracePos)
				}
			}
		}
		semiPos := skipHorizontalWSAndComments(src, p)
		if semiPos < n && src[semiPos] == ';' {
			return semiPos + 1
		}
		// Only allow ASI termination at EOF, a line terminator, a line/multiline
		// comment boundary, or `}`. Otherwise another statement begins on the
		// same line without a separator: extend the span so ParseModule rejects
		// the invalid import statement before any code runs.
		if semiPos >= n || src[semiPos] == '}' {
			return p
		}
		if _, nl := lineTerminatorAt(src, semiPos); nl {
			return p
		}
		if semiPos+1 < n && src[semiPos] == '/' && (src[semiPos+1] == '/' || src[semiPos+1] == '*') {
			return p
		}
		scan := semiPos
		for scan < n {
			if _, nl := lineTerminatorAt(src, scan); nl {
				break
			}
			if src[scan] == ';' {
				scan++
				break
			}
			scan++
		}
		return scan
	}

	// Side-effect form: `import "mod";`
	if pos < n && (src[pos] == '"' || src[pos] == '\'') {
		pos = skipStringLiteral(src, pos)
		return consumeTrailingAttrsAndSemi(pos)
	}

	// Clause form: `import <clause> from "mod";`
	clauseBraces := 0
	for pos < n {
		c := src[pos]
		if step, ok := isJSInlineWS(src, pos); ok {
			pos += step
			continue
		}
		if step, ok := lineTerminatorAt(src, pos); ok {
			pos += step
			continue
		}
		if c == '/' && pos+1 < n {
			if src[pos+1] == '/' {
				pos = skipLineComment(src, pos)
				continue
			}
			if src[pos+1] == '*' {
				pos, _ = skipBlockComment(src, pos)
				continue
			}
		}
		if c == '\'' || c == '"' {
			pos = skipStringLiteral(src, pos)
			continue
		}
		if c == '{' {
			clauseBraces++
			pos++
			continue
		}
		if c == '}' {
			if clauseBraces > 0 {
				clauseBraces--
			}
			pos++
			continue
		}
		if c == ';' && clauseBraces == 0 {
			return pos + 1
		}
		if isJSIdentStart(src, pos) {
			wStart := pos
			pos = scanJSIdentEnd(src, pos)
			if clauseBraces == 0 && src[wStart:pos] == "from" {
				next := skipWSAndCommentsAll(src, pos)
				if next < n && (src[next] == '"' || src[next] == '\'') {
					endStr := skipStringLiteral(src, next)
					return consumeTrailingAttrsAndSemi(endStr)
				}
			}
			continue
		}
		pos++
	}
	return n
}

func skipBalancedBraces(src string, openPos int) int {
	n := len(src)
	depth := 0
	i := openPos
	for i < n {
		c := src[i]
		if c == '\'' || c == '"' {
			i = skipStringLiteral(src, i)
			continue
		}
		if c == '/' && i+1 < n {
			if src[i+1] == '/' {
				i = skipLineComment(src, i)
				continue
			}
			if src[i+1] == '*' {
				i, _ = skipBlockComment(src, i)
				continue
			}
		}
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
			if depth == 0 {
				return i + 1
			}
		}
		i++
	}
	return n
}

func isJSInlineWS(src string, pos int) (int, bool) {
	if pos >= len(src) {
		return 0, false
	}
	switch src[pos] {
	case ' ', '\t', '\v', '\f':
		return 1, true
	}
	if src[pos] < utf8.RuneSelf {
		return 0, false
	}
	r, sz := utf8.DecodeRuneInString(src[pos:])
	if r == '\u00A0' || r == '\uFEFF' || unicode.Is(unicode.Zs, r) {
		return sz, true
	}
	return 0, false
}

func isJSIdentStart(src string, pos int) bool {
	if pos >= len(src) {
		return false
	}
	b := src[pos]
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$' || b == '\\' {
		return true
	}
	if b >= utf8.RuneSelf {
		r, _ := utf8.DecodeRuneInString(src[pos:])
		return unicode.IsLetter(r)
	}
	return false
}

func isJSIdentPart(src string, pos int) (int, bool) {
	if pos >= len(src) {
		return 0, false
	}
	b := src[pos]
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$' || b == '\\' {
		return 1, true
	}
	if b >= utf8.RuneSelf {
		r, sz := utf8.DecodeRuneInString(src[pos:])
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '\u200C' || r == '\u200D' {
			return sz, true
		}
	}
	return 0, false
}

func scanJSIdentEnd(src string, pos int) int {
	n := len(src)
	for pos < n {
		if src[pos] == '\\' && pos+1 < n && src[pos+1] == 'u' {
			pos += 2
			if pos < n && src[pos] == '{' {
				for pos < n && src[pos] != '}' {
					pos++
				}
				if pos < n {
					pos++
				}
			} else {
				for k := 0; k < 4 && pos < n; k++ {
					pos++
				}
			}
			continue
		}
		step, ok := isJSIdentPart(src, pos)
		if !ok {
			break
		}
		pos += step
	}
	return pos
}

func skipLineComment(src string, pos int) int {
	n := len(src)
	pos += 2
	for pos < n {
		if _, nl := lineTerminatorAt(src, pos); nl {
			break
		}
		pos++
	}
	return pos
}

func skipBlockComment(src string, pos int) (int, bool) {
	n := len(src)
	sawNL := false
	pos += 2
	for pos+1 < n && !(src[pos] == '*' && src[pos+1] == '/') {
		if step, nl := lineTerminatorAt(src, pos); nl {
			sawNL = true
			pos += step
			continue
		}
		pos++
	}
	if pos+1 < n {
		pos += 2
	} else {
		pos = n
	}
	return pos, sawNL
}

func skipStringLiteral(src string, pos int) int {
	n := len(src)
	quote := src[pos]
	pos++
	for pos < n {
		if src[pos] == '\\' {
			pos += 2
			continue
		}
		if src[pos] == quote {
			return pos + 1
		}
		pos++
	}
	return n
}

func skipRegexLiteral(src string, pos int) int {
	n := len(src)
	pos++
	inClass := false
	for pos < n {
		if _, nl := lineTerminatorAt(src, pos); nl {
			break
		}
		ch := src[pos]
		if ch == '\\' {
			pos += 2
			continue
		}
		if ch == '[' {
			inClass = true
			pos++
			continue
		}
		if ch == ']' && inClass {
			inClass = false
			pos++
			continue
		}
		if ch == '/' && !inClass {
			pos++
			for pos < n {
				step, ok := isJSIdentPart(src, pos)
				if !ok {
					break
				}
				pos += step
			}
			break
		}
		pos++
	}
	return pos
}

func skipWSAndCommentsAll(src string, pos int) int {
	n := len(src)
	for pos < n {
		if step, ok := isJSInlineWS(src, pos); ok {
			pos += step
			continue
		}
		if step, ok := lineTerminatorAt(src, pos); ok {
			pos += step
			continue
		}
		if src[pos] == '/' && pos+1 < n {
			if src[pos+1] == '/' {
				pos = skipLineComment(src, pos)
				continue
			}
			if src[pos+1] == '*' {
				pos, _ = skipBlockComment(src, pos)
				continue
			}
		}
		break
	}
	return pos
}

func skipHorizontalWSAndComments(src string, pos int) int {
	n := len(src)
	for pos < n {
		if step, ok := isJSInlineWS(src, pos); ok {
			pos += step
			continue
		}
		if src[pos] == '/' && pos+1 < n && src[pos+1] == '*' {
			nextPos, sawNL := skipBlockComment(src, pos)
			if sawNL {
				break
			}
			pos = nextPos
			continue
		}
		break
	}
	return pos
}
