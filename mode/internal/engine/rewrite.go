package engine

import (
	"errors"
	"fmt"
	"sync"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/file"
	"github.com/dop251/goja/parser"
	"github.com/dop251/goja/token"
	"github.com/dop251/goja/unistring"
)

const (
	wrapperHeader = "(async function(inputs,__doro_def,__doro_var,__doro_no_result,__doro_await){\n"
	wrapperFooter = "\n})"
	// An AST-only name cannot collide with a parameter in a nested function.
	awaitGuardName = "<doro:await>"
)

// RewrittenProgram holds the compiled goja Program and metadata for line mapping.
type RewrittenProgram struct {
	Program   *goja.Program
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

	prg, err := parser.ParseFile(nil, filename, wrapped, 0, parser.WithDisableSourceMaps)
	if err != nil {
		ev := mapParseError(filename, userLineCount, 0, err)
		if looksLikeESM(userCode) {
			ev.Message += esmHint
		}
		return nil, ev
	}

	// Guard against unbalanced braces escaping the async wrapper, e.g. "}); evil(); (async function(){".
	if len(prg.Body) != 1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (wrapper boundary violation)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	exprStmt, ok := prg.Body[0].(*ast.ExpressionStatement)
	if !ok {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected top-level structure",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	// file.Idx is 1-based; verify both opening '{' of wrapperHeader and closing '}' of "\n})"
	// plus the 5 wrapper parameters so unbalanced braces cannot escape the wrapper.
	fnLit, ok := exprStmt.Expression.(*ast.FunctionLiteral)
	if !ok || !fnLit.Async || fnLit.Body == nil ||
		fnLit.ParameterList == nil || len(fnLit.ParameterList.List) != 5 ||
		int(fnLit.Body.LeftBrace) != len(wrapperHeader)-1 ||
		int(fnLit.Body.RightBrace) != len(wrapped)-1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (wrapper boundary mismatch)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}

	// Static validation pass using goja's own compiler BEFORE rewriting, only when
	// the turn contains declarations or control-flow blocks whose bindings will be
	// rewritten to __doro_def/__doro_var. Pure expression/return turns are validated
	// identically by the single post-rewrite CompileAST call below.
	if needsPreRewriteValidation(fnLit.Body.List) {
		if _, err := goja.CompileAST(prg, false); err != nil {
			ev := mapCompileError(filename, userLineCount, err)
			if looksLikeESM(userCode) {
				ev.Message += esmHint
			}
			return nil, ev
		}
	}

	// Rewrite top-level statements in-place on the AST while preserving original file.Idx positions.
	rewriteTopLevel(fnLit)

	compiled, err := goja.CompileAST(prg, false)
	if err != nil {
		ev := mapCompileError(filename, userLineCount, err)
		if looksLikeESM(userCode) {
			ev.Message += esmHint
		}
		return nil, ev
	}

	res := &RewrittenProgram{
		Program:   compiled,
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

func needsPreRewriteValidation(stmts []ast.Statement) bool {
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *ast.ExpressionStatement:
			// Preserve pre-rewrite static validation whenever a top-level string
			// literal expression exists so directive prologues (e.g. "use strict"
			// following an octal escape string) are validated before the trailing
			// expression is rewritten into a return statement.
			if _, isStr := s.Expression.(*ast.StringLiteral); isStr {
				return true
			}
		case *ast.ReturnStatement, *ast.EmptyStatement:
		default:
			return true
		}
	}
	return false
}

func rewriteTopLevel(fnLit *ast.FunctionLiteral) {
	const guardParam = "<doro:await-argument>"
	fnLit.ParameterList.List[4].Target.(*ast.Identifier).Name = guardParam
	body := fnLit.Body.List

	// Determine the last meaningful (non-empty) statement index in the original body.
	lastMeaningful := -1
	for i := len(body) - 1; i >= 0; i-- {
		if _, isEmpty := body[i].(*ast.EmptyStatement); !isEmpty {
			lastMeaningful = i
			break
		}
	}

	// Collect all var declarations in function scope (top-level and nested blocks, excluding inner functions).
	var varNames []unistring.String
	varSeen := make(map[unistring.String]struct{})
	addVarName := func(name unistring.String) {
		if _, ok := varSeen[name]; !ok {
			varSeen[name] = struct{}{}
			varNames = append(varNames, name)
		}
	}

	// Preserve any leading directive prologue (e.g. "use strict") before hoisted
	// statements so strict mode applies to the entire turn body and hoisted functions.
	// A lone trailing string literal (i == lastMeaningful) is still auto-returned.
	var directives []ast.Statement
	startIdx := 0
	for startIdx < len(body) && startIdx < lastMeaningful {
		exprStmt, ok := body[startIdx].(*ast.ExpressionStatement)
		if !ok {
			break
		}
		if _, isStr := exprStmt.Expression.(*ast.StringLiteral); !isStr {
			break
		}
		directives = append(directives, exprStmt)
		startIdx++
	}

	var hoistedFuncs []ast.Statement
	var rewrittenBody []ast.Statement

	for i := startIdx; i < len(body); i++ {
		stmt := body[i]
		// Handle bare top-level return (and bare returns inside top-level control-flow blocks).
		rewriteBareReturns(stmt)
		// Guard await expressions before moving declarations into window slots.
		rewriteStmtAwaits(stmt)

		switch s := stmt.(type) {
		case *ast.FunctionDeclaration:
			// Hoist function declarations to the top of the turn so calling before definition works.
			if s.Function != nil && s.Function.Name != nil {
				hoistedFuncs = append(hoistedFuncs, makeDefCallStmt(s.Function.Idx0(), s.Function.Name.Name, s.Function, false))
			}

		case *ast.ClassDeclaration:
			// Keep class declarations in-place (classes are not hoisted and may evaluate extends expression).
			if s.Class != nil && s.Class.Name != nil {
				rewrittenBody = append(rewrittenBody, makeDefCallStmt(s.Class.Idx0(), s.Class.Name.Name, s.Class, false))
			}

		case *ast.LexicalDeclaration:
			isConst := s.Token == token.CONST
			for _, binding := range s.List {
				rewrittenBody = append(rewrittenBody, rewriteBindingToDef(s.Idx, binding, isConst))
			}

		case *ast.VariableStatement:
			for _, binding := range s.List {
				for _, name := range extractTargetNames(binding.Target) {
					addVarName(name)
				}
				if binding.Initializer != nil {
					rewrittenBody = append(rewrittenBody, rewriteBindingToDef(s.Var, binding, false))
				}
			}

		case *ast.ExpressionStatement:
			if i == lastMeaningful {
				// Trailing expression auto-returns UNLESS it is an assignment expression.
				if _, isAssign := s.Expression.(*ast.AssignExpression); !isAssign {
					rewrittenBody = append(rewrittenBody, &ast.ReturnStatement{
						Return:   s.Expression.Idx0(),
						Argument: s.Expression,
					})
					continue
				}
			}
			rewrittenBody = append(rewrittenBody, s)

		default:
			// Rewrite any var declarations inside top-level control-flow blocks (if/for/while/try/etc.)
			// so they persist to session global rather than being trapped in the async wrapper scope.
			stmt = rewriteNestedVars(stmt, addVarName)
			rewrittenBody = append(rewrittenBody, stmt)
		}
	}

	// Assemble final statement list:
	// 0. Leading directive prologue (e.g. "use strict")
	// 1. __doro_var("name") for every hoisted var
	// 2. __doro_def("fn", function fn(){...}, false) for hoisted functions
	// 3. rewritten body statements
	// 4. return __doro_no_result (sentinel when falling off the end)
	var finalList []ast.Statement
	finalList = append(finalList, directives...)
	anchor := fnLit.Body.LeftBrace
	// Sloppy-mode arguments[4] aliases the wrapper parameter. Capture it
	// after directives and before any user code can replace that argument.
	finalList = append(finalList, guardDeclaration(anchor, &ast.Identifier{Name: guardParam, Idx: anchor}))
	for _, name := range varNames {
		finalList = append(finalList, makeVarCallStmt(anchor, name))
	}
	finalList = append(finalList, hoistedFuncs...)
	finalList = append(finalList, rewrittenBody...)
	finalList = append(finalList, &ast.ReturnStatement{
		Return:   fnLit.Body.RightBrace,
		Argument: &ast.Identifier{Name: "__doro_no_result", Idx: fnLit.Body.RightBrace},
	})

	fnLit.Body.List = finalList
	// Clear wrapper-level var hoisting list since we hoisted all top-level/block vars to global slots.
	fnLit.DeclarationList = nil
}

func makeDefCallStmt(pos file.Idx, name unistring.String, valExpr ast.Expression, isConst bool) ast.Statement {
	boolLit := "false"
	if isConst {
		boolLit = "true"
	}
	return &ast.ExpressionStatement{
		Expression: &ast.CallExpression{
			Callee:          &ast.Identifier{Name: "__doro_def", Idx: pos},
			LeftParenthesis: pos,
			ArgumentList: []ast.Expression{
				&ast.StringLiteral{Idx: pos, Literal: fmt.Sprintf("%q", name.String()), Value: name},
				valExpr,
				&ast.BooleanLiteral{Idx: pos, Literal: boolLit, Value: isConst},
			},
			RightParenthesis: valExpr.Idx1(),
		},
	}
}

func makeVarCallStmt(pos file.Idx, name unistring.String) ast.Statement {
	return &ast.ExpressionStatement{
		Expression: &ast.CallExpression{
			Callee:          &ast.Identifier{Name: "__doro_var", Idx: pos},
			LeftParenthesis: pos,
			ArgumentList: []ast.Expression{
				&ast.StringLiteral{Idx: pos, Literal: fmt.Sprintf("%q", name.String()), Value: name},
			},
			RightParenthesis: pos,
		},
	}
}

func rewriteBindingToDef(pos file.Idx, binding *ast.Binding, isConst bool) ast.Statement {
	// Simple identifier binding: const x = expr  -->  __doro_def("x", expr, true)
	if id, ok := binding.Target.(*ast.Identifier); ok {
		initExpr := binding.Initializer
		if initExpr == nil {
			initExpr = &ast.Identifier{Name: "undefined", Idx: id.Idx}
		}
		return makeDefCallStmt(id.Idx, id.Name, initExpr, isConst)
	}

	// Destructuring binding: const { a, b: [c] } = rhs  -->
	// await (async (__doro_rhs) => { const { a, b: [c] } = __doro_rhs; __doro_def("a", a, isConst); __doro_def("c", c, isConst); })(rhs)
	// Preserves exact evaluation order, supports await in defaults, allows rhs to read old global bindings,
	// and commits bindings atomically only after rhs & destructuring succeed.
	names := extractTargetNames(binding.Target)
	rhsParam := &ast.Identifier{Name: "__doro_rhs", Idx: pos}

	innerBody := make([]ast.Statement, 0, 1+len(names))
	innerBody = append(innerBody, &ast.LexicalDeclaration{
		Idx:   pos,
		Token: token.CONST,
		List: []*ast.Binding{
			{
				Target:      binding.Target,
				Initializer: rhsParam,
			},
		},
	})
	for _, name := range names {
		innerBody = append(innerBody, makeDefCallStmt(pos, name, &ast.Identifier{Name: name, Idx: pos}, isConst))
	}

	arrow := &ast.ArrowFunctionLiteral{
		Start: pos,
		ParameterList: &ast.ParameterList{
			Opening: pos,
			List: []*ast.Binding{
				{Target: rhsParam},
			},
			Closing: pos,
		},
		Body: &ast.BlockStatement{
			LeftBrace:  pos,
			List:       innerBody,
			RightBrace: binding.Idx1(),
		},
		End:   binding.Idx1(),
		Async: true,
	}

	initExpr := binding.Initializer
	if initExpr == nil {
		initExpr = &ast.Identifier{Name: "undefined", Idx: pos}
	}

	call := &ast.CallExpression{
		Callee:           arrow,
		LeftParenthesis:  pos,
		ArgumentList:     []ast.Expression{initExpr},
		RightParenthesis: initExpr.Idx1(),
	}

	return &ast.ExpressionStatement{
		// This await is introduced after the source traversal. It can
		// resume behind a subscriber that already stopped the turn.
		Expression: guardAwait(&ast.AwaitExpression{Await: pos, Argument: call}),
	}
}

func extractTargetNames(target ast.Expression) []unistring.String {
	var names []unistring.String
	var walk func(expr ast.Expression)
	walk = func(expr ast.Expression) {
		if expr == nil {
			return
		}
		switch t := expr.(type) {
		case *ast.Identifier:
			names = append(names, t.Name)
		case *ast.Binding:
			walk(t.Target)
		case *ast.AssignExpression:
			walk(t.Left)
		case *ast.ArrayPattern:
			for _, el := range t.Elements {
				walk(el)
			}
			walk(t.Rest)
		case *ast.ObjectPattern:
			for _, prop := range t.Properties {
				switch p := prop.(type) {
				case *ast.PropertyShort:
					names = append(names, p.Name.Name)
				case *ast.PropertyKeyed:
					walk(p.Value)
				case *ast.SpreadElement:
					walk(p.Expression)
				}
			}
			walk(t.Rest)
		case *ast.SpreadElement:
			walk(t.Expression)
		}
	}
	walk(target)
	return names
}

// rewriteBareReturns converts bare `return;` in top-level statements/blocks
// (not inside nested functions/arrows/classes) into `return __doro_no_result;`.
func rewriteBareReturns(stmt ast.Statement) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.ReturnStatement:
		if s.Argument == nil {
			s.Argument = &ast.Identifier{Name: "__doro_no_result", Idx: s.Return}
		}
	case *ast.BlockStatement:
		for _, child := range s.List {
			rewriteBareReturns(child)
		}
	case *ast.IfStatement:
		rewriteBareReturns(s.Consequent)
		rewriteBareReturns(s.Alternate)
	case *ast.ForStatement:
		rewriteBareReturns(s.Body)
	case *ast.ForInStatement:
		rewriteBareReturns(s.Body)
	case *ast.ForOfStatement:
		rewriteBareReturns(s.Body)
	case *ast.WhileStatement:
		rewriteBareReturns(s.Body)
	case *ast.DoWhileStatement:
		rewriteBareReturns(s.Body)
	case *ast.SwitchStatement:
		for _, c := range s.Body {
			for _, child := range c.Consequent {
				rewriteBareReturns(child)
			}
		}
	case *ast.TryStatement:
		if s.Body != nil {
			rewriteBareReturns(s.Body)
		}
		if s.Catch != nil && s.Catch.Body != nil {
			rewriteBareReturns(s.Catch.Body)
		}
		if s.Finally != nil {
			rewriteBareReturns(s.Finally)
		}
	case *ast.WithStatement:
		rewriteBareReturns(s.Body)
	case *ast.LabelledStatement:
		rewriteBareReturns(s.Statement)
	}
}

// goja resumes await directly, bypassing Promise.prototype.then. Route
// awaits in turn code (including async subscribers) through the same gate.
// The gate looks up the executing scope, not the function's defining turn.
func rewriteStmtAwaits(stmt ast.Statement) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStatement:
		for _, child := range s.List {
			rewriteStmtAwaits(child)
		}
	case *ast.ExpressionStatement:
		s.Expression = rewriteExprAwaits(s.Expression)
	case *ast.ReturnStatement:
		s.Argument = rewriteExprAwaits(s.Argument)
	case *ast.ThrowStatement:
		s.Argument = rewriteExprAwaits(s.Argument)
	case *ast.LexicalDeclaration:
		for _, b := range s.List {
			rewriteBindingAwaits(b)
		}
	case *ast.VariableStatement:
		for _, b := range s.List {
			rewriteBindingAwaits(b)
		}
	case *ast.FunctionDeclaration:
		rewriteFunctionAwaits(s.Function.ParameterList, s.Function.Body)
	case *ast.ClassDeclaration:
		if s.Class != nil {
			rewriteClassAwaits(s.Class)
		}
	case *ast.IfStatement:
		s.Test = rewriteExprAwaits(s.Test)
		rewriteStmtAwaits(s.Consequent)
		rewriteStmtAwaits(s.Alternate)
	case *ast.ForStatement:
		switch init := s.Initializer.(type) {
		case *ast.ForLoopInitializerExpression:
			init.Expression = rewriteExprAwaits(init.Expression)
		case *ast.ForLoopInitializerVarDeclList:
			for _, b := range init.List {
				rewriteBindingAwaits(b)
			}
		case *ast.ForLoopInitializerLexicalDecl:
			for _, b := range init.LexicalDeclaration.List {
				rewriteBindingAwaits(b)
			}
		}
		s.Test = rewriteExprAwaits(s.Test)
		s.Update = rewriteExprAwaits(s.Update)
		rewriteStmtAwaits(s.Body)
	case *ast.ForInStatement:
		rewriteForIntoAwaits(s.Into)
		s.Source = rewriteExprAwaits(s.Source)
		rewriteStmtAwaits(s.Body)
	case *ast.ForOfStatement:
		rewriteForIntoAwaits(s.Into)
		s.Source = rewriteExprAwaits(s.Source)
		if s.Await && s.Source != nil {
			pos := s.Source.Idx0()
			s.Source = &ast.CallExpression{
				Callee: &ast.DotExpression{
					Left:       &ast.Identifier{Name: awaitGuardName, Idx: pos},
					Identifier: ast.Identifier{Name: "iter", Idx: pos},
				},
				LeftParenthesis:  pos,
				ArgumentList:     []ast.Expression{s.Source},
				RightParenthesis: s.Source.Idx1(),
			}
		}
		rewriteStmtAwaits(s.Body)
	case *ast.WhileStatement:
		s.Test = rewriteExprAwaits(s.Test)
		rewriteStmtAwaits(s.Body)
	case *ast.DoWhileStatement:
		rewriteStmtAwaits(s.Body)
		s.Test = rewriteExprAwaits(s.Test)
	case *ast.SwitchStatement:
		s.Discriminant = rewriteExprAwaits(s.Discriminant)
		for _, c := range s.Body {
			c.Test = rewriteExprAwaits(c.Test)
			for _, child := range c.Consequent {
				rewriteStmtAwaits(child)
			}
		}
	case *ast.TryStatement:
		if s.Body != nil {
			rewriteStmtAwaits(s.Body)
		}
		if s.Catch != nil {
			if s.Catch.Parameter != nil {
				rewriteExprAwaits(s.Catch.Parameter)
			}
			if s.Catch.Body != nil {
				rewriteStmtAwaits(s.Catch.Body)
			}
		}
		if s.Finally != nil {
			rewriteStmtAwaits(s.Finally)
		}
	case *ast.WithStatement:
		s.Object = rewriteExprAwaits(s.Object)
		rewriteStmtAwaits(s.Body)
		bindWithAwaitGuard(s)
	case *ast.LabelledStatement:
		rewriteStmtAwaits(s.Statement)
	}
}

func rewriteBindingAwaits(b *ast.Binding) {
	if b == nil {
		return
	}
	if b.Target != nil {
		rewriteExprAwaits(b.Target)
	}
	b.Initializer = rewriteExprAwaits(b.Initializer)
}

func rewriteForIntoAwaits(into ast.ForInto) {
	switch v := into.(type) {
	case *ast.ForIntoExpression:
		v.Expression = rewriteExprAwaits(v.Expression)
	case *ast.ForIntoVar:
		rewriteBindingAwaits(v.Binding)
	case *ast.ForDeclaration:
		rewriteExprAwaits(v.Target)
	}
}

func rewritePropertyAwaits(props []ast.Property) {
	for _, prop := range props {
		switch p := prop.(type) {
		case *ast.PropertyKeyed:
			p.Key = rewriteExprAwaits(p.Key)
			p.Value = rewriteExprAwaits(p.Value)
		case *ast.PropertyShort:
			p.Initializer = rewriteExprAwaits(p.Initializer)
		case *ast.SpreadElement:
			p.Expression = rewriteExprAwaits(p.Expression)
		}
	}
}

func rewriteClassAwaits(cls *ast.ClassLiteral) {
	if cls == nil {
		return
	}
	cls.SuperClass = rewriteExprAwaits(cls.SuperClass)
	for _, el := range cls.Body {
		switch m := el.(type) {
		case *ast.FieldDefinition:
			if m.Computed {
				m.Key = rewriteExprAwaits(m.Key)
			}
			m.Initializer = rewriteExprAwaits(m.Initializer)
		case *ast.MethodDefinition:
			if m.Computed {
				m.Key = rewriteExprAwaits(m.Key)
			}
			rewriteFunctionAwaits(m.Body.ParameterList, m.Body.Body)
		case *ast.ClassStaticBlock:
			rewriteStmtAwaits(m.Block)
		}
	}
}

func rewriteParamAwaits(params *ast.ParameterList) {
	for _, param := range params.List {
		rewriteBindingAwaits(param)
	}
	params.Rest = rewriteExprAwaits(params.Rest)
}

func rewriteFunctionAwaits(params *ast.ParameterList, body *ast.BlockStatement) {
	rewriteParamAwaits(params)
	if body != nil {
		rewriteStmtAwaits(body)
	}
}

// guardAwait emits (guard.resume(await guard(value, true)) || await guard())().
// A ready value can use native await ordering. A sibling can still interrupt
// the turn before that await resumes. In that case suspend again, without
// throwing into JS or interrupting the rest of the VM's microtask batch.
// The thunk preserves falsy values and the receiver of (await f)().
func guardAwait(e *ast.AwaitExpression) ast.Expression {
	pos, end := e.Argument.Idx0(), e.Argument.Idx1()
	guard := &ast.Identifier{Name: awaitGuardName, Idx: pos}
	call := func(fn ast.Expression, args ...ast.Expression) *ast.CallExpression {
		return &ast.CallExpression{Callee: fn, LeftParenthesis: pos, ArgumentList: args, RightParenthesis: end}
	}
	e.Argument = call(guard, e.Argument, &ast.BooleanLiteral{Idx: pos, Literal: "true", Value: true})
	resume := &ast.DotExpression{Left: guard, Identifier: ast.Identifier{Name: "resume", Idx: pos}}
	return call(&ast.BinaryExpression{
		Operator: token.LOGICAL_OR,
		Left:     call(resume, e),
		Right:    &ast.AwaitExpression{Await: e.Await, Argument: call(guard)},
	})
}

func rewriteExprAwaits(expr ast.Expression) ast.Expression {
	if expr == nil {
		return nil
	}
	switch e := expr.(type) {
	case *ast.FunctionLiteral:
		rewriteFunctionAwaits(e.ParameterList, e.Body)
	case *ast.ArrowFunctionLiteral:
		rewriteParamAwaits(e.ParameterList)
		switch body := e.Body.(type) {
		case *ast.BlockStatement:
			rewriteStmtAwaits(body)
		case *ast.ExpressionBody:
			body.Expression = rewriteExprAwaits(body.Expression)
		}
	case *ast.ClassLiteral:
		rewriteClassAwaits(e)
		return e
	case *ast.YieldExpression:
		e.Argument = rewriteExprAwaits(e.Argument)
	case *ast.AwaitExpression:
		e.Argument = rewriteExprAwaits(e.Argument)
		return guardAwait(e)
	case *ast.AssignExpression:
		e.Left = rewriteExprAwaits(e.Left)
		e.Right = rewriteExprAwaits(e.Right)
	case *ast.BinaryExpression:
		e.Left = rewriteExprAwaits(e.Left)
		e.Right = rewriteExprAwaits(e.Right)
	case *ast.UnaryExpression:
		e.Operand = rewriteExprAwaits(e.Operand)
	case *ast.ConditionalExpression:
		e.Test = rewriteExprAwaits(e.Test)
		e.Consequent = rewriteExprAwaits(e.Consequent)
		e.Alternate = rewriteExprAwaits(e.Alternate)
	case *ast.CallExpression:
		e.Callee = rewriteExprAwaits(e.Callee)
		for i, arg := range e.ArgumentList {
			e.ArgumentList[i] = rewriteExprAwaits(arg)
		}
	case *ast.NewExpression:
		e.Callee = rewriteExprAwaits(e.Callee)
		for i, arg := range e.ArgumentList {
			e.ArgumentList[i] = rewriteExprAwaits(arg)
		}
	case *ast.SequenceExpression:
		for i, item := range e.Sequence {
			e.Sequence[i] = rewriteExprAwaits(item)
		}
	case *ast.ArrayLiteral:
		for i, item := range e.Value {
			e.Value[i] = rewriteExprAwaits(item)
		}
	case *ast.ObjectLiteral:
		rewritePropertyAwaits(e.Value)
	case *ast.TemplateLiteral:
		e.Tag = rewriteExprAwaits(e.Tag)
		for i, item := range e.Expressions {
			e.Expressions[i] = rewriteExprAwaits(item)
		}
	case *ast.PrivateDotExpression:
		e.Left = rewriteExprAwaits(e.Left)
	case *ast.DotExpression:
		e.Left = rewriteExprAwaits(e.Left)
	case *ast.BracketExpression:
		e.Left = rewriteExprAwaits(e.Left)
		e.Member = rewriteExprAwaits(e.Member)
	case *ast.Optional:
		e.Expression = rewriteExprAwaits(e.Expression)
	case *ast.OptionalChain:
		e.Expression = rewriteExprAwaits(e.Expression)
	case *ast.SpreadElement:
		e.Expression = rewriteExprAwaits(e.Expression)
	case *ast.ArrayPattern:
		for i, el := range e.Elements {
			e.Elements[i] = rewriteExprAwaits(el)
		}
		e.Rest = rewriteExprAwaits(e.Rest)
	case *ast.ObjectPattern:
		rewritePropertyAwaits(e.Properties)
		e.Rest = rewriteExprAwaits(e.Rest)
	case *ast.Binding:
		rewriteBindingAwaits(e)
	}
	return expr
}

// rewriteNestedVars converts var declarations inside top-level control flow blocks
// into assignments (since their names are hoisted via __doro_var at the top of the turn).
func rewriteNestedVars(stmt ast.Statement, addVar func(unistring.String)) ast.Statement {
	if stmt == nil {
		return nil
	}
	switch s := stmt.(type) {
	case *ast.VariableStatement:
		var exprs []ast.Expression
		for _, b := range s.List {
			for _, name := range extractTargetNames(b.Target) {
				addVar(name)
			}
			if b.Initializer != nil {
				exprs = append(exprs, &ast.AssignExpression{
					Operator: token.ASSIGN,
					Left:     b.Target,
					Right:    b.Initializer,
				})
			}
		}
		if len(exprs) == 0 {
			return &ast.EmptyStatement{Semicolon: s.Var}
		}
		if len(exprs) == 1 {
			return &ast.ExpressionStatement{Expression: exprs[0]}
		}
		return &ast.ExpressionStatement{Expression: &ast.SequenceExpression{Sequence: exprs}}

	case *ast.BlockStatement:
		for i, child := range s.List {
			s.List[i] = rewriteNestedVars(child, addVar)
		}
	case *ast.IfStatement:
		s.Consequent = rewriteNestedVars(s.Consequent, addVar)
		s.Alternate = rewriteNestedVars(s.Alternate, addVar)
	case *ast.ForStatement:
		if initVar, ok := s.Initializer.(*ast.ForLoopInitializerVarDeclList); ok {
			var exprs []ast.Expression
			for _, b := range initVar.List {
				for _, name := range extractTargetNames(b.Target) {
					addVar(name)
				}
				if b.Initializer != nil {
					exprs = append(exprs, &ast.AssignExpression{
						Operator: token.ASSIGN,
						Left:     b.Target,
						Right:    b.Initializer,
					})
				}
			}
			if len(exprs) == 0 {
				s.Initializer = nil
			} else if len(exprs) == 1 {
				s.Initializer = &ast.ForLoopInitializerExpression{Expression: exprs[0]}
			} else {
				s.Initializer = &ast.ForLoopInitializerExpression{Expression: &ast.SequenceExpression{Sequence: exprs}}
			}
		}
		s.Body = rewriteNestedVars(s.Body, addVar)
	case *ast.ForInStatement:
		if intoVar, ok := s.Into.(*ast.ForIntoVar); ok && intoVar.Binding != nil {
			for _, name := range extractTargetNames(intoVar.Binding.Target) {
				addVar(name)
			}
			s.Into = &ast.ForIntoExpression{Expression: intoVar.Binding.Target}
		}
		s.Body = rewriteNestedVars(s.Body, addVar)
	case *ast.ForOfStatement:
		if intoVar, ok := s.Into.(*ast.ForIntoVar); ok && intoVar.Binding != nil {
			for _, name := range extractTargetNames(intoVar.Binding.Target) {
				addVar(name)
			}
			s.Into = &ast.ForIntoExpression{Expression: intoVar.Binding.Target}
		}
		s.Body = rewriteNestedVars(s.Body, addVar)
	case *ast.WhileStatement:
		s.Body = rewriteNestedVars(s.Body, addVar)
	case *ast.DoWhileStatement:
		s.Body = rewriteNestedVars(s.Body, addVar)
	case *ast.SwitchStatement:
		for _, c := range s.Body {
			for i, child := range c.Consequent {
				c.Consequent[i] = rewriteNestedVars(child, addVar)
			}
		}
	case *ast.TryStatement:
		if s.Body != nil {
			rewriteNestedVars(s.Body, addVar)
		}
		if s.Catch != nil && s.Catch.Body != nil {
			rewriteNestedVars(s.Catch.Body, addVar)
		}
		if s.Finally != nil {
			rewriteNestedVars(s.Finally, addVar)
		}
	case *ast.WithStatement:
		s.Body = rewriteNestedVars(s.Body, addVar)
	case *ast.LabelledStatement:
		s.Statement = rewriteNestedVars(s.Statement, addVar)
	}
	return stmt
}

func countUserLines(s string) int {
	lines := 1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\n':
			lines++
		case '\r':
			lines++
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
		case 0xe2:
			// UTF-8 encoding of U+2028 (E2 80 A8) and U+2029 (E2 80 A9).
			if i+2 < len(s) && s[i+1] == 0x80 && (s[i+2] == 0xa8 || s[i+2] == 0xa9) {
				lines++
				i += 2
			}
		}
	}
	return lines
}

func mapWrapperLine(line, userLineCount int) int {
	if line <= 1 {
		return 1
	}
	mapped := line - 1
	if userLineCount > 0 && mapped > userLineCount {
		return userLineCount
	}
	return mapped
}

// Turns add a wrapper line. CommonJS keeps the original line numbers,
// with only the first line shifted by the inline function header.
func syntaxPosition(pos file.Position, lines, inlinePrefix int) file.Position {
	if inlinePrefix == 0 {
		pos.Line = mapWrapperLine(pos.Line, lines)
	} else {
		if pos.Line == 1 {
			pos.Column = max(1, pos.Column-inlinePrefix)
		}
		pos.Line = max(1, min(lines, pos.Line))
	}
	return pos
}

func mapParseError(filename string, userLineCount, inlinePrefix int, err error) *EvalError {
	var errList parser.ErrorList
	if errors.As(err, &errList) && len(errList) > 0 {
		first := errList[0]
		pos := file.Position{Filename: filename}
		if first.File != nil {
			pos = first.File.Position(first.Offset)
		}
		pos = syntaxPosition(pos, userLineCount, inlinePrefix)
		return &EvalError{
			Kind:     ErrKindSyntax,
			Message:  first.Message,
			Filename: filename,
			Line:     pos.Line,
			Column:   pos.Column,
			Cause:    err,
		}
	}
	return &EvalError{
		Kind:     ErrKindSyntax,
		Message:  err.Error(),
		Filename: filename,
		Cause:    err,
	}
}

// Only turn programs still have a wrapper line at compile time.
func mapCompileError(filename string, turnLines int, err error) *EvalError {
	var cse *goja.CompilerSyntaxError
	if errors.As(err, &cse) {
		pos := file.Position{Filename: filename}
		if cse.File != nil {
			pos = cse.File.Position(cse.Offset)
		}
		if turnLines > 0 {
			pos.Line = mapWrapperLine(pos.Line, turnLines)
		}
		return &EvalError{
			Kind:     ErrKindSyntax,
			Message:  cse.Message,
			Filename: filename,
			Line:     pos.Line,
			Column:   pos.Column,
			Cause:    err,
		}
	}
	return &EvalError{
		Kind:     ErrKindSyntax,
		Message:  err.Error(),
		Filename: filename,
		Cause:    err,
	}
}
