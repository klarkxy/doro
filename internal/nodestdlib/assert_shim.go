package nodestdlib

const assertIndexJS = `"use strict";
const util = require("util");

class AssertionError extends Error {
  constructor(options) {
    const opts = options || {};
    const generated = opts.message === undefined || opts.message === null;
    const msg = generated
      ? (util.inspect(opts.actual) + " " + (opts.operator || "==") + " " + util.inspect(opts.expected))
      : String(opts.message);
    super(msg);
    this.name = "AssertionError";
    this.code = "ERR_ASSERTION";
    this.actual = opts.actual;
    this.expected = opts.expected;
    this.operator = opts.operator || "==";
    this.generatedMessage = generated;
  }
}

function fail(message, expected, actual, operator) {
  if (message instanceof Error) throw message;
  if (arguments.length <= 1) {
    throw new AssertionError({
      message: message === undefined ? "Failed" : String(message),
      operator: "fail",
    });
  }
  throw new AssertionError({
    message: undefined,
    actual: actual,
    expected: expected,
    operator: operator || "fail",
  });
}

function ok(value, message) {
  if (!value) {
    if (message instanceof Error) throw message;
    throw new AssertionError({
      message: message === undefined ? "The expression evaluated to a falsy value" : String(message),
      actual: value,
      expected: true,
      operator: "==",
    });
  }
}

function assert(value, message) {
  ok(value, message);
}

function strictEqual(actual, expected, message) {
  if (!Object.is(actual, expected)) {
    if (message instanceof Error) throw message;
    throw new AssertionError({ actual, expected, operator: "strictEqual", message });
  }
}

function notStrictEqual(actual, expected, message) {
  if (Object.is(actual, expected)) {
    if (message instanceof Error) throw message;
    throw new AssertionError({ actual, expected, operator: "notStrictEqual", message });
  }
}

function equal(actual, expected, message) {
  // eslint-disable-next-line eqeqeq
  if (actual != expected) {
    if (message instanceof Error) throw message;
    throw new AssertionError({ actual, expected, operator: "==", message });
  }
}

function notEqual(actual, expected, message) {
  // eslint-disable-next-line eqeqeq
  if (actual == expected) {
    if (message instanceof Error) throw message;
    throw new AssertionError({ actual, expected, operator: "!=", message });
  }
}

function deepStrictEqual(actual, expected, message) {
  if (!util.isDeepStrictEqual(actual, expected)) {
    if (message instanceof Error) throw message;
    throw new AssertionError({ actual, expected, operator: "deepStrictEqual", message });
  }
}

function notDeepStrictEqual(actual, expected, message) {
  if (util.isDeepStrictEqual(actual, expected)) {
    if (message instanceof Error) throw message;
    throw new AssertionError({ actual, expected, operator: "notDeepStrictEqual", message });
  }
}

function deepEqual(actual, expected, message) {
  if (!util._isDeepEqual(actual, expected, false)) {
    if (message instanceof Error) throw message;
    throw new AssertionError({ actual, expected, operator: "deepEqual", message });
  }
}

function notDeepEqual(actual, expected, message) {
  if (util._isDeepEqual(actual, expected, false)) {
    if (message instanceof Error) throw message;
    throw new AssertionError({ actual, expected, operator: "notDeepEqual", message });
  }
}

function matchesExpectedError(err, expected) {
  if (expected === undefined || expected === null) return true;
  if (expected instanceof RegExp) {
    return expected.test(String(err));
  }
  if (typeof expected === "function") {
    const hasProto = expected.prototype !== undefined && (typeof expected.prototype === "object" || typeof expected.prototype === "function");
    const hasOwnHasInstance = typeof Symbol === "function" && Symbol.hasInstance && Object.prototype.hasOwnProperty.call(expected, Symbol.hasInstance);
    if (hasProto || hasOwnHasInstance) {
      if (err instanceof expected) return true;
      if (Error.isPrototypeOf(expected) || expected === Error) return false;
    }
    return expected(err) === true;
  }
  if (typeof expected === "object") {
    if (err === null || (typeof err !== "object" && typeof err !== "function")) return false;
    const keys = Object.keys(expected);
    if (expected instanceof Error) {
      if (!keys.includes("name")) keys.push("name");
      if (!keys.includes("message")) keys.push("message");
    } else if (keys.length === 0) {
      const e = new TypeError("The argument 'error' may not be an empty object. Received {}");
      e.code = "ERR_INVALID_ARG_VALUE";
      throw e;
    }
    for (const key of keys) {
      const exp = expected[key];
      const act = err[key];
      if (exp instanceof RegExp) {
        if (typeof act !== "string" || !exp.test(act)) return false;
      } else if (!util.isDeepStrictEqual(act, exp)) {
        return false;
      }
    }
    return true;
  }
  return false;
}

function throws(fn, error, message) {
  if (typeof fn !== "function") {
    throw new TypeError('The "fn" argument must be of type Function.');
  }
  if (typeof error === "string") {
    message = error;
    error = undefined;
  }
  let caught = false;
  let err;
  try {
    fn();
  } catch (e) {
    caught = true;
    err = e;
  }
  if (!caught) {
    throw new AssertionError({
      message: message || "Missing expected exception",
      operator: "throws",
    });
  }
  if (error !== undefined && !matchesExpectedError(err, error)) {
    throw new AssertionError({
      message: message || ("Thrown error did not match expected: " + util.inspect(err)),
      actual: err,
      expected: error,
      operator: "throws",
    });
  }
}

function doesNotThrow(fn, error, message) {
  if (typeof fn !== "function") {
    throw new TypeError('The "fn" argument must be of type Function.');
  }
  if (typeof error === "string") {
    message = error;
    error = undefined;
  }
  try {
    fn();
  } catch (err) {
    if (error === undefined || matchesExpectedError(err, error)) {
      throw new AssertionError({
        message: message || ("Got unwanted exception: " + util.inspect(err)),
        actual: err,
        operator: "doesNotThrow",
      });
    }
    throw err;
  }
}

function resolvePromiseInput(asyncFn, fnName) {
  let p;
  if (typeof asyncFn === "function") {
    // Invoke factory synchronously outside the rejection-catching try so
    // synchronous throws propagate directly instead of counting as rejections.
    p = asyncFn();
    if (p === null || (typeof p !== "object" && typeof p !== "function") || typeof p.then !== "function") {
      const e = new TypeError('Expected instance of Promise to be returned from the "' + fnName + '" function');
      e.code = "ERR_INVALID_RETURN_VALUE";
      throw e;
    }
    return p;
  }
  if (asyncFn === null || (typeof asyncFn !== "object" && typeof asyncFn !== "function") || typeof asyncFn.then !== "function") {
    const e = new TypeError('The "asyncFn" argument must be of type function or an instance of Promise.');
    e.code = "ERR_INVALID_ARG_TYPE";
    throw e;
  }
  return asyncFn;
}

async function rejects(asyncFn, error, message) {
  if (typeof error === "string") {
    message = error;
    error = undefined;
  }
  const p = resolvePromiseInput(asyncFn, "asyncFn");
  let caught = false;
  let err;
  try {
    await p;
  } catch (e) {
    caught = true;
    err = e;
  }
  if (!caught) {
    throw new AssertionError({
      message: message || "Missing expected rejection",
      operator: "rejects",
    });
  }
  if (error !== undefined && !matchesExpectedError(err, error)) {
    throw new AssertionError({
      message: message || ("Rejection did not match expected: " + util.inspect(err)),
      actual: err,
      expected: error,
      operator: "rejects",
    });
  }
}

async function doesNotReject(asyncFn, error, message) {
  if (typeof error === "string") {
    message = error;
    error = undefined;
  }
  const p = resolvePromiseInput(asyncFn, "asyncFn");
  try {
    await p;
  } catch (err) {
    if (error === undefined || matchesExpectedError(err, error)) {
      throw new AssertionError({
        message: message || ("Got unwanted rejection: " + util.inspect(err)),
        actual: err,
        operator: "doesNotReject",
      });
    }
    throw err;
  }
}

function ifError(value) {
  if (value !== null && value !== undefined) {
    throw value instanceof Error ? value : new AssertionError({
      message: "ifError got unwanted exception: " + util.inspect(value),
      actual: value,
      expected: null,
      operator: "ifError",
    });
  }
}

function match(str, regexp, message) {
  if (typeof str !== "string" || !(regexp instanceof RegExp)) {
    throw new TypeError("assert.match requires (string, RegExp)");
  }
  if (!regexp.test(str)) {
    throw new AssertionError({
      message: message || ("The input did not match the regular expression " + String(regexp)),
      actual: str,
      expected: regexp,
      operator: "match",
    });
  }
}

function doesNotMatch(str, regexp, message) {
  if (typeof str !== "string" || !(regexp instanceof RegExp)) {
    throw new TypeError("assert.doesNotMatch requires (string, RegExp)");
  }
  if (regexp.test(str)) {
    throw new AssertionError({
      message: message || ("The input was expected to not match the regular expression " + String(regexp)),
      actual: str,
      expected: regexp,
      operator: "doesNotMatch",
    });
  }
}

const strict = function strictAssert(value, message) {
  ok(value, message);
};
strict.ok = ok;
strict.equal = strictEqual;
strict.notEqual = notStrictEqual;
strict.deepEqual = deepStrictEqual;
strict.notDeepEqual = notDeepStrictEqual;
strict.strictEqual = strictEqual;
strict.notStrictEqual = notStrictEqual;
strict.deepStrictEqual = deepStrictEqual;
strict.notDeepStrictEqual = notDeepStrictEqual;
strict.throws = throws;
strict.doesNotThrow = doesNotThrow;
strict.rejects = rejects;
strict.doesNotReject = doesNotReject;
strict.fail = fail;
strict.ifError = ifError;
strict.match = match;
strict.doesNotMatch = doesNotMatch;
strict.AssertionError = AssertionError;
strict.strict = strict;

assert.ok = ok;
assert.equal = equal;
assert.notEqual = notEqual;
assert.deepEqual = deepEqual;
assert.notDeepEqual = notDeepEqual;
assert.strictEqual = strictEqual;
assert.notStrictEqual = notStrictEqual;
assert.deepStrictEqual = deepStrictEqual;
assert.notDeepStrictEqual = notDeepStrictEqual;
assert.throws = throws;
assert.doesNotThrow = doesNotThrow;
assert.rejects = rejects;
assert.doesNotReject = doesNotReject;
assert.fail = fail;
assert.ifError = ifError;
assert.match = match;
assert.doesNotMatch = doesNotMatch;
assert.AssertionError = AssertionError;
assert.strict = strict;

module.exports = assert;
`

const assertStrictJS = `"use strict";
module.exports = require("assert").strict;
`
