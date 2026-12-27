package host

import (
	"context"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

// BindWindow scopes a shared preset registry to this VM generation. Both
// foreground HostFuncs and timers see the same state, even across submissions.
func (spec VMSpec) BindWindow(opts *mode.Options) {
	bind := preset.BindWindow(spec.CWD, spec.Env, spec.UnsetEnv, spec.onWindowChange)
	if reg, ok := opts.Modules.(*mode.StaticRegistry); ok && reg != nil {
		if init := reg.HostContextInitializer(); init != nil {
			init(bind(context.Background()))
		}
	}
	if prev := opts.WithHostContext; prev != nil {
		opts.WithHostContext = func(ctx context.Context) context.Context { return bind(prev(ctx)) }
	} else {
		opts.WithHostContext = bind
	}
}

// Each creation attempt has its own identity. A failed wake can retry the
// same generation number. Its callbacks must never reach the retry.
type vmWindow struct {
	observe func(preset.WindowChange)
	pending []preset.WindowChange
}

func (m *Manager) newWindowLocked(key SessionKey) *vmWindow {
	w := new(vmWindow)
	w.observe = func(change preset.WindowChange) {
		m.mu.Lock()
		defer m.mu.Unlock()
		s := m.sessions[key]
		if m.closed || s == nil || s.window != w {
			return
		}
		if s.state == StateHot && s.vm != nil {
			switch s.opKind {
			case opArchiving, opResetting, opClosing:
				// Timers can still run while the VM is retiring. Keep their
				// changes private unless this very window survives Close.
				w.pending = append(w.pending, change)
				return
			}
			// OnWoken may still be running for the published VM.
			s.applyWindowChangeLocked(change)
		} else if s.opKind == opCreatingVM || s.opKind == opResetting {
			w.pending = append(w.pending, change)
		}
	}
	return w
}

// Commit bootstrap mutations in the same critical section as publishing
// the new VM. finishOpLocked discards an unpublished window on failure.
func (s *logicalSession) publishVMLocked(vm *managedVM) {
	s.vm = vm
	s.vmGen++
	s.state = StateHot
	s.applyPendingWindowChangesLocked()
}

func (s *logicalSession) applyPendingWindowChangesLocked() {
	for _, change := range s.window.pending {
		s.applyWindowChangeLocked(change)
	}
	s.window.pending = nil
}

func (s *logicalSession) applyWindowChangeLocked(change preset.WindowChange) {
	if change.InitialCWD != "" || change.Key != "" {
		s.envCaseFold = change.CaseInsensitive
	}
	if change.InitialCWD != "" && s.initialCWD == "" {
		s.initialCWD = change.InitialCWD
		if s.cwd == "" {
			s.cwd = change.InitialCWD
		}
	}
	if change.CWD != "" {
		s.cwd = change.CWD
		return
	}
	key := change.Key
	if key == "" {
		return
	}
	s.clearEnvOverrideLocked(key, change.CaseInsensitive)
	if change.Deleted {
		s.unsetEnv = append(s.unsetEnv, key)
	} else {
		if s.env == nil {
			s.env = make(map[string]string)
		}
		s.env[key] = change.Value
	}
}

func (s *logicalSession) clearEnvOverrideLocked(key string, fold bool) {
	if fold {
		for k := range s.env {
			if strings.EqualFold(k, key) {
				delete(s.env, k)
			}
		}
	} else {
		delete(s.env, key)
	}
	s.unsetEnv = slices.DeleteFunc(s.unsetEnv, func(k string) bool {
		return key == k || (fold && strings.EqualFold(key, k))
	})
}
