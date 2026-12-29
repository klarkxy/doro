package filediff

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

const binaryCheckPrefixBytes = 8192

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// TextMeta captures original text file formatting traits so edits preserve
// UTF-8 BOM and CRLF/LF line endings transparently.
type TextMeta struct {
	HasBOM     bool
	LineEnding string // "\r\n" or "\n"
}

// IsBinary uses the standard NUL-byte prefix heuristic (matching git) to
// detect binary files so text edits refuse to corrupt binary payloads.
func IsBinary(data []byte) bool {
	limit := min(len(data), binaryCheckPrefixBytes)
	return bytes.IndexByte(data[:limit], 0) >= 0
}

// DetectTextMeta inspects raw bytes for a leading UTF-8 BOM and dominant line ending.
func DetectTextMeta(data []byte) TextMeta {
	meta := TextMeta{LineEnding: "\n"}
	rest := data
	if bytes.HasPrefix(rest, utf8BOM) {
		meta.HasBOM = true
		rest = rest[len(utf8BOM):]
	}
	crlf := bytes.Count(rest, []byte("\r\n"))
	lf := bytes.Count(rest, []byte("\n")) - crlf
	if crlf > 0 && crlf >= lf {
		meta.LineEnding = "\r\n"
	}
	return meta
}

// NormalizeLineEndings converts CRLF line endings to LF (leaving bare LF intact).
func NormalizeLineEndings(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// NormalizeToLF strips an optional UTF-8 BOM and normalizes CRLF to LF,
// returning both the normalized text and the original TextMeta for restoration.
func NormalizeToLF(data []byte) (string, TextMeta) {
	meta := DetectTextMeta(data)
	rest := data
	if meta.HasBOM {
		rest = rest[len(utf8BOM):]
	}
	return NormalizeLineEndings(string(rest)), meta
}

// RestoreLineEndings converts LF text back to meta.LineEnding and reapplies
// a UTF-8 BOM if meta.HasBOM was true.
func RestoreLineEndings(lfText string, meta TextMeta) []byte {
	normalized := NormalizeLineEndings(lfText)
	out := normalized
	if meta.LineEnding == "\r\n" {
		out = strings.ReplaceAll(normalized, "\n", "\r\n")
	}
	if !meta.HasBOM {
		return []byte(out)
	}
	buf := make([]byte, 0, len(utf8BOM)+len(out))
	buf = append(buf, utf8BOM...)
	buf = append(buf, out...)
	return buf
}

// HashOf returns the full lowercase hex SHA-256 digest of data.
func HashOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// VersionOf returns a deterministic, content-addressed optimistic-concurrency
// version token for data (immune to coarse filesystem mtime granularity).
func VersionOf(data []byte) string {
	sum := sha256.Sum256(data)
	return fmt.Sprintf("v1:%s:%d", hex.EncodeToString(sum[:8]), len(data))
}
