package moengine

import (
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"

	moejsengine "github.com/MoeForge/moejs/engine"
)

func isHighSurrogate(u uint16) bool {
	return u >= 0xD800 && u <= 0xDBFF
}

func isLowSurrogate(u uint16) bool {
	return u >= 0xDC00 && u <= 0xDFFF
}

// hasLoneSurrogate reports whether s contains unpaired UTF-16 surrogates.
// GoString() maps unpaired UTF-16 code units to U+FFFD, so only decoded strings
// containing U+FFFD need a well-formedness check. Genuine U+FFFD round-trips.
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
// Every UTF-16 code unit takes at least 1 byte in UTF-8, so Len() > limit rejects
// oversized strings in O(1) without decoding lazy host strings or flattening ropes.
func fitJSString(s *moejsengine.String, limit int) (string, bool) {
	if limit < 0 {
		return "", false
	}
	if s == nil {
		return "", true
	}
	if s.Len() > limit {
		return "", false
	}
	goStr := s.GoString()
	return goStr, len(goStr) <= limit
}

// previewString extracts a bounded valid UTF-8 prefix of s suitable for previews.
// When len(s.GoString()) > limit, it includes at least one extra rune past limit
// so callers can distinguish a clipped string from an exact fit without decoding
// an entire huge JS string.
func previewString(s *moejsengine.String, limit int) string {
	if s == nil || s.Len() == 0 {
		return ""
	}
	if limit < 0 {
		limit = 0
	}
	n := s.Len()
	if n <= 128 || limit >= math.MaxInt-2 || n <= limit+2 {
		return s.GoString()
	}
	// Every UTF-16 code unit encodes to at least 1 UTF-8 byte (surrogate pairs
	// encode 2 units to 4 bytes), so limit+2 code units always exceed limit bytes
	// by at least one complete rune.
	take := limit + 2
	sub := s.Substring(0, take)
	if sub.Len() > 0 && isHighSurrogate(sub.At(sub.Len()-1)) && take < n {
		sub = s.Substring(0, take+1)
	}
	return sub.GoString()
}

func jsStringLiteral(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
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
	// Step back until we land on a valid UTF-8 rune start boundary.
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
