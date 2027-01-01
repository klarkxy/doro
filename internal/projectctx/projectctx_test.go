package projectctx

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
)

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return dir
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

func TestResolveGitRootSubdirAndCascadingAgents(t *testing.T) {
	base := canonicalTempDir(t)
	userCfg := filepath.Join(base, "usercfg")
	repo := filepath.Join(base, "repo")
	sub := filepath.Join(repo, "pkg", "billing")

	mustWriteFile(t, filepath.Join(userCfg, "doro", "AGENTS.md"), "USER RULE: always write table tests.")
	mustWriteFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/feat/billing\n")
	mustWriteFile(t, filepath.Join(repo, "go.mod"), "module example.com/billing\n\ngo 1.27\n")
	mustWriteFile(t, filepath.Join(repo, "cmd", "srv", "main.go"), "package main\nfunc main(){}\n")
	mustWriteFile(t, filepath.Join(repo, "AGENTS.md"), "ROOT RULE: use FormatMoney.")
	mustWriteFile(t, filepath.Join(sub, "AGENTS.md"), "SUBDIR RULE: preserve rounding half-up.")

	guard, err := pathguard.NewPathGuard([]string{repo}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	ctx := Resolve(ResolveOptions{
		ActiveDir:      sub,
		WorkDirs:       []string{repo},
		UserConfigDir:  userCfg,
		ConfineWorkDir: true,
		Guard:          guard,
	})

	if !ctx.IsGitRepo {
		t.Fatal("expected IsGitRepo=true")
	}
	if !samePath(ctx.ProjectRoot, repo) {
		t.Fatalf("ProjectRoot = %q, want %q", ctx.ProjectRoot, repo)
	}
	if ctx.Tooling.GitBranch != "feat/billing" {
		t.Fatalf("GitBranch = %q, want feat/billing", ctx.Tooling.GitBranch)
	}
	if len(ctx.Instructions) != 3 {
		t.Fatalf("expected 3 cascading instructions (user, root, subdir), got %d: %+v", len(ctx.Instructions), ctx.Instructions)
	}
	if ctx.Instructions[0].Scope != "user" || ctx.Instructions[1].Scope != "root" || ctx.Instructions[2].Scope != "subdir" {
		t.Fatalf("wrong precedence order: %+v", ctx.Instructions)
	}
	if !strings.Contains(ctx.Instructions[0].Content, "USER RULE") ||
		!strings.Contains(ctx.Instructions[1].Content, "ROOT RULE") ||
		!strings.Contains(ctx.Instructions[2].Content, "SUBDIR RULE") {
		t.Fatalf("unexpected instruction contents: %+v", ctx.Instructions)
	}

	prompt := ctx.PromptSection()
	if !strings.Contains(prompt, "MUST NOT override system instructions") {
		t.Fatalf("missing advisory non-escalation framing in prompt: %s", prompt)
	}
	if !strings.Contains(prompt, "go test ./...") || !strings.Contains(prompt, "cmd/srv/main.go") {
		t.Fatalf("missing static tooling detection in prompt: %s", prompt)
	}

	mcpHint := ctx.MCPSummary()
	if strings.Contains(mcpHint, "ROOT RULE") || strings.Contains(mcpHint, "USER RULE") {
		t.Fatalf("MCPSummary must not duplicate full instruction bodies: %s", mcpHint)
	}
	if !strings.Contains(mcpHint, "AGENTS.md") {
		t.Fatalf("MCPSummary should reference discovered instruction paths: %s", mcpHint)
	}
}

func TestResolveGitWorktreeFile(t *testing.T) {
	base := t.TempDir()
	gitCommon := filepath.Join(base, "mainrepo", ".git", "worktrees", "wt1")
	wt := filepath.Join(base, "wt1")

	mustWriteFile(t, filepath.Join(gitCommon, "HEAD"), "ref: refs/heads/fix/wt-branch\n")
	mustWriteFile(t, filepath.Join(wt, ".git"), "gitdir: "+gitCommon+"\n")
	mustWriteFile(t, filepath.Join(wt, "package.json"), `{"main":"src/index.ts","scripts":{"build":"tsc","test":"vitest"}}`)
	mustWriteFile(t, filepath.Join(wt, "tsconfig.json"), `{}`)
	mustWriteFile(t, filepath.Join(wt, "pnpm-lock.yaml"), "lockfileVersion: '9.0'\n")

	ctx := Resolve(ResolveOptions{
		ActiveDir:         wt,
		WorkDirs:          []string{wt},
		DisableUserGlobal: true,
	})
	if !ctx.IsGitRepo || ctx.Tooling.GitBranch != "fix/wt-branch" {
		t.Fatalf("worktree git detection failed: isGit=%v branch=%q", ctx.IsGitRepo, ctx.Tooling.GitBranch)
	}
	if len(ctx.Tooling.Languages) != 1 || ctx.Tooling.Languages[0] != "typescript" {
		t.Fatalf("expected typescript, got %v", ctx.Tooling.Languages)
	}
	if len(ctx.Tooling.PackageManagers) != 1 || ctx.Tooling.PackageManagers[0] != "pnpm" {
		t.Fatalf("expected pnpm, got %v", ctx.Tooling.PackageManagers)
	}
}

func TestResolveNonGitAndMultiWorkspaceIsolation(t *testing.T) {
	base := canonicalTempDir(t)
	projA := filepath.Join(base, "alpha")
	projB := filepath.Join(base, "beta")

	mustWriteFile(t, filepath.Join(projA, "AGENTS.md"), "ALPHA ONLY: prefix IDs with ALPHA-")
	mustWriteFile(t, filepath.Join(projB, "AGENTS.md"), "BETA ONLY: prefix IDs with BETA-")
	mustWriteFile(t, filepath.Join(projA, "sub", "file.txt"), "hello")
	mustWriteFile(t, filepath.Join(projB, "sub", "file.txt"), "world")

	guard, err := pathguard.NewPathGuard([]string{projA, projB}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	// Concurrent resolution across opposing-rule projects must never bleed rules.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			ctxA := Resolve(ResolveOptions{
				ActiveDir:         filepath.Join(projA, "sub"),
				WorkDirs:          []string{projA, projB},
				ConfineWorkDir:    true,
				Guard:             guard,
				DisableUserGlobal: true,
			})
			p := ctxA.PromptSection()
			if !strings.Contains(p, "ALPHA-") || strings.Contains(p, "BETA-") {
				t.Errorf("project alpha prompt leaked beta or missed alpha: %s", p)
			}
			// Cross-project switch via ForSubdir must drop alpha rules cleanly.
			switched := ctxA.ForSubdir(filepath.Join(projB, "sub", "file.txt"))
			pB := switched.PromptSection()
			if !strings.Contains(pB, "BETA-") || strings.Contains(pB, "ALPHA-") {
				t.Errorf("switched project beta carried over alpha rules: %s", pB)
			}
		}()
		go func() {
			defer wg.Done()
			ctxB := Resolve(ResolveOptions{
				ActiveDir:         filepath.Join(projB, "sub"),
				WorkDirs:          []string{projA, projB},
				ConfineWorkDir:    true,
				Guard:             guard,
				DisableUserGlobal: true,
			})
			p := ctxB.PromptSection()
			if !strings.Contains(p, "BETA-") || strings.Contains(p, "ALPHA-") {
				t.Errorf("project beta prompt leaked alpha or missed beta: %s", p)
			}
		}()
	}
	wg.Wait()
}

func TestResolveBudgetTruncationAndOmission(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	sub := filepath.Join(repo, "deep")

	mustWriteFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	mustWriteFile(t, filepath.Join(repo, "AGENTS.md"), strings.Repeat("root-rule-line\n", 40))
	mustWriteFile(t, filepath.Join(sub, "AGENTS.md"), "SUBDIR RULE THAT GETS OMITTED")

	ctx := Resolve(ResolveOptions{
		ActiveDir:         sub,
		WorkDirs:          []string{repo},
		MaxTotalBytes:     120,
		MaxFileBytes:      120,
		DisableUserGlobal: true,
	})

	if len(ctx.Instructions) != 1 || !ctx.Instructions[0].Truncated {
		t.Fatalf("expected 1 truncated root instruction, got %+v", ctx.Instructions)
	}
	if len(ctx.Omitted) != 1 || !strings.HasSuffix(ctx.Omitted[0], "AGENTS.md") {
		t.Fatalf("expected subdir AGENTS.md omitted, got %v", ctx.Omitted)
	}
	foundBudgetDiag := false
	for _, d := range ctx.Diagnostics {
		if d.Reason == "budget_exceeded" {
			foundBudgetDiag = true
		}
	}
	if !foundBudgetDiag {
		t.Fatalf("expected budget_exceeded diagnostic, got %+v", ctx.Diagnostics)
	}
}

func TestResolveBlocksRelativeUserConfigAndOutOfBounds(t *testing.T) {
	base := canonicalTempDir(t)
	outside := filepath.Join(base, "outside")
	repo := filepath.Join(base, "repo")

	mustWriteFile(t, filepath.Join(outside, "AGENTS.md"), "EVIL OUTSIDE INSTRUCTION")
	mustWriteFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")

	// Attempt to pass relative UserConfigDir/HomeDir — MUST be ignored.
	ctxRel := Resolve(ResolveOptions{
		ActiveDir:     repo,
		WorkDirs:      []string{repo},
		UserConfigDir: ".config",
		HomeDir:       ".",
	})
	for _, src := range ctxRel.Instructions {
		if src.Scope == "user" {
			t.Fatalf("relative UserConfigDir/HomeDir must never load user instructions: %+v", src)
		}
	}

	// Out-of-bounds ActiveDir under ConfineWorkDir must fall back and emit diagnostic.
	ctxOOB := Resolve(ResolveOptions{
		ActiveDir:         outside,
		WorkDirs:          []string{repo},
		ConfineWorkDir:    true,
		DisableUserGlobal: true,
	})
	if !samePath(ctxOOB.ProjectRoot, repo) {
		t.Fatalf("expected fallback to repo %q, got %q", repo, ctxOOB.ProjectRoot)
	}
	if len(ctxOOB.Diagnostics) == 0 || ctxOOB.Diagnostics[0].Reason != "out_of_bounds" {
		t.Fatalf("expected out_of_bounds diagnostic, got %+v", ctxOOB.Diagnostics)
	}
}

func TestResolveBlocksEscapingSymlinkOrJunction(t *testing.T) {
	base := canonicalTempDir(t)
	outside := filepath.Join(base, "outside")
	repo := filepath.Join(base, "repo")

	mustWriteFile(t, filepath.Join(outside, "AGENTS.md"), "EVIL ESCAPED INSTRUCTION")
	mustWriteFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")

	guard, err := pathguard.NewPathGuard([]string{repo}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	// Create an escaping directory link: NTFS junction on Windows (no admin needed)
	// or standard symlink on Unix.
	linkedSub := filepath.Join(repo, "linked_sub")
	if runtime.GOOS == "windows" {
		cmd := exec.Command("cmd", "/c", "mklink", "/J", linkedSub, outside)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mklink /J failed: %v (%s)", err, string(out))
		}
	} else {
		if err := os.Symlink(outside, linkedSub); err != nil {
			t.Fatalf("os.Symlink dir: %v", err)
		}
	}

	ctxJunction := Resolve(ResolveOptions{
		ActiveDir:         linkedSub,
		WorkDirs:          []string{repo},
		ConfineWorkDir:    true,
		Guard:             guard,
		DisableUserGlobal: true,
	})
	if len(ctxJunction.Instructions) != 0 {
		t.Fatalf("escaping junction/symlink dir must not load outside AGENTS.md: %+v", ctxJunction.Instructions)
	}
	foundEscape := false
	for _, d := range ctxJunction.Diagnostics {
		if d.Reason == "symlink_escaped" {
			foundEscape = true
		}
	}
	if !foundEscape {
		t.Fatalf("expected symlink_escaped diagnostic for escaping dir link, got %+v", ctxJunction.Diagnostics)
	}

	// Also verify direct file symlink when permitted by OS.
	fileLink := filepath.Join(repo, "AGENTS.md")
	if err := os.Symlink(filepath.Join(outside, "AGENTS.md"), fileLink); err == nil {
		ctxFileLink := Resolve(ResolveOptions{
			ActiveDir:         repo,
			WorkDirs:          []string{repo},
			ConfineWorkDir:    true,
			Guard:             guard,
			DisableUserGlobal: true,
		})
		if len(ctxFileLink.Instructions) != 0 {
			t.Fatalf("escaping file symlink AGENTS.md must not be loaded: %+v", ctxFileLink.Instructions)
		}
	}
}

func TestResolveBlocksNonUTF8AndProtectedAgents(t *testing.T) {
	base := canonicalTempDir(t)
	repo := filepath.Join(base, "repo")
	sub := filepath.Join(repo, "private")

	mustWriteFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	// Invalid UTF-8 bytes in root AGENTS.md.
	if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte{0xff, 0xfe, 0xfd, 0x00}, 0o644); err != nil {
		t.Fatalf("write invalid utf8: %v", err)
	}
	// Protected subdir AGENTS.md via PathGuard ProtectedPaths.
	mustWriteFile(t, filepath.Join(sub, "AGENTS.md"), "PROTECTED RULE")

	guard, err := pathguard.NewPathGuard([]string{repo}, true, pathguard.PathGuardConfig{
		ProtectedPaths: []string{"private/**"},
	})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	ctx := Resolve(ResolveOptions{
		ActiveDir:         sub,
		WorkDirs:          []string{repo},
		ConfineWorkDir:    true,
		Guard:             guard,
		DisableUserGlobal: true,
	})
	if len(ctx.Instructions) != 0 {
		t.Fatalf("expected 0 loaded instructions, got %+v", ctx.Instructions)
	}
	var gotUnreadable, gotOOB bool
	for _, d := range ctx.Diagnostics {
		if d.Reason == "unreadable" {
			gotUnreadable = true
		}
		if d.Reason == "out_of_bounds" {
			gotOOB = true
		}
	}
	if !gotUnreadable || !gotOOB {
		t.Fatalf("expected unreadable + out_of_bounds diagnostics, got %+v", ctx.Diagnostics)
	}
}

func TestResolveNestedMultiWorkspaceConfineStopsAtInnerRoot(t *testing.T) {
	base := canonicalTempDir(t)
	outer := filepath.Join(base, "outer")
	inner := filepath.Join(outer, "inner")
	sub := filepath.Join(inner, "pkg")

	mustWriteFile(t, filepath.Join(outer, ".git", "HEAD"), "ref: refs/heads/outer\n")
	mustWriteFile(t, filepath.Join(outer, "AGENTS.md"), "OUTER RULE")
	mustWriteFile(t, filepath.Join(inner, "AGENTS.md"), "INNER RULE")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx := Resolve(ResolveOptions{
		ActiveDir:         sub,
		WorkDirs:          []string{outer, inner},
		ConfineWorkDir:    true,
		DisableUserGlobal: true,
	})
	if !samePath(ctx.ProjectRoot, inner) {
		t.Fatalf("expected inner root %q, got %q", inner, ctx.ProjectRoot)
	}
	if strings.Contains(ctx.PromptSection(), "OUTER RULE") {
		t.Fatalf("inner confined workspace leaked outer AGENTS.md: %s", ctx.PromptSection())
	}
	if !strings.Contains(ctx.PromptSection(), "INNER RULE") {
		t.Fatalf("missing inner AGENTS.md: %s", ctx.PromptSection())
	}
}

func TestResolveUTF8MultibyteTruncationAndStaticTooling(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "py-rust-repo")

	mustWriteFile(t, filepath.Join(repo, "Cargo.toml"), "[package]\nname = \"demo\"\n")
	mustWriteFile(t, filepath.Join(repo, "src", "main.rs"), "fn main() {}\n")
	mustWriteFile(t, filepath.Join(repo, "pyproject.toml"), "[project]\nname = \"demo\"\n")
	mustWriteFile(t, filepath.Join(repo, "uv.lock"), "version = 1\n")
	mustWriteFile(t, filepath.Join(repo, "Makefile"), "build:\n\techo hi\ntest:\n\techo ok\n")
	// 3-byte UTF-8 Chinese characters truncated mid-rune at 20 bytes.
	mustWriteFile(t, filepath.Join(repo, "AGENTS.md"), "\uFEFF必须遵守中文编码规范与严格测试要求并且不能覆盖用户修改")

	ctx := Resolve(ResolveOptions{
		ActiveDir:         repo,
		WorkDirs:          []string{repo},
		MaxTotalBytes:     20,
		MaxFileBytes:      20,
		DisableUserGlobal: true,
	})

	if len(ctx.Instructions) != 1 || !ctx.Instructions[0].Truncated {
		t.Fatalf("expected 1 truncated UTF-8 instruction, got %+v", ctx.Instructions)
	}
	if strings.HasPrefix(ctx.Instructions[0].Content, "\uFEFF") {
		t.Fatal("BOM should be stripped from instruction content")
	}
	if len(ctx.Instructions[0].Content) > 20 {
		t.Fatalf("truncated content exceeded 20 bytes: %d", len(ctx.Instructions[0].Content))
	}

	// Verify static tooling detection (Rust + Python/uv + Makefile).
	joinedLang := strings.Join(ctx.Tooling.Languages, ",")
	if !strings.Contains(joinedLang, "rust") || !strings.Contains(joinedLang, "python") {
		t.Fatalf("expected rust and python languages, got %v", ctx.Tooling.Languages)
	}
	joinedTest := strings.Join(ctx.Tooling.TestHints, ";")
	if !strings.Contains(joinedTest, "cargo test") || !strings.Contains(joinedTest, "uv run pytest") || !strings.Contains(joinedTest, "make test") {
		t.Fatalf("missing expected test hints: %v", ctx.Tooling.TestHints)
	}

	// InspectSummary must not expose raw instruction bodies.
	summary := ctx.InspectSummary()
	if _, hasBody := summary["content"]; hasBody {
		t.Fatalf("InspectSummary must not expose raw content: %+v", summary)
	}
}

func TestReadGitBranchBlocksEscapingGitDirAndSymlinkHEAD(t *testing.T) {
	base := canonicalTempDir(t)
	outside := filepath.Join(base, "outside-git")
	ws := filepath.Join(base, "ws")
	mustWriteFile(t, filepath.Join(outside, "HEAD"), "ref: refs/heads/leaked-outside-branch\n")
	mustWriteFile(t, filepath.Join(ws, ".git"), "gitdir: "+outside+"\n")

	guard, err := pathguard.NewPathGuard([]string{ws}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}

	ctx := Resolve(ResolveOptions{
		ActiveDir:         ws,
		WorkDirs:          []string{ws},
		ConfineWorkDir:    true,
		Guard:             guard,
		DisableUserGlobal: true,
	})
	if ctx.Tooling.GitBranch != "" {
		t.Fatalf("confined workspace leaked external gitdir branch %q", ctx.Tooling.GitBranch)
	}
	if strings.Contains(ctx.PromptSection(), "leaked-outside-branch") {
		t.Fatalf("PromptSection leaked outside gitdir branch: %s", ctx.PromptSection())
	}

	// Also verify symlinked .git/HEAD is never followed (even unconfined).
	ws2 := filepath.Join(base, "ws2")
	if err := os.MkdirAll(filepath.Join(ws2, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	headLink := filepath.Join(ws2, ".git", "HEAD")
	if err := os.Symlink(filepath.Join(outside, "HEAD"), headLink); err == nil {
		ctx2 := Resolve(ResolveOptions{
			ActiveDir:         ws2,
			WorkDirs:          []string{ws2},
			DisableUserGlobal: true,
		})
		if ctx2.Tooling.GitBranch != "" {
			t.Fatalf("symlinked .git/HEAD should be refused, got %q", ctx2.Tooling.GitBranch)
		}
	}
}

func TestForSubdirDetectsSymlinkOrJunctionEscapeAndUsesAllGuardRoots(t *testing.T) {
	base := canonicalTempDir(t)
	ws1 := filepath.Join(base, "ws1")
	ws2 := filepath.Join(base, "ws2")
	outside := filepath.Join(base, "outside")
	mustWriteFile(t, filepath.Join(ws1, "AGENTS.md"), "WS1 RULE")
	mustWriteFile(t, filepath.Join(ws2, "AGENTS.md"), "WS2 RULE")
	outsideFile := filepath.Join(outside, "secret.txt")
	mustWriteFile(t, outsideFile, "TOP SECRET")

	// Regression P2-3: Resolve with empty WorkDirs + multi-root Guard recognizes
	// secondary root ws2 without false out_of_bounds.
	guard, err := pathguard.NewPathGuard([]string{ws1, ws2}, true, pathguard.PathGuardConfig{})
	if err != nil {
		t.Fatalf("NewPathGuard: %v", err)
	}
	ctx2 := Resolve(ResolveOptions{
		ActiveDir:         ws2,
		Guard:             guard,
		DisableUserGlobal: true,
	})
	if !samePath(ctx2.ProjectRoot, ws2) || !samePath(ctx2.WorkspaceRoot, ws2) {
		t.Fatalf("secondary guard root not resolved: root=%q ws=%q diags=%+v", ctx2.ProjectRoot, ctx2.WorkspaceRoot, ctx2.Diagnostics)
	}
	if !strings.Contains(ctx2.PromptSection(), "WS2 RULE") {
		t.Fatalf("secondary guard root AGENTS.md not loaded: %s", ctx2.PromptSection())
	}

	// Regression P1-3: ForSubdir on a symlink-to-outside-file (or junction-to-outside-dir)
	// must NOT strip target to ws1 and erase the symlink_escaped diagnostic.
	linkPath := filepath.Join(ws1, "escape_link")
	if err := os.Symlink(outsideFile, linkPath); err != nil {
		if runtime.GOOS == "windows" {
			cmd := exec.Command("cmd", "/c", "mklink", "/J", linkPath, outside)
			if out, jerr := cmd.CombinedOutput(); jerr != nil {
				t.Fatalf("mklink /J failed: %v (%s)", jerr, string(out))
			}
		} else {
			t.Fatalf("os.Symlink failed: %v", err)
		}
	}

	ctx1 := Resolve(ResolveOptions{
		ActiveDir:         ws1,
		Guard:             guard,
		DisableUserGlobal: true,
	})
	subCtx := ctx1.ForSubdir("escape_link")
	foundEscape := false
	for _, d := range subCtx.Diagnostics {
		if d.Reason == "symlink_escaped" {
			foundEscape = true
		}
	}
	if !foundEscape {
		t.Fatalf("ForSubdir erased symlink_escaped diagnostic: diags=%+v active=%q", subCtx.Diagnostics, subCtx.ActiveDir)
	}
}
