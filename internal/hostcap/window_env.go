package hostcap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/bgproc"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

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

func explicitWindowStateFromContext(ctx context.Context) *WindowState {
	if ctx == nil {
		return nil
	}
	ws, _ := ctx.Value(windowStateCtxKey{}).(*WindowState)
	return ws
}

// WindowStateFromContext retrieves a *WindowState attached via WithWindowState
// or resolved via BindWindow.
func WindowStateFromContext(ctx context.Context) *WindowState {
	if ctx == nil {
		return nil
	}
	switch v := ctx.Value(windowStateCtxKey{}).(type) {
	case *WindowState:
		return v
	case *windowBinding:
		return v.resolvedState()
	default:
		return nil
	}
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

type bgSecretStore struct {
	mu    sync.RWMutex
	names map[string][]string
}

func newBGSecretStore() *bgSecretStore {
	return &bgSecretStore{names: make(map[string][]string)}
}

func (b *bgSecretStore) record(id string, names []string) {
	if b == nil || id == "" {
		return
	}
	b.mu.Lock()
	if b.names == nil {
		b.names = make(map[string][]string)
	}
	if len(names) == 0 {
		delete(b.names, id)
	} else {
		b.names[id] = slices.Clone(names)
	}
	b.mu.Unlock()
}

func (b *bgSecretStore) get(id string) []string {
	if b == nil || id == "" {
		return nil
	}
	b.mu.RLock()
	out := slices.Clone(b.names[id])
	b.mu.RUnlock()
	return out
}

func (b *bgSecretStore) clear() {
	if b == nil {
		return
	}
	b.mu.Lock()
	clear(b.names)
	b.mu.Unlock()
}

type attachedBGEntry struct {
	mgr     *bgproc.Manager
	secrets *bgSecretStore
}

// WindowState holds per-window mutable working directory and environment state
// isolated to a single preset build / session. It never calls os.Chdir or os.Setenv,
// allowing multiple concurrent windows to cd() and mutate process.env independently.
type WindowState struct {
	mu               sync.RWMutex
	guard            *pathguard.PathGuard
	cwd              string
	env              map[string]envEntry
	caseFold         bool
	secrets          *secrets.SecretScrubber
	vault            *secrets.Vault
	sharedVault      bool
	tracker          *filediff.Tracker
	bgproc           *bgproc.Manager
	bgSecrets        *bgSecretStore
	attachedBG       []*attachedBGEntry
	closed           bool
	approval         *approval.Engine
	extraSecretNames []string
	hiddenEnvNames   []string
	modelKeyValues   []string
	vmGen            int
	nextSpawnGen     atomic.Int64
	maxBGProcs       int
	argv             []string
	stdin            func() (string, error)
}

func newWindowState(guard *pathguard.PathGuard, scrubber *secrets.SecretScrubber, opts ApplyOptions) *WindowState {
	caseFold := runtime.GOOS == "windows"
	if opts.EnvCaseInsensitive != nil {
		caseFold = *opts.EnvCaseInsensitive
	}

	if scrubber == nil {
		scrubber = secrets.NewSecretScrubber()
	}
	vault := secrets.NewVault(scrubber)
	modelKeyValues := slices.Clone(opts.SecretValues)
	if len(modelKeyValues) > 0 {
		vault.RegisterModelKey(modelKeyValues...)
	}

	rawEnv := opts.InitialEnv
	if rawEnv == nil {
		rawEnv = os.Environ()
	}
	for _, entry := range rawEnv {
		if k, v, ok := strings.Cut(entry, "="); ok && secrets.IsSecretEnvVar(k) && strings.TrimSpace(v) != "" {
			modelKeyValues = append(modelKeyValues, v)
		}
	}
	cleanEnv, hiddenNames := vault.SeedFromEnv(rawEnv, opts.ExtraSecretEnvVars)

	envMap := make(map[string]envEntry, len(cleanEnv))
	for _, entry := range cleanEnv {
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
	vmGen := opts.VMGeneration
	if vmGen <= 0 {
		vmGen = 1
	}

	ws := &WindowState{
		guard:            guard,
		cwd:              cwd,
		env:              envMap,
		caseFold:         caseFold,
		secrets:          scrubber,
		vault:            vault,
		tracker:          filediff.NewTrackerWithOptions(guard, scrubber, filediff.TrackerOptions{ExtraSecretNames: opts.ExtraSecretEnvVars}),
		bgproc:           bgproc.NewManager(vmGen, opts.MaxBGProcs, scrubber),
		bgSecrets:        newBGSecretStore(),
		approval:         opts.Approval,
		extraSecretNames: slices.Clone(opts.ExtraSecretEnvVars),
		hiddenEnvNames:   hiddenNames,
		modelKeyValues:   modelKeyValues,
		vmGen:            vmGen,
		maxBGProcs:       opts.MaxBGProcs,
		argv:             slices.Clone(opts.Argv),
		stdin:            cachedStdin(opts.Stdin, scrubber),
	}
	ws.nextSpawnGen.Store(int64(vmGen))
	return ws
}

// Vault returns the per-window in-memory developer secret vault.
func (s *WindowState) Vault() *secrets.Vault {
	if s == nil {
		return nil
	}
	return s.vault
}

// Tracker returns the per-window file diff & conflict-checked undo tracker.
func (s *WindowState) Tracker() *filediff.Tracker {
	if s == nil {
		return nil
	}
	return s.tracker
}

// BGProc returns the active generation-bound background process manager for
// this window state (preferring the latest attached build generation when the
// state is reused via ApplyOptions.WindowState).
func (s *WindowState) BGProc() *bgproc.Manager {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	var mgr *bgproc.Manager
	if n := len(s.attachedBG); n > 0 {
		mgr = s.attachedBG[n-1].mgr
	} else {
		mgr = s.bgproc
	}
	s.mu.RUnlock()
	return mgr
}

// attachBuildBGProc allocates a generation-scoped bgproc.Manager and secret
// metadata store for a Build reusing this externally managed WindowState.
// Closing the returned callback tears down ONLY that build's processes without
// closing s.bgproc or any other active build generation sharing s.
func (s *WindowState) attachBuildBGProc(vmGen, maxBGProcs int, fallbackScrubber *secrets.SecretScrubber) (*bgproc.Manager, *bgSecretStore, func() error) {
	if s == nil {
		return nil, nil, nil
	}
	s.mu.Lock()
	gen := vmGen
	if gen <= 0 {
		gen = int(s.nextSpawnGen.Add(1))
	}
	maxProcs := maxBGProcs
	if maxProcs <= 0 {
		maxProcs = s.maxBGProcs
	}
	sc := s.secrets
	if sc == nil {
		sc = fallbackScrubber
	}
	mgr := bgproc.NewManager(gen, maxProcs, sc)
	sec := newBGSecretStore()
	if s.closed {
		s.mu.Unlock()
		_ = mgr.CloseAll(0)
		return mgr, sec, func() error {
			sec.clear()
			return mgr.CloseAll(2 * time.Second)
		}
	}
	entry := &attachedBGEntry{mgr: mgr, secrets: sec}
	s.attachedBG = append(s.attachedBG, entry)
	s.mu.Unlock()

	var once sync.Once
	var closeErr error
	return mgr, sec, func() error {
		once.Do(func() {
			s.mu.Lock()
			s.attachedBG = slices.DeleteFunc(s.attachedBG, func(e *attachedBGEntry) bool { return e == entry })
			s.mu.Unlock()
			sec.clear()
			closeErr = mgr.CloseAll(2 * time.Second)
		})
		return closeErr
	}
}

func (s *WindowState) allExtraSecretNames() []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	out := make([]string, 0, len(s.extraSecretNames)+len(s.hiddenEnvNames))
	out = append(out, s.extraSecretNames...)
	out = append(out, s.hiddenEnvNames...)
	s.mu.RUnlock()
	return out
}

// HiddenEnvNames returns the sorted list of developer secret environment
// variable names extracted into Vault during initialization.
func (s *WindowState) HiddenEnvNames() []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	out := slices.Clone(s.hiddenEnvNames)
	s.mu.RUnlock()
	return out
}

// ApprovalEngine returns the window-level dispatch approval engine (nil = ModeYOLO).
func (s *WindowState) ApprovalEngine() *approval.Engine {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	eng := s.approval
	s.mu.RUnlock()
	return eng
}

// SetApprovalEngine updates the window-level dispatch approval engine.
func (s *WindowState) SetApprovalEngine(eng *approval.Engine) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.approval = eng
	s.mu.Unlock()
}

// CloseResources terminates all owned background process trees and zeroes the
// per-window secret vault (when not shared with a template parent).
// Safe and idempotent to call multiple times.
func (s *WindowState) CloseResources() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.closed = true
	attached := s.attachedBG
	s.attachedBG = nil
	mgr := s.bgproc
	vault := s.vault
	sharedVault := s.sharedVault
	bgSec := s.bgSecrets
	clear(s.modelKeyValues)
	s.modelKeyValues = nil
	s.mu.Unlock()

	var errs []error
	for _, entry := range attached {
		if entry.secrets != nil {
			entry.secrets.clear()
		}
		if entry.mgr != nil {
			if err := entry.mgr.CloseAll(2 * time.Second); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if bgSec != nil {
		bgSec.clear()
	}
	if mgr != nil {
		if err := mgr.CloseAll(2 * time.Second); err != nil {
			errs = append(errs, err)
		}
	}
	if vault != nil && !sharedVault {
		vault.Close()
	}
	return errors.Join(errs...)
}

func (s *WindowState) recordBGSecretNames(id string, names []string) {
	if s == nil {
		return
	}
	s.bgSecrets.record(id, names)
}

func (s *WindowState) getBGSecretNames(id string) []string {
	if s == nil {
		return nil
	}
	return s.bgSecrets.get(id)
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

func (s *WindowState) setCWD(dir string) {
	s.mu.Lock()
	s.cwd = dir
	s.mu.Unlock()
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
	return s.envSet(nil, key, val)
}

func validateEnvKey(key string) error {
	if key == "" || strings.ContainsRune(key, '=') || strings.ContainsRune(key, '\x00') {
		return fmt.Errorf("%w: invalid environment variable name (use a nonempty name without '=' or NUL)", mode.ErrInvalidArgument)
	}
	return nil
}

func (s *WindowState) cloneForCommand() *WindowState {
	s.mu.RLock()
	child := &WindowState{
		guard:            s.guard,
		secrets:          s.secrets,
		vault:            s.vault,
		sharedVault:      true,
		tracker:          s.tracker,
		bgproc:           s.bgproc,
		bgSecrets:        s.bgSecrets,
		approval:         s.approval,
		extraSecretNames: s.extraSecretNames,
		caseFold:         s.caseFold,
		cwd:              s.cwd,
		env:              maps.Clone(s.env),
	}
	s.mu.RUnlock()
	return child
}

// applyCommandEnvOverrides applies a single-command temporary env override map
// (string = set/override, nil = delete) onto a cloned WindowState snapshot.
// It never mutates s or emits WindowChange archive notifications.
func (s *WindowState) applyCommandEnvOverrides(overrides map[string]any, scrubber *secrets.SecretScrubber) (*WindowState, error) {
	child := s.cloneForCommand()
	if scrubber != nil {
		child.secrets = scrubber
	}
	if len(overrides) == 0 {
		return child, nil
	}
	keys := slices.Sorted(maps.Keys(overrides))
	if child.caseFold {
		seen := make(map[string]struct{}, len(keys))
		for _, k := range keys {
			if err := validateEnvKey(k); err != nil {
				return nil, err
			}
			ck := canonicalEnvKey(k, true)
			if _, dup := seen[ck]; dup {
				return nil, fmt.Errorf("%w: conflicting environment variable names differing only in case", mode.ErrInvalidArgument)
			}
			seen[ck] = struct{}{}
		}
	}
	for _, k := range keys {
		if err := validateEnvKey(k); err != nil {
			return nil, err
		}
		rawVal := overrides[k]
		if rawVal == nil {
			child.EnvDelete(k)
			continue
		}
		strVal, ok := rawVal.(string)
		if !ok {
			return nil, fmt.Errorf("%w: exec.run opts.env value must be a string or null", mode.ErrInvalidArgument)
		}
		if err := child.EnvSet(k, strVal); err != nil {
			return nil, err
		}
	}
	return child, nil
}

// mergeEnvBatches merges sequential $.env(...) override batches according to
// caseFold while checking each individual batch for intra-batch case conflicts,
// invalid key/value types, NUL bytes, reserved secret variable names, and
// registered secret values (before later batches can overwrite them) without
// echoing raw key names in errors.
func mergeEnvBatches(batches []any, caseFold bool, scrubber *secrets.SecretScrubber) (map[string]any, error) {
	merged := make(map[string]any)
	var keyByFold map[string]string
	if caseFold {
		keyByFold = make(map[string]string)
	}
	for _, rawBatch := range batches {
		batch, ok := rawBatch.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: env override batch must be an object", mode.ErrInvalidArgument)
		}
		keys := slices.Sorted(maps.Keys(batch))
		if caseFold {
			seen := make(map[string]struct{}, len(keys))
			for _, k := range keys {
				if err := validateEnvKey(k); err != nil {
					return nil, err
				}
				ck := canonicalEnvKey(k, true)
				if _, dup := seen[ck]; dup {
					return nil, fmt.Errorf("%w: conflicting environment variable names differing only in case", mode.ErrInvalidArgument)
				}
				seen[ck] = struct{}{}
			}
		}
		for _, k := range keys {
			if err := validateEnvKey(k); err != nil {
				return nil, err
			}
			rawVal := batch[k]
			if rawVal != nil {
				strVal, ok := rawVal.(string)
				if !ok {
					return nil, fmt.Errorf("%w: exec.run opts.env value must be a string or null", mode.ErrInvalidArgument)
				}
				if err := validateEnvAssignment(k, strVal, scrubber); err != nil {
					return nil, err
				}
			}
			if caseFold {
				ck := canonicalEnvKey(k, true)
				if prevKey, existed := keyByFold[ck]; existed && prevKey != k {
					delete(merged, prevKey)
				}
				keyByFold[ck] = k
			}
			merged[k] = rawVal
		}
	}
	return merged, nil
}

func validateEnvAssignment(key, val string, scrubber *secrets.SecretScrubber) error {
	if err := validateEnvKey(key); err != nil {
		return err
	}
	if strings.ContainsRune(val, '\x00') {
		return fmt.Errorf("%w: environment variable value contains NUL byte", mode.ErrInvalidArgument)
	}
	if secrets.IsSecretEnvVar(key) {
		return fmt.Errorf("%w: refusing to set reserved secret environment variable", mode.ErrInvalidArgument)
	}
	if scrubber != nil && !secrets.IsProtectedInternalEnvVar(key) && scrubber.MatchesValue(val) {
		return fmt.Errorf("%w: refusing to store registered secret value in environment variable", mode.ErrInvalidArgument)
	}
	return nil
}

func (s *WindowState) envSet(ctx context.Context, key, val string) error {
	return s.envSetWithScrubber(ctx, key, val, s.secrets)
}

func (s *WindowState) envSetWithScrubber(ctx context.Context, key, val string, scrubber *secrets.SecretScrubber) error {
	if err := validateEnvAssignment(key, val, scrubber); err != nil {
		return err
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
	s.envDelete(nil, key)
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

func isHiddenEnvEntry(key, val string, scrubber *secrets.SecretScrubber) bool {
	if secrets.IsSecretEnvVar(key) {
		return true
	}
	if scrubber != nil && !secrets.IsProtectedInternalEnvVar(key) && scrubber.MatchesValue(val) {
		return true
	}
	return false
}

func (s *WindowState) envGetFiltered(key string, scrubber *secrets.SecretScrubber) (string, bool) {
	if key == "" {
		return "", false
	}
	ck := canonicalEnvKey(key, s.caseFold)
	s.mu.RLock()
	entry, ok := s.env[ck]
	s.mu.RUnlock()
	if !ok || isHiddenEnvEntry(entry.name, entry.value, scrubber) {
		return "", false
	}
	return entry.value, true
}

// EnvKeys returns all environment variable names currently in the window's env map (sorted).
func (s *WindowState) EnvKeys() []string {
	return s.envKeysFiltered(nil)
}

func (s *WindowState) envKeysFiltered(scrubber *secrets.SecretScrubber) []string {
	s.mu.RLock()
	out := make([]string, 0, len(s.env))
	for _, entry := range s.env {
		if isHiddenEnvEntry(entry.name, entry.value, scrubber) {
			continue
		}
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
// for this window's (allowEnv, runMode) flags. It is mounted on
// processOverlayRegistry under internalProcessModuleName and never exposed as a
// public module or on any user-visible namespace.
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
			v, exists := w.activeState(ctx).envGetFiltered(k, w.activeSecrets(ctx))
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
			return nil, w.activeState(ctx).envSetWithScrubber(ctx, k, v, w.activeSecrets(ctx))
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
			keys := w.activeState(ctx).envKeysFiltered(w.activeSecrets(ctx))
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
			return mergeEnvBatches(batches, w.activeState(ctx).caseFold, w.activeSecrets(ctx))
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
