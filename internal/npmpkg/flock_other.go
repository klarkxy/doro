//go:build !unix && !windows

package npmpkg

import (
	"context"
	"sync"
)

var fallbackLockMu sync.Mutex

type fileLock struct{}

func acquireFileLock(ctx context.Context, _ string) (*fileLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fallbackLockMu.Lock()
	return &fileLock{}, nil
}

func (l *fileLock) Release() error {
	if l == nil {
		return nil
	}
	fallbackLockMu.Unlock()
	return nil
}
