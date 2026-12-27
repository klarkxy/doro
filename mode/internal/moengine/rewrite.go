// Baseline MoeJS AST turn compiler & rewriter for Wave 1 (#348).
// Uses github.com/MoeForge/moejs/syntax (pure AST, zero regex parsing).
// TODO(#347): complete full REPL AST rewriter (destructuring, nested var, with, for-await, arguments safety, directive prologues, exact positions) in #347.
package moengine

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/syntax"
)

const (
	wrapperHeader  = "(async function(inputs,__doro_def,__doro_var,__doro_no_result,__doro_await){\n"
	wrapperFooter  = "\n})"
	awaitGuardName = "<doro:await>"
)

// RewrittenProgram holds the compiled MoeJS Script and metadata for line mapping.
type RewrittenProgram struct {
	Script    *moejs.Script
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

	parsed, err := syntax.ParseScript(filename, wrapped, syntax.Options{})
	if err != nil {
		return nil, mapSyntaxError(filename, userLineCount, err)
	}

	// Guard against unbalanced braces escaping the async wrapper.
	if len(parsed.Body) != 1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (wrapper boundary violation)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	exprStmt, ok := parsed.Body[0].(*syntax.ExprStmt)
	if !ok {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected top-level structure",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}
	fnLit, ok := exprStmt.X.(*syntax.Function)
	if !ok || !fnLit.IsAsync || fnLit.Body == nil || len(fnLit.Params) != 5 ||
		fnLit.Body.Pos != len(wrapperHeader)-2 || fnLit.Body.End != len(wrapped)-1 {
		return nil, &EvalError{
			Kind:     ErrKindSyntax,
			Message:  "unexpected token (wrapper boundary mismatch)",
			Filename: filename,
			Line:     1,
			Column:   1,
		}
	}

	rewritten := rewriteTopLevelBaseline(wrapped, fnLit)

	compiled, err := moejs.CompileScript(filename, rewritten)
	if err != nil {
		return nil, mapSyntaxError(filename, userLineCount, err)
	}

	res := &RewrittenProgram{
		Script:    compiled,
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

type spanEdit struct {
	pos  int
	end  int
	text string
}

func rewriteTopLevelBaseline(wrapped string, fnLit *syntax.Function) string {
	body := fnLit.Body.Body
	lastMeaningful := -1
	for i := len(body) - 1; i >= 0; i-- {
		if _, isEmpty := body[i].(*syntax.EmptyStmt); !isEmpty {
			lastMeaningful = i
			break
		}
	}

	var edits []spanEdit
	var hoistedVars []string
	varSeen := make(map[string]struct{})
	addVar := func(name string) {
		if _, ok := varSeen[name]; !ok {
			varSeen[name] = struct{}{}
			hoistedVars = append(hoistedVars, name)
		}
	}

	// Preserve leading directive prologue (e.g. "use strict") when followed by more statements.
	startIdx := 0
	for startIdx < len(body) && startIdx < lastMeaningful {
		es, ok := body[startIdx].(*syntax.ExprStmt)
		if !ok {
			break
		}
		if _, isStr := es.X.(*syntax.StringLit); !isStr {
			break
		}
		startIdx++
	}

	returnsValue := false
	for i := startIdx; i < len(body); i++ {
		stmt := body[i]
		switch s := stmt.(type) {
		case *syntax.FuncDecl:
			if s.Func != nil && s.Func.Name != nil {
				src := rewriteSubtree(wrapped, s.Pos, s.End)
				edits = append(edits, spanEdit{
					pos:  s.Pos,
					end:  s.End,
					text: fmt.Sprintf("__doro_def(%s, (%s), false);", strconv.Quote(s.Func.Name.Name), src),
				})
			}
		case *syntax.ClassDecl:
			if s.Class != nil && s.Class.Name != nil {
				src := rewriteSubtree(wrapped, s.Pos, s.End)
				edits = append(edits, spanEdit{
					pos:  s.Pos,
					end:  s.End,
					text: fmt.Sprintf("__doro_def(%s, (%s), false);", strconv.Quote(s.Class.Name.Name), src),
				})
			}
		case *syntax.VarDecl:
			isConst := s.Kind == syntax.DeclConst
			isVar := s.Kind == syntax.DeclVar
			var parts []string
			for _, d := range s.Decls {
				if ident, ok := d.Target.(*syntax.Ident); ok {
					if isVar {
						addVar(ident.Name)
						if d.Init != nil {
							initSrc := rewriteExprText(wrapped, d.Init)
							parts = append(parts, fmt.Sprintf("%s = (%s)", ident.Name, initSrc))
						}
					} else {
						initSrc := "undefined"
						if d.Init != nil {
							initSrc = rewriteExprText(wrapped, d.Init)
						}
						parts = append(parts, fmt.Sprintf("__doro_def(%s, (%s), %t)", strconv.Quote(ident.Name), initSrc, isConst))
					}
				}
			}
			if len(parts) > 0 {
				edits = append(edits, spanEdit{
					pos:  s.Pos,
					end:  s.End,
					text: preserveNewlines(wrapped[s.Pos:s.End], strings.Join(parts, "; ")+";"),
				})
			} else if isVar {
				edits = append(edits, spanEdit{
					pos:  s.Pos,
					end:  s.End,
					text: preserveNewlines(wrapped[s.Pos:s.End], ";"),
				})
			}
		case *syntax.ExprStmt:
			if i == lastMeaningful {
				if _, isAssign := s.X.(*syntax.AssignExpr); !isAssign {
					exprSrc := rewriteExprText(wrapped, s.X)
					edits = append(edits, spanEdit{
						pos:  s.Pos,
						end:  s.End,
						text: preserveNewlines(wrapped[s.Pos:s.End], "return ("+exprSrc+");"),
					})
					returnsValue = true
					continue
				}
			}
			edits = append(edits, collectBodyEdits(wrapped, stmt)...)
		default:
			edits = append(edits, collectBodyEdits(wrapped, stmt)...)
		}
	}

	// Apply inner edits right-to-left.
	slices.SortFunc(edits, func(a, b spanEdit) int {
		if a.pos != b.pos {
			return b.pos - a.pos
		}
		return b.end - a.end
	})
	out := wrapped
	lastPos := len(out) + 1
	for _, ed := range edits {
		if ed.end > lastPos {
			continue
		}
		out = out[:ed.pos] + ed.text + out[ed.end:]
		lastPos = ed.pos
	}

	// Insert hoisted __doro_var calls right after wrapperHeader (on same line to preserve line numbers).
	if len(hoistedVars) > 0 {
		var prefix strings.Builder
		for _, name := range hoistedVars {
			prefix.WriteString("__doro_var(")
			prefix.WriteString(strconv.Quote(name))
			prefix.WriteString(");")
		}
		insertAt := len(wrapperHeader)
		out = out[:insertAt] + prefix.String() + out[insertAt:]
	}

	if !returnsValue {
		insertAt := len(out) - len(wrapperFooter)
		out = out[:insertAt] + ";return __doro_no_result;" + out[insertAt:]
	}
	return out
}

func collectBodyEdits(wrapped string, root syntax.Node) []spanEdit {
	var edits []spanEdit
	inNestedFunc := 0
	var walk func(n syntax.Node)
	walk = func(n syntax.Node) {
		if n == nil {
			return
		}
		switch node := n.(type) {
		case *syntax.Function:
			inNestedFunc++
			syntax.Inspect(node.Body, func(c syntax.Node) bool {
				if c == nil || c == node.Body {
					return true
				}
				if aw, ok := c.(*syntax.AwaitExpr); ok {
					p, e := aw.X.Range()
					edits = append(edits, spanEdit{
						pos:  p,
						end:  e,
						text: "__doro_await(" + wrapped[p:e] + ")",
					})
					return false
				}
				return true
			})
			inNestedFunc--
			return
		case *syntax.ReturnStmt:
			if inNestedFunc == 0 && node.Result == nil {
				edits = append(edits, spanEdit{
					pos:  node.Pos,
					end:  node.End,
					text: preserveNewlines(wrapped[node.Pos:node.End], "return __doro_no_result;"),
				})
				return
			}
		case *syntax.AwaitExpr:
			p, e := node.X.Range()
			edits = append(edits, spanEdit{
				pos:  p,
				end:  e,
				text: "__doro_await(" + wrapped[p:e] + ")",
			})
			return
		}
		syntax.Inspect(n, func(c syntax.Node) bool {
			if c == nil || c == n {
				return true
			}
			switch c.(type) {
			case *syntax.Function, *syntax.ReturnStmt, *syntax.AwaitExpr:
				walk(c)
				return false
			}
			return true
		})
	}
	walk(root)
	return edits
}

func rewriteExprText(wrapped string, expr syntax.Expr) string {
	p, e := expr.Range()
	return rewriteSubtree(wrapped, p, e)
}

func rewriteSubtree(wrapped string, pos, end int) string {
	return wrapped[pos:end]
}

func preserveNewlines(orig, replacement string) string {
	origLines := strings.Count(orig, "\n")
	replLines := strings.Count(replacement, "\n")
	if origLines > replLines {
		return replacement + strings.Repeat("\n", origLines-replLines)
	}
	return replacement
}

func countUserLines(code string) int {
	if code == "" {
		return 1
	}
	return strings.Count(code, "\n") + 1
}

// mapWrapperLine maps a 1-based line number from wrapped source back to 1-based user source.
func mapWrapperLine(wrapperLine, userLineCount int) int {
	if wrapperLine <= 0 {
		return 0
	}
	ln := wrapperLine - 1
	if ln < 1 {
		ln = 1
	}
	if userLineCount > 0 && ln > userLineCount {
		ln = userLineCount
	}
	return ln
}

func mapSyntaxError(filename string, userLineCount int, err error) *EvalError {
	if se, ok := err.(*moejs.SyntaxError); ok {
		return &EvalError{
			Kind:     ErrKindSyntax,
			Message:  se.Message,
			Filename: filename,
			Line:     mapWrapperLine(se.Line, userLineCount),
			Column:   se.Column,
			Cause:    se,
		}
	}
	if se, ok := err.(*syntax.Error); ok {
		return &EvalError{
			Kind:     ErrKindSyntax,
			Message:  se.Message(),
			Filename: filename,
			Line:     mapWrapperLine(se.Line, userLineCount),
			Column:   se.Col,
			Cause:    se,
		}
	}
	return &EvalError{
		Kind:     ErrKindSyntax,
		Message:  err.Error(),
		Filename: filename,
		Line:     1,
		Column:   1,
		Cause:    err,
	}
}
