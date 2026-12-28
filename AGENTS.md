# doro Development Guidelines

## Repository Structure

This repository contains two Go modules linked via a local `replace` directive in the root `go.mod`:

- **Root module** (`github.com/klarkxy/doro`, `go.mod`): CLI, MCP, ACP, TUI, presets, host manager, and verification suites.
- **Runtime module** (`github.com/klarkxy/doro/mode`, `mode/go.mod`): Embedded pure-Go JavaScript window runtime.

### Dependency Guardrails

- Do **not** add linter or tool directives to `go.mod` or `mode/go.mod`.
- `mode/go.mod` enforces a strict dependency allowlist in `.github/workflows/ci.yml` (`github.com/MoeForge/moejs` as the sole direct dependency, plus indirect `github.com/MoeForge/moego`).
- Root CLI packages must not import `moejs` or `moego` directly; keep all engine bindings inside `mode/internal/engine`.
- Keep this root `AGENTS.md` separate from `integrations/doro-plugin/rules/AGENTS.md` (which defines runtime `run_code` routing rules for the bundled agent plugin).

## Local Verification Commands

Run these checks across **both** modules before committing or opening a pull request:

```sh
# 1. Formatting (must produce empty output)
gofmt -l .
# To auto-format:
gofmt -w .

# 2. Static linting (run separately per module)
golangci-lint run ./...
(cd mode && golangci-lint run --config=../.golangci.yml ./...)

# 3. Vet (default and debug build tags)
go vet ./...
go vet -tags debug ./...
(cd mode && go vet ./...)

# 4. Tests with race detector
go test -race -count=1 ./...
go test -tags debug -race -count=1 ./...
(cd mode && go test -race -count=1 ./...)
```

## Pre-Commit Hooks

Install [pre-commit](https://pre-commit.com/) hooks to run `gofmt` and `golangci-lint` automatically on staged Go files:

```sh
pre-commit install
```
