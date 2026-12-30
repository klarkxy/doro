package nodestdlib

const utilTypesJS = `"use strict";

const objToString = Object.prototype.toString;

const types = {
  isDate(v) { return v instanceof Date || objToString.call(v) === "[object Date]"; },
  isRegExp(v) { return v instanceof RegExp || objToString.call(v) === "[object RegExp]"; },
  isPromise(v) { return v instanceof Promise || objToString.call(v) === "[object Promise]"; },
  isMap(v) { return v instanceof Map || objToString.call(v) === "[object Map]"; },
  isSet(v) { return v instanceof Set || objToString.call(v) === "[object Set]"; },
  isWeakMap(v) { return v instanceof WeakMap || objToString.call(v) === "[object WeakMap]"; },
  isWeakSet(v) { return v instanceof WeakSet || objToString.call(v) === "[object WeakSet]"; },
  isArrayBuffer(v) { return v instanceof ArrayBuffer || objToString.call(v) === "[object ArrayBuffer]"; },
  isSharedArrayBuffer(v) { return typeof SharedArrayBuffer === "function" && (v instanceof SharedArrayBuffer || objToString.call(v) === "[object SharedArrayBuffer]"); },
  isAnyArrayBuffer(v) { return types.isArrayBuffer(v) || types.isSharedArrayBuffer(v); },
  isArrayBufferView(v) { return ArrayBuffer.isView(v); },
  isDataView(v) { return v instanceof DataView || objToString.call(v) === "[object DataView]"; },
  isTypedArray(v) { return ArrayBuffer.isView(v) && !(v instanceof DataView); },
  isUint8Array(v) { return v instanceof Uint8Array; },
  isUint8ClampedArray(v) { return v instanceof Uint8ClampedArray; },
  isUint16Array(v) { return v instanceof Uint16Array; },
  isUint32Array(v) { return v instanceof Uint32Array; },
  isInt8Array(v) { return v instanceof Int8Array; },
  isInt16Array(v) { return v instanceof Int16Array; },
  isInt32Array(v) { return v instanceof Int32Array; },
  isFloat32Array(v) { return v instanceof Float32Array; },
  isFloat64Array(v) { return v instanceof Float64Array; },
  isBigInt64Array(v) { return typeof BigInt64Array === "function" && v instanceof BigInt64Array; },
  isBigUint64Array(v) { return typeof BigUint64Array === "function" && v instanceof BigUint64Array; },
  isNativeError(v) { return v instanceof Error || objToString.call(v) === "[object Error]"; },
  isAsyncFunction(v) { return typeof v === "function" && objToString.call(v) === "[object AsyncFunction]"; },
  isGeneratorFunction(v) { return typeof v === "function" && objToString.call(v) === "[object GeneratorFunction]"; },
  isGeneratorObject(v) { return v != null && objToString.call(v) === "[object Generator]"; },
  isBooleanObject(v) { return typeof v === "object" && v !== null && objToString.call(v) === "[object Boolean]"; },
  isNumberObject(v) { return typeof v === "object" && v !== null && objToString.call(v) === "[object Number]"; },
  isStringObject(v) { return typeof v === "object" && v !== null && objToString.call(v) === "[object String]"; },
  isSymbolObject(v) { return typeof v === "object" && v !== null && objToString.call(v) === "[object Symbol]"; },
  isBigIntObject(v) { return typeof v === "object" && v !== null && objToString.call(v) === "[object BigInt]"; },
  isBoxedPrimitive(v) {
    return types.isBooleanObject(v) || types.isNumberObject(v) || types.isStringObject(v) || types.isSymbolObject(v) || types.isBigIntObject(v);
  },
  isArgumentsObject(v) { return v != null && objToString.call(v) === "[object Arguments]"; },
  isMapIterator(v) { return v != null && objToString.call(v) === "[object Map Iterator]"; },
  isSetIterator(v) { return v != null && objToString.call(v) === "[object Set Iterator]"; },
};

module.exports = types;
`

const utilIndexJS = `"use strict";
const types = require("util/types");

const kCustomPromisifiedSymbol = Symbol.for("nodejs.util.promisify.custom");
const kCustomInspectSymbol = Symbol.for("nodejs.util.inspect.custom");

function promisify(original) {
  if (typeof original !== "function") {
    const err = new TypeError('The "original" argument must be of type Function.');
    err.code = "ERR_INVALID_ARG_TYPE";
    throw err;
  }
  if (kCustomPromisifiedSymbol in original && original[kCustomPromisifiedSymbol] !== undefined) {
    const custom = original[kCustomPromisifiedSymbol];
    if (typeof custom !== "function") {
      const err = new TypeError("The [util.promisify.custom] property must be of type Function.");
      err.code = "ERR_INVALID_ARG_TYPE";
      throw err;
    }
    if (custom[kCustomPromisifiedSymbol] !== custom) {
      try {
        Object.defineProperty(custom, kCustomPromisifiedSymbol, {
          value: custom,
          enumerable: false,
          writable: false,
          configurable: true,
        });
      } catch (_) {}
    }
    return custom;
  }
  function fn() {
    const self = this;
    const args = Array.prototype.slice.call(arguments);
    return new Promise(function (resolve, reject) {
      args.push(function (err, value) {
        if (err) reject(err);
        else resolve(value);
      });
      try {
        original.apply(self, args);
      } catch (err) {
        reject(err);
      }
    });
  }
  Object.setPrototypeOf(fn, Object.getPrototypeOf(original));
  Object.defineProperty(fn, kCustomPromisifiedSymbol, {
    value: fn,
    enumerable: false,
    writable: false,
    configurable: true,
  });
  return fn;
}
promisify.custom = kCustomPromisifiedSymbol;

function callbackify(original) {
  if (typeof original !== "function") {
    const err = new TypeError('The "original" argument must be of type Function.');
    err.code = "ERR_INVALID_ARG_TYPE";
    throw err;
  }
  function callbackified() {
    const self = this;
    const args = Array.prototype.slice.call(arguments);
    const cb = args.pop();
    if (typeof cb !== "function") {
      const err = new TypeError("The last argument must be of type Function.");
      err.code = "ERR_INVALID_ARG_TYPE";
      throw err;
    }
    const ret = original.apply(self, args);
    Promise.resolve(ret).then(
      function (res) {
        cb.call(self, null, res);
      },
      function (err) {
        if (!err) {
          const wrapped = new Error("Promise was rejected with a falsy value");
          wrapped.code = "ERR_FALSY_VALUE_REJECTION";
          wrapped.reason = err;
          cb.call(self, wrapped);
        } else {
          cb.call(self, err);
        }
      }
    );
  }
  return callbackified;
}

function inspectValue(val, opts, depth, seen) {
  if (val === null) return "null";
  if (val === undefined) return "undefined";
  const t = typeof val;
  if (t === "boolean" || t === "number") {
    return Object.is(val, -0) ? "-0" : String(val);
  }
  if (t === "bigint") return String(val) + "n";
  if (t === "symbol") return String(val);
  if (t === "string") return JSON.stringify(val);
  if (t === "function") {
    return val.name ? "[Function: " + val.name + "]" : "[Function (anonymous)]";
  }

  if (typeof val[kCustomInspectSymbol] === "function") {
    return String(val[kCustomInspectSymbol](depth, opts, inspect));
  }
  if (types.isDate(val)) {
    return Number.isNaN(val.getTime()) ? "Invalid Date" : val.toISOString();
  }
  if (types.isRegExp(val)) return String(val);
  if (types.isNativeError(val)) {
    return val.stack ? String(val.stack) : (val.name + ": " + val.message);
  }

  if (seen.has(val)) {
    return "[Circular *" + seen.get(val) + "]";
  }
  const maxDepth = opts.depth === null ? Infinity : (typeof opts.depth === "number" ? opts.depth : 2);
  if (depth > maxDepth) {
    return Array.isArray(val) ? "[Array]" : "[Object]";
  }

  const nextSeen = new Map(seen);
  nextSeen.set(val, nextSeen.size + 1);
  const maxArr = typeof opts.maxArrayLength === "number" ? opts.maxArrayLength : 100;

  if (Array.isArray(val)) {
    const lim = Math.min(val.length, maxArr);
    const items = [];
    for (let i = 0; i < lim; i++) {
      items.push(inspectValue(val[i], opts, depth + 1, nextSeen));
    }
    if (val.length > lim) items.push("... " + (val.length - lim) + " more items");
    return "[ " + items.join(", ") + " ]";
  }
  if (types.isTypedArray(val)) {
    const name = val.constructor ? val.constructor.name : "TypedArray";
    const lim = Math.min(val.length, maxArr);
    const items = [];
    for (let i = 0; i < lim; i++) items.push(String(val[i]));
    if (val.length > lim) items.push("... " + (val.length - lim) + " more items");
    return name + "(" + val.length + ") [ " + items.join(", ") + " ]";
  }
  if (types.isMap(val)) {
    const items = [];
    for (const [k, v] of val.entries()) {
      items.push(inspectValue(k, opts, depth + 1, nextSeen) + " => " + inspectValue(v, opts, depth + 1, nextSeen));
    }
    return "Map(" + val.size + ") { " + items.join(", ") + " }";
  }
  if (types.isSet(val)) {
    const items = [];
    for (const v of val.values()) {
      items.push(inspectValue(v, opts, depth + 1, nextSeen));
    }
    return "Set(" + val.size + ") { " + items.join(", ") + " }";
  }

  const keys = opts.showHidden ? Object.getOwnPropertyNames(val) : Object.keys(val);
  const parts = [];
  for (let i = 0; i < keys.length; i++) {
    const k = keys[i];
    const formattedKey = /^[a-zA-Z_$][a-zA-Z0-9_$]*$/.test(k) ? k : JSON.stringify(k);
    parts.push(formattedKey + ": " + inspectValue(val[k], opts, depth + 1, nextSeen));
  }
  const ctorName = val.constructor && val.constructor.name && val.constructor.name !== "Object"
    ? val.constructor.name + " "
    : "";
  return parts.length === 0 ? ctorName + "{}" : ctorName + "{ " + parts.join(", ") + " }";
}

function inspect(value, options) {
  return inspectValue(value, options || {}, 0, new Map());
}
inspect.custom = kCustomInspectSymbol;

function formatWithOptions(inspectOptions, first) {
  const args = Array.prototype.slice.call(arguments, 1);
  if (args.length === 0) return "";
  if (typeof first !== "string") {
    return args.map(function (a) {
      return typeof a === "string" ? a : inspect(a, inspectOptions);
    }).join(" ");
  }
  if (args.length === 1) {
    return first;
  }
  let idx = 1;
  let out = "";
  for (let i = 0; i < first.length; i++) {
    if (first[i] === "%" && i + 1 < first.length) {
      const next = first[i + 1];
      if (next === "%") {
        out += "%";
        i++;
        continue;
      }
      if (idx < args.length) {
        if (next === "s") {
          out += String(args[idx++]);
          i++;
          continue;
        }
        if (next === "d") {
          const v = args[idx++];
          out += typeof v === "bigint" ? String(v) + "n" : String(Number(v));
          i++;
          continue;
        }
        if (next === "i") {
          const v = args[idx++];
          out += typeof v === "bigint" ? String(v) + "n" : String(parseInt(v, 10));
          i++;
          continue;
        }
        if (next === "f") {
          out += String(parseFloat(args[idx++]));
          i++;
          continue;
        }
        if (next === "j") {
          const target = args[idx++];
          try {
            out += JSON.stringify(target);
          } catch (err) {
            if (err && /circular|cyclic/i.test(String(err.message || err))) {
              out += "[Circular]";
            } else {
              throw err;
            }
          }
          i++;
          continue;
        }
        if (next === "o") {
          out += inspect(args[idx++], Object.assign({}, inspectOptions, { showHidden: true, depth: 4 }));
          i++;
          continue;
        }
        if (next === "O") {
          out += inspect(args[idx++], inspectOptions);
          i++;
          continue;
        }
        if (next === "c") {
          idx++;
          i++;
          continue;
        }
      }
    }
    out += first[i];
  }
  while (idx < args.length) {
    const v = args[idx++];
    out += " " + (typeof v === "string" ? v : inspect(v, inspectOptions));
  }
  return out;
}

function format() {
  const args = [{}].concat(Array.prototype.slice.call(arguments));
  return formatWithOptions.apply(null, args);
}

function deprecate(fn, msg, code) {
  let warned = false;
  return function deprecated() {
    if (!warned) {
      warned = true;
      if (typeof globalThis.process === "object" && globalThis.process && typeof globalThis.process.emitWarning === "function") {
        globalThis.process.emitWarning(msg, "DeprecationWarning", code);
      }
    }
    return fn.apply(this, arguments);
  };
}

function inherits(ctor, superCtor) {
  if (typeof ctor !== "function") {
    throw new TypeError('The "ctor" argument must be of type Function.');
  }
  if (typeof superCtor !== "function") {
    throw new TypeError('The "superCtor" argument must be of type Function.');
  }
  if (superCtor.prototype === undefined) {
    throw new TypeError('The "superCtor.prototype" property must be of type Object.');
  }
  ctor.super_ = superCtor;
  Object.setPrototypeOf(ctor.prototype, superCtor.prototype);
}

function isPrimitive(v) {
  return v === null || (typeof v !== "object" && typeof v !== "function");
}

function isDeepEqualInternal(a, b, strict, seenA, seenB) {
  if (a === b) {
    if (a !== 0) return true;
    return strict ? Object.is(a, b) : true;
  }
  if (strict) {
    if (typeof a === "number" && typeof b === "number" && Number.isNaN(a) && Number.isNaN(b)) {
      return true;
    }
    if (isPrimitive(a) || isPrimitive(b)) return false;
  } else {
    if (isPrimitive(a) && isPrimitive(b)) {
      // eslint-disable-next-line eqeqeq
      return a == b || (Number.isNaN(a) && Number.isNaN(b));
    }
    if (isPrimitive(a) || isPrimitive(b)) return false;
  }
  if (typeof a === "function" || typeof b === "function") {
    return a === b;
  }
  if (strict && Object.getPrototypeOf(a) !== Object.getPrototypeOf(b)) {
    return false;
  }

  // Bidirectional active-path cycle detection (cleaned on exit so shared
  // sibling references are compared independently).
  const prevA = seenA.get(a);
  const prevB = seenB.get(b);
  if (prevA !== undefined || prevB !== undefined) {
    return prevA === b && prevB === a;
  }
  seenA.set(a, b);
  seenB.set(b, a);
  try {
    return compareObjects(a, b, strict, seenA, seenB);
  } finally {
    seenA.delete(a);
    seenB.delete(b);
  }
}

function compareExtraKeys(a, b, strict, seenA, seenB, skipArrayIndices) {
  const keysA = Object.keys(a);
  const keysB = Object.keys(b);
  if (keysA.length !== keysB.length) return false;
  for (let i = 0; i < keysA.length; i++) {
    const k = keysA[i];
    if (skipArrayIndices) {
      const idx = Number(k);
      if (Number.isInteger(idx) && idx >= 0 && idx < a.length && String(idx) === k) continue;
    }
    if (!Object.prototype.hasOwnProperty.call(b, k)) return false;
    if (!isDeepEqualInternal(a[k], b[k], strict, seenA, seenB)) return false;
  }
  if (strict) {
    const symsA = Object.getOwnPropertySymbols(a).filter((s) => Object.prototype.propertyIsEnumerable.call(a, s));
    const symsB = Object.getOwnPropertySymbols(b).filter((s) => Object.prototype.propertyIsEnumerable.call(b, s));
    if (symsA.length !== symsB.length) return false;
    for (let i = 0; i < symsA.length; i++) {
      const s = symsA[i];
      if (!Object.prototype.propertyIsEnumerable.call(b, s)) return false;
      if (!isDeepEqualInternal(a[s], b[s], strict, seenA, seenB)) return false;
    }
  }
  return true;
}

function compareObjects(a, b, strict, seenA, seenB) {
  if (types.isDate(a) || types.isDate(b)) {
    if (!types.isDate(a) || !types.isDate(b)) return false;
    if (!Object.is(a.getTime(), b.getTime())) return false;
    return compareExtraKeys(a, b, strict, seenA, seenB, false);
  }
  if (types.isRegExp(a) || types.isRegExp(b)) {
    if (!types.isRegExp(a) || !types.isRegExp(b)) return false;
    if (a.source !== b.source || a.flags !== b.flags) return false;
    return compareExtraKeys(a, b, strict, seenA, seenB, false);
  }
  if (types.isNativeError(a) || types.isNativeError(b)) {
    if (!types.isNativeError(a) || !types.isNativeError(b)) return false;
    if (a.name !== b.name || a.message !== b.message) return false;
    if (("cause" in a) !== ("cause" in b)) return false;
    if ("cause" in a && !isDeepEqualInternal(a.cause, b.cause, strict, seenA, seenB)) return false;
    return compareExtraKeys(a, b, strict, seenA, seenB, false);
  }
  if (types.isArrayBuffer(a) || types.isArrayBuffer(b)) {
    if (!types.isArrayBuffer(a) || !types.isArrayBuffer(b)) return false;
    if (a.byteLength !== b.byteLength) return false;
    const va = new Uint8Array(a);
    const vb = new Uint8Array(b);
    for (let i = 0; i < va.length; i++) {
      if (va[i] !== vb[i]) return false;
    }
    return compareExtraKeys(a, b, strict, seenA, seenB, false);
  }
  if (types.isArrayBufferView(a) || types.isArrayBufferView(b)) {
    if (!types.isArrayBufferView(a) || !types.isArrayBufferView(b)) return false;
    if (a.byteLength !== b.byteLength) return false;
    const va = new Uint8Array(a.buffer, a.byteOffset, a.byteLength);
    const vb = new Uint8Array(b.buffer, b.byteOffset, b.byteLength);
    for (let i = 0; i < va.length; i++) {
      if (va[i] !== vb[i]) return false;
    }
    return compareExtraKeys(a, b, strict, seenA, seenB, false);
  }
  if (Array.isArray(a) || Array.isArray(b)) {
    if (!Array.isArray(a) || !Array.isArray(b) || a.length !== b.length) return false;
    for (let i = 0; i < a.length; i++) {
      const hasA = Object.prototype.hasOwnProperty.call(a, i);
      const hasB = Object.prototype.hasOwnProperty.call(b, i);
      if (hasA !== hasB) return false;
      if (hasA && !isDeepEqualInternal(a[i], b[i], strict, seenA, seenB)) return false;
    }
    return compareExtraKeys(a, b, strict, seenA, seenB, true);
  }
  if (types.isSet(a) || types.isSet(b)) {
    if (!types.isSet(a) || !types.isSet(b) || a.size !== b.size) return false;
    const remaining = Array.from(b);
    for (const v of a) {
      let matchedIdx = -1;
      for (let i = 0; i < remaining.length; i++) {
        if (isDeepEqualInternal(v, remaining[i], strict, new Map(seenA), new Map(seenB))) {
          matchedIdx = i;
          break;
        }
      }
      if (matchedIdx === -1) return false;
      remaining.splice(matchedIdx, 1);
    }
    return compareExtraKeys(a, b, strict, seenA, seenB, false);
  }
  if (types.isMap(a) || types.isMap(b)) {
    if (!types.isMap(a) || !types.isMap(b) || a.size !== b.size) return false;
    const remaining = Array.from(b.entries());
    for (const [ka, va] of a.entries()) {
      let matchedIdx = -1;
      for (let i = 0; i < remaining.length; i++) {
        const [kb, vb] = remaining[i];
        if (isDeepEqualInternal(ka, kb, strict, new Map(seenA), new Map(seenB)) &&
            isDeepEqualInternal(va, vb, strict, new Map(seenA), new Map(seenB))) {
          matchedIdx = i;
          break;
        }
      }
      if (matchedIdx === -1) return false;
      remaining.splice(matchedIdx, 1);
    }
    return compareExtraKeys(a, b, strict, seenA, seenB, false);
  }

  return compareExtraKeys(a, b, strict, seenA, seenB, false);
}

function isDeepStrictEqual(a, b) {
  return isDeepEqualInternal(a, b, true, new Map(), new Map());
}

function stripVTControlCharacters(str) {
  if (typeof str !== "string") {
    throw new TypeError('The "str" argument must be of type string.');
  }
  return str.replace(/\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g, "");
}

module.exports = {
  promisify,
  callbackify,
  inspect,
  format,
  formatWithOptions,
  deprecate,
  inherits,
  isDeepStrictEqual,
  stripVTControlCharacters,
  types,
  TextEncoder: globalThis.TextEncoder,
  TextDecoder: globalThis.TextDecoder,
  _isDeepEqual: function (a, b, strict) { return isDeepEqualInternal(a, b, Boolean(strict), new Map(), new Map()); },
};
`
