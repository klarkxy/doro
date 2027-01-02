package engine

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/syntax"
)

// TypeScript erasure evaluation (#347):
// MoeJS supports native TypeScript type erasure via syntax.Options{TypeScript: true}
// and moejs.CompileScriptWith(..., moejs.CompileOptions{TypeScript: true}), preserving
// exact TypeScript byte spans on the erased AST. However, MoeJS's TypeScript script
// mode unconditionally forces strict mode and disables HTML-like comments, which would
// break Doro's JavaScript sloppy-mode REPL semantics (e.g. sloppy `with`, mapped
// `arguments`, implicit globals, and opt-in `"use strict"` directive prologues).
// CompileTurn therefore keeps TypeScript: false for standard JS REPL turns; any future
// opt-in TypeScript mode can enable it cleanly without changing the AST rewrite design.

const (
	wrapperHeader = "(async function(inputs,__doro_def,__doro_var,__doro_no_result,__doro_await){\n"
	wrapperFooter = "\n})"
	// Non-identifier global property installed on globalThis by NewRuntime and
	// used as the synthetic private AST binding name for await guarding.
	awaitGuardName = "<doro:await>"

	turnDiscoverHint = `use help.search("") to browse this window or require.available() for module names`
	turnESMHint      = ` (hint: unsupported ESM import/export syntax in interactive turns. Use top-level import, await import("..."), or use CommonJS require("..."). For turn results use return or a final expression. To find modules, ` + turnDiscoverHint + `)`
)

// RewrittenProgram holds the compiled MoeJS bytecode and metadata for line mapping.
type RewrittenProgram struct {
	Code      *bytecode.Function
	Filename  string
	UserCode  string
	LineCount int
}

const (
	maxTurnCacheEntries   = 256
	maxTurnCacheCodeBytes = 64 * 1024
)

var (
	turnCacheMu sync.RWMutex
	turnCache   = make(map[string]*RewrittenProgram)
)

func countBytecodeFunctions(fn *bytecode.Function) int {
	if fn == nil {
		return 0
	}
	n := 1
	for _, child := range fn.Children {
		n += countBytecodeFunctions(child)
	}
	return n
}

// cloneBytecodeWithFilename shallow-copies a compiled *bytecode.Function tree
// so stack traces and Error.stack report filename while sharing immutable code,
// constants, handlers, and line tables. Uses contiguous slabs to minimize allocs.
func cloneBytecodeWithFilename(fn *bytecode.Function, filename string) *bytecode.Function {
	if fn == nil {
		return nil
	}
	total := countBytecodeFunctions(fn)
	fns := make([]bytecode.Function, total)
	srcs := make([]bytecode.SourceInfo, total)
	var kids []*bytecode.Function
	if total > 1 {
		kids = make([]*bytecode.Function, total-1)
	}
	fnIdx, srcIdx, kidIdx := 0, 0, 0
	var clone func(*bytecode.Function) *bytecode.Function
	clone = func(orig *bytecode.Function) *bytecode.Function {
		if orig == nil {
			return nil
		}
		cp := &fns[fnIdx]
		fnIdx++
		*cp = *orig
		if orig.Source != nil {
			src := &srcs[srcIdx]
			srcIdx++
			*src = *orig.Source
			src.Name = filename
			cp.Source = src
		}
		if len(orig.Children) > 0 {
			start := kidIdx
			kidIdx += len(orig.Children)
			cp.Children = kids[start:kidIdx:kidIdx]
			for i, child := range orig.Children {
				cp.Children[i] = clone(child)
			}
		}
		return cp
	}
	return clone(fn)
}

// canRewriteTurnInPlace reports whether a parsed turn needs zero top-level
// text rewrites (no hoisted imports, no top-level declarations, no nested var
// or bare return) and ends with an auto-returnable expression statement. When
// true, mutating the final ExprStmt into a ReturnStmt in place avoids a second
// syntax.ParseScript pass entirely.
func canRewriteTurnInPlace(fnLit *syntax.Function, hoistedImports []extractedImport) (int, bool) {
	if len(hoistedImports) > 0 || fnLit == nil || fnLit.Body == nil {
		return -1, false
	}
	body := fnLit.Body.Body
	lastMeaningful := -1
	for i := len(body) - 1; i >= 0; i-- {
		if _, isEmpty := body[i].(*syntax.EmptyStmt); !isEmpty {
			lastMeaningful = i
			break
		}
	}
	if lastMeaningful < 0 {
		return -1, false
	}
	startIdx := 0
	for startIdx < len(body) && startIdx < lastMeaningful {
		es, ok := body[startIdx].(*syntax.ExprStmt)
		if !ok {
			break
		}
		if _, isStr := es.X.(*syntax.StringLit); !isStr {
			break
		}
		startIdx++
	}
	lastExpr, ok := body[lastMeaningful].(*syntax.ExprStmt)
	if !ok {
		return -1, false
	}
	if _, isAssign := lastExpr.X.(*syntax.AssignExpr); isAssign {
		return -1, false
	}
	// A lone string literal like `"use strict"` was parsed as a directive
	// prologue in wrapped source, whereas rewriteTopLevel wraps it in
	// `return ("use strict");` keeping the function sloppy. Fall back to text
	// rewrite for lone string literals.
	if lastMeaningful == 0 {
		if _, isStr := lastExpr.X.(*syntax.StringLit); isStr {
			return -1, false
		}
	}
	for i := startIdx; i < len(body); i++ {
		switch s := body[i].(type) {
		case *syntax.FuncDecl, *syntax.ClassDecl, *syntax.VarDecl:
			return -1, false
		default:
			if stmtNeedsTopLevelRewrite(s) {
				return -1, false
			}
		}
	}
	return lastMeaningful, true
}

func stmtNeedsTopLevelRewrite(stmt syntax.Stmt) bool {
	if stmt == nil {
		return false
	}
	switch s := stmt.(type) {
	case *syntax.BlockStmt:
		if s == nil {
			return false
		}
		for _, child := range s.Body {
			if stmtNeedsTopLevelRewrite(child) {
				return true
			}
		}
	case *syntax.ReturnStmt:
		if s.Result == nil {
			return true
		}
	case *syntax.VarDecl:
		if s.Kind == syntax.DeclVar {
			return true
		}
	case *syntax.IfStmt:
		return stmtNeedsTopLevelRewrite(s.Then) || stmtNeedsTopLevelRewrite(s.Else)
	case *syntax.ForStmt:
		if vd, ok := s.Init.(*syntax.VarDecl); ok && vd.Kind == syntax.DeclVar {
			return true
		}
		return stmtNeedsTopLevelRewrite(s.Body)
	case *syntax.ForInOfStmt:
		if vd, ok := s.Left.(*syntax.VarDecl); ok && vd.Kind == syntax.DeclVar {
			return true
		}
		return stmtNeedsTopLevelRewrite(s.Body)
	case *syntax.WhileStmt:
		return stmtNeedsTopLevelRewrite(s.Body)
	case *syntax.DoWhileStmt:
		return stmtNeedsTopLevelRewrite(s.Body)
	case *syntax.SwitchStmt:
		for _, c := range s.Cases {
			for _, child := range c.Body {
				if stmtNeedsTopLevelRewrite(child) {
					return true
				}
			}
		}
	case *syntax.TryStmt:
		return (s.Block != nil && stmtNeedsTopLevelRewrite(s.Block)) ||
			(s.Handler != nil && stmtNeedsTopLevelRewrite(s.Handler)) ||
			(s.Finalizer != nil && stmtNeedsTopLevelRewrite(s.Finalizer))
	case *syntax.WithStmt:
		return stmtNeedsTopLevelRewrite(s.Body)
	case *syntax.LabeledStmt:
		return stmtNeedsTopLevelRewrite(s.Body)
	}
	return false
}

// CompileTurn parses, validates, rewrites, and compiles one user submission.
// Syntax and early static errors are returned before any runtime execution occurs.
func CompileTurn(filename, userCode string) (*RewrittenProgram, error) {
	if filename == "" {
		filename = "<turn>"
	}
	cacheable := len(userCode) <= maxTurnCacheCodeBytes
	if cacheable {
		turnCacheMu.RLock()
		cached, ok := turnCache[userCode]
		turnCacheMu.RUnlock()
		if ok {
			if cached.Filename == filename {
				return cached, nil
			}
			return &RewrittenProgram{
				Code:      cloneBytecodeWithFilename(cached.Code, filename),
				Filename:  filename,
				UserCode:  cached.UserCode,
				LineCount: cached.LineCount,
			}, nil
		}
	}

	userLineCount := countUserLines(userCode)
	wrapped := wrapperHeader + userCode + wrapperFooter
	var hoistedImports []extractedImport

	parsed, err := syntax.ParseScript(filename, wrapped, syntax.Options{})
	if err != nil {
		if looksLikeESM(userCode) || strings.Contains(userCode, "import") {
			blanked, extracted, impErr := extractTopLevelImports(filename, userCode)
			if impErr != nil {
				return nil, impErr
			}
			if len(extracted) > 0 {
				hoistedImports = extracted
				wrapped = wrapperHeader + blanked + wrapperFooter
				parsed, err = syntax.ParseScript(filename, wrapped, syntax.Options{})
			}
		}
		if err != nil {
			ev := mapSyntaxErrorWithPrefix(filename, userLineCount, 0, err)
			if looksLikeESM(userCode) {
				ev.Message += turnESMHint
			}
			return nil, ev
		}
	}

	// Guard against unbalanced braces escaping the async wrapper,
	// e.g. "}); evil(); (async function(){".
	if len(parsed.Body) != 1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (wrapper boundary violation)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	exprStmt, ok := parsed.Body[0].(*syntax.ExprStmt)
	if !ok {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected top-level structure",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	fnLit, ok := exprStmt.X.(*syntax.Function)
	if !ok || !fnLit.IsAsync || fnLit.IsGenerator || fnLit.IsArrow ||
		fnLit.Body == nil || len(fnLit.Params) != 5 || fnLit.Rest != nil ||
		fnLit.Body.Pos != len(wrapperHeader)-2 || fnLit.Body.End != len(wrapped)-1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (wrapper boundary mismatch)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}

	if len(hoistedImports) > 0 {
		if valErr := validateTopLevelImports(filename, userCode, fnLit.Body.Body, hoistedImports); valErr != nil {
			return nil, valErr
		}
	}

	var targetParsed *syntax.Script
	if lastIdx, ok := canRewriteTurnInPlace(fnLit, hoistedImports); ok {
		lastExpr := fnLit.Body.Body[lastIdx].(*syntax.ExprStmt)
		fnLit.Body.Body[lastIdx] = &syntax.ReturnStmt{
			Span:   lastExpr.Span,
			Result: lastExpr.X,
		}
		wrapASTWithAwaitGuard(parsed, exprStmt, fnLit, "", syntax.Span{}, "")
		targetParsed = parsed
	} else {
		rewritten, impGuardIdent, impSpan := rewriteTopLevel(wrapped, userCode, fnLit, hoistedImports)

		rewrittenParsed, err := syntax.ParseScript(filename, rewritten, syntax.Options{})
		if err != nil {
			ev := mapSyntaxErrorWithPrefix(filename, userLineCount, 0, err)
			if looksLikeESM(userCode) {
				ev.Message += turnESMHint
			}
			return nil, ev
		}
		if len(rewrittenParsed.Body) != 1 {
			return nil, &EvalError{
				Kind:     ErrKindSyntax,
				Message:  "unexpected rewritten top-level structure",
				Filename: filename,
				Line:     1,
				Column:   1,
			}
		}
		rewrittenExprStmt, ok := rewrittenParsed.Body[0].(*syntax.ExprStmt)
		if !ok {
			return nil, &EvalError{
				Kind:     ErrKindSyntax,
				Message:  "unexpected rewritten top-level expression",
				Filename: filename,
				Line:     1,
				Column:   1,
			}
		}
		rewrittenFnLit, ok := rewrittenExprStmt.X.(*syntax.Function)
		if !ok || !rewrittenFnLit.IsAsync || rewrittenFnLit.IsGenerator || rewrittenFnLit.IsArrow || rewrittenFnLit.Body == nil {
			return nil, &EvalError{
				Kind:     ErrKindSyntax,
				Message:  "unexpected rewritten turn wrapper",
				Filename: filename,
				Line:     1,
				Column:   1,
			}
		}
		wrapASTWithAwaitGuard(rewrittenParsed, rewrittenExprStmt, rewrittenFnLit, impGuardIdent, impSpan, "")
		targetParsed = rewrittenParsed
	}

	compiled, err := compiler.CompileScript(targetParsed)
	if err != nil {
		ev := mapSyntaxErrorWithPrefix(filename, userLineCount, 0, err)
		if looksLikeESM(userCode) {
			ev.Message += turnESMHint
		}
		return nil, ev
	}

	res := &RewrittenProgram{
		Code:      compiled,
		Filename:  filename,
		UserCode:  userCode,
		LineCount: userLineCount,
	}
	if cacheable {
		turnCacheMu.Lock()
		if len(turnCache) >= maxTurnCacheEntries {
			clear(turnCache)
		}
		turnCache[userCode] = res
		turnCacheMu.Unlock()
	}
	return res, nil
}

type textEdit struct {
	pos  int
	end  int
	text string
	seq  int
}

func applyEdits(src string, baseStart, baseEnd int, edits []textEdit) string {
	if len(edits) == 0 {
		return src[baseStart:baseEnd]
	}
	slices.SortFunc(edits, func(a, b textEdit) int {
		if a.pos != b.pos {
			return a.pos - b.pos
		}
		if a.end != b.end {
			return a.end - b.end
		}
		return a.seq - b.seq
	})
	var b strings.Builder
	cursor := baseStart
	for _, ed := range edits {
		if ed.pos < cursor {
			continue
		}
		b.WriteString(src[cursor:ed.pos])
		b.WriteString(ed.text)
		cursor = ed.end
	}
	b.WriteString(src[cursor:baseEnd])
	return b.String()
}

type turnRewriter struct {
	src            string
	defIdent       string
	varIdent       string
	impGuardIdent  string
	impArgIdent    string
	impPrefix      string
	noResIdent     string
	rhsIdent       string
	hoistPrefix    string
	withRetPrefix  string
	hoistCount     int
	withRetCount   int
	editSeq        int
	bareReturnStmt string
	inWithReturn   bool
	varNames       []string
	varSeen        map[string]struct{}
	hoistDefs      []string
}

func collectASTIdentNames(node syntax.Node) map[string]struct{} {
	avoid := make(map[string]struct{})
	if node == nil {
		return avoid
	}
	syntax.Inspect(node, func(n syntax.Node) bool {
		if id, ok := n.(*syntax.Ident); ok && id != nil && id.Name != "" {
			avoid[id.Name] = struct{}{}
		}
		return true
	})
	return avoid
}

func identConflicts(cand, src string, avoid map[string]struct{}) bool {
	if strings.Contains(src, cand) {
		return true
	}
	prefix := cand + "_"
	for name := range avoid {
		if name == cand || strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func freshIdentAvoiding(src string, avoid map[string]struct{}, base string) string {
	if !identConflicts(base, src, avoid) {
		return base
	}
	for i := 0; ; i++ {
		cand := fmt.Sprintf("%s_%d", base, i)
		if !identConflicts(cand, src, avoid) {
			return cand
		}
	}
}

func newTurnRewriter(wrapped, origUserCode string, fnLit *syntax.Function, hoistedImports []extractedImport) *turnRewriter {
	avoid := collectASTIdentNames(fnLit)
	for _, imp := range hoistedImports {
		d := imp.decl
		if d == nil {
			continue
		}
		if d.Default != nil && d.Default.Name != "" {
			avoid[d.Default.Name] = struct{}{}
		}
		if d.Namespace != nil && d.Namespace.Name != "" {
			avoid[d.Namespace.Name] = struct{}{}
		}
		for _, sp := range d.Specs {
			if sp != nil && sp.Local != nil && sp.Local.Name != "" {
				avoid[sp.Local.Name] = struct{}{}
			}
		}
	}
	checkSrc := wrapped
	if origUserCode != "" && origUserCode != wrapped {
		checkSrc = wrapped + "\n" + origUserCode
	}
	noResIdent := freshIdentAvoiding(checkSrc, avoid, "__doro_nr")
	return &turnRewriter{
		src:            wrapped,
		defIdent:       freshIdentAvoiding(checkSrc, avoid, "__doro_df"),
		varIdent:       freshIdentAvoiding(checkSrc, avoid, "__doro_vr"),
		impGuardIdent:  freshIdentAvoiding(checkSrc, avoid, "__doro_ig"),
		impArgIdent:    freshIdentAvoiding(checkSrc, avoid, "__doro_ia"),
		impPrefix:      freshIdentAvoiding(checkSrc, avoid, "__doro_im"),
		noResIdent:     noResIdent,
		rhsIdent:       freshIdentAvoiding(checkSrc, avoid, "__doro_rhs"),
		hoistPrefix:    freshIdentAvoiding(checkSrc, avoid, "__doro_hf"),
		withRetPrefix:  freshIdentAvoiding(checkSrc, avoid, "__doro_wr"),
		bareReturnStmt: fmt.Sprintf("return %s;", noResIdent),
		varSeen:        make(map[string]struct{}),
	}
}

func (rw *turnRewriter) nextSeq() int {
	rw.editSeq++
	return rw.editSeq
}

func (rw *turnRewriter) nextHoistName() string {
	name := fmt.Sprintf("%s_%d", rw.hoistPrefix, rw.hoistCount)
	rw.hoistCount++
	return name
}

func (rw *turnRewriter) nextWithReturnNames() (flag, label string) {
	id := rw.withRetCount
	rw.withRetCount++
	return fmt.Sprintf("%s_f_%d", rw.withRetPrefix, id), fmt.Sprintf("%s_l_%d", rw.withRetPrefix, id)
}

func (rw *turnRewriter) addVar(name string) {
	if _, ok := rw.varSeen[name]; !ok {
		rw.varSeen[name] = struct{}{}
		rw.varNames = append(rw.varNames, name)
	}
}

func rewriteTopLevel(wrapped, origUserCode string, fnLit *syntax.Function, hoistedImports []extractedImport) (string, string, syntax.Span) {
	rw := newTurnRewriter(wrapped, origUserCode, fnLit, hoistedImports)
	body := fnLit.Body.Body

	// Determine the last meaningful (non-empty) statement index in the original body.
	lastMeaningful := -1
	for i := len(body) - 1; i >= 0; i-- {
		if _, isEmpty := body[i].(*syntax.EmptyStmt); !isEmpty {
			lastMeaningful = i
			break
		}
	}

	// Preserve any leading directive prologue (e.g. "use strict") before hoisted
	// statements so strict mode applies to the entire turn body and hoisted functions.
	// A lone trailing string literal (i == lastMeaningful) is still auto-returned.
	startIdx := 0
	for startIdx < len(body) && startIdx < lastMeaningful {
		es, ok := body[startIdx].(*syntax.ExprStmt)
		if !ok {
			break
		}
		if _, isStr := es.X.(*syntax.StringLit); !isStr {
			break
		}
		startIdx++
	}

	prologuePos := len(wrapperHeader) - 1 // right before '\n' of wrapperHeader
	if startIdx > 0 {
		_, prologuePos = body[startIdx-1].Range()
	}

	var edits []textEdit

	for i := startIdx; i < len(body); i++ {
		stmt := body[i]
		prevAnchor := prologuePos
		if i > startIdx {
			_, prevAnchor = body[i-1].Range()
		}
		stmtPos, stmtEnd := stmt.Range()
		canLiftPrefix := hasLineTerminator(wrapped[prevAnchor:stmtPos])

		switch s := stmt.(type) {
		case *syntax.FuncDecl:
			if s.Func != nil && s.Func.Name != nil {
				// Hoist via a top-level factory declaration so:
				// 1) JS hoists the factory in both sloppy and strict mode before user code runs,
				// 2) __doro_def binds globalThis[name] without shadowing it in the wrapper scope,
				// 3) the function body stays at its exact original line and column.
				hoistName := rw.nextHoistName()
				rw.hoistDefs = append(rw.hoistDefs, fmt.Sprintf("%s(%s,%s(),false);", rw.defIdent, strconv.Quote(s.Func.Name.Name), hoistName))

				if canLiftPrefix {
					// Rewrite awaits / with inside the function body while keeping it in place.
					rw.collectFuncBodyEdits(s.Func, &edits)
					edits = append(edits, textEdit{
						pos:  prevAnchor,
						end:  prevAnchor,
						text: fmt.Sprintf(";function %s(){return (", hoistName),
						seq:  rw.nextSeq(),
					})
					edits = append(edits, textEdit{
						pos:  s.Func.End,
						end:  stmtEnd,
						text: ")}" + preserveNewlines(wrapped[s.Func.End:stmtEnd], ""),
						seq:  rw.nextSeq(),
					})
				} else {
					funcSrc := rw.renderFunction(s.Func)
					edits = append(edits, textEdit{
						pos:  stmtPos,
						end:  stmtEnd,
						text: preserveNewlines(wrapped[stmtPos:stmtEnd], fmt.Sprintf("function %s(){return (%s)}", hoistName, funcSrc)),
						seq:  rw.nextSeq(),
					})
				}
			}

		case *syntax.ClassDecl:
			if s.Class != nil && s.Class.Name != nil {
				if canLiftPrefix {
					rw.collectClassEdits(s.Class, &edits)
					edits = append(edits, textEdit{
						pos:  prevAnchor,
						end:  prevAnchor,
						text: fmt.Sprintf(";%s(%s,(", rw.defIdent, strconv.Quote(s.Class.Name.Name)),
						seq:  rw.nextSeq(),
					})
					edits = append(edits, textEdit{
						pos:  s.Class.End,
						end:  stmtEnd,
						text: "),false);" + preserveNewlines(wrapped[s.Class.End:stmtEnd], ""),
						seq:  rw.nextSeq(),
					})
				} else {
					clsSrc := rw.renderClass(s.Class)
					edits = append(edits, textEdit{
						pos:  stmtPos,
						end:  stmtEnd,
						text: preserveNewlines(wrapped[stmtPos:stmtEnd], fmt.Sprintf("%s(%s,(%s),false);", rw.defIdent, strconv.Quote(s.Class.Name.Name), clsSrc)),
						seq:  rw.nextSeq(),
					})
				}
			}

		case *syntax.VarDecl:
			isConst := s.Kind == syntax.DeclConst
			isVar := s.Kind == syntax.DeclVar
			if isVar {
				for _, d := range s.Decls {
					for _, id := range syntax.BoundNames(d.Target) {
						rw.addVar(id.Name)
					}
				}
			}

			// Single simple identifier with initializer on a new line: lift the
			// __doro_def prefix onto prevAnchor and blank out `const name =` so
			// the initializer stays at its exact original line and column.
			if len(s.Decls) == 1 && s.Decls[0].Init != nil && canLiftPrefix {
				d := s.Decls[0]
				if id, ok := d.Target.(*syntax.Ident); ok {
					initPos, _ := d.Init.Range()
					afterEq := findAssignAfter(wrapped, id.End, initPos)
					if afterEq > 0 {
						edits = append(edits, textEdit{
							pos:  prevAnchor,
							end:  prevAnchor,
							text: fmt.Sprintf(";%s(%s,(", rw.defIdent, strconv.Quote(id.Name)),
							seq:  rw.nextSeq(),
						})
						edits = append(edits, textEdit{
							pos:  stmtPos,
							end:  afterEq,
							text: blankNonNewlines(wrapped[stmtPos:afterEq]),
							seq:  rw.nextSeq(),
						})
						rw.collectExprEdits(d.Init, &edits)
						edits = append(edits, textEdit{
							pos:  d.End,
							end:  stmtEnd,
							text: fmt.Sprintf("),%t);", isConst) + preserveNewlines(wrapped[d.End:stmtEnd], ""),
							seq:  rw.nextSeq(),
						})
						continue
					}
				}
			}

			var parts []string
			for _, d := range s.Decls {
				if isVar && d.Init == nil {
					continue
				}
				parts = append(parts, rw.rewriteDeclaratorToDef(d, isConst, isVar))
			}
			repl := ";"
			if len(parts) > 0 {
				repl = strings.Join(parts, ";") + ";"
			}
			edits = append(edits, textEdit{
				pos:  stmtPos,
				end:  stmtEnd,
				text: preserveNewlines(wrapped[stmtPos:stmtEnd], repl),
				seq:  rw.nextSeq(),
			})

		case *syntax.ExprStmt:
			if i == lastMeaningful {
				// Trailing expression auto-returns UNLESS it is an assignment expression.
				if _, isAssign := s.X.(*syntax.AssignExpr); !isAssign {
					exprEnd := stmtEnd
					if exprEnd > stmtPos && wrapped[exprEnd-1] == ';' {
						exprEnd--
					}
					if canLiftPrefix {
						edits = append(edits, textEdit{
							pos:  prevAnchor,
							end:  prevAnchor,
							text: ";return (",
							seq:  rw.nextSeq(),
						})
						rw.collectExprEdits(s.X, &edits)
						edits = append(edits, textEdit{
							pos:  exprEnd,
							end:  stmtEnd,
							text: ");" + preserveNewlines(wrapped[exprEnd:stmtEnd], ""),
							seq:  rw.nextSeq(),
						})
					} else {
						exprSrc := rw.renderRangeWithExpr(stmtPos, exprEnd, s.X)
						edits = append(edits, textEdit{
							pos:  stmtPos,
							end:  stmtEnd,
							text: preserveNewlines(wrapped[stmtPos:stmtEnd], fmt.Sprintf("return (%s);", exprSrc)),
							seq:  rw.nextSeq(),
						})
					}
					continue
				}
			}
			rw.collectStmtEdits(stmt, false, &edits)

		default:
			rw.collectStmtEdits(stmt, false, &edits)
		}
	}

	// Build turn prologue (inserted BEFORE any lifted prefixes via seq=0):
	// 1. Capture wrapper helpers into lexical consts before user code can mutate
	//    arguments[1..3] in sloppy mode.
	// 2. Hoisted top-level static imports (awaited, verified, and committed atomically
	//    as live read-only bindings before any hoisted vars/functions or turn body).
	// 3. __doro_var("name") for every hoisted top-level and block-nested var.
	// 4. __doro_def("fn", __hN(), false) for every hoisted top-level function.
	var prologue strings.Builder
	if startIdx > 0 {
		prologue.WriteByte(';')
	}
	fmt.Fprintf(&prologue, "const %s=__doro_def,%s=__doro_var,%s=__doro_no_result;",
		rw.defIdent, rw.varIdent, rw.noResIdent)
	impRelStart := prologue.Len()
	appendHoistedImports(&prologue, rw, hoistedImports)
	impRelEnd := prologue.Len()
	for _, name := range rw.varNames {
		prologue.WriteString(rw.varIdent)
		prologue.WriteByte('(')
		prologue.WriteString(strconv.Quote(name))
		prologue.WriteString(");")
	}
	for _, def := range rw.hoistDefs {
		prologue.WriteString(def)
	}
	edits = append(edits, textEdit{
		pos:  prologuePos,
		end:  prologuePos,
		text: prologue.String(),
		seq:  0,
	})

	// Replace wrapperFooter ("\n})") with "\n;return <noResIdent>;})" so a
	// trailing `//` comment on the last line of userCode cannot comment out the
	// sentinel return, and user line numbers remain unchanged.
	footerPos := len(wrapped) - len(wrapperFooter)
	edits = append(edits, textEdit{
		pos:  footerPos,
		end:  len(wrapped),
		text: fmt.Sprintf("\n;return %s;})", rw.noResIdent),
		seq:  rw.nextSeq(),
	})

	impGuardIdent := ""
	var impSpan syntax.Span
	if len(hoistedImports) > 0 {
		impGuardIdent = rw.impGuardIdent
		impSpan = syntax.Span{Pos: prologuePos + impRelStart, End: prologuePos + impRelEnd}
	}
	return applyEdits(wrapped, 0, len(wrapped), edits), impGuardIdent, impSpan
}

func (rw *turnRewriter) rewriteDeclaratorToDef(d *syntax.Declarator, isConst, isVar bool) string {
	// Simple identifier binding: const x = expr  -->  <defIdent>("x", (expr), true)
	if id, ok := d.Target.(*syntax.Ident); ok {
		initSrc := "undefined"
		if d.Init != nil {
			initSrc = rw.renderDeclaratorInit(d)
		}
		return fmt.Sprintf("%s(%s,(%s),%t)", rw.defIdent, strconv.Quote(id.Name), initSrc, isConst)
	}

	// Destructuring binding:
	//   - Without direct `await` in the pattern, emit a synchronous IIFE
	//     `void ((__doro_rhs) => { const { a, b: [c] } = __doro_rhs; __doro_def(...); })((rhs))`
	//     so synchronous microtask ordering is preserved with zero suspension.
	//   - With direct `await` in defaults/computed keys, emit a guarded async IIFE
	//     `guardAwait((async (__doro_rhs) => { ... })((rhs)))`.
	// Both preserve exact evaluation order, allow rhs to read prior-turn global
	// bindings, commit atomically only after destructuring succeeds, and use `var`
	// inside the IIFE for sloppy `var` destructuring so duplicate names remain valid.
	targetSrc := rw.renderPattern(d.Target)
	initSrc := "undefined"
	if d.Init != nil {
		initSrc = rw.renderDeclaratorInit(d)
	}
	declKw := "const"
	if isVar {
		declKw = "var"
	}

	var body strings.Builder
	fmt.Fprintf(&body, "%s %s=%s;", declKw, targetSrc, rw.rhsIdent)
	seen := make(map[string]struct{})
	for _, id := range syntax.BoundNames(d.Target) {
		if _, dup := seen[id.Name]; dup {
			continue
		}
		seen[id.Name] = struct{}{}
		fmt.Fprintf(&body, "%s(%s,%s,%t);", rw.defIdent, strconv.Quote(id.Name), id.Name, isConst)
	}
	if containsDirectAwait(d.Target) {
		call := fmt.Sprintf("(async(%s)=>{%s})((%s))", rw.rhsIdent, body.String(), initSrc)
		return "await " + call
	}
	return fmt.Sprintf("void ((%s)=>{%s})((%s))", rw.rhsIdent, body.String(), initSrc)
}

func (rw *turnRewriter) renderDeclaratorInit(d *syntax.Declarator) string {
	if d.Init == nil {
		return "undefined"
	}
	_, targetEnd := d.Target.Range()
	initPos, initEnd := d.Init.Range()
	afterEq := findAssignAfter(rw.src, targetEnd, initPos)
	if afterEq > 0 && d.End >= initEnd {
		var edits []textEdit
		rw.collectExprEdits(d.Init, &edits)
		return applyEdits(rw.src, afterEq, d.End, edits)
	}
	return rw.renderExpr(d.Init)
}

func (rw *turnRewriter) renderRangeWithExpr(start, end int, expr syntax.Expr) string {
	var edits []textEdit
	rw.collectExprEdits(expr, &edits)
	return applyEdits(rw.src, start, end, edits)
}

func (rw *turnRewriter) renderExpr(expr syntax.Expr) string {
	if expr == nil {
		return ""
	}
	pos, end := expr.Range()
	var edits []textEdit
	rw.collectExprEdits(expr, &edits)
	return applyEdits(rw.src, pos, end, edits)
}

func (rw *turnRewriter) renderPattern(pat syntax.Pattern) string {
	if pat == nil {
		return ""
	}
	pos, end := pat.Range()
	var edits []textEdit
	rw.collectPatternEdits(pat, &edits)
	return applyEdits(rw.src, pos, end, edits)
}

func (rw *turnRewriter) renderFunction(fn *syntax.Function) string {
	var edits []textEdit
	rw.collectFuncBodyEdits(fn, &edits)
	return applyEdits(rw.src, fn.Pos, fn.End, edits)
}

func (rw *turnRewriter) renderClass(cls *syntax.Class) string {
	var edits []textEdit
	rw.collectClassEdits(cls, &edits)
	return applyEdits(rw.src, cls.Pos, cls.End, edits)
}

func (rw *turnRewriter) renderStmt(stmt syntax.Stmt, inNestedFunc bool) string {
	if stmt == nil {
		return ""
	}
	pos, end := stmt.Range()
	var edits []textEdit
	rw.collectStmtEdits(stmt, inNestedFunc, &edits)
	return applyEdits(rw.src, pos, end, edits)
}

func (rw *turnRewriter) collectFuncBodyEdits(fn *syntax.Function, edits *[]textEdit) {
	if fn == nil {
		return
	}
	for _, p := range fn.Params {
		rw.collectPatternEdits(p, edits)
	}
	if fn.Rest != nil {
		rw.collectPatternEdits(fn.Rest, edits)
	}
	if fn.Body != nil {
		rw.collectStmtEdits(fn.Body, true, edits)
	}
	if fn.ExprBody != nil {
		rw.collectExprEdits(fn.ExprBody, edits)
	}
}

type astEditHooks interface {
	collectClassMemberBodyEdits(body syntax.Stmt, edits *[]textEdit)
	collectAwaitExprEdits(expr *syntax.AwaitExpr, edits *[]textEdit)
	collectFunctionEdits(fn *syntax.Function, edits *[]textEdit)
	collectCallExprEdits(call *syntax.CallExpr, edits *[]textEdit)
	collectImportCallEdits(imp *syntax.ImportCall, edits *[]textEdit)
}

func walkClassEdits(h astEditHooks, cls *syntax.Class, edits *[]textEdit) {
	if cls == nil {
		return
	}
	if cls.Super != nil {
		walkExprEdits(h, cls.Super, edits)
	}
	for _, m := range cls.Members {
		if m.Computed && m.Key != nil {
			walkExprEdits(h, m.Key, edits)
		}
		if m.Value != nil {
			walkExprEdits(h, m.Value, edits)
		}
		if m.Body != nil {
			h.collectClassMemberBodyEdits(m.Body, edits)
		}
	}
}

func walkPatternEdits(h astEditHooks, pat syntax.Pattern, edits *[]textEdit) {
	if pat == nil {
		return
	}
	switch p := pat.(type) {
	case *syntax.Ident:
	case *syntax.MemberExpr:
		walkExprEdits(h, p, edits)
	case *syntax.ArrayPattern:
		for _, el := range p.Elems {
			walkPatternEdits(h, el, edits)
		}
		walkPatternEdits(h, p.Rest, edits)
	case *syntax.ObjectPattern:
		for _, prop := range p.Props {
			if prop.Computed {
				walkExprEdits(h, prop.Key, edits)
			}
			walkPatternEdits(h, prop.Value, edits)
		}
		walkPatternEdits(h, p.Rest, edits)
	case *syntax.AssignPattern:
		walkPatternEdits(h, p.Target, edits)
		walkExprEdits(h, p.Default, edits)
	}
}

func walkExprEdits(h astEditHooks, expr syntax.Expr, edits *[]textEdit) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *syntax.AwaitExpr:
		h.collectAwaitExprEdits(e, edits)
	case *syntax.Function:
		h.collectFunctionEdits(e, edits)
	case *syntax.Class:
		walkClassEdits(h, e, edits)
	case *syntax.UnaryExpr:
		walkExprEdits(h, e.X, edits)
	case *syntax.UpdateExpr:
		walkExprEdits(h, e.X, edits)
	case *syntax.BinaryExpr:
		walkExprEdits(h, e.X, edits)
		walkExprEdits(h, e.Y, edits)
	case *syntax.LogicalExpr:
		walkExprEdits(h, e.X, edits)
		walkExprEdits(h, e.Y, edits)
	case *syntax.AssignExpr:
		walkPatternEdits(h, e.Target, edits)
		walkExprEdits(h, e.Value, edits)
	case *syntax.CondExpr:
		walkExprEdits(h, e.Test, edits)
		walkExprEdits(h, e.Cons, edits)
		walkExprEdits(h, e.Alt, edits)
	case *syntax.SeqExpr:
		for _, x := range e.Exprs {
			walkExprEdits(h, x, edits)
		}
	case *syntax.CallExpr:
		h.collectCallExprEdits(e, edits)
	case *syntax.NewExpr:
		walkExprEdits(h, e.Callee, edits)
		for _, a := range e.Args {
			walkExprEdits(h, a, edits)
		}
	case *syntax.MemberExpr:
		walkExprEdits(h, e.Object, edits)
		if e.Computed {
			walkExprEdits(h, e.Prop, edits)
		}
	case *syntax.OptChain:
		walkExprEdits(h, e.X, edits)
	case *syntax.SpreadElem:
		walkExprEdits(h, e.X, edits)
	case *syntax.YieldExpr:
		walkExprEdits(h, e.X, edits)
	case *syntax.ArrayLit:
		for _, el := range e.Elems {
			walkExprEdits(h, el, edits)
		}
	case *syntax.ObjectLit:
		for _, prop := range e.Props {
			if prop.Computed && prop.Key != nil {
				walkExprEdits(h, prop.Key, edits)
			}
			walkExprEdits(h, prop.Value, edits)
		}
	case *syntax.TemplateLit:
		for _, x := range e.Exprs {
			walkExprEdits(h, x, edits)
		}
	case *syntax.TaggedTemplate:
		walkExprEdits(h, e.Tag, edits)
		if e.Quasi != nil {
			walkExprEdits(h, e.Quasi, edits)
		}
	case *syntax.ImportCall:
		h.collectImportCallEdits(e, edits)
	}
}

func (rw *turnRewriter) collectImportCallEdits(imp *syntax.ImportCall, edits *[]textEdit) {
	walkExprEdits(rw, imp.Source, edits)
}

func (rw *turnRewriter) collectClassEdits(cls *syntax.Class, edits *[]textEdit) {
	walkClassEdits(rw, cls, edits)
}

func (rw *turnRewriter) collectPatternEdits(pat syntax.Pattern, edits *[]textEdit) {
	walkPatternEdits(rw, pat, edits)
}

func (rw *turnRewriter) collectExprEdits(expr syntax.Expr, edits *[]textEdit) {
	walkExprEdits(rw, expr, edits)
}

func (rw *turnRewriter) collectClassMemberBodyEdits(body syntax.Stmt, edits *[]textEdit) {
	rw.collectStmtEdits(body, true, edits)
}

func (rw *turnRewriter) collectAwaitExprEdits(expr *syntax.AwaitExpr, edits *[]textEdit) {
	walkExprEdits(rw, expr.X, edits)
}

func (rw *turnRewriter) collectFunctionEdits(fn *syntax.Function, edits *[]textEdit) {
	rw.collectFuncBodyEdits(fn, edits)
}

func (rw *turnRewriter) collectCallExprEdits(call *syntax.CallExpr, edits *[]textEdit) {
	walkExprEdits(rw, call.Callee, edits)
	for _, a := range call.Args {
		walkExprEdits(rw, a, edits)
	}
}

func (rw *turnRewriter) rewriteNestedVarDecl(v *syntax.VarDecl, stmtContext bool) string {
	var exprs []string
	for _, d := range v.Decls {
		for _, id := range syntax.BoundNames(d.Target) {
			rw.addVar(id.Name)
		}
		if d.Init != nil {
			targetSrc := rw.renderPattern(d.Target)
			initSrc := rw.renderDeclaratorInit(d)
			exprs = append(exprs, fmt.Sprintf("(%s=(%s))", targetSrc, initSrc))
		}
	}
	if len(exprs) == 0 {
		if stmtContext {
			return ";"
		}
		return ""
	}
	joined := strings.Join(exprs, ",")
	if stmtContext {
		return joined + ";"
	}
	return joined
}

func (rw *turnRewriter) collectStmtEdits(stmt syntax.Stmt, inNestedFunc bool, edits *[]textEdit) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *syntax.BlockStmt:
		for _, child := range s.Body {
			rw.collectStmtEdits(child, inNestedFunc, edits)
		}
	case *syntax.ExprStmt:
		rw.collectExprEdits(s.X, edits)
	case *syntax.ReturnStmt:
		if !inNestedFunc && s.Result == nil {
			*edits = append(*edits, textEdit{
				pos:  s.Pos,
				end:  s.End,
				text: preserveNewlines(rw.src[s.Pos:s.End], rw.bareReturnStmt),
				seq:  rw.nextSeq(),
			})
			return
		}
		rw.collectExprEdits(s.Result, edits)
	case *syntax.ThrowStmt:
		rw.collectExprEdits(s.X, edits)
	case *syntax.VarDecl:
		if !inNestedFunc && s.Kind == syntax.DeclVar {
			*edits = append(*edits, textEdit{
				pos:  s.Pos,
				end:  s.End,
				text: preserveNewlines(rw.src[s.Pos:s.End], rw.rewriteNestedVarDecl(s, true)),
				seq:  rw.nextSeq(),
			})
			return
		}
		for _, d := range s.Decls {
			rw.collectPatternEdits(d.Target, edits)
			rw.collectExprEdits(d.Init, edits)
		}
	case *syntax.FuncDecl:
		rw.collectFuncBodyEdits(s.Func, edits)
	case *syntax.ClassDecl:
		rw.collectClassEdits(s.Class, edits)
	case *syntax.IfStmt:
		rw.collectExprEdits(s.Cond, edits)
		rw.collectStmtEdits(s.Then, inNestedFunc, edits)
		rw.collectStmtEdits(s.Else, inNestedFunc, edits)
	case *syntax.ForStmt:
		if s.Init != nil {
			switch init := s.Init.(type) {
			case *syntax.VarDecl:
				if !inNestedFunc && init.Kind == syntax.DeclVar {
					*edits = append(*edits, textEdit{
						pos:  init.Pos,
						end:  init.End,
						text: preserveNewlines(rw.src[init.Pos:init.End], rw.rewriteNestedVarDecl(init, false)),
						seq:  rw.nextSeq(),
					})
				} else {
					for _, d := range init.Decls {
						rw.collectPatternEdits(d.Target, edits)
						rw.collectExprEdits(d.Init, edits)
					}
				}
			case syntax.Expr:
				rw.collectExprEdits(init, edits)
			}
		}
		rw.collectExprEdits(s.Cond, edits)
		rw.collectExprEdits(s.Update, edits)
		rw.collectStmtEdits(s.Body, inNestedFunc, edits)
	case *syntax.ForInOfStmt:
		var annexBInit *syntax.Declarator
		switch left := s.Left.(type) {
		case *syntax.VarDecl:
			if !inNestedFunc && left.Kind == syntax.DeclVar && len(left.Decls) == 1 {
				d := left.Decls[0]
				for _, id := range syntax.BoundNames(d.Target) {
					rw.addVar(id.Name)
				}
				targetSrc := rw.renderPattern(d.Target)
				*edits = append(*edits, textEdit{
					pos:  left.Pos,
					end:  left.End,
					text: preserveNewlines(rw.src[left.Pos:left.End], targetSrc),
					seq:  rw.nextSeq(),
				})
				if d.Init != nil && !s.Of {
					annexBInit = d
				}
			} else {
				for _, d := range left.Decls {
					rw.collectPatternEdits(d.Target, edits)
					rw.collectExprEdits(d.Init, edits)
				}
			}
		case syntax.Pattern:
			rw.collectPatternEdits(left, edits)
		}

		if s.Right != nil {
			rightPos, rightEnd := s.Right.Range()
			if annexBInit != nil {
				targetSrc := rw.renderPattern(annexBInit.Target)
				initSrc := rw.renderDeclaratorInit(annexBInit)
				rightSrc := rw.renderExpr(s.Right)
				*edits = append(*edits, textEdit{
					pos:  rightPos,
					end:  rightEnd,
					text: fmt.Sprintf("((%s=(%s)),(%s))", targetSrc, initSrc, rightSrc),
					seq:  rw.nextSeq(),
				})
			} else {
				rw.collectExprEdits(s.Right, edits)
			}
		}
		rw.collectStmtEdits(s.Body, inNestedFunc, edits)
	case *syntax.WhileStmt:
		rw.collectExprEdits(s.Cond, edits)
		rw.collectStmtEdits(s.Body, inNestedFunc, edits)
	case *syntax.DoWhileStmt:
		rw.collectStmtEdits(s.Body, inNestedFunc, edits)
		rw.collectExprEdits(s.Cond, edits)
	case *syntax.SwitchStmt:
		rw.collectExprEdits(s.Disc, edits)
		for _, c := range s.Cases {
			rw.collectExprEdits(c.Test, edits)
			for _, child := range c.Body {
				rw.collectStmtEdits(child, inNestedFunc, edits)
			}
		}
	case *syntax.TryStmt:
		if s.Block != nil {
			rw.collectStmtEdits(s.Block, inNestedFunc, edits)
		}
		if s.Param != nil {
			rw.collectPatternEdits(s.Param, edits)
		}
		if s.Handler != nil {
			rw.collectStmtEdits(s.Handler, inNestedFunc, edits)
		}
		if s.Finalizer != nil {
			rw.collectStmtEdits(s.Finalizer, inNestedFunc, edits)
		}
	case *syntax.WithStmt:
		if !inNestedFunc && !rw.inWithReturn && canWrapWithBody(s.Body) && containsTopLevelBareReturn(s.Body) {
			// A bare `return;` inside sloppy `with (proxy)` must never resolve
			// the sentinel identifier through `proxy`. Jump out via a labeled
			// break (labels bypass object environments) and return noResIdent
			// outside the `with` scope, preserving try/finally & loop control flow.
			flag, lbl := rw.nextWithReturnNames()
			prevStmt, prevInWith := rw.bareReturnStmt, rw.inWithReturn
			rw.bareReturnStmt = fmt.Sprintf("break %s;", lbl)
			rw.inWithReturn = true

			var innerEdits []textEdit
			rw.collectExprEdits(s.Object, &innerEdits)
			bodyPos, bodyEnd := s.Body.Range()
			bodySrc := rw.renderStmt(s.Body, false)
			innerEdits = append(innerEdits, textEdit{
				pos:  bodyPos,
				end:  bodyEnd,
				text: bodySrc,
				seq:  rw.nextSeq(),
			})
			withSrc := applyEdits(rw.src, s.Pos, s.End, innerEdits)

			rw.bareReturnStmt = prevStmt
			rw.inWithReturn = prevInWith

			*edits = append(*edits, textEdit{
				pos:  s.Pos,
				end:  s.End,
				text: fmt.Sprintf("{let %s=true;%s:{%s;%s=false;}if(%s)return %s;}", flag, lbl, withSrc, flag, flag, rw.noResIdent),
				seq:  rw.nextSeq(),
			})
			return
		}
		rw.collectExprEdits(s.Object, edits)
		rw.collectStmtEdits(s.Body, inNestedFunc, edits)
	case *syntax.LabeledStmt:
		rw.collectStmtEdits(s.Body, inNestedFunc, edits)
	}
}

// findAssignAfter locates the '=' token between start and limit (skipping
// whitespace and JS comments) and returns the byte offset immediately after '='.
func findAssignAfter(src string, start, limit int) int {
	i := start
	for i < limit {
		c := src[i]
		if c == '/' && i+1 < limit {
			if src[i+1] == '/' {
				i += 2
				for i < limit {
					if step, ok := lineTerminatorAt(src, i); ok {
						i += step
						break
					}
					i++
				}
				continue
			}
			if src[i+1] == '*' {
				i += 2
				for i+1 < limit && (src[i] != '*' || src[i+1] != '/') {
					i++
				}
				if i+1 < limit {
					i += 2
				} else {
					return -1
				}
				continue
			}
		}
		if c == '=' {
			return i + 1
		}
		i++
	}
	return -1
}

func lineTerminatorAt(s string, i int) (int, bool) {
	if i >= len(s) {
		return 0, false
	}
	switch s[i] {
	case '\n':
		return 1, true
	case '\r':
		if i+1 < len(s) && s[i+1] == '\n' {
			return 2, true
		}
		return 1, true
	case 0xe2:
		if i+2 < len(s) && s[i+1] == 0x80 && (s[i+2] == 0xa8 || s[i+2] == 0xa9) {
			return 3, true
		}
	}
	return 0, false
}

func hasLineTerminator(s string) bool {
	for i := 0; i < len(s); {
		if _, ok := lineTerminatorAt(s, i); ok {
			return true
		}
		i++
	}
	return false
}

func countLineTerminators(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if step, ok := lineTerminatorAt(s, i); ok {
			n++
			i += step
			continue
		}
		i++
	}
	return n
}

func preserveNewlines(orig, replacement string) string {
	origLines := countLineTerminators(orig)
	replLines := countLineTerminators(replacement)
	if origLines > replLines {
		return replacement + strings.Repeat("\n", origLines-replLines)
	}
	return replacement
}

// blankNonNewlines replaces every non-line-terminator rune in s with an ASCII
// space so column counts (measured in Unicode code points by syntax.File) and
// line numbers stay identical to the original source.
func blankNonNewlines(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if step, ok := lineTerminatorAt(s, i); ok {
			b.WriteString(s[i : i+step])
			i += step
			continue
		}
		_, sz := utf8.DecodeRuneInString(s[i:])
		b.WriteByte(' ')
		i += sz
	}
	return b.String()
}

func countUserLines(s string) int {
	return 1 + countLineTerminators(s)
}

func byteOffsetLineCol(s string, offset int) (line, col int) {
	if offset < 0 {
		offset = 0
	}
	if offset > len(s) {
		offset = len(s)
	}
	line, col = 1, 1
	for i := 0; i < offset; {
		if step, ok := lineTerminatorAt(s, i); ok {
			line++
			col = 1
			i += step
			continue
		}
		_, sz := utf8.DecodeRuneInString(s[i:])
		col++
		i += sz
	}
	return line, col
}

// mapWrapperLine maps a 1-based line number from wrapped source back to 1-based user source.
func mapWrapperLine(wrapperLine, userLineCount int) int {
	if wrapperLine <= 0 {
		return 0
	}
	if wrapperLine <= 1 {
		return 1
	}
	mapped := wrapperLine - 1
	if userLineCount > 0 && mapped > userLineCount {
		return userLineCount
	}
	return mapped
}

func mapSyntaxPosition(line, col, userLineCount, inlinePrefix int) (int, int) {
	if inlinePrefix == 0 {
		line = mapWrapperLine(line, userLineCount)
	} else {
		if line == 1 {
			col = max(1, col-inlinePrefix)
		}
		if userLineCount > 0 {
			line = max(1, min(userLineCount, line))
		} else if line < 1 {
			line = 1
		}
	}
	return line, col
}

func mapSyntaxErrorWithPrefix(filename string, userLineCount, inlinePrefix int, err error) *EvalError {
	var mse *moejs.SyntaxError
	if errors.As(err, &mse) {
		line, col := mapSyntaxPosition(mse.Line, mse.Column, userLineCount, inlinePrefix)
		return &EvalError{
			Kind:     ErrKindSyntax,
			Message:  mse.Message,
			Filename: filename,
			Line:     line,
			Column:   col,
			Cause:    mse,
		}
	}
	var sse *syntax.Error
	if errors.As(err, &sse) {
		line, col := mapSyntaxPosition(sse.Line, sse.Col, userLineCount, inlinePrefix)
		return &EvalError{
			Kind:     ErrKindSyntax,
			Message:  sse.Message(),
			Filename: filename,
			Line:     line,
			Column:   col,
			Cause:    sse,
		}
	}
	var ce *compiler.Error
	if errors.As(err, &ce) {
		line, col := mapSyntaxPosition(ce.Line, ce.Col, userLineCount, inlinePrefix)
		return &EvalError{
			Kind:     ErrKindSyntax,
			Message:  ce.Message(),
			Filename: filename,
			Line:     line,
			Column:   col,
			Cause:    ce,
		}
	}
	return &EvalError{
		Kind:     ErrKindSyntax,
		Message:  err.Error(),
		Filename: filename,
		Line:     1,
		Column:   1,
		Cause:    err,
	}
}
