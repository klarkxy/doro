package engine

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/MoeForge/moejs/syntax"
)

const evalGuardGlobalExpr = `globalThis["` + awaitGuardName + `"]`

// rewriteEvalSource parses a direct eval() source string with MoeJS's AST
// parser and rewrites `await`, `for await`, async `return` / async arrow
// expression bodies, and nested direct `eval(...)` calls to route through
// globalThis["<doro:await>"] (strictly isolated, zero bearer capability).
//
// Top-level statements, completion values, directive prologues, var/function
// hoisting, this, arguments, and line numbers are preserved untouched.
// Syntax errors return src unchanged so native eval throws the exact native
// SyntaxError.
func rewriteEvalSource(src string) string {
	return rewriteEvalSourceWithReferrer(src, "")
}

func rewriteEvalSourceWithReferrer(src, referrerID string) string {
	if !strings.Contains(src, "await") && !strings.Contains(src, "eval") && !strings.Contains(src, "import") {
		return src
	}
	parsed, err := syntax.ParseScript("<eval>", src, syntax.Options{})
	if err != nil {
		return src
	}
	avoid := collectASTIdentNames(parsed)
	rw := &evalRewriter{
		src:               src,
		referrerID:        referrerID,
		guardIdent:        freshIdentAvoiding(src, avoid, "__doro_eg"),
		importArgIdent:    freshIdentAvoiding(src, avoid, "__doro_is"),
		skipTopLevelAwait: false,
	}
	var edits []textEdit
	for _, stmt := range parsed.Body {
		rw.collectStmtEdits(stmt, &edits)
	}
	if len(edits) == 0 {
		return src
	}
	return applyEdits(src, 0, len(src), edits)
}

func moduleTopLevelBindsName(body []syntax.Stmt, target string) bool {
	checkDecl := func(stmt syntax.Stmt) bool {
		switch s := stmt.(type) {
		case *syntax.VarDecl:
			for _, d := range s.Decls {
				for _, id := range syntax.BoundNames(d.Target) {
					if id.Name == target {
						return true
					}
				}
			}
		case *syntax.FuncDecl:
			if s.Func != nil && s.Func.Name != nil && s.Func.Name.Name == target {
				return true
			}
		case *syntax.ClassDecl:
			if s.Class != nil && s.Class.Name != nil && s.Class.Name.Name == target {
				return true
			}
		case *syntax.ImportDecl:
			if s.Default != nil && s.Default.Name == target {
				return true
			}
			if s.Namespace != nil && s.Namespace.Name == target {
				return true
			}
			for _, sp := range s.Specs {
				if sp != nil && sp.Local != nil && sp.Local.Name == target {
					return true
				}
			}
		}
		return false
	}
	for _, stmt := range body {
		if checkDecl(stmt) {
			return true
		}
		if ed, ok := stmt.(*syntax.ExportDecl); ok && ed.Decl != nil && checkDecl(ed.Decl) {
			return true
		}
		if ed, ok := stmt.(*syntax.ExportDefault); ok {
			if st, ok := ed.Decl.(syntax.Stmt); ok && checkDecl(st) {
				return true
			}
		}
		// Hoisted `var` inside nested blocks (if/for/try/switch/labeled/etc.)
		// still creates a module-level binding that shadows globalThis.
		hoisted := false
		syntax.Inspect(stmt, func(n syntax.Node) bool {
			if hoisted || n == nil {
				return false
			}
			switch node := n.(type) {
			case *syntax.Function, *syntax.Class:
				return false
			case *syntax.VarDecl:
				if node.Kind == syntax.DeclVar {
					for _, d := range node.Decls {
						for _, id := range syntax.BoundNames(d.Target) {
							if id.Name == target {
								hoisted = true
								return false
							}
						}
					}
				}
			}
			return true
		})
		if hoisted {
			return true
		}
	}
	return false
}

// rewriteESMModuleSource rewrites `await`, `for await`, async `return` / async
// arrow expression bodies, dynamic `import(...)`, and direct `eval(...)` inside
// a native ES or TypeScript module so async functions preserve the calling
// turn's execution scope, HostFunc attribution, cooperative cancellation, and
// optional dynamic import preparation across microtask resumptions.
func rewriteESMModuleSource(filename, src string, isTS bool, ctx context.Context) string {
	if !strings.Contains(src, "await") && !strings.Contains(src, "async") && !strings.Contains(src, "eval") && !strings.Contains(src, "import") {
		return src
	}
	var stop func() error
	if ctx != nil {
		stop = ctx.Err
	}
	parsed, err := syntax.ParseModule(filename, src, syntax.Options{TypeScript: isTS, Stop: stop})
	if err != nil {
		return src
	}
	avoid := collectASTIdentNames(parsed)
	rw := &evalRewriter{
		src:               src,
		referrerID:        filename,
		guardIdent:        freshIdentAvoiding(src, avoid, "__doro_eg"),
		importArgIdent:    freshIdentAvoiding(src, avoid, "__doro_is"),
		guardFunc:         true,
		skipTopLevelAwait: true,
	}
	var edits []textEdit
	for _, stmt := range parsed.Body {
		rw.collectStmtEdits(stmt, &edits)
	}
	if len(edits) == 0 {
		return src
	}
	out := applyEdits(src, 0, len(src), edits)
	// Hoisted module-private helper avoids lexical `globalThis` shadowing in
	// function parameters, inner blocks, or module top-level declarations while
	// keeping lines 1..N untouched and preventing TDZ in circular ESM graphs.
	if moduleTopLevelBindsName(parsed.Body, "globalThis") {
		out += fmt.Sprintf("\n;function %s(){return (()=>{})[\"constructor\"](\"return this\")()[%s]}", rw.guardIdent, strconv.Quote(awaitGuardName))
	} else {
		out += fmt.Sprintf("\n;function %s(){return %s}", rw.guardIdent, evalGuardGlobalExpr)
	}
	return out
}

type evalRewriter struct {
	src               string
	referrerID        string
	guardIdent        string
	importArgIdent    string
	inAsync           bool
	funcDepth         int
	inWith            bool
	withGuard         bool
	guardFunc         bool
	skipTopLevelAwait bool
	editSeq           int
}

func (rw *evalRewriter) nextSeq() int {
	rw.editSeq++
	return rw.editSeq
}

func (rw *evalRewriter) guardRef() string {
	if rw.withGuard {
		return rw.guardIdent
	}
	if rw.guardFunc {
		return rw.guardIdent + "()"
	}
	return evalGuardGlobalExpr
}

func (rw *evalRewriter) guardAwaitText(argSrc string) string {
	g := rw.guardRef()
	return fmt.Sprintf(
		"%s.u(%s.resume(await %s(%s,true))||await %s())",
		g, g, g, argSrc, g,
	)
}

func isGeneratedAwaitGuardExpr(expr syntax.Expr) bool {
	switch c := expr.(type) {
	case *syntax.MemberExpr:
		if !c.Computed {
			return false
		}
		objIdent, ok := c.Object.(*syntax.Ident)
		if !ok || objIdent.Name != "globalThis" {
			return false
		}
		sl, ok := c.Prop.(*syntax.StringLit)
		return ok && sl.Value == awaitGuardName
	case *syntax.Ident:
		// Synthetic non-identifier binding name (cannot occur in user JS source).
		return c.Name == awaitGuardName
	}
	return false
}

func isAlreadyGuardedAwait(e *syntax.AwaitExpr) bool {
	call, ok := e.X.(*syntax.CallExpr)
	if !ok {
		return false
	}
	return isGeneratedAwaitGuardExpr(call.Callee)
}

func isDirectEvalCall(e *syntax.CallExpr) bool {
	if e == nil || len(e.Args) == 0 {
		return false
	}
	id, ok := e.Callee.(*syntax.Ident)
	if !ok || id.Name != "eval" {
		return false
	}
	for _, a := range e.Args {
		if _, isSpread := a.(*syntax.SpreadElem); isSpread {
			return false
		}
	}
	// Avoid double-wrapping only for our own generated <guard>.rewriteEval(eval, ...).
	if innerCall, ok := e.Args[0].(*syntax.CallExpr); ok {
		if mem, ok := innerCall.Callee.(*syntax.MemberExpr); ok && !mem.Computed {
			if prop, ok := mem.Prop.(*syntax.Ident); ok && prop.Name == "rewriteEval" && isGeneratedAwaitGuardExpr(mem.Object) {
				return false
			}
		}
	}
	return true
}

func evalContainsAwaitOrAsyncReturn(node syntax.Node, inAsync bool) bool {
	if node == nil {
		return false
	}
	found := false
	syntax.Inspect(node, func(n syntax.Node) bool {
		if found || n == nil {
			return false
		}
		switch s := n.(type) {
		case *syntax.AwaitExpr:
			if !isAlreadyGuardedAwait(s) {
				found = true
				return false
			}
		case *syntax.ForInOfStmt:
			if s.Of && s.Await {
				found = true
				return false
			}
		case *syntax.ReturnStmt:
			if inAsync && s.Result != nil {
				found = true
				return false
			}
		case *syntax.Function:
			if s.IsAsync && !s.IsGenerator {
				found = true
				return false
			}
		case *syntax.ImportCall:
			found = true
			return false
		}
		return true
	})
	return found
}

func (rw *evalRewriter) renderExpr(expr syntax.Expr) string {
	if expr == nil {
		return ""
	}
	if aw, ok := expr.(*syntax.AwaitExpr); ok && !isAlreadyGuardedAwait(aw) {
		return rw.renderAwaitExpr(aw)
	}
	pos, end := expr.Range()
	var edits []textEdit
	rw.collectExprEdits(expr, &edits)
	return applyEdits(rw.src, pos, end, edits)
}

func (rw *evalRewriter) renderRangeWithExpr(start, end int, expr syntax.Expr) string {
	var edits []textEdit
	rw.collectExprEdits(expr, &edits)
	return applyEdits(rw.src, start, end, edits)
}

func (rw *evalRewriter) renderAwaitExpr(aw *syntax.AwaitExpr) string {
	argStart := aw.Pos + len("await")
	var edits []textEdit
	rw.collectExprEdits(aw.X, &edits)
	argSrc := applyEdits(rw.src, argStart, aw.End, edits)
	return rw.guardAwaitText(argSrc)
}

func (rw *evalRewriter) collectFuncEdits(fn *syntax.Function, edits *[]textEdit) {
	if fn == nil {
		return
	}
	prevAsync := rw.inAsync
	rw.inAsync = fn.IsAsync && !fn.IsGenerator
	rw.funcDepth++
	defer func() {
		rw.inAsync = prevAsync
		rw.funcDepth--
	}()

	for _, p := range fn.Params {
		rw.collectPatternEdits(p, edits)
	}
	if fn.Rest != nil {
		rw.collectPatternEdits(fn.Rest, edits)
	}
	if fn.Body != nil {
		rw.collectStmtEdits(fn.Body, edits)
	}
	if fn.ExprBody != nil {
		if rw.inAsync {
			pos, end := fn.ExprBody.Range()
			exprSrc := rw.renderRangeWithExpr(pos, end, fn.ExprBody)
			*edits = append(*edits, textEdit{
				pos:  pos,
				end:  end,
				text: fmt.Sprintf("%s.ret((%s))", rw.guardRef(), exprSrc),
				seq:  rw.nextSeq(),
			})
		} else {
			rw.collectExprEdits(fn.ExprBody, edits)
		}
	}
}

func (rw *evalRewriter) collectClassEdits(cls *syntax.Class, edits *[]textEdit) {
	walkClassEdits(rw, cls, edits)
}

func (rw *evalRewriter) collectPatternEdits(pat syntax.Pattern, edits *[]textEdit) {
	walkPatternEdits(rw, pat, edits)
}

func (rw *evalRewriter) collectExprEdits(expr syntax.Expr, edits *[]textEdit) {
	walkExprEdits(rw, expr, edits)
}

func (rw *evalRewriter) collectClassMemberBodyEdits(body syntax.Stmt, edits *[]textEdit) {
	prevAsync := rw.inAsync
	rw.inAsync = false
	rw.funcDepth++
	rw.collectStmtEdits(body, edits)
	rw.funcDepth--
	rw.inAsync = prevAsync
}

func (rw *evalRewriter) collectAwaitExprEdits(expr *syntax.AwaitExpr, edits *[]textEdit) {
	if isAlreadyGuardedAwait(expr) {
		return
	}
	if rw.skipTopLevelAwait && rw.funcDepth == 0 {
		rw.collectExprEdits(expr.X, edits)
		return
	}
	*edits = append(*edits, textEdit{
		pos:  expr.Pos,
		end:  expr.End,
		text: rw.renderAwaitExpr(expr),
		seq:  rw.nextSeq(),
	})
}

func (rw *evalRewriter) collectFunctionEdits(fn *syntax.Function, edits *[]textEdit) {
	rw.collectFuncEdits(fn, edits)
}

func (rw *evalRewriter) collectCallExprEdits(call *syntax.CallExpr, edits *[]textEdit) {
	if !rw.inWith && isDirectEvalCall(call) {
		arg0Pos, arg0End := call.Args[0].Range()
		arg0Src := rw.renderRangeWithExpr(arg0Pos, arg0End, call.Args[0])
		*edits = append(*edits, textEdit{
			pos:  arg0Pos,
			end:  arg0End,
			text: fmt.Sprintf("%s.rewriteEval(eval,(%s),%s)", rw.guardRef(), arg0Src, strconv.Quote(rw.referrerID)),
			seq:  rw.nextSeq(),
		})
		for _, a := range call.Args[1:] {
			walkExprEdits(rw, a, edits)
		}
		return
	}
	walkExprEdits(rw, call.Callee, edits)
	for _, a := range call.Args {
		walkExprEdits(rw, a, edits)
	}
}

func extractLineBreaks(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if step, ok := lineTerminatorAt(s, i); ok {
			b.WriteString(s[i : i+step])
			i += step
			continue
		}
		i++
	}
	return b.String()
}

func (rw *evalRewriter) collectImportCallEdits(imp *syntax.ImportCall, edits *[]textEdit) {
	if imp == nil || imp.Source == nil {
		return
	}
	srcPos, srcEnd := imp.Source.Range()
	srcText := rw.renderRangeWithExpr(srcPos, srcEnd, imp.Source)
	leadingNL := extractLineBreaks(rw.src[imp.Pos:srcPos])
	trailingNL := extractLineBreaks(rw.src[srcEnd:imp.End])
	*edits = append(*edits, textEdit{
		pos:  imp.Pos,
		end:  imp.End,
		text: fmt.Sprintf("%s.imp((%s%s%s),%s,%s=>import(%s))", rw.guardRef(), leadingNL, srcText, trailingNL, strconv.Quote(rw.referrerID), rw.importArgIdent, rw.importArgIdent),
		seq:  rw.nextSeq(),
	})
}

func (rw *evalRewriter) collectStmtEdits(stmt syntax.Stmt, edits *[]textEdit) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *syntax.BlockStmt:
		if s == nil {
			return
		}
		for _, child := range s.Body {
			rw.collectStmtEdits(child, edits)
		}
	case *syntax.ExprStmt:
		rw.collectExprEdits(s.X, edits)
	case *syntax.ReturnStmt:
		if rw.inAsync && s.Result != nil {
			resPos, resEnd := s.Result.Range()
			resSrc := rw.renderRangeWithExpr(resPos, resEnd, s.Result)
			*edits = append(*edits, textEdit{
				pos:  resPos,
				end:  resEnd,
				text: fmt.Sprintf("%s.ret((%s))", rw.guardRef(), resSrc),
				seq:  rw.nextSeq(),
			})
			return
		}
		rw.collectExprEdits(s.Result, edits)
	case *syntax.ThrowStmt:
		rw.collectExprEdits(s.X, edits)
	case *syntax.VarDecl:
		for _, d := range s.Decls {
			rw.collectPatternEdits(d.Target, edits)
			rw.collectExprEdits(d.Init, edits)
		}
	case *syntax.FuncDecl:
		rw.collectFuncEdits(s.Func, edits)
	case *syntax.ClassDecl:
		rw.collectClassEdits(s.Class, edits)
	case *syntax.IfStmt:
		rw.collectExprEdits(s.Cond, edits)
		rw.collectStmtEdits(s.Then, edits)
		rw.collectStmtEdits(s.Else, edits)
	case *syntax.ForStmt:
		switch init := s.Init.(type) {
		case syntax.Stmt:
			rw.collectStmtEdits(init, edits)
		case syntax.Expr:
			rw.collectExprEdits(init, edits)
		}
		rw.collectExprEdits(s.Cond, edits)
		rw.collectExprEdits(s.Update, edits)
		rw.collectStmtEdits(s.Body, edits)
	case *syntax.ForInOfStmt:
		switch left := s.Left.(type) {
		case syntax.Stmt:
			rw.collectStmtEdits(left, edits)
		case syntax.Pattern:
			rw.collectPatternEdits(left, edits)
		}
		if s.Right != nil {
			if s.Of && s.Await && (!rw.skipTopLevelAwait || rw.funcDepth > 0) {
				rightPos, rightEnd := s.Right.Range()
				rightSrc := rw.renderExpr(s.Right)
				if _, isSeq := s.Right.(*syntax.SeqExpr); isSeq {
					rightSrc = "(" + rightSrc + ")"
				}
				*edits = append(*edits, textEdit{
					pos:  rightPos,
					end:  rightEnd,
					text: fmt.Sprintf("%s.iter(%s)", rw.guardRef(), rightSrc),
					seq:  rw.nextSeq(),
				})
			} else {
				rw.collectExprEdits(s.Right, edits)
			}
		}
		rw.collectStmtEdits(s.Body, edits)
	case *syntax.WhileStmt:
		rw.collectExprEdits(s.Cond, edits)
		rw.collectStmtEdits(s.Body, edits)
	case *syntax.DoWhileStmt:
		rw.collectStmtEdits(s.Body, edits)
		rw.collectExprEdits(s.Cond, edits)
	case *syntax.SwitchStmt:
		rw.collectExprEdits(s.Disc, edits)
		for _, c := range s.Cases {
			rw.collectExprEdits(c.Test, edits)
			for _, child := range c.Body {
				rw.collectStmtEdits(child, edits)
			}
		}
	case *syntax.TryStmt:
		if s.Block != nil {
			rw.collectStmtEdits(s.Block, edits)
		}
		rw.collectPatternEdits(s.Param, edits)
		if s.Handler != nil {
			rw.collectStmtEdits(s.Handler, edits)
		}
		if s.Finalizer != nil {
			rw.collectStmtEdits(s.Finalizer, edits)
		}
	case *syntax.WithStmt:
		rw.collectExprEdits(s.Object, edits)
		prevInWith, prevWithGuard := rw.inWith, rw.withGuard
		rw.inWith = true
		if canWrapWithBody(s.Body) && evalContainsAwaitOrAsyncReturn(s.Body, rw.inAsync) {
			rw.withGuard = true
			bodyPos, bodyEnd := s.Body.Range()
			var bodyEdits []textEdit
			rw.collectStmtEdits(s.Body, &bodyEdits)
			bodySrc := applyEdits(rw.src, bodyPos, bodyEnd, bodyEdits)
			*edits = append(*edits, textEdit{
				pos:  bodyPos,
				end:  bodyEnd,
				text: fmt.Sprintf("{const %s=(function(){return this})()[%s];%s}", rw.guardIdent, strconv.Quote(awaitGuardName), bodySrc),
				seq:  rw.nextSeq(),
			})
		} else {
			rw.collectStmtEdits(s.Body, edits)
		}
		rw.inWith, rw.withGuard = prevInWith, prevWithGuard
	case *syntax.LabeledStmt:
		rw.collectStmtEdits(s.Body, edits)
	case *syntax.ExportDecl:
		if s.Decl != nil {
			rw.collectStmtEdits(s.Decl, edits)
		}
	case *syntax.ExportDefault:
		switch d := s.Decl.(type) {
		case syntax.Stmt:
			rw.collectStmtEdits(d, edits)
		case syntax.Expr:
			rw.collectExprEdits(d, edits)
		}
	}
}
