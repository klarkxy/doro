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
    return expected.test(String(err && err.message !== undefined ? err.message : err));
  }
  if (typeof expected === "function") {
    if (err instanceof expected) return true;
    try {
      return expected(err) === true;
    } catch (_) {
      return false;
    }
  }
  if (typeof expected === "object") {
    if (err === null || typeof err !== "object") return false;
    for (const key of Object.keys(expected)) {
      const exp = expected[key];
      const act = err[key];
      if (exp instanceof RegExp) {
        if (!exp.test(String(act))) return false;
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

async function rejects(asyncFn, error, message) {
  if (typeof error === "string") {
    message = error;
    error = undefined;
  }
  let caught = false;
  let err;
  try {
    const p = typeof asyncFn === "function" ? asyncFn() : asyncFn;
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
  try {
    const p = typeof asyncFn === "function" ? asyncFn() : asyncFn;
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
