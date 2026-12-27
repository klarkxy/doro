package engine

import (
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/file"
	"github.com/dop251/goja/token"
)

// A with proxy may claim every identifier, including names that cannot
// occur in JS source. Bind the guard inside the object environment:
//
//	with (source) {
//	  const <doro:await> = (function () { return this })()["<doro:await>"]
//	  { ...original body... }
//	}
//
// with is only valid in sloppy mode. An unbound ordinary function gets
// the VM global as its receiver without resolving any identifiers. Keep
// the original with object intact, including method receivers and Proxy
// traps for user names.
func bindWithAwaitGuard(s *ast.WithStatement) {
	// A declaration in statement position must still reach the compiler
	// there. A synthetic block would make it a valid block declaration.
	switch s.Body.(type) {
	case *ast.FunctionDeclaration, *ast.ClassDeclaration, *ast.LexicalDeclaration:
		return
	}
	pos, end := s.With, s.Body.Idx1()
	global := &ast.CallExpression{
		Callee: &ast.FunctionLiteral{
			Function: pos, ParameterList: &ast.ParameterList{Opening: pos, Closing: pos},
			Body: &ast.BlockStatement{
				LeftBrace: pos, RightBrace: pos,
				List: []ast.Statement{&ast.ReturnStatement{Return: pos, Argument: &ast.ThisExpression{Idx: pos}}},
			},
		},
		LeftParenthesis: pos, RightParenthesis: pos,
	}
	guard := &ast.BracketExpression{Left: global, LeftBracket: pos, RightBracket: pos,
		Member: &ast.StringLiteral{Idx: pos, Value: awaitGuardName, Literal: "\"" + awaitGuardName + "\""}}
	s.Body = &ast.BlockStatement{
		LeftBrace: pos, RightBrace: end,
		List: []ast.Statement{guardDeclaration(pos, guard), s.Body},
	}
}

func guardDeclaration(pos file.Idx, value ast.Expression) ast.Statement {
	return &ast.LexicalDeclaration{
		Idx: pos, Token: token.CONST,
		List: []*ast.Binding{{
			Target:      &ast.Identifier{Name: awaitGuardName, Idx: pos},
			Initializer: value,
		}},
	}
}
