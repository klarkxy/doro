package main

import (
	"testing"

	"github.com/klarkxy/doro/internal/cli"
)

func TestDesktopFromCLIBoundary_NPMDigestAndCompatIsolation(t *testing.T) {
	dir := t.TempDir()
	base := cli.WindowBoundary{
		PrimaryWorkDir: dir,
		WorkDirs:       []string{dir},
		HostCaps:       []string{"fs", "exec", "env"},
		Capabilities:   []string{"exec", "fs", "npm", "workspace"},
		TrustMode:      true,
		NPMDigest:      "npm-digest-lock-a",
	}
	bA := fromCLIBoundary(base)

	diffNPM := base
	diffNPM.NPMDigest = "npm-digest-lock-b"
	bB := fromCLIBoundary(diffNPM)

	if bA.fingerprint() == bB.fingerprint() || bA.namespace() == bB.namespace() {
		t.Fatalf("different NPMDigest must isolate Desktop archive namespace (a=%s b=%s)", bA.namespace(), bB.namespace())
	}

	compat := base
	compat.CompatLegacyFS = true
	bCompat := fromCLIBoundary(compat)
	if bA.fingerprint() == bCompat.fingerprint() || bA.namespace() == bCompat.namespace() {
		t.Fatalf("CompatLegacyFS toggle must isolate Desktop archive namespace (a=%s compat=%s)", bA.namespace(), bCompat.namespace())
	}
}
