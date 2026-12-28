package cli

import (
	"os"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"golang.org/x/sys/windows"
)

func TestDoctorScopePermissions(t *testing.T) {
	denyWrite := func(path string) {
		name, err := windows.UTF16PtrFromString(path)
		if err != nil {
			t.Fatal(err)
		}
		h, err := windows.CreateFile(name, windows.FILE_LIST_DIRECTORY, windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { windows.CloseHandle(h) })
	}
	root := t.TempDir()
	scope := host.ArchiveScopeDir(root, doctorTestScope().PhysicalNamespace)
	if err := os.Mkdir(scope, 0700); err != nil {
		t.Fatal(err)
	}
	// Deny write sharing only on test directories, without modifying ACLs.
	denyWrite(root)
	checkDoctorStorage(t, root, 0)
	denyWrite(scope)
	checkDoctorStorage(t, root, 1)

	empty := t.TempDir()
	denyWrite(empty)
	checkDoctorStorage(t, empty, 1)
}
