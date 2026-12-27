package mode_test

import (
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestAwaitGuardIsNotMappedToArguments(t *testing.T) {
	for _, directive := range []string{"", `"use strict";`} {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Submit(t.Context(), mode.Request{
			Code: directive + `
				const run = async value => { await 0; return value };
				arguments[4] = null;
				const out = [await run(42), arguments[4] === null, arguments.length];
				for await (const v of [Promise.resolve(1)]) out.push(v);
				out.join("|")`, Timeout: time.Second,
		})
		if err != nil || got.Value != "42|true|5|1" {
			s.Close()
			t.Fatalf("%q: %+v, err=%v", directive, got, err)
		}
		got, err = s.Submit(t.Context(), mode.Request{Code: "await run(43)", Timeout: time.Second})
		s.Close()
		if err != nil || got.Value != int64(43) {
			t.Fatalf("saved function: %+v err=%v", got, err)
		}
	}
}
