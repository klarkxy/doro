package moengine

import (
	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/compiler"
	"github.com/MoeForge/moejs/syntax"
)

// rebaseCommonJSBytecode shifts line-1 column offsets and function source slices
// in a compiled CommonJS bytecode template so stack traces, Error.stack, and
// Function.prototype.toString point back to the user's original module source
// without exposing the CommonJS wrapper prefix.
// Must run before the *bytecode.Function is handed to any Realm.
func rebaseCommonJSBytecode(root *bytecode.Function, filename, source string) {
	if root == nil {
		return
	}
	headerLen := len(cjsWrapperHeader)
	headerCol := int32(headerLen)
	sourceEnd := headerLen + len(source)

	var visit func(fn *bytecode.Function)
	visit = func(fn *bytecode.Function) {
		if fn == nil {
			return
		}
		for i := range fn.LineTable {
			if fn.LineTable[i].Line == 1 && fn.LineTable[i].Col > 0 {
				col := fn.LineTable[i].Col - headerCol
				if col < 1 {
					col = 1
				}
				fn.LineTable[i].Col = col
			}
		}
		if fn.Source != nil {
			if fn.Source.Start >= headerLen && fn.Source.End <= sourceEnd {
				fn.Source = &bytecode.SourceInfo{
					Name:  filename,
					Src:   source,
					Start: fn.Source.Start - headerLen,
					End:   fn.Source.End - headerLen,
				}
			} else {
				fn.Source = &bytecode.SourceInfo{
					Name:  filename,
					Src:   source,
					Start: 0,
					End:   len(source),
				}
			}
		}
		for _, child := range fn.Children {
			visit(child)
		}
	}
	visit(root)
}

func mapCJSSyntaxError(filename string, lineCount int, err error) *EvalError {
	line, col := 1, 1
	msg := err.Error()
	switch se := err.(type) {
	case *syntax.Error:
		line, col, msg = se.Line, se.Col, se.Message()
	case *compiler.Error:
		line, col, msg = se.Line, se.Col, se.Message()
	case *moejs.SyntaxError:
		line, col, msg = se.Line, se.Column, se.Message
	}
	if line == 1 && col > 0 {
		col -= len(cjsWrapperHeader)
		if col < 1 {
			col = 1
		}
	}
	if line < 1 {
		line = 1
	}
	if lineCount > 0 && line > lineCount {
		line = lineCount
	}
	return &EvalError{
		Kind:     ErrKindSyntax,
		Message:  msg,
		Filename: filename,
		Line:     line,
		Column:   col,
		Cause:    err,
	}
}

// wrapCommonJSWithAwaitGuard wraps the validated CommonJS wrapper function in
// an outer arrow factory `(<doro:await>) => (function(exports, require, module, __filename, __dirname) { ... })`
// and routes every `await` and `for await` inside the module body through the
// await guard parameter. Because the CommonJS function itself keeps its exact
// 5 formal parameters, `arguments.length === 5 && this === exports` holds even
// in strict mode, and because `arrowScope` is not in `fnLit.Scope.Parent`, even
// a sloppy `with (proxy)` block inside the module cannot intercept `<doro:await>`.
func wrapCommonJSWithAwaitGuard(parsed *syntax.Script, exprStmt *syntax.ExprStmt, fnLit *syntax.Function) {
	guardBinding := &syntax.Binding{
		Name:     awaitGuardName,
		Kind:     syntax.BindParam,
		Captured: true,
	}
	arrowScope := &syntax.Scope{
		Kind:     syntax.ScopeFunction,
		Parent:   parsed.Scope,
		Bindings: []*syntax.Binding{guardBinding},
	}
	guardBinding.Scope = arrowScope

	anchor := syntax.Span{Pos: fnLit.Pos, End: fnLit.Pos}
	guardParam := &syntax.Ident{
		Span:    anchor,
		Name:    awaitGuardName,
		Binding: guardBinding,
	}
	arrow := &syntax.Function{
		Span:            fnLit.Span,
		Params:          []syntax.Pattern{guardParam},
		ExprBody:        fnLit,
		Kind:            syntax.FuncArrow,
		IsArrow:         true,
		Scope:           arrowScope,
		ParamCount:      1,
		Length:          1,
		HasSimpleParams: true,
	}
	arrowScope.Func = arrow
	arrowScope.Node = arrow

	rewriteCJSStmtAwaits(fnLit.Body, guardBinding)
	exprStmt.X = arrow
}

func guardCJSAwait(e *syntax.AwaitExpr, guardBinding *syntax.Binding) syntax.Expr {
	pos, end := e.X.Range()
	span := syntax.Span{Pos: pos, End: end}
	guardRef := func() *syntax.Ident {
		return &syntax.Ident{Span: span, Name: awaitGuardName, Binding: guardBinding}
	}
	e.X = &syntax.CallExpr{
		Span:   span,
		Callee: guardRef(),
		Args: []syntax.Expr{
			e.X,
			&syntax.BoolLit{Span: span, Value: true},
		},
	}
	resumeCall := &syntax.CallExpr{
		Span: span,
		Callee: &syntax.MemberExpr{
			Span:   span,
			Object: guardRef(),
			Prop:   &syntax.Ident{Span: span, Name: "resume"},
		},
		Args: []syntax.Expr{e},
	}
	suspendAwait := &syntax.AwaitExpr{
		Span: e.Span,
		X: &syntax.CallExpr{
			Span:   span,
			Callee: guardRef(),
		},
	}
	return &syntax.CallExpr{
		Span: e.Span,
		Callee: &syntax.LogicalExpr{
			Span: e.Span,
			Op:   syntax.LogOr,
			X:    resumeCall,
			Y:    suspendAwait,
		},
	}
}

func rewriteCJSStmtAwaits(stmt syntax.Stmt, guardBinding *syntax.Binding) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *syntax.BlockStmt:
		if s == nil {
			return
		}
		for _, child := range s.Body {
			rewriteCJSStmtAwaits(child, guardBinding)
		}
	case *syntax.ExprStmt:
		if s == nil {
			return
		}
		s.X = rewriteCJSExprAwaits(s.X, guardBinding)
	case *syntax.ReturnStmt:
		if s == nil {
			return
		}
		s.Result = rewriteCJSExprAwaits(s.Result, guardBinding)
	case *syntax.ThrowStmt:
		if s == nil {
			return
		}
		s.X = rewriteCJSExprAwaits(s.X, guardBinding)
	case *syntax.VarDecl:
		if s == nil {
			return
		}
		for _, d := range s.Decls {
			rewriteCJSPatternAwaits(d.Target, guardBinding)
			d.Init = rewriteCJSExprAwaits(d.Init, guardBinding)
		}
	case *syntax.FuncDecl:
		if s == nil {
			return
		}
		rewriteCJSFuncAwaits(s.Func, guardBinding)
	case *syntax.ClassDecl:
		if s == nil {
			return
		}
		rewriteCJSClassAwaits(s.Class, guardBinding)
	case *syntax.IfStmt:
		if s == nil {
			return
		}
		s.Cond = rewriteCJSExprAwaits(s.Cond, guardBinding)
		rewriteCJSStmtAwaits(s.Then, guardBinding)
		rewriteCJSStmtAwaits(s.Else, guardBinding)
	case *syntax.ForStmt:
		if s == nil {
			return
		}
		switch init := s.Init.(type) {
		case syntax.Stmt:
			rewriteCJSStmtAwaits(init, guardBinding)
		case syntax.Expr:
			s.Init = rewriteCJSExprAwaits(init, guardBinding)
		}
		s.Cond = rewriteCJSExprAwaits(s.Cond, guardBinding)
		s.Update = rewriteCJSExprAwaits(s.Update, guardBinding)
		rewriteCJSStmtAwaits(s.Body, guardBinding)
	case *syntax.ForInOfStmt:
		if s == nil {
			return
		}
		switch left := s.Left.(type) {
		case syntax.Stmt:
			rewriteCJSStmtAwaits(left, guardBinding)
		case syntax.Pattern:
			rewriteCJSPatternAwaits(left, guardBinding)
		}
		s.Right = rewriteCJSExprAwaits(s.Right, guardBinding)
		if s.Await && s.Right != nil {
			pos, end := s.Right.Range()
			span := syntax.Span{Pos: pos, End: end}
			s.Right = &syntax.CallExpr{
				Span: span,
				Callee: &syntax.MemberExpr{
					Span:   span,
					Object: &syntax.Ident{Span: span, Name: awaitGuardName, Binding: guardBinding},
					Prop:   &syntax.Ident{Span: span, Name: "iter"},
				},
				Args: []syntax.Expr{s.Right},
			}
		}
		rewriteCJSStmtAwaits(s.Body, guardBinding)
	case *syntax.WhileStmt:
		if s == nil {
			return
		}
		s.Cond = rewriteCJSExprAwaits(s.Cond, guardBinding)
		rewriteCJSStmtAwaits(s.Body, guardBinding)
	case *syntax.DoWhileStmt:
		if s == nil {
			return
		}
		rewriteCJSStmtAwaits(s.Body, guardBinding)
		s.Cond = rewriteCJSExprAwaits(s.Cond, guardBinding)
	case *syntax.SwitchStmt:
		if s == nil {
			return
		}
		s.Disc = rewriteCJSExprAwaits(s.Disc, guardBinding)
		for _, c := range s.Cases {
			c.Test = rewriteCJSExprAwaits(c.Test, guardBinding)
			for _, child := range c.Body {
				rewriteCJSStmtAwaits(child, guardBinding)
			}
		}
	case *syntax.TryStmt:
		if s == nil {
			return
		}
		if s.Block != nil {
			rewriteCJSStmtAwaits(s.Block, guardBinding)
		}
		rewriteCJSPatternAwaits(s.Param, guardBinding)
		if s.Handler != nil {
			rewriteCJSStmtAwaits(s.Handler, guardBinding)
		}
		if s.Finalizer != nil {
			rewriteCJSStmtAwaits(s.Finalizer, guardBinding)
		}
	case *syntax.WithStmt:
		if s == nil {
			return
		}
		s.Object = rewriteCJSExprAwaits(s.Object, guardBinding)
		rewriteCJSStmtAwaits(s.Body, guardBinding)
	case *syntax.LabeledStmt:
		if s == nil {
			return
		}
		rewriteCJSStmtAwaits(s.Body, guardBinding)
	}
}

func rewriteCJSFuncAwaits(fn *syntax.Function, guardBinding *syntax.Binding) {
	if fn == nil {
		return
	}
	for _, p := range fn.Params {
		rewriteCJSPatternAwaits(p, guardBinding)
	}
	rewriteCJSPatternAwaits(fn.Rest, guardBinding)
	if fn.Body != nil {
		rewriteCJSStmtAwaits(fn.Body, guardBinding)
	}
	fn.ExprBody = rewriteCJSExprAwaits(fn.ExprBody, guardBinding)
}

func rewriteCJSClassAwaits(cls *syntax.Class, guardBinding *syntax.Binding) {
	if cls == nil {
		return
	}
	cls.Super = rewriteCJSExprAwaits(cls.Super, guardBinding)
	for _, m := range cls.Members {
		if m.Computed {
			m.Key = rewriteCJSExprAwaits(m.Key, guardBinding)
		}
		m.Value = rewriteCJSExprAwaits(m.Value, guardBinding)
		if m.Body != nil {
			rewriteCJSStmtAwaits(m.Body, guardBinding)
		}
	}
}

func rewriteCJSPatternAwaits(pat syntax.Pattern, guardBinding *syntax.Binding) {
	if pat == nil {
		return
	}
	switch p := pat.(type) {
	case *syntax.ObjectPattern:
		for _, prop := range p.Props {
			if prop.Computed {
				prop.Key = rewriteCJSExprAwaits(prop.Key, guardBinding)
			}
			rewriteCJSPatternAwaits(prop.Value, guardBinding)
		}
		rewriteCJSPatternAwaits(p.Rest, guardBinding)
	case *syntax.ArrayPattern:
		for _, el := range p.Elems {
			rewriteCJSPatternAwaits(el, guardBinding)
		}
		rewriteCJSPatternAwaits(p.Rest, guardBinding)
	case *syntax.AssignPattern:
		rewriteCJSPatternAwaits(p.Target, guardBinding)
		p.Default = rewriteCJSExprAwaits(p.Default, guardBinding)
	case *syntax.MemberExpr:
		p.Object = rewriteCJSExprAwaits(p.Object, guardBinding)
		if p.Computed {
			p.Prop = rewriteCJSExprAwaits(p.Prop, guardBinding)
		}
	case *syntax.CallExpr:
		p.Callee = rewriteCJSExprAwaits(p.Callee, guardBinding)
		for i, arg := range p.Args {
			p.Args[i] = rewriteCJSExprAwaits(arg, guardBinding)
		}
	}
}

func rewriteCJSExprAwaits(expr syntax.Expr, guardBinding *syntax.Binding) syntax.Expr {
	if expr == nil {
		return nil
	}
	switch e := expr.(type) {
	case *syntax.Function:
		rewriteCJSFuncAwaits(e, guardBinding)
	case *syntax.Class:
		rewriteCJSClassAwaits(e, guardBinding)
	case *syntax.AwaitExpr:
		e.X = rewriteCJSExprAwaits(e.X, guardBinding)
		return guardCJSAwait(e, guardBinding)
	case *syntax.YieldExpr:
		e.X = rewriteCJSExprAwaits(e.X, guardBinding)
	case *syntax.UnaryExpr:
		e.X = rewriteCJSExprAwaits(e.X, guardBinding)
	case *syntax.UpdateExpr:
		e.X = rewriteCJSExprAwaits(e.X, guardBinding)
	case *syntax.BinaryExpr:
		e.X = rewriteCJSExprAwaits(e.X, guardBinding)
		e.Y = rewriteCJSExprAwaits(e.Y, guardBinding)
	case *syntax.LogicalExpr:
		e.X = rewriteCJSExprAwaits(e.X, guardBinding)
		e.Y = rewriteCJSExprAwaits(e.Y, guardBinding)
	case *syntax.AssignExpr:
		rewriteCJSPatternAwaits(e.Target, guardBinding)
		e.Value = rewriteCJSExprAwaits(e.Value, guardBinding)
	case *syntax.CondExpr:
		e.Test = rewriteCJSExprAwaits(e.Test, guardBinding)
		e.Cons = rewriteCJSExprAwaits(e.Cons, guardBinding)
		e.Alt = rewriteCJSExprAwaits(e.Alt, guardBinding)
	case *syntax.SeqExpr:
		for i, item := range e.Exprs {
			e.Exprs[i] = rewriteCJSExprAwaits(item, guardBinding)
		}
	case *syntax.CallExpr:
		e.Callee = rewriteCJSExprAwaits(e.Callee, guardBinding)
		for i, arg := range e.Args {
			e.Args[i] = rewriteCJSExprAwaits(arg, guardBinding)
		}
	case *syntax.NewExpr:
		e.Callee = rewriteCJSExprAwaits(e.Callee, guardBinding)
		for i, arg := range e.Args {
			e.Args[i] = rewriteCJSExprAwaits(arg, guardBinding)
		}
	case *syntax.MemberExpr:
		e.Object = rewriteCJSExprAwaits(e.Object, guardBinding)
		if e.Computed {
			e.Prop = rewriteCJSExprAwaits(e.Prop, guardBinding)
		}
	case *syntax.OptChain:
		e.X = rewriteCJSExprAwaits(e.X, guardBinding)
	case *syntax.SpreadElem:
		e.X = rewriteCJSExprAwaits(e.X, guardBinding)
	case *syntax.ArrayLit:
		for i, item := range e.Elems {
			e.Elems[i] = rewriteCJSExprAwaits(item, guardBinding)
		}
	case *syntax.ObjectLit:
		for _, prop := range e.Props {
			if prop.Computed {
				prop.Key = rewriteCJSExprAwaits(prop.Key, guardBinding)
			}
			prop.Value = rewriteCJSExprAwaits(prop.Value, guardBinding)
		}
	case *syntax.TemplateLit:
		for i, item := range e.Exprs {
			e.Exprs[i] = rewriteCJSExprAwaits(item, guardBinding)
		}
	case *syntax.TaggedTemplate:
		e.Tag = rewriteCJSExprAwaits(e.Tag, guardBinding)
		if e.Quasi != nil {
			for i, item := range e.Quasi.Exprs {
				e.Quasi.Exprs[i] = rewriteCJSExprAwaits(item, guardBinding)
			}
		}
	case *syntax.ImportCall:
		e.Source = rewriteCJSExprAwaits(e.Source, guardBinding)
	}
	return expr
}
