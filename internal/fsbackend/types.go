package fsbackend

import (
	"context"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
)

const (
	// DefaultMaxFileBytes caps readFile/writeFile/appendFile payloads (32 MiB).
	// Exceeding this limit fails closed with CodeEFBIG — never silently truncates.
	DefaultMaxFileBytes int64 = 32 * 1024 * 1024

	// DefaultMaxDirEntries caps readdir / glob entry counts before failing closed
	// with CodeTooManyEntries.
	DefaultMaxDirEntries = 50000

	// DefaultMaxBatchFiles caps per-file baseline snapshots captured during a
	// recursive rm or cp before marking overflow honestly as non-undoable.
	DefaultMaxBatchFiles = 64

	// DefaultMaxBatchBytes caps cumulative snapshot bytes captured during a
	// recursive rm or cp before marking overflow honestly as non-undoable.
	DefaultMaxBatchBytes int64 = 32 * 1024 * 1024
)

// Standard Node.js fs.constants values.
const (
	F_OK = 0
	X_OK = 1
	W_OK = 2
	R_OK = 4

	COPYFILE_EXCL          = 1
	COPYFILE_FICLONE       = 2
	COPYFILE_FICLONE_FORCE = 4
)

// Constants returns a fresh map of standard Node.js fs.constants values.
func Constants() map[string]any {
	return map[string]any{
		"F_OK":                   int64(F_OK),
		"R_OK":                   int64(R_OK),
		"W_OK":                   int64(W_OK),
		"X_OK":                   int64(X_OK),
		"COPYFILE_EXCL":          int64(COPYFILE_EXCL),
		"COPYFILE_FICLONE":       int64(COPYFILE_FICLONE),
		"COPYFILE_FICLONE_FORCE": int64(COPYFILE_FICLONE_FORCE),
		"O_RDONLY":               int64(os.O_RDONLY),
		"O_WRONLY":               int64(os.O_WRONLY),
		"O_RDWR":                 int64(os.O_RDWR),
		"O_CREAT":                int64(os.O_CREATE),
		"O_EXCL":                 int64(os.O_EXCL),
		"O_TRUNC":                int64(os.O_TRUNC),
		"O_APPEND":               int64(os.O_APPEND),
	}
}

// Config configures a governed Backend instance.
type Config struct {
	// FSAccess selects the granted filesystem capability level (FSNone, FSRead, FSReadWrite).
	FSAccess capstate.FSAccess

	// Guard enforces multi-root workspaces, optional confinement, symlink hops,
	// and sensitive-path guardrails. Required when FSAccess != FSNone.
	Guard *pathguard.PathGuard

	// WindowState optionally supplies the per-window mutable CWD, filediff.Tracker,
	// Secrets scrubber, and approval.Engine fallback when context does not carry
	// a bound WindowState.
	WindowState *capstate.WindowState

	// ResolveWindowState optionally resolves a lazy BindWindow context binding
	// (such as hostcap.workspace.activeState) before falling back to WindowState.
	ResolveWindowState func(context.Context) *capstate.WindowState

	// Tracker optionally supplies a standalone filediff.Tracker when WindowState is nil.
	Tracker *filediff.Tracker

	// Approval optionally supplies a fallback approval.Engine when neither ctx
	// nor WindowState provides one.
	Approval *approval.Engine

	// Secrets optionally supplies a fallback SecretScrubber when WindowState is nil.
	Secrets *secrets.SecretScrubber

	// ExtraSecretNames lists additional env var names (e.g. --secret-env) to strip
	// before spawning git for pre-task baseline classification.
	ExtraSecretNames []string

	// MaxFileBytes overrides DefaultMaxFileBytes when > 0.
	MaxFileBytes int64

	// MaxDirEntries overrides DefaultMaxDirEntries when > 0.
	MaxDirEntries int

	// MaxBatchFiles overrides DefaultMaxBatchFiles when > 0.
	MaxBatchFiles int

	// MaxBatchBytes overrides DefaultMaxBatchBytes when > 0.
	MaxBatchBytes int64
}

type pathLockEntry struct {
	mu   sync.Mutex
	refs int
}

// Backend is doro's single governed filesystem execution core for #435.
type Backend struct {
	fsAccess           capstate.FSAccess
	guard              *pathguard.PathGuard
	windowState        *capstate.WindowState
	resolveWindowState func(context.Context) *capstate.WindowState
	tracker            *filediff.Tracker
	approval           *approval.Engine
	secrets            *secrets.SecretScrubber
	extraSecretNames   []string

	maxFileBytes  int64
	maxDirEntries int
	maxBatchFiles int
	maxBatchBytes int64

	pathLocksMu sync.Mutex
	pathLocks   map[string]*pathLockEntry
}

// Stats mirrors Node.js fs.Stats with all 7 standard file-type predicates.
type Stats struct {
	Size        int64   `json:"size"`
	Mode        uint32  `json:"mode"`
	AtimeMs     float64 `json:"atimeMs"`
	MtimeMs     float64 `json:"mtimeMs"`
	CtimeMs     float64 `json:"ctimeMs"`
	BirthtimeMs float64 `json:"birthtimeMs"`

	file      bool
	dir       bool
	symlink   bool
	blockDev  bool
	charDev   bool
	fifo      bool
	socket    bool
	mtimeTime time.Time
}

func posixFileMode(m fs.FileMode) uint32 {
	out := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		out |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		out |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		out |= 0o1000
	}
	switch {
	case m.IsRegular():
		out |= 0o100000 // S_IFREG
	case m.IsDir():
		out |= 0o040000 // S_IFDIR
	case m&fs.ModeSymlink != 0:
		out |= 0o120000 // S_IFLNK
	case m&fs.ModeNamedPipe != 0:
		out |= 0o010000 // S_IFIFO
	case m&fs.ModeSocket != 0:
		out |= 0o140000 // S_IFSOCK
	case m&fs.ModeCharDevice != 0:
		out |= 0o020000 // S_IFCHR
	case m&fs.ModeDevice != 0:
		out |= 0o060000 // S_IFBLK
	}
	return out
}

func statsFromFileInfo(info fs.FileInfo) Stats {
	m := info.Mode()
	atime, mtime, ctime, birthtime := extractFileTimes(info)
	toMs := func(t time.Time) float64 {
		return float64(t.UTC().UnixNano()) / 1e6
	}
	isChar := m&fs.ModeCharDevice != 0
	isDev := m&fs.ModeDevice != 0
	isBlock := isDev && !isChar
	return Stats{
		Size:        info.Size(),
		Mode:        posixFileMode(m),
		AtimeMs:     toMs(atime),
		MtimeMs:     toMs(mtime),
		CtimeMs:     toMs(ctime),
		BirthtimeMs: toMs(birthtime),
		file:        m.IsRegular(),
		dir:         m.IsDir(),
		symlink:     m&fs.ModeSymlink != 0,
		blockDev:    isBlock,
		charDev:     isChar,
		fifo:        m&fs.ModeNamedPipe != 0,
		socket:      m&fs.ModeSocket != 0,
		mtimeTime:   mtime,
	}
}

func (s Stats) IsFile() bool            { return s.file }
func (s Stats) IsDirectory() bool       { return s.dir }
func (s Stats) IsSymbolicLink() bool    { return s.symlink }
func (s Stats) IsBlockDevice() bool     { return s.blockDev }
func (s Stats) IsCharacterDevice() bool { return s.charDev }
func (s Stats) IsFIFO() bool            { return s.fifo }
func (s Stats) IsSocket() bool          { return s.socket }

func (s Stats) toWireMap() map[string]any {
	return map[string]any{
		"size":        s.Size,
		"mode":        int64(s.Mode),
		"atimeMs":     s.AtimeMs,
		"mtimeMs":     s.MtimeMs,
		"ctimeMs":     s.CtimeMs,
		"birthtimeMs": s.BirthtimeMs,
		"isFile":      s.file,
		"isDirectory": s.dir,
		"isSymLink":   s.symlink,
		"isBlockDev":  s.blockDev,
		"isCharDev":   s.charDev,
		"isFIFO":      s.fifo,
		"isSocket":    s.socket,
	}
}

// DirEntry mirrors Node.js fs.Dirent with all 7 standard file-type predicates.
type DirEntry struct {
	Name       string `json:"name"`
	ParentPath string `json:"parentPath"`

	file     bool
	dir      bool
	symlink  bool
	blockDev bool
	charDev  bool
	fifo     bool
	socket   bool
}

func dirEntryFromOS(name, parentPath string, d fs.DirEntry) DirEntry {
	t := d.Type()
	isChar := t&fs.ModeCharDevice != 0
	isDev := t&fs.ModeDevice != 0
	isBlock := isDev && !isChar
	return DirEntry{
		Name:       name,
		ParentPath: parentPath,
		file:       t.IsRegular(),
		dir:        d.IsDir(),
		symlink:    t&fs.ModeSymlink != 0,
		blockDev:   isBlock,
		charDev:    isChar,
		fifo:       t&fs.ModeNamedPipe != 0,
		socket:     t&fs.ModeSocket != 0,
	}
}

func (d DirEntry) IsFile() bool            { return d.file }
func (d DirEntry) IsDirectory() bool       { return d.dir }
func (d DirEntry) IsSymbolicLink() bool    { return d.symlink }
func (d DirEntry) IsBlockDevice() bool     { return d.blockDev }
func (d DirEntry) IsCharacterDevice() bool { return d.charDev }
func (d DirEntry) IsFIFO() bool            { return d.fifo }
func (d DirEntry) IsSocket() bool          { return d.socket }

func (d DirEntry) toWireMap() map[string]any {
	return map[string]any{
		"name":        d.Name,
		"parentPath":  d.ParentPath,
		"path":        d.ParentPath,
		"isFile":      d.file,
		"isDirectory": d.dir,
		"isSymLink":   d.symlink,
		"isBlockDev":  d.blockDev,
		"isCharDev":   d.charDev,
		"isFIFO":      d.fifo,
		"isSocket":    d.socket,
	}
}

// ReadFileOptions configures ReadFile / ReadFileSync.
type ReadFileOptions struct {
	// Flag defaults to "r". Only read-only flags ("r", "rs", "sr") are allowed.
	Flag string
}

// WriteFileOptions configures WriteFile / WriteFileSync.
type WriteFileOptions struct {
	// Flag selects write mode: "" / "w" (default overwrite), "wx"/"xw" (exclusive create),
	// "a" (append), "ax"/"xa" (exclusive append).
	Flag string
	// Mode sets file permissions when creating a new file (0 defaults to 0644 when ModeSet is false).
	Mode fs.FileMode
	// ModeSet distinguishes an omitted mode from an explicit permission value (including 0).
	ModeSet bool
	// IsText indicates the caller supplied text (string) rather than raw binary bytes.
	// When true on an existing non-binary text file, existing UTF-8 BOM and CRLF line endings
	// are preserved; when false (raw bytes/Buffer), exact bytes are written untouched.
	IsText bool
}

// AppendFileOptions configures AppendFile / AppendFileSync.
type AppendFileOptions struct {
	// Flag defaults to "a" (also supports "ax"/"xa").
	Flag string
	// Mode sets file permissions when creating a new file (0 defaults to 0644 when ModeSet is false).
	Mode fs.FileMode
	// ModeSet distinguishes an omitted mode from an explicit permission value (including 0).
	ModeSet bool
}

// ReaddirOptions configures Readdir / ReaddirSync.
type ReaddirOptions struct {
	WithFileTypes bool
	Recursive     bool
	MaxEntries    int
}

// StatOptions configures Stat / Lstat.
type StatOptions struct {
	ThrowIfNoEntry *bool
}

// RmOptions configures Rm / RmSync.
type RmOptions struct {
	Force     bool
	Recursive bool
}

// MkdirOptions configures Mkdir / MkdirSync.
type MkdirOptions struct {
	Recursive bool
	Mode      fs.FileMode
	ModeSet   bool
}

// RmdirOptions configures Rmdir / RmdirSync.
type RmdirOptions struct {
	Recursive bool
}

// CpOptions configures Cp / CpSync.
type CpOptions struct {
	Recursive    bool
	Force        *bool // defaults to true per Node.js fs.cp
	ErrorOnExist bool
	Dereference  bool
}

// GlobOptions configures Glob / GlobSync.
type GlobOptions struct {
	CWD        string
	Exclude    []string
	MaxEntries int
}
