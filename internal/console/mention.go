package console

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

var ignoredAtMentionTags = map[string]bool{
	"param":                    true,
	"returns":                  true,
	"return":                   true,
	"type":                     true,
	"typedef":                  true,
	"callback":                 true,
	"template":                 true,
	"deprecated":               true,
	"todo":                     true,
	"fixme":                    true,
	"note":                     true,
	"example":                  true,
	"see":                      true,
	"throws":                   true,
	"throw":                    true,
	"author":                   true,
	"link":                     true,
	"description":              true,
	"desc":                     true,
	"version":                  true,
	"license":                  true,
	"since":                    true,
	"class":                    true,
	"constructor":              true,
	"property":                 true,
	"prop":                     true,
	"override":                 true,
	"readonly":                 true,
	"namespace":                true,
	"extends":                  true,
	"augments":                 true,
	"implements":               true,
	"private":                  true,
	"public":                   true,
	"protected":                true,
	"internal":                 true,
	"memberof":                 true,
	"member":                   true,
	"default":                  true,
	"defaultvalue":             true,
	"global":                   true,
	"ignore":                   true,
	"suppress":                 true,
	"file":                     true,
	"fileoverview":             true,
	"module":                   true,
	"exports":                  true,
	"function":                 true,
	"func":                     true,
	"method":                   true,
	"var":                      true,
	"const":                    true,
	"enum":                     true,
	"interface":                true,
	"mixin":                    true,
	"mixes":                    true,
	"borrows":                  true,
	"fires":                    true,
	"emits":                    true,
	"listens":                  true,
	"event":                    true,
	"summary":                  true,
	"async":                    true,
	"generator":                true,
	"yields":                   true,
	"this":                     true,
	"abstract":                 true,
	"virtual":                  true,
	"static":                   true,
	"access":                   true,
	"alias":                    true,
	"lends":                    true,
	"requires":                 true,
	"tutorial":                 true,
	"variation":                true,
	"copyright":                true,
	"preserve":                 true,
	"ts-ignore":                true,
	"ts-expect-error":          true,
	"ts-nocheck":               true,
	"ts-check":                 true,
	"eslint-disable":           true,
	"eslint-enable":            true,
	"eslint-disable-next":      true,
	"eslint-disable-line":      true,
	"eslint-disable-next-line": true,
	"jsx":                      true,
	"jsxfrag":                  true,
	"jsxruntime":               true,
	"jsximportsource":          true,
}

// IsIgnoredAtMentionTag reports whether tag (case-insensitively) is a standard
// JSDoc, TypeScript, ESLint, or JSX annotation tag that should not be treated
// as an unknown @mention when no matching participant exists.
func IsIgnoredAtMentionTag(tag string) bool {
	return ignoredAtMentionTags[strings.ToLower(strings.TrimSpace(tag))]
}

// ParseAtMentionCandidate extracts a leading `@<name>` candidate and the
// remaining message body from text without applying the ignore-tag table or
// participant lookup. Only tokens shaped like a participant name (starting
// with a letter followed by letters, digits, '_', or '-') are matched;
// optional trailing `:`, `：`, `,`, or `，` punctuation on the token is stripped.
func ParseAtMentionCandidate(text string) (target, body string, ok bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "@") || len(trimmed) < 2 {
		return "", text, false
	}
	rest := trimmed[1:]
	end := 0
	for i, r := range rest {
		if unicode.IsSpace(r) {
			break
		}
		end = i + utf8.RuneLen(r)
	}
	if end == 0 {
		return "", text, false
	}
	// Strip optional trailing punctuation like ":" or "：" (e.g., "@gemini: check").
	candidate := strings.TrimRight(rest[:end], ":：,，")
	if candidate == "" {
		return "", text, false
	}
	// Only treat tokens shaped like a participant name as mentions (avoids emails or decorators).
	for i, r := range candidate {
		if i == 0 && !unicode.IsLetter(r) {
			return "", text, false
		}
		if i > 0 && !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
			return "", text, false
		}
	}
	msg := strings.TrimSpace(rest[end:])
	return candidate, msg, true
}

// AtMentionLookup provides caller-supplied participant predicates for
// ResolveAtMention so callers across window, TUI, and desktop can share the
// canonical disambiguation rules without import cycles.
type AtMentionLookup struct {
	// IsKnownParticipant reports whether name matches an active or previously
	// invited (departed) participant. Checked before the ignore-tag table (#463)
	// so an invited participant named e.g. "note" or "type" is never rerouted.
	IsKnownParticipant func(name string) bool
	// HasInvitedParticipants reports whether the session currently has at least
	// one invited participant beyond the primary agent. When false, unknown
	// non-ignored @name tokens are treated as ordinary prompt text.
	HasInvitedParticipants func() bool
}

// AtMentionResult describes the outcome of ResolveAtMention.
type AtMentionResult struct {
	Target     string
	Body       string
	HasMention bool
}

// ResolveAtMention parses text for a leading `@<name> <msg>` mention and
// applies the PR #463 participant-first disambiguation order:
//  1. Active or departed participants (lookup.IsKnownParticipant) take
//     precedence over the ignore-tag table (so `@note` routes to a participant
//     named `note`).
//  2. Unknown non-ignored `@name` tokens are treated as mentions only when the
//     session has invited participants (lookup.HasInvitedParticipants), so
//     multi-participant sessions reject unknown targets instead of misrouting
//     while single-agent sessions pass them through as ordinary prompt text.
//  3. Ignored tags without a matching participant are treated as ordinary text.
func ResolveAtMention(text string, lookup AtMentionLookup) AtMentionResult {
	cand, body, ok := ParseAtMentionCandidate(text)
	if !ok {
		return AtMentionResult{Body: text}
	}
	if lookup.IsKnownParticipant != nil && lookup.IsKnownParticipant(cand) {
		return AtMentionResult{Target: cand, Body: body, HasMention: true}
	}
	if !IsIgnoredAtMentionTag(cand) && lookup.HasInvitedParticipants != nil && lookup.HasInvitedParticipants() {
		return AtMentionResult{Target: cand, Body: body, HasMention: true}
	}
	return AtMentionResult{Body: text}
}
