package cli

import (
	"bytes"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/debuglog"
)

func TestFormatVersionReleaseAndDebug(t *testing.T) {
	t.Run("release build with injected metadata", func(t *testing.T) {
		got := FormatVersion(BuildInfo{
			Version:   "v0.1.0",
			Commit:    "61a1747",
			BuildDate: "2026-12-23T12:00:00Z",
			GoVersion: "go1.26.0",
			GOOS:      "linux",
			GOARCH:    "amd64",
			BuildTag:  "",
		})
		want := "doro v0.1.0 (commit 61a1747, built 2026-12-23T12:00:00Z, go1.26.0, linux/amd64)"
		if got != want {
			t.Fatalf("FormatVersion() = %q, want %q", got, want)
		}
		if strings.Contains(got, ", debug)") {
			t.Fatalf("release build version must not contain debug tag: %q", got)
		}
	})

	t.Run("debug build preserves trailing debug tag", func(t *testing.T) {
		got := FormatVersion(BuildInfo{
			Version:   "v0.1.0",
			Commit:    "61a1747",
			BuildDate: "2026-12-23T12:00:00Z",
			GoVersion: "go1.26.0",
			GOOS:      "darwin",
			GOARCH:    "arm64",
			BuildTag:  "debug",
		})
		want := "doro v0.1.0 (commit 61a1747, built 2026-12-23T12:00:00Z, go1.26.0, darwin/arm64, debug)"
		if got != want {
			t.Fatalf("FormatVersion() = %q, want %q", got, want)
		}
		if !strings.Contains(got, ", debug)") {
			t.Fatalf("debug build version must end with ', debug)': %q", got)
		}
	})

	t.Run("empty metadata falls back to defaults", func(t *testing.T) {
		got := FormatVersion(BuildInfo{
			Version:   "   ",
			Commit:    "",
			BuildDate: " ",
		})
		wantPrefix := "doro " + DefaultVersion + " (commit " + DefaultCommit + ", built " + DefaultBuildDate + ", " + runtime.Version() + ", " + runtime.GOOS + "/" + runtime.GOARCH + ")"
		if got != wantPrefix {
			t.Fatalf("FormatVersion() = %q, want %q", got, wantPrefix)
		}
	})
}

func TestAppVersionCommandMetadataAndAliases(t *testing.T) {
	for _, arg := range []string{"version", "-v", "--version"} {
		t.Run(arg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			app := NewApp("v0.1.0", strings.NewReader(""), &stdout, &stderr)
			app.Commit = "deadbeef"
			app.BuildDate = "2026-12-23T15:30:00Z"

			if code := app.Run([]string{arg}); code != 0 {
				t.Fatalf("Run(%q) exit = %d, stderr = %q", arg, code, stderr.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("Run(%q) wrote to stderr: %q", arg, stderr.String())
			}

			out := strings.TrimSpace(stdout.String())
			for _, want := range []string{
				"doro v0.1.0 (",
				"commit deadbeef",
				"built 2026-12-23T15:30:00Z",
				runtime.Version(),
				runtime.GOOS + "/" + runtime.GOARCH,
			} {
				if !strings.Contains(out, want) {
					t.Errorf("version output %q missing %q", out, want)
				}
			}

			hasDebugTag := strings.Contains(out, ", debug)")
			if debuglog.Enabled && !hasDebugTag {
				t.Errorf("debug build missing ', debug)': %q", out)
			}
			if !debuglog.Enabled && hasDebugTag {
				t.Errorf("release build must not contain ', debug)': %q", out)
			}
		})
	}

	t.Run("unset metadata defaults", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		app := NewApp("", strings.NewReader(""), &stdout, &stderr)
		if code := app.Run([]string{"version"}); code != 0 {
			t.Fatalf("Run(version) exit = %d, stderr = %q", code, stderr.String())
		}
		out := strings.TrimSpace(stdout.String())
		for _, want := range []string{
			"doro " + DefaultVersion + " (",
			"commit " + DefaultCommit,
			"built " + DefaultBuildDate,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("default version output %q missing %q", out, want)
			}
		}
	})
}
