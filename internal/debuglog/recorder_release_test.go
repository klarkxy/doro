//go:build !debug

package debuglog

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestReleaseBuildIsNoOp(t *testing.T) {
	if Enabled {
		t.Fatal("Enabled must be false in release builds")
	}
	if BuildTag != "" {
		t.Fatalf("BuildTag = %q, want empty", BuildTag)
	}

	target := filepath.Join(t.TempDir(), "should-not-exist.jsonl")
	var errOut bytes.Buffer

	rec := OpenFromEnv(func(k string) string {
		if k == EnvDebugLog {
			return target
		}
		return ""
	}, Meta{Mode: "mcp"}, &errOut)
	if rec != nil {
		t.Fatal("OpenFromEnv must return nil in release builds")
	}

	rec.Record(Execution{Code: "1 + 1", Status: "completed"})
	if err := rec.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}

	if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("release build must not create log file %q (stat err=%v)", target, err)
	}
	if errOut.Len() != 0 {
		t.Fatalf("unexpected stderr output: %q", errOut.String())
	}
}
