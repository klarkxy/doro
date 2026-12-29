// Package debuglog provides development-only JSONL execution recording compiled
// in exclusively with `-tags debug`. Standard release builds compile to no-ops
// with zero I/O, zero flags, and zero runtime overhead.
package debuglog

import "time"

// EnvDebugLog configures the output file or directory for debug JSONL execution
// records when built with `-tags debug`. When empty or unset, recording is off.
const EnvDebugLog = "DORO_DEBUG_LOG"

// Meta holds process-level context attached to every recorded execution.
type Meta struct {
	Mode     string
	Version  string
	WorkDir  string
	HostCaps []string
}

// Execution captures the inputs and outcome of a single JS execution turn.
type Execution struct {
	Session                 string
	SessionID               string
	SessionRebuilt          bool
	SessionClosed           bool
	CallID                  string
	Interrupted             bool
	Code                    string
	Inputs                  map[string]any
	Duration                time.Duration
	Profile                 *Profile
	Status                  string
	IsError                 bool
	ErrorStatus             string
	ErrorMessage            string
	ErrorFilename           string
	ErrorLine               int
	ErrorColumn             int
	HasResult               bool
	Result                  any
	IsNull                  bool
	IsUndefined             bool
	Preview                 bool
	Truncated               bool
	LogsCount               int
	LogsTruncated           bool
	LogsDropped             int
	BackgroundLogsCount     int
	BackgroundLogsTruncated bool
	BackgroundLogsDropped   int
	Notice                  string
}

// Record is the JSONL line schema written by debug builds.
type Record struct {
	Timestamp               string   `json:"ts"`
	PID                     int      `json:"pid"`
	Mode                    string   `json:"mode"`
	Version                 string   `json:"version,omitempty"`
	WorkDir                 string   `json:"workdir,omitempty"`
	HostCaps                []string `json:"host_caps,omitempty"`
	Session                 string   `json:"session,omitempty"`
	SessionID               string   `json:"session_id,omitempty"`
	SessionRebuilt          bool     `json:"session_rebuilt,omitempty"`
	SessionClosed           bool     `json:"session_closed,omitempty"`
	CallID                  string   `json:"call_id,omitempty"`
	Interrupted             bool     `json:"interrupted,omitempty"`
	Code                    string   `json:"code"`
	CodeBytes               int      `json:"code_bytes"`
	CodeTruncated           bool     `json:"code_truncated,omitempty"`
	InputKeys               []string `json:"input_keys,omitempty"`
	InputsBytes             int      `json:"inputs_bytes,omitempty"`
	InputsPreview           string   `json:"inputs_preview,omitempty"`
	DurationMS              int64    `json:"duration_ms"`
	Profile                 *Profile `json:"profile,omitempty"`
	Status                  string   `json:"status"`
	IsError                 bool     `json:"is_error,omitempty"`
	ErrorStatus             string   `json:"error_status,omitempty"`
	ErrorMessage            string   `json:"error_message,omitempty"`
	ErrorFilename           string   `json:"error_filename,omitempty"`
	ErrorLine               int      `json:"error_line,omitempty"`
	ErrorColumn             int      `json:"error_column,omitempty"`
	HasResult               bool     `json:"has_result,omitempty"`
	ResultBytes             int      `json:"result_bytes,omitempty"`
	ResultPreview           string   `json:"result_preview,omitempty"`
	Preview                 bool     `json:"preview,omitempty"`
	Truncated               bool     `json:"truncated,omitempty"`
	LogsCount               int      `json:"logs_count,omitempty"`
	LogsTruncated           bool     `json:"logs_truncated,omitempty"`
	LogsDropped             int      `json:"logs_dropped,omitempty"`
	BackgroundLogsCount     int      `json:"background_logs_count,omitempty"`
	BackgroundLogsTruncated bool     `json:"background_logs_truncated,omitempty"`
	BackgroundLogsDropped   int      `json:"background_logs_dropped,omitempty"`
	Notice                  string   `json:"notice,omitempty"`
}
