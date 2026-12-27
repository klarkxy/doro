package mode_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestForAwaitProtocol(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"async next constructor throws immediately", `
			const seen = [], reason = {}, bad = Promise.resolve({});
			Object.defineProperty(bad,"constructor",{get(){throw reason}});
			async function consume() {
				try { for await (const x of { [Symbol.asyncIterator]() {return this}, next(){return bad} }) break }
				catch(e) { seen.push(e === reason) } finally { seen.push("finally") }
			}
			const work = consume(); seen.push("caller"); await work;
			return seen.join("|")`, "true|finally|caller"},
		{"async return constructor throws immediately", `
			const seen = [], reason = {}, bad = Promise.resolve({});
			Object.defineProperty(bad,"constructor",{get(){throw reason}});
			try {
				for await (const x of { [Symbol.asyncIterator]() {return this}, next(){return {}}, return(){return bad} }) {
					Promise.resolve().then(() => seen.push("job")); break
				}
			} catch(e) { seen.push(e === reason) } finally { seen.push("finally") }
			await 0; return seen.join("|")`, "true|finally|job"},
		{"async records hide internal promises", `
			await sleep(1);
			const proto = Object.getOwnPropertyDescriptor(Promise.prototype, "constructor");
			const seen = [];
			try {
				Object.defineProperty(Promise.prototype,"constructor",{get(){throw Error("unexpected constructor")}});
				const src = { [Symbol.asyncIterator]() { return this },
					next() { return { value:1 } }, return() { seen.push("close"); return {} } };
				for await (const x of src) {seen.push(x); break}
			} finally { Object.defineProperty(Promise.prototype, "constructor", proto) }
			return seen.join("|")`, "1|close"},
		{"sync pending and rejected values", `
			const reason = {}, seen = [];
			function once(p) {
				let reads = 0;
				return Object.defineProperty(p, "constructor", {get() {
					if (++reads > 1) throw Error("duplicate");
					return Promise;
				}})
			}
			const src = { [Symbol.iterator]() { return this },
				next() { return {value:once(sleep(1))} },
				return() { return {done:true, value:once(Promise.reject(reason))} } };
			try { for await (const x of src) {seen.push(x === undefined); break} }
			catch (e) { seen.push(e === reason) }
			return seen.join("|")`, "true|true"},
		{"sync values", `
			const out = [];
			for await (const x of [Promise.resolve(1), {then(r) { r(2) }}, 3]) out.push(x);
			return out.join("|")`, "1|2|3"},
		{"async value stays wrapped", `
			const value = Promise.resolve(1);
			const src = {[Symbol.asyncIterator]() { return {
				next() { return Promise.resolve({ done: false, value }) }
			} }};
			for await (const x of src) return String(x === value)`, "true"},
		{"reject closes sync iterator", `
			const reason = {}, seen = [];
			const iter = {
				[Symbol.iterator]() { return this },
				next() { return { value: Promise.reject(reason) } },
				return() { seen.push(this === iter, arguments.length); throw Error("close") }
			};
			try { for await (const x of iter) { seen.push("body"); break } }
			catch (e) { seen.push(e === reason) }
			return seen.join("|")`, "true|0|true"},
		{"await returned value", `
			const reason = {}, seen = [];
			const iter = {
				[Symbol.asyncIterator]: null,
				[Symbol.iterator]() { return this },
				next() { return { value: 1 } },
				return() { seen.push(arguments.length); return {done: true, value: {then(_, reject) { reject(reason) }}} }
			};
			try { for await (const x of iter) { seen.push(x); break } }
			catch (e) { seen.push(e === reason) }
			return seen.join("|")`, "1|0|true"},
		{"primitive result", `
			const seen = [];
			for (const key of [Symbol.iterator, Symbol.asyncIterator]) {
				const iter = { [key]() { return this }, next() { return 1 } };
				try { for await (const x of iter) break } catch (e) { seen.push(e instanceof TypeError) }
			}
			return seen.join("|")`, "true|true"},
		{"reject while done", `
			const seen = [], reason = {};
			const iter = {
				[Symbol.iterator]() { return this },
				next() { return { done: true, value: Promise.reject(reason) } },
				get return() { seen.push("close") }
			};
			try { for await (const x of iter) { seen.push("body") } }
			catch (e) { seen.push(e === reason) }
			return seen.join("|")`, "true"},
		{"throwing value getter", `
			const seen = [], reason = {};
			const iter = {
				[Symbol.iterator]() { return this },
				next() { return { get value() { throw reason } } },
				get return() { seen.push("close") }
			};
			try { for await (const x of iter) { seen.push("body") } }
			catch (e) { seen.push(e === reason) }
			return seen.join("|")`, "true"},
		{"methods", `
			const seen = [];
			for (const key of [Symbol.iterator, Symbol.asyncIterator]) {
				let count = 0;
				const iter = {
					[key]() { seen.push(arguments.length); return this },
					get next() {
						seen.push("get");
						return function() {
							seen.push(this === iter, arguments.length);
							return {done: ++count > 1, value: 1};
						};
					}
				};
				for await (const x of iter) seen.push(x);
			}
			return seen.join("|")`, "0|get|true|0|1|true|0|0|get|true|0|1|true|0"},
		{"invalid async method", `
			const src = { [Symbol.asyncIterator]: false, get [Symbol.iterator]() { throw Error("fallback") } };
			try { for await (const x of src) {} } catch (e) { return String(e instanceof TypeError) }`, "true"},
		{"async close", `
			const seen = [];
			const iter = {
				[Symbol.asyncIterator]() { return this },
				next() { return {done:false, value:1} },
				get return() { seen.push("get"); return function() {
					seen.push(this === iter,arguments.length);
					return {get value() { throw Error("unexpected value read") }};
				} }
			};
			for await (const x of iter) break;
			return seen.join("|")`, "get|true|0"},
		{"then and record getters", `
			const seen = [];
			const iter = {
				[Symbol.asyncIterator]() { return this },
				next() { return {
					get then() {seen.push("then")},
					get done() {seen.push("done");return true},
					get value() {throw Error("unused")}
				} }
			};
			for await (const x of iter) {}
			return seen.join("|")`, "then|done"},
	} {
		for _, entry := range []string{"top level", "nested", "CommonJS"} {
			t.Run(entry+"/"+tc.name, func(t *testing.T) {
				reg := mode.NewStaticRegistry(nil)
				fn := "async () => {" + tc.body + "}"
				if err := reg.RegisterSource("/node_modules/iter/index.js", []byte("module.exports = "+fn)); err != nil {
					t.Fatal(err)
				}
				s, err := mode.New(mode.Options{Modules: reg})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				code := "await (" + fn + ")()"
				if entry == "top level" {
					code = tc.body
				} else if entry == "CommonJS" {
					code = `await require("iter")()`
				}
				got, err := s.Submit(t.Context(), mode.Request{Code: code, Timeout: time.Second})
				if err != nil || got.Value != tc.want || len(got.BackgroundLogs) != 0 {
					t.Fatalf("got %v, want %s, err=%v, logs=%v", got.Value, tc.want, err, got.BackgroundLogs)
				}
			})
		}
	}
}

func TestForAwaitQueuedStop(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"sync", `for await (const x of [1]) { seen.push("body") }`},
		{"async", `for await (const x of { [Symbol.asyncIterator]() { return {
			next() { return {get done(){seen.push("done");return false}, get value(){seen.push("value");return 1}} }
		} } }) {seen.push("body");break}`},
		{"sync rejection", `for await (const x of { [Symbol.iterator]() { return {
			next() { return {value:Promise.resolve().then(() => {throw "no"})} },
			get return() { seen.push("close") }
		} } }) { seen.push("body") }`},
		{"rejected", `for await (const x of { [Symbol.asyncIterator]() { return {
			next() { return Promise.reject("no") }
		} } }) { seen.push("body") }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := mode.New(mode.Options{})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				stop := mode.NewSyncFunc("stop", func(ctx context.Context, _ []any) (any, error) {
					s.InterruptTop()
					<-ctx.Done()
					return nil, ctx.Err()
				})
				got, err := s.Submit(t.Context(), mode.Request{Code: `const seen = [];
				Promise.resolve().then(() => {Promise.resolve().then(() => inputs.stop())});
				try { ` + tc.code + ` } catch { seen.push("catch") } finally { seen.push("finally") }`,
					Inputs: map[string]any{"stop": stop}, Timeout: time.Second})
				if !errors.Is(err, mode.ErrInterrupted) || got.SessionClosed {
					t.Fatalf("expected soft interrupt: %+v err=%v", got, err)
				}
				got, err = s.Submit(t.Context(), mode.Request{Code: `seen.join("|")`, Timeout: time.Second})
				if err != nil || got.Value != "" || len(got.BackgroundLogs) != 0 {
					t.Fatalf("late iterator: %+v err=%v", got, err)
				}
			})
		})
	}
}
