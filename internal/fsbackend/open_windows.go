//go:build windows

package fsbackend

import (
	"errors"
	"io/fs"
	"os"
)

var errNonRegularFile = errors.New("operation not supported on non-regular file")

func openRegularFileNoBlock(absPath string) (*os.File, fs.FileInfo, error) {
	preInfo, err := os.Stat(absPath)
	if err != nil {
		return nil, nil, err
	}
	if preInfo.IsDir() {
		return nil, preInfo, syscallEISDIR()
	}
	if !preInfo.Mode().IsRegular() {
		return nil, preInfo, errNonRegularFile
	}
	f, err := os.Open(absPath)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, info, syscallEISDIR()
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, info, errNonRegularFile
	}
	return f, info, nil
}
