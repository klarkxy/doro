// Command articles runs the same analysis inline and as a host-supplied package.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/klarkxy/doro/examples/articles/sample"
	"github.com/klarkxy/doro/mode"
)

//go:embed run.js
var run string

const load = "const analyzer = require(\"adjacent\");\n"

type record struct {
	Window, Source, Article string
	Turn, SourceRequests    int64
	OutputBytes             int
	Result                  json.RawMessage
}

func compare(ctx context.Context, window, source string) ([]record, error) {
	var opts mode.Options
	lib := sample.Bundled()
	if source == "module" {
		opts.Modules = mode.NewStaticRegistry(lib)
	}
	submit := func(ctx context.Context, req mode.Request) (mode.Result, error) {
		return mode.Run(ctx, opts, req)
	}
	if window == "persistent" {
		s, err := mode.New(opts)
		if err != nil {
			return nil, err
		}
		defer s.Close()
		submit = s.Submit
	}

	var rows []record
	for i, a := range sample.Articles() {
		code := run
		if source == "module" {
			code = load + run // the second require uses this window's instance
		} else if i == 0 || window == "temporary" {
			code = sample.Inline + run
		}
		before := lib.Requests.Load()
		r, err := submit(ctx, mode.Request{Code: code, Timeout: 5 * time.Second,
			Inputs: map[string]any{"paragraphs": a.Paragraphs, "words": a.Words}})
		if err != nil {
			return nil, err
		}
		data, err := sample.Output(r)
		if err != nil {
			return nil, err
		}
		rows = append(rows, record{window, source, a.ID, r.TurnSeq, lib.Requests.Load() - before, len(data), data})
	}
	return rows, nil
}

func main() {
	out := json.NewEncoder(os.Stdout)
	for _, window := range []string{"temporary", "persistent"} {
		for _, source := range []string{"inline", "module"} {
			rows, err := compare(context.Background(), window, source)
			if err != nil {
				log.Fatal(err)
			}
			for i, row := range rows {
				article := sample.Articles()[i]
				calls := 1
				if window == "persistent" {
					calls += i
				}
				want := fmt.Sprintf(`{"calls":%d,"ranking":%s}`, calls, article.Want)
				if string(row.Result) != want {
					log.Fatalf("unexpected result for %s/%s/%s", window, source, row.Article)
				}
				if err := out.Encode(row); err != nil {
					log.Fatal(err)
				}
			}
		}
	}
}
