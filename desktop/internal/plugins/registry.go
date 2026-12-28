package plugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// LoadState reads persisted plugin lifecycle state. Missing or corrupt files return empty defaults.
func LoadState(path string) PersistedState {
	empty := PersistedState{Version: 1, Plugins: map[string]PersistedPlugin{}}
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
	if st.Version == 0 {
		st.Version = 1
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

// HostHooks connects Manager lifecycle operations to the desktop shell without importing GUI packages.
type HostHooks struct {
	// RegisterView pins a declarative view into the desktop navigation bar and returns an idempotent teardown callback.
	RegisterView func(plugin *Plugin, view ViewSpec) (remove func(), err error)
	// ClosePluginViews closes any currently displayed right-sidebar view belonging to pluginID and restores focus.
	ClosePluginViews func(pluginID string)
	// DispatchCommand executes a whitelisted host action for an enabled plugin command.
	DispatchCommand func(plugin *Plugin, cmd CommandSpec) error
}

// ManagedPlugin pairs a discovered Plugin with its live runtime lifecycle state.
type ManagedPlugin struct {
	Plugin   *Plugin
	Enabled  bool
	Pinned   bool
	Unloaded bool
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
	}
	m.Reconcile(res)
	return m
}

// Commands exposes the host command registry for inspection and command execution.
func (m *Manager) Commands() *CommandRegistry {
	return m.commands
}

// Reconcile merges discovered plugins with persisted state without duplicating registrations.
func (m *Manager) Reconcile(res DiscoveryResult) {
	m.invalid = nil
	for _, p := range res.Plugins {
		if p == nil {
			continue
		}
		if !p.Valid || p.ID == "" {
			m.invalid = append(m.invalid, p)
			continue
		}
		if existing, ok := m.entries[p.ID]; ok {
			existing.Plugin = p
			continue
		}
		saved, hasSaved := m.state.Plugins[p.ID]
		entry := &ManagedPlugin{Plugin: p}
		if hasSaved {
			entry.Unloaded = saved.Unloaded
			entry.Pinned = saved.Pinned && !saved.Unloaded
		}
		m.entries[p.ID] = entry
		m.order = append(m.order, p.ID)

		// Default: bundled local sample starts enabled (unpinned) on first launch;
		// persisted state overrides this on subsequent restarts.
		wantEnabled := p.Bundled
		if hasSaved {
			wantEnabled = saved.Enabled && !saved.Unloaded
		}
		if wantEnabled {
			_ = m.Enable(p.ID)
			if hasSaved && saved.Pinned && p.HasSidebarViews() {
				_ = m.Pin(p.ID)
			}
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
	if e.Unloaded {
		e.Unloaded = false
	}
	if e.Enabled {
		// Idempotent: do not duplicate commands or panels.
		return nil
	}
	if ext := e.Plugin.Manifest.Doro; ext != nil {
		for _, cmd := range ext.Commands {
			spec := cmd
			plugin := e.Plugin
			if err := m.commands.Register(id, spec, func(c CommandSpec) error {
				if m.hooks.DispatchCommand == nil {
					return nil
				}
				return m.hooks.DispatchCommand(plugin, c)
			}); err != nil {
				m.commands.UnregisterPlugin(id)
				return err
			}
		}
	}
	e.Enabled = true
	m.persist(id, e)
	if e.Pinned && e.Plugin.HasSidebarViews() {
		if err := m.registerViews(e); err != nil {
			e.Pinned = false
			m.persist(id, e)
			return err
		}
	}
	return nil
}

// Disable tears down a plugin's commands, callbacks, and pinned sidebar panels cleanly.
func (m *Manager) Disable(id string) error {
	e := m.entries[id]
	if e == nil {
		return fmt.Errorf("plugin %q not found", id)
	}
	m.teardownRuntime(id)
	e.Enabled = false
	m.persist(id, e)
	return nil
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
		m.persist(id, e)
		return nil
	}
	if err := m.registerViews(e); err != nil {
		return err
	}
	e.Pinned = true
	m.persist(id, e)
	return nil
}

// Unpin removes the plugin's navigation bar entries while keeping the plugin enabled.
func (m *Manager) Unpin(id string) error {
	e := m.entries[id]
	if e == nil {
		return fmt.Errorf("plugin %q not found", id)
	}
	m.removeViews(id)
	e.Pinned = false
	m.persist(id, e)
	return nil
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
	m.persist(id, e)
	return nil
}

// ActiveCallbackCount returns the number of live panel removers registered for pluginID.
func (m *Manager) ActiveCallbackCount(pluginID string) int {
	return len(m.removers[pluginID])
}

// Close tears down all active runtime registrations and flushes persisted state.
func (m *Manager) Close() error {
	for _, id := range m.order {
		m.teardownRuntime(id)
	}
	return SaveState(m.statePath, m.state)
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

func (m *Manager) persist(id string, e *ManagedPlugin) {
	if m.state.Plugins == nil {
		m.state.Plugins = map[string]PersistedPlugin{}
	}
	m.state.Plugins[id] = PersistedPlugin{
		Enabled:  e.Enabled,
		Pinned:   e.Pinned,
		Unloaded: e.Unloaded,
	}
	_ = SaveState(m.statePath, m.state)
}
