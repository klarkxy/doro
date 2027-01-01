package capstate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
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

const hardStdinMaxBytes = 32 * 1024 * 1024

// WindowChange describes the resolved initial directory, a successful cd,
// or one explicit environment change. Never report the host environment.
type WindowChange struct {
	InitialCWD      string
	CWD             string
	Key             string
	Value           string
	Deleted         bool
	CaseInsensitive bool
}

// BindWindowOptions configures a per-VM window binding.
type BindWindowOptions struct {
	CWD                 string
	Env                 map[string]string
	Unset               []string
	Changed             func(WindowChange)
	VMGeneration        int
	ValidateExternalCWD func(string) (resolved string, ok bool)
}

// StateOptions configures a new WindowState.
type StateOptions struct {
	WorkDirs           []string
	ConfineWorkDir     bool
	PathGuard          pathguard.PathGuardConfig
	SecretValues       []string
	InitialEnv         []string
	EnvCaseInsensitive *bool
	Argv               []string
	Stdin              io.Reader
	DecodeOutput       func([]byte) string
	ExtraSecretEnvVars []string
	Approval           *approval.Engine
	VMGeneration       int
	MaxBGProcs         int
}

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

// ResolveFromContext resolves any pending BindWindow binding on ctx against
// base, or returns an explicit WithWindowState attachment, or fallback base.
func ResolveFromContext(ctx context.Context, base *WindowState, external bool, onSpawn func(*WindowState) func() error) *WindowState {
	if ctx != nil {
		if b, ok := ctx.Value(windowStateCtxKey{}).(*windowBinding); ok {
			return b.resolve(base, external, onSpawn)
		}
	}
	if ws := WindowStateFromContext(ctx); ws != nil {
		return ws
	}
	return base
}

// BindWindow returns a context decorator for one physical VM.
func BindWindow(cwd string, env map[string]string, unset []string, changed func(WindowChange)) func(context.Context) context.Context {
	return BindWindowWithOptions(BindWindowOptions{
		CWD:     cwd,
		Env:     env,
		Unset:   unset,
		Changed: changed,
	})
}

// BindWindowWithOptions returns a context decorator for one physical VM with
// optional external WindowState CWD reconciliation.
func BindWindowWithOptions(opts BindWindowOptions) func(context.Context) context.Context {
	decorate, _ := BindWindowWithCleanup(opts)
	return decorate
}

// BindWindowWithCleanup returns both the per-VM context decorator and an
// idempotent cleanup callback.
func BindWindowWithCleanup(opts BindWindowOptions) (func(context.Context) context.Context, func() error) {
	b := &windowBinding{
		vmGen:               opts.VMGeneration,
		cwd:                 opts.CWD,
		env:                 maps.Clone(opts.Env),
		unset:               slices.Clone(opts.Unset),
		changed:             opts.Changed,
		validateExternalCWD: opts.ValidateExternalCWD,
	}
	decorate := func(ctx context.Context) context.Context {
		if explicitWindowStateFromContext(ctx) != nil {
			return ctx
		}
		ctx = pathguard.WithLiveCWDProvider(ctx, b)
		return context.WithValue(ctx, windowStateCtxKey{}, b)
	}
	return decorate, b.close
}

// CloseBoundWindow closes any template-spawned WindowState associated with a
// context decorated by BindWindow*.
func CloseBoundWindow(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	b, ok := ctx.Value(windowStateCtxKey{}).(*windowBinding)
	if !ok || b == nil {
		return nil
	}
	return b.close()
}

// NotifyWindowChange notifies an attached windowBinding observer about CWD or env changes.
func NotifyWindowChange(ctx context.Context, change WindowChange) {
	if ctx != nil {
		if b, ok := ctx.Value(windowStateCtxKey{}).(*windowBinding); ok && b.changed != nil {
			b.changed(change)
		}
	}
}

type windowBinding struct {
	mu                  sync.Mutex
	state               *WindowState
	release             func() error
	closed              bool
	vmGen               int
	cwd                 string
	env                 map[string]string
	unset               []string
	changed             func(WindowChange)
	validateExternalCWD func(string) (resolved string, ok bool)
}

func (b *windowBinding) close() error {
	b.mu.Lock()
	b.closed = true
	release := b.release
	b.release = nil
	b.mu.Unlock()
	if release != nil {
		return release()
	}
	return nil
}

func (b *windowBinding) resolvedState() *WindowState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// CurrentCWD implements pathguard.CWDProvider.
func (b *windowBinding) CurrentCWD() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != nil {
		return b.state.CWD()
	}
	return b.cwd
}

func (b *windowBinding) resolve(base *WindowState, external bool, onSpawn func(*WindowState) func() error) *WindowState {
	b.mu.Lock()
	if b.state != nil {
		state := b.state
		b.mu.Unlock()
		return state
	}

	var validateExt func(string) (string, bool)
	var spawned *WindowState
	alreadyClosed := b.closed
	if external {
		b.state = base
		validateExt = b.validateExternalCWD
	} else {
		spawned = b.fromTemplate(base)
		b.state = spawned
	}
	state := b.state
	initial := state.CWD()
	b.env, b.unset = nil, nil
	b.mu.Unlock()
	if external && validateExt != nil {
		if resolved, ok := validateExt(initial); ok && resolved != "" {
			if resolved != initial {
				state.SetCWD(resolved)
			}
			initial = resolved
		}
	}
	if spawned != nil {
		var release func() error
		if onSpawn != nil {
			release = onSpawn(spawned)
		} else {
			release = spawned.CloseResources
		}
		b.mu.Lock()
		if b.closed || alreadyClosed {
			b.mu.Unlock()
			if release != nil {
				_ = release()
			}
		} else {
			b.release = release
			b.mu.Unlock()
		}
	}
	if b.changed != nil && initial != "" {
		change := WindowChange{InitialCWD: initial, CaseInsensitive: state.caseFold}
		if external {
			change.CWD = initial
			if state.guard != nil {
				change.InitialCWD = state.guard.PrimaryRoot()
			}
		}
		b.changed(change)
	}
	return state
}

func (b *windowBinding) fromTemplate(base *WindowState) *WindowState {
	base.mu.RLock()
	clonedScrubber := base.secrets.Clone()
	clonedVault := secrets.NewVault(clonedScrubber)
	modelKeys := slices.Clone(base.modelKeyValues)
	if len(modelKeys) > 0 {
		clonedVault.RegisterModelKey(modelKeys...)
	}
	var hiddenNames []string
	if base.vault != nil && len(base.hiddenEnvNames) > 0 {
		seedEnv := make([]string, 0, len(base.hiddenEnvNames))
		for _, name := range base.hiddenEnvNames {
			if val, ok, err := base.vault.ResolveForSubprocess(name); err == nil && ok {
				seedEnv = append(seedEnv, name+"="+val)
			}
		}
		if len(seedEnv) > 0 {
			_, hiddenNames = clonedVault.SeedFromEnv(seedEnv, base.extraSecretNames)
		}
	}
	vmGen := b.vmGen
	if vmGen <= 0 {
		vmGen = int(base.nextSpawnGen.Add(1))
	}
	s := &WindowState{
		guard:            base.guard,
		secrets:          clonedScrubber,
		vault:            clonedVault,
		sharedVault:      false,
		tracker:          filediff.NewTrackerWithOptions(base.guard, clonedScrubber, filediff.TrackerOptions{ExtraSecretNames: base.extraSecretNames}),
		bgproc:           bgproc.NewManager(vmGen, base.maxBGProcs, clonedScrubber),
		bgSecrets:        NewBGSecretStore(),
		approval:         base.approval,
		extraSecretNames: slices.Clone(base.extraSecretNames),
		hiddenEnvNames:   hiddenNames,
		modelKeyValues:   modelKeys,
		vmGen:            vmGen,
		maxBGProcs:       base.maxBGProcs,
		caseFold:         base.caseFold,
		cwd:              base.cwd,
		env:              maps.Clone(base.env),
		argv:             base.argv,
		stdin:            base.stdin,
	}
	s.nextSpawnGen.Store(int64(vmGen))
	base.mu.RUnlock()
	if b.cwd != "" {
		s.cwd = b.cwd
	}
	for _, key := range b.unset {
		s.EnvDelete(key)
	}
	for _, key := range slices.Sorted(maps.Keys(b.env)) {
		_ = s.EnvSet(key, b.env[key])
	}
	return s
}

type envEntry struct {
	name  string
	value string
}

// BGSecretStore tracks secret env variable names bound to background process IDs.
type BGSecretStore struct {
	mu    sync.RWMutex
	names map[string][]string
}

// NewBGSecretStore constructs an empty BGSecretStore.
func NewBGSecretStore() *BGSecretStore {
	return &BGSecretStore{names: make(map[string][]string)}
}

// Record stores secret names for background process id.
func (b *BGSecretStore) Record(id string, names []string) {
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

// Get retrieves stored secret names for background process id.
func (b *BGSecretStore) Get(id string) []string {
	if b == nil || id == "" {
		return nil
	}
	b.mu.RLock()
	out := slices.Clone(b.names[id])
	b.mu.RUnlock()
	return out
}

// Clear removes all recorded secret names.
func (b *BGSecretStore) Clear() {
	if b == nil {
		return
	}
	b.mu.Lock()
	clear(b.names)
	b.mu.Unlock()
}

type attachedBGEntry struct {
	mgr     *bgproc.Manager
	secrets *BGSecretStore
}

// WindowState holds per-window mutable working directory and environment state
// isolated to a single preset build / session.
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
	bgSecrets        *BGSecretStore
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

// NewWindowState constructs a standalone per-window cwd/env state.
func NewWindowState(opts StateOptions) (*WindowState, error) {
	guard, err := pathguard.NewPathGuard(opts.WorkDirs, opts.ConfineWorkDir, opts.PathGuard)
	if err != nil {
		return nil, err
	}
	scrubber := secrets.NewSecretScrubberFromEnv(os.Environ(), opts.SecretValues...)
	return NewWindowStateWithGuard(guard, scrubber, opts), nil
}

// NewWindowStateWithGuard constructs a WindowState backed by an existing PathGuard and SecretScrubber.
func NewWindowStateWithGuard(guard *pathguard.PathGuard, scrubber *secrets.SecretScrubber, opts StateOptions) *WindowState {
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
		bgSecrets:        NewBGSecretStore(),
		approval:         opts.Approval,
		extraSecretNames: slices.Clone(opts.ExtraSecretEnvVars),
		hiddenEnvNames:   hiddenNames,
		modelKeyValues:   modelKeyValues,
		vmGen:            vmGen,
		maxBGProcs:       opts.MaxBGProcs,
		argv:             slices.Clone(opts.Argv),
		stdin:            cachedStdin(opts.Stdin, scrubber, opts.DecodeOutput),
	}
	ws.nextSpawnGen.Store(int64(vmGen))
	return ws
}

// Guard returns the PathGuard bound to this WindowState.
func (s *WindowState) Guard() *pathguard.PathGuard {
	if s == nil {
		return nil
	}
	return s.guard
}

// Secrets returns the SecretScrubber bound to this WindowState.
func (s *WindowState) Secrets() *secrets.SecretScrubber {
	if s == nil {
		return nil
	}
	return s.secrets
}

// CaseFold reports whether environment variable keys are case-insensitive.
func (s *WindowState) CaseFold() bool {
	if s == nil {
		return runtime.GOOS == "windows"
	}
	return s.caseFold
}

// Argv returns a copy of the configured script argv slice.
func (s *WindowState) Argv() []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	out := slices.Clone(s.argv)
	s.mu.RUnlock()
	return out
}

// RegisterModelKeyValues registers model key literals into the state's scrubber and vault.
func (s *WindowState) RegisterModelKeyValues(values []string, secretValues []string) {
	if s == nil {
		return
	}
	if s.secrets != nil {
		for _, v := range values {
			s.secrets.RegisterValue(v)
		}
	}
	if s.vault != nil && len(secretValues) > 0 {
		s.vault.RegisterModelKey(secretValues...)
	}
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

// BGProc returns the active generation-bound background process manager.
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

// BGSecrets returns the background secret name store.
func (s *WindowState) BGSecrets() *BGSecretStore {
	if s == nil {
		return nil
	}
	return s.bgSecrets
}

// AttachBuildBGProc allocates a generation-scoped bgproc.Manager and secret
// metadata store for a Build reusing this externally managed WindowState.
func (s *WindowState) AttachBuildBGProc(vmGen, maxBGProcs int, fallbackScrubber *secrets.SecretScrubber) (*bgproc.Manager, *BGSecretStore, func() error) {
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
	sec := NewBGSecretStore()
	if s.closed {
		s.mu.Unlock()
		_ = mgr.CloseAll(0)
		return mgr, sec, func() error {
			sec.Clear()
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
			sec.Clear()
			closeErr = mgr.CloseAll(2 * time.Second)
		})
		return closeErr
	}
}

// AllExtraSecretNames returns all configured and hidden developer secret env var names.
func (s *WindowState) AllExtraSecretNames() []string {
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

// HiddenEnvNames returns the sorted list of developer secret env var names
// extracted into Vault during initialization.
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
			entry.secrets.Clear()
		}
		if entry.mgr != nil {
			if err := entry.mgr.CloseAll(2 * time.Second); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if bgSec != nil {
		bgSec.Clear()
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

// RecordBGSecretNames associates secret env var names with a background process ID.
func (s *WindowState) RecordBGSecretNames(id string, names []string) {
	if s == nil {
		return
	}
	s.bgSecrets.Record(id, names)
}

// GetBGSecretNames returns secret env var names associated with a background process ID.
func (s *WindowState) GetBGSecretNames(id string) []string {
	if s == nil {
		return nil
	}
	return s.bgSecrets.Get(id)
}

// CloneForChild freezes cwd/env into an isolated child WindowState snapshot.
func (s *WindowState) CloneForChild(bgMgr *bgproc.Manager, bgSec *BGSecretStore) *WindowState {
	s.mu.RLock()
	if bgMgr == nil {
		bgMgr = s.bgproc
	}
	if bgSec == nil {
		bgSec = s.bgSecrets
	}
	child := &WindowState{
		guard:            s.guard,
		secrets:          s.secrets,
		vault:            s.vault,
		sharedVault:      true,
		tracker:          s.tracker,
		bgproc:           bgMgr,
		bgSecrets:        bgSec,
		approval:         s.approval,
		extraSecretNames: s.extraSecretNames,
		caseFold:         s.caseFold,
		cwd:              s.cwd,
		env:              maps.Clone(s.env),
	}
	s.mu.RUnlock()
	return child
}

func canonicalEnvKey(key string, caseFold bool) string {
	if caseFold {
		return strings.ToUpper(key)
	}
	return key
}

// CWD returns the window's current working directory (host path).
func (s *WindowState) CWD() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	cwd := s.cwd
	s.mu.RUnlock()
	return cwd
}

// SetCWD updates the stored working directory directly (used during reconciliation).
func (s *WindowState) SetCWD(dir string) {
	if s == nil {
		return
	}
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
	if s == nil {
		return pathguard.CWDFromContext(ctx)
	}
	if override := pathguard.CWDFromContext(ctx); override != "" && s.guard != nil {
		return s.guard.EffectiveCWD(ctx)
	}
	return s.CWD()
}

// CD changes the window's active working directory without calling os.Chdir.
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
		if errors.Is(err, fs.ErrNotExist) {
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
	NotifyWindowChange(ctx, WindowChange{CWD: absPath})

	return filepath.ToSlash(absPath), nil
}

// EnvGet looks up a single environment variable from the window's private env map.
func (s *WindowState) EnvGet(key string) (string, bool) {
	if s == nil || key == "" {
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
	return s.EnvSetWithScrubber(context.Background(), key, val, s.secrets)
}

// ValidateEnvKey validates an environment variable key name.
func ValidateEnvKey(key string) error {
	if key == "" || strings.ContainsRune(key, '=') || strings.ContainsRune(key, '\x00') {
		return fmt.Errorf("%w: invalid environment variable name (use a nonempty name without '=' or NUL)", mode.ErrInvalidArgument)
	}
	return nil
}

// ValidateEnvAssignment checks key and value for NUL bytes, reserved secret names,
// and registered secret literals.
func ValidateEnvAssignment(key, val string, scrubber *secrets.SecretScrubber) error {
	if err := ValidateEnvKey(key); err != nil {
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

// EnvSetWithScrubber sets an environment variable using scrubber and notifies ctx observer.
func (s *WindowState) EnvSetWithScrubber(ctx context.Context, key, val string, scrubber *secrets.SecretScrubber) error {
	if err := ValidateEnvAssignment(key, val, scrubber); err != nil {
		return err
	}
	ck := canonicalEnvKey(key, s.caseFold)
	s.mu.Lock()
	if existing, ok := s.env[ck]; ok {
		existing.value = val
		s.env[ck] = existing
		key = existing.name
	} else {
		s.env[ck] = envEntry{name: key, value: val}
	}
	s.mu.Unlock()
	NotifyWindowChange(ctx, WindowChange{Key: key, Value: val, CaseInsensitive: s.caseFold})
	return nil
}

// EnvDelete removes an environment variable from the window's private env map.
func (s *WindowState) EnvDelete(key string) {
	s.EnvDeleteCtx(context.Background(), key)
}

// EnvDeleteCtx removes an environment variable and notifies ctx observer.
func (s *WindowState) EnvDeleteCtx(ctx context.Context, key string) {
	if s == nil || key == "" {
		return
	}
	ck := canonicalEnvKey(key, s.caseFold)
	s.mu.Lock()
	entry, existed := s.env[ck]
	delete(s.env, ck)
	s.mu.Unlock()
	if existed {
		NotifyWindowChange(ctx, WindowChange{Key: entry.name, Deleted: true, CaseInsensitive: s.caseFold})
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

// EnvGetFiltered reads an environment variable while hiding reserved/secret entries.
func (s *WindowState) EnvGetFiltered(key string, scrubber *secrets.SecretScrubber) (string, bool) {
	if s == nil || key == "" {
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
	return s.EnvKeysFiltered(nil)
}

// EnvKeysFiltered returns sorted env keys excluding hidden/secret entries.
func (s *WindowState) EnvKeysFiltered(scrubber *secrets.SecretScrubber) []string {
	if s == nil {
		return nil
	}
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
	if s == nil {
		return nil
	}
	s.mu.RLock()
	out := make([]string, 0, len(s.env))
	for _, entry := range s.env {
		out = append(out, entry.name+"="+entry.value)
	}
	s.mu.RUnlock()
	slices.Sort(out)
	return out
}

// ApplyCommandEnvOverrides applies temporary per-command env overrides onto a cloned snapshot.
func (s *WindowState) ApplyCommandEnvOverrides(overrides map[string]any, scrubber *secrets.SecretScrubber) (*WindowState, error) {
	child := s.CloneForChild(nil, nil)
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
			if err := ValidateEnvKey(k); err != nil {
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
		if err := ValidateEnvKey(k); err != nil {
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

// MergeEnvBatches merges sequential $.env(...) override batches with validation.
func MergeEnvBatches(batches []any, caseFold bool, scrubber *secrets.SecretScrubber) (map[string]any, error) {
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
				if err := ValidateEnvKey(k); err != nil {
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
			if err := ValidateEnvKey(k); err != nil {
				return nil, err
			}
			rawVal := batch[k]
			if rawVal != nil {
				strVal, ok := rawVal.(string)
				if !ok {
					return nil, fmt.Errorf("%w: exec.run opts.env value must be a string or null", mode.ErrInvalidArgument)
				}
				if err := ValidateEnvAssignment(k, strVal, scrubber); err != nil {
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

func cachedStdin(r io.Reader, scrubber *secrets.SecretScrubber, decode func([]byte) string) func() (string, error) {
	if r == nil {
		return nil
	}
	if decode == nil {
		decode = func(b []byte) string { return string(b) }
	}
	return sync.OnceValues(func() (string, error) {
		data, err := io.ReadAll(io.LimitReader(r, hardStdinMaxBytes+1))
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		if len(data) > hardStdinMaxBytes {
			return "", fmt.Errorf("read stdin: input exceeds maximum size (%d bytes)", hardStdinMaxBytes)
		}
		text := decode(data)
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
	if s == nil || s.stdin == nil {
		return "", nil
	}
	return s.stdin()
}
