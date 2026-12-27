package main

import (
	"cmp"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestRoutes(t *testing.T) {
	owner := scope{"alice", "base"}
	for _, tc := range []struct {
		scenario, derived, secondPage string
	}{
		{"ok", `{"gaps":[],"matches":["a.go:1","a.go:2"]}`, "// TODO: retry"},
		{"truncated", `{"gaps":["a.go:2 truncated"],"matches":["a.go:1"]}`, "// T"},
		{"missing", `{"gaps":["a.go:2 missing"],"matches":["a.go:1"]}`, ""},
		{"failed", `{"gaps":["a.go:2 failed"],"matches":["a.go:1"]}`, ""},
	} {
		for _, route := range []string{"direct", "session"} {
			t.Run(tc.scenario+"/"+route, func(t *testing.T) {
				h := &host{scope: owner, fault: tc.scenario}
				got, err := measure(h, route)
				if err != nil {
					t.Fatal(err)
				}
				want := []delivery{
					{owner, "a.go:1", "ok", "// TODO: cache"},
					{owner, "b.go:1", "ok", `const label = "TODO"`},
					{owner, "b.go:2", "ok", "// ready"},
				}
				if tc.secondPage != "" {
					want = slices.Insert(want, 1, delivery{owner, "a.go:2", tc.scenario, tc.secondPage})
				}
				slices.SortFunc(h.evidence, func(a, b delivery) int { return cmp.Compare(a.Page, b.Page) })
				if !slices.Equal(h.evidence, want) {
					t.Fatalf("deliveries: %+v", h.evidence)
				}
				turns := map[string]int64{"direct": 0, "session": 1}
				expected := report{scope: owner, Scenario: tc.scenario, Route: route, Turns: turns[route],
					Calls:     []string{"read a.go:1 ok", "read a.go:2 " + tc.scenario, "read b.go:1 ok", "read b.go:2 ok", "search TODO"},
					HostCalls: 5, Deliveries: len(want), OutputBytes: len(tc.derived), Derived: []byte(tc.derived)}
				if !reflect.DeepEqual(got, expected) {
					t.Fatalf("report: %+v, result: %s", got, got.Derived)
				}
			})
		}
	}
}

func TestReadOnlyAndIndependentScopes(t *testing.T) {
	var hosts []*host
	for _, owner := range []scope{{"alice", "base"}, {"bob", "base"}, {"alice", "head"}} {
		h := &host{scope: owner}
		hosts = append(hosts, h)
		s, err := h.window()
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		submit := func(code string) (mode.Result, error) {
			return s.Submit(t.Context(), mode.Request{Actor: owner.Reviewer, Code: code, Timeout: 5 * time.Second})
		}
		r, err := submit(`
            const clean = typeof previous === "undefined";
            const previous = await require("review").read("a.go",2);
            previous.text = "forged";
            clean
        `)
		if err != nil || r.Value != true {
			t.Fatalf("new scope: %v, %v", r.Value, err)
		}
		for _, code := range []string{
			`require("review").write("a.go","edit")`,
			`await require("review").read("../a.go",1)`,
			`await require("review").read("a.go",3)`,
			`await require("review").read("a.go",1,"head")`,
		} {
			if _, err := submit(code); !errors.Is(err, mode.ErrRuntime) {
				t.Fatalf("%s: %v", code, err)
			}
		}
		if owner.Snapshot == "head" {
			if _, err := submit(`await require("review").read("b.go",1)`); !errors.Is(err, mode.ErrRuntime) {
				t.Fatalf("base-only page accepted: %v", err)
			}
		}
	}
	for i, h := range hosts {
		text := []string{"// TODO: retry", "// TODO: retry", "// TODO: flush"}[i]
		if !slices.Equal(h.evidence, []delivery{{h.scope, "a.go:2", "ok", text}}) {
			t.Fatalf("misattributed evidence: %+v", h.evidence)
		}
	}
}

func TestNativeSearchAfterClose(t *testing.T) {
	h := &host{scope: scope{"alice", "base"}}
	if _, err := measure(h, "session"); err != nil {
		t.Fatal(err)
	}
	if hits := h.search(); !slices.Equal(hits, []string{"a.go", "a.go", "b.go"}) || len(h.evidence) != 4 {
		t.Fatalf("native search: %v, deliveries: %d", hits, len(h.evidence))
	}
}
