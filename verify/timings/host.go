package timings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/klarkxy/doro/internal/mcpserver"
)

// Unversioned plans used the same IDs with and without inputs.timing_id.
// Version only the host mapping so the measured stdio frames stay unchanged.
const hostPlanPrefix = "v2-"

type plannedCall struct {
	Task      string                 `json:"task"`
	Phase     string                 `json:"phase"`
	Trial     int                    `json:"trial"`
	ID        string                 `json:"id"`
	Arguments mcpserver.RunCodeInput `json:"arguments"`
}

// PrepareHost emits the synthetic inputs only on explicit request. One line
// is one run_code submission. The operator controls host restarts and clocks.
// Use the plan only after success: creating the fixture can still fail.
func PrepareHost(dir string, n, rows int, dst io.Writer) error {
	if err := validate(n, rows); err != nil {
		return err
	}
	// Fail fast on an existing path. Only the final Mkdir claims it.
	if _, err := os.Lstat(dir); err == nil {
		return &os.PathError{Op: "mkdir", Path: dir, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	e := json.NewEncoder(dst)
	for rep := 1; rep <= n; rep++ {
		for index, task := range workloads(rows) {
			session := sessionName(rep, index, false)
			for _, phase := range []string{"cold", "reuse", "wake"} {
				first := 0
				if phase == "wake" {
					first = -1
				}
				for i := first; i < len(task.scripts); i++ {
					id := hostPlanPrefix + callID(session, phase, i)
					args := mcpserver.RunCodeInput{Session: session, Code: task.scripts[max(i, 0)]}
					if err := e.Encode(plannedCall{task.name, phase, rep, id, args}); err != nil {
						return err
					}
				}
			}
		}
	}
	// A blocked or interrupted stdout (including SIGPIPE) must never
	// leave a fixture or require cleanup of a possibly replaced path.
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	return fixture(dir, rows)
}

type hostRun struct {
	Host        string     `json:"host"`
	Version     string     `json:"version"`
	OS          string     `json:"os"`
	Arch        string     `json:"arch"`
	DoroVersion string     `json:"doro_version"`
	Rows        int        `json:"rows_per_shard"`
	Calls       []hostCall `json:"calls"`
}

type hostCall struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Generation int    `json:"vm_generation"`
	TurnSeq    int64  `json:"turn_seq"`
	Elapsed    *int64 `json:"elapsed_us"`
	Wait       *int64 `json:"host_wait_us,omitempty"`
	Sent       *int64 `json:"sent_bytes,omitempty"`
	Received   *int64 `json:"received_bytes,omitempty"`
	Handler    *int64 `json:"handler_ms,omitempty"`
	Lookup     *int64 `json:"lookup_us,omitempty"`
	Active     *int64 `json:"active_us,omitempty"`

	// Checked against the reference, then discarded before output.
	Result        *int    `json:"result,omitempty"`
	SessionID     string  `json:"session_id,omitempty"`
	Session       *string `json:"session,omitempty"`
	SessionClosed bool    `json:"session_closed,omitempty"`
}

func (h hostCall) matches(m *Call, session string) bool {
	// encoding/json replaces invalid UTF-8 and unpaired surrogates with
	// U+FFFD. Never let distinct damaged IDs collapse to one window.
	if h.SessionID == "" || strings.ContainsRune(h.SessionID, unicode.ReplacementChar) ||
		h.SessionClosed || (h.Session != nil && (*h.Session == "" || *h.Session != session)) {
		return false
	}
	return h.Status == m.Status && h.Generation == m.Generation && h.TurnSeq == m.TurnSeq &&
		((h.Result == nil && m.expected == nil) ||
			(h.Result != nil && m.expected != nil && *h.Result == *m.expected))
}

func (h hostCall) validDurations() bool {
	if h.Status == "session_archived" && h.Active != nil && *h.Active != 0 {
		return false
	}
	if h.Elapsed == nil || *h.Elapsed < 0 || (h.Wait != nil && (*h.Wait < 0 || *h.Wait > *h.Elapsed)) {
		return false
	}
	// Two non-negative int64 values fit in uint64. Truncate only after
	// adding the disjoint phases, just as the handler clock does.
	var totalUS uint64
	for _, us := range []*int64{h.Lookup, h.Active} {
		if us != nil {
			if *us < 0 {
				return false
			}
			totalUS += uint64(*us)
		}
	}
	// elapsed_us encloses this same call from submission through receipt.
	// Handler milliseconds are floored. Never multiply a supplied value.
	return totalUS <= uint64(*h.Elapsed) && (h.Handler == nil ||
		(*h.Handler >= 0 && *h.Handler <= *h.Elapsed/1000 && totalUS/1000 <= uint64(*h.Handler)))
}

// Match encoding/json's case-insensitive field lookup, including Unicode
// aliases such as the long s. Use the smallest rune in each simple fold set.
func foldHostLetter(r rune) rune {
	for {
		next := unicode.SimpleFold(r)
		if next <= r {
			return next
		}
		r = next
	}
}

// Check keys before decoding into structs, where later values can replace
// earlier ones. The only containers in a report are the root, calls and each call.
func uniqueHostFields(d *json.Decoder, depth int) bool {
	token, err := d.Token()
	if err != nil {
		return false
	}
	delim, container := token.(json.Delim)
	if !container {
		return true
	}
	if depth >= 3 {
		return false
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			token, err := d.Token()
			key, ok := token.(string)
			if err != nil || !ok {
				return false
			}
			key = strings.Map(foldHostLetter, key)
			if seen[key] {
				return false
			}
			seen[key] = true
		}
		if !uniqueHostFields(d, depth+1) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}

const maxHostReportBytes = 16 << 20

func decodeHost(src io.Reader, run *hostRun) bool {
	return decodeBoundedHost(src, run, maxHostReportBytes)
}

func decodeBoundedHost(src io.Reader, run *hostRun, limit int64) bool {
	var raw bytes.Buffer
	bounded := &io.LimitedReader{R: src, N: limit + 1}
	tokens := json.NewDecoder(io.TeeReader(bounded, &raw))
	tokens.UseNumber()
	if !uniqueHostFields(tokens, 0) {
		return false
	}
	if _, err := tokens.Token(); err != io.EOF || bounded.N == 0 {
		return false
	}
	d := json.NewDecoder(&raw)
	d.DisallowUnknownFields()
	return d.Decode(run) == nil
}

// CompareHost accepts whole tasks only. The paired stdio subset always uses
// the recorder-off variant. Host measurements never fill missing stdio data.
// Include the receipt's session and session_closed when available. A
// session_id alone cannot prove a named window on an isolated call.
// Keep manual observations without matching turn sequences separate.
func (r *Report) CompareHost(src io.Reader) error {
	var run hostRun
	if !decodeHost(src, &run) {
		return errors.New("invalid host report: check JSON fields, duplicate keys and the 16 MiB size limit")
	}
	label := regexp.MustCompile(`^[A-Za-z0-9._+-]{1,80}$`)
	for _, v := range []string{run.Host, run.Version, run.OS, run.Arch, run.DoroVersion} {
		if !label.MatchString(v) {
			return errors.New("missing or invalid host environment label")
		}
	}
	if run.Rows != r.Environment["rows_per_shard"] || len(run.Calls) == 0 || r.Host != nil {
		return errors.New("host sample set empty, repeated, or fixture size mismatch")
	}
	byID := map[string]*hostCall{}
	for i := range run.Calls {
		h := &run.Calls[i]
		id, ok := strings.CutPrefix(h.ID, hostPlanPrefix)
		if !ok {
			return errors.New("unsupported host plan ID: regenerate with -prepare-host and remeasure")
		}
		if byID[id] != nil || !h.validDurations() {
			return errors.New("duplicate host ID or invalid duration/bytes")
		}
		byID[id] = h
	}
	all := series{}
	hostByLocal := map[string]string{}
	localByHost := map[string]string{}
	hasWait, missingName := false, false
	for _, s := range r.Samples {
		if s.Profile || byID[s.Calls[0].ID] == nil {
			continue
		}
		v := map[string]int64{"rpc_calls": int64(len(s.Calls))}
		missing := map[string]bool{}
		for _, m := range s.Calls {
			h := byID[m.ID]
			if h == nil || !h.matches(m, s.session) {
				return fmt.Errorf("%s: incomplete host task, wrong result or window mismatch", m.ID)
			}
			// A window spans phases and both wake beats, but never tasks or trials.
			host, seenLocal := hostByLocal[m.sessionID]
			local, seenHost := localByHost[h.SessionID]
			if (seenLocal && host != h.SessionID) || (seenHost && local != m.sessionID) {
				return fmt.Errorf("%s: host window mismatch", m.ID)
			}
			hostByLocal[m.sessionID] = h.SessionID
			localByHost[h.SessionID] = m.sessionID
			missingName = missingName || h.Session == nil
			for key, n := range map[string]*int64{
				"rpc_elapsed_us": h.Elapsed, "host_wait_us": h.Wait, "sent_bytes": h.Sent, "received_bytes": h.Received,
				"handler_ms": h.Handler, "lookup_us": h.Lookup, "active_us": h.Active,
			} {
				if n == nil {
					missing[key] = true
					continue
				}
				if *n < 0 || *n > math.MaxInt64-v[key] {
					return fmt.Errorf("%s: invalid %s", m.ID, key)
				}
				v[key] += *n
			}
			h.SessionID, h.Session, h.Result = "", nil, nil
			delete(byID, m.ID)
		}
		// Pair each shared metric on exactly the trials with every beat.
		// Keep one-sided metrics and the original stdio summaries independent.
		stdio := metrics(s)
		for key := range missing {
			delete(v, key)
			delete(stdio, key)
		}
		if !missing["host_wait_us"] {
			hasWait = true
		}
		key := s.Task + "/" + s.Phase
		all.add("host/"+key, v)
		all.add("matched_stdio/"+key, stdio)
	}
	if len(byID) != 0 {
		return errors.New("unknown host ID or incomplete task; check -n and include both wake beats")
	}
	if hasWait {
		r.Unavailable = slices.DeleteFunc(r.Unavailable, func(k string) bool { return k == "external_host_wait" })
	}
	if missingName {
		r.Unavailable = append(r.Unavailable, "external_host_session_name")
	}
	maps.Copy(r.Summary, all.summary())
	r.Host = &run
	return nil
}
