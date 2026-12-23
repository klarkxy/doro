//go:build windows

package preset

import "testing"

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
