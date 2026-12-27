package moengine

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/MoeForge/moejs"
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
	// Non-identifier global property installed on globalThis by NewRuntime for
	// sloppy `with` blocks that cannot resolve ordinary identifiers safely.
	awaitGuardName = "<doro:await>"

	turnDiscoverHint = `use help.search("") to browse this window or require.available() for module names`
	turnESMHint      = ` (hint: ESM import/export syntax is not supported. For imports use CommonJS require("..."). For turn results use return or a final expression. To find modules, ` + turnDiscoverHint + `)`
)

// RewrittenProgram holds the compiled MoeJS Script and metadata for line mapping.
type RewrittenProgram struct {
	Script    *moejs.Script
	Filename  string
	UserCode  string
	LineCount int
}

const (
	maxTurnCacheEntries   = 256
	maxTurnCacheCodeBytes = 64 * 1024
)

type turnCacheKey struct {
	filename string
	userCode string
}

var (
	turnCacheMu sync.RWMutex
	turnCache   = make(map[turnCacheKey]*RewrittenProgram)
)

// CompileTurn parses, validates, rewrites, and compiles one user submission.
// Syntax and early static errors are returned before any runtime execution occurs.
func CompileTurn(filename, userCode string) (*RewrittenProgram, error) {
	if filename == "" {
		filename = "<turn>"
	}
	cacheable := len(userCode) <= maxTurnCacheCodeBytes &&
		(filename == "turn-1.js" || filename == "<turn>" ||
			filename == "<bootstrap-1>" || filename == "<bootstrap-2>" ||
			filename == "<bootstrap-3>" || filename == "<bootstrap-4>")
	var key turnCacheKey
	if cacheable {
		key = turnCacheKey{filename: filename, userCode: userCode}
		turnCacheMu.RLock()
		if cached, ok := turnCache[key]; ok {
			turnCacheMu.RUnlock()
			return cached, nil
		}
		turnCacheMu.RUnlock()
	}

	userLineCount := countUserLines(userCode)
	wrapped := wrapperHeader + userCode + wrapperFooter

	parsed, err := syntax.ParseScript(filename, wrapped, syntax.Options{})
	if err != nil {
		ev := mapSyntaxErrorWithPrefix(filename, userLineCount, 0, err)
		if turnLooksLikeESM(userCode) {
			ev.Message += turnESMHint
		}
		return nil, ev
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

	rewritten := rewriteTopLevel(wrapped, fnLit)

	compiled, err := moejs.CompileScript(filename, rewritten)
	if err != nil {
		ev := mapSyntaxErrorWithPrefix(filename, userLineCount, 0, err)
		if turnLooksLikeESM(userCode) {
			ev.Message += turnESMHint
		}
		return nil, ev
	}

	res := &RewrittenProgram{
		Script:    compiled,
		Filename:  filename,
		UserCode:  userCode,
		LineCount: userLineCount,
	}
	if cacheable {
		turnCacheMu.Lock()
		if len(turnCache) >= maxTurnCacheEntries {
			clear(turnCache)
		}
		turnCache[key] = res
		turnCacheMu.Unlock()
	}
	return res, nil
}

// rewriteModuleAwaits rewrites every static await, for-await-of, and sloppy
// with block inside a parsed CommonJS module function body while preserving
// line numbers. It returns the rewritten function expression text and the
// collision-free guard/unwrap identifiers to bind around it.
func rewriteModuleAwaits(wrapped string, fnLit *syntax.Function) (rewrittenFn, guardIdent, unwrapIdent string) {
	rw := newTurnRewriter(wrapped)
	var edits []textEdit
	rw.collectStmtEdits(fnLit.Body, true, &edits)
	return applyEdits(wrapped, fnLit.Pos, fnLit.End, edits), rw.guardIdent, rw.unwrapIdent
}

// rewriteCJSModule validates a CommonJS module wrapped with cjsWrapperHeader /
// cjsWrapperFooter, rewrites await / for-await / with blocks, and compiles a
// factory `(guard) => (function(exports, require, module, __filename, __dirname) { ... })`
// so the inner module still observes exact 5-argument CommonJS semantics.
func rewriteCJSModule(filename, source string) (*moejs.Script, error) {
	lineCount := countUserLines(source)
	wrapped := cjsWrapperHeader + source + cjsWrapperFooter

	parsed, err := syntax.ParseScript(filename, wrapped, syntax.Options{})
	if err != nil {
		return nil, mapSyntaxErrorWithPrefix(filename, lineCount, len(cjsWrapperHeader), err)
	}
	if len(parsed.Body) != 1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (module wrapper boundary violation)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	exprStmt, ok := parsed.Body[0].(*syntax.ExprStmt)
	if !ok {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected module structure",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	fnLit, ok := exprStmt.X.(*syntax.Function)
	if !ok || fnLit.IsAsync || fnLit.IsGenerator || fnLit.IsArrow ||
		fnLit.Body == nil || len(fnLit.Params) != 5 || fnLit.Rest != nil ||
		fnLit.Body.Pos != len(cjsWrapperHeader)-2 || fnLit.Body.End != len(wrapped)-1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (module wrapper boundary mismatch)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}

	fnSrc, guardIdent, unwrapIdent := rewriteModuleAwaits(wrapped, fnLit)
	prefix := fmt.Sprintf("(%s)=>{const %s=f=>f();return (", guardIdent, unwrapIdent)
	factorySrc := prefix + fnSrc + ");}"
	compiled, err := moejs.CompileScript(filename, factorySrc)
	if err != nil {
		return nil, mapSyntaxErrorWithPrefix(filename, lineCount, len(prefix)+len(cjsWrapperHeader)-1, err)
	}
	return compiled, nil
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
	guardIdent     string
	unwrapIdent    string
	defIdent       string
	varIdent       string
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

func newTurnRewriter(src string) *turnRewriter {
	noResIdent := freshIdent(src, "__doro_nr")
	return &turnRewriter{
		src:            src,
		guardIdent:     freshIdent(src, "__doro_ag"),
		unwrapIdent:    freshIdent(src, "__doro_au"),
		defIdent:       freshIdent(src, "__doro_df"),
		varIdent:       freshIdent(src, "__doro_vr"),
		noResIdent:     noResIdent,
		rhsIdent:       freshIdent(src, "__doro_rhs"),
		hoistPrefix:    freshIdent(src, "__doro_hf"),
		withRetPrefix:  freshIdent(src, "__doro_wr"),
		bareReturnStmt: fmt.Sprintf("return %s;", noResIdent),
		varSeen:        make(map[string]struct{}),
	}
}

func freshIdent(src, base string) string {
	if !strings.Contains(src, base) {
		return base
	}
	for i := 0; ; i++ {
		cand := fmt.Sprintf("%s_%d", base, i)
		if !strings.Contains(src, cand) {
			return cand
		}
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

// guardAwaitText emits unwrapIdent(guardIdent.resume(await guardIdent(arg, true)) || await guardIdent()).
// Starting with an identifier (unwrapIdent) guarantees ASI never accidentally merges
// a line-leading rewritten await with the previous statement, while preserving exact
// native microtask ordering for ready values, falsy values, and `(await f)()` receivers.
func (rw *turnRewriter) guardAwaitText(argSrc string) string {
	return fmt.Sprintf(
		"%s(%s.resume(await %s(%s,true))||await %s())",
		rw.unwrapIdent, rw.guardIdent, rw.guardIdent, argSrc, rw.guardIdent,
	)
}

func rewriteTopLevel(wrapped string, fnLit *syntax.Function) string {
	rw := newTurnRewriter(wrapped)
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
							text: preserveNewlines(wrapped[stmtPos:stmtEnd], "return ("+exprSrc+");"),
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
	//    arguments[1..4] in sloppy mode.
	// 2. __doro_var("name") for every hoisted top-level and block-nested var.
	// 3. __doro_def("fn", __hN(), false) for every hoisted top-level function.
	var prologue strings.Builder
	if startIdx > 0 {
		prologue.WriteByte(';')
	}
	fmt.Fprintf(&prologue, "const %s=__doro_await,%s=f=>f(),%s=__doro_def,%s=__doro_var,%s=__doro_no_result;",
		rw.guardIdent, rw.unwrapIdent, rw.defIdent, rw.varIdent, rw.noResIdent)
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

	return applyEdits(wrapped, 0, len(wrapped), edits)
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
		return rw.guardAwaitText(call)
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
	if aw, ok := expr.(*syntax.AwaitExpr); ok {
		return rw.renderAwaitExpr(aw)
	}
	pos, end := expr.Range()
	var edits []textEdit
	rw.collectExprEdits(expr, &edits)
	return applyEdits(rw.src, pos, end, edits)
}

func (rw *turnRewriter) renderAwaitExpr(aw *syntax.AwaitExpr) string {
	// The keyword `await` is always the 5 ASCII bytes at [aw.Pos, aw.Pos+5).
	// Slicing [aw.Pos+5, aw.End) preserves any outer parentheses (such as
	// `await (a, b)` or `await (x)`) and newlines around the operand.
	argStart := aw.Pos + len("await")
	var edits []textEdit
	rw.collectExprEdits(aw.X, &edits)
	argSrc := applyEdits(rw.src, argStart, aw.End, edits)
	return rw.guardAwaitText(argSrc)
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

func (rw *turnRewriter) collectClassEdits(cls *syntax.Class, edits *[]textEdit) {
	if cls == nil {
		return
	}
	if cls.Super != nil {
		rw.collectExprEdits(cls.Super, edits)
	}
	for _, m := range cls.Members {
		if m.Computed && m.Key != nil {
			rw.collectExprEdits(m.Key, edits)
		}
		if m.Value != nil {
			rw.collectExprEdits(m.Value, edits)
		}
		if m.Body != nil {
			rw.collectStmtEdits(m.Body, true, edits)
		}
	}
}

func (rw *turnRewriter) collectPatternEdits(pat syntax.Pattern, edits *[]textEdit) {
	if pat == nil {
		return
	}
	switch p := pat.(type) {
	case *syntax.Ident:
	case *syntax.MemberExpr:
		rw.collectExprEdits(p, edits)
	case *syntax.ArrayPattern:
		for _, el := range p.Elems {
			rw.collectPatternEdits(el, edits)
		}
		rw.collectPatternEdits(p.Rest, edits)
	case *syntax.ObjectPattern:
		for _, prop := range p.Props {
			if prop.Computed {
				rw.collectExprEdits(prop.Key, edits)
			}
			rw.collectPatternEdits(prop.Value, edits)
		}
		rw.collectPatternEdits(p.Rest, edits)
	case *syntax.AssignPattern:
		rw.collectPatternEdits(p.Target, edits)
		rw.collectExprEdits(p.Default, edits)
	}
}

func (rw *turnRewriter) collectExprEdits(expr syntax.Expr, edits *[]textEdit) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *syntax.AwaitExpr:
		*edits = append(*edits, textEdit{
			pos:  e.Pos,
			end:  e.End,
			text: rw.renderAwaitExpr(e),
			seq:  rw.nextSeq(),
		})
	case *syntax.Function:
		rw.collectFuncBodyEdits(e, edits)
	case *syntax.Class:
		rw.collectClassEdits(e, edits)
	case *syntax.UnaryExpr:
		rw.collectExprEdits(e.X, edits)
	case *syntax.UpdateExpr:
		rw.collectExprEdits(e.X, edits)
	case *syntax.BinaryExpr:
		rw.collectExprEdits(e.X, edits)
		rw.collectExprEdits(e.Y, edits)
	case *syntax.LogicalExpr:
		rw.collectExprEdits(e.X, edits)
		rw.collectExprEdits(e.Y, edits)
	case *syntax.AssignExpr:
		rw.collectPatternEdits(e.Target, edits)
		rw.collectExprEdits(e.Value, edits)
	case *syntax.CondExpr:
		rw.collectExprEdits(e.Test, edits)
		rw.collectExprEdits(e.Cons, edits)
		rw.collectExprEdits(e.Alt, edits)
	case *syntax.SeqExpr:
		for _, x := range e.Exprs {
			rw.collectExprEdits(x, edits)
		}
	case *syntax.CallExpr:
		rw.collectExprEdits(e.Callee, edits)
		for _, a := range e.Args {
			rw.collectExprEdits(a, edits)
		}
	case *syntax.NewExpr:
		rw.collectExprEdits(e.Callee, edits)
		for _, a := range e.Args {
			rw.collectExprEdits(a, edits)
		}
	case *syntax.MemberExpr:
		rw.collectExprEdits(e.Object, edits)
		if e.Computed {
			rw.collectExprEdits(e.Prop, edits)
		}
	case *syntax.OptChain:
		rw.collectExprEdits(e.X, edits)
	case *syntax.SpreadElem:
		rw.collectExprEdits(e.X, edits)
	case *syntax.YieldExpr:
		rw.collectExprEdits(e.X, edits)
	case *syntax.ArrayLit:
		for _, el := range e.Elems {
			rw.collectExprEdits(el, edits)
		}
	case *syntax.ObjectLit:
		for _, prop := range e.Props {
			if prop.Computed && prop.Key != nil {
				rw.collectExprEdits(prop.Key, edits)
			}
			rw.collectExprEdits(prop.Value, edits)
		}
	case *syntax.TemplateLit:
		for _, x := range e.Exprs {
			rw.collectExprEdits(x, edits)
		}
	case *syntax.TaggedTemplate:
		rw.collectExprEdits(e.Tag, edits)
		if e.Quasi != nil {
			rw.collectExprEdits(e.Quasi, edits)
		}
	case *syntax.ImportCall:
		rw.collectExprEdits(e.Source, edits)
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
			if s.Of && s.Await {
				rightSrc := rw.renderExpr(s.Right)
				if _, isSeq := s.Right.(*syntax.SeqExpr); isSeq {
					rightSrc = "(" + rightSrc + ")"
				}
				*edits = append(*edits, textEdit{
					pos:  rightPos,
					end:  rightEnd,
					text: fmt.Sprintf("%s.iter(%s)", rw.guardIdent, rightSrc),
					seq:  rw.nextSeq(),
				})
			} else if annexBInit != nil {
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
			if containsAwaitOrForAwait(s.Body) {
				bodySrc = wrapWithAwaitGuard(bodySrc, rw.guardIdent, rw.unwrapIdent)
			}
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
		if canWrapWithBody(s.Body) && containsAwaitOrForAwait(s.Body) {
			bodyPos, bodyEnd := s.Body.Range()
			bodySrc := rw.renderStmt(s.Body, inNestedFunc)
			*edits = append(*edits, textEdit{
				pos:  bodyPos,
				end:  bodyEnd,
				text: wrapWithAwaitGuard(bodySrc, rw.guardIdent, rw.unwrapIdent),
				seq:  rw.nextSeq(),
			})
			return
		}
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
				for i+1 < limit && !(src[i] == '*' && src[i+1] == '/') {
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

func mapSyntaxError(filename string, userLineCount int, err error) *EvalError {
	return mapSyntaxErrorWithPrefix(filename, userLineCount, 0, err)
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
	return &EvalError{
		Kind:     ErrKindSyntax,
		Message:  err.Error(),
		Filename: filename,
		Line:     1,
		Column:   1,
		Cause:    err,
	}
}

// turnLooksLikeESM performs a lightweight lexical scan skipping comments, strings,
// templates, and regex literals while tracking ASI statement boundaries and member
// access (obj.import) to detect ECMAScript import/export statements, import.meta,
// or dynamic import().
func turnLooksLikeESM(source string) bool {
	n := len(source)
	i := 0
	isIdentChar := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
	}
	skipWSAndComments := func(pos int) int {
		for pos < n {
			c := source[pos]
			if c == ' ' || c == '\t' {
				pos++
				continue
			}
			if step, ok := lineTerminatorAt(source, pos); ok {
				pos += step
				continue
			}
			if c == '/' && pos+1 < n {
				if source[pos+1] == '/' {
					pos += 2
					for pos < n {
						if _, nl := lineTerminatorAt(source, pos); nl {
							break
						}
						pos++
					}
					continue
				}
				if source[pos+1] == '*' {
					pos += 2
					for pos+1 < n && !(source[pos] == '*' && source[pos+1] == '/') {
						pos++
					}
					if pos+1 < n {
						pos += 2
					} else {
						pos = n
					}
					continue
				}
			}
			break
		}
		return pos
	}

	atStmtStart := true
	prevWasDot := false
	regexAllowed := true
	parenDepth := 0

	for i < n {
		c := source[i]
		if step, ok := lineTerminatorAt(source, i); ok {
			if parenDepth == 0 {
				atStmtStart = true
			}
			i += step
			continue
		}
		if c == ' ' || c == '\t' {
			i++
			continue
		}
		if c == '/' {
			if i+1 < n && source[i+1] == '/' {
				i += 2
				for i < n {
					if _, nl := lineTerminatorAt(source, i); nl {
						break
					}
					i++
				}
				continue
			}
			if i+1 < n && source[i+1] == '*' {
				i += 2
				for i+1 < n && !(source[i] == '*' && source[i+1] == '/') {
					if step, nl := lineTerminatorAt(source, i); nl {
						if parenDepth == 0 {
							atStmtStart = true
						}
						i += step
						continue
					}
					i++
				}
				if i+1 < n {
					i += 2
				} else {
					i = n
				}
				continue
			}
			if regexAllowed {
				i++
				inClass := false
				for i < n {
					if _, nl := lineTerminatorAt(source, i); nl {
						break
					}
					ch := source[i]
					if ch == '\\' {
						i += 2
						continue
					}
					if ch == '[' {
						inClass = true
						i++
						continue
					}
					if ch == ']' && inClass {
						inClass = false
						i++
						continue
					}
					if ch == '/' && !inClass {
						i++
						for i < n && isIdentChar(source[i]) {
							i++
						}
						break
					}
					i++
				}
				atStmtStart = false
				prevWasDot = false
				regexAllowed = false
				continue
			}
			atStmtStart = false
			prevWasDot = false
			regexAllowed = true
			i++
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			quote := c
			i++
			for i < n {
				if source[i] == '\\' {
					i += 2
					continue
				}
				if source[i] == quote {
					i++
					break
				}
				i++
			}
			atStmtStart = false
			prevWasDot = false
			regexAllowed = false
			continue
		}
		if c == ';' || c == '{' || c == '}' {
			atStmtStart = true
			prevWasDot = false
			regexAllowed = true
			i++
			continue
		}
		if c == '(' {
			parenDepth++
			atStmtStart = false
			prevWasDot = false
			regexAllowed = true
			i++
			continue
		}
		if c == ')' {
			if parenDepth > 0 {
				parenDepth--
			}
			atStmtStart = false
			prevWasDot = false
			regexAllowed = false
			i++
			continue
		}
		if c == '.' {
			if i+2 < n && source[i+1] == '.' && source[i+2] == '.' {
				atStmtStart = false
				prevWasDot = false
				regexAllowed = true
				i += 3
				continue
			}
			atStmtStart = false
			prevWasDot = true
			regexAllowed = false
			i++
			continue
		}
		if isIdentChar(c) {
			start := i
			for i < n && isIdentChar(source[i]) {
				i++
			}
			word := source[start:i]
			next := skipWSAndComments(i)
			if !prevWasDot {
				if word == "import" && next < n {
					nc := source[next]
					if nc == '(' || nc == '.' {
						return true
					}
					if atStmtStart && (nc == '{' || nc == '*' || nc == '"' || nc == '\'' || isIdentChar(nc)) {
						return true
					}
				}
				if word == "export" && atStmtStart && next < n {
					nc := source[next]
					if nc == '{' || nc == '*' || isIdentChar(nc) {
						return true
					}
				}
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
		switch c {
		case ']', '+', '-':
			regexAllowed = (c != ']')
		case '[', ',', ':', '=', '!', '?', '&', '|', '^', '~', '*', '%', '<', '>':
			regexAllowed = true
		default:
			regexAllowed = false
		}
		i++
	}
	return false
}
