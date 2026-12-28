//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"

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

	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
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
			_ = unix.Flock(int(l.f.Fd()), unix.LOCK_UN)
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
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, errSessionLocked
		}
		return nil, err
	}
	return &sessionLease{f: f}, nil
}
