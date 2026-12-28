package console

import "testing"

func TestIsIncompleteJS(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want bool
	}{
		// Complete expressions & statements
		{name: "simple_expr", src: "1 + 2", want: false},
		{name: "complete_call", src: `console.log("你好")`, want: false},
		{name: "complete_block", src: "function f(x) {\n  return x + 1;\n}", want: false},
		{name: "complete_template", src: "const s = `hello ${name}`", want: false},
		{name: "postfix_inc", src: "i++", want: false},
		{name: "postfix_dec", src: "i--", want: false},
		{name: "property_named_delete", src: "obj.delete", want: false},
		{name: "property_named_in", src: "obj?.in", want: false},
		{name: "complete_regex", src: "const r = /foo\\/bar/gi", want: false},
		{name: "unmatched_close_paren_no_hang", src: "foo)", want: false},
		{name: "unmatched_close_brace_no_hang", src: "foo}", want: false},
		{name: "unmatched_close_bracket_no_hang", src: "foo]", want: false},

		// Comment-only inputs submit immediately for doro.ask sugar
		{name: "line_comment_only", src: "// 修一下 parser，别改公开签名", want: false},
		{name: "line_comment_trailing_plus", src: "// explain 1 +", want: false},
		{name: "complete_block_comment", src: "/* 请帮我看看测试为什么挂了 */", want: false},
		{name: "multiline_complete_block_comment", src: "/* 第一行\n   第二行 */", want: false},
		{name: "code_plus_comment", src: "const r = 1\n// 帮我看一下 r", want: false},

		// Incomplete delimiters
		{name: "open_brace", src: "const o = {", want: true},
		{name: "open_paren", src: "fn(1, 2", want: true},
		{name: "open_bracket", src: "const arr = [1, 2", want: true},
		{name: "open_block_comment", src: "/* 还没写完", want: true},

		// Unclosed strings & template literals
		{name: "unclosed_single_quote", src: "const s = 'hello", want: true},
		{name: "unclosed_double_quote", src: `const s = "你好`, want: true},
		{name: "unclosed_template", src: "const s = `第一行", want: true},
		{name: "unclosed_template_expr", src: "const s = `hello ${name", want: true},
		{name: "closed_template_expr_open_template", src: "const s = `hello ${name}", want: true},
		{name: "string_closed_on_second_line_no_hang", src: "const s = \"hello\nworld\"", want: false},

		// Trailing operators & keywords expecting continuation
		{name: "trailing_plus", src: "1 +", want: true},
		{name: "trailing_assign", src: "const x =", want: true},
		{name: "trailing_and", src: "a &&", want: true},
		{name: "trailing_or", src: "a ||", want: true},
		{name: "trailing_nullish", src: "a ??", want: true},
		{name: "trailing_arrow", src: "const f = (x) =>", want: true},
		{name: "trailing_dot", src: "r.", want: true},
		{name: "trailing_optional_chain", src: "r?.", want: true},
		{name: "trailing_comma", src: "const a = 1,", want: true},
		{name: "trailing_ternary_q", src: "cond ?", want: true},
		{name: "trailing_ternary_colon", src: "cond ? a :", want: true},
		{name: "trailing_operator_with_comment", src: "1 + // next line", want: true},
		{name: "trailing_await", src: "await", want: true},

		// Control-flow / function headers ending in `)` continue with `· `
		{name: "if_header_needs_body", src: "if (x)", want: true},
		{name: "for_header_needs_body", src: "for (let i = 0; i < 3; i++)", want: true},
		{name: "while_header_needs_body", src: "while (cond)", want: true},
		{name: "function_header_needs_body", src: "function f()", want: true},
		{name: "generator_header_needs_body", src: "function* gen(a)", want: true},
		{name: "if_single_line_complete", src: "if (x) foo()", want: false},
		{name: "do_while_complete", src: "do { x++ } while (x < 3)", want: false},

		// Contextual identifier `of` must not hang submission
		{name: "identifier_of_assign", src: "x = of", want: false},
		{name: "identifier_of_return", src: "return of", want: false},
		{name: "for_of_open_paren", src: "for (const x of", want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsIncompleteJS(tc.src); got != tc.want {
				t.Fatalf("IsIncompleteJS(%q) = %v, want %v", tc.src, got, tc.want)
			}
		})
	}
}

func TestClassifyInput(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		wantKind InputKind
		wantText string
	}{
		{name: "empty", src: "   \n\t  ", wantKind: InputEmpty},
		{name: "single_line_comment", src: "// 修一下 parser", wantKind: InputCommentOnly, wantText: "修一下 parser"},
		{name: "multi_line_comments", src: "// 第一条\n// 第二条", wantKind: InputCommentOnly, wantText: "第一条\n第二条"},
		{name: "block_comment", src: "/* 检查测试\n * 别改签名\n */", wantKind: InputCommentOnly, wantText: "检查测试\n别改签名"},
		{name: "pure_code", src: "const x = 1 + 2", wantKind: InputCode},
		{name: "mixed_code_and_comment", src: "const r = 1\n// 分析这个结果", wantKind: InputMixed, wantText: "分析这个结果"},
		{name: "template_expr_comment", src: "const s = `${/* 备注 */ 1}`", wantKind: InputMixed, wantText: "备注"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyInput(tc.src)
			if got.Kind != tc.wantKind {
				t.Fatalf("Kind = %v, want %v", got.Kind, tc.wantKind)
			}
			if got.CommentText != tc.wantText {
				t.Fatalf("CommentText = %q, want %q", got.CommentText, tc.wantText)
			}
		})
	}
}
