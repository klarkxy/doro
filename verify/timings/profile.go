package timings

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/klarkxy/doro/internal/debuglog"
)

type observation struct {
	HandlerMS int64 `json:"handler_ms"`
	*debuglog.Profile
}

// Keep required zeroes distinct from missing or null measurements. Lookup,
// errors and pending are omitted by #148 when zero.
type rawProfile struct {
	LookupUS   int64                   `json:"lookup_us"`
	ActiveUS   *int64                  `json:"active_us"`
	Operations map[string]rawOperation `json:"operations"`
}

type rawOperation struct {
	Calls   int    `json:"calls"`
	Errors  int    `json:"errors"`
	Pending int    `json:"pending"`
	TotalUS *int64 `json:"total_us"`
	MaxUS   *int64 `json:"max_us"`
}

func (p *rawProfile) checked(duration *int64) *observation {
	if p == nil || duration == nil || *duration < 0 || p.ActiveUS == nil ||
		*p.ActiveUS < 0 || p.LookupUS < 0 || *p.ActiveUS/1000 > *duration || p.LookupUS/1000 > *duration {
		return nil
	}
	profile := &debuglog.Profile{LookupUS: p.LookupUS, ActiveUS: *p.ActiveUS}
	if len(p.Operations) > 0 {
		profile.Operations = make(map[string]debuglog.HostTiming, len(p.Operations))
	}
	for name, op := range p.Operations {
		switch name {
		case "fs.read", "fs.write", "fs.edit", "fs.remove", "fs.list", "fs.grep", "fs.glob", "fs.stat",
			"exec.run", "exec.start", "exec.stop", "exec.restart", "mcp.call":
		default:
			return nil
		}
		if op.Calls <= 0 || op.Pending < 0 || op.Pending > op.Calls || op.Errors < 0 ||
			op.Errors > op.Calls-op.Pending || op.TotalUS == nil || op.MaxUS == nil {
			return nil
		}
		total, peak := *op.TotalUS, *op.MaxUS
		finished := int64(op.Calls - op.Pending)
		// Only completed handlers contribute durations. Concurrent totals
		// may exceed active time. Check total <= finished*peak without overflow.
		if peak < 0 || peak > total || peak > profile.ActiveUS ||
			(total > 0 && (finished == 0 || (total-1)/finished >= peak)) {
			return nil
		}
		profile.Operations[name] = debuglog.HostTiming{
			Calls: op.Calls, Errors: op.Errors, Pending: op.Pending, TotalUS: total, MaxUS: peak,
		}
	}
	return &observation{*duration, profile}
}

func join(src io.Reader, pid int, calls map[string]*Call) error {
	// Each completed RPC must account for exactly one complete JSONL row.
	// Require every byte boundary, even for repeated calls in the same session.
	byEnd := make(map[int64]*Call, len(calls))
	for id, m := range calls {
		if m.ID != id || m.logEnd <= 0 || byEnd[m.logEnd] != nil || m.Debug != nil {
			return errors.New("invalid or duplicate debug boundary")
		}
		byEnd[m.logEnd] = m
	}
	r := bufio.NewReader(src)
	var offset int64
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF && len(line) == 0 {
			break
		}
		offset += int64(len(line))
		m := byEnd[offset]
		// Project only the fields needed to verify and measure this fixture.
		var row struct {
			PID       int         `json:"pid"`
			Mode      string      `json:"mode"`
			SessionID string      `json:"session_id"`
			Status    string      `json:"status"`
			Duration  *int64      `json:"duration_ms"`
			Profile   *rawProfile `json:"profile"`
		}
		if err != nil || json.Unmarshal(line, &row) != nil {
			return errors.New("invalid or incomplete debug record")
		}
		if m == nil || row.PID != pid || row.Mode != "mcp" ||
			row.SessionID != m.sessionID || row.Status != m.Status {
			return errors.New("unmatched or duplicate debug record")
		}
		m.Debug = row.Profile.checked(row.Duration)
		if m.Debug == nil {
			return fmt.Errorf("%s: missing or invalid profile", m.ID)
		}
	}
	for id, m := range calls {
		if m.Debug == nil {
			return fmt.Errorf("%s: debug record missing", id)
		}
	}
	return nil
}
