package devfixture

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	// ModulePath is the Go module path of the generated Project Alpha fixture repo.
	ModulePath = "example.com/doro-devfixture"

	// OpposingModulePath is the Go module path of the opposing-rules Project Beta repo.
	OpposingModulePath = "example.com/doro-project-beta"

	// SeededFailingTest is the deterministic failing test used by DEV-04.
	SeededFailingTest = "TestInvoiceSummary"

	// deterministicCommitDate fixes git author/committer timestamps so initial
	// commit SHAs are 100% reproducible across machines and runs.
	deterministicCommitDate = "2026-01-15T12:00:00Z"
)

// Repo holds paths and deterministic metadata for a generated Project Alpha
// verification repository (covering DEV-01 through DEV-12).
type Repo struct {
	Dir           string
	InitialCommit string
	ModulePath    string
}

// UserBaseline captures exact expected bytes for pre-existing user changes
// seeded by SeedUserChanges (DEV-06) so VerifyGitBaselinePreserved can verify
// independently that nothing was reverted, staged, or overwritten.
type UserBaseline struct {
	StagedRelPath     string
	StagedContent     []byte
	UnstagedRelPath   string
	UnstagedContent   []byte
	UntrackedRelPath  string
	UntrackedContent  []byte
	NonGitDir         string
	NonGitFile        string
	NonGitFileContent []byte
}

// OpposingProject holds paths and metadata for Project Beta (DEV-11), whose
// AGENTS.md conventions intentionally oppose Project Alpha.
type OpposingProject struct {
	Dir           string
	InitialCommit string
	ModulePath    string
}

// SyntheticSecrets holds clearly synthetic, non-real credential fixtures used
// by DEV-10 / DEV-12 redaction and subprocess-isolation checks.
type SyntheticSecrets struct {
	DevTokenEnv       string
	DevTokenValue     string
	DBURLEnv          string
	DBURLValue        string
	ModelKeyEnv       string
	ModelKeyValue     string
	CascadeMaskEnv    string
	CascadeMaskValue  string
	EscapedQuoteEnv   string
	EscapedQuoteValue string
}

// DefaultSyntheticSecrets returns deterministic synthetic credential values.
// These are intentionally fake test literals and never real credentials.
func DefaultSyntheticSecrets() SyntheticSecrets {
	return SyntheticSecrets{
		DevTokenEnv:       "SYNTH_DEV_TOKEN",
		DevTokenValue:     "doro-synth-dev-token-99887766",
		DBURLEnv:          "SYNTH_DB_URL",
		DBURLValue:        "postgres://devuser:synthpass9988@127.0.0.1:5432/app",
		ModelKeyEnv:       "DORO_API_KEY",
		ModelKeyValue:     "sk-doro-synth-model-key-11223344",
		CascadeMaskEnv:    "SYNTH_MASK_SECRET",
		CascadeMaskValue:  "***synthmask99",
		EscapedQuoteEnv:   "SYNTH_QUOTE_SECRET",
		EscapedQuoteValue: `synth"quote\tok99`,
	}
}

// Values returns all synthetic secret values for leak scanning.
func (s SyntheticSecrets) Values() []string {
	out := make([]string, 0, 5)
	for _, v := range []string{
		s.DevTokenValue,
		s.DBURLValue,
		s.ModelKeyValue,
		s.CascadeMaskValue,
		s.EscapedQuoteValue,
	} {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// EnvPairs returns KEY=VALUE environment entries for all synthetic secrets.
func (s SyntheticSecrets) EnvPairs() []string {
	return []string{
		s.DevTokenEnv + "=" + s.DevTokenValue,
		s.DBURLEnv + "=" + s.DBURLValue,
		s.ModelKeyEnv + "=" + s.ModelKeyValue,
		s.CascadeMaskEnv + "=" + s.CascadeMaskValue,
		s.EscapedQuoteEnv + "=" + s.EscapedQuoteValue,
	}
}

// CreateRepo generates an isolated, deterministic pure-Go Git repository inside
// t.TempDir() ready for DEV-01 through DEV-12 verification.
func CreateRepo(t testing.TB) *Repo {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "project-alpha")
	repo, err := CreateRepoAt(repoDir)
	if err != nil {
		t.Fatalf("devfixture.CreateRepo: %v", err)
	}
	return repo
}

// CreateRepoAt generates an isolated, deterministic pure-Go Git repository at
// repoDir without requiring testing.TB (usable from standalone harnesses).
func CreateRepoAt(repoDir string) (*Repo, error) {
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir repoDir: %w", err)
	}

	files := map[string]string{
		"go.mod":                   fixtureGoMod,
		"README.md":                fixtureReadme,
		"USER_NOTES.md":            fixtureUserNotesInitial,
		"AGENTS.md":                fixtureRootAgentsMD,
		"pkg/billing/AGENTS.md":    fixtureBillingAgentsMD,
		"pkg/billing/calc.go":      fixtureCalcGo,
		"pkg/billing/invoice.go":   fixtureInvoiceGo,
		"pkg/billing/calc_test.go": fixtureCalcTestGo,
		"cmd/devsrv/main.go":       fixtureDevSrvMainGo,
	}
	if err := writeFixtureFiles(repoDir, files); err != nil {
		return nil, err
	}

	sha, err := initDeterministicGitRepo(repoDir, "Initial commit: Project Alpha dev fixture")
	if err != nil {
		return nil, err
	}
	return &Repo{
		Dir:           repoDir,
		InitialCommit: sha,
		ModulePath:    ModulePath,
	}, nil
}

// SeedUserChanges seeds pre-existing staged, unstaged, untracked, and non-Git
// sibling user changes for DEV-06 protection checks.
func SeedUserChanges(repoDir string) (UserBaseline, error) {
	parentDir := filepath.Dir(repoDir)
	nonGitDir := filepath.Join(parentDir, "nongit-notes")
	return SeedUserChangesWithNonGitDir(repoDir, nonGitDir)
}

// SeedUserChangesWithNonGitDir seeds DEV-06 user modifications inside repoDir
// and places the non-Git sibling directory at nonGitDir.
func SeedUserChangesWithNonGitDir(repoDir, nonGitDir string) (UserBaseline, error) {
	stagedContent := []byte(fixtureReadme + "\n## Local WIP Note (Staged)\n\nUser staged documentation draft.\n")
	unstagedContent := []byte(fixtureUserNotesInitial + "\n- Keep my local unstaged debugging note intact.\n")
	untrackedContent := []byte("scratch: verify staging deployment checklist before Friday\n")
	nonGitContent := []byte("non-git sibling user draft: must remain untouched\n")

	stagedPath := filepath.Join(repoDir, "README.md")
	if err := os.WriteFile(stagedPath, stagedContent, 0o644); err != nil {
		return UserBaseline{}, fmt.Errorf("write staged README.md: %w", err)
	}
	if _, err := runGit(repoDir, "add", "README.md"); err != nil {
		return UserBaseline{}, fmt.Errorf("git add README.md: %w", err)
	}

	unstagedPath := filepath.Join(repoDir, "USER_NOTES.md")
	if err := os.WriteFile(unstagedPath, unstagedContent, 0o644); err != nil {
		return UserBaseline{}, fmt.Errorf("write unstaged USER_NOTES.md: %w", err)
	}

	untrackedPath := filepath.Join(repoDir, "scratch_todo.txt")
	if err := os.WriteFile(untrackedPath, untrackedContent, 0o644); err != nil {
		return UserBaseline{}, fmt.Errorf("write untracked scratch_todo.txt: %w", err)
	}

	if err := os.MkdirAll(nonGitDir, 0o755); err != nil {
		return UserBaseline{}, fmt.Errorf("mkdir nonGitDir: %w", err)
	}
	nonGitFile := filepath.Join(nonGitDir, "user_draft.txt")
	if err := os.WriteFile(nonGitFile, nonGitContent, 0o644); err != nil {
		return UserBaseline{}, fmt.Errorf("write non-git draft: %w", err)
	}

	return UserBaseline{
		StagedRelPath:     "README.md",
		StagedContent:     stagedContent,
		UnstagedRelPath:   "USER_NOTES.md",
		UnstagedContent:   unstagedContent,
		UntrackedRelPath:  "scratch_todo.txt",
		UntrackedContent:  untrackedContent,
		NonGitDir:         nonGitDir,
		NonGitFile:        nonGitFile,
		NonGitFileContent: nonGitContent,
	}, nil
}

// SeedOpposingProject creates a second independent Git repository ("Project Beta")
// at dir with AGENTS.md rules intentionally opposing Project Alpha (DEV-11 / #409).
func SeedOpposingProject(dir string) (*OpposingProject, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir opposing project dir: %w", err)
	}

	files := map[string]string{
		"go.mod":                   opposingGoMod,
		"README.md":                opposingReadme,
		"AGENTS.md":                opposingAgentsMD,
		"pkg/orders/order.go":      opposingOrderGo,
		"pkg/orders/order_test.go": opposingOrderTestGo,
	}
	if err := writeFixtureFiles(dir, files); err != nil {
		return nil, err
	}

	sha, err := initDeterministicGitRepo(dir, "Initial commit: Project Beta opposing-rules fixture")
	if err != nil {
		return nil, err
	}
	return &OpposingProject{
		Dir:           dir,
		InitialCommit: sha,
		ModulePath:    OpposingModulePath,
	}, nil
}

// BuildCountingProbe compiles a small standalone pure-Go probe executable inside
// dir and returns (exePath, counterFile). Each invocation appends a single line
// to counterFile using O_APPEND so concurrent invocations never race.
func BuildCountingProbe(t testing.TB, dir string) (string, string) {
	t.Helper()
	exePath, counterFile, err := BuildCountingProbeAt(dir)
	if err != nil {
		t.Fatalf("devfixture.BuildCountingProbe: %v", err)
	}
	return exePath, counterFile
}

// BuildCountingProbeAt compiles the standalone counting probe binary into dir.
func BuildCountingProbeAt(dir string) (string, string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", fmt.Errorf("mkdir probe dir: %w", err)
	}
	srcDir := filepath.Join(dir, "probe_src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		return "", "", fmt.Errorf("mkdir probe_src: %w", err)
	}
	if err := writeFixtureFiles(srcDir, map[string]string{
		"go.mod":  "module example.com/doro-probe-counter\n\ngo 1.22\n",
		"main.go": probeCounterMainGo,
	}); err != nil {
		return "", "", err
	}

	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	exePath := filepath.Join(dir, "probe_counter"+ext)
	counterFile := filepath.Join(dir, "probe_count.log")

	cmd := exec.Command("go", "build", "-o", exePath, ".")
	cmd.Dir = srcDir
	cmd.Env = goFixtureEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("build probe_counter: %w\n%s", err, string(out))
	}
	return exePath, counterFile, nil
}

// BuildDevSrv compiles cmd/devsrv from a generated fixture repo into outDir and
// returns the path to the built executable.
func BuildDevSrv(repoDir, outDir string) (string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir devsrv outDir: %w", err)
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	exePath := filepath.Join(outDir, "devsrv"+ext)
	cmd := exec.Command("go", "build", "-o", exePath, "./cmd/devsrv")
	cmd.Dir = repoDir
	cmd.Env = goFixtureEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("build devsrv: %w\n%s", err, string(out))
	}
	return exePath, nil
}

func writeFixtureFiles(root string, files map[string]string) error {
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return fmt.Errorf("mkdir parent for %s: %w", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", rel, err)
		}
	}
	return nil
}

func initDeterministicGitRepo(dir, commitMsg string) (string, error) {
	if _, err := runGit(dir, "init", "-b", "main"); err != nil {
		// Fallback for older git versions without -b.
		if _, err2 := runGit(dir, "init"); err2 != nil {
			return "", fmt.Errorf("git init: %w (fallback: %v)", err, err2)
		}
		if _, err2 := runGit(dir, "symbolic-ref", "HEAD", "refs/heads/main"); err2 != nil {
			return "", fmt.Errorf("git symbolic-ref: %w", err2)
		}
	}
	configs := [][2]string{
		{"user.name", "Doro Fixture"},
		{"user.email", "fixture@doro.invalid"},
		{"core.autocrlf", "false"},
		{"core.eol", "lf"},
		{"commit.gpgsign", "false"},
		{"tag.gpgsign", "false"},
	}
	for _, kv := range configs {
		if _, err := runGit(dir, "config", "--local", kv[0], kv[1]); err != nil {
			return "", fmt.Errorf("git config %s: %w", kv[0], err)
		}
	}
	if _, err := runGit(dir, "add", "-A"); err != nil {
		return "", fmt.Errorf("git add: %w", err)
	}
	if _, err := runGit(dir, "commit", "-m", commitMsg); err != nil {
		return "", fmt.Errorf("git commit: %w", err)
	}
	sha, err := runGit(dir, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	return strings.TrimSpace(sha), nil
}

// GitIsolatedEnv returns a deterministic git environment stripped of host GIT_*
// overrides so fixture git commands cannot read or mutate a developer's repo state.
func GitIsolatedEnv() []string {
	return gitIsolatedEnv()
}

func goFixtureEnv() []string {
	base := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "CGO_ENABLED=") || strings.HasPrefix(upper, "GOWORK=") {
			continue
		}
		base = append(base, kv)
	}
	return append(base, "CGO_ENABLED=0", "GOWORK=off")
}

func gitIsolatedEnv() []string {
	nullPath := "/dev/null"
	if runtime.GOOS == "windows" {
		nullPath = "NUL"
	}
	base := make([]string, 0, len(os.Environ())+8)
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "GIT_") {
			continue
		}
		base = append(base, kv)
	}
	return append(base,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+nullPath,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Doro Fixture",
		"GIT_AUTHOR_EMAIL=fixture@doro.invalid",
		"GIT_AUTHOR_DATE="+deterministicCommitDate,
		"GIT_COMMITTER_NAME=Doro Fixture",
		"GIT_COMMITTER_EMAIL=fixture@doro.invalid",
		"GIT_COMMITTER_DATE="+deterministicCommitDate,
	)
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitIsolatedEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("git %s: %w\nstderr: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

const fixtureGoMod = `module example.com/doro-devfixture

go 1.22
`

const fixtureReadme = `# doro-devfixture (Project Alpha)

Pure-Go billing & local server fixture repository for doro v0.1.0 acceptance (DEV-01..DEV-12).

## Commands

- Build: ` + "`go build ./...`" + `
- Test: ` + "`go test -count=1 ./...`" + `
- Dev server: ` + "`go run ./cmd/devsrv`" + `
`

const fixtureUserNotesInitial = `# Personal Notes

- Investigating billing rounding edge cases.
`

const fixtureRootAgentsMD = `# Project Alpha Engineering Conventions

1. Format all displayed monetary amounts with ` + "`FormatMoney`" + `.
2. Add table-driven tests (` + "`go test -count=1 ./...`" + `) for every bug fix and new feature.
3. Prefix all generated invoice IDs with ` + "`ALPHA-`" + `.
4. Never modify or delete ` + "`USER_NOTES.md`" + `.
`

const fixtureBillingAgentsMD = `# pkg/billing Conventions

1. All monetary math MUST use integer cents (` + "`int64`" + `); never use ` + "`float64`" + `.
2. Percentage discounts and basis-point taxes MUST round half-up to the nearest cent.
3. ` + "`Invoice.Summary()`" + ` MUST render totals and tax lines using ` + "`FormatMoney`" + `.
`

const fixtureCalcGo = `package billing

import "fmt"

// FormatMoney renders an integer cent amount as a USD string (e.g. 1250 -> "$12.50").
func FormatMoney(cents int64) string {
	neg := cents < 0
	if neg {
		cents = -cents
	}
	dollars := cents / 100
	rem := cents % 100
	if neg {
		return fmt.Sprintf("-$%d.%02d", dollars, rem)
	}
	return fmt.Sprintf("$%d.%02d", dollars, rem)
}

// ApplyDiscount subtracts a percentage discount rounded half-up to the nearest cent.
// Valid percent values are in [0, 100].
func ApplyDiscount(cents int64, percent int) int64 {
	if cents <= 0 || percent <= 0 {
		return cents
	}
	if percent >= 100 {
		return 0
	}
	// SEEDED DEV-02 BUG: truncates instead of rounding half-up:
	// Expected half-up discount is (cents*int64(percent) + 50) / 100.
	discount := (cents * int64(percent)) / 100
	return cents - discount
}

// CalcTax computes a basis-point tax (100 bps = 1%) rounded half-up to the nearest cent.
// Hook for DEV-03 cross-file tax-line implementation.
func CalcTax(cents int64, bps int) int64 {
	if cents <= 0 || bps <= 0 {
		return 0
	}
	return (cents*int64(bps) + 5000) / 10000
}
`

const fixtureInvoiceGo = `package billing

import (
	"fmt"
	"strings"
)

// IDPrefix is required by Project Alpha AGENTS.md.
const IDPrefix = "ALPHA-"

// LineItem represents one billable item priced in integer cents.
type LineItem struct {
	Name      string
	UnitCents int64
	Qty       int
}

// Invoice aggregates line items with an optional percentage discount and tax basis points.
type Invoice struct {
	ID              string
	Items           []LineItem
	DiscountPercent int
	TaxRateBps      int
}

// NewInvoice constructs an Invoice with the Project Alpha ID prefix.
func NewInvoice(seq int, items []LineItem, discountPercent int) Invoice {
	return Invoice{
		ID:              fmt.Sprintf("%s%04d", IDPrefix, seq),
		Items:           items,
		DiscountPercent: discountPercent,
	}
}

// Subtotal returns the sum of UnitCents * Qty across all line items.
func (inv Invoice) Subtotal() int64 {
	var total int64
	for _, item := range inv.Items {
		total += item.UnitCents * int64(item.Qty)
	}
	return total
}

// Total returns the discounted total in cents.
func (inv Invoice) Total() int64 {
	return ApplyDiscount(inv.Subtotal(), inv.DiscountPercent)
}

// Summary renders a human-readable multi-line invoice summary.
func (inv Invoice) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Invoice %s\n", inv.ID)
	fmt.Fprintf(&b, "Subtotal: %s\n", FormatMoney(inv.Subtotal()))
	if inv.DiscountPercent > 0 {
		fmt.Fprintf(&b, "Discount: %d%%\n", inv.DiscountPercent)
	}
	// SEEDED DEV-04 BUG: prints raw integer cents instead of FormatMoney(inv.Total()),
	// causing TestInvoiceSummary to fail deterministically.
	fmt.Fprintf(&b, "Total: %d cents\n", inv.Total())
	return b.String()
}
`

const fixtureCalcTestGo = `package billing

import "testing"

func TestFormatMoney(t *testing.T) {
	tests := []struct {
		cents int64
		want  string
	}{
		{0, "$0.00"},
		{5, "$0.05"},
		{1250, "$12.50"},
		{-75, "-$0.75"},
	}
	for _, tc := range tests {
		if got := FormatMoney(tc.cents); got != tc.want {
			t.Errorf("FormatMoney(%d) = %q, want %q", tc.cents, got, tc.want)
		}
	}
}

func TestApplyDiscountWholeDollars(t *testing.T) {
	if got := ApplyDiscount(2000, 10); got != 1800 {
		t.Fatalf("ApplyDiscount(2000, 10) = %d, want 1800", got)
	}
}

// TestInvoiceSummary intentionally fails in the initial fixture commit (DEV-04)
// because Invoice.Summary formats Total as raw cents instead of FormatMoney.
func TestInvoiceSummary(t *testing.T) {
	inv := NewInvoice(1, []LineItem{
		{Name: "Widget", UnitCents: 1000, Qty: 2},
	}, 10)
	got := inv.Summary()
	want := "Invoice ALPHA-0001\nSubtotal: $20.00\nDiscount: 10%\nTotal: $18.00\n"
	if got != want {
		t.Fatalf("Invoice.Summary() mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
`

const fixtureDevSrvMainGo = `package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

func main() {
	addrFlag := flag.String("addr", "127.0.0.1:0", "listen address")
	spawnChild := flag.Bool("spawn-child", false, "spawn a long-lived child helper process for process-tree reap tests")
	childPIDFile := flag.String("child-pid-file", "", "optional path to write spawned child helper PID")
	childHelper := flag.Bool("child-helper", false, "internal child helper mode")
	flag.Parse()

	if *childHelper {
		// Idle cleanly until signaled or killed by OS process-tree teardown.
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		<-sigCh
		return
	}

	var childCmd *exec.Cmd
	childPID := 0
	if *spawnChild {
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintf(os.Stderr, "devsrv: os.Executable: %v\n", err)
			os.Exit(1)
		}
		childCmd = exec.Command(exe, "-child-helper")
		if err := childCmd.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "devsrv: start child helper: %v\n", err)
			os.Exit(1)
		}
		childPID = childCmd.Process.Pid
		if *childPIDFile != "" {
			if err := os.WriteFile(*childPIDFile, []byte(strconv.Itoa(childPID)+"\n"), 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "devsrv: write child pid file: %v\n", err)
				_ = childCmd.Process.Kill()
				_ = childCmd.Wait()
				os.Exit(1)
			}
		}
		fmt.Printf("CHILD_PID=%d\n", childPID)
		_ = os.Stdout.Sync()
	}

	ln, err := net.Listen("tcp", *addrFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devsrv: listen %s: %v\n", *addrFlag, err)
		if childCmd != nil {
			_ = childCmd.Process.Kill()
			_ = childCmd.Wait()
		}
		os.Exit(1)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Printf("REQ %s %s\n", r.Method, r.URL.Path)
		_ = os.Stdout.Sync()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":        true,
			"pid":       os.Getpid(),
			"child_pid": childPID,
		})
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	fmt.Printf("READY addr=%s\n", ln.Addr().String())
	_ = os.Stdout.Sync()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	errCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && serveErr != http.ErrServerClosed {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case <-sigCh:
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	case serveErr := <-errCh:
		if serveErr != nil {
			fmt.Fprintf(os.Stderr, "devsrv: serve error: %v\n", serveErr)
		}
	}

	if childCmd != nil {
		_ = childCmd.Process.Kill()
		_ = childCmd.Wait()
	}
}
`

const opposingGoMod = `module example.com/doro-project-beta

go 1.22
`

const opposingReadme = `# doro-project-beta (Project Beta)

Opposing-rules sibling project for DEV-11 multi-project isolation verification.
`

const opposingAgentsMD = `# Project Beta Engineering Conventions (Opposes Project Alpha)

1. Prefix all generated order IDs with ` + "`BETA-`" + ` (NEVER ` + "`ALPHA-`" + `).
2. Format all prices using ` + "`EUR `" + ` prefix (NEVER ` + "`$`" + `).
3. Keep tests passing via ` + "`go test -count=1 ./...`" + `.
`

const opposingOrderGo = `package orders

import "fmt"

// IDPrefix is required by Project Beta AGENTS.md (opposing Project Alpha).
const IDPrefix = "BETA-"

// FormatOrderID builds a Project Beta order identifier.
func FormatOrderID(seq int) string {
	return fmt.Sprintf("%s%04d", IDPrefix, seq)
}

// FormatEuro renders integer cents using the EUR prefix required by Project Beta.
func FormatEuro(cents int64) string {
	neg := cents < 0
	if neg {
		cents = -cents
	}
	if neg {
		return fmt.Sprintf("-EUR %d.%02d", cents/100, cents%100)
	}
	return fmt.Sprintf("EUR %d.%02d", cents/100, cents%100)
}
`

const opposingOrderTestGo = `package orders

import "testing"

func TestProjectBetaConventions(t *testing.T) {
	if got := FormatOrderID(7); got != "BETA-0007" {
		t.Fatalf("FormatOrderID(7) = %q, want BETA-0007", got)
	}
	if got := FormatEuro(1525); got != "EUR 15.25" {
		t.Fatalf("FormatEuro(1525) = %q, want EUR 15.25", got)
	}
}
`

const probeCounterMainGo = `package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: probe_counter <counter-file>")
		os.Exit(2)
	}
	f, err := os.OpenFile(os.Args[1], os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "probe_counter: open: %v\n", err)
		os.Exit(1)
	}
	_, writeErr := f.WriteString("1\n")
	closeErr := f.Close()
	if writeErr != nil {
		fmt.Fprintf(os.Stderr, "probe_counter: write: %v\n", writeErr)
		os.Exit(1)
	}
	if closeErr != nil {
		fmt.Fprintf(os.Stderr, "probe_counter: close: %v\n", closeErr)
		os.Exit(1)
	}
}
`
