package mode_test

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestWithAwaitPreservesLookup(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"guard visibility", `
			const key = "<doro:await>", d = Object.getOwnPropertyDescriptor(globalThis,key);
			return [d.enumerable, d.writable, d.configurable, Object.keys(globalThis).includes(key), dir().includes(key)].join("|")`,
			"false|false|false|false|false"},
		{"all names", `
			const env = new Proxy({}, { has: () => true, get: () => undefined });
			with (env) { return await (async () => { await 1; return "ok" })() }`, "ok"},
		{"nested", `
			const env = new Proxy({n:41}, { has: () => true });
			with (env) { with ({n:42}) { return "" + await (async () => { await 0; return n })() } }`, "42"},
		{"iterator", `
			const env = new Proxy({}, { has: () => true, get: () => undefined });
			with (env) { for await (const x of [7]) return "" + x }`, "7"},
		{"original receiver and traps", `
			const keys = [];
			function read(obj) {
				with (obj) { return (async () => { await 1; n++; return [n, who()] })() }
			}
			async function run(fn) {
				const src = { n:41, who() { return this } };
				const obj = new Proxy(src, { has(_,key) { keys.push(key); return true } });
				const result = await fn(obj);
				return [result[0], result[1] === obj, src.n, keys.splice(0).join(",")].join("|");
			}
			// Direct eval lets the same goja version compile this control without rewriting.
			const control = await run(eval("(" + read.toString() + ")"));
			const actual = await run(read);
			return [actual === control, actual.startsWith("42|true|42|")].join("|")`, "true|true"},
		{"unscopables", `
			const n = 42;
			const env = new Proxy({n:0, [Symbol.unscopables]: {n:true}}, {has: () => true});
			with (env) { return "" + await (async () => { await 1; return n })() }`, "42"},
	} {
		for _, entry := range []string{"submission", "CommonJS"} {
			t.Run(entry+"/"+tc.name, func(t *testing.T) {
				reg := mode.NewStaticRegistry(nil)
				if err := reg.RegisterSource("/node_modules/look/index.js", []byte("module.exports = async function() {"+tc.body+"}")); err != nil {
					t.Fatal(err)
				}
				s, err := mode.New(mode.Options{Modules: reg})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				code := tc.body
				if entry == "CommonJS" {
					code = `await require("look")()`
				}
				got, err := s.Submit(t.Context(), mode.Request{Code: code, Timeout: time.Second})
				if err != nil || got.Value != tc.want {
					t.Fatalf("got %v, want %s, err=%v", got.Value, tc.want, err)
				}
			})
		}
	}
}

func TestWithAwaitStillChecksCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		_, err = s.Submit(t.Context(), mode.Request{Code: `
			const seen = [], p = sleep(50), env = new Proxy({p,seen},{has:()=>true});
			function start() { with (env) { return (async () => { await p; seen.push("late") })() } }`})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Submit(t.Context(), mode.Request{Code: "await start()", Timeout: time.Millisecond})
		if !errors.Is(err, mode.ErrTimeout) || got.SessionClosed {
			t.Fatalf("expected timeout: %+v, err=%v", got, err)
		}
		got, err = s.Submit(t.Context(), mode.Request{Code: `await p;await sleep(1);seen.length`, Timeout: time.Second})
		if err != nil || got.Value != int64(0) {
			t.Fatalf("resumed after cancellation: %+v, err=%v", got, err)
		}
	})
}
