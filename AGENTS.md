# doro Development Guidelines

## Repository Structure

This repository contains three Go modules linked via local `replace` directives:

- **Root module** (`github.com/klarkxy/doro`, `go.mod`): CLI, MCP, ACP, TUI, presets, host manager, and verification suites.
- **Runtime module** (`github.com/klarkxy/doro/mode`, `mode/go.mod`): Embedded pure-Go JavaScript window runtime.
- **Desktop module** (`github.com/klarkxy/doro/desktop`, `desktop/go.mod`): Standalone desktop GUI module (validated via `.github/workflows/desktop.yml` on Windows; intentionally excluded from `golangci-lint` in CI and pre-commit for now, while `gofmt` still applies).

### Dependency Guardrails

- Do **not** add linter or tool directives to `go.mod`, `mode/go.mod`, or `desktop/go.mod`.
- `mode/go.mod` enforces a strict dependency allowlist in `.github/workflows/ci.yml` (`github.com/MoeForge/moejs` as the sole direct dependency, plus indirect `github.com/MoeForge/moego`).
- Root CLI packages must not import `moejs` or `moego` directly; keep all engine bindings inside `mode/internal/engine`.
- Keep this root `AGENTS.md` separate from `integrations/doro-plugin/rules/AGENTS.md` (which defines runtime `run_code` routing rules for the bundled agent plugin).

## Local Verification Commands

Run these checks before committing or opening a pull request (`golangci-lint` applies to the root and `mode/` modules; `desktop/` is verified separately via `go vet` / `go test` and `.github/workflows/desktop.yml`):

```sh
# 1. Formatting (must produce empty output across all modules)
gofmt -l .
# To auto-format:
gofmt -w .

# 2. Static linting (root and mode modules; desktop/ is excluded)
golangci-lint run ./...
(cd mode && golangci-lint run --config=../.golangci.yml ./...)

# 3. Vet (default and debug build tags)
go vet ./...
go vet -tags debug ./...
(cd mode && go vet ./...)
(cd desktop && go vet ./...)

# 4. Tests with race detector (on Windows, where -race requires CGO, run the non-race root command below)
go test -race -count=1 ./...
go test -tags debug -race -count=1 ./...
(cd mode && go test -race -count=1 ./...)
(cd desktop && go test -count=1 ./...)
# Windows (without CGO / -race; excludes ./verify/...):
go test -count=1 . ./examples/... ./internal/...
```

## Pre-Commit Hooks

Install [pre-commit](https://pre-commit.com/) hooks to run `gofmt` (all staged Go files) and `golangci-lint` (root and `mode/` modules; `desktop/` is intentionally excluded) automatically on commit:

```sh
pre-commit install
```
