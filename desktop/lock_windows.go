//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"

	"github.com/klarkxy/doro/internal/host"
)

func withWorkspaceLock(path string, fn func() error) error {
	if path == "" {
		return fn()
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	var ol windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol); err != nil {
		return err
	}
	defer func() {
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
	}()
	return fn()
}

type sessionLease struct {
	f    *os.File
	once sync.Once
}

func (l *sessionLease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.f != nil {
			var ol windows.Overlapped
			_ = windows.UnlockFileEx(windows.Handle(l.f.Fd()), 0, 1, 0, &ol)
			_ = l.f.Close()
			l.f = nil
		}
	})
}

func tryAcquireSessionLease(lockDir string, key host.SessionKey) (*sessionLease, error) {
	lockPath := sessionLeasePath(lockDir, key)
	if lockPath == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	var ol windows.Overlapped
	err = windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &ol,
	)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errSessionLocked
		}
		return nil, err
	}
	return &sessionLease{f: f}, nil
}
