// Package sample shares the two offline inputs and their analyzer with discovery.
package sample

import (
	_ "embed"
	"encoding/json"
	"errors"
	"sync/atomic"

	"github.com/klarkxy/doro/mode"
)

type Article struct {
	ID                string
	Paragraphs, Words []string
	Want              string // hand-counted ranking, independent of the program
}

func Articles() []Article {
	return []Article{
		{"forest",
			[]string{"pine mist moon pine", "moon pine mist brook", "brook pine sun", "pine stone mist"},
			[]string{"mist", "pine", "brook", "stone"},
			`[["pine",3],["brook",1],["mist",1]]`},
		{"shore",
			[]string{"dusk tide moon", "moon sand tide mist", "mist sand boat", "sand boat moon"},
			[]string{"boat", "sand", "moon"},
			`[["sand",2],["boat",1],["moon",1]]`},
	}
}

//go:embed analyze.js
var factory string

// Inline and Bundled use the same definition and create one instance per window.
var Inline = factory + "\nconst analyzer = makeAnalyzer();\n"

func Bundled() *Source {
	return &Source{
		Origin:  "examples/articles/sample/analyze.js",
		Program: factory + "\nmodule.exports = makeAnalyzer();\n",
	}
}

// Source is selected by the Go host before opening a window. It exposes one
// virtual file. Resolver probes for other paths never touch disk or a network.
type Source struct {
	Origin, Program string
	Requests        atomic.Int64
}

func (s *Source) ListPackages() []string {
	if s.Origin == "" || s.Program == "" {
		return nil
	}
	return []string{"adjacent"}
}

func (s *Source) Load(path string) ([]byte, error) {
	data, _, err := s.LoadSourceWithOrigin(path)
	return data, err
}

// LoadSourceWithOrigin opts this specific local file into explicit reload (#157).
func (s *Source) LoadSourceWithOrigin(path string) ([]byte, string, error) {
	if path != "/node_modules/adjacent/index.js" {
		return nil, "", mode.ErrModuleNotFound
	}
	s.Requests.Add(1)
	if s.Origin == "" || s.Program == "" {
		return nil, "", mode.ErrModuleNotFound
	}
	return []byte(s.Program), s.Origin, nil
}

// Output only accepts complete JSON results from silent example programs.
func Output(r mode.Result) (json.RawMessage, error) {
	if r.Status != mode.StatusCompleted || !r.HasResult || r.Truncated || r.Preview ||
		r.IsUndefined || r.StatePartial || len(r.Logs)+len(r.BackgroundLogs) != 0 ||
		r.LogsTruncated || r.BackgroundLogsTruncated || r.LogsDropped+r.BackgroundLogsDropped != 0 {
		return nil, errors.New("unexpected result, partial state or logs")
	}
	return json.Marshal(r.Value)
}
