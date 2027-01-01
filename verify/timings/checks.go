package timings

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Check is a functional witness, excluded from latency percentiles.
// Counts come from verified results or disk. Debug operation counts are
// independently cross-checked when available.
type Check struct {
	Name    string         `json:"name"`
	Profile bool           `json:"profile"`
	Call    *Call          `json:"call"`
	Counts  map[string]int `json:"counts"`
}

const readOutcomes = `const results = await Promise.allSettled(
  %s.map(path => require("fs").read(path)));
results.map(r => r.status === "rejected" ? "error" :
  JSON.parse(r.value.content).n).join(",")`

const caps = `const entries = await require("fs").list(".", {maxEntries: 2});
const part = await require("fs").read("small.json", {maxBytes: 3});
[entries.length, part.truncated].join(",")`

const interrupted = `await require("fs").write("%[1]s.before", "ready");
await sleep(10000);
await require("fs").write("%[1]s.after", "unexpected");`

// Never race an arbitrary cancellation timer against process/VM startup.
// Pinning MCP 2025-11-25 lets us read the interrupted receipt on stdio.
func cancelOnMarker(ctx context.Context, c *client, path string) func(*Call) error {
	return func(m *Call) error {
		start := now()
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return errors.New("did not observe the pre-cancel write")
			case <-tick.C:
				if b, err := os.ReadFile(path); err == nil && string(b) == "ready" {
					// fs.write persists the file before completing diff/receipt bookkeeping
					// and debuglog.Measure accounting. Wait briefly (well within sleep(10000))
					// so cancellation interrupts the sleep rather than an in-flight fs.write.
					settle := time.NewTimer(100 * time.Millisecond)
					select {
					case <-ctx.Done():
						settle.Stop()
						return errors.New("canceled while waiting for pre-cancel write to settle")
					case <-settle.C:
					}
					m.MarkerWaitUS = now().Sub(start).Microseconds()
					return c.send(m, "", "notifications/cancelled", mcp.CancelledParams{RequestID: m.ID})
				}
			}
		}
	}
}

func checks(ctx context.Context, bin *measuredBinary, profile bool) (result []Check, err error) {
	dir, err := os.MkdirTemp("", "doro-checks-*")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if err = fixture(dir, 1); err != nil {
		return nil, err
	}
	work := filepath.Join(dir, "work")
	timeout := int64(500)
	session := "checks-off"
	if profile {
		session = "checks-on"
	}
	err = withServer(ctx, bin, dir, profile, func(c *client) error {
		for _, tc := range []struct {
			name, code, status string
			want               any
			counts             map[string]int
		}{
			{"success", fmt.Sprintf(readOutcomes, `["small.json","small.json"]`), "completed", "42,42", map[string]int{"reads_ok": 2, "reads_failed": 0}},
			{"partial", fmt.Sprintf(readOutcomes, `["small.json","absent","small.json"]`), "completed", "42,error,42", map[string]int{"reads_ok": 2, "reads_failed": 1}},
			{"caps", caps, "completed", "2,true", map[string]int{"enumeration_cap_hits": 1, "read_truncations": 1}},
			{"truncation", `"x".repeat(90000)`, "completed", nil, map[string]int{"result_truncations": 1}},
			{"timeout", fmt.Sprintf(interrupted, "timeout"), "timeout", nil, nil},
			{"cancel", fmt.Sprintf(interrupted, "cancel"), "interrupted", nil, nil},
		} {
			args := mcpserver.RunCodeInput{Session: session, Code: tc.code}
			var hook func(*Call) error
			switch tc.name {
			case "timeout":
				args.TimeoutMS = &timeout
			case "cancel":
				hook = cancelOnMarker(ctx, c, filepath.Join(work, "cancel.before"))
			}
			m, out, err := c.call(session+"-"+tc.name, args, hook)
			if err != nil {
				return err
			}
			if out.Status != tc.status || out.Truncated != (tc.name == "truncation") ||
				out.StatePartial != (tc.status != "completed") || out.HasResult != (tc.status == "completed") ||
				(tc.want != nil && out.Result != tc.want) || out.SessionClosed || out.VMGeneration != 1 ||
				out.TurnSeq != int64(len(result)+1) || (len(result) > 0 && out.SessionID != result[0].Call.sessionID) {
				return fmt.Errorf("%s: unexpected execution scope or outcome", tc.name)
			}
			result = append(result, Check{tc.name, profile, m, tc.counts})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range result {
		p := &result[i]
		if p.Name == "timeout" || p.Name == "cancel" {
			before, err := os.ReadFile(filepath.Join(work, p.Name+".before"))
			_, afterErr := os.Stat(filepath.Join(work, p.Name+".after"))
			if err != nil || string(before) != "ready" || !errors.Is(afterErr, fs.ErrNotExist) {
				return nil, fmt.Errorf("%s: unexpected side effects", p.Name)
			}
			p.Counts = map[string]int{"writes_before": 1, "writes_after": 0}
		}
		if profile {
			if err := p.verifyOperations(); err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func (p Check) verifyOperations() error {
	ops := p.Call.Debug.Operations
	want := map[string]int{}
	switch p.Name {
	case "success", "partial":
		want["fs.read"] = p.Counts["reads_ok"] + p.Counts["reads_failed"]
	case "timeout", "cancel":
		want["fs.write"] = 1
	case "caps":
		want["fs.list"], want["fs.read"] = 1, 1
	}
	if len(ops) != len(want) {
		return fmt.Errorf("%s: unexpected module set", p.Name)
	}
	for name, n := range want {
		op := ops[name]
		if op.Calls != n || op.Pending != 0 || op.Errors != p.Counts["reads_failed"] {
			return fmt.Errorf("%s: unexpected %s execution counts", p.Name, name)
		}
	}
	return nil
}
