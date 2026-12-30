package nodestdlib

const timersIndexJS = `"use strict";
module.exports = {
  setTimeout: globalThis.setTimeout,
  clearTimeout: globalThis.clearTimeout,
  setInterval: globalThis.setInterval,
  clearInterval: globalThis.clearInterval,
  setImmediate: globalThis.setImmediate,
  clearImmediate: globalThis.clearImmediate,
};
`

const timersPromisesJS = `"use strict";

function abortErr(signal) {
  if (signal && signal.reason !== undefined) return signal.reason;
  const err = new Error("The operation was aborted");
  err.name = "AbortError";
  err.code = "ABORT_ERR";
  return err;
}

function setTimeoutPromise(delay, value, options) {
  const ms = delay === undefined ? 1 : Number(delay);
  if (!Number.isFinite(ms) || ms < 0) {
    return Promise.reject(new RangeError("The \"delay\" argument must be a non-negative finite number"));
  }
  const signal = options && options.signal;
  if (signal && signal.aborted) {
    return Promise.reject(abortErr(signal));
  }
  return new Promise(function (resolve, reject) {
    let settled = false;
    function onAbort() {
      if (settled) return;
      settled = true;
      clearTimeout(id);
      reject(abortErr(signal));
    }
    const id = globalThis.setTimeout(function () {
      if (settled) return;
      settled = true;
      if (signal && typeof signal.removeEventListener === "function") {
        signal.removeEventListener("abort", onAbort);
      }
      resolve(value);
    }, ms);
    if (signal) {
      signal.addEventListener("abort", onAbort, { once: true });
    }
  });
}

function setImmediatePromise(value, options) {
  const signal = options && options.signal;
  if (signal && signal.aborted) {
    return Promise.reject(abortErr(signal));
  }
  return new Promise(function (resolve, reject) {
    let settled = false;
    function onAbort() {
      if (settled) return;
      settled = true;
      globalThis.clearImmediate(id);
      reject(abortErr(signal));
    }
    const id = globalThis.setImmediate(function () {
      if (settled) return;
      settled = true;
      if (signal && typeof signal.removeEventListener === "function") {
        signal.removeEventListener("abort", onAbort);
      }
      resolve(value);
    });
    if (signal) {
      signal.addEventListener("abort", onAbort, { once: true });
    }
  });
}

async function* setIntervalPromise(delay, value, options) {
  const ms = delay === undefined ? 1 : Number(delay);
  if (!Number.isFinite(ms) || ms < 0) {
    throw new RangeError("The \"delay\" argument must be a non-negative finite number");
  }
  const signal = options && options.signal;
  while (true) {
    if (signal && signal.aborted) {
      throw abortErr(signal);
    }
    await setTimeoutPromise(ms, value, options);
    yield value;
  }
}

module.exports = {
  setTimeout: setTimeoutPromise,
  setImmediate: setImmediatePromise,
  setInterval: setIntervalPromise,
};
`
