//go:build !windows

package filedialog

import "context"

func platformSupported() bool {
	return false
}

func pickFolderPlatform(_ context.Context, _ Options) (string, bool, error) {
	return "", false, ErrUnsupported
}
