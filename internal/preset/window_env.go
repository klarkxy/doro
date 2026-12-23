package preset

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

	"github.com/klarkxy/doro/mode"
)

// ErrProcessExitRequested is an internal sentinel returned by process.exit(code)
// so JS execution unwinds cleanly without continuing past process.exit().
var ErrProcessExitRequested = errors.New("process exit requested")

type envEntry struct {
	name  string
	value string
}

// WindowState holds per-window mutable working directory and environment state
// isolated to a single preset build / session. It never calls os.Chdir or os.Setenv,
// allowing multiple concurrent windows to cd() and mutate process.env independently.
type WindowState struct {
	mu              sync.RWMutex
	guard           *PathGuard
	cwd             string
	env             map[string]envEntry
	caseFold        bool
	secrets         *SecretScrubber
	argv            []string
	stdin           io.Reader
	stdinMu         sync.Mutex
	stdinAll        *string
	onExit          func(code int)
	onConsoleOutput func(level, message string)
}

func newWindowState(guard *PathGuard, secrets *SecretScrubber, opts ApplyOptions) *WindowState {
	caseFold := runtime.GOOS == "windows"
	if opts.EnvCaseInsensitive != nil {
		caseFold = *opts.EnvCaseInsensitive
	}

	rawEnv := opts.InitialEnv
	if rawEnv == nil {
		rawEnv = os.Environ()
	}
	if secrets != nil {
		secrets.AddFromEnv(rawEnv)
		rawEnv = secrets.ScrubEnv(rawEnv)
	}

	envMap := make(map[string]envEntry, len(rawEnv))
	for _, entry := range rawEnv {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		// Never expose doro's reserved model API key env vars inside process.env.
		if IsSecretEnvVar(k) {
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
		secrets:         secrets,
		argv:            slices.Clone(opts.Argv),
		stdin:           opts.Stdin,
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

// PWD returns the window's current working directory normalized with forward slashes.
func (s *WindowState) PWD() string {
	return filepath.ToSlash(s.CWD())
}

// EffectiveCWD returns the context override CWD (if WithCWD was attached) or the
// window's current mutable cwd.
func (s *WindowState) EffectiveCWD(ctx context.Context) string {
	if override := CWDFromContext(ctx); override != "" {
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
	curCtx := WithCWD(ctx, s.CWD())
	absPath, displayPath, hops, err := s.guard.ResolvePathWithHopsCtx(curCtx, rawDir, true)
	if err != nil {
		return "", err
	}
	if err := s.guard.CheckOperationWithHops(PathOpList, rawDir, absPath, displayPath, hops); err != nil {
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
func (s *WindowState) EnvSet(key, val string) error {
	if key == "" || strings.ContainsRune(key, '=') || strings.ContainsRune(key, '\x00') {
		return fmt.Errorf("%w: invalid environment variable name %q", mode.ErrInvalidArgument, key)
	}
	if strings.ContainsRune(val, '\x00') {
		return fmt.Errorf("%w: environment variable value for %q contains NUL byte", mode.ErrInvalidArgument, key)
	}
	ck := canonicalEnvKey(key, s.caseFold)
	s.mu.Lock()
	if existing, ok := s.env[ck]; ok {
		// Preserve existing canonical casing on Windows when updating value (e.g. Path -> Path).
		existing.value = val
		s.env[ck] = existing
	} else {
		s.env[ck] = envEntry{name: key, value: val}
	}
	s.mu.Unlock()
	return nil
}

// EnvDelete removes an environment variable from the window's private env map.
func (s *WindowState) EnvDelete(key string) {
	if key == "" {
		return
	}
	ck := canonicalEnvKey(key, s.caseFold)
	s.mu.Lock()
	delete(s.env, ck)
	s.mu.Unlock()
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

// ReadStdin reads all available stdin text (at most defaultReadMaxBytes) once and
// caches it for the lifetime of the window.
func (s *WindowState) ReadStdin(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	if s.stdinAll != nil {
		return *s.stdinAll, nil
	}
	if s.stdin == nil {
		empty := ""
		s.stdinAll = &empty
		return "", nil
	}
	data, err := io.ReadAll(io.LimitReader(s.stdin, hardReadMaxBytes))
	if err != nil {
		return "", fmt.Errorf("read stdin: %w", err)
	}
	text := decodeProcessOutput(data)
	if s.secrets != nil {
		text = s.secrets.Redact(text)
	}
	s.stdinAll = &text
	return text, nil
}

func (s *WindowState) processHostExports() map[string]any {
	argvAny := make([]any, len(s.argv))
	for i, a := range s.argv {
		argvAny[i] = a
	}
	return map[string]any{
		"argv":     argvAny,
		"platform": runtime.GOOS,
		"liveLog":  s.onConsoleOutput != nil,
		"cwd": mode.NewSyncFunc("process.cwd", func(_ context.Context, _ []any) (any, error) {
			return s.PWD(), nil
		}),
		"emitLog": mode.NewSyncFunc("process.emitLog", func(_ context.Context, args []any) (any, error) {
			if s.onConsoleOutput == nil || len(args) < 2 {
				return false, nil
			}
			level, _ := args[0].(string)
			msg, _ := args[1].(string)
			if s.secrets != nil {
				msg = s.secrets.Redact(msg)
			}
			s.onConsoleOutput(level, msg)
			return true, nil
		}),
		"envGet": mode.NewSyncFunc("process.envGet", func(_ context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, nil
			}
			k, ok := args[0].(string)
			if !ok {
				return nil, nil
			}
			v, exists := s.EnvGet(k)
			if !exists {
				return nil, nil
			}
			return v, nil
		}),
		"envSet": mode.NewSyncFunc("process.envSet", func(_ context.Context, args []any) (any, error) {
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
			return nil, s.EnvSet(k, v)
		}),
		"envDelete": mode.NewSyncFunc("process.envDelete", func(_ context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, nil
			}
			if k, ok := args[0].(string); ok {
				s.EnvDelete(k)
			}
			return true, nil
		}),
		"envKeys": mode.NewSyncFunc("process.envKeys", func(_ context.Context, _ []any) (any, error) {
			keys := s.EnvKeys()
			out := make([]any, len(keys))
			for i, k := range keys {
				out[i] = k
			}
			return out, nil
		}),
		"readStdin": mode.NewFunc("process.stdin.text", func(ctx context.Context, _ []any) (any, error) {
			return s.ReadStdin(ctx)
		}),
		"exit": mode.NewSyncFunc("process.exit", func(_ context.Context, args []any) (any, error) {
			code := 0
			if len(args) >= 1 && args[0] != nil {
				n, err := toInt(args[0], "code")
				if err != nil {
					return nil, err
				}
				code = n
			}
			if s.onExit != nil {
				s.onExit(code)
			}
			return nil, fmt.Errorf("%w: %d", ErrProcessExitRequested, code)
		}),
	}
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

// RegisterProcessSource mounts the virtual CommonJS module `require("process")`
// backed by coding's internal process host hooks.
func registerProcessModuleSource(reg *mode.StaticRegistry) error {
	return reg.RegisterSource("/node_modules/process/index.js", []byte(processModuleSource))
}

const processModuleSource = `"use strict";
const coding = require("coding");
const host = coding._process;

const env = new Proxy({}, {
  get(_, prop) {
    if (typeof prop !== "string") return undefined;
    const v = host.envGet(prop);
    return v === null ? undefined : v;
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

const stdin = {
  text() {
    return host.readStdin();
  },
  read() {
    return host.readStdin();
  }
};

module.exports = {
  argv: Array.isArray(host.argv) ? host.argv.slice() : [],
  platform: host.platform,
  env,
  stdin,
  cwd() {
    return host.cwd();
  },
  exit(code) {
    host.exit(code === undefined ? 0 : code);
  }
};
`
