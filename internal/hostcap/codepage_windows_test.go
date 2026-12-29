//go:build windows

package hostcap

import "testing"

func TestWindowsAmbiguousCodePageChunk(t *testing.T) {
	raw := []byte{0xc2, 0xb7, 0xd6, 0xd0, '\n'}
	var live string
	w := newRedactingStreamWriter("stdout", 1024, nil, func(_ string, s string) { live += s })
	_, _ = w.Write(raw[:3])
	_, _ = w.Write(raw[3:])
	w.Flush(false)
	if want := decodeProcessOutput(raw); live != want {
		t.Errorf("live=%q complete=%q", live, want)
	}
}

func TestWindowsCodePageGBKDecoding(t *testing.T) {
	// "中文输出" encoded in CP936 / GBK:
	// 中 = 0xD6 0xD0, 文 = 0xCE 0xC4, 输 = 0xCA 0xE4, 出 = 0xB3 0xF6
	gbkBytes := []byte{0xD6, 0xD0, 0xCE, 0xC4, 0xCA, 0xE4, 0xB3, 0xF6}
	decoded, ok := decodeWindowsCodePage(gbkBytes, 936, mbErrInvalidChars)
	if !ok {
		t.Fatalf("decodeWindowsCodePage(936) returned ok=false")
	}
	if decoded != "中文输出" {
		t.Fatalf("decodeWindowsCodePage(936) = %q, want %q", decoded, "中文输出")
	}

	// Valid UTF-8 fast path must never be corrupted regardless of active system code page.
	utf8Bytes := []byte("UTF-8 你好 🚀 doro")
	if got := decodeProcessOutput(utf8Bytes); got != string(utf8Bytes) {
		t.Fatalf("decodeProcessOutput(utf8) = %q, want %q", got, string(utf8Bytes))
	}

	// Embedded NUL byte in CP936 sequence must NOT truncate subsequent text.
	gbkWithNul := []byte{0xD6, 0xD0, 0x00, 0xCE, 0xC4} // "中\x00文"
	decodedNul, ok := decodeWindowsCodePage(gbkWithNul, 936, mbErrInvalidChars)
	if !ok || decodedNul != "中\x00文" {
		t.Fatalf("decodeWindowsCodePage with NUL = %q (ok=%v), want %q", decodedNul, ok, "中\x00文")
	}
}
