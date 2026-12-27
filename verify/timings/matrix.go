package timings

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/klarkxy/doro/internal/mcpserver"
)

type workload struct {
	name    string
	scripts []string
	want    []int
	reads   int // per execution
}

// The two aggregate variants use exactly the same four shards and reducer.
// Validate cardinality inside JS and each partial sum at the caller.
func workloads(rows int) []workload {
	const read = `const readPart = async i => {
  const f = await require("fs").read(i + ".jsonl");
  const lines = f.content.trim().split("\n");
  if (f.truncated || lines.length !== %d) throw Error("incomplete shard");
  return lines.reduce((n, s) => n + JSON.parse(s).n, 0);
};
`
	prefix := fmt.Sprintf(read, rows)
	many := workload{name: "four_calls", reads: 1}
	for i := 1; i <= 4; i++ {
		many.scripts = append(many.scripts, prefix+fmt.Sprintf("await readPart(%d)", i))
		many.want = append(many.want, rows*i)
	}
	return []workload{
		{"noop", []string{"0"}, []int{0}, 0},
		{"small_read", []string{`JSON.parse((await require("fs").read("small.json")).content).n`}, []int{42}, 1},
		many,
		{"batch", []string{prefix + `(await Promise.all([1,2,3,4].map(readPart))).reduce((a,b) => a+b, 0)`}, []int{10 * rows}, 4},
	}
}

func fixture(dir string, rows int) error {
	// Anchor children to the directory actually opened by the OS. Joining a
	// synthetic child to a path containing a link and ".." can change its target.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	const work = "work"
	if err := root.Mkdir(work, 0700); err != nil {
		return err
	}
	for i := 1; i <= 4; i++ {
		data := strings.Repeat(fmt.Sprintf("{\"n\":%d}\n", i), rows)
		if err := root.WriteFile(filepath.Join(work, fmt.Sprintf("%d.jsonl", i)), []byte(data), 0600); err != nil {
			return err
		}
	}
	return root.WriteFile(filepath.Join(work, "small.json"), []byte(`{"n":42}`), 0600)
}

type Sample struct {
	Task      string  `json:"task"`
	Profile   bool    `json:"profile"`
	Phase     string  `json:"phase"`
	Trial     int     `json:"trial"`
	StartupUS int64   `json:"startup_us,omitempty"`
	ElapsedUS int64   `json:"elapsed_us"`
	Calls     []*Call `json:"calls"`

	session string // Planned name, verified against the stdio receipt.
}

type window struct {
	id  string
	seq int64
}

func (w *window) check(out mcpserver.RunCodeOutput, gen int, notice bool, want int) error {
	if w.id == "" {
		w.id = out.SessionID
	}
	if out.SessionID != w.id || out.VMGeneration != gen || out.SessionClosed || out.SessionRebuilt != notice || out.Truncated {
		return errors.New("unexpected window change or truncation")
	}
	if notice {
		if out.Status != "session_archived" || out.HasResult || out.TurnSeq != 0 {
			return errors.New("expected a non-executing wake notice")
		}
		return nil
	}
	w.seq++
	if out.Status != "completed" || !out.HasResult || out.Result != float64(want) || out.TurnSeq != w.seq {
		return fmt.Errorf("expected completed turn %d with the fixture result", w.seq)
	}
	return nil
}

func callID(session, phase string, i int) string {
	return fmt.Sprintf("%s-%s-%d", session, phase, i+1)
}

func sessionName(rep, index int, profile bool) string {
	suffix := "a"
	if profile {
		suffix = "b"
	}
	return fmt.Sprintf("b%04d-%d-%s", rep, index, suffix)
}

func (w *window) measure(c *client, task workload, phase, session string, trial int) (Sample, error) {
	s := Sample{Task: task.name, Phase: phase, Trial: trial, session: session}
	if phase != "reuse" {
		s.StartupUS = c.startupUS
	}
	gen, first := 1, 0
	// On wake, resend script 0 after the non-executing notice.
	if phase == "wake" {
		gen, first = 2, -1
	}
	start := now()
	for i := first; i < len(task.scripts); i++ {
		j := max(i, 0)
		id := callID(session, phase, i)
		m, out, err := c.call(id, mcpserver.RunCodeInput{Session: session, Code: task.scripts[j]}, nil)
		if err != nil {
			return s, err
		}
		if err = w.check(out, gen, i < 0, task.want[j]); err != nil {
			return s, fmt.Errorf("%s: %w", id, err)
		}
		if i >= 0 {
			m.expected = &task.want[j]
		}
		s.Calls = append(s.Calls, m)
	}
	s.ElapsedUS = now().Sub(start).Microseconds()
	return s, nil
}

func trial(ctx context.Context, bin *measuredBinary, rows, rep, index int, task workload, profile bool) (samples []Sample, err error) {
	dir, err := os.MkdirTemp("", "doro-timings-*")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if err = fixture(dir, rows); err != nil {
		return nil, err
	}

	var w window
	session := sessionName(rep, index, profile)
	for _, phases := range [][]string{{"cold", "reuse"}, {"wake"}} {
		err = withServer(ctx, bin, dir, profile, func(c *client) error {
			for _, phase := range phases {
				s, err := w.measure(c, task, phase, session, rep)
				if err != nil {
					return err
				}
				s.Profile = profile
				samples = append(samples, s)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if profile {
		for _, s := range samples {
			for _, m := range s.Calls {
				want := task.reads
				if m.Status == "session_archived" {
					want = 0
				}
				op := m.Debug.Operations["fs.read"]
				if op.Calls != want || op.Errors != 0 || op.Pending != 0 || len(m.Debug.Operations) > min(1, want) {
					return nil, fmt.Errorf("%s: unexpected module counts", m.ID)
				}
			}
		}
	}
	return samples, nil
}
