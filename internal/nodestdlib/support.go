package nodestdlib

import "github.com/klarkxy/doro/internal/hostcap/capstate"

// SupportStatus classifies the runtime support level of a built-in module or
// member under a given HostCaps configuration (#434 AC #1).
type SupportStatus string

const (
	// StatusSupported indicates the API matches expected Node.js semantics.
	StatusSupported SupportStatus = "supported"
	// StatusKnownDeviation indicates the API works with documented, intentional
	// differences from Node.js (for example security confinement or single-thread limits).
	StatusKnownDeviation SupportStatus = "known_deviation"
	// StatusUnsupported indicates the API is intentionally unimplemented and
	// fails closed with a structured error rather than faking success.
	StatusUnsupported SupportStatus = "unsupported"
	// StatusPermissionDenied indicates the API is linkable but disabled under
	// the active HostCaps and fails closed at call time with ERR_DORO_CAPABILITY_DENIED.
	StatusPermissionDenied SupportStatus = "permission_denied"
)

// MemberSupport describes support status for a single exported member.
type MemberSupport struct {
	Name   string        `json:"name"`
	Status SupportStatus `json:"status"`
	Notes  string        `json:"notes,omitempty"`
}

// ModuleSupport describes support status for a built-in module or global set.
type ModuleSupport struct {
	Name      string          `json:"name"`
	Specifier string          `json:"specifier"`
	Status    SupportStatus   `json:"status"`
	Notes     string          `json:"notes,omitempty"`
	Members   []MemberSupport `json:"members"`
}

// SupportTable returns the structured Node.js compatibility support matrix
// evaluated for caps.
func SupportTable(caps capstate.HostCaps) []ModuleSupport {
	caps = caps.Normalize()

	execStatus := StatusPermissionDenied
	execNote := "linkable; call fails closed with ERR_DORO_CAPABILITY_DENIED unless --cap exec is enabled"
	if caps.Exec {
		execStatus = StatusSupported
		execNote = "executes through PathGuard CWD, approval.Engine, receipts, and secret scrubbing"
	}

	envStatus := StatusKnownDeviation
	envNote := "empty in-memory object when --cap env is disabled (zero host env exposure)"
	if caps.Env {
		envStatus = StatusSupported
		envNote = "per-window isolated secret-scrubbed Proxy"
	}

	chdirStatus := StatusPermissionDenied
	chdirNote := "fails closed with ERR_DORO_CAPABILITY_DENIED unless workspace capability is enabled"
	if caps.HasWorkspace() {
		chdirStatus = StatusSupported
		chdirNote = "updates per-window CWD via PathGuard without calling os.Chdir"
	}

	return []ModuleSupport{
		{
			Name:      "globals",
			Specifier: "globalThis",
			Status:    StatusSupported,
			Notes:     "Never defines window or self so dual Node/browser packages detect Node.",
			Members: []MemberSupport{
				{Name: "global", Status: StatusSupported, Notes: "alias of globalThis"},
				{Name: "URL", Status: StatusSupported, Notes: "shared constructor with node:url"},
				{Name: "URLSearchParams", Status: StatusSupported, Notes: "shared constructor with node:url"},
				{Name: "AbortController", Status: StatusSupported},
				{Name: "AbortSignal", Status: StatusSupported, Notes: "abort, timeout, any"},
				{Name: "EventTarget", Status: StatusSupported},
				{Name: "Event", Status: StatusSupported},
				{Name: "DOMException", Status: StatusSupported},
				{Name: "setImmediate", Status: StatusKnownDeviation, Notes: "scheduled via 0ms timer queue"},
				{Name: "clearImmediate", Status: StatusSupported},
				{Name: "performance.now", Status: StatusSupported, Notes: "monotonic host clock"},
				{Name: "Error.captureStackTrace", Status: StatusKnownDeviation, Notes: "captures JS stack string"},
				{Name: "process", Status: StatusSupported, Notes: "always present even under hostcap.None"},
			},
		},
		{
			Name:      "path",
			Specifier: "node:path",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "resolve", Status: StatusSupported},
				{Name: "join", Status: StatusSupported},
				{Name: "relative", Status: StatusSupported},
				{Name: "dirname", Status: StatusSupported},
				{Name: "basename", Status: StatusSupported},
				{Name: "extname", Status: StatusSupported},
				{Name: "normalize", Status: StatusSupported},
				{Name: "parse", Status: StatusSupported},
				{Name: "format", Status: StatusSupported},
				{Name: "isAbsolute", Status: StatusSupported},
				{Name: "toNamespacedPath", Status: StatusSupported},
				{Name: "sep", Status: StatusSupported},
				{Name: "delimiter", Status: StatusSupported},
				{Name: "posix", Status: StatusSupported},
				{Name: "win32", Status: StatusSupported},
			},
		},
		{
			Name:      "path/posix",
			Specifier: "node:path/posix",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "resolve", Status: StatusSupported},
				{Name: "join", Status: StatusSupported},
				{Name: "relative", Status: StatusSupported},
				{Name: "dirname", Status: StatusSupported},
				{Name: "basename", Status: StatusSupported},
				{Name: "extname", Status: StatusSupported},
				{Name: "normalize", Status: StatusSupported},
				{Name: "parse", Status: StatusSupported},
				{Name: "format", Status: StatusSupported},
				{Name: "isAbsolute", Status: StatusSupported},
			},
		},
		{
			Name:      "path/win32",
			Specifier: "node:path/win32",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "resolve", Status: StatusSupported},
				{Name: "join", Status: StatusSupported},
				{Name: "relative", Status: StatusSupported},
				{Name: "dirname", Status: StatusSupported},
				{Name: "basename", Status: StatusSupported},
				{Name: "extname", Status: StatusSupported},
				{Name: "normalize", Status: StatusSupported},
				{Name: "parse", Status: StatusSupported},
				{Name: "format", Status: StatusSupported},
				{Name: "isAbsolute", Status: StatusSupported},
				{Name: "toNamespacedPath", Status: StatusSupported},
			},
		},
		{
			Name:      "url",
			Specifier: "node:url",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "URL", Status: StatusSupported, Notes: "identical reference to globalThis.URL"},
				{Name: "URLSearchParams", Status: StatusSupported, Notes: "identical reference to globalThis.URLSearchParams"},
				{Name: "fileURLToPath", Status: StatusSupported},
				{Name: "pathToFileURL", Status: StatusSupported},
				{Name: "urlToHttpOptions", Status: StatusSupported},
				{Name: "format", Status: StatusSupported},
				{Name: "parse", Status: StatusKnownDeviation, Notes: "legacy parser backed by WHATWG URL"},
				{Name: "resolve", Status: StatusKnownDeviation, Notes: "legacy resolver backed by WHATWG URL"},
			},
		},
		{
			Name:      "events",
			Specifier: "node:events",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "EventEmitter", Status: StatusSupported},
				{Name: "on", Status: StatusSupported, Notes: "AsyncIterator with AbortSignal support"},
				{Name: "once", Status: StatusSupported, Notes: "Promise with AbortSignal support"},
				{Name: "getEventListeners", Status: StatusSupported},
				{Name: "setMaxListeners", Status: StatusSupported},
				{Name: "errorMonitor", Status: StatusSupported},
			},
		},
		{
			Name:      "stream",
			Specifier: "node:stream",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "Stream", Status: StatusSupported},
				{Name: "Readable", Status: StatusSupported, Notes: "supports objectMode, asyncIterator, filter, map, toArray, from"},
				{Name: "Writable", Status: StatusSupported},
				{Name: "Duplex", Status: StatusSupported},
				{Name: "Transform", Status: StatusSupported, Notes: "supports _transform, _flush, readable/read/write/end"},
				{Name: "PassThrough", Status: StatusSupported, Notes: "callable both with and without new"},
				{Name: "finished", Status: StatusSupported},
				{Name: "pipeline", Status: StatusSupported},
			},
		},
		{
			Name:      "stream/promises",
			Specifier: "node:stream/promises",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "finished", Status: StatusSupported},
				{Name: "pipeline", Status: StatusSupported},
			},
		},
		{
			Name:      "stream/web",
			Specifier: "node:stream/web",
			Status:    StatusKnownDeviation,
			Notes:     "Minimal WHATWG streams subset targeting TransformStream / CountQueuingStrategy consumers (e.g. csv-parse).",
			Members: []MemberSupport{
				{Name: "TransformStream", Status: StatusSupported},
				{Name: "ReadableStream", Status: StatusKnownDeviation, Notes: "default reader + asyncIterator + pipeThrough/pipeTo"},
				{Name: "WritableStream", Status: StatusKnownDeviation, Notes: "default writer"},
				{Name: "CountQueuingStrategy", Status: StatusSupported},
				{Name: "ByteLengthQueuingStrategy", Status: StatusSupported},
			},
		},
		{
			Name:      "string_decoder",
			Specifier: "node:string_decoder",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "StringDecoder", Status: StatusSupported, Notes: "utf8, utf16le, base64, latin1, ascii, hex"},
			},
		},
		{
			Name:      "util",
			Specifier: "node:util",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "promisify", Status: StatusSupported, Notes: "supports promisify.custom"},
				{Name: "callbackify", Status: StatusSupported},
				{Name: "inspect", Status: StatusSupported},
				{Name: "format", Status: StatusSupported},
				{Name: "formatWithOptions", Status: StatusSupported},
				{Name: "deprecate", Status: StatusSupported},
				{Name: "inherits", Status: StatusSupported},
				{Name: "isDeepStrictEqual", Status: StatusSupported},
				{Name: "stripVTControlCharacters", Status: StatusSupported},
				{Name: "types", Status: StatusSupported},
				{Name: "TextEncoder", Status: StatusSupported},
				{Name: "TextDecoder", Status: StatusSupported},
			},
		},
		{
			Name:      "util/types",
			Specifier: "node:util/types",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "isDate", Status: StatusSupported},
				{Name: "isRegExp", Status: StatusSupported},
				{Name: "isPromise", Status: StatusSupported},
				{Name: "isMap", Status: StatusSupported},
				{Name: "isSet", Status: StatusSupported},
				{Name: "isTypedArray", Status: StatusSupported},
				{Name: "isUint8Array", Status: StatusSupported},
				{Name: "isArrayBuffer", Status: StatusSupported},
				{Name: "isArrayBufferView", Status: StatusSupported},
				{Name: "isNativeError", Status: StatusSupported},
				{Name: "isAsyncFunction", Status: StatusSupported},
			},
		},
		{
			Name:      "os",
			Specifier: "node:os",
			Status:    StatusKnownDeviation,
			Notes:     "Policy-respecting host metadata; avoids leaking host home/hardware details when confined.",
			Members: []MemberSupport{
				{Name: "cpus", Status: StatusKnownDeviation, Notes: "returns >= 1 virtual CPU records sized to runtime.NumCPU()"},
				{Name: "availableParallelism", Status: StatusSupported},
				{Name: "platform", Status: StatusSupported},
				{Name: "arch", Status: StatusSupported},
				{Name: "EOL", Status: StatusSupported},
				{Name: "tmpdir", Status: StatusKnownDeviation, Notes: "policy-confined when --confine-workdir or FS disabled"},
				{Name: "homedir", Status: StatusKnownDeviation, Notes: "returns empty string unless AllowHomeDir and unconfined"},
				{Name: "endianness", Status: StatusSupported},
				{Name: "type", Status: StatusSupported},
				{Name: "release", Status: StatusKnownDeviation, Notes: "returns non-fingerprinting release string"},
				{Name: "devNull", Status: StatusSupported},
				{Name: "constants", Status: StatusSupported},
			},
		},
		{
			Name:      "process",
			Specifier: "node:process",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "versions", Status: StatusSupported},
				{Name: "version", Status: StatusSupported},
				{Name: "platform", Status: StatusSupported},
				{Name: "arch", Status: StatusSupported},
				{Name: "cwd", Status: StatusSupported},
				{Name: "chdir", Status: chdirStatus, Notes: chdirNote},
				{Name: "env", Status: envStatus, Notes: envNote},
				{Name: "argv", Status: StatusSupported},
				{Name: "nextTick", Status: StatusKnownDeviation, Notes: "backed by queueMicrotask"},
				{Name: "hrtime", Status: StatusSupported},
				{Name: "emitWarning", Status: StatusSupported},
				{Name: "exit", Status: StatusKnownDeviation, Notes: "enabled in RunMode; otherwise fails closed"},
				{Name: "exitCode", Status: StatusKnownDeviation, Notes: "honored by explicit process.exit(); natural script completion does not propagate exitCode to host"},
				{Name: "stdout", Status: StatusKnownDeviation, Notes: "non-TTY stream adapter"},
				{Name: "stderr", Status: StatusKnownDeviation, Notes: "non-TTY stream adapter"},
				{Name: "stdin", Status: StatusKnownDeviation, Notes: "non-TTY stream adapter"},
			},
		},
		{
			Name:      "assert",
			Specifier: "node:assert",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "ok", Status: StatusSupported},
				{Name: "strictEqual", Status: StatusSupported},
				{Name: "notStrictEqual", Status: StatusSupported},
				{Name: "deepStrictEqual", Status: StatusSupported},
				{Name: "notDeepStrictEqual", Status: StatusSupported},
				{Name: "equal", Status: StatusSupported},
				{Name: "notEqual", Status: StatusSupported},
				{Name: "deepEqual", Status: StatusSupported},
				{Name: "notDeepEqual", Status: StatusSupported},
				{Name: "throws", Status: StatusSupported},
				{Name: "doesNotThrow", Status: StatusSupported},
				{Name: "rejects", Status: StatusSupported},
				{Name: "doesNotReject", Status: StatusSupported},
				{Name: "fail", Status: StatusSupported},
				{Name: "ifError", Status: StatusSupported},
				{Name: "match", Status: StatusSupported},
				{Name: "doesNotMatch", Status: StatusSupported},
				{Name: "AssertionError", Status: StatusSupported},
				{Name: "strict", Status: StatusSupported},
			},
		},
		{
			Name:      "assert/strict",
			Specifier: "node:assert/strict",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "equal", Status: StatusSupported},
				{Name: "notEqual", Status: StatusSupported},
				{Name: "deepEqual", Status: StatusSupported},
				{Name: "notDeepEqual", Status: StatusSupported},
			},
		},
		{
			Name:      "timers",
			Specifier: "node:timers",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "setTimeout", Status: StatusSupported},
				{Name: "clearTimeout", Status: StatusSupported},
				{Name: "setInterval", Status: StatusSupported},
				{Name: "clearInterval", Status: StatusSupported},
				{Name: "setImmediate", Status: StatusKnownDeviation, Notes: "0ms timer queue"},
				{Name: "clearImmediate", Status: StatusSupported},
			},
		},
		{
			Name:      "timers/promises",
			Specifier: "node:timers/promises",
			Status:    StatusSupported,
			Members: []MemberSupport{
				{Name: "setTimeout", Status: StatusSupported, Notes: "supports AbortSignal"},
				{Name: "setImmediate", Status: StatusSupported, Notes: "supports AbortSignal"},
				{Name: "setInterval", Status: StatusSupported, Notes: "AsyncGenerator with AbortSignal"},
			},
		},
		{
			Name:      "child_process",
			Specifier: "node:child_process",
			Status:    execStatus,
			Notes:     "Always linkable so static imports (e.g. unicorn-magic, globby) succeed; HostCaps.Exec + approval + receipts enforced at call time.",
			Members: []MemberSupport{
				{Name: "execFile", Status: execStatus, Notes: execNote},
				{Name: "execFileSync", Status: execStatus, Notes: execNote},
				{Name: "spawn", Status: execStatus, Notes: execNote},
				{Name: "spawnSync", Status: execStatus, Notes: execNote},
				{Name: "exec", Status: execStatus, Notes: execNote},
				{Name: "execSync", Status: execStatus, Notes: execNote},
				{Name: "fork", Status: StatusUnsupported, Notes: "Node IPC child VM fork is not supported; fails closed"},
			},
		},
		{
			Name:      "tty",
			Specifier: "node:tty",
			Status:    StatusKnownDeviation,
			Members: []MemberSupport{
				{Name: "isatty", Status: StatusSupported, Notes: "always returns false in non-interactive JS runtime"},
				{Name: "ReadStream", Status: StatusUnsupported, Notes: "throws ERR_DORO_UNSUPPORTED"},
				{Name: "WriteStream", Status: StatusUnsupported, Notes: "throws ERR_DORO_UNSUPPORTED"},
			},
		},
	}
}
