package nodestdlib

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func activeWindowState(ctx context.Context, opts Options) *capstate.WindowState {
	if opts.ResolveWindowState != nil {
		if ws := opts.ResolveWindowState(ctx); ws != nil {
			return ws
		}
	}
	if ws := capstate.WindowStateFromContext(ctx); ws != nil {
		return ws
	}
	return opts.WindowState
}

func effectiveScrubber(ws *capstate.WindowState, base *secrets.SecretScrubber) *secrets.SecretScrubber {
	sc := secrets.NewSecretScrubberFromEnv(os.Environ())
	if base != nil {
		sc.CopyFrom(base)
	}
	if ws != nil {
		if wsSc := ws.Secrets(); wsSc != nil {
			sc.CopyFrom(wsSc)
		}
		if ws.Vault() != nil {
			if vs := ws.Vault().Scrubber(); vs != nil {
				sc.CopyFrom(vs)
			}
		}
	}
	return sc
}

type boundedStdioState struct {
	mu      sync.Mutex
	emitted map[string]int
	limit   int
}

func (b *boundedStdioState) consume(stream, text string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return text, false
	}
	used := b.emitted[stream]
	if used >= b.limit {
		return "", true
	}
	rem := b.limit - used
	if len(text) <= rem {
		b.emitted[stream] = used + len(text)
		return text, false
	}
	cut := secrets.TruncateUTF8Bytes(text, rem)
	b.emitted[stream] = b.limit
	return cut, true
}

func isHiddenEnvName(key string, ws *capstate.WindowState, opts Options) bool {
	if secrets.IsSecretEnvVar(key) {
		return true
	}
	fold := runtime.GOOS == "windows" || (ws != nil && ws.CaseFold())
	match := func(name string) bool {
		if fold {
			return strings.EqualFold(key, name)
		}
		return key == name
	}
	if ws != nil {
		for _, h := range ws.HiddenEnvNames() {
			if match(h) {
				return true
			}
		}
	}
	for _, h := range opts.ExtraSecretEnvVars {
		if h != "" && match(h) {
			return true
		}
	}
	return false
}

func buildProcessHostExports(opts Options, startTime time.Time) map[string]any {
	allowEnv := opts.HostCaps.Env
	allowChdir := opts.HostCaps.HasWorkspace()
	allowExit := opts.RunMode
	argvCopy := opts.Argv

	stdioBudget := &boundedStdioState{
		emitted: make(map[string]int),
		limit:   opts.MaxStdioBytes,
	}

	exports := map[string]any{
		"platform":    opts.Platform,
		"arch":        opts.Arch,
		"nodeVersion": opts.NodeVersion,
		"allowEnv":    allowEnv,
		"allowChdir":  allowChdir,
		"allowExit":   allowExit,
		"writeStd": mode.NewSyncFunc("process.stdio.write", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 2 {
				return map[string]any{"text": "", "handled": opts.OnOutput != nil, "truncated": false}, nil
			}
			streamName, _ := args[0].(string)
			if streamName != "stdout" && streamName != "stderr" {
				streamName = "stdout"
			}
			rawText, _ := args[1].(string)
			ws := activeWindowState(ctx, opts)
			sc := effectiveScrubber(ws, opts.Scrubber)
			redacted := sc.RedactOverlapping(rawText)
			clipped, truncated := stdioBudget.consume(streamName, redacted)
			if truncated && clipped != "" {
				clipped = sc.RedactTrailingPrefix(clipped)
			}
			if opts.OnOutput != nil {
				if clipped != "" {
					opts.OnOutput(streamName, clipped)
				}
				return map[string]any{"text": "", "handled": true, "truncated": truncated}, nil
			}
			return map[string]any{"text": clipped, "handled": false, "truncated": truncated}, nil
		}),
		"argv": mode.NewSyncFunc("process.argv", func(ctx context.Context, _ []any) (any, error) {
			if !opts.RunMode {
				return []any{"doro"}, nil
			}
			if ws := activeWindowState(ctx, opts); ws != nil {
				if wsArgv := ws.Argv(); len(wsArgv) > 0 {
					out := make([]any, len(wsArgv))
					for i, a := range wsArgv {
						out[i] = a
					}
					return out, nil
				}
			}
			out := make([]any, len(argvCopy))
			for i, a := range argvCopy {
				out[i] = a
			}
			return out, nil
		}),
		"cwd": mode.NewSyncFunc("process.cwd", func(ctx context.Context, _ []any) (any, error) {
			if ws := activeWindowState(ctx, opts); ws != nil {
				if cwd := ws.EffectiveCWD(ctx); cwd != "" {
					if opts.Platform == "win32" {
						return filepath.FromSlash(cwd), nil
					}
					return filepath.ToSlash(cwd), nil
				}
			}
			if opts.Guard != nil {
				if cwd := opts.Guard.EffectiveCWD(ctx); cwd != "" {
					if opts.Platform == "win32" {
						return filepath.FromSlash(cwd), nil
					}
					return filepath.ToSlash(cwd), nil
				}
			}
			if opts.Platform == "win32" {
				return `C:\`, nil
			}
			return "/", nil
		}),
		"hrtimeNs": mode.NewSyncFunc("process.hrtime", func(_ context.Context, _ []any) (any, error) {
			return time.Since(startTime).Nanoseconds(), nil
		}),
	}

	if allowChdir {
		exports["chdir"] = mode.NewSyncFunc("process.chdir", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, fmt.Errorf("%w: process.chdir(directory) requires a string path", mode.ErrInvalidArgument)
			}
			dir, ok := args[0].(string)
			if !ok || strings.TrimSpace(dir) == "" {
				return nil, fmt.Errorf("%w: process.chdir directory must be a non-empty string", mode.ErrInvalidArgument)
			}
			ws := activeWindowState(ctx, opts)
			if ws == nil {
				return nil, fmt.Errorf("ERR_DORO_CAPABILITY_DENIED: process.chdir requires a mounted workspace WindowState")
			}
			_, err := ws.CD(ctx, dir)
			return nil, err
		})
	}

	if allowEnv {
		var (
			fallbackMu  sync.Mutex
			fallbackEnv = make(map[string]string)
		)
		fallbackLookupKey := func(k string) (string, bool) {
			if _, ok := fallbackEnv[k]; ok {
				return k, true
			}
			if runtime.GOOS == "windows" {
				for existing := range fallbackEnv {
					if strings.EqualFold(existing, k) {
						return existing, true
					}
				}
			}
			return "", false
		}
		exports["envGet"] = mode.NewSyncFunc("process.envGet", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, nil
			}
			k, ok := args[0].(string)
			if !ok {
				return nil, nil
			}
			ws := activeWindowState(ctx, opts)
			if isHiddenEnvName(k, ws, opts) {
				return nil, nil
			}
			var v string
			var exists bool
			if ws != nil {
				v, exists = ws.EnvGet(k)
			} else {
				fallbackMu.Lock()
				if actual, found := fallbackLookupKey(k); found {
					v, exists = fallbackEnv[actual], true
				}
				fallbackMu.Unlock()
			}
			if !exists {
				return nil, nil
			}
			sc := effectiveScrubber(ws, opts.Scrubber)
			if !secrets.IsProtectedInternalEnvVar(k) && sc.MatchesValue(v) {
				return nil, nil
			}
			return v, nil
		})
		exports["envSet"] = mode.NewSyncFunc("process.env[key] = value", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 2 {
				return nil, fmt.Errorf("%w: envSet requires key and value", mode.ErrInvalidArgument)
			}
			k, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("%w: env key must be a string", mode.ErrInvalidArgument)
			}
			v, ok := args[1].(string)
			if !ok {
				return nil, fmt.Errorf("%w: env value must be a string", mode.ErrInvalidArgument)
			}
			ws := activeWindowState(ctx, opts)
			if secrets.IsSecretEnvVar(k) {
				return nil, fmt.Errorf("%w: refusing to set reserved secret environment variable", mode.ErrInvalidArgument)
			}
			if isHiddenEnvName(k, ws, opts) {
				return nil, fmt.Errorf("%w: refusing to set hidden secret environment variable", mode.ErrInvalidArgument)
			}
			sc := effectiveScrubber(ws, opts.Scrubber)
			if !secrets.IsProtectedInternalEnvVar(k) && sc.MatchesValue(v) {
				return nil, fmt.Errorf("%w: refusing to store registered secret value in environment variable", mode.ErrInvalidArgument)
			}
			if ws == nil {
				fallbackMu.Lock()
				if actual, found := fallbackLookupKey(k); found {
					fallbackEnv[actual] = v
				} else {
					fallbackEnv[k] = v
				}
				fallbackMu.Unlock()
				return nil, nil
			}
			return nil, ws.EnvSetWithScrubber(ctx, k, v, sc)
		})
		exports["envDelete"] = mode.NewSyncFunc("process.envDelete", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return true, nil
			}
			if k, ok := args[0].(string); ok {
				if ws := activeWindowState(ctx, opts); ws != nil {
					ws.EnvDeleteCtx(ctx, k)
				} else {
					fallbackMu.Lock()
					if actual, found := fallbackLookupKey(k); found {
						delete(fallbackEnv, actual)
					}
					fallbackMu.Unlock()
				}
			}
			return true, nil
		})
		exports["envKeys"] = mode.NewSyncFunc("process.envKeys", func(ctx context.Context, _ []any) (any, error) {
			ws := activeWindowState(ctx, opts)
			sc := effectiveScrubber(ws, opts.Scrubber)
			var keys []string
			if ws != nil {
				keys = ws.EnvKeys()
			} else {
				fallbackMu.Lock()
				keys = make([]string, 0, len(fallbackEnv))
				for k := range fallbackEnv {
					keys = append(keys, k)
				}
				fallbackMu.Unlock()
				slices.Sort(keys)
			}
			out := make([]any, 0, len(keys))
			for _, k := range keys {
				if isHiddenEnvName(k, ws, opts) {
					continue
				}
				if !secrets.IsProtectedInternalEnvVar(k) {
					var v string
					var exists bool
					if ws != nil {
						v, exists = ws.EnvGet(k)
					} else {
						fallbackMu.Lock()
						v, exists = fallbackEnv[k]
						fallbackMu.Unlock()
					}
					if exists && sc.MatchesValue(v) {
						continue
					}
				}
				out = append(out, k)
			}
			return out, nil
		})
	}

	if allowExit {
		exports["readStdin"] = mode.NewFunc("process.stdin.text", func(ctx context.Context, _ []any) (any, error) {
			ws := activeWindowState(ctx, opts)
			if ws == nil {
				return "", nil
			}
			text, err := ws.ReadStdin(ctx)
			if err != nil {
				return nil, err
			}
			if sc := effectiveScrubber(ws, opts.Scrubber); sc != nil {
				text = sc.RedactOverlapping(text)
			}
			return text, nil
		})
		exports["exit"] = mode.NewSyncFunc("process.exit", func(ctx context.Context, args []any) (any, error) {
			code := 0
			if len(args) >= 1 {
				if args[0] == nil {
					return nil, fmt.Errorf("%w: process.exit(code) expects an integer exit code", mode.ErrInvalidArgument)
				}
				n, err := toProcessInt32(args[0])
				if err != nil {
					return nil, err
				}
				code = n
			}
			return nil, mode.RequestExit(ctx, code)
		})
	}

	return exports
}

func toProcessInt32(v any) (int, error) {
	switch n := v.(type) {
	case int64:
		if n < math.MinInt32 || n > math.MaxInt32 {
			return 0, fmt.Errorf("%w: exit code must be a 32-bit integer", mode.ErrInvalidArgument)
		}
		return int(n), nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < math.MinInt32 || n > math.MaxInt32 {
			return 0, fmt.Errorf("%w: exit code must be a 32-bit integer", mode.ErrInvalidArgument)
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("%w: exit code must be an integer", mode.ErrInvalidArgument)
	}
}

const jsSharedProcessHelpers = `
function _doroMakeHrtime(getNs) {
  const fn = function hrtime(prev) {
    const ns = BigInt(getNs());
    let sec = Number(ns / 1000000000n);
    let rem = Number(ns % 1000000000n);
    if (Array.isArray(prev) && prev.length >= 2) {
      sec -= prev[0];
      rem -= prev[1];
      if (rem < 0) {
        sec -= 1;
        rem += 1e9;
      }
    }
    return [sec, rem];
  };
  fn.bigint = function bigint() {
    return BigInt(getNs());
  };
  return fn;
}
function _doroMakeStdStream(EventEmitterCtor, writeStdFn, fd, streamName) {
  const s = new EventEmitterCtor();
  s.fd = fd;
  s.isTTY = false;
  s.columns = undefined;
  s.rows = undefined;
  s.write = function write(chunk, enc, cb) {
    let fn = cb;
    if (typeof enc === "function") {
      fn = enc;
      enc = undefined;
    }
    let text;
    if (typeof chunk === "string") text = chunk;
    else if (chunk instanceof Uint8Array) text = new TextDecoder("utf-8").decode(chunk);
    else if (ArrayBuffer.isView(chunk)) {
      text = new TextDecoder("utf-8").decode(new Uint8Array(chunk.buffer, chunk.byteOffset, chunk.byteLength));
    } else text = String(chunk);
    const res = typeof writeStdFn === "function"
      ? writeStdFn(streamName, text)
      : { text: text, handled: false, truncated: false };
    if (!res.handled && res.text) {
      const out = res.text.endsWith("\r\n")
        ? res.text.slice(0, -2)
        : (res.text.endsWith("\n") ? res.text.slice(0, -1) : res.text);
      if (streamName === "stderr") {
        if (typeof console !== "undefined" && typeof console.error === "function") console.error(out);
      } else {
        if (typeof console !== "undefined" && typeof console.log === "function") console.log(out);
      }
    }
    if (typeof fn === "function") queueMicrotask(fn);
    return !res.truncated;
  };
  s.end = function end(chunk, enc, cb) {
    let fn = cb;
    let data = chunk;
    if (typeof chunk === "function") {
      fn = chunk;
      data = undefined;
      enc = undefined;
    } else if (typeof enc === "function") {
      fn = enc;
      enc = undefined;
    }
    if (data !== undefined && data !== null) {
      s.write(data, enc);
    }
    if (typeof fn === "function") queueMicrotask(fn);
    return this;
  };
  return s;
}
`

const processJS = `"use strict";
const host = require("doro/internal/nodestdlib/process");
const EventEmitter = require("events");
` + jsSharedProcessHelpers + `
function makeCapDenied(msg) {
  const err = new Error(msg);
  err.code = "ERR_DORO_CAPABILITY_DENIED";
  return err;
}

const proc = new EventEmitter();

proc.platform = host.platform;
proc.arch = host.arch;
proc.version = "v" + host.nodeVersion;
proc.versions = {
  node: host.nodeVersion,
  v8: "0.0.0",
  modules: "127",
  doro: "0.1",
};
proc.pid = 1;
proc.ppid = 0;
proc.title = "doro";
proc.exitCode = undefined;

Object.defineProperty(proc, "argv", {
  get() {
    const a = host.argv();
    return Array.isArray(a) ? a.slice() : ["doro"];
  },
  enumerable: true,
  configurable: true,
});
proc.execArgv = [];
proc.execPath = "doro";

proc.cwd = function cwd() {
  return host.cwd();
};

proc.chdir = function chdir(directory) {
  if (!host.allowChdir || typeof host.chdir !== "function") {
    throw makeCapDenied("process.chdir requires workspace/fs capability");
  }
  host.chdir(directory);
};

if (host.allowEnv && typeof host.envGet === "function") {
  proc.env = new Proxy({}, {
    get(target, prop, receiver) {
      if (typeof prop === "string") {
        const v = host.envGet(prop);
        if (v !== null) return v;
      }
      return Reflect.get(target, prop, receiver);
    },
    set(_, prop, value) {
      if (typeof prop !== "string") return true;
      if (value === undefined) {
        host.envDelete(prop);
        return true;
      }
      host.envSet(prop, String(value));
      return true;
    },
    defineProperty(target, prop, desc) {
      if (typeof prop !== "string") return Reflect.defineProperty(target, prop, desc);
      if (!desc || "get" in desc || "set" in desc) {
        throw new TypeError("process.env does not support accessor properties");
      }
      if (desc.configurable === false) {
        throw new TypeError("process.env properties must be configurable");
      }
      if (desc.value === undefined) host.envDelete(prop);
      else host.envSet(prop, String(desc.value));
      return true;
    },
    deleteProperty(_, prop) {
      if (typeof prop !== "string") return true;
      host.envDelete(prop);
      return true;
    },
    has(_, prop) {
      if (typeof prop !== "string") return false;
      return host.envGet(prop) !== null;
    },
    ownKeys() {
      return host.envKeys();
    },
    getOwnPropertyDescriptor(_, prop) {
      if (typeof prop !== "string") return undefined;
      const v = host.envGet(prop);
      if (v === null) return undefined;
      return { enumerable: true, configurable: true, writable: true, value: v };
    },
  });
} else {
  // Empty in-memory object when --cap env is disabled: zero host env vars leaked,
  // while packages reading process.env.NO_COLOR / process.env.DEBUG work cleanly.
  proc.env = {};
}

proc.nextTick = function nextTick(callback) {
  if (typeof callback !== "function") {
    const err = new TypeError('The "callback" argument must be of type Function.');
    err.code = "ERR_INVALID_ARG_TYPE";
    throw err;
  }
  const args = Array.prototype.slice.call(arguments, 1);
  queueMicrotask(function () {
    callback.apply(undefined, args);
  });
};

proc.hrtime = _doroMakeHrtime(function () { return host.hrtimeNs(); });

proc.emitWarning = function emitWarning(warning, typeOrOpts, code) {
  let err;
  if (warning instanceof Error) {
    err = warning;
  } else {
    err = new Error(String(warning));
    if (typeof typeOrOpts === "string") {
      err.name = typeOrOpts;
      if (code) err.code = String(code);
    } else if (typeOrOpts && typeof typeOrOpts === "object") {
      err.name = typeOrOpts.type || "Warning";
      if (typeOrOpts.code) err.code = String(typeOrOpts.code);
      if (typeOrOpts.detail) err.detail = String(typeOrOpts.detail);
    } else {
      err.name = "Warning";
    }
  }
  if (proc.listenerCount("warning") > 0) {
    proc.emit("warning", err);
  }
};

const _TypeError = TypeError;
const _isFinite = Number.isFinite;
const _trunc = Math.trunc;

proc.exit = function exit(code) {
  if (!host.allowExit || typeof host.exit !== "function") {
    throw makeCapDenied("process.exit is only enabled in RunMode");
  }
  const resolved = code === undefined ? (proc.exitCode === undefined ? 0 : proc.exitCode) : code;
  if (typeof resolved !== "number" || !_isFinite(resolved) || _trunc(resolved) !== resolved || resolved < -2147483648 || resolved > 2147483647) {
    throw new _TypeError("process.exit(code) expects a 32-bit integer exit code");
  }
  host.exit(resolved | 0);
};

proc.stdout = _doroMakeStdStream(EventEmitter, host.writeStd, 1, "stdout");
proc.stderr = _doroMakeStdStream(EventEmitter, host.writeStd, 2, "stderr");
const stdinStream = new EventEmitter();
stdinStream.fd = 0;
stdinStream.isTTY = false;
stdinStream.resume = function resume() { return this; };
stdinStream.pause = function pause() { return this; };
if (typeof host.readStdin === "function") {
  stdinStream.text = function text() { return host.readStdin(); };
  stdinStream.read = function read() { return host.readStdin(); };
}
proc.stdin = stdinStream;

module.exports = proc;
`
