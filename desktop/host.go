package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/egoist/mygo/ui"

	"github.com/klarkxy/doro/desktop/internal/deepview"
	"github.com/klarkxy/doro/internal/agent"
	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/cli"
	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/internal/subagent"
	"github.com/klarkxy/doro/internal/window"
)

type openWindow func(*workspace, *sheet) error

type memArchiveStore struct {
	mu      sync.RWMutex
	entries map[host.SessionKey]host.PersistedSession
	policy  host.SnapshotPolicy
}

func newMemArchiveStore() *memArchiveStore {
	return &memArchiveStore{
		entries: make(map[host.SessionKey]host.PersistedSession),
		policy:  host.DefaultSnapshotPolicy(),
	}
}

func (m *memArchiveStore) Save(ctx context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := snap.Key.Normalize()
	if err := key.Validate(); err != nil {
		return nil, err
	}
	snap.Key = key
	rec := snap.Archive
	if vm != nil {
		bindings, snapshots, err := host.InspectAndExtractArchive(ctx, vm, m.policy)
		if err == nil {
			rec.Bindings = bindings
			rec.Snapshots = snapshots
		}
	}
	if len(snap.Env) > 0 {
		filtered := make(map[string]string, len(snap.Env))
		var stripped []string
		for k, v := range snap.Env {
			if host.IsSecretEnvKey(k) {
				stripped = append(stripped, k)
				continue
			}
			filtered[k] = v
		}
		slices.Sort(stripped)
		rec.FilteredEnvKeys = stripped
		if len(filtered) > 0 {
			snap.Env = filtered
		} else {
			snap.Env = nil
		}
	}
	snap.Archive = rec
	m.mu.Lock()
	m.entries[key] = clonePersistedSession(snap)
	m.mu.Unlock()
	cp := rec
	return &cp, nil
}

func (m *memArchiveStore) Load(_ context.Context, key host.SessionKey) (*host.PersistedSession, error) {
	key = key.Normalize()
	m.mu.RLock()
	entry, ok := m.entries[key]
	m.mu.RUnlock()
	if !ok {
		return nil, nil
	}
	cp := clonePersistedSession(entry)
	return &cp, nil
}

func (m *memArchiveStore) Delete(_ context.Context, key host.SessionKey) error {
	m.mu.Lock()
	delete(m.entries, key.Normalize())
	m.mu.Unlock()
	return nil
}

func clonePersistedSession(in host.PersistedSession) host.PersistedSession {
	out := in
	if in.Env != nil {
		out.Env = maps.Clone(in.Env)
	}
	out.UnsetEnv = slices.Clone(in.UnsetEnv)
	out.History = slices.Clone(in.History)
	out.Archive.Bindings = slices.Clone(in.Archive.Bindings)
	out.Archive.FilteredEnvKeys = slices.Clone(in.Archive.FilteredEnvKeys)
	if len(in.Archive.Snapshots) > 0 {
		out.Archive.Snapshots = make(map[string]json.RawMessage, len(in.Archive.Snapshots))
		for k, v := range in.Archive.Snapshots {
			cp := make(json.RawMessage, len(v))
			copy(cp, v)
			out.Archive.Snapshots[k] = cp
		}
	}
	return out
}

var (
	errBoundaryProbeDone = errors.New("desktop: boundary probe complete")
	errBoundaryMismatch  = errors.New("能力边界已变更，无法恢复旧归档；请在当前能力边界新建窗口")
)

func combineDesktopBoundaryDigest(mcpDigest, npmDigest string, compatLegacyFS bool) string {
	mcpDigest = strings.TrimSpace(mcpDigest)
	npmDigest = strings.TrimSpace(npmDigest)
	if npmDigest == "" && !compatLegacyFS {
		return mcpDigest
	}
	raw, _ := json.Marshal(struct {
		MCP            string `json:"mcp,omitempty"`
		NPM            string `json:"npm,omitempty"`
		CompatLegacyFS bool   `json:"compat_legacy_fs,omitempty"`
	}{
		MCP:            mcpDigest,
		NPM:            npmDigest,
		CompatLegacyFS: compatLegacyFS,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

func fromCLIBoundary(wb cli.WindowBoundary) capabilityBoundary {
	return capabilityBoundary{
		Version:        archiveScopeVersion,
		PrimaryWorkDir: wb.PrimaryWorkDir,
		WorkDirs:       slices.Clone(wb.WorkDirs),
		HostCaps:       slices.Clone(wb.HostCaps),
		Capabilities:   slices.Clone(wb.Capabilities),
		TrustMode:      wb.TrustMode,
		ConfineWorkDir: wb.ConfineWorkDir,
		GuardrailsHash: wb.GuardrailsHash,
		ModulesDir:     wb.ModulesDir,
		MCPDigest:      combineDesktopBoundaryDigest(wb.MCPDigest, wb.NPMDigest, wb.CompatLegacyFS),
	}.normalize()
}

// wakeArchiveStore wraps a host.ArchiveStore for one window lifecycle:
//   - On Load for the target key, validates the loaded archive's CWD in-memory
//     (falling back to projectDir when missing or confined) without rewriting
//     or racing the on-disk archive.
//   - Blocks Save until commitReady() is called (after window.New succeeds),
//     so an init failure after Acquire never overwrites the original archive
//     with an empty half-initialized VM.
type wakeArchiveStore struct {
	base       host.ArchiveStore
	key        host.SessionKey
	legacyKey  host.SessionKey
	projectDir string
	confine    bool
	enrich     func(*host.PersistedSession)

	mu          sync.Mutex
	allowSave   bool
	cwdNotice   string
	effective   string
	lastHistory []host.TurnRecord
}

func newWakeArchiveStore(base host.ArchiveStore, key, legacyKey host.SessionKey, projectDir string, confine bool, enrich func(*host.PersistedSession)) *wakeArchiveStore {
	return &wakeArchiveStore{
		base:       base,
		key:        key.Normalize(),
		legacyKey:  legacyKey.Normalize(),
		projectDir: projectDir,
		confine:    confine,
		enrich:     enrich,
	}
}

func (w *wakeArchiveStore) commitReady() {
	w.mu.Lock()
	w.allowSave = true
	w.mu.Unlock()
}

func (w *wakeArchiveStore) cwdFallback() (effective, notice string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.effective, w.cwdNotice
}

func (w *wakeArchiveStore) savedHistory() []host.TurnRecord {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.lastHistory)
}

func (w *wakeArchiveStore) Save(ctx context.Context, snap host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error) {
	w.mu.Lock()
	allowed := w.allowSave
	w.mu.Unlock()
	if !allowed {
		rec := snap.Archive
		return &rec, nil
	}
	if w.enrich != nil {
		w.enrich(&snap)
	}
	w.mu.Lock()
	w.lastHistory = slices.Clone(snap.History)
	legacyKey := w.legacyKey
	w.mu.Unlock()
	rec, err := w.base.Save(ctx, snap, vm)
	if err == nil && legacyKey.Name != "" && legacyKey != snap.Key.Normalize() {
		if legacyDelErr := w.base.Delete(ctx, legacyKey); legacyDelErr != nil {
			return rec, fmt.Errorf("清理旧版归档失败：%w", legacyDelErr)
		}
		w.mu.Lock()
		w.legacyKey = host.SessionKey{}
		w.mu.Unlock()
	}
	return rec, err
}

func (w *wakeArchiveStore) Load(ctx context.Context, key host.SessionKey) (*host.PersistedSession, error) {
	normKey := key.Normalize()
	persisted, err := w.base.Load(ctx, normKey)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	targetKey := w.key
	legacyKey := w.legacyKey
	projectDir := w.projectDir
	confine := w.confine
	w.mu.Unlock()
	if persisted == nil && legacyKey.Name != "" && normKey == targetKey && legacyKey != targetKey {
		legacyPersisted, legacyErr := w.base.Load(ctx, legacyKey)
		if legacyErr != nil || legacyPersisted == nil {
			return legacyPersisted, legacyErr
		}
		cp := clonePersistedSession(*legacyPersisted)
		cp.Key = targetKey
		persisted = &cp
	}
	if persisted == nil {
		return nil, nil
	}
	if normKey == targetKey {
		eff, notice := validateRestoreCWD(persisted.CWD, projectDir, confine)
		w.mu.Lock()
		w.effective = eff
		w.cwdNotice = notice
		w.mu.Unlock()
		if notice != "" {
			cp := clonePersistedSession(*persisted)
			cp.CWD = eff
			cp.InitialCWD = eff
			return &cp, nil
		}
	}
	return persisted, nil
}

func (w *wakeArchiveStore) Delete(ctx context.Context, key host.SessionKey) error {
	normKey := key.Normalize()
	err := w.base.Delete(ctx, normKey)
	w.mu.Lock()
	targetKey := w.key
	legacyKey := w.legacyKey
	w.mu.Unlock()
	if legacyKey.Name != "" && normKey == targetKey && legacyKey != targetKey {
		legacyErr := w.base.Delete(ctx, legacyKey)
		if legacyErr != nil {
			return errors.Join(err, legacyErr)
		}
		w.mu.Lock()
		w.legacyKey = host.SessionKey{}
		w.mu.Unlock()
	}
	return err
}

func resolveDesktopSubagentCaps(b capabilityBoundary) hostcap.HostCaps {
	capList := slices.Clone(b.HostCaps)
	if len(capList) == 0 && len(b.LegacyPresets) > 0 {
		if mapped, ok := mapLegacyPresetsToHostCaps(b.LegacyPresets); ok {
			capList = mapped
		}
	}
	if len(capList) == 0 {
		return hostcap.None()
	}
	if parsed, err := hostcap.ParseList(capList); err == nil {
		return parsed
	}
	return hostcap.None()
}

func buildDesktopSubagentBridgeConfig(a *workspace, p *sheet, workDir string) window.SubagentBridgeConfig {
	workDirs := slices.Clone(p.boundary.WorkDirs)
	if len(workDirs) == 0 && strings.TrimSpace(workDir) != "" {
		workDirs = []string{strings.TrimSpace(workDir)}
	}
	parentCaps := resolveDesktopSubagentCaps(p.boundary)
	parentApprovalMode := approval.ModeReadOnly
	if parentCaps.HasFSWrite() {
		parentApprovalMode = approval.ModeMutating
	}
	return window.SubagentBridgeConfig{
		ParentSessionID:    p.id,
		Dispatcher:         "user",
		WorkDir:            workDir,
		WorkDirs:           workDirs,
		ConfineWorkDir:     p.boundary.ConfineWorkDir,
		ParentHostCaps:     parentCaps,
		ParentApprovalMode: parentApprovalMode,
		PathGuard:          pathguard.PathGuardConfig{},
		Scrubber:           secrets.NewSecretScrubber(),
		EnableScopedWrites: true,
		ApprovalBridge:     a.subagentApprovalBridge(p),
		OnTaskEvent: func(ev subagent.TaskEvent) {
			a.handleSubagentTaskEvent(p, ev)
		},
	}
}

func standalone(a *workspace, p *sheet) error {
	workDir := p.project
	if workDir == "" {
		workDir = a.dir
	}
	if p.probeOnly {
		p.boundary = defaultBoundaryForDir(workDir)
		return nil
	}
	key := p.sessionKey
	if key.Name == "" {
		key = host.SessionKey{Namespace: p.boundary.namespace(), Name: p.id}
	}
	ask := make(chan *window.Prompt)
	askViews := make(chan *window.ViewPrompt)
	release := make(chan struct{})
	done := make(chan struct{})

	var store host.ArchiveStore = a.archiveStore
	var wakeStore *wakeArchiveStore
	if a.archiveStore != nil {
		wakeStore = newWakeArchiveStore(a.archiveStore, key, p.legacyArchiveKey, workDir, p.boundary.ConfineWorkDir, func(snap *host.PersistedSession) {
			snap.History = p.collectRedactedHistory(snap.VMGeneration, snap.History)
		})
		store = wakeStore
	}

	hbCfg := window.HostBridgeConfig{
		Key:        key,
		HumanActor: "user",
	}
	subBridge, err := window.AttachSubagentToHostBridge(&hbCfg, buildDesktopSubagentBridgeConfig(a, p, workDir))
	if err != nil {
		return err
	}
	bridge := window.NewHostBridgeWithConfig(hbCfg)
	mgr, err := host.NewManager(host.Config{
		DisableReaper: true,
		VMFactory:     bridge.VMFactory(),
		ArchiveStore:  store,
		DefaultCWD:    workDir,
	})
	if err != nil {
		_ = subBridge.Close()
		return err
	}
	acq, err := mgr.Acquire(context.Background(), key, host.AcquireOptions{CWD: workDir})
	if err != nil {
		_ = subBridge.Close()
		_ = mgr.Close()
		return err
	}
	ctrl := mgr.SessionControl(key)
	w, err := window.New(window.Config{
		WorkDir:            workDir,
		UserAsker:          a.makeUserAsker(p, ask),
		SupportsSecretAsk:  true,
		SecretAsker:        func(ctx context.Context, req window.UserAskRequest) (string, error) { return a.askSecret(ctx, p, req) },
		ViewHost:           a.makeViewHost(p, askViews),
		HostBridge:         bridge,
		HostSessionControl: ctrl,
		SubagentBridge:     subBridge,
	})
	if err != nil {
		_ = subBridge.Close()
		_ = mgr.Close()
		return err
	}
	a.attachSubagentManager(p, subBridge.Manager())
	if wakeStore != nil {
		wakeStore.commitReady()
		_, p.reopenCWDNotice = wakeStore.cwdFallback()
	}
	p.win = w
	p.backend = w
	p.mgr = mgr
	p.ctrl = ctrl
	p.sessionKey = key
	p.wokeFromArchive = acq.WokeFromArchive
	p.wokeArchive = acq.PreviousArchive
	p.wokeHistory = slices.Clone(acq.Session.History)
	p.wokeReconcile = acq.Reconcile.Clone()
	p.approvalSummary.Set(formatApprovalSummary(p.boundary, false))
	p.projectCtxSummary.Set(formatProjectContextSummary(w))
	if acq.Session.VMGeneration > 0 {
		p.generation.Set(acq.Session.VMGeneration)
	}
	if acq.PreviousArchive != nil {
		p.captureArchiveRecord(acq.PreviousArchive, acq.Session.History)
	}
	go func() {
		defer close(done)
		for {
			select {
			case <-release:
				return
			case req := <-ask:
				a.ask(p, req)
			case req := <-askViews:
				a.askView(p, req)
			}
		}
	}()
	p.release = sync.OnceFunc(func() {
		close(release)
		_ = subBridge.Close()
		_ = w.Close()
		_ = mgr.Close()
		<-done
	})
	p.archiveHook = func(reason host.ArchiveReason) (bool, error) {
		snap, err := mgr.Archive(context.Background(), key, reason)
		if err == nil {
			if len(snap.History) == 0 && wakeStore != nil {
				snap.History = wakeStore.savedHistory()
			}
			p.captureSnapshotMetadata(snap)
			p.release()
			return true, nil
		}
		// Check whether the host VM is still live (e.g. ErrSessionBusy or failed close).
		if cur, ok := mgr.Get(key); ok && cur.State == host.StateHot {
			return false, err
		}
		// VM was already closed even though persistence failed: detach cleanly
		// so the window never stays HOT with a nil/dead backend.
		p.release()
		return true, err
	}
	var closeOnce sync.Once
	var closeErr error
	p.closeHook = func() error {
		closeOnce.Do(func() {
			closeErr = mgr.CloseSession(context.Background(), key)
			if errors.Is(closeErr, host.ErrSessionNotFound) {
				closeErr = nil
			}
			p.release()
		})
		return closeErr
	}
	return nil
}

type archiveReply struct {
	archived bool
	err      error
}

type archiveCall struct {
	reason host.ArchiveReason
	reply  chan archiveReply
}

type closeCall struct {
	reply chan error
}

// A separate CLI host per sheet shares the same configuration validation,
// bootstrap, path guards, model policy, tool timeout and VM reset machinery
// as the terminal client. The desktop owns prompts and interrupt delivery.
func configured(setup func(*cli.App), args ...string) openWindow {
	return func(a *workspace, p *sheet) error {
		workDir := p.project
		if workDir == "" {
			workDir = a.dir
		}
		key := p.sessionKey
		if key.Name == "" {
			key = host.SessionKey{Namespace: p.boundary.namespace(), Name: p.id}
		}
		app := cli.NewApp("", strings.NewReader(""), io.Discard, io.Discard)
		app.WorkDir = workDir
		app.AgentInterrupt = make(chan struct{})
		if setup != nil {
			setup(app)
		}
		if a.configGetenv == nil && app.Getenv != nil {
			a.configGetenv = app.Getenv
		}
		start := make(chan struct{})
		release := make(chan struct{})
		done := make(chan struct{})
		ask := make(chan *window.Prompt)
		askViews := make(chan *window.ViewPrompt)
		archiveCh := make(chan archiveCall)
		closeCh := make(chan closeCall)
		var hostMgr *host.Manager
		var boundaryMu sync.Mutex
		var resolvedBoundary capabilityBoundary
		var boundaryResolved bool
		var boundaryMismatch bool
		primaryOverride := ""
		if p.project != "" && normalizedPathKey(p.project) != normalizedPathKey(a.dir) {
			primaryOverride = p.project
		}
		var store host.ArchiveStore = a.archiveStore
		var wakeStore *wakeArchiveStore
		if a.archiveStore != nil {
			wakeStore = newWakeArchiveStore(a.archiveStore, key, p.legacyArchiveKey, workDir, p.boundary.ConfineWorkDir, func(snap *host.PersistedSession) {
				snap.History = p.collectRedactedHistory(snap.VMGeneration, snap.History)
			})
			store = wakeStore
		}
		var modelInfoMu sync.Mutex
		var resolvedModelInfo cli.WindowModelInfo
		app.PermissionDecider = agent.PermissionDeciderFunc(func(ctx context.Context, req agent.PermissionRequest) (agent.PermissionReply, error) {
			return a.permission(ctx, p, req)
		})
		app.ActionDecider = approval.DeciderFunc(func(ctx context.Context, act approval.Action) (approval.Reply, error) {
			return a.decideAction(ctx, p, act)
		})
		app.Frontend = &cli.WindowFrontend{
			Ask:                    a.makeUserAsker(p, ask),
			SecretAsker:            func(ctx context.Context, req window.UserAskRequest) (string, error) { return a.askSecret(ctx, p, req) },
			SupportsSecretAsk:      true,
			View:                   a.makeViewHost(p, askViews),
			SessionKey:             key,
			ArchiveStore:           store,
			PrimaryWorkDir:         primaryOverride,
			SubagentApprovalBridge: a.subagentApprovalBridge(p),
			OnSubagentEvent: func(ev subagent.TaskEvent) {
				a.handleSubagentTaskEvent(p, ev)
			},
			OnSubagentManager: func(mgr *subagent.Manager) {
				a.attachSubagentManager(p, mgr)
			},
			OnModelInfo: func(info cli.WindowModelInfo) {
				modelInfoMu.Lock()
				resolvedModelInfo = info
				modelInfoMu.Unlock()
			},
			ResolveSessionKey: func(wb cli.WindowBoundary) (host.SessionKey, error) {
				rb := fromCLIBoundary(wb)
				boundaryMu.Lock()
				resolvedBoundary = rb
				boundaryResolved = true
				boundaryMu.Unlock()
				if p.probeOnly {
					return host.SessionKey{}, errBoundaryProbeDone
				}
				if p.reopening && p.boundary.normalize().fingerprint() != rb.fingerprint() {
					boundaryMu.Lock()
					boundaryMismatch = true
					boundaryMu.Unlock()
					return host.SessionKey{}, errBoundaryMismatch
				}
				p.boundary = rb
				resolvedKey := host.SessionKey{Namespace: rb.namespace(), Name: p.id}
				if wakeStore != nil {
					wakeStore.mu.Lock()
					wakeStore.key = resolvedKey.Normalize()
					wakeStore.projectDir = rb.PrimaryWorkDir
					wakeStore.confine = rb.ConfineWorkDir
					wakeStore.mu.Unlock()
				}
				return resolvedKey, nil
			},
			OnAcquire: func(acq host.AcquireResult, mgr *host.Manager, ctrl *host.SessionControl) {
				hostMgr = mgr
				p.mgr = mgr
				p.ctrl = ctrl
				p.sessionKey = host.SessionKey{Namespace: acq.Session.Key.Namespace, Name: acq.Session.Key.Name}
				if p.sessionKey.Name == "" {
					p.sessionKey = key
				}
				p.wokeFromArchive = acq.WokeFromArchive
				p.wokeArchive = acq.PreviousArchive
				p.wokeHistory = slices.Clone(acq.Session.History)
				p.wokeReconcile = acq.Reconcile.Clone()
				if acq.Session.VMGeneration > 0 {
					p.generation.Set(acq.Session.VMGeneration)
				}
				if acq.PreviousArchive != nil {
					p.captureArchiveRecord(acq.PreviousArchive, acq.Session.History)
				}
			},
			Run: func(_ context.Context, w *window.Window, backend console.WindowBackend) error {
				p.win, p.backend = w, backend
				if wakeStore != nil {
					wakeStore.commitReady()
					_, p.reopenCWDNotice = wakeStore.cwdFallback()
				}
				if dir := w.WorkDir(); dir != "" {
					p.project = canonicalProjectDir(dir)
				}
				close(start)
				for {
					select {
					case <-release:
						return nil
					case req := <-archiveCh:
						if hostMgr == nil {
							req.reply <- archiveReply{archived: true, err: nil}
							return nil
						}
						snap, err := hostMgr.Archive(context.Background(), p.sessionKey, req.reason)
						if err == nil {
							if len(snap.History) == 0 && wakeStore != nil {
								snap.History = wakeStore.savedHistory()
							}
							p.captureSnapshotMetadata(snap)
							req.reply <- archiveReply{archived: true, err: nil}
							return nil
						}
						if cur, ok := hostMgr.Get(p.sessionKey); ok && cur.State == host.StateHot {
							// Physical VM stayed live; keep Run active so window remains usable.
							req.reply <- archiveReply{archived: false, err: err}
							continue
						}
						req.reply <- archiveReply{archived: true, err: err}
						return nil
					case req := <-closeCh:
						var err error
						if hostMgr != nil {
							err = hostMgr.CloseSession(context.Background(), p.sessionKey)
							if errors.Is(err, host.ErrSessionNotFound) {
								err = nil
							}
						}
						req.reply <- err
						return nil
					case req := <-ask:
						a.ask(p, req)
					case req := <-askViews:
						a.askView(p, req)
					}
				}
			},
		}
		go func() {
			defer close(done)
			runArgs := append([]string{"--no-setup", "--confirm", "--append-system-prompt", viewPrompt}, a.extraCLIArgs...)
			runArgs = append(runArgs, args...)
			app.Run(runArgs)
		}()
		select {
		case <-done:
			boundaryMu.Lock()
			rb := resolvedBoundary
			isResolved := boundaryResolved
			isMismatch := boundaryMismatch
			boundaryMu.Unlock()
			if p.probeOnly {
				if isResolved {
					p.boundary = rb
				} else {
					p.boundary = defaultBoundaryForDir(workDir)
				}
				return nil
			}
			if isMismatch {
				a.updateProjectBoundary(p.projectID, rb)
				return errBoundaryMismatch
			}
			if p.reopening {
				if isResolved {
					// Boundary matched, but host initialization/acquire failed (e.g. transient
					// archive read error). Keep project boundary and archived view intact.
					return errors.New("加载归档会话失败，请稍后重试")
				}
				fallback := defaultBoundaryForDir(workDir)
				if p.boundary.normalize().fingerprint() != fallback.fingerprint() {
					a.updateProjectBoundary(p.projectID, fallback)
					return errBoundaryMismatch
				}
			}
			// A configuration error must not leave a half-mounted workspace
			// or echo the offending value (which may be a credential).
			if cli.DetectNesting(app.Getenv).Nested {
				p.modelState.Set(modelStateNested)
				p.append("note", "嵌套", "在 doro 子进程中已停用嵌套 Agent。当前只运行本地 JS。")
			} else {
				p.modelState.Set(modelStateBroken)
				p.append("note", "配置", "无法加载 doro 配置。当前只运行本地 JS，未挂载外部模块。可用 doro doctor 检查配置。")
			}
			p.modelInfo.Set(cli.WindowModelInfo{Configured: false})
			p.model.Set("")
			p.pendingModel.Set("")
			p.pendingEffort.Set("")
			p.pendingEffortSet.Set(false)
			// Fall back under a clean standalone boundary so broken config
			// never accesses a trusted boundary's archive namespace.
			fallback := defaultBoundaryForDir(workDir)
			p.boundary = fallback
			p.sessionKey = host.SessionKey{Namespace: fallback.namespace(), Name: p.id}
			a.updateProjectBoundary(p.projectID, fallback)
			return standalone(a, p)
		case <-start:
			boundaryMu.Lock()
			rb := resolvedBoundary
			isResolved := boundaryResolved
			boundaryMu.Unlock()
			if isResolved {
				p.boundary = rb
				a.updateProjectBoundary(p.projectID, rb)
			}
			p.approvalSummary.Set(formatApprovalSummary(p.boundary, true))
			p.projectCtxSummary.Set(formatProjectContextSummary(p.win))
			p.release = sync.OnceFunc(func() { close(release); <-done })
			p.archiveHook = func(reason host.ArchiveReason) (bool, error) {
				replyCh := make(chan archiveReply, 1)
				select {
				case archiveCh <- archiveCall{reason: reason, reply: replyCh}:
					res := <-replyCh
					if res.archived {
						<-done
					}
					return res.archived, res.err
				case <-done:
					return true, nil
				}
			}
			var closeOnce sync.Once
			var closeErr error
			p.closeHook = func() error {
				closeOnce.Do(func() {
					replyCh := make(chan error, 1)
					select {
					case closeCh <- closeCall{reply: replyCh}:
						closeErr = <-replyCh
						<-done
					case <-done:
					}
				})
				return closeErr
			}
			modelInfoMu.Lock()
			mInfo := resolvedModelInfo
			modelInfoMu.Unlock()
			p.modelInfo.Set(mInfo)
			p.pendingModel.Set("")
			p.pendingEffort.Set("")
			p.pendingEffortSet.Set(false)
			p.modelError.Set("")
			if d := p.win.Doro(); d != nil {
				p.modelState.Set(modelStateReady)
				p.model.Set(d.Status().Model)
				p.modelRevision.Update(func(n int) int { return n + 1 })
				if !p.reopening {
					p.ai.Set(true)
				}
			} else {
				p.modelState.Set(modelStateMissing)
				p.model.Set("")
				p.modelRevision.Update(func(n int) int { return n + 1 })
				if p.ai.Peek() {
					// Model unavailable on reopen: swap buffers cleanly back to JS.
					p.swapBuffersForMode(false)
				}
			}
			return nil
		}
	}
}

func (a *workspace) makeViewHost(p *sheet, askViews chan<- *window.ViewPrompt) window.ViewHost {
	return window.PromptViewHost(func(_ context.Context, req window.ViewRequest) (any, error) {
		card, err := deepview.ParseValue(req.Title, req.View)
		if err != nil {
			return nil, errors.New("show_view: invalid or unsupported Deep View specification")
		}
		if card.Interactive || len(card.InputNodes()) > 0 {
			return nil, errors.New("show_view: display-only views cannot include form inputs, options, or submit; use ask_view")
		}
		var redact func(string) string
		if p.win != nil {
			redact = p.win.DisplayRedactor()
		}
		if !card.Visible(redact) {
			return nil, errors.New("show_view: view contains redacted content")
		}
		if !a.closed.Load() && a.c != nil {
			expectedWin := p.win
			a.c.Post(func() {
				if a.closed.Load() || p.ended.Peek() || p.state.Peek() != stateHot || p.win != expectedWin {
					return
				}
				v := newCard(card, "")
				v.redact = redact
				p.number++
				p.beforeTail(&row{
					id:      p.number,
					kind:    "view",
					caption: "视图",
					text:    v.safe(card.AccessibleText()),
					card:    v,
					filter:  redact,
				})
				a.markUnreadIfInactive(p)
				if p.list != nil && p.list.AtEnd() {
					p.list.ScrollToEnd()
				}
			})
		}
		return map[string]any{
			"id":    req.RequestID,
			"title": card.Title,
			"shown": true,
		}, nil
	}, askViews)
}

type secretAskOutcome struct {
	value    string
	canceled bool
}

type interaction struct {
	reply          *ui.Signal[string]
	asJS           *ui.Signal[bool]
	question       *window.Prompt
	secretPrompt   *window.UserAskRequest
	secretQuestion string
	secretReply    chan secretAskOutcome
	viewPrompt     *window.ViewPrompt
	formCard       *deepview.Card
	formRedact     func(string) string
	confirm        *agent.PermissionRequest
	actionApproval *approval.Action
	actionDecision chan approval.Reply
	detail         string
	inputs         string
	field          ui.Element
	done           <-chan struct{}
	decision       chan bool
	once           sync.Once
}

func (v *interaction) isDone() bool {
	if v == nil || v.done == nil {
		return false
	}
	select {
	case <-v.done:
		return true
	default:
		return false
	}
}

func (v *interaction) scrubSecretReply() {
	if v != nil && v.secretPrompt != nil && v.reply != nil {
		v.reply.Set("")
	}
}

func (v *interaction) rejectOnDrop() {
	if v == nil {
		return
	}
	v.scrubSecretReply()
	if v.viewPrompt != nil {
		v.viewPrompt.Cancel(v.viewPrompt.Request.Submission, window.ErrViewCancelled)
	}
	if v.confirm != nil {
		v.decide(false)
	}
	if v.actionApproval != nil {
		v.decideAction(false)
	}
	if v.secretPrompt != nil {
		v.cancelSecret()
	}
}

// clearAllInteractions cancels/rejects the active interaction and every queued
// interaction on the sheet, scrubbing any secret inputs. Must run on UI thread.
func (s *sheet) clearAllInteractions() {
	if s == nil {
		return
	}
	cur := s.waiting.Peek()
	queued := s.waitingQueue
	s.waitingQueue = nil
	s.waiting.Set(nil)
	if cur != nil {
		cur.rejectOnDrop()
	}
	for _, q := range queued {
		if q != nil {
			q.rejectOnDrop()
		}
	}
}

func (a *workspace) activateInteraction(p *sheet, v *interaction) {
	if v.question != nil {
		p.consume(console.WindowEvent{Type: console.EventAskPrompt, AskPrompt: &console.AskPromptEvent{Question: v.question.Request.Question}})
	} else if v.secretPrompt != nil {
		p.consume(console.WindowEvent{Type: console.EventAskPrompt, AskPrompt: &console.AskPromptEvent{
			FromActor: v.secretPrompt.FromActor,
			Question:  v.secretQuestion,
			Secret:    true,
		}})
	}
	p.waiting.Set(v)
	a.markUnreadIfInactive(p)
	if p.list != nil && p.list.AtEnd() {
		p.list.ScrollToEnd()
	}
}

func (a *workspace) advanceWaitingQueue(p *sheet) {
	if p == nil {
		return
	}
	if a.closed.Load() || p.run.Peek() == nil {
		p.clearAllInteractions()
		return
	}
	for len(p.waitingQueue) > 0 {
		next := p.waitingQueue[0]
		p.waitingQueue = p.waitingQueue[1:]
		if next == nil {
			continue
		}
		if next.isDone() {
			next.scrubSecretReply()
			continue
		}
		a.activateInteraction(p, next)
		return
	}
	p.waiting.Set(nil)
}

func (a *workspace) present(p *sheet, v *interaction) {
	if a.closed.Load() || a.c == nil {
		v.rejectOnDrop()
		return
	}
	a.c.Post(func() {
		if a.closed.Load() || p.run.Peek() == nil {
			v.rejectOnDrop()
			return
		}
		if v.isDone() {
			v.scrubSecretReply()
			return
		}
		if cur := p.waiting.Peek(); cur != nil && cur != v {
			if !cur.isDone() {
				p.waitingQueue = append(p.waitingQueue, v)
				a.markUnreadIfInactive(p)
				return
			}
			cur.scrubSecretReply()
			p.waiting.Set(nil)
		}
		a.activateInteraction(p, v)
	})
}

func (a *workspace) dismiss(p *sheet, v *interaction) {
	if a.closed.Load() || a.c == nil {
		return
	}
	a.c.Post(func() {
		v.scrubSecretReply()
		if a.closed.Load() {
			return
		}
		if p.waiting.Peek() == v {
			p.waiting.Set(nil)
			a.advanceWaitingQueue(p)
			return
		}
		if len(p.waitingQueue) > 0 {
			p.waitingQueue = slices.DeleteFunc(p.waitingQueue, func(item *interaction) bool {
				return item == v
			})
		}
	})
}

func (a *workspace) ask(p *sheet, q *window.Prompt) {
	v := &interaction{question: q, done: q.Done()}
	a.present(p, v)
	go func() { <-v.done; a.dismiss(p, v) }()
}

func (a *workspace) askView(p *sheet, q *window.ViewPrompt) {
	card, err := deepview.ParseValue(q.Request.Title, q.Request.View)
	if err != nil || !card.Interactive {
		q.Cancel(q.Request.Submission, errors.New("ask_view requires a valid interactive card with options or submit"))
		return
	}
	var redact func(string) string
	if p.win != nil {
		redact = p.win.DisplayRedactor()
	}
	if !card.Visible(redact) {
		q.Cancel(q.Request.Submission, errors.New("ask_view contains redacted content"))
		return
	}
	v := &interaction{
		viewPrompt: q,
		formCard:   card,
		formRedact: redact,
		done:       q.Done(),
	}
	a.present(p, v)
	go func() {
		<-v.done
		a.settleView(p, v)
	}()
}

func (a *workspace) settleView(p *sheet, v *interaction) {
	if a.closed.Load() || a.c == nil {
		return
	}
	a.c.Post(func() {
		if a.closed.Load() {
			return
		}
		if v.viewPrompt != nil && v.formCard != nil {
			st := p.formStateFor(v.viewPrompt.Request.RequestID, v.formCard, v.formRedact)
			st.settleClosed(p, v.viewPrompt.Err())
		}
		if p.waiting.Peek() == v {
			p.waiting.Set(nil)
			a.advanceWaitingQueue(p)
		} else if len(p.waitingQueue) > 0 {
			p.waitingQueue = slices.DeleteFunc(p.waitingQueue, func(item *interaction) bool {
				return item == v
			})
		}
	})
}

func (a *workspace) permission(ctx context.Context, p *sheet, req agent.PermissionRequest) (agent.PermissionReply, error) {
	deny := agent.PermissionReply{Decision: agent.PermissionDeny, Reason: "declined"}
	if a.closed.Load() {
		return deny, context.Canceled
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	v := &interaction{confirm: &req, decision: make(chan bool, 1), done: ctx.Done(), detail: req.Code}
	if len(req.Inputs) > 0 {
		data, err := json.MarshalIndent(req.Inputs, "", "  ")
		if err != nil {
			return deny, err
		}
		v.inputs = string(data)
	}
	a.present(p, v)
	defer a.dismiss(p, v)
	select {
	case <-ctx.Done():
		return deny, ctx.Err()
	case allowed := <-v.decision:
		if ctx.Err() != nil {
			return deny, ctx.Err()
		}
		if !allowed {
			return deny, nil
		}
		return agent.PermissionReply{Decision: agent.PermissionAllow, Reason: "approved once"}, nil
	}
}

func (v *interaction) decide(allow bool) {
	if v.confirm == nil {
		return
	}
	v.once.Do(func() {
		select {
		case <-v.done:
		case v.decision <- allow:
		}
	})
}

func (a *workspace) decideAction(ctx context.Context, p *sheet, act approval.Action) (approval.Reply, error) {
	deny := approval.Reply{Decision: approval.DenyOnce, Reason: "declined by user"}
	if a.closed.Load() {
		return deny, context.Canceled
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	actCopy := act
	v := &interaction{
		actionApproval: &actCopy,
		actionDecision: make(chan approval.Reply, 1),
		done:           ctx.Done(),
	}
	a.present(p, v)
	defer a.dismiss(p, v)
	select {
	case <-ctx.Done():
		return deny, ctx.Err()
	case rep := <-v.actionDecision:
		if ctx.Err() != nil {
			return deny, ctx.Err()
		}
		return rep, nil
	}
}

func (v *interaction) decideAction(allow bool) {
	if v == nil || v.actionApproval == nil {
		return
	}
	v.once.Do(func() {
		rep := approval.Reply{Decision: approval.DenyOnce, Reason: "declined by user"}
		if allow {
			rep = approval.Reply{Decision: approval.AllowOnce, Reason: "approved once"}
		}
		select {
		case <-v.done:
		case v.actionDecision <- rep:
		}
	})
}

func (a *workspace) makeUserAsker(p *sheet, regular chan<- *window.Prompt) window.UserAsker {
	base := window.PromptAsker(regular)
	return func(ctx context.Context, req window.UserAskRequest) (window.UserAskReply, error) {
		if req.Secret {
			val, err := a.askSecret(ctx, p, req)
			if err != nil {
				return window.UserAskReply{}, err
			}
			return window.UserAskReply{
				DirectValue:     val,
				HasDirectValue:  true,
				SecretProtected: true,
			}, nil
		}
		return base(ctx, req)
	}
}

func (a *workspace) askSecret(ctx context.Context, p *sheet, req window.UserAskRequest) (string, error) {
	if a.closed.Load() {
		return "", secrets.ErrSecretInputUnavailable
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reqCopy := req
	qText := strings.TrimSpace(req.Question)
	if qText == "" {
		qText = "请输入敏感凭据（仅保存在当前窗口内存 Vault）"
	}
	if p != nil && p.redact != nil {
		qText = p.redact(qText)
	}
	v := &interaction{
		secretPrompt:   &reqCopy,
		secretQuestion: qText,
		secretReply:    make(chan secretAskOutcome, 1),
		done:           ctx.Done(),
	}
	a.present(p, v)
	defer a.dismiss(p, v)
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case out := <-v.secretReply:
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if out.canceled {
			return "", console.ErrInterrupted
		}
		return out.value, nil
	}
}

func (v *interaction) answerSecret(val string) bool {
	if v == nil || v.secretPrompt == nil || val == "" {
		return false
	}
	sent := false
	v.once.Do(func() {
		select {
		case <-v.done:
		case v.secretReply <- secretAskOutcome{value: val}:
			sent = true
		}
	})
	return sent
}

func (v *interaction) cancelSecret() {
	if v == nil || v.secretPrompt == nil {
		return
	}
	v.once.Do(func() {
		select {
		case <-v.done:
		case v.secretReply <- secretAskOutcome{canceled: true}:
		}
	})
}

func formatProjectContextSummary(w *window.Window) string {
	if w == nil {
		return ""
	}
	pc := w.ProjectContext()
	if pc == nil {
		return "无 AGENTS.md"
	}
	var parts []string
	if n := len(pc.Instructions); n > 0 {
		parts = append(parts, fmt.Sprintf("AGENTS.md · %d 份规则", n))
	} else {
		parts = append(parts, "无 AGENTS.md")
	}
	if len(pc.Tooling.Languages) > 0 {
		langs := pc.Tooling.Languages
		if len(langs) > 2 {
			langs = langs[:2]
		}
		parts = append(parts, strings.Join(langs, "/"))
	}
	return strings.Join(parts, " · ")
}

func formatApprovalSummary(b capabilityBoundary, actionConfirm bool) string {
	n := b.normalize()
	if len(n.HostCaps) == 0 && len(n.Capabilities) == 0 {
		return "纯 JS 沙箱"
	}
	if actionConfirm {
		return "变更需逐项确认"
	}
	return "标准模式"
}

// Only an explicit user answer resumes a question. The JS/AI prompt mode
// never determines a permission decision.
func (v *interaction) answer(text string, asJS bool) bool {
	if v.question == nil || (!asJS && strings.TrimSpace(text) == "") {
		return false
	}
	code, cls := console.PrepareInput(text, !asJS)
	reply := window.UserAskReply{EvaluateAsJS: true, RawInput: code}
	if cls.Kind == console.InputCommentOnly {
		reply.CommentText = &cls.CommentText
	}
	return v.question.Reply(v.question.Request.Submission, reply)
}

// submitView delivers a validated structured object through the dedicated
// ViewPrompt channel. It can never authorize a PermissionRequest.
func (v *interaction) submitView(answer any) bool {
	if v == nil || v.viewPrompt == nil {
		return false
	}
	return v.viewPrompt.Reply(v.viewPrompt.Request.Submission, answer)
}

func (v *interaction) cancelView() bool {
	if v == nil || v.viewPrompt == nil {
		return false
	}
	return v.viewPrompt.Cancel(v.viewPrompt.Request.Submission, window.ErrViewCancelled)
}

func (p *sheet) swapBuffersForMode(ai bool) {
	if p.ai.Peek() == ai {
		return
	}
	p.saved, p.otherSaved = p.otherSaved, p.saved
	p.pos, p.otherPos = p.otherPos, p.pos
	p.draft, p.alternate = p.alternate, p.draft
	p.history, p.otherHistory = p.otherHistory, p.history
	p.ai.Set(ai)
}

func (p *sheet) toggleMode() {
	if p.state.Peek() != stateHot || p.win == nil || p.win.Doro() == nil || p.run.Peek() != nil || p.ended.Peek() {
		return
	}
	if st := p.editors[p.draft]; st != nil && st.Composing() {
		return
	}
	p.swapBuffersForMode(!p.ai.Peek())
}
