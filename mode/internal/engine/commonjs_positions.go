package engine

import (
	"reflect"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/file"
)

// Parse in function context (including top-level return), then compile
// against the original file. goja records one-based file.Idx fields as
// offsets in Program.File, including for closures and lazy Error.stack.
// Function source strings are already correct and must stay intact.
func rebaseCommonJS(program *ast.Program, fn *ast.FunctionLiteral, source string) {
	program.File = file.NewFile(program.File.Name(), source, 1)

	// goja has no AST visitor. Only adjust file.Idx, never other integers
	// such as literal values. Declaration lists share nodes with the body.
	seen := make(map[any]bool)
	var visit func(reflect.Value)
	visit = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Interface:
			visit(v.Elem())
		case reflect.Pointer:
			if v.IsNil() || seen[v.Interface()] {
				return
			}
			seen[v.Interface()] = true
			visit(v.Elem())
		case reflect.Struct:
			if v.Type().PkgPath() != reflect.TypeFor[ast.Program]().PkgPath() {
				return
			}
			for i := range v.NumField() {
				visit(v.Field(i))
			}
		case reflect.Slice:
			for i := range v.Len() {
				visit(v.Index(i))
			}
		case reflect.Int:
			if v.Type() == reflect.TypeFor[file.Idx]() && v.Int() > 0 {
				// Preserve zero (absent) and anchor synthetic tokens at 1.
				v.SetInt(max(1, v.Int()-int64(len(cjsWrapperHeader))))
			}
		}
	}
	visit(reflect.ValueOf(fn))
}
