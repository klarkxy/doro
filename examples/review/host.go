package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/klarkxy/doro/mode"
)

// Every file in the synthetic snapshots has two one-line pages.
var snapshots = map[string]map[string][2]string{
	"base": {
		"a.go": {"// TODO: cache", "// TODO: retry"},
		"b.go": {"const label = \"TODO\"", "// ready"},
		"c.go": {"// no marker", "// skipped"},
	},
	"head": {
		"a.go": {"// ready", "// TODO: flush"},
	},
}

type scope struct {
	Reviewer string
	Snapshot string
}

type delivery struct {
	scope
	Page, State, Text string
}

// One host per reviewer, snapshot and route. Neither the scope nor the
// evidence store is passed to the script.
type host struct {
	scope
	fault    string
	mu       sync.Mutex
	calls    []string
	evidence []delivery
}

func (h *host) search() []string {
	h.mu.Lock()
	h.calls = append(h.calls, "search TODO")
	h.mu.Unlock()

	files := snapshots[h.Snapshot]
	var hits []string
	for _, path := range slices.Sorted(maps.Keys(files)) {
		for _, line := range files[path] {
			if strings.Contains(line, "TODO") {
				hits = append(hits, path)
			}
		}
	}
	return hits
}

type page struct{ state, text string }

func (h *host) read(path string, n int64) (page, error) {
	id := fmt.Sprintf("%s:%d", path, n)
	lines, allowed := snapshots[h.Snapshot][path]
	p := page{state: "ok"}
	var err error
	switch {
	case !allowed || n < 1 || n > 2:
		p.state, err = "denied", errors.New("outside review scope")
	case id == "a.go:2" && h.fault == "failed":
		p.state, err = "failed", errors.New("simulated read failure")
	case id == "a.go:2" && h.fault == "missing":
		p.state = "missing"
	case id == "a.go:2" && h.fault == "truncated":
		p.state, p.text = "truncated", lines[n-1][:4]
	default:
		p.text = lines[n-1]
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, "read "+id+" "+p.state)
	if p.state == "ok" || p.state == "truncated" {
		h.evidence = append(h.evidence, delivery{h.scope, id, p.state, p.text})
	}
	return p, err
}

func (h *host) window() (*mode.Session, error) {
	reg := mode.NewStaticRegistry(nil)
	err := reg.RegisterNative("review", map[string]any{
		"search": mode.NewHostFunc(mode.HostFuncOptions{Name: "search", NoArgs: true},
			func(context.Context, []any) (any, error) { return h.search(), nil }),
		"read": mode.NewHostFunc(mode.HostFuncOptions{Name: "read", MinArgs: 2, MaxArgs: 2},
			func(_ context.Context, args []any) (any, error) {
				path, okPath := args[0].(string)
				n, okPage := args[1].(int64)
				if !okPath || !okPage {
					return nil, errors.New("expected path and page number")
				}
				p, err := h.read(path, n)
				if err != nil {
					return nil, err
				}
				return map[string]any{"state": p.state, "text": p.text}, nil
			}),
	})
	if err != nil {
		return nil, err
	}
	return mode.New(mode.Options{Modules: reg})
}
