# Node.js & npm Compatibility Matrix (`#428` / `#440`)

This document records the **honest, empirically verified** Node.js built-in module, ESM/CJS loader, and unmodified npm package compatibility matrix for `doro` (covering the `#428` / `#440` Node-first runtime stack). Every passing entry below executes inside `doro`'s pure-Go `mode.Session` (`CGO_ENABLED=0`, **zero Node.js runtime fallback**) against reference **Node.js `v26.10.0`** baselines recorded in `verify/npmcompat/testdata/golden.json`.

- **Verified Environments**:
  - **Windows `amd64`**: full live execution + Node `v26.10.0` differential parity + no-Node `PATH` four-surface E2E (`TestAcceptance440_NoNodeMultiWindowEndToEnd`).
  - **Linux `amd64`**: `GOOS=linux GOARCH=amd64` cross-build + test compilation verified locally, and full `./verify/...` execution (including `verify/npmcompat`) runs on both `ubuntu-latest` and `windows-latest` in GitHub Actions CI (`verification-suite` in `.github/workflows/ci.yml`).
- **Evidence Categories & Reproducibility**:
  - **Deterministic offline & no-Node E2E tests**: All 10 root packages (73 unique packages total including roots and transitive dependencies) are stored unmodified in `verify/npmcompat/testdata/` with constant-time SRI `sha512` verification and recorded `golden.json` from reference Node.js `v26.10.0`. Run offline without `node` via:
    ```sh
    DORO_NPMCOMPAT_OFFLINE=1 go test -v -count=1 ./verify/npmcompat/...
    ```
  - **Live Node.js `v26.10.0` differential runs**: Running `go test -v -count=1 ./verify/npmcompat/...` (without `DORO_NPMCOMPAT_OFFLINE=1`) on a host with Node.js `v26.10.0` on `PATH` runs live side-by-side differential comparisons against `node` (and falls back cleanly to recorded `golden.json` when `node` is absent or a different version).
  - **Real-model / interactive smoke & limitations index**: Zero failing matrix cases (`12 / 12` baseline cases PASS); intentional capability-gated or unsupported Node built-ins and FS methods are indexed explicitly in **§2.2** (`unsupported` / `permission_denied`) and **§3** (`ERR_METHOD_NOT_IMPLEMENTED` / `ERR_DORO_SYNC_APPROVAL_REQUIRED`).

---

## 1. Verified Unmodified npm Package Matrix (12 / 12 Cases PASS)

All packages below were captured unmodified from npm (`--ignore-scripts`, zero lifecycle scripts, zero `.node` native addons, 100% MIT/ISC/BSD-3-Clause) as SRI-verified offline fixtures in `verify/npmcompat/testdata/` and tested across two turns (`initCount == 1`, exact JSON output parity, side-effect parity, and permission boundary parity). End-to-end controlled registry acquisition (`npm.install` → SRI verification → lockfile generation → `--npm-offline` cache replay) is verified separately against local mock registries in `TestAcceptance440_NoNodeMultiWindowEndToEnd`, `internal/npmpkg`, `internal/cli`, and `internal/mcpserver` tests rather than by re-installing these 10 fixture bundles over the public network during offline runs.

| Root Package | Transitive Pkgs | Entry Mode | Fixture Integrity (SRI + Offline Load) | Importable (`require` / `import`) | Real-Task Passing (vs Node `v26.10.0`) | Known Limitations |
|---|---:|---|---|---|---|---|
| `ms@2.1.3` | 1 | CJS (also ESM `import`) | Yes (fixture archive SRI) | Yes (`require` & `import`) | **PASS** (`cjs_ms_basic`, `cjs_ms_esm_import`, `#438` static `import`) | None observed |
| `picocolors@1.1.1` | 1 | CJS | Yes (fixture archive SRI) | Yes | **PASS** (`cjs_picocolors_basic`) | `process.stdout.isTTY` is always `false`; honors `NO_COLOR`/`FORCE_COLOR` via `process.env` when `--cap env` is enabled |
| `semver@7.8.6` | 1 | CJS | Yes (fixture archive SRI) | Yes | **PASS** (`cjs_semver_ranges`) | None observed |
| `zod@3.25.76` | 1 | Dual (CJS + ESM) | Yes (fixture archive SRI) | Yes (both entries) | **PASS** (`zod_v3_cjs`, `zod_v3_esm`, `#438` static `import`) | None observed |
| `unified@11.0.5` + `remark-parse@11.0.0` | 43 | Pure ESM (`#imports`, `exports`, ESM→CJS `extend`) | Yes (fixture archive SRI) | Yes | **PASS** (`unified_remark_parse`, `#438` static `import`) | Deep pure-ESM graph (43 packages) exercised cleanly |
| `globby@14.1.0` | 24 | Pure ESM + mixed CJS (`fast-glob`, `unicorn-magic`, `merge2`, `ignore`, `@sindresorhus/merge-streams`) | Yes (fixture archive SRI) | Yes | **PASS** (`globby_14_async_gitignore`, `globby_14_permission_denied`) | Respects `HostCaps.FS` and `PathGuard` (`.env`, `.git`, `--confine-workdir`); `child_process` imports link cleanly and fail closed at call time unless `--cap exec` |
| `csv-parse@7.0.3` | 1 | Dual (CJS sync + ESM `Transform` stream) | Yes (fixture archive SRI) | Yes (both entries) | **PASS** (`csv_parse_sync`, `csv_parse_stream`) | Uses `node:stream` `Transform` (`decodeStrings: true` default) + `node:buffer` |
| `yaml@2.9.1` | 1 | Dual (CJS + ESM) | Yes (fixture archive SRI) | Yes | **PASS** (`yaml_and_diff_roundtrip`) | None observed |
| `diff@10.0.1` | 1 | Dual (uses legacy `"./lib/"` trailing-slash `exports`) | Yes (fixture archive SRI) | Yes | **PASS** (`yaml_and_diff_roundtrip`) | Trailing-slash `exports` preserved for CJS compatibility |
| **Total (10 roots)** | **73 unique** | **CJS, Pure ESM, Dual** | **10 / 10 fixtures verified** | **10 / 10** | **12 / 12 PASS + `#438` static `import` PASS** | Zero `node` binary fallback; zero lifecycle scripts; live controlled installer + offline lockfile replay verified separately in `four_surface_test.go` / `internal/npmpkg` |

---

## 2. Node.js Built-in Modules & Globals Support Matrix (`nodestdlib.SupportTable`)

Status legend (matches `nodestdlib.SupportStatus`):
- **`supported`**: Matches expected Node.js semantics.
- **`known_deviation`**: Functional with documented intentional differences (security confinement, single-thread event loop, or subset scope).
- **`permission_denied`**: Always linkable; call fails closed with `ERR_DORO_CAPABILITY_DENIED` / `EACCES` / `EROFS` unless the corresponding `--cap` flag is enabled.
- **`unsupported`**: Intentionally unimplemented; fails closed with a structured error (`ERR_DORO_UNSUPPORTED` / `ERR_METHOD_NOT_IMPLEMENTED`) rather than faking success.

### 2.1 Globals (`globalThis`)

`doro` **never defines `window` or `self`** so dual Node/browser packages (`debug`, `yaml`, `csv-parse`, `picocolors`) reliably take their Node.js branch.

| Global | Status | Notes |
|---|---|---|
| `global` | `supported` | Alias of `globalThis` |
| `Buffer` | `supported` | Provided by `moejs/node` (`FS: nil, Buffer: true`); identical reference to `require("node:buffer").Buffer` and `(await import("node:buffer")).Buffer` |
| `process` | `supported` | Always present even under `--cap none`; `versions.node = "22.0.0"`, `version = "v22.0.0"`, Node `platform` (`win32`/`darwin`/`linux`), `arch`, `cwd()`, `hrtime.bigint()`, `nextTick`, `emitWarning`; `process.env` is empty `{}` without `--cap env` (zero host env exposure) and secret-scrubbed Proxy with `--cap env`; `process.chdir()` requires workspace/`fs` cap |
| `URL`, `URLSearchParams` | `supported` | Identical constructor references to `node:url` (`new URL(...) instanceof url.URL === true`) |
| `AbortController`, `AbortSignal` | `supported` | Includes `AbortSignal.abort()`, `AbortSignal.timeout()`, `AbortSignal.any()`, `throwIfAborted()` |
| `EventTarget`, `Event`, `DOMException` | `supported` | Full listener `{ once, signal }` lifecycle |
| `TextEncoder`, `TextDecoder`, `structuredClone`, `atob`, `btoa`, `queueMicrotask` | `supported` | Native ES/Web runtime built-ins (`TextDecoder` UTF-8) |
| `performance.now()` | `supported` | Monotonic host clock |
| `setTimeout`, `clearTimeout`, `setInterval`, `clearInterval` | `supported` | Managed by `mode` event loop with turn-scoped soft-interrupt cancellation |
| `setImmediate`, `clearImmediate` | `known_deviation` | Scheduled via 0 ms timer queue with cancelable `ref`/`unref`/`hasRef` handle |
| `Error.captureStackTrace` | `known_deviation` | Captures JS stack string |

### 2.2 Built-in Modules (`node:<name>` and bare `<name>`)

All host-registered built-in sources are registered via `StaticRegistry.RegisterBuiltinSource`, guaranteeing **one canonical single-init instance per VM** across both `import ... from "node:<name>"` and `require("node:<name>")` / `require("<name>")`, and preventing untrusted `/node_modules/<name>` packages from hijacking `node:*`.

| Module | Default Status | Capability Gate / Notes |
|---|---|---|
| `node:buffer` | `supported` | Always available via `moejs/node` (`FS: nil, Buffer: true`) |
| `node:fs` / `node:fs/promises` | `supported` (when `--cap fs:read` or `--cap fs` is granted) / not mounted under `--cap none` | **Production mounting (`hostcap.Build`)**: under `--cap none` (`FSNone`), neither `node:fs` nor `node:fs/promises` is registered, so importing them fails at module-load time (unlike `node:child_process`, which stays linkable and denies at call time). Under `--cap fs:read`, both link cleanly and mutating calls fail with `EROFS`. Under `--cap fs`, full read/write is governed by the 8-step `internal/fsbackend` pipeline. Under `--compat-legacy-fs`, bare `fs` resolves to the legacy native `fs` module and only `node:fs/promises` (not `node:fs`) is mounted alongside it. See §3 below. |
| `node:path` (`posix`, `win32`) | `supported` | Full Node.js `resolve`, `join`, `relative`, `dirname`, `basename`, `extname`, `normalize`, `parse`, `format`, `isAbsolute`, `toNamespacedPath`, `sep`, `delimiter` |
| `node:url` | `supported` | `URL`, `URLSearchParams`, `fileURLToPath`, `pathToFileURL`, `urlToHttpOptions`, `format`, legacy `parse`/`resolve` (`known_deviation`) |
| `node:events` | `supported` | `EventEmitter`, static `on` (AsyncIterator + `AbortSignal`), `once` (Promise + `AbortSignal`), `getEventListeners`, `setMaxListeners`, `errorMonitor` |
| `node:stream` | `supported` | `Stream`, `Readable` (`objectMode`, `[Symbol.asyncIterator]`, `filter`/`map`/`take`/`drop`/`toArray`/`reduce`/`from`), `Writable` (`decodeStrings: true` default), `Duplex`, `Transform`, `PassThrough` (**callable both with and without `new`**), `finished`, `pipeline` |
| `node:stream/promises` | `supported` | `finished`, `pipeline` (with `AbortSignal`) |
| `node:stream/web` | `known_deviation` | `TransformStream`, `CountQueuingStrategy`, `ByteLengthQueuingStrategy`, `ReadableStream`, `WritableStream` (subset targeting `csv-parse/stream` & standard pipe workflows) |
| `node:string_decoder` | `supported` | Incremental multi-byte `utf8`, `utf16le`, `base64`, `base64url`, `latin1`, `ascii`, `hex` |
| `node:util` / `node:util/types` | `supported` | `promisify` (`promisify.custom`), `callbackify`, `inspect`, `format`, `formatWithOptions`, `deprecate`, `inherits`, `isDeepStrictEqual`, `stripVTControlCharacters`, `types.*`, `TextEncoder`/`TextDecoder` |
| `node:os` | `known_deviation` | `cpus()` returns `max(runtime.NumCPU(), 1)` virtual entries; `availableParallelism()`, `platform()`, `arch()`, `EOL`, `endianness()`, `type()`, `devNull`, `constants`; `tmpdir()` and `homedir()` are policy-confined (no host home path leak when confined) |
| `node:process` | `supported` | See `process` global above; `chdir()` is `permission_denied` without workspace/`fs`; `exit()` enabled in `doro run` (`RunMode`) and fails closed elsewhere |
| `node:assert` / `node:assert/strict` | `supported` | `AssertionError`, `ok`, `strictEqual`, `notStrictEqual`, `deepStrictEqual`, `notDeepStrictEqual`, `equal`, `notEqual`, `deepEqual`, `notDeepEqual`, `throws`, `doesNotThrow`, `rejects`, `doesNotReject`, `fail`, `ifError`, `match`, `doesNotMatch`, `strict` |
| `node:timers` / `node:timers/promises` | `supported` | `setTimeout`, `clearTimeout`, `setInterval`, `clearInterval`, `setImmediate`, `clearImmediate`; Promise/AsyncGenerator forms support `AbortSignal` |
| `node:child_process` | `permission_denied` / `supported` | Always linkable (for `unicorn-magic`/`globby`). Fails closed with `ERR_DORO_CAPABILITY_DENIED` (0 OS calls) unless `--cap exec`. Under `--cap exec`: enforces `PathGuard` CWD + post-approval TOCTOU re-verify, Windows `ValidateBatchArgs`, `approval.Engine` (non-deadlocking `ERR_DORO_SYNC_APPROVAL_REQUIRED` on sync calls requiring confirmation), `receipts`, `Vault` + `SecretScrubber` (`RedactOverlapping`), and output caps. `fork()` and custom shell paths fail closed with `ERR_DORO_UNSUPPORTED`. |
| `node:tty` | `known_deviation` | `isatty()` always returns `false`; `ReadStream`/`WriteStream` throw `ERR_DORO_UNSUPPORTED` |
| `node:net`, `node:http`, `node:https`, `node:tls`, `node:dgram`, `node:dns`, `node:crypto`, `node:zlib`, `node:worker_threads`, `node:vm`, `node:cluster`, `node:inspector`, `node:sqlite`, `node:test`, `node:sea` | `unsupported` | Not mounted by `nodestdlib`. Never faked. |

---

## 3. Governed Filesystem Boundaries (`#435` `internal/fsbackend`)

Every `node:fs` and `node:fs/promises` call (when mounted with `--cap fs:read` or `--cap fs`) runs through **one non-bypassable 8-step Go pipeline**:
1. `HostCaps.FS` gate (production `hostcap.Build` omits `node:fs`/`node:fs/promises` entirely under `FSNone`, failing at import time; embedded `fsbackend` callers with `FSNone` receive `EACCES`; `FSRead` on write → `EROFS`).
2. `PathGuard` canonical resolution + symlink-hop audit (multi-root `WorkDirs`, `--confine-workdir`, built-in `.env`/`.git`/credential/config/archive protections).
3. `receipts` attempt recording.
4. `approval.Engine` dispatch-time check.
5. Post-approval canonical target TOCTOU re-verification (`!sameResolvedPath` → `ERR_DORO_CONFLICT`).
6. `filediff.Tracker` implicit read-version tracking, external-drift conflict check (`ERR_DORO_CONFLICT`), and baseline capture (Git-safe undo).
7. Bounded OS execution: single-file text/binary writes use atomic temp-file replacement (BOM/CRLF preserved on text writes; binary untouched). Recursive batch operations (`cp(..., { recursive: true })`, `rm(..., { recursive: true })`) process entries incrementally and may leave partial on-disk state if a later entry fails a size/count cap or conflict check — inspect receipts and disk state before retrying.
8. Mutation receipt & diff recording.

### Supported Operations vs Explicit Boundaries

| Surface | Supported APIs | Explicit Fail-Closed Boundaries |
|---|---|---|
| **Promises (`node:fs/promises`)** | `readFile`, `writeFile`, `appendFile`, `readdir` (`withFileTypes`, `recursive`), `stat`, `lstat`, `realpath`, `readlink`, `access`, `mkdir` (`recursive`), `rmdir`, `unlink`, `rm` (`recursive`, `force`), `rename`, `copyFile`, `cp`, `glob` (AsyncIterable) | File size hard cap **32 MiB** (`EFBIG`, never silently truncated); `readdir` entry cap (`ERR_FS_TOO_MANY_ENTRIES`); `open`, `FileHandle`, `symlink`, `link`, `chmod`, `chown`, `utimes`, `truncate`, `watch` throw **`ERR_METHOD_NOT_IMPLEMENTED`** |
| **Callback (`node:fs`)** | Callback forms of all operations above + `exists` | Same pipeline & caps as Promises |
| **Sync (`node:fs`)** | `readFileSync`, `writeFileSync`, `appendFileSync`, `readdirSync`, `statSync`, `lstatSync`, `realpathSync`, `readlinkSync`, `accessSync`, `existsSync`, `mkdirSync`, `rmdirSync`, `unlinkSync`, `rmSync`, `renameSync`, `copyFileSync`, `cpSync`, `globSync` | **Non-blocking approval invariant**: `*Sync` calls NEVER invoke an interactive `Decider` or block the JS event loop. Under `ModeYOLO` (or in-workspace safe reads under `ModeMutating`) they run directly; under `ModeReadOnly` writes return `EROFS`; whenever interactive confirmation would be required, they fail closed immediately with **`ERR_DORO_SYNC_APPROVAL_REQUIRED`** (`EACCES`, 0 disk writes) |
| **Legacy Collision Guard** | `fs.read("path")`, `fs.write("path", "text")` | Detects legacy string-first doro calls and throws `TypeError` (`ERR_INVALID_ARG_TYPE`) with migration hint (`fs.promises.readFile` / `writeFile` or `--compat-legacy-fs`) |

> **Honest Non-OS-Sandbox Notice**: `PathGuard` and `internal/fsbackend` govern in-process JS host APIs (`node:fs`, `doro/edit`, `doro/grep`, `process.chdir`, `child_process` CWD). They are **not an operating-system sandbox**: once `--cap exec` is enabled (including `--cap fs:read,exec`), launched OS subprocesses can access host files and network according to OS user permissions.

---

## 4. Custom Tool Convergence (`#436`)

- **Standard FS first**: Use `node:fs/promises` + `node:path` for file I/O. Global `fs` and `glob` shortcuts are retired under default mode so Node scripts run without collision.
- **High-leverage optional doro helpers** (separate from `node:fs`, backed by the exact same 8-step safety pipeline):
  - `doro/edit` (`--cap fs` required): `edit(path, { target, replacement, replaceAll?, edits?, expectedVersion?, dryRun? })` — rejects 0-match (`ERR_DORO_EDIT_NO_MATCH`) and ambiguous multi-match (`ERR_DORO_EDIT_AMBIGUOUS`), validates multi-hunk edits atomically, preserves UTF-8 BOM/CRLF, and checks external drift.
  - `doro/grep` (`--cap fs:read`+ required): `grep(pattern, { path?, glob?, regex?, ignoreCase?, context?, mode?, limit?, offset? })` — streaming Go scan honoring `.gitignore` and `PathGuard` sensitive-path skipping, skipping binaries, bounded output with `source_warnings`.
- **Session-level diff & undo**: `await session.diff(path?)` and `await session.undo(path?)` inspect unified diffs and roll back tracked mutations (replacing legacy `fs.diff()`).
- **Explicit rollback switch**: Pass `--compat-legacy-fs` (or `compat_legacy_fs: true`) if existing scripts still require legacy `fs.read` / `fs.write` / `fs.edit` / `fs.grep` / `fs.list` / `fs.diff` globals. See [Upgrade and Rollback Guide](upgrade-and-rollback.md).

---

## 5. ESM, CJS Interop, Interactive Static `import` (`#438`) & Async Cancellation (`#432`)

- **Unified Virtual Resolver (`#430`)**: Supports `package.json` `"exports"` (exact, `*` wildcards with `PATTERN_KEY_COMPARE`, conditional exports in JSON declaration order, fallback arrays, `null` blocking, legacy trailing-slash `./lib/`), `"imports"` (`#...`), `"type": "module"|"commonjs"`, `.mjs`/`.cjs`/`.json`, erasable `.ts`/`.mts`, and multi-version `/pkg/<registry>/<name>@<ver>-<sri>/` isolation with phantom-dependency blocking.
- **Single-Init & Cycles (`#433`)**:
  - A CJS module loaded via both `require()` and `import()` initializes strictly once per VM.
  - Dual-entry packages resolving to separate CJS and ESM files instantiate separately per Node.js spec and remain isolated across windows.
  - Synchronous `require()` of synchronous ESM returns the live namespace; synchronous `require()` of an ESM graph containing top-level `await` (direct or transitive) is rejected BEFORE evaluation with **`ERR_REQUIRE_ASYNC_MODULE`** suggesting `await import(...)`.
  - Missing named exports on CJS imported from ESM produce Node-style default-import guidance (`import pkg from '<spec>'; const { <name> } = pkg;`).
- **Interactive Top-Level Static `import` (`#438`)**:
  - Interactive turns accept top-level `import d from "m"`, `import { a, b as c } from "m"`, `import d, { a } from "m"`, `import * as ns from "m"`, and `import "m"` alongside top-level `return`, `await`, trailing expressions, and `_`/`_n`.
  - Bindings are **true read-only live bindings** backed by the ESM namespace (`ns[exportName]`): updates inside the module are immediately visible in the same turn and across later turns; reassigning an imported identifier throws `TypeError("Assignment to constant variable.")`.
  - All imports in a turn resolve and commit atomically (zero partial bindings on error).
  - **Archive limitation**: Live import bindings are reported as non-restorable (`live_import_binding`) in `session.archive()` / `InspectBindings` — re-run the `import` statement after cold archive wake-up.
- **Cooperative Cancel vs Hard Interrupt (`#432`)**:
  - Soft interruption (Ctrl+C or turn `timeout_ms`) cooperatively cancels awaiting turns and `async` functions inside ESM modules without destroying the VM or losing unrelated variables/modules (`initCount` remains `1`).
  - Hard interruption during a CPU-bound top-level `await` stops that module permanently in the current VM; subsequent imports honestly report MoeJS's `its evaluation was interrupted` diagnostic with an actionable `session.reset()` hint (other healthy modules and variables remain usable).

---

## 6. Controlled npm Package Acquisition (`#40` / `#41` / `#437`)

- **No lifecycle scripts, no native addons**: Packages with `preinstall`/`install`/`postinstall`/`prepare`, `hasInstallScript: true`, `gypfile: true`, or `.node` binaries are rejected.
- **SRI-before-extract**: Compressed tarballs are verified against `sha512` (or `sha256`/`sha1` fallback) in constant time before decompression or writing any file; symlinks, hardlinks, path traversal, case-insensitive collisions, and zip bombs fail closed with zero disk artifacts.
- **Private registry isolation**: Configured private scopes and patterns never query or fall back to the public npm registry (`0` public hits — enforced even when a caller explicitly specifies `registryId: "default"` in `npm.search`); cross-origin tarball URLs on private registries are rejected; auth tokens are read from env vars at request time only and never written to lockfiles, cache metadata, receipts, or errors.
- **Multi-version lockfile & offline replay**: `doro-lock.json` pins exact resolved instances so conflicting transitive versions coexist cleanly and `--npm-offline` replays strictly from verified local cache (per-file SHA-256 verified at both mount time and every subsequent module read — failing closed with `ErrLockCorrupt` if a cached file is modified or removed after mount — plus kernel `os.OpenRoot` confinement) with zero network access and zero silent upgrades.
- **Independent runtime capabilities**: Approving `npm.install(...)` authorizes package acquisition only and **never** grants `fs`, `exec`, or `env` capabilities.
