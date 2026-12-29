package host

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSHA256FileBounded_SizeLimitAndTOCTOU(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sample.bin")
	if err := os.WriteFile(p, []byte("0123456789abcdef"), 0o600); err != nil {
		t.Fatalf("write sample.bin: %v", err)
	}
	lfi, err := os.Lstat(p)
	if err != nil {
		t.Fatalf("lstat sample.bin: %v", err)
	}

	// Within limit succeeds.
	h, err := sha256FileBounded(p, lfi, 32)
	if err != nil || h == "" {
		t.Fatalf("expected hash within limit, got h=%q err=%v", h, err)
	}

	// Exceeding maxBytes returns errReconcileTooLarge.
	if _, err := sha256FileBounded(p, lfi, 8); !errors.Is(err, errReconcileTooLarge) {
		t.Fatalf("expected errReconcileTooLarge, got %v", err)
	}

	// File identity mismatch (TOCTOU swap) returns errReconcileTOCTOU.
	other := filepath.Join(dir, "other.bin")
	if err := os.WriteFile(other, []byte("other"), 0o600); err != nil {
		t.Fatalf("write other.bin: %v", err)
	}
	otherLFI, err := os.Lstat(other)
	if err != nil {
		t.Fatalf("lstat other.bin: %v", err)
	}
	if _, err := sha256FileBounded(p, otherLFI, 32); !errors.Is(err, errReconcileTOCTOU) {
		t.Fatalf("expected errReconcileTOCTOU, got %v", err)
	}
}

func TestHasDisallowedHop_AllowsStrictAncestorRejectsInsideAndOutside(t *testing.T) {
	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	sub := filepath.Join(ws, "sub")
	outside := filepath.Join(parent, "outside")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	// Strict OS ancestor of canonBase (e.g. /private/var above /private/var/.../ws) is permitted.
	if hasDisallowedHop([]string{parent}, ws, ws) {
		t.Fatalf("expected strict ancestor %q of %q to be allowed", parent, ws)
	}
	// Hop equal to workspace root itself is disallowed.
	if !hasDisallowedHop([]string{ws}, ws, ws) {
		t.Fatalf("expected hop equal to workspace root to be disallowed")
	}
	// Hop inside workspace is disallowed.
	if !hasDisallowedHop([]string{sub}, ws, ws) {
		t.Fatalf("expected in-workspace hop %q to be disallowed", sub)
	}
	// Hop outside workspace is disallowed.
	if !hasDisallowedHop([]string{outside}, ws, ws) {
		t.Fatalf("expected outside hop %q to be disallowed", outside)
	}
}
