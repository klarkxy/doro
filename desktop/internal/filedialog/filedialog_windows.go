//go:build windows

package filedialog

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

const (
	coinitApartmentThreaded = 0x2
	coinitDisableOLE1DDE    = 0x4
	clsctxInprocServer      = 0x1

	sOK              uint32 = 0x00000000
	sFalse           uint32 = 0x00000001
	rpcEChangedMode  uint32 = 0x80010106
	hrErrorCancelled uint32 = 0x800704C7 // HRESULT_FROM_WIN32(ERROR_CANCELLED)

	fosNoChangeDir      uint32 = 0x00000008
	fosPickFolders      uint32 = 0x00000020
	fosForceFileSystem  uint32 = 0x00000040
	fosPathMustExist    uint32 = 0x00000800
	folderPickerOptions uint32 = fosPickFolders | fosForceFileSystem | fosPathMustExist | fosNoChangeDir

	sigdnFileSysPath uint32 = 0x80058000
)

type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	// CLSID_FileOpenDialog = {DC1C5A9C-E88A-4DDE-A5A1-60F82A20AEF7}
	clsidFileOpenDialog = guid{
		Data1: 0xDC1C5A9C,
		Data2: 0xE88A,
		Data3: 0x4DDE,
		Data4: [8]byte{0xA5, 0xA1, 0x60, 0xF8, 0x2A, 0x20, 0xAE, 0xF7},
	}

	// IID_IFileOpenDialog = {D57C7288-D4AD-4768-BE02-9D969532D960}
	iidIFileOpenDialog = guid{
		Data1: 0xD57C7288,
		Data2: 0xD4AD,
		Data3: 0x4768,
		Data4: [8]byte{0xBE, 0x02, 0x9D, 0x96, 0x95, 0x32, 0xD9, 0x60},
	}

	// IID_IShellItem = {43826D1E-E718-42EE-BC55-A1E261C37BFE}
	iidIShellItem = guid{
		Data1: 0x43826D1E,
		Data2: 0xE718,
		Data3: 0x42EE,
		Data4: [8]byte{0xBC, 0x55, 0xA1, 0xE2, 0x61, 0xC3, 0x7B, 0xFE},
	}

	ole32DLL                      = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx            = ole32DLL.NewProc("CoInitializeEx")
	procCoUninitialize            = ole32DLL.NewProc("CoUninitialize")
	procCoCreateInstance          = ole32DLL.NewProc("CoCreateInstance")
	procCoTaskMemFree             = ole32DLL.NewProc("CoTaskMemFree")
	shell32DLL                    = syscall.NewLazyDLL("shell32.dll")
	procSHCreateItemFromParsingNm = shell32DLL.NewProc("SHCreateItemFromParsingName")
)

// iFileOpenDialogVtbl matches the exact COM vtable layout of
// IUnknown -> IModalWindow -> IFileDialog -> IFileOpenDialog from ShObjIdl_core.h.
type iFileOpenDialogVtbl struct {
	// IUnknown (0..2)
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
	// IModalWindow (3)
	Show uintptr
	// IFileDialog (4..26)
	SetFileTypes        uintptr
	SetFileTypeIndex    uintptr
	GetFileTypeIndex    uintptr
	Advise              uintptr
	Unadvise            uintptr
	SetOptions          uintptr
	GetOptions          uintptr
	SetDefaultFolder    uintptr
	SetFolder           uintptr
	GetFolder           uintptr
	GetCurrentSelection uintptr
	SetFileName         uintptr
	GetFileName         uintptr
	SetTitle            uintptr
	SetOkButtonLabel    uintptr
	SetFileNameLabel    uintptr
	GetResult           uintptr
	AddPlace            uintptr
	SetDefaultExtension uintptr
	Close               uintptr
	SetClientGuid       uintptr
	ClearClientData     uintptr
	SetFilter           uintptr
	// IFileOpenDialog (27..28)
	GetResults       uintptr
	GetSelectedItems uintptr
}

type iFileOpenDialog struct {
	vtbl *iFileOpenDialogVtbl
}

func (d *iFileOpenDialog) Release() uint32 {
	if d == nil {
		return 0
	}
	ret, _, _ := syscall.SyscallN(d.vtbl.Release, uintptr(unsafe.Pointer(d)))
	return uint32(ret)
}

func (d *iFileOpenDialog) Show(ownerHWND uintptr) uint32 {
	ret, _, _ := syscall.SyscallN(d.vtbl.Show, uintptr(unsafe.Pointer(d)), ownerHWND)
	return uint32(ret)
}

func (d *iFileOpenDialog) GetOptions() (uint32, uint32) {
	var flags uint32
	ret, _, _ := syscall.SyscallN(
		d.vtbl.GetOptions,
		uintptr(unsafe.Pointer(d)),
		uintptr(unsafe.Pointer(&flags)),
	)
	return flags, uint32(ret)
}

func (d *iFileOpenDialog) SetOptions(flags uint32) uint32 {
	ret, _, _ := syscall.SyscallN(d.vtbl.SetOptions, uintptr(unsafe.Pointer(d)), uintptr(flags))
	return uint32(ret)
}

func (d *iFileOpenDialog) SetFolder(item *iShellItem) uint32 {
	ret, _, _ := syscall.SyscallN(
		d.vtbl.SetFolder,
		uintptr(unsafe.Pointer(d)),
		uintptr(unsafe.Pointer(item)),
	)
	return uint32(ret)
}

func (d *iFileOpenDialog) GetFolder() (*iShellItem, uint32) {
	var item *iShellItem
	ret, _, _ := syscall.SyscallN(
		d.vtbl.GetFolder,
		uintptr(unsafe.Pointer(d)),
		uintptr(unsafe.Pointer(&item)),
	)
	return item, uint32(ret)
}

func (d *iFileOpenDialog) SetTitle(title string) error {
	ptr, err := syscall.UTF16PtrFromString(title)
	if err != nil {
		return err
	}
	hr, _, _ := syscall.SyscallN(
		d.vtbl.SetTitle,
		uintptr(unsafe.Pointer(d)),
		uintptr(unsafe.Pointer(ptr)),
	)
	runtime.KeepAlive(ptr)
	if hrFailed(uint32(hr)) {
		return fmt.Errorf("filedialog: IFileDialog.SetTitle failed: 0x%08x", uint32(hr))
	}
	return nil
}

func (d *iFileOpenDialog) SetOkButtonLabel(label string) error {
	ptr, err := syscall.UTF16PtrFromString(label)
	if err != nil {
		return err
	}
	hr, _, _ := syscall.SyscallN(
		d.vtbl.SetOkButtonLabel,
		uintptr(unsafe.Pointer(d)),
		uintptr(unsafe.Pointer(ptr)),
	)
	runtime.KeepAlive(ptr)
	if hrFailed(uint32(hr)) {
		return fmt.Errorf("filedialog: IFileDialog.SetOkButtonLabel failed: 0x%08x", uint32(hr))
	}
	return nil
}

func (d *iFileOpenDialog) GetResult() (*iShellItem, uint32) {
	var item *iShellItem
	ret, _, _ := syscall.SyscallN(
		d.vtbl.GetResult,
		uintptr(unsafe.Pointer(d)),
		uintptr(unsafe.Pointer(&item)),
	)
	return item, uint32(ret)
}

// iShellItemVtbl matches the exact COM vtable layout of IUnknown -> IShellItem.
type iShellItemVtbl struct {
	// IUnknown (0..2)
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
	// IShellItem (3..7)
	BindToHandler  uintptr
	GetParent      uintptr
	GetDisplayName uintptr
	GetAttributes  uintptr
	Compare        uintptr
}

type iShellItem struct {
	vtbl *iShellItemVtbl
}

func (s *iShellItem) Release() uint32 {
	if s == nil {
		return 0
	}
	ret, _, _ := syscall.SyscallN(s.vtbl.Release, uintptr(unsafe.Pointer(s)))
	return uint32(ret)
}

func (s *iShellItem) GetDisplayName(sigdn uint32) (string, error) {
	if s == nil {
		return "", fmt.Errorf("filedialog: nil IShellItem")
	}
	var raw *uint16
	hr, _, _ := syscall.SyscallN(
		s.vtbl.GetDisplayName,
		uintptr(unsafe.Pointer(s)),
		uintptr(sigdn),
		uintptr(unsafe.Pointer(&raw)),
	)
	if hrFailed(uint32(hr)) {
		return "", fmt.Errorf("filedialog: IShellItem.GetDisplayName failed: 0x%08x", uint32(hr))
	}
	if raw == nil {
		return "", nil
	}
	defer coTaskMemFree(unsafe.Pointer(raw))
	return utf16PtrToString(raw), nil
}

func hrFailed(hr uint32) bool {
	return hr&0x80000000 != 0
}

func isCancelledHR(hr uint32) bool {
	return hr == hrErrorCancelled
}

func coInitializeSTA() (cleanup func(), err error) {
	if err := procCoInitializeEx.Find(); err != nil {
		return nil, fmt.Errorf("filedialog: load ole32 CoInitializeEx: %w", err)
	}
	if err := procCoUninitialize.Find(); err != nil {
		return nil, fmt.Errorf("filedialog: load ole32 CoUninitialize: %w", err)
	}
	hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded|coinitDisableOLE1DDE)
	code := uint32(hr)
	switch code {
	case sOK, sFalse:
		return func() {
			_, _, _ = procCoUninitialize.Call()
		}, nil
	case rpcEChangedMode:
		return nil, fmt.Errorf("filedialog: COM apartment conflict (RPC_E_CHANGED_MODE)")
	default:
		return nil, fmt.Errorf("filedialog: CoInitializeEx failed: 0x%08x", code)
	}
}

func coTaskMemFree(ptr unsafe.Pointer) {
	if ptr == nil {
		return
	}
	if procCoTaskMemFree.Find() == nil {
		_, _, _ = procCoTaskMemFree.Call(uintptr(ptr))
	}
}

func coCreateFileOpenDialog() (*iFileOpenDialog, error) {
	if err := procCoCreateInstance.Find(); err != nil {
		return nil, fmt.Errorf("filedialog: load ole32 CoCreateInstance: %w", err)
	}
	var dlg *iFileOpenDialog
	clsid := clsidFileOpenDialog
	iid := iidIFileOpenDialog
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsid)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iid)),
		uintptr(unsafe.Pointer(&dlg)),
	)
	runtime.KeepAlive(&clsid)
	runtime.KeepAlive(&iid)
	if hrFailed(uint32(hr)) || dlg == nil {
		return nil, fmt.Errorf("filedialog: CoCreateInstance(FileOpenDialog) failed: 0x%08x", uint32(hr))
	}
	return dlg, nil
}

func shCreateItemFromParsingName(path string) (*iShellItem, error) {
	if err := procSHCreateItemFromParsingNm.Find(); err != nil {
		return nil, fmt.Errorf("filedialog: load shell32 SHCreateItemFromParsingName: %w", err)
	}
	ptr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	var item *iShellItem
	iid := iidIShellItem
	hr, _, _ := procSHCreateItemFromParsingNm.Call(
		uintptr(unsafe.Pointer(ptr)),
		0,
		uintptr(unsafe.Pointer(&iid)),
		uintptr(unsafe.Pointer(&item)),
	)
	runtime.KeepAlive(ptr)
	runtime.KeepAlive(&iid)
	if hrFailed(uint32(hr)) || item == nil {
		return nil, fmt.Errorf("filedialog: SHCreateItemFromParsingName failed: 0x%08x", uint32(hr))
	}
	return item, nil
}

func configureFolderDialog(dlg *iFileOpenDialog, opts Options) error {
	existing, hr := dlg.GetOptions()
	if hrFailed(hr) {
		return fmt.Errorf("filedialog: IFileDialog.GetOptions failed: 0x%08x", hr)
	}
	if hr := dlg.SetOptions(existing | folderPickerOptions); hrFailed(hr) {
		return fmt.Errorf("filedialog: IFileDialog.SetOptions failed: 0x%08x", hr)
	}
	if title := strings.TrimSpace(opts.Title); title != "" {
		if err := dlg.SetTitle(title); err != nil {
			return err
		}
	}
	if label := strings.TrimSpace(opts.OkButtonLabel); label != "" {
		if err := dlg.SetOkButtonLabel(label); err != nil {
			return err
		}
	}
	if initial := resolveInitialDir(opts.InitialDir); initial != "" {
		if item, err := shCreateItemFromParsingName(initial); err == nil {
			_ = dlg.SetFolder(item)
			item.Release()
		}
	}
	return nil
}

func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	const maxUTF16Len = 32768
	buf := unsafe.Slice(p, maxUTF16Len)
	n := 0
	for n < len(buf) && buf[n] != 0 {
		n++
	}
	return syscall.UTF16ToString(buf[:n])
}

func platformSupported() bool {
	return true
}

type pickResult struct {
	path      string
	cancelled bool
	err       error
}

func pickFolderPlatform(ctx context.Context, opts Options) (string, bool, error) {
	resCh := make(chan pickResult, 1)

	// Run COM STA initialization and modal IFileOpenDialog.Show on a dedicated
	// locked OS thread. Intentionally omit runtime.UnlockOSThread so Go
	// terminates the OS thread after CoUninitialize, preventing shell extension
	// thread-local state from leaking into the Go scheduler pool.
	go func() {
		runtime.LockOSThread()
		resCh <- pickFolderSTA(opts)
	}()

	select {
	case <-ctx.Done():
		// IFileOpenDialog is COM STA thread-affine, so we do not invoke
		// IFileDialog.Close off-thread here; on Desktop app shutdown the OS
		// reclaims the modal dialog and dedicated STA thread with the process.
		return "", false, ctx.Err()
	case res := <-resCh:
		return res.path, res.cancelled, res.err
	}
}

func pickFolderSTA(opts Options) pickResult {
	cleanup, err := coInitializeSTA()
	if err != nil {
		return pickResult{err: err}
	}
	defer cleanup()

	dlg, err := coCreateFileOpenDialog()
	if err != nil {
		return pickResult{err: err}
	}
	defer dlg.Release()

	if err := configureFolderDialog(dlg, opts); err != nil {
		return pickResult{err: err}
	}

	hr := dlg.Show(opts.OwnerHWND)
	if isCancelledHR(hr) {
		return pickResult{cancelled: true}
	}
	if hrFailed(hr) {
		return pickResult{err: fmt.Errorf("filedialog: IFileOpenDialog.Show failed: 0x%08x", hr)}
	}

	item, hr := dlg.GetResult()
	if hrFailed(hr) || item == nil {
		return pickResult{err: fmt.Errorf("filedialog: IFileDialog.GetResult failed: 0x%08x", hr)}
	}
	defer item.Release()

	selected, err := item.GetDisplayName(sigdnFileSysPath)
	if err != nil {
		return pickResult{err: err}
	}
	return pickResult{path: selected}
}
