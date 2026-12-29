//go:build windows

package hostcap

import (
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32DLL             = windows.NewLazySystemDLL("kernel32.dll")
	procGetOEMCP            = kernel32DLL.NewProc("GetOEMCP")
	procGetACP              = kernel32DLL.NewProc("GetACP")
	procMultiByteToWideChar = kernel32DLL.NewProc("MultiByteToWideChar")
)

const mbErrInvalidChars = 0x00000008

// decodeProcessOutput converts child process stdout/stderr bytes to UTF-8.
// Valid UTF-8 is returned untouched; invalid UTF-8 on Windows is decoded using
// the active system OEM/ANSI code page (e.g. CP936/GBK on Chinese Windows) so
// native commands like ipconfig never produce garbled output.
func decodeProcessOutput(raw []byte) string {
	if len(raw) == 0 || utf8.Valid(raw) {
		return string(raw)
	}

	oemCP := getSystemOEMCP()
	acp := getSystemACP()

	if oemCP != 0 {
		if s, ok := decodeWindowsCodePage(raw, oemCP, mbErrInvalidChars); ok {
			return s
		}
	}
	if acp != 0 && acp != oemCP {
		if s, ok := decodeWindowsCodePage(raw, acp, mbErrInvalidChars); ok {
			return s
		}
	}
	if oemCP != 0 {
		if s, ok := decodeWindowsCodePage(raw, oemCP, 0); ok {
			return s
		}
	}
	if acp != 0 {
		if s, ok := decodeWindowsCodePage(raw, acp, 0); ok {
			return s
		}
	}
	return string(raw)
}

func getSystemOEMCP() uint32 {
	r, _, _ := procGetOEMCP.Call()
	return uint32(r)
}

func getSystemACP() uint32 {
	r, _, _ := procGetACP.Call()
	return uint32(r)
}

// decodeWindowsCodePage decodes raw bytes using Win32 MultiByteToWideChar for
// the given Windows code page (e.g. 936 for GBK, 950 for Big5, 932 for Shift-JIS).
func decodeWindowsCodePage(raw []byte, codePage uint32, flags uint32) (string, bool) {
	if len(raw) == 0 {
		return "", true
	}
	n, _, _ := procMultiByteToWideChar.Call(
		uintptr(codePage),
		uintptr(flags),
		uintptr(unsafe.Pointer(&raw[0])),
		uintptr(len(raw)),
		0,
		0,
	)
	if n == 0 {
		return "", false
	}
	buf := make([]uint16, n)
	written, _, _ := procMultiByteToWideChar.Call(
		uintptr(codePage),
		uintptr(flags),
		uintptr(unsafe.Pointer(&raw[0])),
		uintptr(len(raw)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if written == 0 {
		return "", false
	}
	// Decode the exact UTF-16 slice length rather than NUL-terminated UTF16ToString
	// so embedded NUL bytes never silently truncate subsequent output.
	return string(utf16.Decode(buf[:written])), true
}
