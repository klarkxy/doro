package fsbackend

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io/fs"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

const (
	// InternalBridgeModuleName is the private native module name used by
	// RegisterNodeFSModules to connect the JS node:fs / node:fs/promises wrappers
	// to Go's governed Backend without importing moejs.
	InternalBridgeModuleName = "doro/internal/fsbackend"
)

var unsupportedFSPromisesMethods = []string{
	"chmod", "chown", "lchmod", "lchown", "link", "lutimes",
	"mkdtemp", "open", "opendir", "statfs", "symlink", "truncate",
	"utimes", "watch",
}

var unsupportedFSMethods = []string{
	"chmod", "chmodSync", "chown", "chownSync", "close", "closeSync",
	"createReadStream", "createWriteStream",
	"fchmod", "fchmodSync", "fchown", "fchownSync",
	"fdatasync", "fdatasyncSync", "fstat", "fstatSync",
	"fsync", "fsyncSync", "ftruncate", "ftruncateSync",
	"futimes", "futimesSync", "lchmod", "lchmodSync",
	"lchown", "lchownSync", "link", "linkSync",
	"lutimes", "lutimesSync", "mkdtemp", "mkdtempSync",
	"open", "openAsBlob", "openSync", "opendir", "opendirSync",
	"readv", "readvSync", "statfs", "statfsSync",
	"symlink", "symlinkSync", "truncate", "truncateSync",
	"unwatchFile", "utimes", "utimesSync", "watch", "watchFile",
	"writev", "writevSync",
}

// BuildNodeFSPromisesModule constructs a pure mode.HostFunc export map backing
// node:fs/promises. Every method executes asynchronously off the JS event loop
// with per-call CWD capture and passes through Backend's unified safety stack.
func BuildNodeFSPromisesModule(b *Backend) map[string]any {
	exports := map[string]any{
		"constants":  Constants(),
		"readFile":   b.hostFunc("fs.promises.readFile", false, b.jsReadFile(false)),
		"writeFile":  b.hostFunc("fs.promises.writeFile", false, b.jsWriteFile(false)),
		"appendFile": b.hostFunc("fs.promises.appendFile", false, b.jsAppendFile(false)),
		"readdir":    b.hostFunc("fs.promises.readdir", false, b.jsReaddir(false)),
		"stat":       b.hostFunc("fs.promises.stat", false, b.jsStat(false, false)),
		"lstat":      b.hostFunc("fs.promises.lstat", false, b.jsStat(false, true)),
		"realpath":   b.hostFunc("fs.promises.realpath", false, b.jsRealpath(false)),
		"readlink":   b.hostFunc("fs.promises.readlink", false, b.jsReadlink(false)),
		"access":     b.hostFunc("fs.promises.access", false, b.jsAccess(false)),
		"glob":       b.hostFunc("fs.promises.glob", false, b.jsGlob(false)),
		"unlink":     b.hostFunc("fs.promises.unlink", false, b.jsUnlink(false)),
		"rm":         b.hostFunc("fs.promises.rm", false, b.jsRm(false)),
		"mkdir":      b.hostFunc("fs.promises.mkdir", false, b.jsMkdir(false)),
		"rmdir":      b.hostFunc("fs.promises.rmdir", false, b.jsRmdir(false)),
		"rename":     b.hostFunc("fs.promises.rename", false, b.jsRename(false)),
		"copyFile":   b.hostFunc("fs.promises.copyFile", false, b.jsCopyFile(false)),
		"cp":         b.hostFunc("fs.promises.cp", false, b.jsCp(false)),
	}
	for _, name := range unsupportedFSPromisesMethods {
		methodName := name
		exports[methodName] = mode.NewHostFunc(mode.HostFuncOptions{
			Name: "fs.promises." + methodName,
		}, func(_ context.Context, _ []any) (any, error) {
			return nil, encodeWireError(newMethodNotImplementedError("promises." + methodName))
		})
	}
	return exports
}

// BuildNodeFSModule constructs a pure mode.HostFunc export map backing node:fs
// (*Sync methods, promises namespace, constants, loud legacy collision guards
// on read/write, and explicit ERR_METHOD_NOT_IMPLEMENTED stubs).
func BuildNodeFSModule(b *Backend) map[string]any {
	promises := BuildNodeFSPromisesModule(b)
	exports := map[string]any{
		"constants":      Constants(),
		"promises":       promises,
		"readFileSync":   b.hostFunc("fs.readFileSync", true, b.jsReadFile(true)),
		"writeFileSync":  b.hostFunc("fs.writeFileSync", true, b.jsWriteFile(true)),
		"appendFileSync": b.hostFunc("fs.appendFileSync", true, b.jsAppendFile(true)),
		"readdirSync":    b.hostFunc("fs.readdirSync", true, b.jsReaddir(true)),
		"statSync":       b.hostFunc("fs.statSync", true, b.jsStat(true, false)),
		"lstatSync":      b.hostFunc("fs.lstatSync", true, b.jsStat(true, true)),
		"realpathSync":   b.hostFunc("fs.realpathSync", true, b.jsRealpath(true)),
		"readlinkSync":   b.hostFunc("fs.readlinkSync", true, b.jsReadlink(true)),
		"accessSync":     b.hostFunc("fs.accessSync", true, b.jsAccess(true)),
		"existsSync":     b.hostFunc("fs.existsSync", true, b.jsExistsSync()),
		"globSync":       b.hostFunc("fs.globSync", true, b.jsGlob(true)),
		"unlinkSync":     b.hostFunc("fs.unlinkSync", true, b.jsUnlink(true)),
		"rmSync":         b.hostFunc("fs.rmSync", true, b.jsRm(true)),
		"mkdirSync":      b.hostFunc("fs.mkdirSync", true, b.jsMkdir(true)),
		"rmdirSync":      b.hostFunc("fs.rmdirSync", true, b.jsRmdir(true)),
		"renameSync":     b.hostFunc("fs.renameSync", true, b.jsRename(true)),
		"copyFileSync":   b.hostFunc("fs.copyFileSync", true, b.jsCopyFile(true)),
		"cpSync":         b.hostFunc("fs.cpSync", true, b.jsCp(true)),

		// Loud legacy collision guards (#428 / #436): prevent silent misread/miswrite
		// when scripts call legacy doro fs.read(path) or fs.write(path, text) on node:fs!
		"read":      b.collisionGuardFunc("read", `use await fs.promises.readFile(path, "utf8")`),
		"readSync":  b.collisionGuardFunc("readSync", `use fs.readFileSync(path, "utf8")`),
		"write":     b.collisionGuardFunc("write", `use await fs.promises.writeFile(path, data)`),
		"writeSync": b.collisionGuardFunc("writeSync", `use fs.writeFileSync(path, data)`),
	}
	for _, name := range unsupportedFSMethods {
		methodName := name
		exports[methodName] = mode.NewHostFunc(mode.HostFuncOptions{
			Name: "fs." + methodName,
			Sync: true,
		}, func(_ context.Context, _ []any) (any, error) {
			return nil, encodeWireError(newMethodNotImplementedError(methodName))
		})
	}
	return exports
}

// RegisterNodeFSWrappers mounts the JS wrappers for "fs" / "node:fs" and
// "fs/promises" / "node:fs/promises" onto reg without registering the private
// native bridge onto reg (for callers serving InternalBridgeModuleName through
// a hidden overlay). When includeBareFS is false (CompatLegacyFS rollback),
// only "fs/promises" / "node:fs/promises" is registered as a standalone wrapper
// so bare require("fs") continues resolving to the legacy native fs module.
func RegisterNodeFSWrappers(reg *mode.StaticRegistry, includeBareFS bool) error {
	if reg == nil {
		return fmt.Errorf("fsbackend: nil StaticRegistry")
	}
	fsPromisesHelp := &mode.PackageHelp{
		Summary: "governed Node.js async filesystem API (node:fs/promises)",
		Detail: `import fsp from "node:fs/promises" // or require("node:fs/promises")
Read: await fsp.readFile(path, "utf8"?), readdir(path, { withFileTypes?, recursive? }?), stat(path), lstat(path), realpath(path), readlink(path), access(path, mode?), glob(pattern, opts?)
Write (--cap fs): await fsp.writeFile(path, data), appendFile(path, data), mkdir(path, { recursive? }?), rm(path, { recursive?, force? }?), unlink(path), rmdir(path), rename(src, dst), copyFile(src, dst), cp(src, dst, { recursive? }?)
All operations enforce PathGuard, Receipts, Approval, and optimistic concurrency; use session.diff()/session.undo() to inspect or revert edits.`,
	}
	if !includeBareFS {
		if err := reg.RegisterBuiltinSource("fs/promises", []byte(nodeFSPromisesStandaloneWrapperJS)); err != nil {
			return err
		}
		return reg.RegisterSourceWithHelp("/node_modules/fs/promises.js", []byte(nodeFSPromisesStandaloneWrapperJS), fsPromisesHelp)
	}
	if err := reg.RegisterBuiltinSource("fs", []byte(nodeFSWrapperJS)); err != nil {
		return err
	}
	if err := reg.RegisterBuiltinSource("fs/promises", []byte(nodeFSPromisesWrapperJS)); err != nil {
		return err
	}
	const pkgJSON = `{"exports":{".":"./index.js","./index":"./index.js","./index.js":"./index.js","./promises":"./promises.js","./promises.js":"./promises.js"}}`
	if err := reg.RegisterSource("/node_modules/fs/package.json", []byte(pkgJSON)); err != nil {
		return err
	}
	fsHelp := &mode.PackageHelp{
		Summary: "governed Node.js filesystem API (node:fs, node:fs/promises)",
		Detail: `import fs from "node:fs" // or import fsp from "node:fs/promises"
Async: fs.promises.{readFile, writeFile, appendFile, readdir, stat, lstat, realpath, readlink, access, glob, unlink, rm, mkdir, rmdir, rename, copyFile, cp}
Sync: fs.{readFileSync, writeFileSync, appendFileSync, readdirSync, statSync, lstatSync, realpathSync, readlinkSync, accessSync, existsSync, globSync, unlinkSync, rmSync, mkdirSync, rmdirSync, renameSync, copyFileSync, cpSync}
Constants: fs.constants. Prefer node:fs/promises for async code; *Sync fails closed (ERR_DORO_SYNC_APPROVAL_REQUIRED) if interactive approval is needed.`,
	}
	if err := reg.RegisterSourceWithHelp("/node_modules/fs/index.js", []byte(nodeFSWrapperJS), fsHelp); err != nil {
		return err
	}
	if err := reg.RegisterSourceWithHelp("/node_modules/fs/promises.js", []byte(nodeFSPromisesWrapperJS), fsPromisesHelp); err != nil {
		return err
	}
	return nil
}

// privateBridgeOverlay serves reserved internal fsbackend native bridge modules
// privately for the JS wrappers while hiding them from ListNative, ListAvailable,
// and help discovery.
type privateBridgeOverlay struct {
	base      mode.ModuleRegistry
	internals map[string]map[string]any
}

func (o *privateBridgeOverlay) LookupNative(name string) (*mode.NativeModule, bool) {
	if exports, ok := o.internals[name]; ok {
		return &mode.NativeModule{
			Name:    name,
			Exports: exports,
		}, true
	}
	if o.base != nil {
		return o.base.LookupNative(name)
	}
	return nil, false
}

func (o *privateBridgeOverlay) CatalogNativeSource(owner mode.ModuleRegistry, name string) mode.ModuleRegistry {
	if owner != o || IsReservedInternalModule(name) {
		return nil
	}
	if p, ok := o.base.(interface {
		CatalogNativeSource(mode.ModuleRegistry, string) mode.ModuleRegistry
	}); ok {
		return p.CatalogNativeSource(o.base, name)
	}
	return o.base
}

func (o *privateBridgeOverlay) UnwrapModuleSources() mode.ModuleRegistry { return o.base }
func (o *privateBridgeOverlay) UnwrapInMemoryHelp() mode.ModuleRegistry  { return o.base }

func (o *privateBridgeOverlay) LoadSourceWithOrigin(virtualPath string) ([]byte, string, error) {
	return mode.LoadSourceWithOrigin(o.base, virtualPath)
}

func (o *privateBridgeOverlay) LoadSource(virtualPath string) ([]byte, error) {
	if o.base != nil {
		return o.base.LoadSource(virtualPath)
	}
	return nil, mode.ErrModuleNotFound
}

func (o *privateBridgeOverlay) ListNative() []string {
	if o == nil || o.base == nil {
		return nil
	}
	names := slices.DeleteFunc(slices.Clone(o.base.ListNative()), IsReservedInternalModule)
	slices.Sort(names)
	return names
}

func (o *privateBridgeOverlay) ListAvailable() []mode.ModuleInfo {
	if o == nil || o.base == nil {
		return nil
	}
	return slices.DeleteFunc(mode.ModuleCandidates(o.base), func(info mode.ModuleInfo) bool {
		return IsReservedInternalModule(info.Name)
	})
}

// MountNodeFSModules mounts the public node:fs / node:fs/promises JS wrappers
// onto reg and returns a private overlay registry serving InternalBridgeModuleName
// without exposing it in ListAvailable() or ListNative().
func MountNodeFSModules(reg *mode.StaticRegistry, b *Backend) (mode.ModuleRegistry, error) {
	if reg == nil {
		return nil, fmt.Errorf("fsbackend: nil StaticRegistry")
	}
	if b == nil {
		return nil, fmt.Errorf("fsbackend: nil Backend")
	}
	if err := RegisterNodeFSWrappers(reg, true); err != nil {
		return nil, err
	}
	return NewPrivateBridgeOverlay(reg, b, true, false), nil
}

// NewPrivateBridgeOverlay wraps base so reserved internal fsbackend bridges
// (doro/internal/fsbackend, doro/internal/grep, doro/internal/edit) resolve
// privately without appearing in ListNative(), ListAvailable(), or help().
func NewPrivateBridgeOverlay(base mode.ModuleRegistry, b *Backend, includeNodeFS, includeHelpers bool) mode.ModuleRegistry {
	internals := make(map[string]map[string]any, 3)
	if b != nil {
		if includeNodeFS {
			internals[InternalBridgeModuleName] = BuildNodeFSModule(b)
		}
		if includeHelpers {
			if b.fsAccess >= capstate.FSRead {
				internals[InternalGrepBridgeModuleName] = BuildDoroGrepModule(b)
			}
			if b.fsAccess >= capstate.FSReadWrite {
				internals[InternalEditBridgeModuleName] = BuildDoroEditModule(b)
			}
		}
	}
	return &privateBridgeOverlay{
		base:      base,
		internals: internals,
	}
}

// RegisterNodeFSModules mounts the governed internal bridge module plus full
// Node-compatible JS wrapper packages for "fs" and "fs/promises" onto reg
// without importing moejs. Standalone callers that want the internal bridge
// hidden from ListAvailable() should prefer MountNodeFSModules(reg, b) or
// RegisterNodeFSWrappers(reg, true) + NewPrivateBridgeOverlay(...).
func RegisterNodeFSModules(reg *mode.StaticRegistry, b *Backend) error {
	if reg == nil {
		return fmt.Errorf("fsbackend: nil StaticRegistry")
	}
	if b == nil {
		return fmt.Errorf("fsbackend: nil Backend")
	}
	if err := reg.RegisterNative(InternalBridgeModuleName, BuildNodeFSModule(b)); err != nil {
		return err
	}
	return RegisterNodeFSWrappers(reg, true)
}

// NodeFSWrapperSource returns the pure-JS wrapper source implementing node:fs
// over the internal bridge module (for ESM synthetic module wiring in #431).
func NodeFSWrapperSource() string { return nodeFSWrapperJS }

// NodeFSPromisesWrapperSource returns the pure-JS wrapper source implementing
// node:fs/promises over the internal bridge module.
func NodeFSPromisesWrapperSource() string { return nodeFSPromisesWrapperJS }

func (b *Backend) captureCWD(ctx context.Context) context.Context {
	return pathguard.CaptureCWD(b.withActiveCWD(ctx))
}

func (b *Backend) hostFunc(name string, sync bool, fn mode.HostFuncHandler) *mode.HostFunc {
	opts := mode.HostFuncOptions{
		Name: name,
		Sync: sync,
	}
	if !sync {
		opts.CaptureContext = b.captureCWD
	}
	return mode.NewHostFunc(opts, func(ctx context.Context, args []any) (any, error) {
		val, err := fn(ctx, args)
		if err != nil {
			return nil, encodeWireError(err)
		}
		return val, nil
	})
}

func (b *Backend) collisionGuardFunc(method, suggestion string) *mode.HostFunc {
	return mode.NewHostFunc(mode.HostFuncOptions{
		Name: "fs." + method,
		Sync: true,
	}, func(_ context.Context, args []any) (any, error) {
		if len(args) > 0 {
			if _, isStr := args[0].(string); isStr {
				return nil, encodeWireError(newLegacyCollisionError(method, suggestion))
			}
		}
		return nil, encodeWireError(newMethodNotImplementedError(method))
	})
}

func (b *Backend) jsReadFile(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return nil, newFSError(CodeInvalidArgType, "readFile", "", "", "path argument is required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "readFile", "", "", "path must be a string", nil)
		}
		encoding := ""
		opts := ReadFileOptions{}
		if len(args) >= 2 && args[1] != nil {
			switch v := args[1].(type) {
			case string:
				encoding = strings.ToLower(strings.TrimSpace(v))
			case map[string]any:
				if enc, ok := v["encoding"].(string); ok {
					encoding = strings.ToLower(strings.TrimSpace(enc))
				}
				if rawFlag, exists := v["flag"]; exists && rawFlag != nil {
					fl, err := parseJSFileFlag(rawFlag, "r", true, "readFile")
					if err != nil {
						return nil, err
					}
					opts.Flag = fl
				}
			}
		}

		var (
			data []byte
			err  error
		)
		if sync {
			data, err = b.ReadFileSync(ctx, rawPath, opts)
		} else {
			data, err = b.ReadFile(ctx, rawPath, opts)
		}
		if err != nil {
			return nil, err
		}

		switch encoding {
		case "":
			return map[string]any{
				"__doro_bytes": true,
				"base64":       base64.StdEncoding.EncodeToString(data),
			}, nil
		case "utf8", "utf-8":
			return string(data), nil
		case "base64":
			return base64.StdEncoding.EncodeToString(data), nil
		case "hex":
			return hex.EncodeToString(data), nil
		case "latin1", "binary", "ascii":
			var sb strings.Builder
			sb.Grow(len(data))
			for _, bt := range data {
				if encoding == "ascii" {
					bt &= 0x7f
				}
				sb.WriteRune(rune(bt))
			}
			return sb.String(), nil
		default:
			return nil, newFSError(CodeEINVAL, "readFile", b.redactText(ctx, rawPath), "", fmt.Sprintf("unsupported encoding %q", encoding), nil)
		}
	}
}

func (b *Backend) jsWriteFile(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 2 {
			return nil, newFSError(CodeInvalidArgType, "writeFile", "", "", "path and data arguments are required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "writeFile", "", "", "path must be a string", nil)
		}
		data, isText, err := decodeJSWriteData(args[1], args[2:])
		if err != nil {
			return nil, err
		}
		opts := WriteFileOptions{IsText: isText}
		if len(args) >= 3 && args[2] != nil {
			if m, ok := args[2].(map[string]any); ok {
				if rawFlag, exists := m["flag"]; exists && rawFlag != nil {
					fl, err := parseJSFileFlag(rawFlag, "w", false, "writeFile")
					if err != nil {
						return nil, err
					}
					opts.Flag = fl
				}
				if rawMode, exists := m["mode"]; exists && rawMode != nil {
					modeVal, modeSet, err := parseJSFileMode(rawMode, "writeFile")
					if err != nil {
						return nil, err
					}
					opts.Mode = modeVal
					opts.ModeSet = modeSet
				}
			}
		}
		if sync {
			return nil, b.WriteFileSync(ctx, rawPath, data, opts)
		}
		return nil, b.WriteFile(ctx, rawPath, data, opts)
	}
}

func (b *Backend) jsAppendFile(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 2 {
			return nil, newFSError(CodeInvalidArgType, "appendFile", "", "", "path and data arguments are required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "appendFile", "", "", "path must be a string", nil)
		}
		data, _, err := decodeJSWriteData(args[1], args[2:])
		if err != nil {
			return nil, err
		}
		opts := AppendFileOptions{Flag: "a"}
		if len(args) >= 3 && args[2] != nil {
			if m, ok := args[2].(map[string]any); ok {
				if rawFlag, exists := m["flag"]; exists && rawFlag != nil {
					fl, err := parseJSFileFlag(rawFlag, "a", false, "appendFile")
					if err != nil {
						return nil, err
					}
					opts.Flag = fl
				}
				if rawMode, exists := m["mode"]; exists && rawMode != nil {
					modeVal, modeSet, err := parseJSFileMode(rawMode, "appendFile")
					if err != nil {
						return nil, err
					}
					opts.Mode = modeVal
					opts.ModeSet = modeSet
				}
			}
		}
		if sync {
			return nil, b.AppendFileSync(ctx, rawPath, data, opts)
		}
		return nil, b.AppendFile(ctx, rawPath, data, opts)
	}
}

func decodeJSWriteData(raw any, rest []any) ([]byte, bool, error) {
	encoding := "utf8"
	if len(rest) > 0 && rest[0] != nil {
		switch v := rest[0].(type) {
		case string:
			encoding = strings.ToLower(strings.TrimSpace(v))
		case map[string]any:
			if enc, ok := v["encoding"].(string); ok && strings.TrimSpace(enc) != "" {
				encoding = strings.ToLower(strings.TrimSpace(enc))
			}
		}
	}
	switch v := raw.(type) {
	case string:
		switch encoding {
		case "", "utf8", "utf-8":
			return []byte(v), true, nil
		case "base64":
			dec, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return nil, false, newFSError(CodeEINVAL, "writeFile", "", "", "invalid base64 data", err)
			}
			return dec, false, nil
		case "hex":
			dec, err := hex.DecodeString(v)
			if err != nil {
				return nil, false, newFSError(CodeEINVAL, "writeFile", "", "", "invalid hex data", err)
			}
			return dec, false, nil
		case "latin1", "binary", "ascii":
			// Match Node.js single-byte encoding: truncate each UTF-16 code unit
			// (including surrogate pairs for non-BMP characters) to its low 8 bits.
			u16 := utf16.Encode([]rune(v))
			out := make([]byte, len(u16))
			for i, unit := range u16 {
				out[i] = byte(unit)
			}
			return out, false, nil
		default:
			return nil, false, newFSError(CodeEINVAL, "writeFile", "", "", fmt.Sprintf("unsupported encoding %q", encoding), nil)
		}
	case map[string]any:
		if isBytes, _ := v["__doro_bytes"].(bool); isBytes {
			b64, _ := v["base64"].(string)
			dec, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return nil, false, newFSError(CodeEINVAL, "writeFile", "", "", "invalid binary payload", err)
			}
			return dec, false, nil
		}
	}
	return nil, false, newFSError(CodeInvalidArgType, "writeFile", "", "", "data must be a string or Buffer/Uint8Array", nil)
}

func parsePathEncoding(arg any, syscallName string) (string, error) {
	if arg == nil {
		return "utf8", nil
	}
	enc := ""
	switch v := arg.(type) {
	case string:
		enc = strings.ToLower(strings.TrimSpace(v))
	case map[string]any:
		if rawEnc, exists := v["encoding"]; exists && rawEnc != nil {
			s, ok := rawEnc.(string)
			if !ok {
				return "", newFSError(CodeInvalidArgType, syscallName, "", "", "encoding must be a string", nil)
			}
			enc = strings.ToLower(strings.TrimSpace(s))
		}
	default:
		return "", newFSError(CodeInvalidArgType, syscallName, "", "", "options must be a string or object", nil)
	}
	switch enc {
	case "", "utf8", "utf-8":
		return "utf8", nil
	case "buffer", "base64", "hex", "latin1", "binary", "ascii":
		return enc, nil
	default:
		return "", newFSError(CodeEINVAL, syscallName, "", "", fmt.Sprintf("unsupported encoding %q", enc), nil)
	}
}

func encodePathOutput(val, encoding string) any {
	switch encoding {
	case "", "utf8", "utf-8":
		return val
	case "buffer":
		return map[string]any{
			"__doro_bytes": true,
			"base64":       base64.StdEncoding.EncodeToString([]byte(val)),
		}
	case "base64":
		return base64.StdEncoding.EncodeToString([]byte(val))
	case "hex":
		return hex.EncodeToString([]byte(val))
	case "latin1", "binary", "ascii":
		var sb strings.Builder
		sb.Grow(len(val))
		for i := 0; i < len(val); i++ {
			bt := val[i]
			if encoding == "ascii" {
				bt &= 0x7f
			}
			sb.WriteRune(rune(bt))
		}
		return sb.String()
	default:
		return val
	}
}

func (b *Backend) jsReaddir(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return nil, newFSError(CodeInvalidArgType, "readdir", "", "", "path argument is required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "readdir", "", "", "path must be a string", nil)
		}
		var opts ReaddirOptions
		encoding := "utf8"
		if len(args) >= 2 && args[1] != nil {
			var encErr error
			encoding, encErr = parsePathEncoding(args[1], "readdir")
			if encErr != nil {
				return nil, encErr
			}
			if m, ok := args[1].(map[string]any); ok {
				if v, ok := m["withFileTypes"].(bool); ok {
					opts.WithFileTypes = v
				}
				if v, ok := m["recursive"].(bool); ok {
					opts.Recursive = v
				}
			}
		}
		var (
			entries []DirEntry
			err     error
		)
		if sync {
			entries, err = b.ReaddirSync(ctx, rawPath, opts)
		} else {
			entries, err = b.Readdir(ctx, rawPath, opts)
		}
		if err != nil {
			return nil, err
		}
		out := make([]any, 0, len(entries))
		for _, ent := range entries {
			if opts.WithFileTypes {
				wm := ent.toWireMap()
				wm["name"] = encodePathOutput(ent.Name, encoding)
				out = append(out, wm)
			} else {
				out = append(out, encodePathOutput(ent.Name, encoding))
			}
		}
		return out, nil
	}
}

func (b *Backend) jsStat(sync, lstat bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return nil, newFSError(CodeInvalidArgType, "stat", "", "", "path argument is required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "stat", "", "", "path must be a string", nil)
		}
		var opts StatOptions
		if len(args) >= 2 && args[1] != nil {
			if m, ok := args[1].(map[string]any); ok {
				if v, ok := m["throwIfNoEntry"].(bool); ok {
					opts.ThrowIfNoEntry = &v
				}
			}
		}
		var (
			st     Stats
			exists bool
			err    error
		)
		switch {
		case sync && lstat:
			st, exists, err = b.LstatSync(ctx, rawPath, opts)
		case sync && !lstat:
			st, exists, err = b.StatSync(ctx, rawPath, opts)
		case !sync && lstat:
			st, exists, err = b.Lstat(ctx, rawPath, opts)
		default:
			st, exists, err = b.Stat(ctx, rawPath, opts)
		}
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, nil
		}
		return st.toWireMap(), nil
	}
}

func (b *Backend) jsRealpath(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return nil, newFSError(CodeInvalidArgType, "realpath", "", "", "path argument is required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "realpath", "", "", "path must be a string", nil)
		}
		encoding := "utf8"
		if len(args) >= 2 && args[1] != nil {
			var err error
			encoding, err = parsePathEncoding(args[1], "realpath")
			if err != nil {
				return nil, err
			}
		}
		var (
			res string
			err error
		)
		if sync {
			res, err = b.RealpathSync(ctx, rawPath)
		} else {
			res, err = b.Realpath(ctx, rawPath)
		}
		if err != nil {
			return nil, err
		}
		return encodePathOutput(res, encoding), nil
	}
}

func (b *Backend) jsReadlink(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return nil, newFSError(CodeInvalidArgType, "readlink", "", "", "path argument is required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "readlink", "", "", "path must be a string", nil)
		}
		encoding := "utf8"
		if len(args) >= 2 && args[1] != nil {
			var err error
			encoding, err = parsePathEncoding(args[1], "readlink")
			if err != nil {
				return nil, err
			}
		}
		var (
			res string
			err error
		)
		if sync {
			res, err = b.ReadlinkSync(ctx, rawPath)
		} else {
			res, err = b.Readlink(ctx, rawPath)
		}
		if err != nil {
			return nil, err
		}
		return encodePathOutput(res, encoding), nil
	}
}

func (b *Backend) jsAccess(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return nil, newFSError(CodeInvalidArgType, "access", "", "", "path argument is required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "access", "", "", "path must be a string", nil)
		}
		modeMask := F_OK
		if len(args) >= 2 && args[1] != nil {
			if n, ok := toInt64Arg(args[1]); ok {
				modeMask = int(n)
			}
		}
		if sync {
			return nil, b.AccessSync(ctx, rawPath, modeMask)
		}
		return nil, b.Access(ctx, rawPath, modeMask)
	}
}

func (b *Backend) jsExistsSync() mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return false, nil
		}
		rawPath, ok := args[0].(string)
		if !ok || rawPath == "" {
			return false, nil
		}
		return b.ExistsSync(ctx, rawPath)
	}
}

func (b *Backend) jsGlob(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return nil, newFSError(CodeInvalidArgType, "glob", "", "", "pattern argument is required", nil)
		}
		var patterns []string
		switch v := args[0].(type) {
		case string:
			patterns = []string{v}
		case []any:
			for _, item := range v {
				s, ok := item.(string)
				if !ok {
					return nil, newFSError(CodeInvalidArgType, "glob", "", "", "pattern array elements must be strings", nil)
				}
				patterns = append(patterns, s)
			}
		default:
			return nil, newFSError(CodeInvalidArgType, "glob", "", "", "pattern must be a string or string[]", nil)
		}
		var opts GlobOptions
		if len(args) >= 2 && args[1] != nil {
			if m, ok := args[1].(map[string]any); ok {
				if cwd, ok := m["cwd"].(string); ok {
					opts.CWD = cwd
				}
				if exArr, ok := m["exclude"].([]any); ok {
					for _, item := range exArr {
						if s, ok := item.(string); ok {
							opts.Exclude = append(opts.Exclude, s)
						}
					}
				}
			}
		}
		var (
			matches []string
			err     error
		)
		if sync {
			matches, err = b.GlobSync(ctx, patterns, opts)
		} else {
			matches, err = b.Glob(ctx, patterns, opts)
		}
		if err != nil {
			return nil, err
		}
		out := make([]any, len(matches))
		for i, m := range matches {
			out[i] = m
		}
		return out, nil
	}
}

func (b *Backend) jsUnlink(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return nil, newFSError(CodeInvalidArgType, "unlink", "", "", "path argument is required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "unlink", "", "", "path must be a string", nil)
		}
		if sync {
			return nil, b.UnlinkSync(ctx, rawPath)
		}
		return nil, b.Unlink(ctx, rawPath)
	}
}

func (b *Backend) jsRm(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return nil, newFSError(CodeInvalidArgType, "rm", "", "", "path argument is required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "rm", "", "", "path must be a string", nil)
		}
		var opts RmOptions
		if len(args) >= 2 && args[1] != nil {
			if m, ok := args[1].(map[string]any); ok {
				if v, ok := m["force"].(bool); ok {
					opts.Force = v
				}
				if v, ok := m["recursive"].(bool); ok {
					opts.Recursive = v
				}
			}
		}
		if sync {
			return nil, b.RmSync(ctx, rawPath, opts)
		}
		return nil, b.Rm(ctx, rawPath, opts)
	}
}

func (b *Backend) jsMkdir(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return nil, newFSError(CodeInvalidArgType, "mkdir", "", "", "path argument is required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "mkdir", "", "", "path must be a string", nil)
		}
		var opts MkdirOptions
		if len(args) >= 2 && args[1] != nil {
			switch v := args[1].(type) {
			case map[string]any:
				if rec, ok := v["recursive"].(bool); ok {
					opts.Recursive = rec
				}
				if rawMode, exists := v["mode"]; exists && rawMode != nil {
					modeVal, modeSet, err := parseJSFileMode(rawMode, "mkdir")
					if err != nil {
						return nil, err
					}
					opts.Mode = modeVal
					opts.ModeSet = modeSet
				}
			default:
				modeVal, modeSet, err := parseJSFileMode(v, "mkdir")
				if err != nil {
					return nil, err
				}
				opts.Mode = modeVal
				opts.ModeSet = modeSet
			}
		}
		var (
			first string
			err   error
		)
		if sync {
			first, err = b.MkdirSync(ctx, rawPath, opts)
		} else {
			first, err = b.Mkdir(ctx, rawPath, opts)
		}
		if err != nil {
			return nil, err
		}
		if first == "" {
			return nil, nil
		}
		return first, nil
	}
}

func (b *Backend) jsRmdir(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 1 {
			return nil, newFSError(CodeInvalidArgType, "rmdir", "", "", "path argument is required", nil)
		}
		rawPath, ok := args[0].(string)
		if !ok {
			return nil, newFSError(CodeInvalidArgType, "rmdir", "", "", "path must be a string", nil)
		}
		var opts RmdirOptions
		if len(args) >= 2 && args[1] != nil {
			if m, ok := args[1].(map[string]any); ok {
				if rec, ok := m["recursive"].(bool); ok {
					opts.Recursive = rec
				}
			}
		}
		if sync {
			return nil, b.RmdirSync(ctx, rawPath, opts)
		}
		return nil, b.Rmdir(ctx, rawPath, opts)
	}
}

func (b *Backend) jsRename(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 2 {
			return nil, newFSError(CodeInvalidArgType, "rename", "", "", "oldPath and newPath arguments are required", nil)
		}
		oldPath, ok1 := args[0].(string)
		newPath, ok2 := args[1].(string)
		if !ok1 || !ok2 {
			return nil, newFSError(CodeInvalidArgType, "rename", "", "", "oldPath and newPath must be strings", nil)
		}
		if sync {
			return nil, b.RenameSync(ctx, oldPath, newPath)
		}
		return nil, b.Rename(ctx, oldPath, newPath)
	}
}

func (b *Backend) jsCopyFile(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 2 {
			return nil, newFSError(CodeInvalidArgType, "copyFile", "", "", "src and dest arguments are required", nil)
		}
		src, ok1 := args[0].(string)
		dest, ok2 := args[1].(string)
		if !ok1 || !ok2 {
			return nil, newFSError(CodeInvalidArgType, "copyFile", "", "", "src and dest must be strings", nil)
		}
		flags := 0
		if len(args) >= 3 && args[2] != nil {
			if n, ok := toInt64Arg(args[2]); ok {
				flags = int(n)
			}
		}
		if sync {
			return nil, b.CopyFileSync(ctx, src, dest, flags)
		}
		return nil, b.CopyFile(ctx, src, dest, flags)
	}
}

func (b *Backend) jsCp(sync bool) mode.HostFuncHandler {
	return func(ctx context.Context, args []any) (any, error) {
		if len(args) < 2 {
			return nil, newFSError(CodeInvalidArgType, "cp", "", "", "src and dest arguments are required", nil)
		}
		src, ok1 := args[0].(string)
		dest, ok2 := args[1].(string)
		if !ok1 || !ok2 {
			return nil, newFSError(CodeInvalidArgType, "cp", "", "", "src and dest must be strings", nil)
		}
		var opts CpOptions
		if len(args) >= 3 && args[2] != nil {
			if m, ok := args[2].(map[string]any); ok {
				if v, ok := m["recursive"].(bool); ok {
					opts.Recursive = v
				}
				if v, ok := m["force"].(bool); ok {
					opts.Force = &v
				}
				if v, ok := m["errorOnExist"].(bool); ok {
					opts.ErrorOnExist = v
				}
				if v, ok := m["dereference"].(bool); ok {
					opts.Dereference = v
				}
			}
		}
		if sync {
			return nil, b.CpSync(ctx, src, dest, opts)
		}
		return nil, b.Cp(ctx, src, dest, opts)
	}
}

func toInt64Arg(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < math.MinInt64 || n > float64(math.MaxInt64) {
			return 0, false
		}
		return int64(n), true
	default:
		return 0, false
	}
}

func parseJSFileFlag(val any, defaultFlag string, forRead bool, syscallName string) (string, error) {
	if val == nil {
		return defaultFlag, nil
	}
	if s, ok := val.(string); ok {
		if s == "" {
			return defaultFlag, nil
		}
		return s, nil
	}
	n, ok := toInt64Arg(val)
	if !ok {
		return "", newFSError(CodeInvalidArgType, syscallName, "", "", "flag must be a string or integer", nil)
	}
	if n < 0 {
		return "", newFSError(CodeEINVAL, syscallName, "", "", fmt.Sprintf("invalid numeric flag %d", n), nil)
	}
	flags := int(n)
	known := os.O_RDONLY | os.O_WRONLY | os.O_RDWR | os.O_CREATE | os.O_EXCL | os.O_TRUNC | os.O_APPEND
	if flags & ^known != 0 {
		return "", newFSError(CodeEINVAL, syscallName, "", "", fmt.Sprintf("unsupported numeric flag bits 0x%x", flags), nil)
	}
	acc := flags & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR)
	if forRead {
		if acc != os.O_RDONLY || flags&(os.O_CREATE|os.O_EXCL|os.O_TRUNC|os.O_APPEND) != 0 {
			return "", newFSError(CodeEINVAL, syscallName, "", "", fmt.Sprintf("unsupported numeric read flag 0x%x", flags), nil)
		}
		return "r", nil
	}
	if acc != os.O_WRONLY && acc != os.O_RDWR {
		return "", newFSError(CodeEINVAL, syscallName, "", "", fmt.Sprintf("numeric write flag 0x%x requires O_WRONLY or O_RDWR", flags), nil)
	}
	if flags&os.O_APPEND != 0 {
		if flags&os.O_TRUNC != 0 {
			return "", newFSError(CodeEINVAL, syscallName, "", "", fmt.Sprintf("unsupported numeric flag combination O_APPEND|O_TRUNC (0x%x)", flags), nil)
		}
		if flags&os.O_EXCL != 0 {
			return "ax", nil
		}
		return "a", nil
	}
	if flags&os.O_EXCL != 0 {
		return "wx", nil
	}
	if flags&os.O_TRUNC != 0 || flags&os.O_CREATE != 0 {
		return "w", nil
	}
	return "", newFSError(CodeEINVAL, syscallName, "", "", fmt.Sprintf("numeric write flag 0x%x without O_TRUNC, O_CREAT, or O_APPEND is not supported", flags), nil)
}

func parseJSFileMode(val any, syscallName string) (fs.FileMode, bool, error) {
	if val == nil {
		return 0, false, nil
	}
	switch v := val.(type) {
	case string:
		s := strings.TrimSpace(v)
		if strings.HasPrefix(s, "0o") || strings.HasPrefix(s, "0O") {
			s = s[2:]
		}
		if s == "" || s[0] == '+' || s[0] == '-' {
			return 0, false, newFSError(CodeEINVAL, syscallName, "", "", fmt.Sprintf("invalid file mode %q", v), nil)
		}
		u, err := strconv.ParseUint(s, 8, 32)
		if err != nil || u > 0o7777 {
			return 0, false, newFSError(CodeEINVAL, syscallName, "", "", fmt.Sprintf("invalid file mode %q", v), err)
		}
		return fs.FileMode(u), true, nil
	default:
		n, ok := toInt64Arg(val)
		if !ok {
			return 0, false, newFSError(CodeInvalidArgType, syscallName, "", "", "mode must be an integer or octal string", nil)
		}
		if n < 0 || n > 0o7777 {
			return 0, false, newFSError(CodeEINVAL, syscallName, "", "", fmt.Sprintf("file mode %d out of range", n), nil)
		}
		return fs.FileMode(n), true, nil
	}
}

// nodeFSWrapperJS adapts Go's pure-mode internal bridge into a full Node.js
// node:fs module (Stats/Dirent classes with all 7 is*() predicates, structured
// FSError objects with .code/.errno/.syscall/.path, Buffer/Uint8Array decoding,
// callback wrappers, promises namespace, and legacy collision diagnostics).
const nodeFSWrapperJS = `"use strict";
const raw = require("doro/internal/fsbackend");
const ERR_PREFIX = "__DORO_FS_ERR__:";

function decodeError(err) {
  if (!err) return err;
  const msg = String(err.message || err);
  const idx = msg.indexOf(ERR_PREFIX);
  if (idx < 0) return err;
  const tail = msg.slice(idx + ERR_PREFIX.length);
  const end = tail.lastIndexOf("}");
  if (end < 0) return err;
  try {
    const info = JSON.parse(tail.slice(0, end + 1));
    const e = info.code === "ERR_INVALID_ARG_TYPE" ? new TypeError(info.message) : new Error(info.message);
    e.code = info.code;
    if (typeof info.errno === "number" && info.errno !== 0) e.errno = info.errno;
    if (info.syscall) e.syscall = info.syscall;
    if (info.path) e.path = info.path;
    if (info.dest) e.dest = info.dest;
    return e;
  } catch (_) {
    return err;
  }
}

function cleanArgs(rawArgs) {
  const out = Array.prototype.slice.call(rawArgs);
  while (out.length > 0 && out[out.length - 1] === undefined) out.pop();
  for (let i = 0; i < out.length; i++) {
    if (out[i] === undefined) out[i] = null;
  }
  return out;
}

function wrapSync(fn) {
  return function () {
    try {
      return fn.apply(null, cleanArgs(arguments));
    } catch (e) {
      throw decodeError(e);
    }
  };
}

function wrapAsync(fn) {
  return async function () {
    try {
      return await fn.apply(null, cleanArgs(arguments));
    } catch (e) {
      throw decodeError(e);
    }
  };
}

function base64ToBytes(b64) {
  if (typeof Buffer === "function" && typeof Buffer.from === "function") {
    return Buffer.from(b64, "base64");
  }
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function bytesToBase64(u8) {
  if (typeof Buffer === "function" && typeof Buffer.from === "function") {
    return Buffer.from(u8.buffer, u8.byteOffset, u8.byteLength).toString("base64");
  }
  let bin = "";
  for (let i = 0; i < u8.length; i++) bin += String.fromCharCode(u8[i]);
  return btoa(bin);
}

function encodeWriteData(data) {
  if (typeof data === "string") return data;
  if (ArrayBuffer.isView(data)) {
    const u8 = new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
    return { __doro_bytes: true, base64: bytesToBase64(u8) };
  }
  return data;
}

function decodeReadResult(res) {
  if (res && typeof res === "object" && res.__doro_bytes === true) {
    return base64ToBytes(res.base64);
  }
  return res;
}

class Stats {
  constructor(m) {
    this.size = m.size;
    this.mode = m.mode;
    this.atimeMs = m.atimeMs;
    this.mtimeMs = m.mtimeMs;
    this.ctimeMs = m.ctimeMs;
    this.birthtimeMs = m.birthtimeMs;
    this.atime = new Date(m.atimeMs);
    this.mtime = new Date(m.mtimeMs);
    this.ctime = new Date(m.ctimeMs);
    this.birthtime = new Date(m.birthtimeMs);
    this._m = m;
  }
  isFile() { return !!this._m.isFile; }
  isDirectory() { return !!this._m.isDirectory; }
  isSymbolicLink() { return !!this._m.isSymLink; }
  isBlockDevice() { return !!this._m.isBlockDev; }
  isCharacterDevice() { return !!this._m.isCharDev; }
  isFIFO() { return !!this._m.isFIFO; }
  isSocket() { return !!this._m.isSocket; }
}

class Dirent {
  constructor(m) {
    this.name = decodeReadResult(m.name);
    this.parentPath = m.parentPath;
    this.path = m.path;
    this._m = m;
  }
  isFile() { return !!this._m.isFile; }
  isDirectory() { return !!this._m.isDirectory; }
  isSymbolicLink() { return !!this._m.isSymLink; }
  isBlockDevice() { return !!this._m.isBlockDev; }
  isCharacterDevice() { return !!this._m.isCharDev; }
  isFIFO() { return !!this._m.isFIFO; }
  isSocket() { return !!this._m.isSocket; }
}

function wrapStats(m) {
  return m == null ? undefined : new Stats(m);
}

function snapshotReaddirOpts(opts) {
  if (opts == null) return { wireOpts: null, withFileTypes: false };
  if (typeof opts === "string") return { wireOpts: opts, withFileTypes: false };
  if (typeof opts === "object") {
    const withFileTypes = !!opts.withFileTypes;
    const wire = { withFileTypes };
    if (opts.recursive !== undefined) wire.recursive = !!opts.recursive;
    if (opts.encoding !== undefined) wire.encoding = opts.encoding;
    return { wireOpts: wire, withFileTypes };
  }
  return { wireOpts: opts, withFileTypes: false };
}

function wrapDirents(arr, withFileTypes) {
  if (!Array.isArray(arr)) return arr;
  if (withFileTypes) {
    return arr.map(m => new Dirent(m));
  }
  return arr.map(decodeReadResult);
}

function makeNotImplementedError(method) {
  const e = new Error("ERR_METHOD_NOT_IMPLEMENTED: fs." + method + " is not supported in doro's governed node:fs");
  e.code = "ERR_METHOD_NOT_IMPLEMENTED";
  e.syscall = method;
  return e;
}

function makeLegacyCollisionError(method, suggestion) {
  const e = new TypeError("ERR_INVALID_ARG_TYPE: fs." + method + "(path, ...) looks like legacy doro fs." + method + "; in Node.js node:fs, " + suggestion);
  e.code = "ERR_INVALID_ARG_TYPE";
  e.syscall = method;
  return e;
}

function makeUnsupportedHandler(method, isSync) {
  return function () {
    const err = makeNotImplementedError(method);
    if (!isSync && arguments.length > 0 && typeof arguments[arguments.length - 1] === "function") {
      const cb = arguments[arguments.length - 1];
      Promise.resolve().then(() => cb(err));
      return;
    }
    throw err;
  };
}

function makeCollisionHandler(method, suggestion, isSync) {
  return function () {
    const err = (arguments.length > 0 && typeof arguments[0] === "string")
      ? makeLegacyCollisionError(method, suggestion)
      : makeNotImplementedError(method);
    if (!isSync && arguments.length > 0 && typeof arguments[arguments.length - 1] === "function") {
      const cb = arguments[arguments.length - 1];
      Promise.resolve().then(() => cb(err));
      return;
    }
    throw err;
  };
}

const rp = raw.promises;
const promises = {
  constants: raw.constants,
  readFile: async (p, opts) => decodeReadResult(await wrapAsync(rp.readFile)(p, opts)),
  writeFile: async (p, data, opts) => { await wrapAsync(rp.writeFile)(p, encodeWriteData(data), opts); },
  appendFile: async (p, data, opts) => { await wrapAsync(rp.appendFile)(p, encodeWriteData(data), opts); },
  readdir: async (p, opts) => {
    const snap = snapshotReaddirOpts(opts);
    return wrapDirents(await wrapAsync(rp.readdir)(p, snap.wireOpts), snap.withFileTypes);
  },
  stat: async (p, opts) => wrapStats(await wrapAsync(rp.stat)(p, opts)),
  lstat: async (p, opts) => wrapStats(await wrapAsync(rp.lstat)(p, opts)),
  realpath: async (p, opts) => decodeReadResult(await wrapAsync(rp.realpath)(p, opts)),
  readlink: async (p, opts) => decodeReadResult(await wrapAsync(rp.readlink)(p, opts)),
  access: async (p, mode) => { await wrapAsync(rp.access)(p, mode); },
  unlink: async (p) => { await wrapAsync(rp.unlink)(p); },
  rm: async (p, opts) => { await wrapAsync(rp.rm)(p, opts); },
  mkdir: async (p, opts) => {
    const res = await wrapAsync(rp.mkdir)(p, opts);
    return res === null ? undefined : res;
  },
  rmdir: async (p, opts) => { await wrapAsync(rp.rmdir)(p, opts); },
  rename: async (o, n) => { await wrapAsync(rp.rename)(o, n); },
  copyFile: async (s, d, f) => { await wrapAsync(rp.copyFile)(s, d, f); },
  cp: async (s, d, opts) => { await wrapAsync(rp.cp)(s, d, opts); },
  glob: async function* (pattern, opts) {
    const matches = await wrapAsync(rp.glob)(pattern, opts);
    for (const m of matches) yield m;
  },
};

for (const k of Object.keys(rp)) {
  if (!(k in promises)) {
    const method = "promises." + k;
    promises[k] = async function () { throw makeNotImplementedError(method); };
  }
}

function makeCallback(promiseFn) {
  return function () {
    const args = Array.prototype.slice.call(arguments);
    const cb = args.pop();
    if (typeof cb !== "function") {
      const e = new TypeError("The \"cb\" argument must be of type function");
      e.code = "ERR_INVALID_ARG_TYPE";
      throw e;
    }
    promiseFn.apply(null, args).then(
      val => cb(null, val),
      err => cb(err)
    );
  };
}

const api = {
  constants: raw.constants,
  promises,
  Stats,
  Dirent,

  readFile: makeCallback(promises.readFile),
  writeFile: makeCallback(promises.writeFile),
  appendFile: makeCallback(promises.appendFile),
  readdir: makeCallback(promises.readdir),
  stat: makeCallback(promises.stat),
  lstat: makeCallback(promises.lstat),
  realpath: makeCallback(promises.realpath),
  readlink: makeCallback(promises.readlink),
  access: makeCallback(promises.access),
  unlink: makeCallback(promises.unlink),
  rm: makeCallback(promises.rm),
  mkdir: makeCallback(promises.mkdir),
  rmdir: makeCallback(promises.rmdir),
  rename: makeCallback(promises.rename),
  copyFile: makeCallback(promises.copyFile),
  cp: makeCallback(promises.cp),
  glob: makeCallback(async (pattern, opts) => wrapAsync(rp.glob)(pattern, opts)),
  exists: function (p, cb) {
    if (typeof cb !== "function") {
      const e = new TypeError("The \"cb\" argument must be of type function");
      e.code = "ERR_INVALID_ARG_TYPE";
      throw e;
    }
    promises.stat(p).then(() => cb(true), () => cb(false));
  },

  readFileSync: (p, opts) => decodeReadResult(wrapSync(raw.readFileSync)(p, opts)),
  writeFileSync: (p, data, opts) => { wrapSync(raw.writeFileSync)(p, encodeWriteData(data), opts); },
  appendFileSync: (p, data, opts) => { wrapSync(raw.appendFileSync)(p, encodeWriteData(data), opts); },
  readdirSync: (p, opts) => {
    const snap = snapshotReaddirOpts(opts);
    return wrapDirents(wrapSync(raw.readdirSync)(p, snap.wireOpts), snap.withFileTypes);
  },
  statSync: (p, opts) => wrapStats(wrapSync(raw.statSync)(p, opts)),
  lstatSync: (p, opts) => wrapStats(wrapSync(raw.lstatSync)(p, opts)),
  realpathSync: (p, opts) => decodeReadResult(wrapSync(raw.realpathSync)(p, opts)),
  readlinkSync: (p, opts) => decodeReadResult(wrapSync(raw.readlinkSync)(p, opts)),
  accessSync: (p, mode) => { wrapSync(raw.accessSync)(p, mode); },
  existsSync: wrapSync(raw.existsSync),
  globSync: wrapSync(raw.globSync),
  unlinkSync: (p) => { wrapSync(raw.unlinkSync)(p); },
  rmSync: (p, opts) => { wrapSync(raw.rmSync)(p, opts); },
  mkdirSync: (p, opts) => {
    const res = wrapSync(raw.mkdirSync)(p, opts);
    return res === null ? undefined : res;
  },
  rmdirSync: (p, opts) => { wrapSync(raw.rmdirSync)(p, opts); },
  renameSync: (o, n) => { wrapSync(raw.renameSync)(o, n); },
  copyFileSync: (s, d, f) => { wrapSync(raw.copyFileSync)(s, d, f); },
  cpSync: (s, d, opts) => { wrapSync(raw.cpSync)(s, d, opts); },

  read: makeCollisionHandler("read", "use await fs.promises.readFile(path, \"utf8\")", false),
  readSync: makeCollisionHandler("readSync", "use fs.readFileSync(path, \"utf8\")", true),
  write: makeCollisionHandler("write", "use await fs.promises.writeFile(path, data)", false),
  writeSync: makeCollisionHandler("writeSync", "use fs.writeFileSync(path, data)", true),
};

for (const k of Object.keys(raw)) {
  if (!(k in api)) {
    const isSync = k.endsWith("Sync") || k === "createReadStream" || k === "createWriteStream" || k === "openAsBlob" || k === "unwatchFile" || k === "watch" || k === "watchFile";
    api[k] = makeUnsupportedHandler(k, isSync);
  }
}

module.exports = api;
`

const nodeFSPromisesWrapperJS = `"use strict";
module.exports = require("node:fs").promises;
`

// nodeFSPromisesStandaloneWrapperJS builds node:fs/promises directly from the
// internal fsbackend bridge without requiring "node:fs" (used when CompatLegacyFS
// keeps bare "fs" bound to the legacy native fs module).
const nodeFSPromisesStandaloneWrapperJS = `"use strict";
const __fsMod = (function () {
  const module = { exports: {} };
  const exports = module.exports;
  (function (require, module, exports) {
` + nodeFSWrapperJS + `
  })(require, module, exports);
  return module.exports;
})();
module.exports = __fsMod.promises;
`
