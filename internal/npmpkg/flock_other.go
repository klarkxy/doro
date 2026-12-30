//go:build !unix && !windows

package npmpkg

import (
	"context"
	"path/filepath"
	"sync"
)

var (
	fallbackLocksMu sync.Mutex
	fallbackLocks   = make(map[string]chan struct{})
)

type fileLock struct {
	sem      chan struct{}
	released bool
	mu       sync.Mutex
}

func fallbackLockSem(path string) chan struct{} {
	key := filepath.Clean(path)
	fallbackLocksMu.Lock()
	defer fallbackLocksMu.Unlock()
	sem, ok := fallbackLocks[key]
	if !ok {
		sem = make(chan struct{}, 1)
		fallbackLocks[key] = sem
	}
	return sem
}

func acquireFileLock(ctx context.Context, path string) (*fileLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sem := fallbackLockSem(path)
	select {
	case sem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-sem
			return nil, err
		}
		return &fileLock{sem: sem}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *fileLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	if l.released || l.sem == nil {
		l.mu.Unlock()
		return nil
	}
	l.released = true
	sem := l.sem
	l.mu.Unlock()
	<-sem
	return nil
}
