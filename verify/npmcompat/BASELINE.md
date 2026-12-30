# `#429` Real npm Compatibility Baseline (`verify/npmcompat`)

This directory houses the offline-reproducible npm compatibility fixture corpus and differential test harness comparing reference **Node.js `v26.10.0`** (run in a completely separate subprocess, or replayed from recorded `testdata/golden.json` when `node` is absent) against **`doro`'s persistent `mode.Session`** (with zero Node.js runtime fallback).

---

## 1. Fixture Corpus (`testdata/`)

All fixtures contain **100% unmodified** packages fetched from the public npm registry (`npm 11.10.0`, `--ignore-scripts`), packed as deterministic `.tar.gz` archives verified by constant-time **SRI `sha512`** before extraction.

| Fixture | Category | Root Packages | Transitive Pkgs | Archive Size | Archive SRI (`sha512`) |
|---|---|---|---:|---:|---|
| `cjs-small` | Small pure-CJS | `ms@2.1.3`, `picocolors@1.1.1`, `semver@7.8.6` | 3 | 37.4 KB | See `testdata/manifest.json` |
| `zod-v3` | Dual-entry schema | `zod@3.25.76` | 1 | 517.1 KB | See `testdata/manifest.json` |
| `unified-remark` | Pure-ESM Markdown AST (`#imports`) | `unified@11.0.5`, `remark-parse@11.0.0` | 43 | 308.5 KB | See `testdata/manifest.json` |
| `globby-14` | Mixed ESM+CJS+fs+path+async | `globby@14.1.0` | 24 | 180.9 KB | See `testdata/manifest.json` |
| `csv-parse` | Dual-entry sync + stream | `csv-parse@7.0.3` | 1 | 301.3 KB | See `testdata/manifest.json` |
| `data-dev` | Dual-entry YAML + unified diff | `yaml@2.9.1`, `diff@10.0.1` | 2 | 347.8 KB | See `testdata/manifest.json` |
| **Total** | **6 fixture sets** | **10 root packages** | **73 unique** | **1.65 MB** | **0 lifecycle scripts; 100% MIT/ISC/BSD-3-Clause** |

See [`testdata/THIRD_PARTY_LICENSES.md`](testdata/THIRD_PARTY_LICENSES.md) for the complete license table and distribution policy (test-only fixtures; never bundled in `doro` release binaries).

---

## 2. Recorded Wave-1 Baseline (`ea82c1df`, pre-`#430`–`#435`)

Measured with `go test -v -count=1 ./verify/npmcompat/...` in both live Node `v26.10.0` parity mode and pure offline mode (`DORO_NPMCOMPAT_OFFLINE=1`).

- **Overall Wave-1 Score**: **3 / 12 PASS** (exact Turn 1 + Turn 2 output parity, side-effect parity, and `initCount == 1`)
- **Failure Bucket Breakdown**:
  - `fetch`: **0**
  - `resolve`: **0** (masked behind `link` on ESM cases)
  - `link`: **6** (all ESM / dynamic `import()` cases)
  - `missing_builtin`: **3** (`process` global, `Buffer` global, `process` module under default caps)
  - `runtime`: **0**
  - `permission`: **0** (`globby_14_permission_denied` hits `link` before reaching FS boundary)

| Case ID | Fixture | Entry Mode | Node Oracle | `doro` Wave-1 Status | Failure Bucket | Recorded First Failure Point | Unlocked By |
|---|---|---|---|---|---|---|---|
| `cjs_ms_basic` | `cjs-small` | `cjs` | PASS (`init=1`) | **PASS** | — | — | Already green (`#19`/`#350`) |
| `cjs_semver_ranges` | `cjs-small` | `cjs` | PASS (`init=1`) | **PASS** | — | — | Already green (`#19`/`#350`) |
| `zod_v3_cjs` | `zod-v3` | `cjs` | PASS (`init=1`) | **PASS** | — | — | Already green (`#19`/`#350`) |
| `cjs_picocolors_basic` | `cjs-small` | `cjs` | PASS (`init=1`) | GAP | `missing_builtin` | `ReferenceError: process is not defined` (`picocolors.js:1:9`) | `#434` (global `process`) |
| `csv_parse_sync` | `csv-parse` | `dual` | PASS (`init=1`) | GAP | `missing_builtin` | `ReferenceError: Buffer is not defined` (`csv-parse/dist/cjs/sync.cjs:1044:9`) | `#431`/`#434` (`moejs/node` `Buffer`) |
| `yaml_and_diff_roundtrip` | `data-dev` | `dual` | PASS (`init=1`) | GAP | `missing_builtin` | `module "process" is unavailable in this window` (`yaml/dist/compose/composer.js:3:20`) | `#434` (`node:process` / bare `process`) |
| `cjs_ms_esm_import` | `cjs-small` | `esm` | PASS (`init=1`) | GAP | `link` | `syntax_error: dynamic import() is not supported` | `#431`, `#433` |
| `zod_v3_esm` | `zod-v3` | `esm` | PASS (`init=1`) | GAP | `link` | `syntax_error: dynamic import() is not supported` | `#430`, `#431` |
| `unified_remark_parse` | `unified-remark` | `esm` | PASS (`init=1`) | GAP | `link` | `syntax_error: dynamic import() is not supported` *(next: `#imports` in `vfile`, ESM→CJS `extend`, `node:path`/`process`/`url`)* | `#430`, `#431`, `#433`, `#434` |
| `globby_14_async_gitignore` | `globby-14` | `esm` | PASS (`init=1`, side-effect verified) | GAP | `link` | `syntax_error: dynamic import() is not supported` *(next: `fs`/`fs/promises`, `path`, `os`, `events`, `stream`, `stream/promises`, `url`, `util`, linkable `child_process`, `process.versions.node`)* | `#430`, `#431`, `#433`, `#434`, `#435` |
| `globby_14_permission_denied` | `globby-14` | `esm` | PASS (Node has OS FS) | GAP | `link` | `syntax_error: dynamic import() is not supported` *(target: PASS via `BucketPermission` refusal under `HostCaps=none`)* | `#430`, `#431`, `#434`, `#435` |
| `csv_parse_stream` | `csv-parse` | `esm` | PASS (`init=1`) | GAP | `link` | `syntax_error: dynamic import() is not supported` *(next: `stream.Transform`, `Buffer`)* | `#430`, `#431`, `#434` |

---

## 3. Wave-3 Integrated Results (`feat/428-integration`, `#430`–`#439`)

After integrating `#430` (unified resolver), `#431`/`#432` (MoeJS native ESM + `node:buffer` + async/TLA), `#433` (full ESM↔CJS interop, cycles, sync `require(esm)` / TLA guard), `#434` (`internal/nodestdlib`), `#435`/`#436` (`internal/fsbackend`), and `#438` (interactive live top-level `import`), **all 12 / 12 real unmodified npm cases PASS** against both live **Node.js `v26.10.0`** and offline `testdata/golden.json` (zero Node.js fallback in `doro`), plus `TestNPMCompat_InteractiveStaticImport438` verifying top-level static `import` directly on unmodified `zod`, `unified`, `remark-parse`, and `ms`.

- **Overall Wave-3 Score**: **12 / 12 PASS** (exact Turn 1 + Turn 2 JSON parity, side-effect parity, `initCount == 1`, and `BucketPermission` enforcement on `globby_14_permission_denied`)
- **Failure Bucket Breakdown**: `fetch: 0`, `resolve: 0`, `link: 0`, `missing_builtin: 0`, `runtime: 0`, `permission: 0` (gaps eliminated across all 6 buckets!)
- **Real Integration Fixes Discovered & Resolved by the Corpus**:
  1. `mode.StaticRegistry.RegisterBuiltinSource` + `LookupBuiltinSource` + pre-init of host `node:*` CJS wrappers for ESM named exports (`node:fs`, `node:fs/promises`, `node:path`, `node:stream`, `node:child_process`, etc.) without allowing `/node_modules/` hijacking.
  2. Per-VM `esmLoader.resolvedCache` so repeat `await import(...)` hits across turns do not re-read `SourceLoader` (`initCount == 1`).
  3. `node:stream` `Writable`/`Transform` `decodeStrings` default (`true`) converting string chunks to `Buffer` before `_transform` (`csv-parse@7.0.3` streaming).
  4. Native ES module `async`/`await`/`for await` wrapping via `rewriteESMModuleSource` + `gateAwait` `esmEvalScope` fallback so multi-`await` async functions inside npm ESM packages (`globby@14.1.0`) preserve turn execution scope & cancellation across microtasks.
  5. Windows `ERROR_INVALID_NAME` / `ERROR_BAD_PATHNAME` / `ERROR_FILENAME_EXCED_RANGE` -> `ENOENT` parity in `internal/pathguard` and `internal/fsbackend` matching Node.js/libuv when `globby` calls `stat()` on glob patterns like `**/*.js`.

---

## 4. Running the Harness

```bash
# Default: runs live Node.js oracle (if `node` is on PATH) and verifies exact
# parity with testdata/golden.json, then runs all 12 cases inside doro.
go test -v -count=1 ./verify/npmcompat/...

# Pure offline mode (skips Node subprocess even if `node` is installed; replays
# testdata/golden.json directly):
DORO_NPMCOMPAT_OFFLINE=1 go test -v -count=1 ./verify/npmcompat/...

# Regenerate testdata/golden.json from local reference Node.js after adding cases:
DORO_NPMCOMPAT_UPDATE_GOLDEN=1 go test -v -count=1 ./verify/npmcompat/...
```

## 4. Failure Classification Contract (`#429`)

Every non-passing `doro` outcome is deterministically mapped to one of 6 mutually exclusive buckets by `ClassifyFailure`:

1. **`fetch`** — Archive missing, SRI `sha512` mismatch, or hardened tarball/gzip extraction error.
2. **`resolve`** — Specifier/subpath resolution error (`ErrModuleNotFound` non-builtin, `exports`/`imports` rejection, invalid specifier).
3. **`link`** — Unsupported module format (`.mjs` / `"type":"module"`), `dynamic import()` rejected, ESM syntax/export binding error.
4. **`missing_builtin`** — Missing `node:*` or bare Node built-in module, or missing Node global (`Buffer`, `process`, `URL`, `setImmediate`, etc.).
5. **`permission`** — `HostCaps` / `PathGuard` / `EACCES` / `EROFS` / capability boundary denial.
6. **`runtime`** — Execution error (`TypeError`, wrong output/side-effect diff vs Node oracle, module init count drift, timeout/interrupt).
