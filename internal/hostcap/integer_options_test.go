package hostcap

import (
	"errors"
	"reflect"
	"strconv"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestCappedIntegerOptions(t *testing.T) {
	s, closeSession := buildCodingSession(t, t.TempDir())
	defer closeSession()
	res := submitFS(t, s, `
		const fs = require("fs"), exec = require("exec");
		const n = Number.MAX_SAFE_INTEGER;
		await fs.write("note.txt", "needle");
		const list = await fs.list(".", {maxEntries: n});
		const glob = await fs.glob("*.txt", {maxEntries: n});
		const read = await fs.read("note.txt", {maxBytes: n});
		const grep = await fs.grep("needle", {maxMatches: n});
		const proc = await exec.run("go", ["version"], {maxOutputBytes: n, timeoutMs: n});
		return [list.maxEntries, glob.maxEntries, read.content, grep.matches.length, proc.exitCode];
	`)
	want := []any{int64(hardListMaxEntries), int64(hardListMaxEntries), "needle", int64(1), int64(0)}
	if !reflect.DeepEqual(res.Value, want) {
		t.Fatalf("large limits: got %#v, want %#v", res.Value, want)
	}
}

func TestIntegerOptionBounds(t *testing.T) {
	for _, n := range []any{int64(1 << 32), float64(1 << 32)} {
		p, err := newEntryPage(map[string]any{"maxEntries": n})
		if err != nil || p.limit != hardListMaxEntries {
			t.Errorf("maxEntries %T: page=%+v err=%v", n, p, err)
		}
		if strconv.IntSize == 32 {
			if _, err := toPositiveInt(n, "startLine"); !errors.Is(err, mode.ErrInvalidArgument) {
				t.Errorf("startLine %T: %v", n, err)
			}
			if _, err := newEntryPage(map[string]any{"offset": n}); !errors.Is(err, mode.ErrInvalidArgument) {
				t.Errorf("offset %T: %v", n, err)
			}
		}
	}
	for _, invalid := range []any{int64(-1), float64(0), 1.5, 1<<32 + 0.5, "2"} {
		if _, err := newEntryPage(map[string]any{"maxEntries": invalid}); !errors.Is(err, mode.ErrInvalidArgument) {
			t.Errorf("maxEntries accepted %v: %v", invalid, err)
		}
	}
}
