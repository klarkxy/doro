//go:build debug

package debuglog

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Enabled is true in `-tags debug` builds.
const Enabled = true

// BuildTag is shown by `doro version` when built with `-tags debug`.
const BuildTag = "debug"

const (
	maxRecordedCodeBytes   = 64 * 1024
	maxRecordedInputsBytes = 512
	maxRecordedResultBytes = 512
	maxRecordedErrorBytes  = 4 * 1024
	maxRecordedShortBytes  = 512
)

// Recorder appends structured JSONL execution records for local development
// diagnostics. It is safe for concurrent use and degrades silently to errOut
// on I/O errors so it never disrupts tool execution or MCP stdio framing.
type Recorder struct {
	target  string
	dirMode bool
	meta    Meta
	errOut  io.Writer
	now     func() time.Time
	pid     int

	mu         sync.Mutex
	file       *os.File
	activeDate string
	warned     bool
	closed     bool
}

// OpenFromEnv reads DORO_DEBUG_LOG via getenv and returns an active Recorder
// when set, or nil when unset/empty.
func OpenFromEnv(getenv func(string) string, meta Meta, errOut io.Writer) *Recorder {
	if getenv == nil {
		getenv = os.Getenv
	}
	return Open(getenv(EnvDebugLog), meta, errOut)
}

// Open creates a Recorder targeting a file or directory path. Empty paths
// return nil (recording disabled).
//
// Directory mode is selected when target already exists as a directory, ends
// with a path separator, or has no file extension; in directory mode records
// are written to daily files named `doro-YYYY-MM-DD.jsonl`.
func Open(target string, meta Meta, errOut io.Writer) *Recorder {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return nil
	}

	dirMode := isDirectoryTarget(trimmed)
	cleaned := filepath.Clean(trimmed)

	var hostCapsCopy []string
	if len(meta.HostCaps) > 0 {
		hostCapsCopy = append([]string(nil), meta.HostCaps...)
	}
	meta.HostCaps = hostCapsCopy

	return &Recorder{
		target:  cleaned,
		dirMode: dirMode,
		meta:    meta,
		errOut:  errOut,
		now:     time.Now,
		pid:     os.Getpid(),
	}
}

func isDirectoryTarget(raw string) bool {
	if strings.HasSuffix(raw, "/") || strings.HasSuffix(raw, `\`) {
		return true
	}
	if info, err := os.Stat(raw); err == nil {
		return info.IsDir()
	}
	return filepath.Ext(filepath.Base(raw)) == ""
}

// Record serializes ev into a single JSONL line and appends it to disk.
// A nil receiver is a no-op.
func (r *Recorder) Record(ev Execution) {
	if r == nil {
		return
	}

	now := r.now()
	rec := r.buildRecord(now, ev)
	line, err := json.Marshal(rec)
	if err != nil {
		r.warnOnce("marshal record: %v", err)
		return
	}
	line = append(line, '\n')

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}

	f, err := r.ensureFileLocked(now)
	if err != nil {
		r.warnOnceLocked("open %q: %v", r.target, err)
		return
	}
	if _, err := f.Write(line); err != nil {
		r.warnOnceLocked("write %q: %v", f.Name(), err)
	}
}

// Close closes the underlying log file handle if open.
func (r *Recorder) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	if r.file != nil {
		err := r.file.Close()
		r.file = nil
		return err
	}
	return nil
}

func (r *Recorder) ensureFileLocked(now time.Time) (*os.File, error) {
	dateKey := now.Format("2006-01-02")
	if r.file != nil {
		if !r.dirMode || r.activeDate == dateKey {
			return r.file, nil
		}
		_ = r.file.Close()
		r.file = nil
	}

	var filePath string
	if r.dirMode {
		if err := os.MkdirAll(r.target, 0o755); err != nil {
			return nil, err
		}
		filePath = filepath.Join(r.target, "doro-"+dateKey+".jsonl")
	} else {
		parent := filepath.Dir(r.target)
		if parent != "" && parent != "." {
			if err := os.MkdirAll(parent, 0o755); err != nil {
				return nil, err
			}
		}
		filePath = r.target
	}

	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	r.file = f
	r.activeDate = dateKey
	return f, nil
}

func (r *Recorder) warnOnce(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warnOnceLocked(format, args...)
}

func (r *Recorder) warnOnceLocked(format string, args ...any) {
	if r.warned || r.errOut == nil {
		return
	}
	r.warned = true
	fmt.Fprintf(r.errOut, "doro debuglog: "+format+"\n", args...)
}

func (r *Recorder) buildRecord(now time.Time, ev Execution) Record {
	code, codeTruncated := truncateUTF8(ev.Code, maxRecordedCodeBytes)
	inputKeys, inputsBytes, inputsPreview := summarizeInputs(ev.Inputs)
	resultBytes, resultPreview := summarizeResult(ev)
	sessionName, _ := truncateUTF8(ev.Session, maxRecordedShortBytes)
	callID, _ := truncateUTF8(ev.CallID, maxRecordedShortBytes)
	errMsg, _ := truncateUTF8(ev.ErrorMessage, maxRecordedErrorBytes)
	errFile, _ := truncateUTF8(ev.ErrorFilename, maxRecordedShortBytes)
	notice, _ := truncateUTF8(ev.Notice, maxRecordedShortBytes)

	durationMS := ev.Duration.Milliseconds()
	if durationMS < 0 {
		durationMS = 0
	}

	return Record{
		Timestamp:               now.Format(time.RFC3339Nano),
		PID:                     r.pid,
		Mode:                    r.meta.Mode,
		Version:                 r.meta.Version,
		WorkDir:                 r.meta.WorkDir,
		HostCaps:                r.meta.HostCaps,
		Session:                 sessionName,
		SessionID:               ev.SessionID,
		SessionRebuilt:          ev.SessionRebuilt,
		SessionClosed:           ev.SessionClosed,
		CallID:                  callID,
		Interrupted:             ev.Interrupted,
		Code:                    code,
		CodeBytes:               len(ev.Code),
		CodeTruncated:           codeTruncated,
		InputKeys:               inputKeys,
		InputsBytes:             inputsBytes,
		InputsPreview:           inputsPreview,
		DurationMS:              durationMS,
		Profile:                 ev.Profile,
		Status:                  ev.Status,
		IsError:                 ev.IsError,
		ErrorStatus:             ev.ErrorStatus,
		ErrorMessage:            errMsg,
		ErrorFilename:           errFile,
		ErrorLine:               ev.ErrorLine,
		ErrorColumn:             ev.ErrorColumn,
		HasResult:               ev.HasResult,
		ResultBytes:             resultBytes,
		ResultPreview:           resultPreview,
		Preview:                 ev.Preview,
		Truncated:               ev.Truncated,
		LogsCount:               ev.LogsCount,
		LogsTruncated:           ev.LogsTruncated,
		LogsDropped:             ev.LogsDropped,
		BackgroundLogsCount:     ev.BackgroundLogsCount,
		BackgroundLogsTruncated: ev.BackgroundLogsTruncated,
		BackgroundLogsDropped:   ev.BackgroundLogsDropped,
		Notice:                  notice,
	}
}

type limitedPreviewWriter struct {
	limit int
	total int
	buf   []byte
}

func (w *limitedPreviewWriter) Write(p []byte) (int, error) {
	w.total += len(p)
	if remaining := w.limit - len(w.buf); remaining > 0 {
		if len(p) <= remaining {
			w.buf = append(w.buf, p...)
		} else {
			w.buf = append(w.buf, p[:remaining]...)
		}
	}
	return len(p), nil
}

func summarizeInputs(inputs map[string]any) (keys []string, size int, preview string) {
	if len(inputs) == 0 {
		return nil, 0, ""
	}
	keys = make([]string, 0, len(inputs))
	for k := range inputs {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	// Stream JSON into a bounded preview buffer so oversized rejected inputs
	// never allocate a full serialized copy in memory.
	w := &limitedPreviewWriter{limit: maxRecordedInputsBytes + 4}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(inputs); err != nil {
		return keys, 0, ""
	}
	total := w.total
	if total > 0 {
		total-- // strip trailing newline added by Encoder.Encode
	}
	rawPreview := strings.TrimSuffix(string(w.buf), "\n")
	p, _ := truncateUTF8(rawPreview, maxRecordedInputsBytes)
	return keys, total, p
}

func summarizeResult(ev Execution) (size int, preview string) {
	if !ev.HasResult {
		return 0, ""
	}
	if ev.IsUndefined {
		return len("undefined"), "undefined"
	}
	if ev.IsNull {
		return len("null"), "null"
	}
	if s, ok := ev.Result.(string); ok && ev.Preview {
		p, _ := truncateUTF8(s, maxRecordedResultBytes)
		return len(s), p
	}
	raw, err := json.Marshal(ev.Result)
	if err != nil {
		s := fmt.Sprint(ev.Result)
		p, _ := truncateUTF8(s, maxRecordedResultBytes)
		return len(s), p
	}
	p, _ := truncateUTF8(string(raw), maxRecordedResultBytes)
	return len(raw), p
}

func truncateUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}
