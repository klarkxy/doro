package hostcap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// ErrProcessExitRequested is an internal sentinel returned by process.exit(code)
// so JS execution unwinds cleanly without continuing past process.exit().
var ErrProcessExitRequested = errors.New("process exit requested")

type windowStateCtxKey struct{}

// WithWindowState attaches a per-session *WindowState to ctx so hosts that
// share one *mode.StaticRegistry across multiple sessions keep cwd, process.env,
// argv, stdin, and exit hooks strictly isolated per logical window.
func WithWindowState(ctx context.Context, ws *WindowState) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if ws == nil {
		return ctx
	}
	ctx = pathguard.WithFallbackCWDProvider(ctx, ws)
	return context.WithValue(ctx, windowStateCtxKey{}, ws)
}

// WindowStateFromContext retrieves a *WindowState attached via WithWindowState.
func WindowStateFromContext(ctx context.Context) *WindowState {
	if ctx == nil {
		return nil
	}
	ws, _ := ctx.Value(windowStateCtxKey{}).(*WindowState)
	return ws
}

// NewWindowState constructs a standalone per-window cwd/env state from opts,
// suitable for passing via ApplyOptions.WindowState (across VM generations) or
// WithWindowState(ctx, ws) (across sessions sharing a single coding registry).
func NewWindowState(opts ApplyOptions) (*WindowState, error) {
	guard, err := pathguard.NewPathGuard(opts.EffectiveWorkDirs(), opts.ConfineWorkDir, opts.PathGuard)
	if err != nil {
		return nil, err
	}
	scrubber := secrets.NewSecretScrubberFromEnv(os.Environ(), opts.SecretValues...)
	return newWindowState(guard, scrubber, opts), nil
}

type envEntry struct {
	name  string
	value string
}

// WindowState holds per-window mutable working directory and environment state
// isolated to a single preset build / session. It never calls os.Chdir or os.Setenv,
// allowing multiple concurrent windows to cd() and mutate process.env independently.
type WindowState struct {
	mu              sync.RWMutex
	guard           *pathguard.PathGuard
	cwd             string
	env             map[string]envEntry
	caseFold        bool
	secrets         *secrets.SecretScrubber
	argv            []string
	stdin           func() (string, error)
	onExit          func(code int)
	onConsoleOutput func(level, message string)
}

func newWindowState(guard *pathguard.PathGuard, scrubber *secrets.SecretScrubber, opts ApplyOptions) *WindowState {
	caseFold := runtime.GOOS == "windows"
	if opts.EnvCaseInsensitive != nil {
		caseFold = *opts.EnvCaseInsensitive
	}

	rawEnv := opts.InitialEnv
	if rawEnv == nil {
		rawEnv = os.Environ()
	}
	if scrubber != nil {
		scrubber.AddFromEnv(rawEnv)
		rawEnv = scrubber.ScrubEnv(rawEnv)
	}

	envMap := make(map[string]envEntry, len(rawEnv))
	for _, entry := range rawEnv {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		// Never expose doro's reserved model API key env vars inside process.env.
		if secrets.IsSecretEnvVar(k) {
			continue
		}
		ck := canonicalEnvKey(k, caseFold)
		envMap[ck] = envEntry{name: k, value: v}
	}

	cwd := ""
	if guard != nil {
		cwd = guard.PrimaryRoot()
	}

	return &WindowState{
		guard:           guard,
		cwd:             cwd,
		env:             envMap,
		caseFold:        caseFold,
		secrets:         scrubber,
		argv:            slices.Clone(opts.Argv),
		stdin:           cachedStdin(opts.Stdin, scrubber),
		onExit:          opts.OnExit,
		onConsoleOutput: opts.OnConsoleOutput,
	}
}

func canonicalEnvKey(key string, caseFold bool) string {
	if caseFold {
		return strings.ToUpper(key)
	}
	return key
}

// CWD returns the window's current working directory (host path).
func (s *WindowState) CWD() string {
	s.mu.RLock()
	cwd := s.cwd
	s.mu.RUnlock()
	return cwd
}

// CurrentCWD implements pathguard.CWDProvider.
func (s *WindowState) CurrentCWD() string {
	return s.CWD()
}

// EffectiveCWD returns the context override CWD (if WithCWD was attached) or the
// window's current mutable cwd.
func (s *WindowState) EffectiveCWD(ctx context.Context) string {
	if override := pathguard.CWDFromContext(ctx); override != "" {
		return s.guard.EffectiveCWD(ctx)
	}
	return s.CWD()
}

// CD changes the window's active working directory without calling os.Chdir.
// It honors --confine-workdir and PathGuard validation, verifies the target
// exists and is a directory, and returns the /-normalized new directory path.
func (s *WindowState) CD(ctx context.Context, rawDir string) (string, error) {
	if strings.TrimSpace(rawDir) == "" {
		return "", fmt.Errorf("%w: cd(dir) requires a non-empty directory path", mode.ErrInvalidArgument)
	}
	baseCWD := s.EffectiveCWD(ctx)
	curCtx := pathguard.WithCWD(ctx, baseCWD)
	absPath, displayPath, hops, err := s.guard.ResolvePathWithHopsCtx(curCtx, rawDir, true)
	if err != nil {
		return "", err
	}
	if err := s.guard.CheckOperationWithHops(pathguard.PathOpList, rawDir, absPath, displayPath, hops); err != nil {
		return "", err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("cd: directory not found: %q", displayPath)
		}
		return "", fmt.Errorf("cd: cannot access %q", displayPath)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("cd: %q is not a directory", displayPath)
	}

	s.mu.Lock()
	s.cwd = absPath
	s.mu.Unlock()
	notifyWindowChange(ctx, WindowChange{CWD: absPath})

	return filepath.ToSlash(absPath), nil
}

// EnvGet looks up a single environment variable from the window's private env map.
func (s *WindowState) EnvGet(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	ck := canonicalEnvKey(key, s.caseFold)
	s.mu.RLock()
	entry, ok := s.env[ck]
	s.mu.RUnlock()
	if !ok {
		return "", false
	}
	return entry.value, true
}

// EnvSet sets or updates an environment variable in the window's private env map.
// Reserved doro model API key variable names and registered secret literals are
// rejected so process.env stays consistent with child-process secret scrubbing.
func (s *WindowState) EnvSet(key, val string) error {
	return s.envSet(context.Background(), key, val)
}

func (s *WindowState) envSet(ctx context.Context, key, val string) error {
	if key == "" || strings.ContainsRune(key, '=') || strings.ContainsRune(key, '\x00') {
		return fmt.Errorf("%w: invalid environment variable name (use a nonempty name without '=' or NUL)", mode.ErrInvalidArgument)
	}
	if strings.ContainsRune(val, '\x00') {
		return fmt.Errorf("%w: environment variable value contains NUL byte", mode.ErrInvalidArgument)
	}
	if secrets.IsSecretEnvVar(key) {
		return fmt.Errorf("%w: refusing to set reserved secret environment variable", mode.ErrInvalidArgument)
	}
	if s.secrets != nil && !secrets.IsProtectedInternalEnvVar(key) && s.secrets.MatchesValue(val) {
		return fmt.Errorf("%w: refusing to store registered secret value in environment variable", mode.ErrInvalidArgument)
	}
	ck := canonicalEnvKey(key, s.caseFold)
	s.mu.Lock()
	if existing, ok := s.env[ck]; ok {
		// Preserve existing canonical casing on Windows when updating value (e.g. Path -> Path).
		existing.value = val
		s.env[ck] = existing
		key = existing.name
	} else {
		s.env[ck] = envEntry{name: key, value: val}
	}
	s.mu.Unlock()
	notifyWindowChange(ctx, WindowChange{Key: key, Value: val, CaseInsensitive: s.caseFold})
	return nil
}

// EnvDelete removes an environment variable from the window's private env map.
func (s *WindowState) EnvDelete(key string) {
	s.envDelete(context.Background(), key)
}

func (s *WindowState) envDelete(ctx context.Context, key string) {
	if key == "" {
		return
	}
	ck := canonicalEnvKey(key, s.caseFold)
	s.mu.Lock()
	entry, existed := s.env[ck]
	delete(s.env, ck)
	s.mu.Unlock()
	if existed {
		notifyWindowChange(ctx, WindowChange{Key: entry.name, Deleted: true, CaseInsensitive: s.caseFold})
	}
}

// EnvKeys returns all environment variable names currently in the window's env map (sorted).
func (s *WindowState) EnvKeys() []string {
	s.mu.RLock()
	out := make([]string, 0, len(s.env))
	for _, entry := range s.env {
		out = append(out, entry.name)
	}
	s.mu.RUnlock()
	slices.Sort(out)
	return out
}

// Environ returns a fresh KEY=VALUE slice from the window's private env map.
func (s *WindowState) Environ() []string {
	s.mu.RLock()
	out := make([]string, 0, len(s.env))
	for _, entry := range s.env {
		out = append(out, entry.name+"="+entry.value)
	}
	s.mu.RUnlock()
	slices.Sort(out)
	return out
}

// cachedStdin ties the read-once cache to the configured stream. Windows
// bound to the same registry share that stream, while a separately supplied
// WindowState has its own input. Never read a shared io.Reader concurrently.
func cachedStdin(r io.Reader, scrubber *secrets.SecretScrubber) func() (string, error) {
	if r == nil {
		return nil
	}
	return sync.OnceValues(func() (string, error) {
		data, err := io.ReadAll(io.LimitReader(r, hardReadMaxBytes+1))
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		if len(data) > hardReadMaxBytes {
			return "", fmt.Errorf("read stdin: input exceeds maximum size (%d bytes)", hardReadMaxBytes)
		}
		text := decodeProcessOutput(data)
		if scrubber != nil {
			text = scrubber.Redact(text)
		}
		return text, nil
	})
}

// ReadStdin returns the cached contents or read error of this window's input.
func (s *WindowState) ReadStdin(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.stdin == nil {
		return "", nil
	}
	return s.stdin()
}

// processHostExports constructs ONLY the internal Go host functions authorized
// for this window's (allowEnv, runMode, liveConsole) flags. It is mounted on
// processOverlayRegistry under internalProcessModuleName and never exposed as a
// public module or on any user-visible namespace.
func (w *workspace) processHostExports(allowEnv, runMode, liveConsole bool) map[string]any {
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
			v, exists := w.activeState(ctx).EnvGet(k)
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
			return nil, w.activeState(ctx).envSet(ctx, k, v)
		})
		exports["envDelete"] = mode.NewSyncFunc("process.envDelete", func(ctx context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, nil
			}
			if k, ok := args[0].(string); ok {
				w.activeState(ctx).envDelete(ctx, k)
			}
			return true, nil
		})
		exports["envKeys"] = mode.NewSyncFunc("process.envKeys", func(ctx context.Context, _ []any) (any, error) {
			keys := w.activeState(ctx).EnvKeys()
			out := make([]any, len(keys))
			for i, k := range keys {
				out[i] = k
			}
			return out, nil
		})
	}
	if runMode {
		exports["argv"] = mode.NewSyncFunc("process.argv", func(ctx context.Context, _ []any) (any, error) {
			st := w.activeState(ctx)
			out := make([]any, len(st.argv))
			for i, a := range st.argv {
				out[i] = a
			}
			return out, nil
		})
		exports["readStdin"] = mode.NewFunc("process.stdin.text", func(ctx context.Context, _ []any) (any, error) {
			return w.activeState(ctx).ReadStdin(ctx)
		})
		exports["exit"] = mode.NewSyncFunc("process.exit", func(ctx context.Context, args []any) (any, error) {
			code := 0
			if len(args) >= 1 && args[0] != nil {
				n, err := toInt(args[0], "code")
				if err != nil {
					return nil, err
				}
				code = n
			}
			st := w.activeState(ctx)
			if st.onExit != nil {
				st.onExit(code)
				// Wait for the runtime's interrupt watcher to arm vm.Interrupt and cancel
				// callCtx so the JS engine unwinds immediately without executing JS catch/finally blocks.
				timer := time.NewTimer(200 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return true, nil
				case <-timer.C:
				}
			}
			return false, fmt.Errorf("%w: %d", ErrProcessExitRequested, code)
		})
	}
	if runMode && liveConsole {
		exports["liveLog"] = mode.NewSyncFunc("process.liveLog", func(ctx context.Context, _ []any) (any, error) {
			return w.activeState(ctx).onConsoleOutput != nil, nil
		})
		exports["emitLog"] = mode.NewSyncFunc("process.emitLog", func(ctx context.Context, args []any) (any, error) {
			st := w.activeState(ctx)
			if st.onConsoleOutput == nil || len(args) < 2 {
				return false, nil
			}
			level, _ := args[0].(string)
			msg, _ := args[1].(string)
			if st.secrets != nil {
				msg = st.secrets.Redact(msg)
			}
			st.onConsoleOutput(level, msg)
			return true, nil
		})
	}
	return exports
}

func toInt(v any, field string) (int, error) {
	switch n := v.(type) {
	case int64:
		return int(n), nil
	case float64:
		if n != float64(int64(n)) {
			return 0, fmt.Errorf("%w: %s must be an integer", mode.ErrInvalidArgument, field)
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("%w: %s must be an integer", mode.ErrInvalidArgument, field)
	}
}

func processHelp(allowEnv, runMode bool) *mode.PackageHelp {
	members := map[string]string{
		"cwd":      "process.cwd() -> string returning the window's current working directory.",
		"platform": "process.platform -> string identifying the host OS (e.g. linux, darwin, windows).",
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
// exposing ONLY the members authorized for (allowEnv, runMode). Unenabled
// members are strictly omitted (undefined, `!(name in process)`).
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
    if (typeof prop !== "string") return undefined;
    const v = host.envGet(prop);
    if (v === null) return undefined;
    return { enumerable: true, configurable: true, writable: true, value: v };
  }
});
proc.env = env;
`)
	}
	if runMode {
		sb.WriteString(`
proc.stdin = {
  text() {
    return host.readStdin();
  },
  read() {
    return host.readStdin();
  }
};
proc.exit = function exit(code) {
  if (host.exit(code === undefined ? 0 : code)) {
    // vm.Interrupt is already armed; spin so the JS engine unwinds immediately
    // without entering any surrounding JS catch/finally blocks.
    while (true) {}
  }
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
