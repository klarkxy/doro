package engine

import (
	"errors"
	"testing"
)

func TestWithBodyDeclarationRemainsInvalid(t *testing.T) {
	for _, source := range []string{
		"(function () { with ({}) function bad() {} })()",
		"(async () => { with ({}) async function bad() { await 1 } })()",
	} {
		_, turnErr := CompileTurn("with.js", source)
		_, _, moduleErr := compileCJSModule("with.js", source)
		for entry, err := range map[string]error{"turn": turnErr, "CommonJS": moduleErr} {
			var ev *EvalError
			if !errors.As(err, &ev) || ev.Kind != ErrKindSyntax || ev.Line != 1 {
				t.Errorf("%s compiled %q, want syntax error on line 1, got %v", entry, source, err)
			}
		}
	}
}
