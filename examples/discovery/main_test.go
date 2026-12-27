package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/examples/articles/sample"
	"github.com/klarkxy/doro/mode"
)

// An independent Go calculation checks both the hand counts and the JS output.
func direct(t *testing.T, a sample.Article) string {
	t.Helper()
	counts := map[string]int{}
	for i := 1; i < len(a.Paragraphs); i++ {
		left, right := strings.Fields(a.Paragraphs[i-1]), strings.Fields(a.Paragraphs[i])
		for _, word := range a.Words {
			if slices.Contains(left, word) && slices.Contains(right, word) {
				counts[word]++
			}
		}
	}
	words := slices.Clone(a.Words)
	slices.SortFunc(words, func(x, y string) int {
		return cmp.Or(cmp.Compare(counts[y], counts[x]), strings.Compare(x, y))
	})
	pairs := [][2]any{}
	for _, word := range words {
		if counts[word] > 0 {
			pairs = append(pairs, [2]any{word, counts[word]})
		}
	}
	data, err := json.Marshal(pairs)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != a.Want {
		t.Fatalf("%s: Go ranking disagrees with hand counts", a.ID)
	}
	return `{"missing":[],"ranking":` + string(data) + "}"
}

func TestDiscoveryAndReuse(t *testing.T) {
	articles := sample.Articles()
	want := []string{"", direct(t, articles[0]), `{"missing":[],"ranking":[["pine",3]]}`, direct(t, articles[1])}
	for _, source := range []string{"module", "inline"} {
		t.Run(source, func(t *testing.T) {
			host := &library{budget: 8}
			got, err := explore(t.Context(), "complete", source, sample.Bundled(), host)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Steps) != 4 || got.DeclarationBytes != 97 || host.delivered != 8 {
				t.Fatalf("turns %d, declaration bytes %d, delivered %d", len(got.Steps), got.DeclarationBytes, host.delivered)
			}
			for i, s := range got.Steps {
				requests := int64(0)
				if i == 1 && source == "module" {
					requests = 1
				}
				if s.Turn != int64(i+1) || s.Reads != []int{0, 4, 0, 4}[i] || s.SourceRequests != requests ||
					s.OutputBytes != []int{102, 60, 37, 59}[i] || string(s.Result) != want[i] {
					t.Fatalf("turn %d: unexpected data, reads %d, requests %d, bytes %d", s.Turn, s.Reads, s.SourceRequests, s.OutputBytes)
				}
			}
			data, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range articles {
				for _, p := range a.Paragraphs {
					if strings.Contains(string(data), p) {
						t.Fatalf("%s: raw paragraph in transcript", a.ID)
					}
				}
			}
		})
	}
}

func TestGapsSuppressRanking(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		host                    library
		turns, reads, delivered int
		gap                     string
	}{
		{"unreadable", library{budget: 8, unreadable: 2}, 2, 4, 3, `{"from":2,"reason":"unreadable","to":2}`},
		{"revoked", library{budget: 8, revokeAfter: 1}, 2, 2, 1, `{"from":2,"reason":"revoked","to":4}`},
		{"budget", library{budget: 2}, 2, 3, 2, `{"from":3,"reason":"budget","to":4}`},
		{"second article", library{budget: 6}, 4, 3, 6, `{"from":3,"reason":"budget","to":4}`},
	} {
		for _, source := range []string{"module", "inline"} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				host := tc.host
				got, err := explore(t.Context(), tc.name, source, sample.Bundled(), &host)
				if err != nil {
					t.Fatal(err)
				}
				if len(got.Steps) != tc.turns {
					t.Fatalf("got %d steps", len(got.Steps))
				}
				last := got.Steps[tc.turns-1]
				want := `{"missing":[` + tc.gap + `],"ranking":null}`
				if last.Reads != tc.reads || host.delivered != tc.delivered || string(last.Result) != want || last.OutputBytes != len(want) {
					t.Fatalf("invalid gap report, reads %d, delivered %d", last.Reads, host.delivered)
				}
			})
		}
	}
}

func TestChangedSourceExposesMissingDependency(t *testing.T) {
	// The same visible name now designates a different, incomplete bundle.
	good := sample.Bundled()
	if _, err := explore(t.Context(), "complete", "module", good, &library{budget: 8}); err != nil {
		t.Fatal(err)
	}
	bad := &sample.Source{Origin: "replacement/analyze.js", Program: `module.exports = require("missing-lexicon");`}
	host := &library{budget: 8}
	trace, err := explore(t.Context(), "replacement", "module", bad, host)
	// A missing module retains the typed cause. Diagnostics must not
	// echo an arbitrary loader specifier back to the calling model.
	if !errors.Is(err, mode.ErrRuntime) || !errors.Is(err, mode.ErrModuleNotFound) || strings.Contains(err.Error(), "missing-lexicon") {
		t.Fatalf("missing dependency not exposed: %v", err)
	}
	if len(trace.Steps) != 1 || host.calls != 0 || bad.Requests.Load() != 1 || good.Requests.Load() != 1 {
		t.Fatal("unexpected read, retry, fallback or successful analysis")
	}
}

func TestReadGrant(t *testing.T) {
	host := &library{active: sample.Articles()[0], budget: 4}
	s, err := host.window(sample.Bundled())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, code := range []string{`require("library").read("shore",1)`, `require("library").read("forest",5)`} {
		_, err := s.Submit(t.Context(), mode.Request{Code: code, Timeout: 5 * time.Second})
		if !errors.Is(err, mode.ErrRuntime) || host.delivered != 0 || host.budget != 4 {
			t.Fatal("out-of-grant paragraph read")
		}
	}
}

// A host read budget and the runtime's result budget fail at different boundaries.
func TestRejectIncompleteOrLoggedOutput(t *testing.T) {
	a := sample.Articles()[0]
	for _, tc := range []struct {
		name, prefix string
		limit        int
	}{
		{"result budget", "", 16},
		{"unexpected log", `console.log("unexpected");`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := mode.Run(t.Context(), mode.Options{MaxResultBytes: tc.limit}, mode.Request{
				Code:   sample.Inline + tc.prefix + `({missing:[],ranking:analyzer.rank(inputs.paragraphs,inputs.words)})`,
				Inputs: map[string]any{"paragraphs": a.Paragraphs, "words": a.Words}, Timeout: 5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.limit > 0 && !r.Truncated && !r.Preview {
				t.Fatal("result limit did not take effect")
			}
			if tc.prefix != "" && len(r.Logs) != 1 {
				t.Fatal("expected one foreground log")
			}
			if data, err := sample.Output(r); err == nil || data != nil {
				t.Fatal("unsafe output accepted")
			}
		})
	}
}
