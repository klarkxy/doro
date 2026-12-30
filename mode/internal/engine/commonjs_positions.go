package engine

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

const awaitFrameName = "<doro:frame>"

// wrapCommonJSWithAwaitGuard wraps the validated CommonJS wrapper function in
// an outer arrow factory `(<doro:await>) => (function(exports, require, module, __filename, __dirname) { ... })`
// and routes every `await`, `for await`, and async `return` inside the module
// body through the private await guard parameter. Because the CommonJS function
// itself keeps its exact 5 formal parameters, `arguments.length === 5 && this === exports`
// holds even in strict mode, and because `arrowScope` is not in `fnLit.Scope.Parent`,
// even a sloppy `with (proxy)` block or direct `eval` cannot intercept or read
// `<doro:await>` or `<doro:frame>`.
func wrapCommonJSWithAwaitGuard(parsed *syntax.Script, exprStmt *syntax.ExprStmt, fnLit *syntax.Function, filename string) {
	wrapASTWithAwaitGuard(parsed, exprStmt, fnLit, "", syntax.Span{}, filename)
}

// wrapASTWithAwaitGuard is the shared AST await-guard, dynamic import hook,
// and synchronous async slice-framing pass used by both CompileTurn and
// compileCJSModule. When impGuardIdent is non-empty (interactive turns with
// hoisted static imports), ONLY placeholder identifiers strictly inside the
// generated import prologue byte span impSpan are rebound to `<doro:await>` so
// user code (including Unicode-escaped spellings like `__doro_\u0069g`) can
// never bind to or retrieve the private guard.
func wrapASTWithAwaitGuard(parsed *syntax.Script, exprStmt *syntax.ExprStmt, fnLit *syntax.Function, impGuardIdent string, impSpan syntax.Span, referrerID string) {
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

	rewriteASTFuncAwaits(fnLit, guardBinding, false, impSpan, referrerID)
	if impGuardIdent != "" && impSpan.End > impSpan.Pos {
		rebindASTPlaceholderIdent(fnLit, impGuardIdent, impSpan, guardBinding)
	}
	exprStmt.X = arrow
}

func wrapASTImportCall(e *syntax.ImportCall, guardBinding *syntax.Binding, referrerID string) syntax.Expr {
	span := e.Span
	sBinding := &syntax.Binding{
		Name: "<doro:spec>",
		Kind: syntax.BindParam,
	}
	arrowScope := &syntax.Scope{
		Kind:     syntax.ScopeFunction,
		Parent:   guardBinding.Scope,
		Bindings: []*syntax.Binding{sBinding},
	}
	sBinding.Scope = arrowScope
	param := &syntax.Ident{
		Span:    span,
		Name:    "<doro:spec>",
		Binding: sBinding,
	}
	innerImport := &syntax.ImportCall{
		Span:   span,
		Source: &syntax.Ident{Span: span, Name: "<doro:spec>", Binding: sBinding},
	}
	arrow := &syntax.Function{
		Span:            span,
		Params:          []syntax.Pattern{param},
		ExprBody:        innerImport,
		Kind:            syntax.FuncArrow,
		IsArrow:         true,
		Scope:           arrowScope,
		ParamCount:      1,
		Length:          1,
		HasSimpleParams: true,
	}
	arrowScope.Func = arrow
	arrowScope.Node = arrow
	return &syntax.CallExpr{
		Span: span,
		Callee: &syntax.MemberExpr{
			Span:   span,
			Object: &syntax.Ident{Span: span, Name: awaitGuardName, Binding: guardBinding},
			Prop:   &syntax.Ident{Span: span, Name: "imp"},
		},
		Args: []syntax.Expr{
			e.Source,
			&syntax.StringLit{Span: span, Value: referrerID},
			arrow,
		},
	}
}

// rebindASTPlaceholderIdent replaces ONLY free placeholder *syntax.Ident nodes
// strictly within the generated hoisted-import prologue span [impSpan.Pos, impSpan.End]
// with a direct reference to the private outer guardBinding. User code sits
// outside impSpan and is never rebound regardless of spelling or Unicode escapes.
func rebindASTPlaceholderIdent(root syntax.Node, name string, impSpan syntax.Span, guardBinding *syntax.Binding) {
	if root == nil || name == "" || guardBinding == nil || impSpan.End <= impSpan.Pos {
		return
	}
	syntax.Inspect(root, func(n syntax.Node) bool {
		if id, ok := n.(*syntax.Ident); ok && id.Name == name && id.Binding == nil &&
			id.Pos >= impSpan.Pos && id.End <= impSpan.End {
			id.Name = awaitGuardName
			id.Binding = guardBinding
		}
		return true
	})
}

func wrapASTAwaitRet(expr syntax.Expr, guardBinding *syntax.Binding) syntax.Expr {
	if expr == nil {
		return nil
	}
	pos, end := expr.Range()
	span := syntax.Span{Pos: pos, End: end}
	return &syntax.CallExpr{
		Span: span,
		Callee: &syntax.MemberExpr{
			Span:   span,
			Object: &syntax.Ident{Span: span, Name: awaitGuardName, Binding: guardBinding},
			Prop:   &syntax.Ident{Span: span, Name: "ret"},
		},
		Args: []syntax.Expr{expr},
	}
}

func wrapStmtsWithAsyncSliceFrame(span syntax.Span, body []syntax.Stmt, guardBinding, frameBinding *syntax.Binding) *syntax.BlockStmt {
	anchor := syntax.Span{Pos: span.Pos, End: span.Pos}
	frameScope := &syntax.Scope{
		Kind:     syntax.ScopeBlock,
		Bindings: []*syntax.Binding{frameBinding},
	}
	frameBinding.Scope = frameScope

	enterDecl := &syntax.VarDecl{
		Span: anchor,
		Kind: syntax.DeclConst,
		Decls: []*syntax.Declarator{
			{
				Span:   anchor,
				Target: &syntax.Ident{Span: anchor, Name: awaitFrameName, Binding: frameBinding},
				Init: &syntax.CallExpr{
					Span: anchor,
					Callee: &syntax.MemberExpr{
						Span:   anchor,
						Object: &syntax.Ident{Span: anchor, Name: awaitGuardName, Binding: guardBinding},
						Prop:   &syntax.Ident{Span: anchor, Name: "enter"},
					},
				},
			},
		},
	}
	exitStmt := &syntax.ExprStmt{
		Span: anchor,
		X: &syntax.CallExpr{
			Span: anchor,
			Callee: &syntax.MemberExpr{
				Span:   anchor,
				Object: &syntax.Ident{Span: anchor, Name: awaitGuardName, Binding: guardBinding},
				Prop:   &syntax.Ident{Span: anchor, Name: "exit"},
			},
			Args: []syntax.Expr{
				&syntax.Ident{Span: anchor, Name: awaitFrameName, Binding: frameBinding},
			},
		},
	}
	tryStmt := &syntax.TryStmt{
		Span: span,
		Block: &syntax.BlockStmt{
			Span:  span,
			Scope: nil, // keep user bindings in fn.Scope / fn.Body.Scope untouched
			Body:  body,
		},
		Finalizer: &syntax.BlockStmt{
			Span:  anchor,
			Scope: nil,
			Body:  []syntax.Stmt{exitStmt},
		},
	}
	return &syntax.BlockStmt{
		Span:  span,
		Scope: frameScope,
		Body:  []syntax.Stmt{enterDecl, tryStmt},
	}
}

func guardASTAwait(e *syntax.AwaitExpr, guardBinding, frameBinding *syntax.Binding) syntax.Expr {
	pos, end := e.X.Range()
	span := syntax.Span{Pos: pos, End: end}
	guardRef := func() *syntax.Ident {
		return &syntax.Ident{Span: span, Name: awaitGuardName, Binding: guardBinding}
	}
	gateArgs := []syntax.Expr{
		e.X,
		&syntax.BoolLit{Span: span, Value: true},
	}
	resumeArgs := []syntax.Expr{e}
	if frameBinding != nil {
		gateArgs = append(gateArgs, &syntax.Ident{Span: span, Name: awaitFrameName, Binding: frameBinding})
		resumeArgs = append(resumeArgs, &syntax.Ident{Span: span, Name: awaitFrameName, Binding: frameBinding})
	}
	e.X = &syntax.CallExpr{
		Span:   span,
		Callee: guardRef(),
		Args:   gateArgs,
	}
	resumeCall := &syntax.CallExpr{
		Span: span,
		Callee: &syntax.MemberExpr{
			Span:   span,
			Object: guardRef(),
			Prop:   &syntax.Ident{Span: span, Name: "resume"},
		},
		Args: resumeArgs,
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

func rewriteASTStmtAwaits(stmt syntax.Stmt, guardBinding, frameBinding *syntax.Binding, inAsync, inWith bool, impSpan syntax.Span, referrerID string) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *syntax.BlockStmt:
		if s == nil {
			return
		}
		for _, child := range s.Body {
			rewriteASTStmtAwaits(child, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
		}
	case *syntax.ExprStmt:
		if s == nil {
			return
		}
		s.X = rewriteASTExprAwaits(s.X, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.ReturnStmt:
		if s == nil {
			return
		}
		s.Result = rewriteASTExprAwaits(s.Result, guardBinding, frameBinding, inWith, impSpan, referrerID)
		if inAsync && s.Result != nil {
			s.Result = wrapASTAwaitRet(s.Result, guardBinding)
		}
	case *syntax.ThrowStmt:
		if s == nil {
			return
		}
		s.X = rewriteASTExprAwaits(s.X, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.VarDecl:
		if s == nil {
			return
		}
		for _, d := range s.Decls {
			rewriteASTPatternAwaits(d.Target, guardBinding, frameBinding, inWith, impSpan, referrerID)
			d.Init = rewriteASTExprAwaits(d.Init, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
	case *syntax.FuncDecl:
		if s == nil {
			return
		}
		rewriteASTFuncAwaits(s.Func, guardBinding, inWith, impSpan, referrerID)
	case *syntax.ClassDecl:
		if s == nil {
			return
		}
		rewriteASTClassAwaits(s.Class, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.IfStmt:
		if s == nil {
			return
		}
		s.Cond = rewriteASTExprAwaits(s.Cond, guardBinding, frameBinding, inWith, impSpan, referrerID)
		rewriteASTStmtAwaits(s.Then, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
		rewriteASTStmtAwaits(s.Else, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
	case *syntax.ForStmt:
		if s == nil {
			return
		}
		switch init := s.Init.(type) {
		case syntax.Stmt:
			rewriteASTStmtAwaits(init, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
		case syntax.Expr:
			s.Init = rewriteASTExprAwaits(init, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
		s.Cond = rewriteASTExprAwaits(s.Cond, guardBinding, frameBinding, inWith, impSpan, referrerID)
		s.Update = rewriteASTExprAwaits(s.Update, guardBinding, frameBinding, inWith, impSpan, referrerID)
		rewriteASTStmtAwaits(s.Body, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
	case *syntax.ForInOfStmt:
		if s == nil {
			return
		}
		switch left := s.Left.(type) {
		case syntax.Stmt:
			rewriteASTStmtAwaits(left, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
		case syntax.Pattern:
			rewriteASTPatternAwaits(left, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
		s.Right = rewriteASTExprAwaits(s.Right, guardBinding, frameBinding, inWith, impSpan, referrerID)
		if s.Await && s.Right != nil {
			pos, end := s.Right.Range()
			span := syntax.Span{Pos: pos, End: end}
			iterArgs := []syntax.Expr{s.Right}
			if frameBinding != nil {
				iterArgs = append(iterArgs, &syntax.Ident{Span: span, Name: awaitFrameName, Binding: frameBinding})
			}
			s.Right = &syntax.CallExpr{
				Span: span,
				Callee: &syntax.MemberExpr{
					Span:   span,
					Object: &syntax.Ident{Span: span, Name: awaitGuardName, Binding: guardBinding},
					Prop:   &syntax.Ident{Span: span, Name: "iter"},
				},
				Args: iterArgs,
			}
		}
		rewriteASTStmtAwaits(s.Body, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
	case *syntax.WhileStmt:
		if s == nil {
			return
		}
		s.Cond = rewriteASTExprAwaits(s.Cond, guardBinding, frameBinding, inWith, impSpan, referrerID)
		rewriteASTStmtAwaits(s.Body, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
	case *syntax.DoWhileStmt:
		if s == nil {
			return
		}
		rewriteASTStmtAwaits(s.Body, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
		s.Cond = rewriteASTExprAwaits(s.Cond, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.SwitchStmt:
		if s == nil {
			return
		}
		s.Disc = rewriteASTExprAwaits(s.Disc, guardBinding, frameBinding, inWith, impSpan, referrerID)
		for _, c := range s.Cases {
			c.Test = rewriteASTExprAwaits(c.Test, guardBinding, frameBinding, inWith, impSpan, referrerID)
			for _, child := range c.Body {
				rewriteASTStmtAwaits(child, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
			}
		}
	case *syntax.TryStmt:
		if s == nil {
			return
		}
		if s.Block != nil {
			rewriteASTStmtAwaits(s.Block, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
		}
		rewriteASTPatternAwaits(s.Param, guardBinding, frameBinding, inWith, impSpan, referrerID)
		if s.Handler != nil {
			rewriteASTStmtAwaits(s.Handler, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
		}
		if s.Finalizer != nil {
			rewriteASTStmtAwaits(s.Finalizer, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
		}
	case *syntax.WithStmt:
		if s == nil {
			return
		}
		s.Object = rewriteASTExprAwaits(s.Object, guardBinding, frameBinding, inWith, impSpan, referrerID)
		rewriteASTStmtAwaits(s.Body, guardBinding, frameBinding, inAsync, true, impSpan, referrerID)
	case *syntax.LabeledStmt:
		if s == nil {
			return
		}
		rewriteASTStmtAwaits(s.Body, guardBinding, frameBinding, inAsync, inWith, impSpan, referrerID)
	}
}

func rewriteASTFuncAwaits(fn *syntax.Function, guardBinding *syntax.Binding, inWith bool, impSpan syntax.Span, referrerID string) {
	if fn == nil {
		return
	}
	for _, p := range fn.Params {
		rewriteASTPatternAwaits(p, guardBinding, nil, inWith, impSpan, referrerID)
	}
	rewriteASTPatternAwaits(fn.Rest, guardBinding, nil, inWith, impSpan, referrerID)

	isAsyncNonGen := fn.IsAsync && !fn.IsGenerator
	var frameBinding *syntax.Binding
	if isAsyncNonGen {
		hasDirect := (fn.Body != nil && containsDirectAwaitOrForAwait(fn.Body)) ||
			(fn.ExprBody != nil && containsDirectAwaitOrForAwait(fn.ExprBody))
		if hasDirect {
			frameBinding = &syntax.Binding{
				Name: awaitFrameName,
				Kind: syntax.BindConst,
			}
		}
	}

	if fn.Body != nil {
		rewriteASTStmtAwaits(fn.Body, guardBinding, frameBinding, isAsyncNonGen, inWith, impSpan, referrerID)
		if frameBinding != nil {
			fn.Body.Body = []syntax.Stmt{
				wrapStmtsWithAsyncSliceFrame(fn.Body.Span, fn.Body.Body, guardBinding, frameBinding),
			}
		}
		return
	}
	if fn.ExprBody != nil {
		rewritten := rewriteASTExprAwaits(fn.ExprBody, guardBinding, frameBinding, inWith, impSpan, referrerID)
		if isAsyncNonGen {
			rewritten = wrapASTAwaitRet(rewritten, guardBinding)
		}
		if frameBinding != nil {
			pos, end := fn.ExprBody.Range()
			exprSpan := syntax.Span{Pos: pos, End: end}
			retStmt := &syntax.ReturnStmt{
				Span:   exprSpan,
				Result: rewritten,
			}
			fn.Body = &syntax.BlockStmt{
				Span:  exprSpan,
				Scope: nil,
				Body: []syntax.Stmt{
					wrapStmtsWithAsyncSliceFrame(exprSpan, []syntax.Stmt{retStmt}, guardBinding, frameBinding),
				},
			}
			fn.ExprBody = nil
		} else {
			fn.ExprBody = rewritten
		}
	}
}

func rewriteASTClassAwaits(cls *syntax.Class, guardBinding, outerFrameBinding *syntax.Binding, inWith bool, impSpan syntax.Span, referrerID string) {
	if cls == nil {
		return
	}
	cls.Super = rewriteASTExprAwaits(cls.Super, guardBinding, outerFrameBinding, inWith, impSpan, referrerID)
	for _, m := range cls.Members {
		if m.Computed {
			m.Key = rewriteASTExprAwaits(m.Key, guardBinding, outerFrameBinding, inWith, impSpan, referrerID)
		}
		// Class field initializers and static blocks cannot directly await;
		// method values (*syntax.Function) recurse with their own frame.
		m.Value = rewriteASTExprAwaits(m.Value, guardBinding, nil, inWith, impSpan, referrerID)
		if m.Body != nil {
			rewriteASTStmtAwaits(m.Body, guardBinding, nil, false, inWith, impSpan, referrerID)
		}
	}
}

func rewriteASTPatternAwaits(pat syntax.Pattern, guardBinding, frameBinding *syntax.Binding, inWith bool, impSpan syntax.Span, referrerID string) {
	if pat == nil {
		return
	}
	switch p := pat.(type) {
	case *syntax.ObjectPattern:
		for _, prop := range p.Props {
			if prop.Computed {
				prop.Key = rewriteASTExprAwaits(prop.Key, guardBinding, frameBinding, inWith, impSpan, referrerID)
			}
			rewriteASTPatternAwaits(prop.Value, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
		rewriteASTPatternAwaits(p.Rest, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.ArrayPattern:
		for _, el := range p.Elems {
			rewriteASTPatternAwaits(el, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
		rewriteASTPatternAwaits(p.Rest, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.AssignPattern:
		rewriteASTPatternAwaits(p.Target, guardBinding, frameBinding, inWith, impSpan, referrerID)
		p.Default = rewriteASTExprAwaits(p.Default, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.MemberExpr:
		p.Object = rewriteASTExprAwaits(p.Object, guardBinding, frameBinding, inWith, impSpan, referrerID)
		if p.Computed {
			p.Prop = rewriteASTExprAwaits(p.Prop, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
	case *syntax.CallExpr:
		p.Callee = rewriteASTExprAwaits(p.Callee, guardBinding, frameBinding, inWith, impSpan, referrerID)
		for i, arg := range p.Args {
			p.Args[i] = rewriteASTExprAwaits(arg, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
	}
}

func rewriteASTExprAwaits(expr syntax.Expr, guardBinding, frameBinding *syntax.Binding, inWith bool, impSpan syntax.Span, referrerID string) syntax.Expr {
	if expr == nil {
		return nil
	}
	switch e := expr.(type) {
	case *syntax.Function:
		rewriteASTFuncAwaits(e, guardBinding, inWith, impSpan, referrerID)
	case *syntax.Class:
		rewriteASTClassAwaits(e, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.AwaitExpr:
		e.X = rewriteASTExprAwaits(e.X, guardBinding, frameBinding, inWith, impSpan, referrerID)
		return guardASTAwait(e, guardBinding, frameBinding)
	case *syntax.YieldExpr:
		e.X = rewriteASTExprAwaits(e.X, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.UnaryExpr:
		e.X = rewriteASTExprAwaits(e.X, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.UpdateExpr:
		e.X = rewriteASTExprAwaits(e.X, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.BinaryExpr:
		e.X = rewriteASTExprAwaits(e.X, guardBinding, frameBinding, inWith, impSpan, referrerID)
		e.Y = rewriteASTExprAwaits(e.Y, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.LogicalExpr:
		e.X = rewriteASTExprAwaits(e.X, guardBinding, frameBinding, inWith, impSpan, referrerID)
		e.Y = rewriteASTExprAwaits(e.Y, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.AssignExpr:
		rewriteASTPatternAwaits(e.Target, guardBinding, frameBinding, inWith, impSpan, referrerID)
		e.Value = rewriteASTExprAwaits(e.Value, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.CondExpr:
		e.Test = rewriteASTExprAwaits(e.Test, guardBinding, frameBinding, inWith, impSpan, referrerID)
		e.Cons = rewriteASTExprAwaits(e.Cons, guardBinding, frameBinding, inWith, impSpan, referrerID)
		e.Alt = rewriteASTExprAwaits(e.Alt, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.SeqExpr:
		for i, item := range e.Exprs {
			e.Exprs[i] = rewriteASTExprAwaits(item, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
	case *syntax.CallExpr:
		e.Callee = rewriteASTExprAwaits(e.Callee, guardBinding, frameBinding, inWith, impSpan, referrerID)
		for i, arg := range e.Args {
			e.Args[i] = rewriteASTExprAwaits(arg, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
		if !inWith && isDirectEvalCall(e) {
			calleeIdent := e.Callee.(*syntax.Ident)
			arg0Pos, arg0End := e.Args[0].Range()
			arg0Span := syntax.Span{Pos: arg0Pos, End: arg0End}
			evalRef := &syntax.Ident{
				Span:    calleeIdent.Span,
				Name:    calleeIdent.Name,
				Binding: calleeIdent.Binding,
			}
			e.Args[0] = &syntax.CallExpr{
				Span: arg0Span,
				Callee: &syntax.MemberExpr{
					Span:   arg0Span,
					Object: &syntax.Ident{Span: arg0Span, Name: awaitGuardName, Binding: guardBinding},
					Prop:   &syntax.Ident{Span: arg0Span, Name: "rewriteEval"},
				},
				Args: []syntax.Expr{evalRef, e.Args[0]},
			}
		}
	case *syntax.NewExpr:
		e.Callee = rewriteASTExprAwaits(e.Callee, guardBinding, frameBinding, inWith, impSpan, referrerID)
		for i, arg := range e.Args {
			e.Args[i] = rewriteASTExprAwaits(arg, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
	case *syntax.MemberExpr:
		e.Object = rewriteASTExprAwaits(e.Object, guardBinding, frameBinding, inWith, impSpan, referrerID)
		if e.Computed {
			e.Prop = rewriteASTExprAwaits(e.Prop, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
	case *syntax.OptChain:
		e.X = rewriteASTExprAwaits(e.X, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.SpreadElem:
		e.X = rewriteASTExprAwaits(e.X, guardBinding, frameBinding, inWith, impSpan, referrerID)
	case *syntax.ArrayLit:
		for i, item := range e.Elems {
			e.Elems[i] = rewriteASTExprAwaits(item, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
	case *syntax.ObjectLit:
		for _, prop := range e.Props {
			if prop.Computed {
				prop.Key = rewriteASTExprAwaits(prop.Key, guardBinding, frameBinding, inWith, impSpan, referrerID)
			}
			prop.Value = rewriteASTExprAwaits(prop.Value, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
	case *syntax.TemplateLit:
		for i, item := range e.Exprs {
			e.Exprs[i] = rewriteASTExprAwaits(item, guardBinding, frameBinding, inWith, impSpan, referrerID)
		}
	case *syntax.TaggedTemplate:
		e.Tag = rewriteASTExprAwaits(e.Tag, guardBinding, frameBinding, inWith, impSpan, referrerID)
		if e.Quasi != nil {
			for i, item := range e.Quasi.Exprs {
				e.Quasi.Exprs[i] = rewriteASTExprAwaits(item, guardBinding, frameBinding, inWith, impSpan, referrerID)
			}
		}
	case *syntax.ImportCall:
		e.Source = rewriteASTExprAwaits(e.Source, guardBinding, frameBinding, inWith, impSpan, referrerID)
		if impSpan.End > impSpan.Pos && e.Pos >= impSpan.Pos && e.End <= impSpan.End {
			return expr
		}
		return wrapASTImportCall(e, guardBinding, referrerID)
	}
	return expr
}
