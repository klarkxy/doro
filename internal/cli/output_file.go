package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/agent"
)

// outputPathFlags captures -o and --output-last-message and detects conflicting
// or empty specifications cleanly before any model call is issued.
type outputPathFlags struct {
	shortSet bool
	shortVal string
	longSet  bool
	longVal  string
}

func (f *outputPathFlags) register(fs *flag.FlagSet) {
	fs.Var(funcFlagValue{
		get: func() string { return f.shortVal },
		set: func(v string) error {
			f.shortSet = true
			f.shortVal = v
			return nil
		},
	}, "o", "write final answer text atomically as UTF-8 to the given file path (with -p)")

	fs.Var(funcFlagValue{
		get: func() string { return f.longVal },
		set: func(v string) error {
			f.longSet = true
			f.longVal = v
			return nil
		},
	}, "output-last-message", "alias for -o")
}

func (f *outputPathFlags) resolve() (path string, set bool, err error) {
	if f == nil || (!f.shortSet && !f.longSet) {
		return "", false, nil
	}
	shortTrim := strings.TrimSpace(f.shortVal)
	longTrim := strings.TrimSpace(f.longVal)
	if f.shortSet && shortTrim == "" {
		return "", true, errors.New("-o path must not be empty")
	}
	if f.longSet && longTrim == "" {
		return "", true, errors.New("--output-last-message path must not be empty")
	}
	if f.shortSet && f.longSet && shortTrim != longTrim {
		return "", true, fmt.Errorf("-o (%q) and --output-last-message (%q) conflict", shortTrim, longTrim)
	}
	if f.longSet {
		return longTrim, true, nil
	}
	return shortTrim, true, nil
}

// writeAtomicUTF8File writes content as UTF-8 to path via a temp file in the
// same directory followed by an atomic rename (replacing an existing target
// file on both Unix and Windows). On any error, the temporary file is removed
// and any pre-existing target file is left untouched.
func writeAtomicUTF8File(path, content string) error {
	target := strings.TrimSpace(path)
	if target == "" {
		return errors.New("output path must not be empty")
	}
	if !utf8.ValidString(content) {
		return errors.New("final output is not valid UTF-8")
	}
	// Resolve symlinks when target is an existing symlink so atomic rename
	// updates the symlink target file instead of replacing the symlink entry.
	if linfo, err := os.Lstat(target); err == nil && linfo.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(target)
		if err != nil {
			return fmt.Errorf("resolve output symlink %q: %w", target, err)
		}
		target = resolved
	}

	perm := os.FileMode(0o644)
	if info, err := os.Stat(target); err == nil {
		if info.IsDir() {
			return fmt.Errorf("output path %q is a directory", target)
		}
		if p := info.Mode().Perm(); p != 0 {
			// Keep owner-writable bit on temp file so cleanup/rename never gets stuck on Windows read-only bits.
			perm = p | 0o200
		}
	}

	dir := filepath.Dir(target)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	tmpFile, err := os.CreateTemp(dir, ".doro-out-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.WriteString(tmpFile, content); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// emitCLITerminalErrorJSON writes a single machine-readable terminal turn_end
// event with the given OutcomeCategory for -p --json invocations that fail
// before or outside agent.Loop.finish().
func emitCLITerminalErrorJSON(w io.Writer, cat agent.OutcomeCategory, msg string) {
	if w == nil {
		return
	}
	ev := agent.Event{
		Type:      agent.EventTurnEnd,
		Seq:       1,
		Timestamp: time.Now().UTC(),
		TurnEnd: &agent.TurnEndEvent{
			Outcome:       cat,
			ErrorCategory: cat,
			DurationMs:    0,
			Error:         strings.TrimSpace(msg),
		},
	}
	_ = json.NewEncoder(w).Encode(ev)
}

// emitCLIConfigErrorJSON writes a single machine-readable terminal turn_end
// event with outcome/error_category="config_error" for -p --json invocations
// that fail CLI validation or config loading before RunTurn starts.
func emitCLIConfigErrorJSON(w io.Writer, msg string) {
	emitCLITerminalErrorJSON(w, agent.OutcomeConfigError, msg)
}
