// Baseline async iterator adapter for Wave 1 (#348).
// TODO(#349): verify full for-await iterator semantics with MoeJS in #349.
package moengine

// Part of the per-VM bootstrap. Capture the intrinsics before a submission
// can replace them. The adapter only serves for-await (next and return).
const asyncIteratorJS = `
  const iteratorKey = Symbol.iterator, asyncIteratorKey = Symbol.asyncIterator;
  const apply = Reflect.apply, IteratorTypeError = TypeError;

  function iteratorObject(value) {
    if (value === null || (typeof value !== "object" && typeof value !== "function")) {
      throw new IteratorTypeError("Iterator result is not an object");
    }
    return value;
  }

  async function syncStep(iter, next, closing, guard) {
    const method = closing ? iter.return : next;
    if (closing && method == null) return { __proto__: null, done: true };
    const result = iteratorObject(apply(method, iter, []));
    const done = !!result.done;
    const raw = result.value;
    try {
      const value = (guard.resume(await guard(raw, true)) || await guard())();
      return { __proto__: null, done, value };
    } catch (error) {
      if (!done && !closing) {
        try {
          const close = iter.return;
          if (close != null) apply(close, iter, []);
        } catch (_) {
        }
      }
      throw error;
    }
  }

  function forwardRecord(result) {
    const record = iteratorObject(result);
    return {
      __proto__: null,
      get done() { return record.done },
      get value() { return record.value }
    };
  }

  function wrapAsyncIter(src, guard) {
    if (src == null) return src;
    return {
      [asyncIteratorKey]() {
        const method = src[asyncIteratorKey];
        const sync = method == null;
        const iter = iteratorObject(apply(sync ? src[iteratorKey] : method, src, []));
        const next = iter.next;
        if (sync) {
          return {
            next() { return guard(syncStep(iter, next, false, guard)) },
            return() { return guard(syncStep(iter, next, true, guard)) }
          };
        }
        return {
          next() { return guard(apply(next, iter, [])) },
          get return() {
            const close = iter.return;
            if (close == null) return undefined;
            return () => guard(apply(close, iter, []));
          }
        };
      }
    };
  }
`
