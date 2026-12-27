package mode_test

import (
	"testing"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestAwaitCompatibilityAcrossTurns(t *testing.T) {
	for _, tc := range []struct{ name, setup, code, want string }{
		{"settled one-sided handlers", `
			Promise.resolve(1).catch(() => 2);
			Promise.reject(3).then(() => 4).catch(() => 5);
			0`, `
			const seen = [];
			Promise.resolve().then(() => seen.push(1)).then(() => seen.push(3));
			await 0; seen.push(2); await sleep(0);
			seen.join("")`, "123"},
		{"subclass without species", `const peer = new Promise(() => {}).then(() => 0)`, `
			await sleep(1);
			class Sub extends Promise { then(resolve) { resolve("ok") } }
			const x = Sub.resolve(1), d = Object.getOwnPropertyDescriptor(Promise,Symbol.species);
			try {
				Object.defineProperty(Promise, Symbol.species, {get(){throw Error("extra species")}});
				return await x;
			} finally { Object.defineProperty(Promise,Symbol.species,d) }`, "ok"},
		{"pending default in for declaration", "0", `
			const p = sleep(1);
			let reads = 0;
			Object.defineProperty(p,"constructor",{get(){
				if (++reads !== 1) throw Error("extra constructor");
				return Promise;
			}});
			for (const [x = await p] of [[]]) return [x === undefined, reads].join("|")`, "true|1"},
		{"caught in ready loop", "0", `
			const p = Promise.reject("caught in body");
			for await (const x of [1]) {
				try {await p} catch(e) {return e}
			}`, "caught in body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := mode.New(mode.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for _, step := range []struct {
				code string
				want any
			}{
				{tc.setup, nil}, {tc.code, tc.want}, {"1", int64(1)},
			} {
				got, err := s.Submit(t.Context(), mode.Request{Code: step.code, Timeout: time.Second})
				if err != nil || len(got.BackgroundLogs) != 0 || (step.want != nil && got.Value != step.want) {
					t.Fatalf("%s: got=%v want=%v logs=%v err=%v", step.code, got.Value, step.want, got.BackgroundLogs, err)
				}
			}
		})
	}
}
