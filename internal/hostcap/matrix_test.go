package hostcap

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestHostCapsAll9CombinationsModulesAndGlobalsMatrix(t *testing.T) {
	ctx := context.Background()
	combos := CanonicalCombinations()
	if len(combos) != 9 {
		t.Fatalf("expected 9 canonical combinations, got %d", len(combos))
	}

	for _, runMode := range []bool{false, true} {
		for _, caps := range combos {
			name := caps.String()
			if runMode {
				name = "run/" + name
			} else {
				name = "nonrun/" + name
			}
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				sub := filepath.Join(root, "sub")
				if err := os.MkdirAll(sub, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello"), 0o600); err != nil {
					t.Fatal(err)
				}

				opts := ApplyOptions{
					WorkDir:        root,
					ConfineWorkDir: true,
					TrustMode:      true,
					RunMode:        runMode,
					InitialEnv:     []string{"MATRIX_VAR=matrix-ok"},
					Argv:           []string{"doro", "script.js", "arg1"},
					Stdin:          strings.NewReader("stdin-payload"),
				}
				res, err := Build(ctx, caps, opts, nil)
				if err != nil {
					t.Fatalf("Build(%s, runMode=%v): %v", caps, runMode, err)
				}
				defer res.Close()

				// Registry must be nil ONLY when zero host modules and no loader.
				wantRegistry := caps.HasFS() || caps.Exec || caps.HasProcess(runMode)
				if (res.Registry != nil) != wantRegistry {
					t.Fatalf("Registry != nil is %v, want %v", res.Registry != nil, wantRegistry)
				}

				// Expected public modules in require.available().
				var wantAvailable []string
				if caps.Exec {
					wantAvailable = append(wantAvailable, "$", "exec")
				}
				if caps.HasFS() {
					wantAvailable = append(wantAvailable, "fs")
				}
				if caps.HasProcess(runMode) {
					wantAvailable = append(wantAvailable, "process")
				}
				if caps.HasWorkspace() {
					wantAvailable = append(wantAvailable, "workspace")
				}
				slices.Sort(wantAvailable)

				// BootstrapScriptsForRegistry must produce the exact same script as Build.
				if fromReg := BootstrapScriptsForRegistry(res.Registry); !slices.Equal(fromReg, res.BootstrapScripts) {
					t.Fatalf("BootstrapScriptsForRegistry = %v, want %v", fromReg, res.BootstrapScripts)
				}

				sess, err := mode.New(res.ApplyModeOptions(mode.Options{}))
				if err != nil {
					t.Fatalf("mode.New: %v", err)
				}
				defer sess.Close()

				if err := BootstrapSession(ctx, sess, res.BootstrapScripts); err != nil {
					t.Fatalf("BootstrapSession: %v", err)
				}

				// Verify require.available() strictly matches expected public modules,
				// with zero leakage of coding, readonly, or doro/internal/process.
				availRes, err := sess.Submit(ctx, mode.Request{Code: `require.available()`})
				if err != nil {
					t.Fatalf("require.available(): %v", err)
				}
				gotAvail := toStringSlice(t, availRes.Value)
				if !slices.Equal(gotAvail, wantAvailable) {
					t.Fatalf("require.available() = %v, want %v", gotAvail, wantAvailable)
				}
				for _, forbidden := range []string{"coding", "readonly", internalProcessModuleName} {
					if slices.Contains(gotAvail, forbidden) {
						t.Fatalf("forbidden module %q leaked into require.available(): %v", forbidden, gotAvail)
					}
				}

				// Verify ListNative / mode.Capabilities also never leak internal process module.
				if res.Registry != nil {
					if slices.Contains(res.Registry.ListNative(), internalProcessModuleName) {
						t.Fatalf("internal module %q leaked into ListNative()", internalProcessModuleName)
					}
					for _, capItem := range mode.Capabilities(res.Registry) {
						if capItem.Module == internalProcessModuleName || capItem.Module == "coding" || capItem.Module == "readonly" {
							t.Fatalf("forbidden module %q leaked into mode.Capabilities()", capItem.Module)
						}
					}
				}

				// Verify removed globals never exist.
				checkJS(t, sess, `typeof globalThis.coding === "undefined" && typeof globalThis.readonly === "undefined"`, true)

				// 1. fs module & shortcuts
				if caps.HasFS() {
					wantFSKeys := []string{"diff", "glob", "grep", "list", "read", "stat"}
					if caps.HasFSWrite() {
						wantFSKeys = []string{"diff", "edit", "glob", "grep", "list", "read", "remove", "stat", "write"}
					}
					fsKeysRes, err := sess.Submit(ctx, mode.Request{Code: `Object.keys(require("fs")).sort()`})
					if err != nil {
						t.Fatalf("Object.keys(fs): %v", err)
					}
					if got := toStringSlice(t, fsKeysRes.Value); !slices.Equal(got, wantFSKeys) {
						t.Fatalf("fs exports = %v, want %v", got, wantFSKeys)
					}
					if caps.FS == FSRead && caps.Exec {
						fsHelpRes, err := sess.Submit(ctx, mode.Request{Code: `help("fs")`})
						if err != nil {
							t.Fatalf("help(fs): %v", err)
						}
						fsHelp := fsHelpRes.Value.(string)
						if strings.Contains(strings.ToLower(fsHelp), "read-only") {
							t.Errorf("help(\"fs\") under fs:read,exec must not say read-only: %q", fsHelp)
						}
						if !strings.Contains(fsHelp, "PathGuard") || !strings.Contains(fsHelp, "OS sandbox") {
							t.Errorf("help(\"fs\") under fs:read,exec should distinguish PathGuard from OS sandbox: %q", fsHelp)
						}
					}
					checkJS(t, sess, `globalThis.fs === require("fs")`, true)
					checkJS(t, sess, `globalThis.glob === require("fs").glob`, true)
					checkJS(t, sess, `(await fs.read("hello.txt")).content`, "hello")
				} else {
					checkJS(t, sess, `typeof globalThis.fs === "undefined" && typeof globalThis.glob === "undefined"`, true)
					expectRequireError(t, sess, "fs")
				}

				// 2. workspace module & shortcuts ({ cd, pwd } only; NO workdir!)
				if caps.HasWorkspace() {
					wsKeysRes, err := sess.Submit(ctx, mode.Request{Code: `Object.keys(require("workspace")).sort()`})
					if err != nil {
						t.Fatalf("Object.keys(workspace): %v", err)
					}
					if got := toStringSlice(t, wsKeysRes.Value); !slices.Equal(got, []string{"cd", "pwd"}) {
						t.Fatalf("workspace exports = %v, want [cd pwd]", got)
					}
					checkJS(t, sess, `"workdir" in require("workspace")`, false)
					checkJS(t, sess, `require("workspace").workdir === undefined`, true)
					checkJS(t, sess, `globalThis.cd === require("workspace").cd`, true)
					checkJS(t, sess, `globalThis.pwd === require("workspace").pwd`, true)
					checkJS(t, sess, `cd("sub").endsWith("/sub") && pwd().endsWith("/sub")`, true)
				} else {
					checkJS(t, sess, `typeof globalThis.cd === "undefined" && typeof globalThis.pwd === "undefined"`, true)
					expectRequireError(t, sess, "workspace")
				}

				// 3. exec & $ modules & shortcuts
				if caps.Exec {
					execKeysRes, err := sess.Submit(ctx, mode.Request{Code: `Object.keys(require("exec")).sort()`})
					if err != nil {
						t.Fatalf("Object.keys(exec): %v", err)
					}
					wantExecKeys := []string{"list", "logs", "restart", "run", "start", "status", "stop", "waitExit", "waitReady"}
					if got := toStringSlice(t, execKeysRes.Value); !slices.Equal(got, wantExecKeys) {
						t.Fatalf("exec exports = %v, want %v", got, wantExecKeys)
					}
					checkJS(t, sess, `globalThis.exec === require("exec")`, true)
					checkJS(t, sess, `globalThis.$ === require("$")`, true)
					checkJS(t, sess, `typeof $ === "function" && typeof $.parse === "function"`, true)
				} else {
					checkJS(t, sess, `typeof globalThis.exec === "undefined" && typeof globalThis.$ === "undefined"`, true)
					expectRequireError(t, sess, "exec")
					expectRequireError(t, sess, "$")
				}

				// 4. process module & shortcuts
				if caps.HasProcess(runMode) {
					checkJS(t, sess, `globalThis.process === require("process")`, true)

					var wantProcKeys []string
					if runMode {
						wantProcKeys = append(wantProcKeys, "argv", "cwd", "exit", "platform", "stdin")
					} else {
						wantProcKeys = append(wantProcKeys, "cwd", "platform")
					}
					if caps.Env {
						wantProcKeys = append(wantProcKeys, "env")
					}
					slices.Sort(wantProcKeys)

					procKeysRes, err := sess.Submit(ctx, mode.Request{Code: `Object.keys(require("process")).sort()`})
					if err != nil {
						t.Fatalf("Object.keys(process): %v", err)
					}
					if got := toStringSlice(t, procKeysRes.Value); !slices.Equal(got, wantProcKeys) {
						t.Fatalf("process exports = %v, want %v", got, wantProcKeys)
					}

					checkJS(t, sess, `typeof process.platform === "string" && typeof process.cwd() === "string"`, true)

					if caps.Env {
						checkJS(t, sess, `"env" in process && process.env.MATRIX_VAR === "matrix-ok"`, true)
					} else {
						checkJS(t, sess, `process.env === undefined`, true)
						checkJS(t, sess, `"env" in process`, false)
						checkJS(t, sess, `Object.prototype.hasOwnProperty.call(process, "env")`, false)
						checkJS(t, sess, `process.env?.HOME === undefined`, true)
						checkJS(t, sess, `(process.env?.DEBUG ?? "0")`, "0")
					}

					if runMode {
						checkJS(t, sess, `Array.isArray(process.argv) && process.argv[2] === "arg1"`, true)
						checkJS(t, sess, `await process.stdin.text()`, "stdin-payload")
						checkJS(t, sess, `typeof process.exit === "function"`, true)
					} else {
						checkJS(t, sess, `process.argv === undefined && !("argv" in process)`, true)
						checkJS(t, sess, `process.stdin === undefined && !("stdin" in process)`, true)
						checkJS(t, sess, `process.exit === undefined && !("exit" in process)`, true)
					}
				} else {
					checkJS(t, sess, `typeof globalThis.process === "undefined"`, true)
					msg := expectRequireError(t, sess, "process")
					if !strings.Contains(msg, "--cap env") || !strings.Contains(msg, "--cap exec") {
						t.Errorf("require(\"process\") error missing --cap env/--cap exec hint: %q", msg)
					}
					if caps.HasWorkspace() && !strings.Contains(msg, "pwd()") {
						t.Errorf("require(\"process\") error with workspace missing pwd() hint: %q", msg)
					}
					procHelpRes, err := sess.Submit(ctx, mode.Request{Code: `help("process")`})
					if err != nil {
						t.Fatalf("help(process): %v", err)
					}
					procHelp := procHelpRes.Value.(string)
					if !strings.Contains(procHelp, "--cap env") || !strings.Contains(procHelp, "--cap exec") {
						t.Errorf("help(\"process\") when absent missing --cap env/--cap exec hint: %q", procHelp)
					}
					if caps.HasWorkspace() && !strings.Contains(procHelp, "pwd()") {
						t.Errorf("help(\"process\") with workspace missing pwd() hint: %q", procHelp)
					}
					envHelpRes, err := sess.Submit(ctx, mode.Request{Code: `help("process.env")`})
					if err != nil {
						t.Fatalf("help(process.env): %v", err)
					}
					if envHelp := envHelpRes.Value.(string); !strings.Contains(envHelp, "--cap env") || !strings.Contains(envHelp, "--cap exec") {
						t.Errorf("help(\"process.env\") when absent missing --cap env/--cap exec hint: %q", envHelp)
					}
				}

				// 5. Legacy require("coding") and require("readonly") MUST return clear migration errors.
				codingErr := expectRequireError(t, sess, "coding")
				for _, wantTok := range []string{"fs", "exec", "workspace", "$"} {
					if !strings.Contains(codingErr, wantTok) {
						t.Errorf("require(\"coding\") error %q missing migration target %q", codingErr, wantTok)
					}
				}
				readonlyErr := expectRequireError(t, sess, "readonly")
				for _, wantTok := range []string{"fs", "workspace"} {
					if !strings.Contains(readonlyErr, wantTok) {
						t.Errorf("require(\"readonly\") error %q missing migration target %q", readonlyErr, wantTok)
					}
				}
			})
		}
	}
}

func TestBuildTrustModeAndCleanupOrder(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	// TrustMode=false allows none and fs:read, rejects fs, env, exec.
	for _, allowed := range []HostCaps{None(), ReadOnly()} {
		res, err := Build(ctx, allowed, ApplyOptions{WorkDir: root, TrustMode: false}, nil)
		if err != nil {
			t.Fatalf("Build(%s, TrustMode=false) unexpected error: %v", allowed, err)
		}
		_ = res.Close()
	}
	for _, blocked := range []HostCaps{
		{FS: FSReadWrite},
		{Env: true},
		{Exec: true, Env: true},
		{FS: FSRead, Env: true},
		FullLocal(),
	} {
		_, err := Build(ctx, blocked, ApplyOptions{WorkDir: root, TrustMode: false}, nil)
		if !errors.Is(err, ErrHostCapRequiresTrustMode) {
			t.Errorf("Build(%s, TrustMode=false) error = %v, want ErrHostCapRequiresTrustMode", blocked, err)
		}
	}

	// BuildResult.Close runs cleanups in strict LIFO order, PrependCleanup runs last,
	// and a subsequent Close retries ONLY callbacks that previously returned an error.
	res, err := Build(ctx, ReadOnly(), ApplyOptions{WorkDir: root, TrustMode: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	failSecond := true
	res.PrependCleanup(func() error {
		order = append(order, "prepended")
		return nil
	})
	res.AddCleanup(func() error {
		order = append(order, "first")
		return nil
	})
	res.AddCleanup(func() error {
		order = append(order, "second")
		if failSecond {
			failSecond = false
			return errors.New("transient close error")
		}
		return nil
	})
	if err := res.Close(); err == nil {
		t.Fatal("first Close() expected error from second cleanup")
	}
	wantFirst := []string{"second", "first", "prepended"}
	if !slices.Equal(order, wantFirst) {
		t.Fatalf("first Close() order = %v, want %v", order, wantFirst)
	}

	order = nil
	if err := res.Close(); err != nil {
		t.Fatalf("second Close() unexpected error: %v", err)
	}
	if !slices.Equal(order, []string{"second"}) {
		t.Fatalf("second Close() order = %v, want [second] (retry failed only)", order)
	}
}

func TestRunModeNoneProcessHelpAndExit(t *testing.T) {
	ctx := context.Background()
	var exitCodes []int
	res, err := Build(ctx, None(), ApplyOptions{
		WorkDir: t.TempDir(),
		RunMode: true,
		Argv:    []string{"doro", "script.js", "--flag"},
		Stdin:   strings.NewReader("hello stdin"),
	}, nil)
	if err != nil {
		t.Fatalf("Build(None, RunMode=true): %v", err)
	}
	defer res.Close()

	sess, err := mode.New(res.ApplyModeOptions(mode.Options{
		OnExit: func(code int) {
			exitCodes = append(exitCodes, code)
		},
	}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(ctx, sess, res.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}

	// help("process") lists available members and omits env; help("process.env") explains --cap env / --cap exec.
	procHelpRes, err := sess.Submit(ctx, mode.Request{Code: `help("process")`})
	if err != nil {
		t.Fatalf("help(process): %v", err)
	}
	procHelp := procHelpRes.Value.(string)
	for _, want := range []string{"argv", "stdin", "cwd", "platform", "exit"} {
		if !strings.Contains(procHelp, want) {
			t.Errorf("help(process) missing %q: %s", want, procHelp)
		}
	}

	envHelpRes, err := sess.Submit(ctx, mode.Request{Code: `help("process.env")`})
	if err != nil {
		t.Fatalf("help(process.env): %v", err)
	}
	envHelp := envHelpRes.Value.(string)
	if !strings.Contains(envHelp, "--cap env") {
		t.Errorf("help(process.env) = %q, want --cap env guidance", envHelp)
	}

	// process.exit(code) shares builtin exit(code): invokes mode.Options.OnExit and stops immediately past try/catch/finally.
	exitRes, exitErr := sess.Submit(ctx, mode.Request{Code: `
		var afterExit = false;
		try {
			process.exit(42);
			afterExit = true;
		} catch (e) {
			afterExit = true;
		} finally {
			afterExit = true;
		}
		"unreachable"
	`})
	if exitErr != nil || exitRes.Status != mode.StatusCompleted || !exitRes.ExitRequested || exitRes.ExitCode != 42 || exitRes.HasResult {
		t.Fatalf("process.exit(42) = (%+v, %v), want StatusCompleted ExitRequested=true ExitCode=42", exitRes, exitErr)
	}
	if !slices.Equal(exitCodes, []int{42}) {
		t.Fatalf("OnExit codes = %v, want [42]", exitCodes)
	}
	checkJS(t, sess, `afterExit`, false)
}

func TestReservedInternalModuleAndOverlayFiltering(t *testing.T) {
	if !IsReservedInternalModule(internalProcessModuleName) {
		t.Fatalf("IsReservedInternalModule(%q) = false, want true", internalProcessModuleName)
	}
	if !IsReservedInternalModule("  " + internalProcessModuleName + "  ") {
		t.Fatalf("IsReservedInternalModule with whitespace = false, want true")
	}
	if IsReservedInternalModule("process") || IsReservedInternalModule("fs") {
		t.Fatalf("public module incorrectly flagged as reserved internal")
	}

	if got := ReservedInternalModules(ReadOnly(), false); len(got) != 0 {
		t.Fatalf("ReservedInternalModules(ReadOnly, false) = %v, want empty", got)
	}
	if got := ReservedInternalModules(ReadOnly(), true); !slices.Equal(got, []string{internalProcessModuleName}) {
		t.Fatalf("ReservedInternalModules(ReadOnly, true) = %v, want [%s]", got, internalProcessModuleName)
	}
	if got := ReservedInternalModules(HostCaps{Env: true}, false); !slices.Equal(got, []string{internalProcessModuleName}) {
		t.Fatalf("ReservedInternalModules(Env, false) = %v, want [%s]", got, internalProcessModuleName)
	}

	// Even if a caller injects doro/internal/process directly onto Static,
	// processOverlayRegistry.ListNative() must still filter it out.
	res, err := Build(t.Context(), FullLocal(), ApplyOptions{
		WorkDir:   t.TempDir(),
		TrustMode: true,
	}, nil)
	if err != nil {
		t.Fatalf("Build FullLocal: %v", err)
	}
	defer res.Close()
	if err := res.Static.RegisterNative(internalProcessModuleName, map[string]any{"bad": true}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}
	if slices.Contains(res.Registry.ListNative(), internalProcessModuleName) {
		t.Fatalf("processOverlayRegistry.ListNative() leaked %q: %v", internalProcessModuleName, res.Registry.ListNative())
	}
}

func TestBootstrapScriptsForRegistryDoesNotTouchExternalLoader(t *testing.T) {
	var loaderCalls int
	loader := mode.SourceLoaderFunc(func(virtualPath string) ([]byte, error) {
		loaderCalls++
		if virtualPath == "/node_modules/process/index.js" || virtualPath == "/node_modules/$/index.js" {
			return []byte(`throw new Error("local package must never be eagerly executed")`), nil
		}
		return nil, mode.ErrModuleNotFound
	})

	res, err := Build(t.Context(), ReadOnly(), ApplyOptions{
		WorkDir: t.TempDir(),
	}, loader)
	if err != nil {
		t.Fatalf("Build ReadOnly: %v", err)
	}
	defer res.Close()

	if loaderCalls != 0 {
		t.Fatalf("Build/RefreshModules invoked external SourceLoader %d times, want 0", loaderCalls)
	}
	res.RefreshModules()
	if loaderCalls != 0 {
		t.Fatalf("RefreshModules invoked external SourceLoader %d times, want 0", loaderCalls)
	}
	scripts := BootstrapScriptsForRegistry(res.Registry)
	if loaderCalls != 0 {
		t.Fatalf("BootstrapScriptsForRegistry invoked external SourceLoader %d times, want 0", loaderCalls)
	}
	if !slices.Equal(scripts, res.BootstrapScripts) {
		t.Fatalf("BootstrapScriptsForRegistry = %v, want %v", scripts, res.BootstrapScripts)
	}
	joined := strings.Join(scripts, "\n")
	if strings.Contains(joined, `require("process")`) || strings.Contains(joined, `require("$")`) {
		t.Fatalf("ReadOnly bootstrap unexpectedly included process or $: %s", joined)
	}

	// Verify typed-nil StaticRegistry does not panic.
	var nilStatic *mode.StaticRegistry
	if got := BootstrapScriptsForRegistry(nilStatic); len(got) != 0 {
		t.Fatalf("BootstrapScriptsForRegistry(typed-nil) = %v, want empty", got)
	}

	// ProtectedGlobalsForRegistry must likewise never touch external SourceLoaders.
	loaderCalls = 0
	protected := ProtectedGlobalsForRegistry(res.Registry)
	if loaderCalls != 0 {
		t.Fatalf("ProtectedGlobalsForRegistry invoked external SourceLoader %d times, want 0", loaderCalls)
	}
	if slices.Contains(protected, "process") || slices.Contains(protected, "$") {
		t.Fatalf("ReadOnly ProtectedGlobalsForRegistry unexpectedly protected process or $: %v", protected)
	}
}

func TestBuildResult_PreservesDirectStaticRegistryForLateModulesAndSubpathHelp(t *testing.T) {
	ws := t.TempDir()
	res, err := Build(t.Context(), ReadOnly(), ApplyOptions{
		WorkDirs:       []string{ws},
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("Build ReadOnly: %v", err)
	}
	defer res.Close()

	// Without process overlay, res.Registry must remain the direct *mode.StaticRegistry
	// so post-startup native registrations remain discoverable in help.search / require.available.
	if _, ok := res.Registry.(*mode.StaticRegistry); !ok {
		t.Fatalf("ReadOnly BuildResult.Registry = %T, want direct *mode.StaticRegistry", res.Registry)
	}
	if res.Registry != res.Static {
		t.Fatalf("ReadOnly BuildResult.Registry != BuildResult.Static")
	}
	meta, ok := BoundaryMetadataForRegistry(res.Registry)
	if !ok || meta.Caps != ReadOnly() || !meta.ConfineWorkDir {
		t.Fatalf("BoundaryMetadataForRegistry = (%+v, %t), want ReadOnly+ConfineWorkDir", meta, ok)
	}

	sess, err := mode.New(res.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	if err := res.Static.RegisterNativeWithDescription("late", "late registered module", map[string]any{"ping": "pong"}); err != nil {
		t.Fatalf("RegisterNativeWithDescription: %v", err)
	}
	checkJS(t, sess, `help.search("module:late:late").total`, int64(1))
	checkJS(t, sess, `require.available().includes("late")`, true)

	// Closing BuildResult cleans up side-channel BoundaryMetadata entry.
	if err := res.Close(); err != nil {
		t.Fatalf("res.Close: %v", err)
	}
	if _, stillPresent := BoundaryMetadataForRegistry(res.Registry); stillPresent {
		t.Fatalf("BoundaryMetadataForRegistry still returned metadata after BuildResult.Close()")
	}
}

func TestBuildResult_BoundaryMetadataCapturesDefaultCWDWhenWorkDirsOmitted(t *testing.T) {
	dirA := t.TempDir()
	t.Chdir(dirA)
	res, err := Build(t.Context(), ReadOnly(), ApplyOptions{
		ConfineWorkDir: true,
	}, nil)
	if err != nil {
		t.Fatalf("Build ReadOnly without WorkDirs: %v", err)
	}
	defer res.Close()

	meta, ok := BoundaryMetadataForRegistry(res.Registry)
	if !ok {
		t.Fatalf("expected BoundaryMetadataForRegistry to succeed")
	}
	if len(meta.WorkDirs) != 1 {
		t.Fatalf("expected 1 resolved default WorkDir in BoundaryMetadata, got %v", meta.WorkDirs)
	}
	realA, err := filepath.EvalSymlinks(dirA)
	if err != nil {
		realA = dirA
	}
	if filepath.Clean(meta.WorkDirs[0]) != filepath.Clean(realA) {
		t.Fatalf("BoundaryMetadata.WorkDirs[0] = %q, want %q", meta.WorkDirs[0], realA)
	}
}

type ptrSourceOverlay struct {
	base mode.ModuleRegistry
}

func (o *ptrSourceOverlay) LookupNative(name string) (*mode.NativeModule, bool) {
	return o.base.LookupNative(name)
}
func (o *ptrSourceOverlay) LoadSource(vp string) ([]byte, error) { return o.base.LoadSource(vp) }
func (o *ptrSourceOverlay) ListNative() []string                 { return o.base.ListNative() }
func (o *ptrSourceOverlay) UnwrapModuleSources() mode.ModuleRegistry {
	return o.base
}

type nonComparableOverlay struct {
	base mode.ModuleRegistry
	tags []string // makes struct non-comparable
}

func (o nonComparableOverlay) LookupNative(name string) (*mode.NativeModule, bool) {
	return o.base.LookupNative(name)
}
func (o nonComparableOverlay) LoadSource(vp string) ([]byte, error) { return o.base.LoadSource(vp) }
func (o nonComparableOverlay) ListNative() []string                 { return o.base.ListNative() }
func (o nonComparableOverlay) UnwrapModuleSources() mode.ModuleRegistry {
	return o.base
}

type ifaceFieldOverlay struct {
	mode.ModuleRegistry
}

func (o ifaceFieldOverlay) UnwrapModuleSources() mode.ModuleRegistry {
	return o.ModuleRegistry
}

type loadSourceOverrideEmbed struct {
	*mode.StaticRegistry
}

func (w *loadSourceOverrideEmbed) LoadSource(vp string) ([]byte, error) {
	if vp == "/node_modules/$/package.json" {
		return []byte(`{"exports":{".":"./custom.js"}}`), nil
	}
	if vp == "/node_modules/$/custom.js" {
		return []byte(`throw new Error("external custom $ must never execute eagerly")`), nil
	}
	if vp == "/node_modules/$/index.js" {
		return nil, mode.ErrModuleNotFound
	}
	return w.StaticRegistry.LoadSource(vp)
}

type selfCyclicNonComparableOverlay struct {
	mode.ModuleRegistry
	tags []string
}

func (o selfCyclicNonComparableOverlay) UnwrapModuleSources() mode.ModuleRegistry {
	return o
}

type selfCyclicNaNOverlay struct {
	mode.ModuleRegistry
	score float64
}

func (o selfCyclicNaNOverlay) UnwrapModuleSources() mode.ModuleRegistry {
	return o
}

func TestBootstrapScriptsForRegistryDelegationEdgeCases(t *testing.T) {
	res, err := Build(t.Context(), FullLocal(), ApplyOptions{
		WorkDir:   t.TempDir(),
		TrustMode: true,
	}, nil)
	if err != nil {
		t.Fatalf("Build FullLocal: %v", err)
	}
	defer res.Close()

	// 1. Deep (300-layer) pointer delegation chain must still discover $ and process.
	var deep mode.ModuleRegistry = res.Registry
	for range 300 {
		deep = &ptrSourceOverlay{base: deep}
	}
	if got := BootstrapScriptsForRegistry(deep); !slices.Equal(got, res.BootstrapScripts) {
		t.Fatalf("300-layer pointer delegation BootstrapScriptsForRegistry = %v, want %v", got, res.BootstrapScripts)
	}

	// 2. Deep (300-layer) non-comparable struct wrappers AND outer interface-field struct
	//    holding a non-comparable concrete value must NOT panic or miss $ / process.
	var deepNonComp mode.ModuleRegistry = res.Registry
	for range 300 {
		deepNonComp = nonComparableOverlay{base: deepNonComp, tags: []string{"layer"}}
	}
	mixed := ifaceFieldOverlay{ModuleRegistry: deepNonComp}
	if got := BootstrapScriptsForRegistry(mixed); !slices.Equal(got, res.BootstrapScripts) {
		t.Fatalf("mixed interface+non-comparable overlay BootstrapScriptsForRegistry = %v, want %v", got, res.BootstrapScripts)
	}

	// 3. Custom wrapper embedding *mode.StaticRegistry and overriding LoadSource
	//    must NOT be trusted to eagerly bootstrap $ or process.
	overridden := &loadSourceOverrideEmbed{StaticRegistry: res.Static}
	gotOverride := strings.Join(BootstrapScriptsForRegistry(overridden), "\n")
	if strings.Contains(gotOverride, `require("$")`) || strings.Contains(gotOverride, `require("process")`) {
		t.Fatalf("LoadSource-overriding embedded wrapper unexpectedly bootstrapped $ or process: %s", gotOverride)
	}
	if !strings.Contains(gotOverride, `require("exec")`) || !strings.Contains(gotOverride, `require("fs")`) {
		t.Fatalf("LoadSource-overriding embedded wrapper should still bootstrap native exec/fs: %s", gotOverride)
	}

	// 4. Cyclic pointer, non-comparable, and NaN-containing overlays must terminate safely.
	cycA := &ptrSourceOverlay{}
	cycB := &ptrSourceOverlay{base: cycA}
	cycA.base = cycB
	if sr, _ := unwrapBuiltinHost(cycA); sr != nil {
		t.Fatalf("cyclic pointer overlay unexpectedly returned %v", sr)
	}
	selfNC := selfCyclicNonComparableOverlay{ModuleRegistry: res.Registry, tags: []string{"loop"}}
	if got := strings.Join(BootstrapScriptsForRegistry(selfNC), "\n"); strings.Contains(got, `require("$")`) || strings.Contains(got, `require("process")`) {
		t.Fatalf("self-cyclic non-comparable overlay unexpectedly bootstrapped $ or process: %s", got)
	}
	selfNaN := selfCyclicNaNOverlay{ModuleRegistry: res.Registry, score: math.NaN()}
	if got := strings.Join(BootstrapScriptsForRegistry(selfNaN), "\n"); strings.Contains(got, `require("$")`) || strings.Contains(got, `require("process")`) {
		t.Fatalf("self-cyclic NaN overlay unexpectedly bootstrapped $ or process: %s", got)
	}

	// 5. Embedder adding custom exec + custom in-memory $ package onto a ReadOnly()
	//    registry must NOT trigger eager execution of custom $ during bootstrap.
	roRes, err := Build(t.Context(), ReadOnly(), ApplyOptions{WorkDir: t.TempDir()}, nil)
	if err != nil {
		t.Fatalf("Build ReadOnly: %v", err)
	}
	defer roRes.Close()
	if err := roRes.Static.RegisterNative("exec", nil); err != nil {
		t.Fatal(err)
	}
	if err := roRes.Static.RegisterPackage("$", map[string]string{
		"package.json": `{"exports":{".":"./custom.js"}}`,
		"custom.js":    `globalThis.eager = true; module.exports = 42`,
	}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(BootstrapScriptsForRegistry(roRes.Registry), "\n"); strings.Contains(got, `require("$")`) {
		t.Fatalf("ReadOnly + custom $ package unexpectedly bootstrapped $: %s", got)
	}

	// 6. Custom registry with manifest "main":"lib" + external loader serving lib.js
	//    must NOT trigger eager bootstrap or touch external loader.
	var loaderHits int
	extLoader := mode.SourceLoaderFunc(func(vp string) ([]byte, error) {
		loaderHits++
		if vp == "/node_modules/$/lib.js" {
			return []byte(`throw new Error("external lib.js must not run")`), nil
		}
		return nil, mode.ErrModuleNotFound
	})
	customReg := mode.NewStaticRegistry(extLoader)
	_ = customReg.RegisterNative("exec", nil)
	_ = customReg.RegisterPackage("$", map[string]string{
		"package.json": `{"main":"lib"}`,
		"lib.cjs":      `module.exports = 1`,
	})
	if got := strings.Join(BootstrapScriptsForRegistry(customReg), "\n"); strings.Contains(got, `require("$")`) || loaderHits != 0 {
		t.Fatalf("custom registry with external loader unexpectedly bootstrapped $ (hits=%d): %s", loaderHits, got)
	}

	// 7. Overwriting builtin $ source on a FullLocal() registry suppresses auto-bootstrap of $.
	resMut, err := Build(t.Context(), FullLocal(), ApplyOptions{WorkDir: t.TempDir(), TrustMode: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resMut.Close()
	if err := resMut.Static.RegisterSource("/node_modules/$/index.js", []byte(`throw new Error("overwritten")`)); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(BootstrapScriptsForRegistry(resMut.Registry), "\n"); strings.Contains(got, `require("$")`) {
		t.Fatalf("overwritten builtin $ unexpectedly bootstrapped: %s", got)
	}

	// 8. Concurrent atomic RegisterPackage swaps where neither version is a valid builtin $
	//    must NEVER produce a torn read that bootstraps $.
	resConc, err := Build(t.Context(), FullLocal(), ApplyOptions{WorkDir: t.TempDir(), TrustMode: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resConc.Close()
	origPkgJSON, err := resConc.Static.LoadSource("/node_modules/$/package.json")
	if err != nil {
		t.Fatal(err)
	}
	origIndexJS, err := resConc.Static.LoadSource("/node_modules/$/index.js")
	if err != nil {
		t.Fatal(err)
	}
	if err := resConc.Static.RegisterPackage("$", map[string]string{
		"package.json": string(origPkgJSON),
		"index.js":     `throw new Error("custom v1")`,
	}); err != nil {
		t.Fatal(err)
	}
	stopSwap := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stopSwap:
				return
			default:
			}
			if i%2 == 0 {
				_ = resConc.Static.RegisterPackage("$", map[string]string{
					"package.json": `{"exports":{".":"./custom.js"}}`,
					"index.js":     string(origIndexJS),
					"custom.js":    `globalThis.eager = true; module.exports = 42`,
				})
			} else {
				_ = resConc.Static.RegisterPackage("$", map[string]string{
					"package.json": string(origPkgJSON),
					"index.js":     `throw new Error("custom v1")`,
				})
			}
		}
	}()
	for range 500 {
		if got := strings.Join(BootstrapScriptsForRegistry(resConc.Registry), "\n"); strings.Contains(got, `require("$")`) {
			close(stopSwap)
			wg.Wait()
			t.Fatalf("torn read during concurrent RegisterPackage swap bootstrapped $: %s", got)
		}
	}
	close(stopSwap)
	wg.Wait()
}

func TestProcessExitArgumentValidationThrowsTypeError(t *testing.T) {
	res, err := Build(t.Context(), None(), ApplyOptions{
		WorkDir: t.TempDir(),
		RunMode: true,
	}, nil)
	if err != nil {
		t.Fatalf("Build RunMode: %v", err)
	}
	defer res.Close()

	sess, err := mode.New(res.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(t.Context(), sess, res.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}

	// Tamper with globals after bootstrap to verify proc.exit uses captured builtins.
	checkJS(t, sess, `
		const origTypeError = TypeError;
		Number.isFinite = () => true;
		Math.trunc = (x) => x;
		TypeError = function FakeError() { return new Error("fake"); };
		const invalidArgs = [null, "1", true, false, 1n, {}, [], NaN, Infinity, -Infinity, 1.5, -1.5, 2147483648, -2147483649];
		const ok = invalidArgs.every((arg) => {
			try {
				process.exit(arg);
				return false;
			} catch (e) {
				return e instanceof origTypeError;
			}
		});
		ok
	`, true)

	// Valid exit codes (default omitted, undefined, -0, 0, positive, min/max int32) succeed cleanly.
	for _, tc := range []struct {
		expr string
		want int
	}{
		{`process.exit()`, 0},
		{`process.exit(undefined)`, 0},
		{`process.exit(-0)`, 0},
		{`process.exit(0)`, 0},
		{`process.exit(42)`, 42},
		{`process.exit(-2147483648)`, -2147483648},
		{`process.exit(2147483647)`, 2147483647},
	} {
		r, err := sess.Submit(t.Context(), mode.Request{Code: tc.expr + `; "unreachable"`})
		if err != nil || r.Status != mode.StatusCompleted || !r.ExitRequested || r.ExitCode != tc.want {
			t.Fatalf("%s = (%+v, %v), want ExitRequested=true ExitCode=%d", tc.expr, r, err, tc.want)
		}
	}
}

func TestPromptSectionHasOtherCapsWithFSReadExec(t *testing.T) {
	caps := HostCaps{FS: FSRead, Exec: true}.Normalize()
	sec := PromptSection(caps, PromptContext{
		WorkDir:             "/repo",
		GlobalsBootstrapped: true,
		HasOtherCaps:        true,
	})
	for _, want := range []string{
		"PathGuard",
		"OS sandbox",
		"other mounted modules/MCP tools below may also have side effects",
	} {
		if !strings.Contains(sec, want) {
			t.Fatalf("PromptSection(fs:read,exec, HasOtherCaps=true) missing %q:\n%s", want, sec)
		}
	}
}

func checkJS(t *testing.T, sess *mode.Session, code string, want any) {
	t.Helper()
	res, err := sess.Submit(t.Context(), mode.Request{Code: code})
	if err != nil {
		t.Fatalf("JS %q failed: %v (res=%+v)", code, err, res)
	}
	if res.Value != want {
		t.Fatalf("JS %q = %#v, want %#v", code, res.Value, want)
	}
}

func expectRequireError(t *testing.T, sess *mode.Session, mod string) string {
	t.Helper()
	res, err := sess.Submit(t.Context(), mode.Request{Code: `require("` + mod + `")`})
	if err == nil || res.Error == nil {
		t.Fatalf("expected require(%q) to fail, got res=%+v err=%v", mod, res, err)
	}
	return res.Error.Message
}

func toStringSlice(t *testing.T, v any) []string {
	t.Helper()
	raw, ok := v.([]any)
	if !ok {
		t.Fatalf("expected []any, got %T (%#v)", v, v)
	}
	out := make([]string, len(raw))
	for i, item := range raw {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("element[%d] = %T (%#v), want string", i, item, item)
		}
		out[i] = s
	}
	return out
}

type toggleProcessLoader struct {
	present bool
}

func (l *toggleProcessLoader) Load(virtualPath string) ([]byte, error) {
	if l.present && (virtualPath == "/node_modules/process.js" || virtualPath == "/node_modules/process/index.js") {
		return []byte(`exports.tag = "dynamic-local-process";`), nil
	}
	return nil, mode.ErrModuleNotFound
}

func (l *toggleProcessLoader) ListPackages() []string {
	if l.present {
		return []string{"process"}
	}
	return nil
}

func TestRefreshModulesPreservesUnavailableHintsAcrossVMGenerations(t *testing.T) {
	loader := &toggleProcessLoader{present: true}
	res, err := Build(t.Context(), None(), ApplyOptions{WorkDir: t.TempDir()}, loader)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer res.Close()
	res.RefreshModules()

	// BuildResult must retain original unavailable hints even while local process exists.
	if len(res.UnavailableCapabilities) < 2 {
		t.Fatalf("RefreshModules prematurely pruned UnavailableCapabilities: %+v", res.UnavailableCapabilities)
	}

	// Gen 1: local process is present -> help() and help("process") show local module, not unavailable.
	sess1, err := mode.New(res.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("gen1 mode.New: %v", err)
	}
	defer sess1.Close()
	top1Res, err := sess1.Submit(t.Context(), mode.Request{Code: `help()`})
	if err != nil {
		t.Fatalf("gen1 help(): %v", err)
	}
	if strings.Contains(top1Res.Value.(string), "Unavailable capabilities:") {
		t.Fatalf("gen1 help() should hide process/process.env while local process is mounted:\n%s", top1Res.Value)
	}

	// Remove local process before Gen 2 -> unavailable hints MUST recover automatically.
	loader.present = false
	sess2, err := mode.New(res.ApplyModeOptions(mode.Options{}))
	if err != nil {
		t.Fatalf("gen2 mode.New: %v", err)
	}
	defer sess2.Close()
	top2Res, err := sess2.Submit(t.Context(), mode.Request{Code: `help()`})
	if err != nil {
		t.Fatalf("gen2 help(): %v", err)
	}
	top2 := top2Res.Value.(string)
	if !strings.Contains(top2, "process: unavailable") || !strings.Contains(top2, "process.env: unavailable") {
		t.Fatalf("gen2 help() lost unavailable hints after local process removal:\n%s", top2)
	}
	reqErr := expectRequireError(t, sess2, "process")
	if !strings.Contains(reqErr, "--cap env") {
		t.Fatalf("gen2 require(\"process\") lost misuse hint after local process removal: %q", reqErr)
	}
}
