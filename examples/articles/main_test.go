package main

import (
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/doro/examples/articles/sample"
	"github.com/klarkxy/doro/mode"
)

//go:embed reload.js
var reload string

func TestRuns(t *testing.T) {
	for _, tc := range []struct {
		window, source  string
		turns, requests [2]int64
	}{
		{"temporary", "inline", [2]int64{1, 1}, [2]int64{0, 0}},
		{"temporary", "module", [2]int64{1, 1}, [2]int64{1, 1}},
		{"persistent", "inline", [2]int64{1, 2}, [2]int64{0, 0}},
		{"persistent", "module", [2]int64{1, 2}, [2]int64{1, 0}},
	} {
		t.Run(tc.window+"/"+tc.source, func(t *testing.T) {
			rows, err := compare(t.Context(), tc.window, tc.source)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 2 {
				t.Fatalf("got %d rows", len(rows))
			}
			for i, a := range sample.Articles() {
				r := rows[i]
				want := fmt.Sprintf(`{"calls":%d,"ranking":%s}`, tc.turns[i], a.Want)
				if r.Article != a.ID || r.Turn != tc.turns[i] || r.SourceRequests != tc.requests[i] ||
					r.OutputBytes != len(want) || string(r.Result) != want {
					t.Fatalf("%s: unexpected turn %d, requests %d, bytes %d or result", a.ID, r.Turn, r.SourceRequests, r.OutputBytes)
				}
			}
		})
	}
}

func openWindow(t *testing.T, reg *mode.StaticRegistry) *mode.Session {
	t.Helper()
	s, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func check(t *testing.T, s *mode.Session, code string, inputs map[string]any, want string) {
	t.Helper()
	r, err := s.Submit(t.Context(), mode.Request{Code: code, Inputs: inputs, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	data, err := sample.Output(r)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Fatalf("turn %d: expected %s", r.TurnSeq, want)
	}
}

func params(a sample.Article) map[string]any {
	return map[string]any{"paragraphs": a.Paragraphs, "words": a.Words}
}

func TestSwapWordsAndIsolateWindows(t *testing.T) {
	reg := mode.NewStaticRegistry(sample.Bundled())
	a, b := openWindow(t, reg), openWindow(t, reg)
	articles := sample.Articles()
	forest, shore := articles[0], articles[1]
	forest.Words, shore.Words = shore.Words, forest.Words
	check(t, a, load+run, params(forest), `{"calls":1,"ranking":[["moon",1]]}`)
	check(t, b, `typeof saved`, nil, `"undefined"`)
	check(t, b, load+run, params(shore), `{"calls":1,"ranking":[["mist",1]]}`)
	const repeat = `analyzer.rank(saved.paragraphs,saved.words)`
	check(t, a, repeat, nil, `[["moon",1]]`)
	check(t, a, `analyzer.calls`, nil, "2")
	check(t, b, `analyzer.calls`, nil, "1")
	check(t, b, repeat, nil, `[["mist",1]]`)
}

func TestMissingAndFailedSourceAreNotRetried(t *testing.T) {
	// A working same-name package in another window must never be consulted.
	good := sample.Bundled()
	other := openWindow(t, mode.NewStaticRegistry(good))
	check(t, other, load+`analyzer.calls`, nil, "0")
	for _, tc := range []struct {
		origin, program, reason string
	}{
		{"empty", "", ""},
		{"broken", `throw new Error("simulated initialization failure")`, "simulated initialization failure"},
	} {
		lib := &sample.Source{Origin: tc.origin, Program: tc.program}
		s := openWindow(t, mode.NewStaticRegistry(lib))
		r, err := s.Submit(t.Context(), mode.Request{Code: load + run, Timeout: 5 * time.Second,
			Inputs: map[string]any{"source": good.Origin, "capabilities": []string{"fs"}}})
		// Missing dependencies are classified without echoing the requested
		// specifier into client diagnostics. Initialization errors retain their cause.
		if !errors.Is(err, mode.ErrRuntime) || (tc.program == "" && !errors.Is(err, mode.ErrModuleNotFound)) ||
			(tc.program != "" && !strings.Contains(err.Error(), tc.reason)) ||
			len(r.Logs)+len(r.BackgroundLogs) != 0 {
			t.Fatalf("%s: expected silent failure, status %s", tc.origin, r.Status)
		}
		check(t, s, `[require.list(),require.available().includes("fs")]`, nil, `[[],false]`)
		if lib.Requests.Load() != 1 || good.Requests.Load() != 1 {
			t.Fatal("unexpected retry or fallback")
		}
	}
}

func TestExplicitReload(t *testing.T) {
	lib := sample.Bundled()
	reg := mode.NewStaticRegistry(lib)
	// The original v0.1 baseline predates #157. Once the public registry
	// supports origins, a missing or broken require.reload must fail this test.
	if _, ok := any(reg).(interface {
		LoadSourceWithOrigin(string) ([]byte, string, error)
	}); !ok {
		t.Skip("requires #157 origin-aware registry")
	}
	a, b := openWindow(t, reg), openWindow(t, reg)
	data := sample.Articles()
	check(t, a, load+run, params(data[0]), `{"calls":1,"ranking":`+data[0].Want+"}")
	check(t, b, load+run, params(data[1]), `{"calls":1,"ranking":`+data[1].Want+"}")
	check(t, a, reload, nil, `{"newCalls":1,"oldCalls":1,"ranking":`+data[0].Want+`,"replaced":true}`)
	check(t, b, `[require("adjacent") === analyzer,analyzer.calls,analyzer.rank(saved.paragraphs,saved.words)]`, nil,
		`[true,1,`+data[1].Want+`]`)
	if lib.Requests.Load() != 3 {
		t.Fatalf("got %d source requests, want 3", lib.Requests.Load())
	}
}
