package timings

import (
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

// #148 leaves call_id empty for MCP. Put only the short synthetic RPC ID in
// inputs so it always fits the preview. Never pair by timestamp or log order.
func trace(id string) map[string]any { return map[string]any{"timing_id": id} }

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
		case "fs.read", "fs.write", "fs.list":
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
	d := json.NewDecoder(src)
	for {
		// Project only the fields needed to verify and measure this fixture.
		var row struct {
			PID       int         `json:"pid"`
			Mode      string      `json:"mode"`
			SessionID string      `json:"session_id"`
			Inputs    string      `json:"inputs_preview"`
			Status    string      `json:"status"`
			Duration  *int64      `json:"duration_ms"`
			Profile   *rawProfile `json:"profile"`
		}
		err := d.Decode(&row)
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("invalid debug record")
		}
		var key struct {
			ID string `json:"timing_id"`
		}
		if json.Unmarshal([]byte(row.Inputs), &key) != nil {
			return errors.New("missing debug timing ID")
		}
		m := calls[key.ID]
		if m == nil || m.Debug != nil || row.PID != pid || row.Mode != "mcp" ||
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
