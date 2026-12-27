package engine

import (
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
	if !strings.Contains(src, "await") && !strings.Contains(src, "eval") {
		return src
	}
	parsed, err := syntax.ParseScript("<eval>", src, syntax.Options{})
	if err != nil {
		return src
	}
	rw := &evalRewriter{
		src:        src,
		guardIdent: freshIdent(src, "__doro_eg"),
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

type evalRewriter struct {
	src        string
	guardIdent string
	inAsync    bool
	inWith     bool
	withGuard  bool
	editSeq    int
}

func (rw *evalRewriter) nextSeq() int {
	rw.editSeq++
	return rw.editSeq
}

func (rw *evalRewriter) guardRef() string {
	if rw.withGuard {
		return rw.guardIdent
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
	defer func() { rw.inAsync = prevAsync }()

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
			prevAsync := rw.inAsync
			rw.inAsync = false
			rw.collectStmtEdits(m.Body, edits)
			rw.inAsync = prevAsync
		}
	}
}

func (rw *evalRewriter) collectPatternEdits(pat syntax.Pattern, edits *[]textEdit) {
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

func (rw *evalRewriter) collectExprEdits(expr syntax.Expr, edits *[]textEdit) {
	if expr == nil {
		return
	}
	switch e := expr.(type) {
	case *syntax.AwaitExpr:
		if isAlreadyGuardedAwait(e) {
			return
		}
		*edits = append(*edits, textEdit{
			pos:  e.Pos,
			end:  e.End,
			text: rw.renderAwaitExpr(e),
			seq:  rw.nextSeq(),
		})
	case *syntax.Function:
		rw.collectFuncEdits(e, edits)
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
		if !rw.inWith && isDirectEvalCall(e) {
			arg0Pos, arg0End := e.Args[0].Range()
			arg0Src := rw.renderRangeWithExpr(arg0Pos, arg0End, e.Args[0])
			*edits = append(*edits, textEdit{
				pos:  arg0Pos,
				end:  arg0End,
				text: fmt.Sprintf("%s.rewriteEval(eval,(%s))", rw.guardRef(), arg0Src),
				seq:  rw.nextSeq(),
			})
			for _, a := range e.Args[1:] {
				rw.collectExprEdits(a, edits)
			}
			return
		}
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
			if s.Of && s.Await {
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
	}
}
