package console

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// InputKind classifies a complete user submission into empty, comment-only
// (sugar for doro.ask), pure JS code, or mixed code + comments.
type InputKind int

const (
	InputEmpty InputKind = iota
	InputCommentOnly
	InputCode
	InputMixed
)

// String returns a human-readable name for InputKind.
func (k InputKind) String() string {
	switch k {
	case InputEmpty:
		return "empty"
	case InputCommentOnly:
		return "comment_only"
	case InputCode:
		return "code"
	case InputMixed:
		return "mixed"
	default:
		return "unknown"
	}
}

// InputClassification describes whether a submitted buffer is empty, comment-only
// (triggering doro.ask sugar), pure code, or mixed code and comments.
type InputClassification struct {
	Kind InputKind
	// CommentText holds the normalized text extracted from comment tokens when
	// Kind is InputCommentOnly (or any comments found in InputMixed).
	CommentText string
}

// HasTrailingLineContinuation reports whether line ends with an unescaped
// backslash (ignoring trailing spaces and tabs).
func HasTrailingLineContinuation(line string) bool {
	trimmedRight := strings.TrimRight(line, " \t\r")
	if !strings.HasSuffix(trimmedRight, `\`) {
		return false
	}
	count := 0
	for i := len(trimmedRight) - 1; i >= 0 && trimmedRight[i] == '\\'; i-- {
		count++
	}
	return count%2 == 1
}

// StripTrailingLineContinuation removes a single unescaped trailing backslash
// (and any spaces/tabs after it) when HasTrailingLineContinuation is true.
func StripTrailingLineContinuation(line string) (string, bool) {
	if !HasTrailingLineContinuation(line) {
		return line, false
	}
	trimmedRight := strings.TrimRight(line, " \t\r")
	return trimmedRight[:len(trimmedRight)-1], true
}

type lexState int

const (
	lexNormal lexState = iota
	lexSingleQuote
	lexDoubleQuote
	lexTemplate
	lexLineComment
	lexBlockComment
	lexRegex
)

// IsIncompleteJS inspects src and reports whether the line editor should
// continue reading on the next line with the `· ` continuation prompt.
//
// It returns true for:
//   - unclosed (), [], or {}
//   - unclosed single-quoted, double-quoted, or template string literals
//   - unclosed /* block comments
//   - trailing binary/assignment/member/arrow/comma operators expecting an operand
//
// It returns false immediately for:
//   - unmatched closing delimiters (so syntax errors are reported instead of hanging)
//   - comment-only inputs such as `// ask doro` or complete `/* ... */`
//   - complete JS statements and expressions (including postfix `++`/`--`)
func IsIncompleteJS(src string) bool {
	return scanIncompleteJS(src, true)
}

// IsUnclosedBlockJS reports whether src has unclosed delimiters (`()`, `[]`, `{}`),
// an unclosed template literal, or an unclosed `/* ... */` block comment.
// Unlike IsIncompleteJS, unclosed single/double-quoted strings terminate at newline
// and trailing operators/headers do not trigger continuation, preserving strict
// line-oriented submission boundaries (e.g. `doro repl --json`).
func IsUnclosedBlockJS(src string) bool {
	return scanIncompleteJS(src, false)
}

func scanIncompleteJS(src string, interactive bool) bool {
	state := lexNormal
	parenDepth := 0
	bracketDepth := 0
	braceDepth := 0

	// Stack of brace depths where each `${` inside a template literal began.
	var templateExprBraces []int

	// Heuristic tracking whether `/` starts a regex literal vs division.
	canStartRegex := true
	inRegexClass := false

	// Tracks whether the last significant (non-whitespace, non-comment) token
	// requires a continuation expression on the next line.
	lastTokenContinues := false
	// Tracks whether the previous token was `.` or `?.` so property names like
	// `obj.delete` or `obj.in` are not mistaken for continuation keywords.
	prevWasDot := false
	// Tracks control-flow/function headers whose matching `)` still expects a body
	// (e.g., `if (x)`, `for (...)`, `while (cond)`, `function f()`, `catch (e)`).
	pendingHeaderParen := false
	headerCanHaveName := false
	var parenIsHeader []bool
	// Tracks `do { ... } while (cond)` so the trailing `while (...)` completes.
	pendingDo := false
	doBlockDepth := -1
	expectingDoWhile := false

	n := len(src)
	for i := 0; i < n; i++ {
		c := src[i]

		switch state {
		case lexLineComment:
			if c == '\n' {
				state = lexNormal
			}
			continue

		case lexBlockComment:
			if c == '*' && i+1 < n && src[i+1] == '/' {
				i++
				state = lexNormal
			}
			continue

		case lexSingleQuote:
			if c == '\\' {
				if i+1 < n {
					i++
				}
				continue
			}
			if c == '\'' || (!interactive && c == '\n') {
				state = lexNormal
				canStartRegex = false
				lastTokenContinues = false
			}
			continue

		case lexDoubleQuote:
			if c == '\\' {
				if i+1 < n {
					i++
				}
				continue
			}
			if c == '"' || (!interactive && c == '\n') {
				state = lexNormal
				canStartRegex = false
				lastTokenContinues = false
			}
			continue

		case lexRegex:
			if c == '\\' {
				if i+1 < n {
					i++
				}
				continue
			}
			if c == '\n' {
				state = lexNormal
				inRegexClass = false
				canStartRegex = false
				lastTokenContinues = false
				continue
			}
			if inRegexClass {
				if c == ']' {
					inRegexClass = false
				}
				continue
			}
			if c == '[' {
				inRegexClass = true
				continue
			}
			if c == '/' {
				state = lexNormal
				canStartRegex = false
				lastTokenContinues = false
				// Consume optional regex flags (e.g., g, i, m, u, s, y).
				for i+1 < n && ((src[i+1] >= 'a' && src[i+1] <= 'z') || (src[i+1] >= 'A' && src[i+1] <= 'Z')) {
					i++
				}
			}
			continue

		case lexTemplate:
			if c == '\\' {
				if i+1 < n {
					i++
				}
				continue
			}
			if c == '`' {
				state = lexNormal
				canStartRegex = false
				lastTokenContinues = false
				continue
			}
			if c == '$' && i+1 < n && src[i+1] == '{' {
				i++
				braceDepth++
				templateExprBraces = append(templateExprBraces, braceDepth)
				state = lexNormal
				canStartRegex = true
				lastTokenContinues = true
			}
			continue
		}

		// lexNormal
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			continue
		}

		if c == '/' && i+1 < n {
			next := src[i+1]
			if next == '/' {
				i++
				state = lexLineComment
				continue
			}
			if next == '*' {
				i++
				state = lexBlockComment
				continue
			}
		}

		switch c {
		case '\'':
			state = lexSingleQuote
			prevWasDot = false
			continue
		case '"':
			state = lexDoubleQuote
			prevWasDot = false
			continue
		case '`':
			state = lexTemplate
			prevWasDot = false
			continue
		case '/':
			prevWasDot = false
			if canStartRegex {
				state = lexRegex
				inRegexClass = false
			} else {
				// Division or /=
				if i+1 < n && src[i+1] == '=' {
					i++
				}
				canStartRegex = true
				lastTokenContinues = true
			}
			continue
		case '(':
			parenDepth++
			parenIsHeader = append(parenIsHeader, pendingHeaderParen)
			pendingHeaderParen = false
			headerCanHaveName = false
			expectingDoWhile = false
			canStartRegex = true
			lastTokenContinues = true
			prevWasDot = false
			continue
		case ')':
			parenDepth--
			if parenDepth < 0 {
				return false
			}
			isHeader := false
			if len(parenIsHeader) > 0 {
				isHeader = parenIsHeader[len(parenIsHeader)-1]
				parenIsHeader = parenIsHeader[:len(parenIsHeader)-1]
			}
			canStartRegex = false
			lastTokenContinues = isHeader
			prevWasDot = false
			pendingHeaderParen = false
			headerCanHaveName = false
			continue
		case '[':
			bracketDepth++
			canStartRegex = true
			lastTokenContinues = true
			prevWasDot = false
			pendingHeaderParen = false
			headerCanHaveName = false
			expectingDoWhile = false
			continue
		case ']':
			bracketDepth--
			if bracketDepth < 0 {
				return false
			}
			canStartRegex = false
			lastTokenContinues = false
			prevWasDot = false
			pendingHeaderParen = false
			headerCanHaveName = false
			continue
		case '{':
			if pendingDo && doBlockDepth < 0 {
				doBlockDepth = braceDepth
				pendingDo = false
			}
			braceDepth++
			canStartRegex = true
			lastTokenContinues = true
			prevWasDot = false
			pendingHeaderParen = false
			headerCanHaveName = false
			expectingDoWhile = false
			continue
		case '}':
			prevWasDot = false
			pendingHeaderParen = false
			headerCanHaveName = false
			if len(templateExprBraces) > 0 && templateExprBraces[len(templateExprBraces)-1] == braceDepth {
				templateExprBraces = templateExprBraces[:len(templateExprBraces)-1]
				braceDepth--
				state = lexTemplate
				lastTokenContinues = false
				continue
			}
			braceDepth--
			if braceDepth < 0 {
				return false
			}
			if doBlockDepth >= 0 && braceDepth == doBlockDepth {
				doBlockDepth = -1
				expectingDoWhile = true
			}
			canStartRegex = true
			lastTokenContinues = false
			continue
		case ';':
			canStartRegex = true
			lastTokenContinues = false
			prevWasDot = false
			pendingHeaderParen = false
			headerCanHaveName = false
			expectingDoWhile = false
			continue
		}

		// Identifiers / keywords.
		if isJSIdentStart(c) {
			start := i
			_, size := utf8.DecodeRuneInString(src[i:])
			i += size - 1
			for i+1 < n {
				r, sz := utf8.DecodeRuneInString(src[i+1:])
				if !isJSIdentRunePart(r) {
					break
				}
				i += sz
			}
			word := src[start : i+1]
			if prevWasDot {
				canStartRegex = false
				lastTokenContinues = false
				prevWasDot = false
				pendingHeaderParen = false
				headerCanHaveName = false
				expectingDoWhile = false
			} else {
				canStartRegex = isRegexPrefixKeyword(word)
				lastTokenContinues = isContinuationKeyword(word)
				switch {
				case word == "do":
					pendingDo = true
					pendingHeaderParen = false
					headerCanHaveName = false
					expectingDoWhile = false
				case word == "while" && expectingDoWhile:
					expectingDoWhile = false
					pendingHeaderParen = false
					headerCanHaveName = false
				case isHeaderKeyword(word):
					pendingHeaderParen = true
					headerCanHaveName = (word == "function")
					expectingDoWhile = false
				case headerCanHaveName:
					// Keep pendingHeaderParen across a single function name (`function foo(...)`).
					headerCanHaveName = false
					expectingDoWhile = false
				default:
					pendingHeaderParen = false
					headerCanHaveName = false
					expectingDoWhile = false
				}
			}
			continue
		}

		// Numbers.
		if c >= '0' && c <= '9' {
			for i+1 < n && isJSNumberPart(src[i+1]) {
				i++
			}
			canStartRegex = false
			lastTokenContinues = false
			prevWasDot = false
			pendingHeaderParen = false
			headerCanHaveName = false
			expectingDoWhile = false
			continue
		}

		// Multi-character and single-character operators.
		op, consumed := scanJSOperator(src, i)
		if consumed > 0 {
			i += consumed - 1
			prevWasDot = (op == "." || op == "?.")
			// Keep pendingHeaderParen across generator `function* foo(...)`.
			if !(op == "*" && headerCanHaveName) {
				pendingHeaderParen = false
				headerCanHaveName = false
			}
			expectingDoWhile = false
			switch op {
			case "++", "--":
				// Postfix ++ / -- ends an expression cleanly; prefix ++ / -- before EOF
				// is uncommon, and treating ++/-- as non-continuing prevents hanging on `i++`.
				canStartRegex = false
				lastTokenContinues = false
			default:
				canStartRegex = true
				lastTokenContinues = isContinuationOperator(op)
			}
			continue
		}

		canStartRegex = true
		lastTokenContinues = false
		prevWasDot = false
		pendingHeaderParen = false
	}

	if state == lexBlockComment || state == lexTemplate {
		return true
	}
	if interactive && (state == lexSingleQuote || state == lexDoubleQuote) {
		return true
	}
	if parenDepth > 0 || bracketDepth > 0 || braceDepth > 0 {
		return true
	}
	return interactive && lastTokenContinues
}

// ClassifyInput inspects a complete JS input string and classifies it as empty,
// comment-only (doro.ask sugar), pure code, or mixed code and comments.
func ClassifyInput(src string) InputClassification {
	if strings.TrimSpace(src) == "" {
		return InputClassification{Kind: InputEmpty}
	}

	state := lexNormal
	hasCode := false
	hasComment := false
	canStartRegex := true
	inRegexClass := false
	braceDepth := 0
	var templateExprBraces []int

	var comments []string
	commentStart := 0

	n := len(src)
	for i := 0; i < n; i++ {
		c := src[i]

		switch state {
		case lexLineComment:
			if c == '\n' {
				comments = append(comments, strings.TrimSpace(src[commentStart:i]))
				state = lexNormal
			}
			continue

		case lexBlockComment:
			if c == '*' && i+1 < n && src[i+1] == '/' {
				comments = append(comments, cleanBlockComment(src[commentStart:i]))
				i++
				state = lexNormal
			}
			continue

		case lexSingleQuote:
			if c == '\\' && i+1 < n {
				i++
				continue
			}
			if c == '\'' || c == '\n' {
				state = lexNormal
				canStartRegex = false
			}
			continue

		case lexDoubleQuote:
			if c == '\\' && i+1 < n {
				i++
				continue
			}
			if c == '"' || c == '\n' {
				state = lexNormal
				canStartRegex = false
			}
			continue

		case lexTemplate:
			if c == '\\' && i+1 < n {
				i++
				continue
			}
			if c == '`' {
				state = lexNormal
				canStartRegex = false
				continue
			}
			if c == '$' && i+1 < n && src[i+1] == '{' {
				i++
				braceDepth++
				templateExprBraces = append(templateExprBraces, braceDepth)
				state = lexNormal
				canStartRegex = true
			}
			continue

		case lexRegex:
			if c == '\\' && i+1 < n {
				i++
				continue
			}
			if c == '\n' {
				state = lexNormal
				inRegexClass = false
				canStartRegex = false
				continue
			}
			if inRegexClass {
				if c == ']' {
					inRegexClass = false
				}
				continue
			}
			if c == '[' {
				inRegexClass = true
				continue
			}
			if c == '/' {
				state = lexNormal
				canStartRegex = false
			}
			continue
		}

		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			continue
		}

		if c == '/' && i+1 < n {
			if src[i+1] == '/' {
				hasComment = true
				i++
				commentStart = i + 1
				state = lexLineComment
				continue
			}
			if src[i+1] == '*' {
				hasComment = true
				i++
				commentStart = i + 1
				state = lexBlockComment
				continue
			}
		}

		hasCode = true
		switch c {
		case '\'':
			state = lexSingleQuote
		case '"':
			state = lexDoubleQuote
		case '`':
			state = lexTemplate
		case '/':
			if canStartRegex {
				state = lexRegex
				inRegexClass = false
			} else {
				canStartRegex = true
			}
		case ')', ']':
			canStartRegex = false
		case '{':
			braceDepth++
			canStartRegex = true
		case '}':
			if len(templateExprBraces) > 0 && templateExprBraces[len(templateExprBraces)-1] == braceDepth {
				templateExprBraces = templateExprBraces[:len(templateExprBraces)-1]
				braceDepth--
				state = lexTemplate
				continue
			}
			if braceDepth > 0 {
				braceDepth--
			}
			canStartRegex = true
		default:
			if isJSIdentStart(c) {
				start := i
				_, size := utf8.DecodeRuneInString(src[i:])
				i += size - 1
				for i+1 < n {
					r, sz := utf8.DecodeRuneInString(src[i+1:])
					if !isJSIdentRunePart(r) {
						break
					}
					i += sz
				}
				canStartRegex = isRegexPrefixKeyword(src[start : i+1])
			} else if c >= '0' && c <= '9' {
				for i+1 < n && (isJSNumberPart(src[i+1]) || unicode.IsDigit(rune(src[i+1]))) {
					i++
				}
				canStartRegex = false
			} else {
				canStartRegex = true
			}
		}
	}

	if state == lexLineComment {
		comments = append(comments, strings.TrimSpace(src[commentStart:]))
	} else if state == lexBlockComment {
		comments = append(comments, cleanBlockComment(src[commentStart:]))
	}

	joined := joinNonEmpty(comments)
	switch {
	case !hasCode && hasComment:
		return InputClassification{Kind: InputCommentOnly, CommentText: joined}
	case hasCode && hasComment:
		return InputClassification{Kind: InputMixed, CommentText: joined}
	case hasCode:
		return InputClassification{Kind: InputCode}
	default:
		return InputClassification{Kind: InputEmpty}
	}
}

func cleanBlockComment(raw string) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var out []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		trimmed = strings.TrimPrefix(trimmed, "*")
		trimmed = strings.TrimSpace(trimmed)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return strings.Join(out, "\n")
}

func joinNonEmpty(parts []string) string {
	var out []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n")
}

func isRegexPrefixKeyword(word string) bool {
	switch word {
	case "return", "throw", "case", "in", "of", "instanceof", "typeof", "void", "delete", "new", "await", "yield", "else", "do":
		return true
	default:
		return false
	}
}

func isHeaderKeyword(word string) bool {
	switch word {
	case "if", "for", "while", "switch", "catch", "with", "function":
		return true
	default:
		return false
	}
}

func isContinuationKeyword(word string) bool {
	switch word {
	case "const", "let", "var", "function", "class", "new", "typeof", "void", "delete",
		"in", "instanceof", "await", "else", "try", "finally", "do", "import", "export", "extends":
		return true
	default:
		return false
	}
}

func scanJSOperator(src string, i int) (string, int) {
	rem := src[i:]
	for _, op := range []string{
		">>>=",
		"===", "!==", ">>>", "**=", "<<=", ">>=", "&&=", "||=", "??=", "...",
		"==", "!=", "<=", ">=", "&&", "||", "??", "**", "<<", ">>", "=>", "?.", "++", "--",
		"+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=",
	} {
		if strings.HasPrefix(rem, op) {
			return op, len(op)
		}
	}
	switch src[i] {
	case '+', '-', '*', '%', '=', '<', '>', '&', '|', '^', '~', '!', '?', ':', ',', '.':
		return src[i : i+1], 1
	default:
		return "", 0
	}
}

func isContinuationOperator(op string) bool {
	switch op {
	case "+", "-", "*", "/", "%", "**",
		"=", "+=", "-=", "*=", "/=", "%=", "**=", "<<=", ">>=", ">>>=", "&=", "|=", "^=", "&&=", "||=", "??=",
		"==", "===", "!=", "!==", "<", "<=", ">", ">=",
		"&&", "||", "??", "&", "|", "^", "<<", ">>", ">>>",
		"?", ":", ",", ".", "?.", "=>", "...", "~", "!":
		return true
	default:
		return false
	}
}
