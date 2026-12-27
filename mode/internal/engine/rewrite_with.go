package engine

import (
	"github.com/MoeForge/moejs/syntax"
)

// canWrapWithBody reports whether s.Body may be wrapped in a synthetic block
// without changing whether an invalid declaration in statement position is
// rejected by the parser/compiler.
func canWrapWithBody(body syntax.Stmt) bool {
	if body == nil {
		return false
	}
	switch s := body.(type) {
	case *syntax.FuncDecl, *syntax.ClassDecl:
		return false
	case *syntax.VarDecl:
		return s.Kind == syntax.DeclVar
	default:
		return true
	}
}

// findImportCall locates the first dynamic import(...) expression in node.
func findImportCall(node syntax.Node) *syntax.ImportCall {
	if node == nil {
		return nil
	}
	var found *syntax.ImportCall
	syntax.Inspect(node, func(n syntax.Node) bool {
		if found != nil || n == nil {
			return false
		}
		if ic, ok := n.(*syntax.ImportCall); ok {
			found = ic
			return false
		}
		return true
	})
	return found
}

// containsDirectAwait reports whether node contains an await expression in the
// current function scope (excluding awaits inside nested functions or classes).
func containsDirectAwait(node syntax.Node) bool {
	if node == nil {
		return false
	}
	found := false
	syntax.Inspect(node, func(n syntax.Node) bool {
		if found || n == nil {
			return false
		}
		switch n.(type) {
		case *syntax.AwaitExpr:
			found = true
			return false
		case *syntax.Function, *syntax.Class:
			return false
		}
		return true
	})
	return found
}

// containsDirectAwaitOrForAwait reports whether node contains an await or
// for-await-of in the current function scope (excluding nested functions and
// classes).
func containsDirectAwaitOrForAwait(node syntax.Node) bool {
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
			found = true
			return false
		case *syntax.ForInOfStmt:
			if s.Of && s.Await {
				found = true
				return false
			}
		case *syntax.Function, *syntax.Class:
			return false
		}
		return true
	})
	return found
}

// containsTopLevelBareReturn reports whether node contains a bare `return;`
// statement belonging to the enclosing turn wrapper (excluding nested functions
// and classes).
func containsTopLevelBareReturn(node syntax.Node) bool {
	if node == nil {
		return false
	}
	found := false
	syntax.Inspect(node, func(n syntax.Node) bool {
		if found || n == nil {
			return false
		}
		switch s := n.(type) {
		case *syntax.ReturnStmt:
			if s.Result == nil {
				found = true
				return false
			}
		case *syntax.Function, *syntax.Class:
			return false
		}
		return true
	})
	return found
}
