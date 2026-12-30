package npmcompat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/fsbackend"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/nodestdlib"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

// RunOutcome captures the normalized observable results of executing a
// CompatCase (Turn 1 + Turn 2) in either reference Node.js or doro.
type RunOutcome struct {
	Engine      string            // "live_node", "recorded_golden", or "doro"
	Status      string            // "completed", "error", or mode.Status string
	Turn1JSON   string            // canonical JSON of Turn 1 return value
	Turn2JSON   string            // canonical JSON of Turn 2 return value
	Error       string            // first error message encountered, if any
	InitCount   int               // observed module initialization count for InitTrackPackage
	SideEffects map[string]string // workspace-relative path -> file contents
}

// CaseReport captures the differential comparison for one CompatCase.
type CaseReport struct {
	Case         CompatCase
	Oracle       RunOutcome
	Doro         RunOutcome
	Passed       bool
	Bucket       FailureBucket
	FirstFailure string
}

// dirSourceLoader serves unmodified files strictly from an extracted
// node_modules directory without ever touching paths outside it, while
// tracking package load counts for init-count verification.
type dirSourceLoader struct {
	nodeModulesDir string
	mu             sync.Mutex
	entryLoads     map[string]int // package name -> count of JS/CJS/MJS loads
}

func newDirSourceLoader(nodeModulesDir string) *dirSourceLoader {
	return &dirSourceLoader{
		nodeModulesDir: nodeModulesDir,
		entryLoads:     make(map[string]int),
	}
}

func (l *dirSourceLoader) Load(virtualPath string) ([]byte, error) {
	clean := path.Clean("/" + strings.TrimSpace(virtualPath))
	if !strings.HasPrefix(clean, "/node_modules/") {
		return nil, mode.ErrModuleNotFound
	}
	rel := strings.TrimPrefix(clean, "/node_modules/")
	if rel == "" || strings.Contains(rel, "..") {
		return nil, mode.ErrInvalidSpecifier
	}
	full := filepath.Join(l.nodeModulesDir, filepath.FromSlash(rel))
	if !isWithinDir(l.nodeModulesDir, full) {
		return nil, mode.ErrInvalidSpecifier
	}
	info, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, mode.ErrModuleNotFound
		}
		return nil, err
	}
	if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, mode.ErrModuleNotFound
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, err
	}
	// Record initial entry load (package.json is metadata, not JS init).
	if strings.HasSuffix(rel, ".js") || strings.HasSuffix(rel, ".cjs") || strings.HasSuffix(rel, ".mjs") {
		if pkg := packageNameFromNodeModulesRel(rel); pkg != "" {
			l.mu.Lock()
			l.entryLoads[pkg]++
			l.mu.Unlock()
		}
	}
	return data, nil
}

func (l *dirSourceLoader) PackageFileLoads(pkgName string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.entryLoads[pkgName]
}

func packageNameFromNodeModulesRel(rel string) string {
	parts := strings.Split(rel, "/")
	if len(parts) == 0 {
		return ""
	}
	if strings.HasPrefix(parts[0], "@") && len(parts) >= 2 {
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}

// SetupWorkspace writes a case's fixture input files into workDir.
func SetupWorkspace(workDir string, setupFiles map[string]string) error {
	for rel, content := range setupFiles {
		target := filepath.Join(workDir, filepath.FromSlash(rel))
		if !isWithinDir(workDir, target) {
			return fmt.Errorf("setup file %q escapes workspace", rel)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// ReadSideEffects reads all expected workspace side-effect files into a
// deterministic map.
func ReadSideEffects(workDir string, relPaths []string) map[string]string {
	if len(relPaths) == 0 {
		return nil
	}
	out := make(map[string]string, len(relPaths))
	for _, rel := range relPaths {
		target := filepath.Join(workDir, filepath.FromSlash(rel))
		if data, err := os.ReadFile(target); err == nil {
			out[rel] = string(data)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// RunNodeOracle executes tc in a completely separate Node.js subprocess
// anchored at workDir (which already contains node_modules/ extracted from the
// verified fixture archive). It never shares memory with doro.
func RunNodeOracle(ctx context.Context, nodeBin string, tc CompatCase, workDir string) (RunOutcome, error) {
	if err := os.WriteFile(filepath.Join(workDir, "package.json"), []byte(`{"name":"npmcompat-oracle","private":true,"type":"module"}`+"\n"), 0o644); err != nil {
		return RunOutcome{}, fmt.Errorf("write oracle package.json: %w", err)
	}

	runnerSrc := buildNodeRunnerScript(tc)
	runnerPath := filepath.Join(workDir, "__oracle_runner.mjs")
	if err := os.WriteFile(runnerPath, []byte(runnerSrc), 0o644); err != nil {
		return RunOutcome{}, fmt.Errorf("write oracle runner: %w", err)
	}

	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, nodeBin, runnerPath)
	cmd.Dir = workDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return RunOutcome{}, fmt.Errorf("node oracle subprocess failed (%v): stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}

	var parsed struct {
		Turn1     any    `json:"turn1"`
		Turn2     any    `json:"turn2"`
		Error     string `json:"error"`
		InitCount int    `json:"init_count"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		return RunOutcome{}, fmt.Errorf("parse node oracle stdout %q (stderr=%q): %w", stdout.String(), stderr.String(), err)
	}

	out := RunOutcome{
		Engine:      "live_node",
		Status:      "completed",
		Error:       parsed.Error,
		InitCount:   parsed.InitCount,
		SideEffects: ReadSideEffects(workDir, tc.ExpectSideEffects),
	}
	if parsed.Error != "" {
		out.Status = "error"
	} else {
		t1, err := canonicalJSON(parsed.Turn1)
		if err != nil {
			return RunOutcome{}, fmt.Errorf("canonicalize node turn1: %w", err)
		}
		t2, err := canonicalJSON(parsed.Turn2)
		if err != nil {
			return RunOutcome{}, fmt.Errorf("canonicalize node turn2: %w", err)
		}
		out.Turn1JSON = t1
		out.Turn2JSON = t2
	}
	return out, nil
}

func buildNodeRunnerScript(tc CompatCase) string {
	t1JSON, _ := json.Marshal(tc.Turn1Code)
	t2JSON, _ := json.Marshal(tc.Turn2Code)
	trackJSON, _ := json.Marshal(tc.InitTrackPackage)

	return fmt.Sprintf(`import path from "node:path";
import { createRequire, registerHooks } from "node:module";

const trackPkg = %s;
let esmInits = 0;
const seenESMUrls = new Set();
if (typeof registerHooks === "function" && trackPkg) {
  registerHooks({
    load(url, context, nextLoad) {
      const res = nextLoad(url, context);
      if (url.includes("/node_modules/" + trackPkg + "/") && !seenESMUrls.has(url)) {
        seenESMUrls.add(url);
        esmInits++;
      }
      return res;
    },
  });
}

const req = createRequire(path.join(process.cwd(), "package.json"));
const cjsInitsBefore = Object.keys(req.cache).filter((k) => k.replace(/\\/g, "/").includes("/node_modules/" + trackPkg + "/")).length;

const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
const runTurn1 = new AsyncFunction("require", %s);
const runTurn2 = new AsyncFunction("require", %s);

const result = { turn1: null, turn2: null, error: "", init_count: 0 };
try {
  result.turn1 = await runTurn1(req);
  result.turn2 = await runTurn2(req);
} catch (err) {
  result.error = err && err.stack ? String(err.message || err) : String(err);
}

const cjsInitsAfter = Object.keys(req.cache).filter((k) => k.replace(/\\/g, "/").includes("/node_modules/" + trackPkg + "/")).length;
const loadedCount = (cjsInitsAfter - cjsInitsBefore) + esmInits;
// Normalize to logical package initialization count: 1 if package initialized once and reused across Turn 2.
result.init_count = loadedCount > 0 ? 1 : 0;
process.stdout.write(JSON.stringify(result));
`, string(trackJSON), string(t1JSON), string(t2JSON))
}

// RunDoroCase executes tc inside a fresh doro mode.Session backed strictly by
// the integrated runtime (mode + hostcap + fsbackend + nodestdlib) and the
// extracted offline fixture directory (zero Node.js fallback).
func RunDoroCase(ctx context.Context, tc CompatCase, workDir, nodeModulesDir string) (RunOutcome, error) {
	loader := newDirSourceLoader(nodeModulesDir)
	built, err := hostcap.Build(ctx, tc.HostCaps, hostcap.ApplyOptions{
		WorkDir:        workDir,
		ConfineWorkDir: true,
		TrustMode:      tc.TrustMode,
		InitialEnv:     []string{"NO_COLOR=1", "TERM=xterm-256color"},
	}, loader)
	if err != nil {
		return RunOutcome{
			Engine: "doro",
			Status: "build_error",
			Error:  err.Error(),
		}, nil
	}
	defer built.Close()

	static := built.Static
	if static == nil {
		static = mode.NewStaticRegistry(loader)
	}
	baseReg := built.Registry
	if baseReg == nil {
		baseReg = static
	}

	// Mount governed node:fs / node:fs/promises backend (always linkable;
	// enforces tc.HostCaps.FS + PathGuard + TrustMode at call time).
	guard, err := pathguard.NewPathGuard([]string{workDir}, true, pathguard.PathGuardConfig{})
	if err != nil {
		return RunOutcome{
			Engine: "doro",
			Status: "build_error",
			Error:  err.Error(),
		}, nil
	}
	ws := built.WindowState
	if ws == nil {
		ws, err = hostcap.NewWindowState(hostcap.ApplyOptions{
			WorkDir:        workDir,
			ConfineWorkDir: true,
			TrustMode:      tc.TrustMode,
		})
		if err != nil {
			return RunOutcome{
				Engine: "doro",
				Status: "build_error",
				Error:  err.Error(),
			}, nil
		}
	}
	fsBack, err := fsbackend.New(fsbackend.Config{
		FSAccess:    tc.HostCaps.FS,
		Guard:       guard,
		WindowState: ws,
	})
	if err != nil {
		return RunOutcome{
			Engine: "doro",
			Status: "build_error",
			Error:  err.Error(),
		}, nil
	}
	if err := fsbackend.RegisterNodeFSModules(static, fsBack); err != nil {
		return RunOutcome{
			Engine: "doro",
			Status: "build_error",
			Error:  err.Error(),
		}, nil
	}

	// Install empirical Node.js built-in modules & globals (path, url, events,
	// stream, string_decoder, util, os, process, assert, timers, child_process, tty).
	stdBundle, err := nodestdlib.Install(baseReg, static, nodestdlib.Options{
		HostCaps:       tc.HostCaps,
		WindowState:    ws,
		Guard:          guard,
		ConfineWorkDir: true,
	})
	if err != nil {
		return RunOutcome{
			Engine: "doro",
			Status: "build_error",
			Error:  err.Error(),
		}, nil
	}

	mOpts := built.ApplyModeOptions(mode.Options{
		ModuleLimits: mode.ModuleLimits{
			MaxModules:    1024,
			MaxDepth:      128,
			MaxTotalBytes: 64 << 20,
		},
	})
	mOpts = stdBundle.ApplyModeOptions(mOpts)

	sess, err := mode.New(mOpts)
	if err != nil {
		return RunOutcome{}, fmt.Errorf("mode.New: %w", err)
	}
	defer sess.Close()

	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	for _, script := range built.BootstrapScripts {
		if strings.TrimSpace(script) == "" {
			continue
		}
		if _, err := sess.Submit(runCtx, mode.Request{Code: script, Internal: true}); err != nil {
			return RunOutcome{
				Engine: "doro",
				Status: "bootstrap_error",
				Error:  err.Error(),
			}, nil
		}
	}
	if err := stdBundle.BootstrapSession(runCtx, sess); err != nil {
		return RunOutcome{
			Engine: "doro",
			Status: "bootstrap_error",
			Error:  err.Error(),
		}, nil
	}

	res1, err1 := sess.Submit(runCtx, mode.Request{Code: tc.Turn1Code})
	if err1 != nil {
		return RunOutcome{
			Engine:      "doro",
			Status:      string(res1.Status),
			Error:       err1.Error(),
			SideEffects: ReadSideEffects(workDir, tc.ExpectSideEffects),
		}, nil
	}
	if res1.Status != mode.StatusCompleted {
		return RunOutcome{
			Engine:      "doro",
			Status:      string(res1.Status),
			Error:       formatModeError(res1),
			SideEffects: ReadSideEffects(workDir, tc.ExpectSideEffects),
		}, nil
	}
	loadsAfterTurn1 := loader.PackageFileLoads(tc.InitTrackPackage)

	res2, err2 := sess.Submit(runCtx, mode.Request{Code: tc.Turn2Code})
	if err2 != nil {
		return RunOutcome{
			Engine:      "doro",
			Status:      string(res2.Status),
			Error:       err2.Error(),
			SideEffects: ReadSideEffects(workDir, tc.ExpectSideEffects),
		}, nil
	}
	if res2.Status != mode.StatusCompleted {
		return RunOutcome{
			Engine:      "doro",
			Status:      string(res2.Status),
			Error:       formatModeError(res2),
			SideEffects: ReadSideEffects(workDir, tc.ExpectSideEffects),
		}, nil
	}
	loadsAfterTurn2 := loader.PackageFileLoads(tc.InitTrackPackage)

	t1JSON, err := canonicalJSON(res1.Value)
	if err != nil {
		return RunOutcome{}, fmt.Errorf("canonicalize doro turn1: %w", err)
	}
	t2JSON, err := canonicalJSON(res2.Value)
	if err != nil {
		return RunOutcome{}, fmt.Errorf("canonicalize doro turn2: %w", err)
	}

	initCount := 0
	if loadsAfterTurn1 > 0 {
		if loadsAfterTurn2 == loadsAfterTurn1 {
			initCount = 1 // loaded once in Turn 1, served from cache in Turn 2
		} else {
			initCount = 2 // re-initialized on Turn 2
		}
	}

	return RunOutcome{
		Engine:      "doro",
		Status:      string(mode.StatusCompleted),
		Turn1JSON:   t1JSON,
		Turn2JSON:   t2JSON,
		InitCount:   initCount,
		SideEffects: ReadSideEffects(workDir, tc.ExpectSideEffects),
	}, nil
}

func formatModeError(res mode.Result) string {
	if res.Error == nil {
		return string(res.Status)
	}
	if res.Error.Message != "" {
		return res.Error.Message
	}
	if res.Error.Cause != nil {
		return res.Error.Cause.Error()
	}
	return string(res.Status)
}

// ClassifyFailure maps any doro failure message / status strictly into one of
// #429's 6 failure buckets: fetch, resolve, link, missing_builtin, runtime,
// or permission.
func ClassifyFailure(status, errMsg string, permissionCase bool) FailureBucket {
	lower := strings.ToLower(errMsg)

	// 1. Fetch / archive integrity / extraction errors
	if strings.Contains(lower, "sri mismatch") ||
		strings.Contains(lower, "fetch fixture") ||
		strings.Contains(lower, "tar archive") ||
		strings.Contains(lower, "gzip open") {
		return BucketFetch
	}

	// 2. Permission / capability boundary denials
	if strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "access denied") ||
		strings.Contains(lower, "eacces") ||
		strings.Contains(lower, "erofs") ||
		strings.Contains(lower, "trust-mode") ||
		strings.Contains(lower, "path guardrail") ||
		strings.Contains(lower, "outside workspace") ||
		(permissionCase && strings.Contains(lower, "is unavailable in this window")) {
		return BucketPermission
	}

	// 3. Missing Node.js built-in module or global
	if strings.Contains(lower, "node.js built-in") ||
		strings.Contains(lower, `"node:`) ||
		strings.Contains(lower, "'node:") ||
		isMissingBuiltinError(lower) {
		return BucketMissingBuiltin
	}

	// 4. Link / ESM syntax / unsupported module format
	if strings.Contains(lower, "dynamic import") ||
		strings.Contains(lower, "import() is not supported") ||
		strings.Contains(lower, "unsupported module format") ||
		strings.Contains(lower, "esm is not supported") ||
		strings.Contains(lower, "syntaxerror") && (strings.Contains(lower, "import") || strings.Contains(lower, "export")) ||
		strings.Contains(lower, "does not provide an export named") ||
		status == string(mode.StatusSyntaxError) && (strings.Contains(lower, "import") || strings.Contains(lower, "export")) {
		return BucketLink
	}

	// 5. Resolution failures (exports/imports/subpath/module not found)
	if strings.Contains(lower, "module not found") ||
		strings.Contains(lower, "not exported") ||
		strings.Contains(lower, "err_package_path_not_exported") ||
		strings.Contains(lower, "err_package_import_not_defined") ||
		strings.Contains(lower, "err_module_not_found") ||
		strings.Contains(lower, "invalid module specifier") {
		return BucketResolve
	}

	// 6. Everything else is a runtime execution/parity error (unless it is a
	// permission boundary case that failed before reaching host FS).
	if permissionCase && errMsg != "" {
		return BucketRuntime
	}
	return BucketRuntime
}

var knownBuiltinGlobals = []string{
	"buffer is not defined",
	"process is not defined",
	"url is not defined",
	"setimmediate is not defined",
	"queuemicrotask is not defined",
	"abortcontroller is not defined",
	"textdecoder is not defined",
	"textencoder is not defined",
	"global is not defined",
}

var knownBareBuiltins = []string{
	`"fs"`, `"fs/promises"`, `"path"`, `"path/posix"`, `"path/win32"`,
	`"events"`, `"stream"`, `"stream/promises"`, `"stream/web"`,
	`"os"`, `"util"`, `"url"`, `"buffer"`, `"process"`, `"tty"`, `"child_process"`,
	`'fs'`, `'path'`, `'events'`, `'stream'`, `'os'`, `'util'`, `'url'`, `'buffer'`, `'process'`, `'tty'`, `'child_process'`,
}

func isMissingBuiltinError(lower string) bool {
	for _, g := range knownBuiltinGlobals {
		if strings.Contains(lower, g) {
			return true
		}
	}
	if strings.Contains(lower, "module not found") ||
		strings.Contains(lower, "cannot find module") ||
		strings.Contains(lower, "is unavailable in this window") {
		for _, b := range knownBareBuiltins {
			if strings.Contains(lower, b) {
				return true
			}
		}
	}
	return false
}

// CompareOutcomes compares doro's outcome against the Node.js oracle (live or
// recorded golden) and produces a classified CaseReport.
func CompareOutcomes(tc CompatCase, oracle, doro RunOutcome) CaseReport {
	rep := CaseReport{
		Case:   tc,
		Oracle: oracle,
		Doro:   doro,
	}

	// Permission-denied boundary cases: Node has host access, while doro under
	// HostCaps=none MUST fail (and once ESM+fs ship, specifically with BucketPermission).
	if tc.ExpectPermissionDenied {
		if doro.Error == "" {
			rep.Passed = false
			rep.Bucket = BucketPermission
			rep.FirstFailure = fmt.Sprintf("security violation: doro succeeded under HostCaps=none (turn1=%s)", doro.Turn1JSON)
			return rep
		}
		bucket := ClassifyFailure(doro.Status, doro.Error, true)
		if bucket == BucketPermission {
			rep.Passed = true
			rep.Bucket = BucketNone
			return rep
		}
		// Failed earlier in pipeline (e.g. ESM link before reaching FS permission check).
		rep.Passed = false
		rep.Bucket = bucket
		rep.FirstFailure = doro.Error
		return rep
	}

	// Normal differential parity cases:
	if doro.Error != "" {
		rep.Passed = false
		rep.Bucket = ClassifyFailure(doro.Status, doro.Error, false)
		rep.FirstFailure = doro.Error
		return rep
	}
	if oracle.Error != "" {
		rep.Passed = false
		rep.Bucket = BucketRuntime
		rep.FirstFailure = fmt.Sprintf("oracle errored (%s) while doro completed", oracle.Error)
		return rep
	}
	if doro.Turn1JSON != oracle.Turn1JSON {
		rep.Passed = false
		rep.Bucket = BucketRuntime
		rep.FirstFailure = fmt.Sprintf("turn1 output mismatch: doro=%s want=%s", doro.Turn1JSON, oracle.Turn1JSON)
		return rep
	}
	if doro.Turn2JSON != oracle.Turn2JSON {
		rep.Passed = false
		rep.Bucket = BucketRuntime
		rep.FirstFailure = fmt.Sprintf("turn2 output mismatch: doro=%s want=%s", doro.Turn2JSON, oracle.Turn2JSON)
		return rep
	}
	if !equalStringMaps(doro.SideEffects, oracle.SideEffects) {
		rep.Passed = false
		rep.Bucket = BucketRuntime
		rep.FirstFailure = fmt.Sprintf("side-effect mismatch: doro=%v want=%v", doro.SideEffects, oracle.SideEffects)
		return rep
	}
	if oracle.InitCount > 0 && doro.InitCount != oracle.InitCount {
		rep.Passed = false
		rep.Bucket = BucketRuntime
		rep.FirstFailure = fmt.Sprintf("module init count mismatch: doro=%d want=%d", doro.InitCount, oracle.InitCount)
		return rep
	}

	rep.Passed = true
	rep.Bucket = BucketNone
	return rep
}

func equalStringMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

func canonicalJSON(v any) (string, error) {
	// Re-decode through encoding/json so Go int/int64/float64 normalize
	// identically to JSON numbers across Node and doro.
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var norm any
	if err := json.Unmarshal(raw, &norm); err != nil {
		return "", err
	}
	out, err := json.Marshal(norm)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// SortedFixtureIDs returns deterministic fixture IDs from a Manifest.
func SortedFixtureIDs(m *Manifest) []string {
	ids := make([]string, 0, len(m.Fixtures))
	for id := range m.Fixtures {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
