package cli

import "golang.org/x/sys/windows"

func doctorDirectoryAccess(path string, want doctorAccess) bool {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	access := uint32(windows.FILE_TRAVERSE)
	switch want {
	case doctorListWorkspace:
		access |= windows.FILE_LIST_DIRECTORY
	case doctorCreateDirectory:
		access |= windows.FILE_APPEND_DATA // FILE_ADD_SUBDIRECTORY on directories
	case doctorCreateFile:
		access |= windows.FILE_WRITE_DATA | windows.FILE_LIST_DIRECTORY
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	h, err := windows.CreateFile(name, access, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return false
	}
	return windows.CloseHandle(h) == nil
}
