package host

import (
	"context"
	"errors"
	"sync"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

func (m *Manager) createManagedVM(ctx context.Context, spec VMSpec) (*managedVM, error) {
	// This request already owns one named slot. An unpublished VM whose
	// rollback failed still consumes capacity, but can never be reused.
	if !spec.Ephemeral && m.maxHotVMs > 0 {
		var leftover *managedVM
		m.withLock(func() {
			n := len(m.unreleasedVMs)
			if n > 0 && m.hotSlots+n > m.maxHotVMs {
				leftover = m.unreleasedVMs[n-1]
				m.unreleasedVMs[n-1] = nil
				m.unreleasedVMs = m.unreleasedVMs[:n-1]
			}
		})
		if leftover != nil {
			if stopped, err := m.discardUnpublished(leftover); !stopped {
				return nil, err
			}
		}
	}

	factoryCtx, cancelFactory := m.deriveRunContext(ctx)
	defer cancelFactory()

	var (
		boundMu    sync.Mutex
		boundCtxs  []func(context.Context) context.Context
		origBound  = spec.onWindowBound
		boundClose func() error
	)
	spec.onWindowBound = func(ws *hostcap.WindowState, reg mode.ModuleRegistry, bindCtx func(context.Context) context.Context) {
		if bindCtx != nil {
			boundMu.Lock()
			boundCtxs = append(boundCtxs, bindCtx)
			boundMu.Unlock()
		}
		if origBound != nil {
			origBound(ws, reg, bindCtx)
		}
	}
	closeBoundWindows := func() error {
		boundMu.Lock()
		ctxs := boundCtxs
		boundMu.Unlock()
		var errs []error
		for _, bindCtx := range ctxs {
			if err := hostcap.CloseBoundWindow(bindCtx(context.Background())); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	ok := false
	defer func() {
		if !ok {
			_ = closeBoundWindows()
		}
	}()

	raw, err := m.vmFactory(factoryCtx, spec)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, errors.New("VMFactory returned nil VM without error")
	}
	boundMu.Lock()
	hasBound := len(boundCtxs) > 0
	boundMu.Unlock()
	if hasBound {
		boundClose = retryCleanup(closeBoundWindows)
	}
	mv := newManagedVM(raw)
	mv.boundClose = boundClose
	ok = true
	return mv, nil
}

func (m *Manager) recordFailedCloseLocked(vm *managedVM) {
	// The built-in runtime closes once. Its cleanup can be retried
	// independently. A custom VM owns its entire Close protocol.
	retry := vm.closeOnce
	if c, ok := vm.raw.(*cleanupVM); ok && vm.boundClose == nil {
		retry = c.cleanup
	}
	m.pendingCloses = append(m.pendingCloses, retry)
}

// A failed cleanup can outlive the physical VM. Retry cleanup at shutdown,
// but only keep the hot slot if the VM itself is still live. Run outside m.mu.
func (m *Manager) closeForRelease(vm *managedVM) (bool, error) {
	err := vm.closeOnce()
	if err == nil {
		return true, nil
	}
	if !vm.raw.Closed() {
		return false, err
	}
	m.withLock(func() { m.recordFailedCloseLocked(vm) })
	return true, err
}

// Unpublished VMs have no session to hold them for a retry. Keep a failed
// rollback (including a panic) until capacity is needed or shutdown drains
// it. Only the creating operation owns the session and its completion signal.
func (m *Manager) discardUnpublished(vm *managedVM) (stopped bool, err error) {
	defer func() {
		if !stopped {
			m.withLock(func() { m.unreleasedVMs = append(m.unreleasedVMs, vm) })
		}
	}()
	return m.closeForRelease(vm)
}
