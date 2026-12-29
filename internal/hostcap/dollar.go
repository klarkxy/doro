package hostcap

// dollarModuleSource implements `$` as pure JS syntax sugar over require("exec").run
// with zero shell involvement and identical semantics across Windows, Linux, and macOS:
//   - Tokenization uses strings.raw so backslashes are literal (e.g. C:\foo stays C:\foo).
//   - Whitespace splits tokens; single and double quotes group tokens (no backslash escapes).
//   - Scalar interpolations are ALWAYS a single argument (or concatenated into the current token).
//   - Array interpolations expand into multiple separate arguments.
//   - No glob, $VAR, ~, or shell operator expansion.
//   - Returns a thenable ProcessPromise resolving to { stdout, stderr, exitCode, ... }
//     with .text(), .json(), .lines() (CRLF-safe), .bytes() (Uint8Array), and .nothrow().
//   - Non-zero exit or timeout rejects by default unless .nothrow() is called.
const dollarModuleSource = `"use strict";
const execMod = require("exec");
const _ObjectAssign = Object.assign;
const _ObjectCreate = Object.create;
const _ObjectDefineProperties = Object.defineProperties;
const _ObjectDefineProperty = Object.defineProperty;
const _ObjectGetPrototypeOf = Object.getPrototypeOf;
const _ObjectKeys = Object.keys;
let procHost = null;
try {
  procHost = require("doro/internal/process");
} catch (_) {}

function utf8Encode(str) {
  const bytes = [];
  for (let i = 0; i < str.length; i++) {
    let cp = str.charCodeAt(i);
    if (cp >= 0xD800 && cp <= 0xDBFF && i + 1 < str.length) {
      const next = str.charCodeAt(i + 1);
      if (next >= 0xDC00 && next <= 0xDFFF) {
        cp = ((cp - 0xD800) << 10) + (next - 0xDC00) + 0x10000;
        i++;
      }
    }
    if (cp < 0x80) {
      bytes.push(cp);
    } else if (cp < 0x800) {
      bytes.push(0xC0 | (cp >> 6), 0x80 | (cp & 0x3F));
    } else if (cp < 0x10000) {
      bytes.push(0xE0 | (cp >> 12), 0x80 | ((cp >> 6) & 0x3F), 0x80 | (cp & 0x3F));
    } else {
      bytes.push(
        0xF0 | (cp >> 18),
        0x80 | ((cp >> 12) & 0x3F),
        0x80 | ((cp >> 6) & 0x3F),
        0x80 | (cp & 0x3F)
      );
    }
  }
  return new Uint8Array(bytes);
}

function splitLinesCRLF(str) {
  if (!str) return [];
  const normalized = str.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
  const parts = normalized.split("\n");
  if (parts.length > 0 && parts[parts.length - 1] === "") {
    parts.pop();
  }
  return parts;
}

function parseJSONStripBOM(str) {
  const s = typeof str === "string" && str.length > 0 && str.charCodeAt(0) === 0xFEFF
    ? str.slice(1)
    : str;
  return JSON.parse(s);
}

function makeHiddenMethodDesc(fn) {
  const desc = _ObjectCreate(null);
  desc.value = fn;
  desc.enumerable = false;
  desc.writable = false;
  desc.configurable = false;
  return desc;
}

function decorateOutput(res) {
  const out = {
    stdout: res.stdout,
    stderr: res.stderr,
    exitCode: res.exitCode,
    stdoutTruncated: !!res.stdoutTruncated,
    stderrTruncated: !!res.stderrTruncated,
    timedOut: !!res.timedOut,
    durationMs: res.durationMs
  };
  const props = _ObjectCreate(null);
  props.text = makeHiddenMethodDesc(function () { return out.stdout; });
  props.json = makeHiddenMethodDesc(function () { return parseJSONStripBOM(out.stdout); });
  props.lines = makeHiddenMethodDesc(function () { return splitLinesCRLF(out.stdout); });
  props.bytes = makeHiddenMethodDesc(function () { return utf8Encode(out.stdout); });
  _ObjectDefineProperties(out, props);
  return out;
}

function makeProcessError(cmd, args, res) {
  let detail = res.timedOut
    ? "command timed out"
    : "exit code " + res.exitCode;
  const errSnippet = (res.stderr || "").trim();
  if (errSnippet) {
    const clipped = errSnippet.length > 400 ? errSnippet.slice(0, 400) + "..." : errSnippet;
    detail += ": " + clipped;
  }
  const err = new Error("$ command failed (" + cmd + "): " + detail);
  err.name = "ProcessError";
  err.command = cmd;
  err.args = args.slice();
  err.exitCode = res.exitCode;
  err.stdout = res.stdout;
  err.stderr = res.stderr;
  err.timedOut = !!res.timedOut;
  err.durationMs = res.durationMs;
  return err;
}

function isSpace(ch) {
  return ch === " " || ch === "\t" || ch === "\n" || ch === "\r";
}

function parseTemplate(strings, values) {
  if (!strings || !Array.isArray(strings)) {
    throw new TypeError("$ must be invoked as a tagged template literal");
  }
  const rawList = Array.isArray(strings.raw) ? strings.raw : strings;
  const tokens = [];
  let cur = "";
  let hasCur = false;
  let quote = "";

  function flush() {
    if (hasCur) {
      tokens.push(cur);
      cur = "";
      hasCur = false;
    }
  }

  for (let i = 0; i < rawList.length; i++) {
    const seg = String(rawList[i]);
    for (let j = 0; j < seg.length; j++) {
      const ch = seg[j];
      if (quote !== "") {
        if (ch === quote) {
          quote = "";
        } else {
          cur += ch;
          hasCur = true;
        }
      } else if (ch === "'" || ch === "\"") {
        quote = ch;
        hasCur = true;
      } else if (isSpace(ch)) {
        flush();
      } else {
        cur += ch;
        hasCur = true;
      }
    }

    if (i < values.length) {
      const val = values[i];
      if (Array.isArray(val)) {
        if (quote !== "") {
          throw new SyntaxError("$ array interpolation cannot be used inside quotes");
        }
        const nextSeg = i + 1 < rawList.length ? String(rawList[i + 1]) : "";
        if (hasCur || (nextSeg.length > 0 && !isSpace(nextSeg[0]))) {
          throw new SyntaxError("$ array interpolation must be separated from adjacent text by whitespace");
        }
        for (let k = 0; k < val.length; k++) {
          const item = val[k];
          if (item === null || item === undefined) {
            throw new TypeError("$ interpolated array element must not be null or undefined");
          }
          tokens.push(String(item));
        }
      } else {
        if (val === null || val === undefined) {
          throw new TypeError("$ interpolated value must not be null or undefined");
        }
        cur += String(val);
        hasCur = true;
      }
    }
  }

  if (quote !== "") {
    throw new SyntaxError("unterminated " + quote + " quote in $ template");
  }
  flush();
  return tokens;
}

function runCommand(cmd, args, baseOpts) {
  let allowNonZero = false;
  let quiet = false;
  let timeoutMs = null;
  let stdinStr = null;
  let envBatches = null;
  let secretEnvOverrides = null;
  let started = null;

  function ensureStarted() {
    if (started) return started;
    const opts = _ObjectAssign(_ObjectCreate(null), baseOpts || {});
    if (quiet) {
      opts.quiet = true;
    }
    if (timeoutMs !== null && timeoutMs !== undefined) {
      opts.timeoutMs = timeoutMs;
    }
    if (stdinStr !== null) {
      opts.stdin = stdinStr;
    }
    if (envBatches !== null && envBatches.length > 0) {
      if (envBatches.length === 1) {
        opts.env = envBatches[0];
      } else if (procHost && typeof procHost.mergeEnvBatches === "function") {
        try {
          opts.env = procHost.mergeEnvBatches(envBatches);
        } catch (err) {
          started = Promise.reject(err);
          return started;
        }
      } else {
        const merged = _ObjectCreate(null);
        for (let b = 0; b < envBatches.length; b++) {
          const ks = _ObjectKeys(envBatches[b]);
          for (let i = 0; i < ks.length; i++) {
            merged[ks[i]] = envBatches[b][ks[i]];
          }
        }
        opts.env = merged;
      }
    }
    if (secretEnvOverrides !== null) {
      opts.secretEnv = secretEnvOverrides;
    }
    started = Promise.resolve(execMod.run(cmd, args, opts)).then(function (res) {
      if (!allowNonZero && (res.exitCode !== 0 || res.timedOut)) {
        throw makeProcessError(cmd, args, res);
      }
      return decorateOutput(res);
    });
    return started;
  }

  const wrapper = {
    nothrow(flag) {
      allowNonZero = flag === undefined ? true : !!flag;
      return wrapper;
    },
    quiet(flag) {
      quiet = flag === undefined ? true : !!flag;
      return wrapper;
    },
    timeout(ms) {
      timeoutMs = ms === undefined ? null : ms;
      return wrapper;
    },
    stdin(text) {
      stdinStr = String(text);
      return wrapper;
    },
    env(vars) {
      if (vars === undefined || vars === null) {
        envBatches = null;
        return wrapper;
      }
      if (typeof vars !== "object" || Array.isArray(vars)) {
        throw new TypeError("$.env(vars) expects a plain object mapping variable names to strings or null");
      }
      const proto = _ObjectGetPrototypeOf(vars);
      if (proto !== null && proto !== Object.prototype) {
        throw new TypeError("$.env(vars) expects a plain object mapping variable names to strings or null");
      }
      const keys = _ObjectKeys(vars);
      const batch = _ObjectCreate(null);
      for (let i = 0; i < keys.length; i++) {
        const k = keys[i];
        const v = vars[k];
        if (v !== null && typeof v !== "string") {
          throw new TypeError("$.env() value must be a string or null (use null to delete)");
        }
        batch[k] = v;
      }
      if (envBatches === null) {
        envBatches = [];
      }
      const desc = _ObjectCreate(null);
      desc.value = batch;
      desc.enumerable = true;
      desc.writable = true;
      desc.configurable = true;
      _ObjectDefineProperty(envBatches, envBatches.length, desc);
      return wrapper;
    },
    secretEnv(vars) {
      if (vars === undefined || vars === null) {
        secretEnvOverrides = null;
        return wrapper;
      }
      if (typeof vars !== "object" || Array.isArray(vars)) {
        throw new TypeError("$.secretEnv(vars) expects a plain object mapping variable names to secret refs or handles");
      }
      const proto = Object.getPrototypeOf(vars);
      if (proto !== null && proto !== Object.prototype) {
        throw new TypeError("$.secretEnv(vars) expects a plain object mapping variable names to secret refs or handles");
      }
      const keys = Object.keys(vars);
      const staged = new Array(keys.length);
      for (let i = 0; i < keys.length; i++) {
        const k = keys[i];
        const v = vars[k];
        if (typeof v === "string") {
          staged[i] = [k, v];
        } else if (v && typeof v === "object" && v.__doro_secret === true && typeof v.id === "string") {
          staged[i] = [k, { __doro_secret: true, id: v.id, label: typeof v.label === "string" ? v.label : "" }];
        } else {
          throw new TypeError("$.secretEnv() value for " + JSON.stringify(k) + " must be a secret env name string or SecretHandle");
        }
      }
      if (secretEnvOverrides === null) {
        secretEnvOverrides = Object.create(null);
      }
      for (let i = 0; i < staged.length; i++) {
        secretEnvOverrides[staged[i][0]] = staged[i][1];
      }
      return wrapper;
    },
    then(onFulfilled, onRejected) {
      return ensureStarted().then(onFulfilled, onRejected);
    },
    catch(onRejected) {
      return ensureStarted().catch(onRejected);
    },
    finally(onFinally) {
      return ensureStarted().finally(onFinally);
    },
    text() {
      return ensureStarted().then(function (r) { return r.stdout; });
    },
    json() {
      return ensureStarted().then(function (r) { return parseJSONStripBOM(r.stdout); });
    },
    lines() {
      return ensureStarted().then(function (r) { return splitLinesCRLF(r.stdout); });
    },
    bytes() {
      return ensureStarted().then(function (r) { return utf8Encode(r.stdout); });
    }
  };
  return wrapper;
}

function dollar(strings) {
  const values = [];
  for (let i = 1; i < arguments.length; i++) {
    values.push(arguments[i]);
  }
  const tokens = parseTemplate(strings, values);
  if (tokens.length === 0) {
    return Promise.reject(new Error("$ template command must not be empty"));
  }
  return runCommand(tokens[0], tokens.slice(1), null);
}

dollar.parse = parseTemplate;

module.exports = dollar;
`
