//go:build windows

package filedialog

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"
)

func TestWindowsCOMVtableOffsetsAndConstants(t *testing.T) {
	ptrSize := unsafe.Sizeof(uintptr(0))
	checkOffset := func(name string, off uintptr, wantSlot uintptr) {
		t.Helper()
		if gotSlot := off / ptrSize; gotSlot != wantSlot || off%ptrSize != 0 {
			t.Fatalf("%s vtable slot = %d (off=%d), want slot %d", name, gotSlot, off, wantSlot)
		}
	}

	var fd iFileOpenDialogVtbl
	checkOffset("IUnknown.Release", unsafe.Offsetof(fd.Release), 2)
	checkOffset("IModalWindow.Show", unsafe.Offsetof(fd.Show), 3)
	checkOffset("IFileDialog.SetOptions", unsafe.Offsetof(fd.SetOptions), 9)
	checkOffset("IFileDialog.GetOptions", unsafe.Offsetof(fd.GetOptions), 10)
	checkOffset("IFileDialog.SetFolder", unsafe.Offsetof(fd.SetFolder), 12)
	checkOffset("IFileDialog.GetFolder", unsafe.Offsetof(fd.GetFolder), 13)
	checkOffset("IFileDialog.SetTitle", unsafe.Offsetof(fd.SetTitle), 17)
	checkOffset("IFileDialog.SetOkButtonLabel", unsafe.Offsetof(fd.SetOkButtonLabel), 18)
	checkOffset("IFileDialog.GetResult", unsafe.Offsetof(fd.GetResult), 20)
	checkOffset("IFileOpenDialog.GetResults", unsafe.Offsetof(fd.GetResults), 27)
	checkOffset("IFileOpenDialog.GetSelectedItems", unsafe.Offsetof(fd.GetSelectedItems), 28)

	var si iShellItemVtbl
	checkOffset("IShellItem.Release", unsafe.Offsetof(si.Release), 2)
	checkOffset("IShellItem.GetDisplayName", unsafe.Offsetof(si.GetDisplayName), 5)

	if !isCancelledHR(hrErrorCancelled) {
		t.Fatal("hrErrorCancelled must match isCancelledHR")
	}
	if isCancelledHR(sOK) || !hrFailed(hrErrorCancelled) || hrFailed(sOK) || hrFailed(sFalse) {
		t.Fatal("HRESULT helper mismatch")
	}
}

func TestWindowsSHCreateItemAndConfigureDialogWithoutModal(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "中文项目 folder")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir unicode dir: %v", err)
	}
	// Run on a dedicated locked STA goroutine exactly like PickFolder, without
	// invoking Show() so this test never blocks on a visible modal window.
	errCh := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		errCh <- func() error {
			cleanup, err := coInitializeSTA()
			if err != nil {
				return err
			}
			defer cleanup()

			// 1. Verify SHCreateItemFromParsingName + IShellItem.GetDisplayName round-trip
			// including non-ASCII (CJK) and spaces.
			item, err := shCreateItemFromParsingName(dir)
			if err != nil {
				return err
			}
			gotDir, err := item.GetDisplayName(sigdnFileSysPath)
			item.Release()
			if err != nil {
				return err
			}
			if !sameWindowsPath(gotDir, dir) {
				return fmt.Errorf("SHCreateItemFromParsingName round-trip = %q, want %q", gotDir, dir)
			}

			// 2. Verify real COM IFileOpenDialog creation, option flags, title, label, and SetFolder/GetFolder.
			dlg, err := coCreateFileOpenDialog()
			if err != nil {
				return err
			}
			defer dlg.Release()

			if err := configureFolderDialog(dlg, Options{
				Title:         "选择 Doro 项目目录",
				InitialDir:    dir,
				OkButtonLabel: "选择文件夹",
			}); err != nil {
				return err
			}

			opts, hr := dlg.GetOptions()
			if hrFailed(hr) {
				return fmt.Errorf("GetOptions after configure failed: 0x%08x", hr)
			}
			if opts&folderPickerOptions != folderPickerOptions {
				return fmt.Errorf("configured options = 0x%08x, missing required bits 0x%08x", opts, folderPickerOptions)
			}

			folder, hr := dlg.GetFolder()
			if hrFailed(hr) || folder == nil {
				return fmt.Errorf("GetFolder failed: hr=0x%08x item=%v", hr, folder)
			}
			defer folder.Release()

			dlgDir, err := folder.GetDisplayName(sigdnFileSysPath)
			if err != nil {
				return err
			}
			if !sameWindowsPath(dlgDir, dir) {
				return fmt.Errorf("dialog GetFolder = %q, want %q", dlgDir, dir)
			}
			return nil
		}()
	}()

	if err := <-errCh; err != nil {
		t.Fatalf("Windows COM folder dialog verification failed: %v", err)
	}
}

// sameWindowsPath compares two Windows filesystem paths while tolerating 8.3
// short-name vs. long-name differences (for example, RUNNER~1 vs. runneradmin
// under GitHub Actions %TEMP%).
func sameWindowsPath(got, want string) bool {
	if strings.EqualFold(filepath.Clean(got), filepath.Clean(want)) {
		return true
	}
	gotEval, err1 := filepath.EvalSymlinks(got)
	wantEval, err2 := filepath.EvalSymlinks(want)
	if err1 == nil && err2 == nil && strings.EqualFold(filepath.Clean(gotEval), filepath.Clean(wantEval)) {
		return true
	}
	gotInfo, err1 := os.Stat(got)
	wantInfo, err2 := os.Stat(want)
	return err1 == nil && err2 == nil && os.SameFile(gotInfo, wantInfo)
}
