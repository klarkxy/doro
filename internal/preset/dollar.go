package preset

import (
	"context"

	"github.com/klarkxy/doro/mode"
)

// RegisterDollarModuleSource mounts the pure-JS `$` tagged template sugar module
// at `require("$")` backed by `require("exec").run`.
func registerDollarModuleSource(reg *mode.StaticRegistry) error {
	return reg.RegisterSource("/node_modules/$/index.js", []byte(dollarModuleSource))
}

// CodingGlobalsBootstrapJS installs the standard coding window globals
// (fs, exec, coding, cd, pwd, glob, $, process) inside a session whose registry
// has the coding preset enabled. When live console streaming is enabled by the
// host (e.g. `doro run` in non-JSON mode), console.* streams immediately.
const CodingGlobalsBootstrapJS = `"use strict";
(function () {
  const coding = require("coding");
  globalThis.coding = coding;
  globalThis.fs = coding.fs;
  globalThis.exec = coding.exec;
  globalThis.cd = coding.cd;
  globalThis.pwd = coding.pwd;
  globalThis.glob = coding.glob;
  globalThis.$ = require("$");
  globalThis.process = require("process");

  const procHost = coding._process;
  if (procHost && typeof procHost.emitLog === "function" && globalThis.console) {
    function formatArg(v) {
      if (v === undefined) return "undefined";
      if (v === null) return "null";
      if (typeof v === "string") return v;
      if (typeof v === "object") {
        if (v instanceof Error || v instanceof RegExp || v instanceof Date) {
          return String(v);
        }
        try {
          const s = JSON.stringify(v);
          if (s !== undefined) return s;
        } catch (_) {}
      }
      try {
        return String(v);
      } catch (_) {
        return "[unprintable value]";
      }
    }
    const levels = ["log", "info", "debug", "warn", "error"];
    for (let i = 0; i < levels.length; i++) {
      const level = levels[i];
      const orig = typeof globalThis.console[level] === "function"
        ? globalThis.console[level].bind(globalThis.console)
        : null;
      globalThis.console[level] = function () {
        const isLive = typeof procHost.liveLog === "function" ? !!procHost.liveLog() : !!procHost.liveLog;
        if (isLive) {
          const parts = new Array(arguments.length);
          for (let j = 0; j < arguments.length; j++) {
            parts[j] = formatArg(arguments[j]);
          }
          if (procHost.emitLog(level, parts.join(" "))) {
            return;
          }
        }
        if (orig) {
          orig.apply(null, arguments);
        }
      };
    }
  }
})();
`

// BootstrapCodingSession installs the standard coding window globals
// (fs, exec, coding, cd, pwd, glob, $, process) in sess.
func BootstrapCodingSession(ctx context.Context, sess *mode.Session) error {
	_, err := sess.Submit(ctx, mode.Request{
		Code: CodingGlobalsBootstrapJS,
	})
	return err
}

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
  Object.defineProperties(out, {
    text: {
      value() { return out.stdout; },
      enumerable: false
    },
    json: {
      value() { return parseJSONStripBOM(out.stdout); },
      enumerable: false
    },
    lines: {
      value() { return splitLinesCRLF(out.stdout); },
      enumerable: false
    },
    bytes: {
      value() { return utf8Encode(out.stdout); },
      enumerable: false
    }
  });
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
  let started = null;

  function ensureStarted() {
    if (started) return started;
    const opts = Object.assign({}, baseOpts || {});
    if (quiet) {
      opts.quiet = true;
    }
    if (timeoutMs !== null && timeoutMs !== undefined) {
      opts.timeoutMs = timeoutMs;
    }
    if (stdinStr !== null) {
      opts.stdin = stdinStr;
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
