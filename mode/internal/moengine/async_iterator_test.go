package moengine

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

func TestAsyncIterator_WrappedProtocolSemantics(t *testing.T) {
	// Exercise asyncIteratorJS directly via the installed await guard's iter()
	// helper so every protocol path (sync/async, early break, error cleanup,
	// missing return, non-object result, value preservation) is verified on MoeJS.
	const iterExpr = `globalThis["<doro:await>"].iter`

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "sync values",
			body: `
				const out = [];
				for await (const x of ` + iterExpr + `([Promise.resolve(1), {then(r) { r(2) }}, 3])) out.push(x);
				return out.join("|");
			`,
			want: "1|2|3",
		},
		{
			name: "async value stays wrapped",
			body: `
				const value = Promise.resolve(1);
				const src = {[Symbol.asyncIterator]() { return {
					next() { return Promise.resolve({ done: false, value }) }
				}}};
				for await (const x of ` + iterExpr + `(src)) return String(x === value);
			`,
			want: "true",
		},
		{
			name: "reject closes sync iterator and preserves original error",
			body: `
				const reason = {}, seen = [];
				const iter = {
					[Symbol.iterator]() { return this },
					next() { return { value: Promise.reject(reason) } },
					return() { seen.push(this === iter, arguments.length); throw Error("close") }
				};
				try { for await (const x of ` + iterExpr + `(iter)) { seen.push("body"); break } }
				catch (e) { seen.push(e === reason) }
				return seen.join("|");
			`,
			want: "true|0|true",
		},
		{
			name: "await returned value on break",
			body: `
				const reason = {}, seen = [];
				const iter = {
					[Symbol.asyncIterator]: null,
					[Symbol.iterator]() { return this },
					next() { return { value: 1 } },
					return() { seen.push(arguments.length); return {done: true, value: {then(_, reject) { reject(reason) }}} }
				};
				try { for await (const x of ` + iterExpr + `(iter)) { seen.push(x); break } }
				catch (e) { seen.push(e === reason) }
				return seen.join("|");
			`,
			want: "1|0|true",
		},
		{
			name: "primitive result throws TypeError",
			body: `
				const seen = [];
				for (const key of [Symbol.iterator, Symbol.asyncIterator]) {
					const iter = { [key]() { return this }, next() { return 1 } };
					try { for await (const x of ` + iterExpr + `(iter)) break } catch (e) { seen.push(e instanceof TypeError) }
				}
				return seen.join("|");
			`,
			want: "true|true",
		},
		{
			name: "reject while done does not call return",
			body: `
				const seen = [], reason = {};
				const iter = {
					[Symbol.iterator]() { return this },
					next() { return { done: true, value: Promise.reject(reason) } },
					get return() { seen.push("close") }
				};
				try { for await (const x of ` + iterExpr + `(iter)) { seen.push("body") } }
				catch (e) { seen.push(e === reason) }
				return seen.join("|");
			`,
			want: "true",
		},
		{
			name: "throwing value getter does not call return",
			body: `
				const seen = [], reason = {};
				const iter = {
					[Symbol.iterator]() { return this },
					next() { return { get value() { throw reason } } },
					get return() { seen.push("close") }
				};
				try { for await (const x of ` + iterExpr + `(iter)) { seen.push("body") } }
				catch (e) { seen.push(e === reason) }
				return seen.join("|");
			`,
			want: "true",
		},
		{
			name: "methods receiver and arg counts",
			body: `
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
					for await (const x of ` + iterExpr + `(iter)) seen.push(x);
				}
				return seen.join("|");
			`,
			want: "0|get|true|0|1|true|0|0|get|true|0|1|true|0",
		},
		{
			name: "invalid async method does not fall back to sync iterator",
			body: `
				const src = { [Symbol.asyncIterator]: false, get [Symbol.iterator]() { throw Error("fallback") } };
				try { for await (const x of ` + iterExpr + `(src)) {} } catch (e) { return String(e instanceof TypeError) }
			`,
			want: "true",
		},
		{
			name: "async close on break calls return without reading value",
			body: `
				const seen = [];
				const iter = {
					[Symbol.asyncIterator]() { return this },
					next() { return {done: false, value: 1} },
					get return() { seen.push("get"); return function() {
						seen.push(this === iter, arguments.length);
						return {get value() { throw Error("unexpected value read") }};
					}}
				};
				for await (const x of ` + iterExpr + `(iter)) break;
				return seen.join("|");
			`,
			want: "get|true|0",
		},
		{
			name: "sync break without return method succeeds cleanly",
			body: `
				const seen = [];
				const iter = {
					[Symbol.iterator]() { return this },
					next() { return {done: false, value: 9} }
				};
				for await (const x of ` + iterExpr + `(iter)) { seen.push(x); break }
				return seen.join("|");
			`,
			want: "9",
		},
		{
			name: "body throw closes async iterator",
			body: `
				const seen = [];
				const iter = {
					[Symbol.asyncIterator]() { return this },
					next() { return Promise.resolve({done: false, value: "item"}) },
					return() { seen.push("closed"); return Promise.resolve({done: true}) }
				};
				try {
					for await (const x of ` + iterExpr + `(iter)) {
						seen.push(x);
						throw new Error("body-boom");
					}
				} catch (e) {
					seen.push(e.message);
				}
				return seen.join("|");
			`,
			want: "item|closed|body-boom",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewRuntime(RuntimeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			got := mustEval(t, r, tc.body, nil)
			if got.Value != tc.want {
				t.Fatalf("got %#v, want %q", got.Value, tc.want)
			}
		})
	}
}

func TestAsyncIterator_HostFuncStreamEarlyBreakAndErrorCleanup(t *testing.T) {
	r, err := NewRuntime(RuntimeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	var fetchCalls, closeCalls atomic.Int32
	fetch := NewFunc("fetch", func(_ context.Context, args []any) (any, error) {
		n := fetchCalls.Add(1)
		if args[0].(int64) == 99 {
			return nil, errors.New("stream-upstream-fail")
		}
		return map[string]any{"seq": n, "val": args[0]}, nil
	})
	closeStream := NewFunc("closeStream", func(_ context.Context, _ []any) (any, error) {
		closeCalls.Add(1)
		return true, nil
	})

	inputs := map[string]any{
		"fetch":       fetch,
		"closeStream": closeStream,
	}

	// Early break must invoke return() cleanup and stop fetching further pages.
	res := mustEval(t, r, `
		function makeStream(ids) {
			let idx = 0;
			return {
				[Symbol.asyncIterator]() {
					return {
						async next() {
							if (idx >= ids.length) return { done: true, value: undefined };
							const item = await inputs.fetch(ids[idx++]);
							return { done: false, value: item };
						},
						async return() {
							await inputs.closeStream();
							return { done: true, value: undefined };
						}
					};
				}
			};
		}
		const collected = [];
		for await (const item of globalThis["<doro:await>"].iter(makeStream([10, 20, 30, 40]))) {
			collected.push(item.val);
			if (item.val === 20) break;
		}
		let errMsg = "";
		try {
			for await (const item of globalThis["<doro:await>"].iter(makeStream([1, 99, 2]))) {
				collected.push(item.val);
			}
		} catch (e) {
			errMsg = e.message;
		}
		({ collected, errMsg })
	`, inputs)

	m := res.Value.(map[string]any)
	if fetchCalls.Load() != 4 {
		t.Fatalf("fetchCalls = %d, want 4 (10, 20, 1, 99)", fetchCalls.Load())
	}
	if closeCalls.Load() != 1 {
		t.Fatalf("closeCalls = %d, want 1 (early break only)", closeCalls.Load())
	}
	if errMsg, _ := m["errMsg"].(string); errMsg == "" {
		t.Fatalf("expected upstream error from failing next(), got %+v", m)
	}
}
