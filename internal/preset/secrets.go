package preset

import (
	"bytes"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// SecretMask is the fixed replacement token used whenever a registered doro
	// API key literal appears in captured outputs or logs.
	SecretMask = "***"

	// MinRedactSecretLen is the minimum length required for a registered secret
	// value to participate in value-based env stripping and substring redaction.
	// Shorter placeholder values (such as "1" or "test") are still stripped by
	// reserved env var name (DefaultSecretEnvVars) without corrupting unrelated
	// env vars (e.g. DORO_NESTED=1, CI=1) or ordinary command output.
	MinRedactSecretLen = 8
)

// DefaultSecretEnvVars lists the environment variable names reserved for doro's
// own model provider credentials. These are stripped from child process
// environments and their values are redacted from captured outputs.
var DefaultSecretEnvVars = []string{
	"DORO_API_KEY",
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_AUTH_TOKEN",
	"OPENAI_API_KEY",
	"GEMINI_API_KEY",
}

// IsSecretEnvVar reports whether key names one of doro's reserved model API key
// environment variables (case-insensitive for Windows compatibility).
func IsSecretEnvVar(key string) bool {
	k := strings.TrimSpace(key)
	if k == "" {
		return false
	}
	for _, name := range DefaultSecretEnvVars {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

func isProtectedInternalEnvVar(key string) bool {
	k := strings.TrimSpace(key)
	return strings.EqualFold(k, "DORO_NESTED") || strings.EqualFold(k, "DORO_NESTING_DEPTH")
}

// SecretScrubber strips doro's own model API keys from child process
// environments and redacts registered key literals from text outputs.
// Unrelated environment variables are left intact.
type SecretScrubber struct {
	mu           sync.RWMutex
	values       map[string]struct{}
	sorted       []string // unique secret values (>= MinRedactSecretLen) sorted by descending length
	sortedBytes  [][]byte // byte-slice view of sorted for zero-allocation scanning
	hasMultiline bool
}

// NewSecretScrubber creates a SecretScrubber pre-seeded with extraValues.
// Values shorter than MinRedactSecretLen are ignored for substring redaction
// and value-based env stripping to avoid corrupting ordinary output or unrelated
// environment variables (reserved env var names are still always stripped).
func NewSecretScrubber(extraValues ...string) *SecretScrubber {
	s := &SecretScrubber{
		values: make(map[string]struct{}),
	}
	for _, v := range extraValues {
		s.addValueLocked(v)
	}
	s.rebuildSortedLocked()
	return s
}

// NewSecretScrubberFromEnv creates a SecretScrubber populated from both
// DefaultSecretEnvVars found in environ and any explicit extraValues.
func NewSecretScrubberFromEnv(environ []string, extraValues ...string) *SecretScrubber {
	s := NewSecretScrubber(extraValues...)
	s.AddFromEnv(environ)
	return s
}

// AddValue registers a literal secret value for redaction and value-based env
// stripping when its trimmed length is at least MinRedactSecretLen bytes.
func (s *SecretScrubber) AddValue(val string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.addValueLocked(val) {
		s.rebuildSortedLocked()
	}
	s.mu.Unlock()
}

// AddFromEnv extracts values of DefaultSecretEnvVars from environ and registers
// values of at least MinRedactSecretLen bytes for redaction (shorter env
// placeholders are still stripped by reserved env var name in ScrubEnv).
func (s *SecretScrubber) AddFromEnv(environ []string) {
	if s == nil || len(environ) == 0 {
		return
	}
	s.mu.Lock()
	changed := false
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || !IsSecretEnvVar(k) {
			continue
		}
		if s.addValueLocked(v) {
			changed = true
		}
	}
	if changed {
		s.rebuildSortedLocked()
	}
	s.mu.Unlock()
}

// MaxSecretLen returns the byte length of the longest registered secret value
// (0 when no secrets are registered). Callers truncating output can buffer this
// much extra lookahead and redact before truncating so a secret spanning the
// cut boundary never leaks a partial prefix.
func (s *SecretScrubber) MaxSecretLen() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	n := 0
	if len(s.sorted) > 0 {
		n = len(s.sorted[0])
	}
	s.mu.RUnlock()
	return n
}

// HasMultilineSecret reports whether any registered secret literal contains a newline.
func (s *SecretScrubber) HasMultilineSecret() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	v := s.hasMultiline
	s.mu.RUnlock()
	return v
}

// MatchesValue reports whether val (after trimming whitespace) equals any
// registered secret value.
func (s *SecretScrubber) MatchesValue(val string) bool {
	if s == nil {
		return false
	}
	v := strings.TrimSpace(val)
	if len(v) < MinRedactSecretLen {
		return false
	}
	s.mu.RLock()
	_, ok := s.values[v]
	s.mu.RUnlock()
	return ok
}

func (s *SecretScrubber) addValueLocked(raw string) bool {
	v := strings.TrimSpace(raw)
	if len(v) < MinRedactSecretLen {
		return false
	}
	if s.values == nil {
		s.values = make(map[string]struct{})
	}
	if _, exists := s.values[v]; exists {
		return false
	}
	s.values[v] = struct{}{}
	if strings.ContainsAny(v, "\r\n") {
		s.hasMultiline = true
	}
	return true
}

func (s *SecretScrubber) rebuildSortedLocked() {
	out := make([]string, 0, len(s.values))
	for v := range s.values {
		out = append(out, v)
	}
	// Sort longest first so a shorter secret that is a substring of a longer
	// secret never leaves partial fragments behind.
	slices.SortFunc(out, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	outBytes := make([][]byte, len(out))
	for i, v := range out {
		outBytes[i] = []byte(v)
	}
	s.sorted = out
	s.sortedBytes = outBytes
}

// ScrubEnv returns a new environment slice derived from base with all
// DefaultSecretEnvVars and any non-internal env entries whose value equals a
// registered secret removed. Unrelated environment variables (and recursion-guard
// markers DORO_NESTED / DORO_NESTING_DEPTH) are preserved verbatim.
// It never mutates base.
func (s *SecretScrubber) ScrubEnv(base []string) []string {
	var known map[string]struct{}
	if s != nil {
		s.mu.RLock()
		if len(s.values) > 0 {
			known = make(map[string]struct{}, len(s.values))
			for k := range s.values {
				known[k] = struct{}{}
			}
		}
		s.mu.RUnlock()
	}

	out := make([]string, 0, len(base))
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		if IsSecretEnvVar(k) {
			continue
		}
		if !isProtectedInternalEnvVar(k) && len(known) > 0 {
			if _, match := known[strings.TrimSpace(v)]; match {
				continue
			}
		}
		out = append(out, entry)
	}
	return out
}

// Redact replaces every occurrence of any registered secret value in text with "***".
func (s *SecretScrubber) Redact(text string) string {
	if s == nil || text == "" {
		return text
	}
	s.mu.RLock()
	vals := slices.Clone(s.sorted)
	s.mu.RUnlock()
	if len(vals) == 0 {
		return text
	}
	out := text
	for _, secret := range vals {
		if strings.Contains(out, secret) {
			out = strings.ReplaceAll(out, secret, SecretMask)
		}
	}
	return out
}

// RedactPreservingLines replaces every registered secret in text with "***"
// while preserving newline structure (\r\n / \n) inside multi-line secrets so
// physical file line numbers remain aligned for line-range reads and grep.
func (s *SecretScrubber) RedactPreservingLines(text string) string {
	if s == nil || text == "" {
		return text
	}
	s.mu.RLock()
	vals := slices.Clone(s.sorted)
	s.mu.RUnlock()
	if len(vals) == 0 {
		return text
	}
	out := text
	for _, secret := range vals {
		if strings.Contains(out, secret) {
			out = strings.ReplaceAll(out, secret, maskPreservingLines(secret))
		}
	}
	return out
}

func maskPreservingLines(secret string) string {
	if !strings.ContainsAny(secret, "\r\n") {
		return SecretMask
	}
	var sb strings.Builder
	rem := secret
	for {
		idx := strings.IndexByte(rem, '\n')
		if idx < 0 {
			sb.WriteString(SecretMask)
			break
		}
		sb.WriteString(SecretMask)
		if idx > 0 && rem[idx-1] == '\r' {
			sb.WriteString("\r\n")
		} else {
			sb.WriteByte('\n')
		}
		rem = rem[idx+1:]
	}
	return sb.String()
}

// RedactTrailingPrefix redacts a trailing partial prefix of any registered secret
// (of length >= 4) that may have been split at the end of a hard-capped buffer.
func (s *SecretScrubber) RedactTrailingPrefix(text string) string {
	if s == nil || len(text) < 4 {
		return text
	}
	s.mu.RLock()
	vals := slices.Clone(s.sorted)
	s.mu.RUnlock()
	if len(vals) == 0 {
		return text
	}
	longestPrefix := 0
	for _, secret := range vals {
		maxCheck := min(len(secret)-1, len(text))
		for n := maxCheck; n >= 4; n-- {
			if n <= longestPrefix {
				break
			}
			if strings.HasSuffix(text, secret[:n]) {
				longestPrefix = n
				break
			}
		}
	}
	if longestPrefix >= 4 {
		return text[:len(text)-longestPrefix] + SecretMask
	}
	return text
}

type redactPiece struct {
	text     string
	rawStart int
	rawEnd   int
	masked   bool
}

func alignUTF8WindowCut(raw []byte, minPos, limit int) int {
	cut := limit
	minSafe := max(minPos, cut-(utf8.UTFMax-1))
	for cut > minSafe && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return cut
}

func replaceRedactPieces(pieces []redactPiece, cur, secret string) ([]redactPiece, string) {
	nextPieces := make([]redactPiece, 0, len(pieces)+4)
	var nextCur strings.Builder
	nextCur.Grow(len(cur))

	pIdx := 0
	pStartInCur := 0
	pOff := 0
	searchPos := 0

	emitSlice := func(p redactPiece, from, to int) {
		if from >= to {
			return
		}
		if p.masked {
			nextPieces = append(nextPieces, redactPiece{
				text:     p.text[from:to],
				rawStart: p.rawStart,
				rawEnd:   p.rawEnd,
				masked:   true,
			})
		} else {
			nextPieces = append(nextPieces, redactPiece{
				text:     p.text[from:to],
				rawStart: p.rawStart + from,
				rawEnd:   p.rawStart + to,
				masked:   false,
			})
		}
		nextCur.WriteString(p.text[from:to])
	}

	for {
		rel := strings.Index(cur[searchPos:], secret)
		if rel < 0 {
			break
		}
		mStart := searchPos + rel
		mEnd := mStart + len(secret)

		for pIdx < len(pieces) && pStartInCur+len(pieces[pIdx].text) <= mStart {
			emitSlice(pieces[pIdx], pOff, len(pieces[pIdx].text))
			pStartInCur += len(pieces[pIdx].text)
			pIdx++
			pOff = 0
		}

		startP := pieces[pIdx]
		startInP := mStart - pStartInCur
		emitSlice(startP, pOff, startInP)

		matchRawStart := startP.rawStart + startInP
		if startP.masked {
			matchRawStart = startP.rawStart
		}

		for pIdx < len(pieces) && pStartInCur+len(pieces[pIdx].text) < mEnd {
			pStartInCur += len(pieces[pIdx].text)
			pIdx++
			pOff = 0
		}

		endP := pieces[pIdx]
		endInP := mEnd - pStartInCur
		matchRawEnd := endP.rawStart + endInP
		if endP.masked {
			matchRawEnd = endP.rawEnd
		}
		if endInP == len(endP.text) {
			pStartInCur += len(endP.text)
			pIdx++
			pOff = 0
		} else {
			pOff = endInP
		}

		nextPieces = append(nextPieces, redactPiece{
			text:     SecretMask,
			rawStart: matchRawStart,
			rawEnd:   matchRawEnd,
			masked:   true,
		})
		nextCur.WriteString(SecretMask)
		searchPos = mEnd
	}

	for pIdx < len(pieces) {
		emitSlice(pieces[pIdx], pOff, len(pieces[pIdx].text))
		pStartInCur += len(pieces[pIdx].text)
		pIdx++
		pOff = 0
	}

	return nextPieces, nextCur.String()
}

// appendRedactedWindowPrefix redacts a safe prefix of raw (which must hold
// unredacted bytes) while keeping at least max(lookahead, MaxSecretLen) raw
// bytes uncommitted so that cross-chunk overlapping/nested secrets are never
// corrupted by shorter inner matches and emitted "***" masks are never re-fed
// into Redact.
//
// It appends the redacted prefix to dst and returns the updated slice along
// with the number of raw bytes consumed from raw.
func (s *SecretScrubber) appendRedactedWindowPrefix(dst, raw []byte, lookahead int) ([]byte, int) {
	if s == nil {
		if len(raw) <= lookahead {
			return dst, 0
		}
		cut := alignUTF8WindowCut(raw, 0, len(raw)-lookahead)
		return append(dst, raw[:cut]...), cut
	}

	s.mu.RLock()
	vals := slices.Clone(s.sorted)
	valsBytes := slices.Clone(s.sortedBytes)
	s.mu.RUnlock()

	if len(vals) == 0 {
		if len(raw) <= lookahead {
			return dst, 0
		}
		cut := alignUTF8WindowCut(raw, 0, len(raw)-lookahead)
		return append(dst, raw[:cut]...), cut
	}

	holdback := max(lookahead, len(vals[0]))
	if len(raw) <= holdback {
		return dst, 0
	}
	limit := len(raw) - holdback

	matched := false
	for _, sb := range valsBytes {
		if bytes.Contains(raw, sb) {
			matched = true
			break
		}
	}
	if !matched {
		cut := alignUTF8WindowCut(raw, 0, limit)
		return append(dst, raw[:cut]...), cut
	}

	rawStr := string(raw)
	pieces := []redactPiece{{
		text:     rawStr,
		rawStart: 0,
		rawEnd:   len(raw),
		masked:   false,
	}}
	cur := rawStr
	for _, secret := range vals {
		if !strings.Contains(cur, secret) {
			continue
		}
		pieces, cur = replaceRedactPieces(pieces, cur, secret)
	}

	stopIdx := 0
	for stopIdx < len(pieces) && pieces[stopIdx].rawEnd <= limit {
		stopIdx++
	}
	if stopIdx == len(pieces) {
		for _, p := range pieces {
			dst = append(dst, p.text...)
		}
		return dst, len(raw)
	}

	stopP := pieces[stopIdx]
	if !stopP.masked {
		cut := alignUTF8WindowCut(raw, stopP.rawStart, limit)
		for i := 0; i < stopIdx; i++ {
			dst = append(dst, pieces[i].text...)
		}
		if cut > stopP.rawStart {
			dst = append(dst, stopP.text[:cut-stopP.rawStart]...)
		}
		return dst, cut
	}

	cut := stopP.rawStart
	for stopIdx > 0 && pieces[stopIdx-1].rawEnd > cut {
		stopIdx--
		if pieces[stopIdx].rawStart < cut {
			cut = pieces[stopIdx].rawStart
		}
	}
	for i := 0; i < stopIdx; i++ {
		dst = append(dst, pieces[i].text...)
	}
	return dst, cut
}
