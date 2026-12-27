// Command review compares two ways to compose a synthetic read-only query.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/mode"
)

//go:embed review.js
var script string

func direct(h *host) map[string][]string {
	hits := h.search()
	paths := slices.Compact(hits) // search returns sorted paths
	pages := make([]page, 2*len(paths))
	var wg sync.WaitGroup
	for i := range pages {
		wg.Go(func() {
			p, err := h.read(paths[i/2], int64(i%2+1))
			if err != nil {
				p = page{state: "failed"}
			}
			pages[i] = p
		})
	}
	wg.Wait()
	result := map[string][]string{"matches": {}, "gaps": {}}
	for i, p := range pages {
		id := fmt.Sprintf("%s:%d", paths[i/2], i%2+1)
		if p.state != "ok" {
			result["gaps"] = append(result["gaps"], id+" "+p.state)
		} else if strings.HasPrefix(p.text, "// TODO:") {
			result["matches"] = append(result["matches"], id)
		}
	}
	return result
}

type report struct {
	scope
	Scenario, Route                    string
	Turns                              int64
	Calls                              []string
	HostCalls, Deliveries, OutputBytes int
	Derived                            json.RawMessage
}

func measure(h *host, route string) (report, error) {
	r := report{scope: h.scope, Scenario: h.fault, Route: route}
	var value any
	if route == "direct" {
		value = direct(h)
	} else {
		s, err := h.window()
		if err != nil {
			return r, err
		}
		defer s.Close()
		res, err := s.Submit(context.Background(), mode.Request{
			Actor: h.Reviewer, Code: script, Timeout: 5 * time.Second,
		})
		if err != nil {
			return r, err
		}
		if res.Status != mode.StatusCompleted || !res.HasResult || res.Preview || res.Truncated {
			return r, fmt.Errorf("incomplete result for %s", h.fault)
		}
		r.Turns, value = res.TurnSeq, res.Value
	}
	data, err := json.Marshal(value)
	if err != nil {
		return r, err
	}
	r.Derived, r.OutputBytes = data, len(data)
	r.HostCalls = len(h.calls)
	r.Calls, r.Deliveries = slices.Sorted(slices.Values(h.calls)), len(h.evidence)
	return r, nil
}

func main() {
	native := flag.Bool("native", false, "run just one native search without a Session")
	flag.Parse()
	owner := scope{"alice", "base"}
	out := json.NewEncoder(os.Stdout)
	if *native {
		h := &host{scope: owner}
		if err := out.Encode(h.search()); err != nil {
			log.Fatal(err)
		}
		return
	}
	for _, scenario := range []string{"ok", "truncated", "missing", "failed"} {
		var baseline report
		for _, route := range []string{"direct", "session"} {
			r, err := measure(&host{scope: owner, fault: scenario}, route)
			if err != nil {
				log.Fatal(err)
			}
			if err := out.Encode(r); err != nil {
				log.Fatal(err)
			}
			if route == "direct" {
				baseline = r
			} else if !bytes.Equal(baseline.Derived, r.Derived) || !slices.Equal(baseline.Calls, r.Calls) || baseline.Deliveries != r.Deliveries {
				log.Fatalf("routes diverged in %s", scenario)
			}
		}
	}
}
