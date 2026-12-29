package host

import (
	"context"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

// BindWindow scopes a shared hostcap registry to this VM generation. Both
// foreground HostFuncs and timers see the same state, even across submissions.
func (spec VMSpec) BindWindow(opts *mode.Options) {
	bind := hostcap.BindWindowWithOptions(hostcap.BindWindowOptions{
		CWD:                 spec.CWD,
		Env:                 spec.Env,
		Unset:               spec.UnsetEnv,
		Changed:             spec.onWindowChange,
		ValidateExternalCWD: spec.validateExternalCWD,
	})
	if reg, ok := opts.Modules.(interface{ HostContextInitializer() func(context.Context) }); ok && reg != nil {
		if typedNil, isStatic := reg.(*mode.StaticRegistry); !isStatic || typedNil != nil {
			if init := reg.HostContextInitializer(); init != nil {
				init(bind(context.Background()))
			}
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
	observe func(hostcap.WindowChange)
	pending []hostcap.WindowChange
}

func (m *Manager) newWindowLocked(key SessionKey) *vmWindow {
	w := new(vmWindow)
	w.observe = func(change hostcap.WindowChange) {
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

func (s *logicalSession) applyWindowChangeLocked(change hostcap.WindowChange) {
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
