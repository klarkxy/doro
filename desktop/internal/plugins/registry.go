package plugins

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// CommandHandler executes a host-bound declarative command safely.
type CommandHandler func(CommandSpec) error

// RegisteredCommand links a plugin-declared command to its active host callback.
type RegisteredCommand struct {
	FullID   string
	PluginID string
	Spec     CommandSpec
	handler  CommandHandler
}

// CommandRegistry tracks active plugin commands and enforces duplicate detection
// plus clean per-plugin teardown on disable or unload.
type CommandRegistry struct {
	mu   sync.RWMutex
	cmds map[string]*RegisteredCommand
}

// NewCommandRegistry creates an empty host command registry.
func NewCommandRegistry() *CommandRegistry {
	return &CommandRegistry{cmds: map[string]*RegisteredCommand{}}
}

// FullCommandID builds the deterministic host command identifier for a plugin command.
func FullCommandID(pluginID, commandID string) string {
	return pluginID + ":" + commandID
}

// Register binds a command for pluginID. Duplicate IDs are rejected.
func (r *CommandRegistry) Register(pluginID string, spec CommandSpec, handler CommandHandler) error {
	if pluginID == "" || spec.ID == "" || handler == nil {
		return errors.New("invalid command registration")
	}
	id := FullCommandID(pluginID, spec.ID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.cmds[id]; exists {
		return fmt.Errorf("duplicate command %s", id)
	}
	r.cmds[id] = &RegisteredCommand{FullID: id, PluginID: pluginID, Spec: spec, handler: handler}
	return nil
}

// UnregisterPlugin removes all commands and callbacks owned by pluginID and returns how many were removed.
func (r *CommandRegistry) UnregisterPlugin(pluginID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	removed := 0
	for id, cmd := range r.cmds {
		if cmd.PluginID == pluginID {
			cmd.handler = nil
			delete(r.cmds, id)
			removed++
		}
	}
	return removed
}

// Execute invokes a registered command by its full ID.
func (r *CommandRegistry) Execute(fullID string) error {
	r.mu.RLock()
	cmd := r.cmds[fullID]
	var h CommandHandler
	var spec CommandSpec
	if cmd != nil {
		h = cmd.handler
		spec = cmd.Spec
	}
	r.mu.RUnlock()
	if h == nil {
		return fmt.Errorf("command %q is not registered", fullID)
	}
	return h(spec)
}

// Count returns the number of currently registered commands.
func (r *CommandRegistry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.cmds)
}

// ListForPlugin returns all active command specs registered by pluginID, sorted by ID.
func (r *CommandRegistry) ListForPlugin(pluginID string) []CommandSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []CommandSpec
	for _, c := range r.cmds {
		if c.PluginID == pluginID {
			out = append(out, c.Spec)
		}
	}
	slices.SortFunc(out, func(a, b CommandSpec) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// PersistedPlugin records user lifecycle choices across app restarts.
type PersistedPlugin struct {
	Enabled  bool `json:"enabled"`
	Pinned   bool `json:"pinned"`
	Unloaded bool `json:"unloaded,omitempty"`
}

// PersistedState is written to doro/plugins.json alongside layout.json.
type PersistedState struct {
	Version int                        `json:"version"`
	Plugins map[string]PersistedPlugin `json:"plugins"`
}

// StateKey returns a stable identity scoped to the plugin's origin and normalized package root,
// preventing plugins with the same name in different workspaces from inheriting each other's state.
func StateKey(p *Plugin) string {
	if p == nil {
		return ""
	}
	if p.Bundled {
		return "bundled::" + p.ID
	}
	if p.RootDir != "" {
		return "dir::" + filepath.ToSlash(filepath.Clean(p.RootDir)) + "::" + p.ID
	}
	return "src::" + p.Source + "::" + p.ID
}

// LoadState reads persisted plugin lifecycle state. Missing or corrupt files return empty defaults.
func LoadState(path string) PersistedState {
	empty := PersistedState{Version: 2, Plugins: map[string]PersistedPlugin{}}
	if path == "" {
		return empty
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return empty
	}
	var st PersistedState
	if err := json.Unmarshal(data, &st); err != nil || st.Plugins == nil {
		return empty
	}
	if st.Version == 0 {
		st.Version = 1
	}
	return st
}

// SaveState atomically persists plugin lifecycle state.
func SaveState(path string, st PersistedState) error {
	if path == "" {
		return nil
	}
	if st.Version < 2 {
		st.Version = 2
	}
	if st.Plugins == nil {
		st.Plugins = map[string]PersistedPlugin{}
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".plugins-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	err = enc.Encode(st)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp, path)
}

// MergeSaveState reads the latest persisted state from disk under a cross-process lockfile,
// applies only delta updates produced by the current instance, and atomically writes the
// merged result so concurrent desktop instances do not overwrite each other's choices.
func MergeSaveState(path string, delta map[string]PersistedPlugin) error {
	if path == "" || len(delta) == 0 {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	unlock, err := acquireStateLock(filepath.Join(dir, ".plugins.lock"))
	if err != nil {
		return err
	}
	defer unlock()

	cur := LoadState(path)
	if cur.Plugins == nil {
		cur.Plugins = map[string]PersistedPlugin{}
	}
	// Preserve legacy v1 bundled sample choice when upgrading state version to v2.
	if cur.Version <= 1 {
		for k, v := range cur.Plugins {
			if !strings.Contains(k, "::") {
				bundledKey := "bundled::" + k
				if _, exists := cur.Plugins[bundledKey]; !exists {
					cur.Plugins[bundledKey] = v
				}
			}
		}
	}
	cur.Version = 2
	for k, v := range delta {
		cur.Plugins[k] = v
	}
	return SaveState(path, cur)
}

func acquireStateLock(lockPath string) (func(), error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > 10*time.Second {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out acquiring state lock %s", lockPath)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// HostHooks connects Manager lifecycle operations to the desktop shell without importing GUI packages.
type HostHooks struct {
	// RegisterView pins a declarative view into the desktop navigation bar and returns an idempotent teardown callback.
	RegisterView func(plugin *Plugin, view ViewSpec) (remove func(), err error)
	// ClosePluginViews closes any active right-sidebar view and clears cached UI view state belonging to pluginID.
	ClosePluginViews func(pluginID string)
	// DispatchCommand executes a whitelisted host action for an enabled plugin command.
	DispatchCommand func(plugin *Plugin, cmd CommandSpec) error
}

// ManagedPlugin pairs a discovered Plugin with its live runtime lifecycle state.
type ManagedPlugin struct {
	Plugin      *Plugin
	Enabled     bool
	Pinned      bool
	Unloaded    bool
	fingerprint string
}

// Manager coordinates discovery, enable/disable, pin/unpin, unload, command registration,
// and restart-safe state persistence.
type Manager struct {
	statePath string
	hooks     HostHooks
	commands  *CommandRegistry

	order    []string
	entries  map[string]*ManagedPlugin
	invalid  []*Plugin
	removers map[string][]func() // pluginID -> active panel/view removers
	state    PersistedState
	dirty    map[string]PersistedPlugin // unsaved mutations owned by this instance
}

// NewManager creates a Manager, reconciles discovered plugins against persisted state,
// and activates enabled/pinned plugins idempotently.
func NewManager(statePath string, res DiscoveryResult, hooks HostHooks) *Manager {
	m := &Manager{
		statePath: statePath,
		hooks:     hooks,
		commands:  NewCommandRegistry(),
		entries:   map[string]*ManagedPlugin{},
		removers:  map[string][]func(){},
		state:     LoadState(statePath),
		dirty:     map[string]PersistedPlugin{},
	}
	m.Reconcile(res)
	return m
}

// Commands exposes the host command registry for inspection and command execution.
func (m *Manager) Commands() *CommandRegistry {
	return m.commands
}

func manifestFingerprint(p *Plugin) string {
	data, _ := json.Marshal(struct {
		Source   string
		RootDir  string
		Manifest Manifest
	}{p.Source, p.RootDir, p.Manifest})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (m *Manager) lookupSaved(p *Plugin) (PersistedPlugin, bool) {
	if m.state.Plugins == nil {
		return PersistedPlugin{}, false
	}
	if saved, ok := m.state.Plugins[StateKey(p)]; ok {
		return saved, true
	}
	// Conservative migration for v1 records: only honor legacy bare ID for the bundled sample.
	if m.state.Version <= 1 && p.Bundled {
		if saved, ok := m.state.Plugins[p.ID]; ok {
			return saved, true
		}
	}
	return PersistedPlugin{}, false
}

// Reconcile merges discovered plugins with persisted state without duplicating registrations.
// Plugins removed from disk or failing validation on rescan are torn down cleanly; modified
// enabled plugins refresh their registered commands and sidebar views.
func (m *Manager) Reconcile(res DiscoveryResult) {
	m.invalid = nil
	discovered := make(map[string]*Plugin)
	var discoveredOrder []string

	for _, p := range res.Plugins {
		if p == nil {
			continue
		}
		if !p.Valid || p.ID == "" {
			m.invalid = append(m.invalid, p)
			continue
		}
		if _, dup := discovered[p.ID]; dup {
			continue
		}
		discovered[p.ID] = p
		discoveredOrder = append(discoveredOrder, p.ID)
	}

	// 1. Tear down and remove any previously loaded plugin that vanished or became invalid.
	keptOrder := make([]string, 0, len(m.order))
	for _, id := range m.order {
		if _, stillValid := discovered[id]; !stillValid {
			m.teardownRuntime(id)
			delete(m.entries, id)
			continue
		}
		keptOrder = append(keptOrder, id)
	}
	m.order = keptOrder

	// 2. Refresh modified plugins or register newly discovered ones.
	for _, id := range discoveredOrder {
		p := discovered[id]
		fp := manifestFingerprint(p)

		if existing, ok := m.entries[id]; ok {
			if StateKey(existing.Plugin) != StateKey(p) {
				// Different plugin root/origin with the same ID: tear down old entry
				// and restore persisted state scoped to the new plugin identity.
				m.teardownRuntime(id)
				saved, hasSaved := m.lookupSaved(p)
				existing.Plugin = p
				existing.fingerprint = fp
				existing.Enabled = false
				existing.Pinned = hasSaved && saved.Pinned && !saved.Unloaded && p.HasSidebarViews()
				existing.Unloaded = hasSaved && saved.Unloaded
				wantEnabled := p.Bundled
				if hasSaved {
					wantEnabled = saved.Enabled && !saved.Unloaded
				}
				if wantEnabled {
					_ = m.activateRuntime(existing, existing.Pinned)
				}
				continue
			}
			if existing.fingerprint == fp {
				existing.Plugin = p
				continue
			}
			wasEnabled := existing.Enabled
			wasPinned := existing.Pinned
			m.teardownRuntime(id)
			existing.Plugin = p
			existing.fingerprint = fp
			existing.Enabled = false
			if !p.HasSidebarViews() {
				existing.Pinned = false
			}
			if wasEnabled {
				if err := m.activateRuntime(existing, wasPinned && p.HasSidebarViews()); err != nil {
					existing.Enabled = false
					existing.Pinned = false
				}
			}
			continue
		}

		saved, hasSaved := m.lookupSaved(p)
		entry := &ManagedPlugin{Plugin: p, fingerprint: fp}
		if hasSaved {
			entry.Unloaded = saved.Unloaded
			entry.Pinned = saved.Pinned && !saved.Unloaded && p.HasSidebarViews()
		}
		m.entries[id] = entry
		m.order = append(m.order, id)

		// Default: bundled local sample starts enabled (unpinned) on first launch;
		// persisted state overrides this on subsequent restarts without writing back to disk.
		wantEnabled := p.Bundled
		if hasSaved {
			wantEnabled = saved.Enabled && !saved.Unloaded
		}
		if wantEnabled {
			_ = m.activateRuntime(entry, entry.Pinned)
		}
	}
}

// Managed returns all valid discovered plugins (including disabled or unloaded ones) in stable order.
func (m *Manager) Managed() []*ManagedPlugin {
	out := make([]*ManagedPlugin, 0, len(m.order))
	for _, id := range m.order {
		if e := m.entries[id]; e != nil {
			out = append(out, e)
		}
	}
	return out
}

// Invalid returns all discovered plugins that failed validation so the UI can display isolated diagnostics.
func (m *Manager) Invalid() []*Plugin {
	return slices.Clone(m.invalid)
}

// Lookup returns a managed valid plugin by ID.
func (m *Manager) Lookup(id string) *ManagedPlugin {
	return m.entries[id]
}

// Enable activates a plugin and registers its declarative commands idempotently.
func (m *Manager) Enable(id string) error {
	e := m.entries[id]
	if e == nil || !e.Plugin.Valid {
		return fmt.Errorf("plugin %q is not available", id)
	}
	wasUnloaded := e.Unloaded
	if e.Unloaded {
		e.Unloaded = false
	}
	if e.Enabled {
		if wasUnloaded {
			return m.persist(e)
		}
		return nil
	}
	if err := m.activateRuntime(e, e.Pinned && e.Plugin.HasSidebarViews()); err != nil {
		return err
	}
	return m.persist(e)
}

// Disable tears down a plugin's commands, callbacks, and pinned sidebar panels cleanly.
func (m *Manager) Disable(id string) error {
	e := m.entries[id]
	if e == nil {
		return fmt.Errorf("plugin %q not found", id)
	}
	m.teardownRuntime(id)
	e.Enabled = false
	return m.persist(e)
}

// Pin registers the plugin's declarative sidebar views in the host navigation bar.
func (m *Manager) Pin(id string) error {
	e := m.entries[id]
	if e == nil || !e.Plugin.Valid {
		return fmt.Errorf("plugin %q is not available", id)
	}
	if !e.Enabled {
		return fmt.Errorf("plugin %q must be enabled before pinning", id)
	}
	if !e.Plugin.HasSidebarViews() {
		return fmt.Errorf("plugin %q declares no sidebar views", id)
	}
	if len(m.removers[id]) > 0 {
		e.Pinned = true
		return m.persist(e)
	}
	if err := m.registerViews(e); err != nil {
		return err
	}
	e.Pinned = true
	return m.persist(e)
}

// Unpin removes the plugin's navigation bar entries while keeping the plugin enabled.
func (m *Manager) Unpin(id string) error {
	e := m.entries[id]
	if e == nil {
		return fmt.Errorf("plugin %q not found", id)
	}
	m.removeViews(id)
	e.Pinned = false
	return m.persist(e)
}

// Unload tears down all commands, callbacks, pinned navigation buttons, and open sidebar views,
// and persists the unloaded state so restarting does not re-register the plugin.
func (m *Manager) Unload(id string) error {
	e := m.entries[id]
	if e == nil {
		return fmt.Errorf("plugin %q not found", id)
	}
	m.teardownRuntime(id)
	e.Enabled = false
	e.Pinned = false
	e.Unloaded = true
	return m.persist(e)
}

// ActiveCallbackCount returns the number of live panel removers registered for pluginID.
func (m *Manager) ActiveCallbackCount(pluginID string) int {
	return len(m.removers[pluginID])
}

// Close tears down all active runtime registrations and flushes any pending unsaved mutations.
func (m *Manager) Close() error {
	for _, id := range m.order {
		m.teardownRuntime(id)
	}
	if len(m.dirty) == 0 {
		return nil
	}
	err := MergeSaveState(m.statePath, m.dirty)
	if err == nil {
		clear(m.dirty)
	}
	return err
}

func (m *Manager) activateRuntime(e *ManagedPlugin, pin bool) error {
	if ext := e.Plugin.Manifest.Doro; ext != nil {
		for _, cmd := range ext.Commands {
			spec := cmd
			plugin := e.Plugin
			if err := m.commands.Register(e.Plugin.ID, spec, func(c CommandSpec) error {
				if m.hooks.DispatchCommand == nil {
					return nil
				}
				return m.hooks.DispatchCommand(plugin, c)
			}); err != nil {
				m.commands.UnregisterPlugin(e.Plugin.ID)
				return err
			}
		}
	}
	e.Enabled = true
	if pin && e.Plugin.HasSidebarViews() {
		if err := m.registerViews(e); err != nil {
			m.commands.UnregisterPlugin(e.Plugin.ID)
			e.Enabled = false
			e.Pinned = false
			return err
		}
		e.Pinned = true
	}
	return nil
}

func (m *Manager) registerViews(e *ManagedPlugin) error {
	if m.hooks.RegisterView == nil || e.Plugin.Manifest.Doro == nil {
		return nil
	}
	var added []func()
	for _, v := range e.Plugin.Manifest.Doro.SidebarViews {
		remove, err := m.hooks.RegisterView(e.Plugin, v)
		if err != nil {
			for _, fn := range added {
				fn()
			}
			if m.hooks.ClosePluginViews != nil {
				m.hooks.ClosePluginViews(e.Plugin.ID)
			}
			return err
		}
		if remove != nil {
			added = append(added, remove)
		}
	}
	m.removers[e.Plugin.ID] = append(m.removers[e.Plugin.ID], added...)
	return nil
}

func (m *Manager) removeViews(id string) {
	removers := m.removers[id]
	delete(m.removers, id)
	for _, fn := range removers {
		fn()
	}
}

func (m *Manager) teardownRuntime(id string) {
	m.commands.UnregisterPlugin(id)
	if m.hooks.ClosePluginViews != nil {
		m.hooks.ClosePluginViews(id)
	}
	m.removeViews(id)
}

func (m *Manager) persist(e *ManagedPlugin) error {
	key := StateKey(e.Plugin)
	val := PersistedPlugin{
		Enabled:  e.Enabled,
		Pinned:   e.Pinned,
		Unloaded: e.Unloaded,
	}
	if m.state.Plugins == nil {
		m.state.Plugins = map[string]PersistedPlugin{}
	}
	m.state.Version = 2
	m.state.Plugins[key] = val
	m.dirty[key] = val
	if err := MergeSaveState(m.statePath, m.dirty); err != nil {
		return fmt.Errorf("persist plugin state: %w", err)
	}
	clear(m.dirty)
	return nil
}
