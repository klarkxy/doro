// Baseline MoeJS string inspection helpers for Wave 1 (#348).
// TODO(#351): complete full bounded JS string sampling & surrogate handling in #351.
package moengine

import (
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	moejsengine "github.com/MoeForge/moejs/engine"
)

// hasLoneSurrogate reports whether s contains unpaired UTF-16 surrogates.
// MoeJS tracks UTF-16 well-formedness natively via *engine.String.IsWellFormed().
func hasLoneSurrogate(s *moejsengine.String, decoded string) bool {
	if s == nil {
		return false
	}
	if !strings.ContainsRune(decoded, utf8.RuneError) {
		return false
	}
	return !s.IsWellFormed()
}

// fitJSString converts s to a Go string if its UTF-8 byte length fits within limit.
func fitJSString(s *moejsengine.String, limit int) (string, bool) {
	if s == nil {
		return "", true
	}
	if limit < 0 {
		return "", false
	}
	if s.Len() > limit {
		return "", false
	}
	if ascii, ok := s.ASCII(); ok {
		return ascii, len(ascii) <= limit
	}
	goStr := s.GoString()
	return goStr, len(goStr) <= limit
}

// previewString extracts a bounded UTF-8 prefix of s suitable for previews.
func previewString(s *moejsengine.String, limit int) string {
	if s == nil || limit <= 0 {
		return ""
	}
	if ascii, ok := s.ASCII(); ok {
		if len(ascii) <= limit {
			return ascii
		}
		return ascii[:limit]
	}
	goStr := s.GoString()
	if len(goStr) <= limit {
		return goStr
	}
	return trimToUTF8Bytes(goStr, limit)
}

func jsStringLiteral(s string) string {
	return strconv.Quote(s)
}

func utf16Units(s string) int64 {
	var n int64
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func trimToUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Ensure unicode/utf16 stays available if needed for surrogate helpers.
var _ = utf16.IsSurrogate
