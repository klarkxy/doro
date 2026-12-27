package engine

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

  // AsyncFromSyncIterator awaits the value, including on return and done.
  // Only a failure resolving an unfinished next value closes the source.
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
          // Preserve the original rejection even when cleanup throws.
        }
      }
      throw error;
    }
  }

  // Native async iterators await the result object, never its value.
  // Forward only the fields the engine reads, after the cancellation check.
  // Resolving the gate with the original object would read "then" again.
  function forwardRecord(result) {
    const record = iteratorObject(result);
    return {
      __proto__: null,
      get done() { return record.done },
      get value() { return record.value }
    };
  }

  function wrapAsyncIter(src, guard, frame) {
    if (src == null) return src;
    return {
      [asyncIteratorKey]() {
        const method = src[asyncIteratorKey];
        const sync = method == null;
        const iter = iteratorObject(apply(sync ? src[iteratorKey] : method, src, []));
        const next = iter.next;
        if (sync) {
          return {
            next() { return guard(syncStep(iter, next, false, guard), false, frame) },
            return() { return guard(syncStep(iter, next, true, guard), false, frame) }
          };
        }
        return {
          next() { return guard(apply(next, iter, []), false, frame) },
          get return() {
            const close = iter.return;
            if (close == null) return undefined;
            return () => guard(apply(close, iter, []), false, frame);
          }
        };
      }
    };
  }
`
