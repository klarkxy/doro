// Adapted from the deepui-lang wire syntax of dsh-deep-view. Only data,
// named references, numeric formulas and known component constructors are
// accepted. The existing MoeJS parser is used for syntax only.
package deepview

import (
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moejs/syntax"
)

type document struct {
	src          string
	defs         map[string]syntax.Expr
	active       map[string]bool
	used         map[string]bool
	steps, bytes int
}

func compile(src string) ([]byte, error) {
	lines := strings.Split(src, "\n")
	if len(lines) > 256 {
		return nil, errUnsupported
	}
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			lines[i] = ""
		}
	}
	joined := strings.Join(lines, "\n")
	script, err := syntax.ParseScript("deepui", joined, syntax.Options{})
	if err != nil || len(script.Body) > 64 {
		return nil, errUnsupported
	}
	d := document{src: joined, defs: map[string]syntax.Expr{}, active: map[string]bool{}, used: map[string]bool{}, steps: 4096, bytes: MaxBytes}
	for _, s := range script.Body {
		st, ok := s.(*syntax.ExprStmt)
		if !ok {
			return nil, errUnsupported
		}
		as, ok := st.X.(*syntax.AssignExpr)
		if !ok || as.Op != syntax.Assign || as.ParenTarget {
			return nil, errUnsupported
		}
		id, ok := as.Target.(*syntax.Ident)
		if !ok || d.defs[id.Name] != nil || !name(id.Name) {
			return nil, errUnsupported
		}
		d.defs[id.Name] = as.Value
	}
	root, ok := d.resolve("root", 0)
	if !ok {
		return nil, errUnsupported
	}
	out := map[string]any{"view": root}
	if d.defs["title"] != nil {
		title, ok := d.resolve("title", 0)
		if !ok {
			return nil, errUnsupported
		}
		out["title"] = title
	}
	// An unused declaration can hide unsupported components or calls.
	// Keep all source visible in that case.
	if len(d.used) != len(d.defs) {
		return nil, errUnsupported
	}
	return json.Marshal(out)
}

func (d *document) resolve(key string, depth int) (any, bool) {
	x := d.defs[key]
	if x == nil || d.active[key] {
		return nil, false
	}
	d.active[key] = true
	d.used[key] = true
	value, ok := d.read(x, depth+1)
	delete(d.active, key)
	return value, ok
}

func (d *document) read(x syntax.Expr, depth int) (any, bool) {
	d.steps--
	if d.steps < 0 || depth > 24 {
		return nil, false
	}
	switch v := x.(type) {
	case *syntax.StringLit:
		d.bytes -= len(v.Value)
		return v.Value, d.bytes >= 0 && len(v.Value) <= maxText && utf8.ValidString(v.Value)
	case *syntax.NumberLit:
		if !finite(v.Value) {
			return nil, false
		}
		// Reject floating-point underflow literals (e.g. 1e-999 -> 0) for parity with JSON.
		if v.Value == 0 && v.Pos >= 0 && v.End <= len(d.src) && v.Pos < v.End {
			raw := strings.ToLower(d.src[v.Pos:v.End])
			mantissa, _, _ := strings.Cut(raw, "e")
			if strings.ContainsAny(mantissa, "123456789") {
				return nil, false
			}
		}
		return v.Value, true
	case *syntax.BoolLit:
		return v.Value, true
	case *syntax.Ident:
		return d.resolve(v.Name, depth)
	case *syntax.ArrayLit:
		return d.args(v.Elems, depth)
	case *syntax.ObjectLit:
		props := make(map[string]any)
		for _, p := range v.Props {
			if p.Computed || p.Kind != syntax.PropInit {
				return nil, false
			}
			var key string
			switch k := p.Key.(type) {
			case *syntax.Ident:
				key = k.Name
			case *syntax.StringLit:
				key = k.Value
			default:
				return nil, false
			}
			if !name(key) || props[key] != nil {
				return nil, false
			}
			d.bytes -= len(key)
			if d.bytes < 0 {
				return nil, false
			}
			value, ok := d.read(p.Value, depth+1)
			if !ok {
				return nil, false
			}
			props[key] = value
		}
		return props, true
	case *syntax.CallExpr:
		id, ok := v.Callee.(*syntax.Ident)
		if !ok || v.Optional {
			return nil, false
		}
		args, ok := d.args(v.Args, depth)
		if !ok {
			return nil, false
		}
		if fields, ok := positional[id.Name]; ok {
			return component(id.Name, fields, args)
		}
		return formula(id.Name, args)
	case *syntax.UnaryExpr:
		a, ok := d.number(v.X, depth+1)
		if !ok {
			return nil, false
		}
		switch v.Op {
		case syntax.Minus:
			return -a, true
		case syntax.Plus:
			return a, true
		}
	case *syntax.BinaryExpr:
		a, ok := d.number(v.X, depth+1)
		if !ok {
			return nil, false
		}
		b, ok := d.number(v.Y, depth+1)
		if !ok {
			return nil, false
		}
		var z float64
		switch v.Op {
		case syntax.Plus:
			z = a + b
		case syntax.Minus:
			z = a - b
		case syntax.Mul:
			z = a * b
		case syntax.Div:
			z = a / b
		case syntax.Rem:
			z = math.Mod(a, b)
		case syntax.Exp:
			z = math.Pow(a, b)
		default:
			return nil, false
		}
		return z, finite(z)
	}
	return nil, false
}

func (d *document) number(x syntax.Expr, depth int) (float64, bool) {
	v, ok := d.read(x, depth)
	n, isNumber := v.(float64)
	return n, ok && isNumber
}

func (d *document) args(exprs []syntax.Expr, depth int) ([]any, bool) {
	if len(exprs) > 64 {
		return nil, false
	}
	args := make([]any, 0, len(exprs))
	for _, x := range exprs {
		value, ok := d.read(x, depth+1)
		if !ok {
			return nil, false
		}
		args = append(args, value)
	}
	return args, true
}

var positional = map[string][]string{
	"Stack":    {"children"},
	"Row":      {"children"},
	"Tabs":     {"children"},
	"Text":     {"text", "tone"},
	"Badge":    {"text", "tone"},
	"Callout":  {"text", "tone"},
	"Metric":   {"label", "value", "unit", "tone", "caption"},
	"Progress": {"label", "percent", "tone", "caption"},
	"Chart":    {"kind", "categories", "series", "unit", "caption"},
	"Series":   {"name", "values"},
	"Table":    {"columns", "rows", "caption"},
	"Col":      {"key", "label", "format"},
	"Choice":   {"id", "label", "options"},
	"Input":    {"id", "label"},
	"Number":   {"id", "label", "value"},
	"Slider":   {"id", "label", "value", "min", "max"},
	"Toggle":   {"id", "label", "value"},
	"Options":  {"id", "options"},
	"Submit":   {"id", "label"},
	"Opt":      {"label", "value", "description"},
}

func component(kind string, fields []string, args []any) (any, bool) {
	out := map[string]any{}
	if kind != "Col" && kind != "Series" && kind != "Opt" {
		out["type"] = strings.ToLower(kind)
	}
	for i, v := range args {
		if named, ok := v.(map[string]any); ok && i == len(args)-1 {
			for k, x := range named {
				if out[k] != nil || strings.EqualFold(k, "type") {
					return nil, false
				}
				out[k] = x
			}
			continue
		}
		if i >= len(fields) {
			return nil, false
		}
		out[fields[i]] = v
	}
	return out, true
}

// The formula subset operates on finite numbers only. Multiplying a
// reference never grants access to host objects or other statements.
func formula(fn string, args []any) (any, bool) {
	if len(args) == 1 {
		if list, ok := args[0].([]any); ok {
			args = list
		}
	}
	if len(args) == 0 {
		return nil, false
	}
	var result float64
	for j, arg := range args {
		x, ok := arg.(float64)
		if !ok {
			return nil, false
		}
		switch fn {
		case "sum", "avg", "mean":
			result += x
		case "min":
			if j == 0 || x < result {
				result = x
			}
		case "max":
			if j == 0 || x > result {
				result = x
			}
		default:
			if len(args) != 1 {
				return nil, false
			}
			switch fn {
			case "abs":
				result = math.Abs(x)
			case "round":
				result = math.Floor(x)
				if x-result >= 0.5 {
					result++
				}
				if result == 0 {
					result = math.Copysign(0, x)
				}
			case "ceil":
				result = math.Ceil(x)
			case "floor":
				result = math.Floor(x)
			case "sqrt":
				result = math.Sqrt(x)
			default:
				return nil, false
			}
		}
	}
	if fn == "avg" || fn == "mean" {
		result /= float64(len(args))
	}
	return result, finite(result)
}
