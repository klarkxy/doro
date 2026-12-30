package hostcap

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// WindowState holds per-window mutable working directory and environment state
// isolated to a single preset build / session.
type WindowState = capstate.WindowState

type bgSecretStore = capstate.BGSecretStore

// WithWindowState attaches a per-session *WindowState to ctx.
func WithWindowState(ctx context.Context, ws *WindowState) context.Context {
	return capstate.WithWindowState(ctx, ws)
}

// WindowStateFromContext retrieves a *WindowState attached via WithWindowState
// or resolved via BindWindow.
func WindowStateFromContext(ctx context.Context) *WindowState {
	return capstate.WindowStateFromContext(ctx)
}

func (o ApplyOptions) stateOptions() capstate.StateOptions {
	return capstate.StateOptions{
		WorkDirs:           o.EffectiveWorkDirs(),
		ConfineWorkDir:     o.ConfineWorkDir,
		PathGuard:          o.PathGuard,
		SecretValues:       o.SecretValues,
		InitialEnv:         o.InitialEnv,
		EnvCaseInsensitive: o.EnvCaseInsensitive,
		Argv:               o.Argv,
		Stdin:              o.Stdin,
		DecodeOutput:       decodeProcessOutput,
		ExtraSecretEnvVars: o.ExtraSecretEnvVars,
		Approval:           o.Approval,
		VMGeneration:       o.VMGeneration,
		MaxBGProcs:         o.MaxBGProcs,
	}
}

// NewWindowState constructs a standalone per-window cwd/env state from opts.
func NewWindowState(opts ApplyOptions) (*WindowState, error) {
	return capstate.NewWindowState(opts.stateOptions())
}

func newWindowState(guard *pathguard.PathGuard, scrubber *secrets.SecretScrubber, opts ApplyOptions) *WindowState {
	return capstate.NewWindowStateWithGuard(guard, scrubber, opts.stateOptions())
}

func canonicalEnvKey(key string, caseFold bool) string {
	if caseFold {
		return strings.ToUpper(key)
	}
	return key
}

func validateEnvKey(key string) error {
	return capstate.ValidateEnvKey(key)
}

func mergeEnvBatches(batches []any, caseFold bool, scrubber *secrets.SecretScrubber) (map[string]any, error) {
	return capstate.MergeEnvBatches(batches, caseFold, scrubber)
}

// processHostExports constructs ONLY the internal Go host functions authorized
// for this window's (allowEnv, runMode) flags.
func (w *workspace) processHostExports(allowEnv, runMode bool) map[string]any {
	exports := map[string]any{
		"platform": runtime.GOOS,
		"cwd": mode.NewSyncFunc("process.cwd", func(ctx context.Context, _ []any) (any, error) {
			st := w.activeState(ctx)
			return filepath.ToSlash(st.EffectiveCWD(ctx)), nil
		}),
	}
	if allowEnv {
		exports["envGet"] = mode.NewSyncFunc("process.envGet", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, nil
			}
			k, ok := args[0].(string)
			if !ok {
				return nil, nil
			}
			v, exists := w.activeState(ctx).EnvGetFiltered(k, w.activeSecrets(ctx))
			if !exists {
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
			return nil, w.activeState(ctx).EnvSetWithScrubber(ctx, k, v, w.activeSecrets(ctx))
		})
		exports["envDelete"] = mode.NewSyncFunc("process.envDelete", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, nil
			}
			if k, ok := args[0].(string); ok {
				w.activeState(ctx).EnvDeleteCtx(ctx, k)
			}
			return true, nil
		})
		exports["envKeys"] = mode.NewSyncFunc("process.envKeys", func(ctx context.Context, _ []any) (any, error) {
			keys := w.activeState(ctx).EnvKeysFiltered(w.activeSecrets(ctx))
			out := make([]any, len(keys))
			for i, k := range keys {
				out[i] = k
			}
			return out, nil
		})
		exports["mergeEnvBatches"] = mode.NewSyncFunc("process.mergeEnvBatches", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return map[string]any{}, nil
			}
			batches, ok := args[0].([]any)
			if !ok {
				return nil, fmt.Errorf("%w: mergeEnvBatches expects an array of override objects", mode.ErrInvalidArgument)
			}
			if w.secrets != nil {
				w.secrets.AddFromEnv(os.Environ())
			}
			return mergeEnvBatches(batches, w.activeState(ctx).CaseFold(), w.activeSecrets(ctx))
		})
	}
	if runMode {
		exports["argv"] = mode.NewSyncFunc("process.argv", func(ctx context.Context, _ []any) (any, error) {
			st := w.activeState(ctx)
			argv := st.Argv()
			out := make([]any, len(argv))
			for i, a := range argv {
				out[i] = a
			}
			return out, nil
		})
		exports["readStdin"] = mode.NewFunc("process.stdin.text", func(ctx context.Context, _ []any) (any, error) {
			text, err := w.activeState(ctx).ReadStdin(ctx)
			if err != nil {
				return nil, err
			}
			if sc := w.activeSecrets(ctx); sc != nil {
				text = sc.Redact(text)
			}
			return text, nil
		})
		exports["exit"] = mode.NewSyncFunc("process.exit", func(ctx context.Context, args []any) (any, error) {
			code := 0
			if len(args) >= 1 {
				if args[0] == nil {
					return nil, fmt.Errorf("%w: process.exit(code) expects an integer exit code", mode.ErrInvalidArgument)
				}
				n, err := toInt32(args[0], "code")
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

func toInt32(v any, field string) (int, error) {
	var i64 int64
	switch n := v.(type) {
	case int64:
		i64 = n
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, fmt.Errorf("%w: %s must be an integer", mode.ErrInvalidArgument, field)
		}
		if n < math.MinInt32 || n > math.MaxInt32 {
			return 0, fmt.Errorf("%w: %s must be a 32-bit integer", mode.ErrInvalidArgument, field)
		}
		i64 = int64(n)
	default:
		return 0, fmt.Errorf("%w: %s must be an integer", mode.ErrInvalidArgument, field)
	}
	if i64 < math.MinInt32 || i64 > math.MaxInt32 {
		return 0, fmt.Errorf("%w: %s must be a 32-bit integer", mode.ErrInvalidArgument, field)
	}
	return int(i64), nil
}

func processHelp(allowEnv, runMode bool) *mode.PackageHelp {
	members := map[string]string{
		"cwd":      "process.cwd() -> string returning the window's current working directory.",
		"platform": "process.platform -> string identifying the host OS (e.g. linux, darwin, win32).",
	}
	var detail strings.Builder
	detail.WriteString("Window process interface.\n")
	if runMode {
		detail.WriteString("  argv         Script arguments array\n")
		detail.WriteString("  stdin        Script input ({ text(), read() })\n")
		detail.WriteString("  cwd()        Current window directory\n")
		detail.WriteString("  platform     Operating system\n")
		detail.WriteString("  exit(code)   Finish the script with exit code\n")
		members["argv"] = "process.argv -> string[] script invocation arguments."
		members["stdin"] = "process.stdin.text() / process.stdin.read() -> Promise<string> reading script stdin."
		members["exit"] = "process.exit(code?) stops script execution with the given exit code (default 0)."
	} else {
		detail.WriteString("  cwd()        Current window directory\n")
		detail.WriteString("  platform     Operating system\n")
	}
	if allowEnv {
		detail.WriteString("  env          Per-window isolated environment Proxy (secret API keys stripped)\n")
		members["env"] = "process.env -> Proxy over per-window isolated environment variables (doro API keys stripped)."
	} else {
		detail.WriteString("\nUnavailable\n  env          Enable with --cap env or --cap exec\n")
	}
	summary := "Window process environment (env, cwd, platform)"
	if runMode && allowEnv {
		summary = "Script process environment and I/O (argv, stdin, env, cwd, platform, exit)"
	} else if runMode {
		summary = "Script process info and I/O (argv, stdin, cwd, platform, exit)"
	}
	return &mode.PackageHelp{
		Summary: summary,
		Detail:  strings.TrimRight(detail.String(), "\n"),
		Members: members,
	}
}

// buildProcessModuleSource positively builds the `process` CommonJS module
// exposing ONLY the members authorized for (allowEnv, runMode).
func buildProcessModuleSource(allowEnv, runMode bool) string {
	var sb strings.Builder
	sb.WriteString("\"use strict\";\nconst host = require(\"")
	sb.WriteString(internalProcessModuleName)
	sb.WriteString("\");\n\nconst proc = {\n  platform: host.platform,\n  cwd() {\n    return host.cwd();\n  }\n};\n")
	if allowEnv {
		sb.WriteString(`
const env = new Proxy({}, {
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
    if (typeof prop !== "string") {
      return Reflect.defineProperty(target, prop, desc);
    }
    if (!desc || "get" in desc || "set" in desc) {
      throw new TypeError("process.env does not support accessor properties");
    }
    if (desc.configurable === false) {
      throw new TypeError("process.env properties must be configurable");
    }
    if (desc.value === undefined) {
      host.envDelete(prop);
    } else {
      host.envSet(prop, String(desc.value));
    }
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
    if (typeof prop === "string") {
      const v = host.envGet(prop);
      if (v === null) return undefined;
      return { enumerable: true, configurable: true, writable: true, value: v };
    }
    return undefined;
  }
});
proc.env = env;
`)
	}
	if runMode {
		sb.WriteString(`
const _TypeError = TypeError;
const _isFinite = Number.isFinite;
const _trunc = Math.trunc;
proc.stdin = {
  text() {
    return host.readStdin();
  },
  read() {
    return host.readStdin();
  }
};
proc.exit = function exit(code) {
  if (code === undefined) {
    host.exit(0);
    return;
  }
  if (typeof code !== "number") {
    throw new _TypeError("process.exit(code) expects an integer exit code");
  }
  if (!_isFinite(code) || _trunc(code) !== code || code < -2147483648 || code > 2147483647) {
    throw new _TypeError("process.exit(code) expects a 32-bit integer exit code");
  }
  host.exit(code | 0);
};
Object.defineProperty(proc, "argv", {
  get() {
    const a = typeof host.argv === "function" ? host.argv() : host.argv;
    return Array.isArray(a) ? a.slice() : [];
  },
  enumerable: true,
  configurable: true
});
`)
	}
	sb.WriteString("\nmodule.exports = proc;\n")
	return sb.String()
}
