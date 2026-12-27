package engine

import (
	"fmt"
	"strconv"

	"github.com/MoeForge/moejs/syntax"
)

// A with proxy may claim every identifier, including names that cannot
// occur in JS source or fresh internal identifiers. Bind the await guard
// and its synchronous thunk unwrapper as lexical consts inside the object
// environment:
//
//	with (source) {
//	  const <guardIdent> = (function () { return this })()["<doro:await>"], <unwrapIdent> = f => f();
//	  <original body>
//	}
//
// with is only valid in sloppy mode. An unbound ordinary function gets
// the VM global as its receiver without resolving any identifiers through
// the with object or its Proxy traps. Keep the original with object intact,
// including method receivers and Proxy traps for user names.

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

// containsAwaitOrForAwait reports whether node contains any await expression,
// for-await-of loop, async return expression, or nested async function that
// references guardIdent at any nesting depth.
func containsAwaitOrForAwait(node syntax.Node) bool {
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
		case *syntax.ReturnStmt:
			if s.Result != nil {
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

// wrapWithAwaitGuard wraps a sloppy-mode with statement body in a block that
// lexically binds guardIdent and unwrapIdent from globalThis[awaitGuardName],
// shadowing any Proxy traps on the with object without adding leading newlines.
func wrapWithAwaitGuard(bodySrc, guardIdent, unwrapIdent string) string {
	return fmt.Sprintf(
		"{const %s=(function(){return this})()[%s],%s=f=>f();%s}",
		guardIdent,
		strconv.Quote(awaitGuardName),
		unwrapIdent,
		bodySrc,
	)
}
