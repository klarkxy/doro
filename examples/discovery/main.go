// Command discovery walks a single offline window from help to parameter reuse.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log"
	"os"
	"time"

	"github.com/klarkxy/doro/examples/articles/sample"
	"github.com/klarkxy/doro/mode"
)

//go:embed discover.js
var discover string

//go:embed analyze.js
var analyze string

//go:embed recheck.js
var recheck string

type step struct {
	Turn           int64
	Reads          int
	SourceRequests int64
	OutputBytes    int
	Result         json.RawMessage `json:",omitempty"`
}

type transcript struct {
	Scenario, Source string
	DeclarationBytes int
	Steps            []step
}

func explore(ctx context.Context, scenario, source string, src *sample.Source, l *library) (transcript, error) {
	trace := transcript{Scenario: scenario, Source: source}
	s, err := l.window(src)
	if err != nil {
		return trace, err
	}
	defer s.Close()

	setup := "const analyzer = require(\"adjacent\");\n"
	if source == "inline" {
		setup = sample.Inline
	}
	articles := sample.Articles()
	turns := []struct {
		code    string
		article *sample.Article
	}{
		{discover, nil},
		{setup + analyze, &articles[0]},
		{recheck, nil},
		{"summarize(collect(inputs), inputs.words)", &articles[1]},
	}
	for i, turn := range turns {
		req := mode.Request{Code: turn.code, Timeout: 5 * time.Second}
		l.active = sample.Article{} // no active grant for discovery or recheck
		if a := turn.article; a != nil {
			l.active = *a
			req.Inputs = map[string]any{"id": a.ID, "count": len(a.Paragraphs), "words": a.Words}
		}
		before, requests := l.calls, src.Requests.Load()
		r, err := s.Submit(ctx, req)
		if err != nil {
			return trace, err
		}
		data, err := sample.Output(r)
		if err != nil {
			return trace, err
		}
		st := step{Turn: r.TurnSeq, Reads: l.calls - before, SourceRequests: src.Requests.Load() - requests, OutputBytes: len(data)}
		if i == 0 {
			declaration, ok := r.Value.(string)
			if !ok || declaration == "" {
				return trace, errors.New("missing declaration")
			}
			trace.DeclarationBytes = len(declaration)
		} else {
			st.Result = data
		}
		trace.Steps = append(trace.Steps, st)
		if i == 1 && l.delivered < len(articles[0].Paragraphs) {
			break
		}
	}
	return trace, nil
}

func main() {
	out := json.NewEncoder(os.Stdout)
	for _, tc := range []struct {
		scenario, source string
		host             library
	}{
		{"complete", "module", library{budget: 8}},
		{"complete", "inline", library{budget: 8}},
		{"unreadable", "module", library{budget: 8, unreadable: 2}},
		{"revoked", "module", library{budget: 8, revokeAfter: 1}},
		{"budget", "module", library{budget: 2}},
	} {
		trace, err := explore(context.Background(), tc.scenario, tc.source, sample.Bundled(), &tc.host)
		if err != nil {
			log.Fatal(err)
		}
		if err := out.Encode(trace); err != nil {
			log.Fatal(err)
		}
	}
}
