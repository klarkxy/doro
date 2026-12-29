package secrets

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

// IsProtectedInternalEnvVar reports whether key is a doro recursion-guard env var
// that must never be stripped by value-based secret matching. Matches exact
// (non-trimmed) names so whitespace-padded ordinary env vars remain subject to
// secret validation and scrubbing.
func IsProtectedInternalEnvVar(key string) bool {
	return strings.EqualFold(key, "DORO_NESTED") || strings.EqualFold(key, "DORO_NESTING_DEPTH")
}

// SecretScrubber strips doro's own model API keys from child process
// environments and redacts registered key literals from text outputs.
// Unrelated environment variables are left intact.
type SecretScrubber struct {
	mu           sync.RWMutex
	version      atomic.Uint64
	values       map[string]struct{}
	sorted       []string // unique secret values (>= MinRedactSecretLen) sorted by descending length
	sortedBytes  [][]byte // byte-slice view of sorted for zero-allocation scanning
	hasMultiline bool
}

// Version returns a monotonically increasing counter incremented whenever a new
// secret value is added to s. Returns 0 for a nil scrubber.
func (s *SecretScrubber) Version() uint64 {
	if s == nil {
		return 0
	}
	return s.version.Load()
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

// Clone returns an independent deep copy of s so callers can add per-command
// or per-window secrets without mutating a shared scrubber.
func (s *SecretScrubber) Clone() *SecretScrubber {
	out := &SecretScrubber{
		values: make(map[string]struct{}),
	}
	if s == nil {
		return out
	}
	s.mu.RLock()
	for v := range s.values {
		out.values[v] = struct{}{}
	}
	out.hasMultiline = s.hasMultiline
	out.sorted = slices.Clone(s.sorted)
	if len(s.sortedBytes) > 0 {
		out.sortedBytes = make([][]byte, len(s.sortedBytes))
		for i, b := range s.sortedBytes {
			out.sortedBytes[i] = slices.Clone(b)
		}
	}
	s.mu.RUnlock()
	return out
}

// Merge returns a fresh SecretScrubber containing all values from both s and
// other without mutating either input scrubber.
func (s *SecretScrubber) Merge(other *SecretScrubber) *SecretScrubber {
	if s == nil && other == nil {
		return NewSecretScrubber()
	}
	if s == other {
		return s.Clone()
	}
	out := s.Clone()
	if other == nil {
		return out
	}
	other.mu.RLock()
	changed := false
	for v := range other.values {
		if out.addValueLocked(v) {
			changed = true
		}
	}
	other.mu.RUnlock()
	if changed {
		out.rebuildSortedLocked()
	}
	return out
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
	// Publish fresh immutable slices. Readers may keep a snapshot after
	// releasing the lock without cloning it for each line or chunk.
	s.sorted = out
	s.sortedBytes = outBytes
	s.version.Add(1)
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
		if !IsProtectedInternalEnvVar(k) && len(known) > 0 {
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
	vals, _ := s.snapshot()
	return redactLiterals(text, vals)
}

func redactLiterals(text string, vals []string) string {
	out := text
	for _, secret := range vals {
		if strings.Contains(out, secret) {
			out = strings.ReplaceAll(out, secret, SecretMask)
		}
	}
	return out
}

// RedactOverlapping protects complete fields that can become head/tail
// samples, including after JSON escaping. Match in the original field so
// replacing one literal cannot expose the remainder of another.
func (s *SecretScrubber) RedactOverlapping(text string) string {
	vals, _ := s.snapshot()
	masked, _ := redactPreviewRange(text, 0, len(text), vals)
	return masked
}

// RedactPreviewEdge protects a prefix or suffix cut from a longer value.
// A match crossing the inner cut can leave up to longest-1 raw bytes there.
// Compute the guard and all matches in raw coordinates. A tail can start
// mid-secret, shifting ReplaceAll's non-overlapping matches to the wrong phase.
func (s *SecretScrubber) RedactPreviewEdge(text string, tail bool) (string, bool) {
	if s == nil || text == "" {
		return text, false
	}
	vals, _ := s.snapshot()
	if len(vals) == 0 {
		return text, false
	}
	guard := len(vals[0]) - 1
	if len(text) <= guard {
		return "", true
	}
	lo, hi := 0, len(text)
	if tail {
		lo = guard
		for lo < hi && !utf8.RuneStart(text[lo]) {
			lo++
		}
	} else {
		hi = len(TruncateUTF8Bytes(text, hi-guard))
	}

	return redactPreviewRange(text, lo, hi, vals)
}

func redactPreviewRange(text string, lo, hi int, vals []string) (string, bool) {
	out, changed := maskPreviewRange(text, lo, hi, vals)
	if !changed {
		return out, false
	}
	// Only a literal containing a mask byte can be created by a replacement.
	// Each subsequent pass merges overlaps in the new coordinates and
	// strictly shrinks the field (MinRedactSecretLen > len(SecretMask)).
	for _, key := range vals {
		if strings.Contains(key, "*") {
			// A repeated suffix such as "***aaaaa" can otherwise remove
			// only five bytes per pass. Fail closed on pathological chains.
			for pass := 0; changed; pass++ {
				if pass == 32 {
					return SecretMask, true
				}
				out, changed = maskPreviewRange(out, 0, len(out), vals)
			}
			break
		}
	}
	return out, true
}

func maskPreviewRange(text string, lo, hi int, vals []string) (string, bool) {
	// Merge matches in source order. Keep just one cursor per literal, so
	// a single hit in a large field needs no per-byte bitmap or match list.
	var small [8]int
	next := small[:]
	if len(vals) > len(small) {
		next = make([]int, len(vals))
	}
	next = next[:len(vals)]
	find := func(i, off int) {
		at := strings.Index(text[off:], vals[i])
		if at < 0 {
			next[i] = len(text)
		} else {
			next[i] = off + at
		}
	}
	for i := range vals {
		find(i, 0)
	}
	var out strings.Builder
	pos := lo
	matched := false
	for pos < hi {
		start, index := len(text), -1
		for i, at := range next {
			if at < start {
				start, index = at, i
			}
		}
		if index < 0 {
			break
		}
		matched = true
		if start >= hi {
			break
		}
		key := vals[index]
		off := start + len(key)
		// Fold all self-overlaps starting before off into this interval.
		window := text[start : off+min(len(key)-1, len(text)-off)]
		end := off + strings.LastIndex(window, key)
		find(index, off)
		if end <= pos {
			continue
		}
		// A match straddling lo starts the first mask. Later overlaps
		// only extend it, while adjacent matches keep distinct masks.
		if out.Len() == 0 {
			out.Grow(hi - lo)
		}
		if pos == lo || start >= pos {
			out.WriteString(text[pos:max(pos, start)])
			out.WriteString(SecretMask)
		}
		pos = end
	}
	if out.Len() == 0 {
		return text[lo:hi], matched
	}
	out.WriteString(text[min(pos, hi):hi])
	return out.String(), true
}

// RedactPreservingLines replaces every registered secret in text with "***"
// while preserving newline structure (\r\n / \n) inside multi-line secrets so
// physical file line numbers remain aligned for line-range reads and grep.
func (s *SecretScrubber) RedactPreservingLines(text string) string {
	if s == nil || text == "" {
		return text
	}
	s.mu.RLock()
	vals := s.sorted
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
	vals, _ := s.snapshot()
	if cut := trailingPrefixStart(text, vals); cut < len(text) {
		return text[:cut] + SecretMask
	}
	return text
}

func (s *SecretScrubber) snapshot() ([]string, [][]byte) {
	if s == nil {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sorted, s.sortedBytes
}

// MaskPreservingLines replaces a secret with SecretMask while keeping newline
// boundaries (\r\n / \n) so physical line numbers stay aligned.
func MaskPreservingLines(secret string) string {
	return maskPreservingLines(secret)
}

// TruncateUTF8Bytes truncates data to at most maxBytes without splitting a trailing UTF-8 rune.
func TruncateUTF8Bytes[T ~[]byte | ~string](data T, maxBytes int) T {
	if maxBytes <= 0 {
		var zero T
		return zero
	}
	if len(data) > maxBytes {
		data = data[:maxBytes]
	}
	// Inspect at most the last 4 bytes to trim an incomplete trailing UTF-8 rune in O(1).
	n := len(data)
	start := max(0, n-utf8.UTFMax)
	for i := n - 1; i >= start; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune([]byte(data[i:])) {
				return data[:i]
			}
			break
		}
	}
	return data
}

func trailingPrefixStart(text string, vals []string) int {
	longest := 0
	for _, secret := range vals {
		for n := min(len(secret)-1, len(text)); n >= 4 && n > longest; n-- {
			if strings.HasSuffix(text, secret[:n]) {
				longest = n
				break
			}
		}
	}
	return len(text) - longest
}

// RegisterValue registers val together with its JSON-escaped (both Go
// json.Marshal and JS JSON.stringify) and URL-escaped variants whenever its
// trimmed length is at least MinRedactSecretLen bytes.
func (s *SecretScrubber) RegisterValue(val string) {
	if s == nil {
		return
	}
	variants := escapedVariants(val)
	if len(variants) == 0 {
		return
	}
	s.mu.Lock()
	changed := false
	for _, variant := range variants {
		if s.addValueLocked(variant) {
			changed = true
		}
	}
	if changed {
		s.rebuildSortedLocked()
	}
	s.mu.Unlock()
}
