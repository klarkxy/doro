package hostcap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

func filteredHostEnv(excludeKeys ...string) []string {
	raw := os.Environ()
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		skip := false
		for _, ex := range excludeKeys {
			if strings.EqualFold(k, ex) {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, entry)
		}
	}
	return out
}

func TestDollarAndExecEnvOverrideConcurrencyAndArchiveIsolation(t *testing.T) {
	// Prove test isolation even when the runner environment exports GOOS/UNIQUE/EXTRA.
	t.Setenv("GOOS", "host-leaked-goos")
	t.Setenv("UNIQUE", "host-leaked-unique")
	t.Setenv("EXTRA", "host-leaked-extra")

	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)

	// Wire BindWindow with a WindowChange observer to prove single-command env
	// overrides NEVER emit archive/window change notifications.
	var (
		changeMu sync.Mutex
		changes  []WindowChange
	)
	bind := BindWindow(wsDir, nil, nil, func(ch WindowChange) {
		changeMu.Lock()
		changes = append(changes, ch)
		changeMu.Unlock()
	})

	buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
		WorkDir:   wsDir,
		TrustMode: true,
		InitialEnv: append(
			filteredHostEnv("GOOS", "UNIQUE", "EXTRA", "BASE_KEEP", "DROP_ME", "SHARED", "SNAP_VAR", "EXTRA_TAG"),
			parityHelperEnv+"=1",
			"BASE_KEEP=from-window",
			"DROP_ME=inherited-val",
			"SHARED=orig",
		),
	}, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer buildRes.Close()

	sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{
		WithHostContext: bind,
	}))
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()
	if err := BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
		t.Fatalf("BootstrapSession: %v", err)
	}

	// Trigger initial binding resolution before recording changes.
	if _, err := sess.Submit(context.Background(), mode.Request{Code: `pwd()`}); err != nil {
		t.Fatalf("prime binding: %v", err)
	}
	changeMu.Lock()
	changes = nil
	changeMu.Unlock()

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			const mutObj = { GOOS: "plan9", EXTRA: "snap" };
			const pDollarMut = $` + "`${inputs.exe} env-multi BASE_KEEP DROP_ME SHARED GOOS EXTRA UNIQUE`" + `.env(mutObj).json();
			// Mutating the JS object passed to .env() after chaining must NOT affect the command.
			mutObj.GOOS = "mutated-too-late";
			mutObj.EXTRA = "mutated";

			const [r1, r2, r3, r4, r5, r6] = await Promise.all([
				exec.run(inputs.exe, ["env-multi", "BASE_KEEP", "DROP_ME", "SHARED", "GOOS", "UNIQUE"], {
					env: { GOOS: "linux", DROP_ME: null, SHARED: "from-r1", UNIQUE: "u1" }
				}).then(r => JSON.parse(r.stdout)),
				exec.run(inputs.exe, ["env-multi", "BASE_KEEP", "DROP_ME", "SHARED", "GOOS", "UNIQUE"], {
					env: { GOOS: "windows", SHARED: "from-r2", UNIQUE: "u2" }
				}).then(r => JSON.parse(r.stdout)),
				$` + "`${inputs.exe} env-multi BASE_KEEP DROP_ME SHARED GOOS UNIQUE`" + `.env({ GOOS: "darwin", DROP_ME: null, UNIQUE: "u3" }).json(),
				$` + "`${inputs.exe} env-multi BASE_KEEP DROP_ME SHARED GOOS UNIQUE`" + `.env({ GOOS: "freebsd", SHARED: "first", UNIQUE: "u4" }).env({ SHARED: "chained", DROP_ME: null }).json(),
				$` + "`${inputs.exe} env-multi BASE_KEEP DROP_ME SHARED GOOS UNIQUE`" + `.env({ GOOS: "cleared" }).env(null).json(),
				pDollarMut,
			]);

			({
				r1, r2, r3, r4, r5, r6,
				afterKeep: process.env.BASE_KEEP,
				afterDrop: process.env.DROP_ME,
				afterShared: process.env.SHARED,
				hasGoos: "GOOS" in process.env,
				hasUnique: "UNIQUE" in process.env,
				hasExtra: "EXTRA" in process.env,
			})
		`,
		Inputs: map[string]any{"exe": helperExe},
	})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("concurrent env override script failed: status=%s err=%v resErr=%+v", res.Status, err, res.Error)
	}

	m := res.Value.(map[string]any)
	checkRow := func(name string, want map[string]any) {
		t.Helper()
		got, ok := m[name].(map[string]any)
		if !ok {
			t.Fatalf("%s = %#v, want map", name, m[name])
		}
		for k, wv := range want {
			if got[k] != wv {
				t.Errorf("%s[%q] = %#v, want %#v (full=%#v)", name, k, got[k], wv, got)
			}
		}
	}

	checkRow("r1", map[string]any{"BASE_KEEP": "from-window", "DROP_ME": nil, "SHARED": "from-r1", "GOOS": "linux", "UNIQUE": "u1"})
	checkRow("r2", map[string]any{"BASE_KEEP": "from-window", "DROP_ME": "inherited-val", "SHARED": "from-r2", "GOOS": "windows", "UNIQUE": "u2"})
	checkRow("r3", map[string]any{"BASE_KEEP": "from-window", "DROP_ME": nil, "SHARED": "orig", "GOOS": "darwin", "UNIQUE": "u3"})
	checkRow("r4", map[string]any{"BASE_KEEP": "from-window", "DROP_ME": nil, "SHARED": "chained", "GOOS": "freebsd", "UNIQUE": "u4"})
	checkRow("r5", map[string]any{"BASE_KEEP": "from-window", "DROP_ME": "inherited-val", "SHARED": "orig", "GOOS": nil, "UNIQUE": nil})
	checkRow("r6", map[string]any{"BASE_KEEP": "from-window", "DROP_ME": "inherited-val", "SHARED": "orig", "GOOS": "plan9", "EXTRA": "snap", "UNIQUE": nil})

	// Live process.env MUST be completely untouched.
	if m["afterKeep"] != "from-window" || m["afterDrop"] != "inherited-val" || m["afterShared"] != "orig" ||
		m["hasGoos"] != false || m["hasUnique"] != false || m["hasExtra"] != false {
		t.Fatalf("process.env was mutated by single-command overrides: %#v", m)
	}

	// Zero WindowChange archive notifications must have been emitted.
	changeMu.Lock()
	gotChanges := slices.Clone(changes)
	changeMu.Unlock()
	if len(gotChanges) != 0 {
		t.Fatalf("single-command env overrides polluted archive WindowChanges: %+v", gotChanges)
	}

	// Snapshot-at-invocation check: mutating process.env immediately after calling
	// exec.run(...) does not affect the already-initiated command.
	snapRes, err := sess.Submit(context.Background(), mode.Request{
		Code: `
			process.env.SNAP_VAR = "before";
			const p1 = exec.run(inputs.exe, ["env", "SNAP_VAR"], { env: { EXTRA_TAG: "1" } });
			process.env.SNAP_VAR = "after";
			const [a, b] = await Promise.all([p1, exec.run(inputs.exe, ["env", "SNAP_VAR"])]);
			({ first: a.stdout, second: b.stdout })
		`,
		Inputs: map[string]any{"exe": helperExe},
	})
	if err != nil || snapRes.Status != mode.StatusCompleted {
		t.Fatalf("snapshot check failed: err=%v resErr=%+v", err, snapRes.Error)
	}
	sm := snapRes.Value.(map[string]any)
	if sm["first"] != "before" || sm["second"] != "after" {
		t.Fatalf("snapshot-at-call-time mismatch: %#v", sm)
	}
}

func TestWindowsAndUnixExecEnvOverrideCaseFoldingAndPATHPATHEXT(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)
	trueVal := true
	falseVal := false

	// 1. Unit tests of applyCommandEnvOverrides across explicit caseFold=true (Windows)
	//    and caseFold=false (Unix), running deterministically on every OS.
	t.Run("case_folding_unit_matrix", func(t *testing.T) {
		winState, err := NewWindowState(ApplyOptions{
			WorkDir:            wsDir,
			EnvCaseInsensitive: &trueVal,
			InitialEnv:         []string{"Path=/orig/bin", "MixedKey=orig", "KEEP=yes"},
		})
		if err != nil {
			t.Fatalf("NewWindowState(win): %v", err)
		}

		mergedWin, err := winState.applyCommandEnvOverrides(map[string]any{
			"PATH":     "/override/bin",
			"mixedkey": "updated",
			"keep":     nil,
		}, nil)
		if err != nil {
			t.Fatalf("applyCommandEnvOverrides(win): %v", err)
		}
		if v, ok := mergedWin.EnvGet("path"); !ok || v != "/override/bin" {
			t.Fatalf("win merged PATH = (%q, %v), want /override/bin", v, ok)
		}
		if v, ok := mergedWin.EnvGet("MIXEDKEY"); !ok || v != "updated" {
			t.Fatalf("win merged MIXEDKEY = (%q, %v), want updated", v, ok)
		}
		if _, ok := mergedWin.EnvGet("KEEP"); ok {
			t.Fatalf("win merged KEEP should be deleted by lowercase null")
		}
		// Existing Windows canonical casing ("Path", "MixedKey") preserved on update!
		if !slices.Equal(mergedWin.Environ(), []string{"MixedKey=updated", "Path=/override/bin"}) {
			t.Fatalf("win merged Environ = %v, want [MixedKey=updated Path=/override/bin]", mergedWin.Environ())
		}
		// Original WindowState untouched.
		if v, _ := winState.EnvGet("PATH"); v != "/orig/bin" {
			t.Fatalf("live winState mutated: PATH=%q", v)
		}
		if v, _ := winState.EnvGet("KEEP"); v != "yes" {
			t.Fatalf("live winState KEEP deleted: %q", v)
		}

		// Case-folding conflict within the same override object must reject deterministically.
		for _, conflict := range []map[string]any{
			{"foo": "1", "FOO": "2"},
			{"path": nil, "PATH": "/new"},
		} {
			if _, err := winState.applyCommandEnvOverrides(conflict, nil); !errors.Is(err, mode.ErrInvalidArgument) {
				t.Fatalf("win conflict %v err = %v, want ErrInvalidArgument", conflict, err)
			}
		}

		// Unix case-sensitive semantics.
		unixState, err := NewWindowState(ApplyOptions{
			WorkDir:            wsDir,
			EnvCaseInsensitive: &falseVal,
			InitialEnv:         []string{"FOO=upper", "BAR=keep"},
		})
		if err != nil {
			t.Fatalf("NewWindowState(unix): %v", err)
		}
		mergedUnix, err := unixState.applyCommandEnvOverrides(map[string]any{
			"foo": "lower",
			"bar": nil, // different case on Unix -> does NOT delete BAR
			"FOO": nil, // exact case -> deletes FOO
		}, nil)
		if err != nil {
			t.Fatalf("applyCommandEnvOverrides(unix): %v", err)
		}
		if _, ok := mergedUnix.EnvGet("FOO"); ok {
			t.Fatalf("unix FOO should be deleted")
		}
		if v, ok := mergedUnix.EnvGet("foo"); !ok || v != "lower" {
			t.Fatalf("unix foo = (%q, %v), want lower", v, ok)
		}
		if v, ok := mergedUnix.EnvGet("BAR"); !ok || v != "keep" {
			t.Fatalf("unix BAR should remain intact when deleting lowercase 'bar', got (%q, %v)", v, ok)
		}
		if v, _ := unixState.EnvGet("FOO"); v != "upper" {
			t.Fatalf("live unixState mutated: FOO=%q", v)
		}
	})

	// 2. End-to-end subprocess check honoring native OS case semantics.
	t.Run("native_os_subprocess_case_semantics", func(t *testing.T) {
		res, err := runBootstrappedCodingScript(t, ApplyOptions{
			WorkDir:    wsDir,
			InitialEnv: append(filteredHostEnv("CASE_TEST_VAR"), "CASE_TEST_VAR=inherited-upper"),
		}, `
			const rSet = await $`+"`${inputs.exe} env-multi CASE_TEST_VAR case_test_var`"+`.env({ case_test_var: "from-lower" }).json();
			const rDel = await $`+"`${inputs.exe} env-multi CASE_TEST_VAR case_test_var`"+`.env({ case_test_var: null }).json();
			({ rSet, rDel, live: process.env.CASE_TEST_VAR })
		`, map[string]any{"exe": helperExe})
		if err != nil || res.Status != mode.StatusCompleted {
			t.Fatalf("native OS case test failed: err=%v resErr=%+v", err, res.Error)
		}
		m := res.Value.(map[string]any)
		rSet := m["rSet"].(map[string]any)
		rDel := m["rDel"].(map[string]any)
		if m["live"] != "inherited-upper" {
			t.Fatalf("live CASE_TEST_VAR mutated: %#v", m["live"])
		}
		if runtime.GOOS == "windows" {
			if rSet["CASE_TEST_VAR"] != "from-lower" || rDel["CASE_TEST_VAR"] != nil {
				t.Fatalf("Windows case-folding subprocess mismatch: set=%#v del=%#v", rSet, rDel)
			}
		} else {
			if rSet["CASE_TEST_VAR"] != "inherited-upper" || rSet["case_test_var"] != "from-lower" ||
				rDel["CASE_TEST_VAR"] != "inherited-upper" || rDel["case_test_var"] != nil {
				t.Fatalf("Unix case-sensitive subprocess mismatch: set=%#v del=%#v", rSet, rDel)
			}
		}
	})

	// 3. Per-command PATH and (on Windows) PATHEXT command resolution + ErrDot protection.
	t.Run("per_command_PATH_and_PATHEXT_resolution", func(t *testing.T) {
		customBin := t.TempDir()
		emptyBin := t.TempDir()
		toolName := "doro_env_custom_tool"
		plantedName := "doro_env_planted_tool"

		if runtime.GOOS == "windows" {
			if err := os.WriteFile(filepath.Join(customBin, toolName+".cmd"), []byte("@echo off\r\necho FROM_CMD\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(customBin, toolName+".bat"), []byte("@echo off\r\necho FROM_BAT\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wsDir, plantedName+".cmd"), []byte("@echo HIJACK\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// Start with emptyBin on PATH; customBin is ONLY supplied via per-command env override!
			res, err := runBootstrappedCodingScript(t, ApplyOptions{
				WorkDir:    wsDir,
				InitialEnv: []string{"Path=" + emptyBin, "PATHEXT=.EXE"},
			}, `
				let missingErr = "";
				try { await exec.run(inputs.tool, []); } catch (e) { missingErr = String(e.message || e); }

				// Lowercase path/pathext overrides resolve .bat via Windows case-folding!
				const batRes = await exec.run(inputs.tool, [], { env: { path: inputs.customBin, pathext: ".BAT" } });
				// Dollar .env() with .CMD resolves .cmd!
				const cmdOut = (await $`+"`${inputs.tool}`"+`.env({ PATH: inputs.customBin, PATHEXT: ".CMD" }).text()).trim();

				// Relative PATH="." in per-command env MUST still refuse workspace-planted binary!
				let dotErr = "";
				try { await exec.run(inputs.planted, [], { env: { PATH: ".", PATHEXT: ".CMD" } }); } catch (e) { dotErr = String(e.message || e); }

				({
					missingErr,
					batOut: batRes.stdout.trim(),
					cmdOut,
					dotErr,
					livePath: process.env.PATH,
					livePathExt: process.env.PATHEXT,
				})
			`, map[string]any{"tool": toolName, "customBin": customBin, "planted": plantedName})
			if err != nil || res.Status != mode.StatusCompleted {
				t.Fatalf("Windows PATH/PATHEXT override test failed: err=%v resErr=%+v", err, res.Error)
			}
			m := res.Value.(map[string]any)
			if m["missingErr"] == "" || m["batOut"] != "FROM_BAT" || m["cmdOut"] != "FROM_CMD" || m["dotErr"] == "" {
				t.Fatalf("Windows PATH/PATHEXT override mismatch: %#v", m)
			}
			if m["livePath"] != emptyBin || m["livePathExt"] != ".EXE" {
				t.Fatalf("live PATH/PATHEXT mutated: %#v", m)
			}

			// Deleting PATH via { path: null } when customBin IS on window PATH prevents lookup.
			delRes, err := runBootstrappedCodingScript(t, ApplyOptions{
				WorkDir:    wsDir,
				InitialEnv: []string{"Path=" + customBin, "PATHEXT=.CMD"},
			}, `
				const okOut = (await $`+"`${inputs.tool}`"+`.text()).trim();
				let afterNullErr = "";
				try { await $`+"`${inputs.tool}`"+`.env({ path: null }); } catch (e) { afterNullErr = String(e.message || e); }
				const stillOk = (await $`+"`${inputs.tool}`"+`.text()).trim();
				({ okOut, afterNullErr, stillOk })
			`, map[string]any{"tool": toolName})
			if err != nil || delRes.Status != mode.StatusCompleted {
				t.Fatalf("Windows PATH:null test failed: err=%v resErr=%+v", err, delRes.Error)
			}
			dm := delRes.Value.(map[string]any)
			if dm["okOut"] != "FROM_CMD" || dm["afterNullErr"] == "" || dm["stillOk"] != "FROM_CMD" {
				t.Fatalf("Windows PATH:null mismatch: %#v", dm)
			}
		} else {
			if err := os.WriteFile(filepath.Join(customBin, toolName), []byte("#!/bin/sh\necho FROM_UNIX_CUSTOM\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wsDir, plantedName), []byte("#!/bin/sh\necho HIJACK\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			res, err := runBootstrappedCodingScript(t, ApplyOptions{
				WorkDir:    wsDir,
				InitialEnv: []string{"PATH=" + emptyBin},
			}, `
				let missingErr = "";
				try { await exec.run(inputs.tool, []); } catch (e) { missingErr = String(e.message || e); }

				const runRes = await exec.run(inputs.tool, [], { env: { PATH: inputs.customBin } });
				const dollarOut = (await $`+"`${inputs.tool}`"+`.env({ PATH: inputs.customBin }).text()).trim();

				let dotErr = "";
				try { await exec.run(inputs.planted, [], { env: { PATH: "." } }); } catch (e) { dotErr = String(e.message || e); }

				({
					missingErr,
					runOut: runRes.stdout.trim(),
					dollarOut,
					dotErr,
					livePath: process.env.PATH,
				})
			`, map[string]any{"tool": toolName, "customBin": customBin, "planted": plantedName})
			if err != nil || res.Status != mode.StatusCompleted {
				t.Fatalf("Unix PATH override test failed: err=%v resErr=%+v", err, res.Error)
			}
			m := res.Value.(map[string]any)
			if m["missingErr"] == "" || m["runOut"] != "FROM_UNIX_CUSTOM" || m["dollarOut"] != "FROM_UNIX_CUSTOM" || m["dotErr"] == "" {
				t.Fatalf("Unix PATH override mismatch: %#v", m)
			}
			if m["livePath"] != emptyBin {
				t.Fatalf("live PATH mutated: %#v", m["livePath"])
			}

			delRes, err := runBootstrappedCodingScript(t, ApplyOptions{
				WorkDir:    wsDir,
				InitialEnv: []string{"PATH=" + customBin},
			}, `
				const okOut = (await $`+"`${inputs.tool}`"+`.text()).trim();
				let afterNullErr = "";
				try { await $`+"`${inputs.tool}`"+`.env({ PATH: null }); } catch (e) { afterNullErr = String(e.message || e); }
				const stillOk = (await $`+"`${inputs.tool}`"+`.text()).trim();
				({ okOut, afterNullErr, stillOk })
			`, map[string]any{"tool": toolName})
			if err != nil || delRes.Status != mode.StatusCompleted {
				t.Fatalf("Unix PATH:null test failed: err=%v resErr=%+v", err, delRes.Error)
			}
			dm := delRes.Value.(map[string]any)
			if dm["okOut"] != "FROM_UNIX_CUSTOM" || dm["afterNullErr"] == "" || dm["stillOk"] != "FROM_UNIX_CUSTOM" {
				t.Fatalf("Unix PATH:null mismatch: %#v", dm)
			}
		}
	})
}

func TestDollarAndExecEnvOverrideValidationSecretsAndNestingGuard(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)
	const registeredSecret = "sk-exec-env-registered-secret-12345"
	const envSecret = "sk-exec-env-doro-key-987654321"

	// 1. Invalid env container, key names, value types, reserved secret keys, and secret values are rejected.
	invalidCases := []struct {
		name string
		code string
		want string
	}{
		{"exec_env_string", `await exec.run(inputs.exe, ["env", "X"], { env: "X=1" })`, "opts.env must be an object"},
		{"exec_env_array", `await exec.run(inputs.exe, ["env", "X"], { env: ["X=1"] })`, "opts.env must be an object"},
		{"exec_empty_key", `await exec.run(inputs.exe, ["env", "X"], { env: { "": "1" } })`, "invalid environment variable name"},
		{"exec_empty_key_null", `await exec.run(inputs.exe, ["env", "X"], { env: { "": null } })`, "invalid environment variable name"},
		{"exec_eq_in_key", `await exec.run(inputs.exe, ["env", "X"], { env: { "A=B": "1" } })`, "invalid environment variable name"},
		{"exec_nul_in_key", `await exec.run(inputs.exe, ["env", "X"], { env: { ["A\0B"]: "1" } })`, "invalid environment variable name"},
		{"exec_nul_in_val", `await exec.run(inputs.exe, ["env", "X"], { env: { OK: "a\0b" } })`, "NUL byte"},
		{"exec_number_val", `await exec.run(inputs.exe, ["env", "X"], { env: { NUM: 123 } })`, "string or null"},
		{"exec_bool_val", `await exec.run(inputs.exe, ["env", "X"], { env: { FLAG: true } })`, "string or null"},
		{"exec_undefined_val", `await exec.run(inputs.exe, ["env", "X"], { env: { DROP: undefined } })`, "undefined"},
		{"exec_reserved_doro_key", `await exec.run(inputs.exe, ["env", "DORO_API_KEY"], { env: { DORO_API_KEY: "sk-new-secret-1234" } })`, "reserved secret"},
		{"exec_reserved_lower_key", `await exec.run(inputs.exe, ["env", "openai_api_key"], { env: { openai_api_key: "sk-new-secret-1234" } })`, "reserved secret"},
		{"exec_secret_literal_val", `await exec.run(inputs.exe, ["env", "ALIAS"], { env: { ALIAS: inputs.secret } })`, "registered secret"},
		{"dollar_env_non_object", `await $` + "`${inputs.exe} env X`" + `.env("bad")`, "plain object"},
		{"dollar_env_array", `await $` + "`${inputs.exe} env X`" + `.env(["X=1"])`, "plain object"},
		{"dollar_env_date", `await $` + "`${inputs.exe} env X`" + `.env(new Date())`, "plain object"},
		{"dollar_env_number_val", `await $` + "`${inputs.exe} env X`" + `.env({ NUM: 42 })`, "string or null"},
		{"dollar_env_undefined_val", `await $` + "`${inputs.exe} env X`" + `.env({ DROP: undefined })`, "use null to delete"},
		{"dollar_env_reserved_key", `await $` + "`${inputs.exe} env ANTHROPIC_API_KEY`" + `.env({ ANTHROPIC_API_KEY: "sk-nope-12345678" })`, "reserved secret"},
		{"dollar_env_secret_val", `await $` + "`${inputs.exe} env ALIAS`" + `.env({ ALIAS: inputs.secret })`, "registered secret"},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			res, _ := runBootstrappedCodingScript(t, ApplyOptions{
				WorkDir:      wsDir,
				SecretValues: []string{registeredSecret},
				InitialEnv:   append(filteredHostEnv("DORO_API_KEY", "DORO_NESTED", "DORO_NESTING_DEPTH"), "DORO_API_KEY="+envSecret),
			}, tc.code, map[string]any{"exe": helperExe, "secret": registeredSecret})
			if res.Status == mode.StatusCompleted || res.Error == nil {
				t.Fatalf("%s unexpectedly succeeded: res=%+v", tc.name, res)
			}
			if !strings.Contains(res.Error.Message, tc.want) {
				t.Fatalf("%s error = %q, want substring %q", tc.name, res.Error.Message, tc.want)
			}
			if strings.Contains(res.Error.Message, registeredSecret) || strings.Contains(res.Error.Message, envSecret) {
				t.Fatalf("%s leaked secret in error message: %q", tc.name, res.Error.Message)
			}
		})
	}

	// 2. Protected secrets stay stripped & redacted, and DORO_NESTED / DORO_NESTING_DEPTH
	//    cannot be cleared or lowered via { env } or $.env(...).
	t.Setenv("DORO_NESTING_DEPTH", "99")
	res, err := runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir:      wsDir,
		SecretValues: []string{registeredSecret},
		InitialEnv: append(filteredHostEnv("DORO_API_KEY", "DORO_NESTED", "DORO_NESTING_DEPTH", "TEMP_OK", "EXTRA"),
			"DORO_API_KEY="+envSecret,
			"DORO_NESTED=1",
			"DORO_NESTING_DEPTH=2",
		),
	}, `
		// Attempt to clear/lower recursion markers and delete reserved API key; also echo registered secret to verify redaction.
		const envCheck = await $`+"`${inputs.exe} env-multi DORO_API_KEY DORO_NESTED DORO_NESTING_DEPTH TEMP_OK`"+`.env({
			DORO_API_KEY: null,
			DORO_NESTED: null,
			DORO_NESTING_DEPTH: null,
			TEMP_OK: "yes",
		}).json();
		const lowerCheck = await exec.run(inputs.exe, ["env-multi", "DORO_NESTED", "DORO_NESTING_DEPTH"], {
			env: { DORO_NESTED: "0", DORO_NESTING_DEPTH: "0" },
		}).then(r => JSON.parse(r.stdout));
		const echoRedacted = await $`+"`${inputs.exe} echo-args ${inputs.secret}`"+`.env({ EXTRA: "1" }).text();
		({ envCheck, lowerCheck, echoRedacted })
	`, map[string]any{"exe": helperExe, "secret": registeredSecret})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("secrets/nesting override check failed: err=%v resErr=%+v", err, res.Error)
	}
	m := res.Value.(map[string]any)
	envCheck := m["envCheck"].(map[string]any)
	if envCheck["DORO_API_KEY"] != nil || envCheck["TEMP_OK"] != "yes" {
		t.Fatalf("envCheck mismatch: %#v", envCheck)
	}
	if envCheck["DORO_NESTED"] != "1" || envCheck["DORO_NESTING_DEPTH"] != "3" {
		t.Fatalf("DORO_NESTED/DEPTH was cleared or lowered via null: %#v", envCheck)
	}
	lowerCheck := m["lowerCheck"].(map[string]any)
	if lowerCheck["DORO_NESTED"] != "1" || lowerCheck["DORO_NESTING_DEPTH"] != "3" {
		t.Fatalf("DORO_NESTED/DEPTH was cleared or lowered via '0': %#v", lowerCheck)
	}
	echoRedacted := m["echoRedacted"].(string)
	if strings.Contains(echoRedacted, registeredSecret) || !strings.Contains(echoRedacted, secrets.SecretMask) {
		t.Fatalf("registered secret not redacted in output: %q", echoRedacted)
	}
	if !reflect.DeepEqual(echoRedacted, `["***"]`) {
		t.Fatalf("echoRedacted = %q, want [\"***\"]", echoRedacted)
	}
}

func TestSharedRegistryWithWindowStateCombinesSecretsWithoutMutation(t *testing.T) {
	wsDir := t.TempDir()
	helperExe := parityHelperExe(t)
	const (
		configSecret = "sk-shared-config-only-secret-404"
		winASecret   = "sk-window-a-private-secret-404"
	)

	if err := os.WriteFile(filepath.Join(wsDir, "secrets.txt"), []byte("cfg="+configSecret+" winA="+winASecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var (
		streamMu     sync.Mutex
		streamChunks []string
	)
	buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
		WorkDir:      wsDir,
		TrustMode:    true,
		SecretValues: []string{configSecret},
		OnExecOutput: func(stream, chunk string) {
			streamMu.Lock()
			streamChunks = append(streamChunks, stream+":"+chunk)
			streamMu.Unlock()
		},
	}, nil)
	if err != nil {
		t.Fatalf("Build shared registry: %v", err)
	}
	defer buildRes.Close()

	baseEnv := append(filteredHostEnv("LEAKED_CFG", "ALIAS_CFG", "SAFE_VAR", "WIN_A_TAG", "DORO_API_KEY"), parityHelperEnv+"=1")
	// Window A has its own window-private secret and does NOT know about configSecret;
	// it even starts with LEAKED_CFG carrying configSecret in its InitialEnv.
	stA, err := NewWindowState(ApplyOptions{
		WorkDir:      wsDir,
		SecretValues: []string{winASecret},
		InitialEnv:   append(slices.Clone(baseEnv), "LEAKED_CFG="+configSecret, "SAFE_VAR=visible-a"),
	})
	if err != nil {
		t.Fatalf("NewWindowState A: %v", err)
	}
	// Window B shares the same registry and has NO window-private secret.
	stB, err := NewWindowState(ApplyOptions{
		WorkDir:    wsDir,
		InitialEnv: append(slices.Clone(baseEnv), "WIN_A_TAG="+winASecret, "SAFE_VAR=visible-b"),
	})
	if err != nil {
		t.Fatalf("NewWindowState B: %v", err)
	}

	runInWindow := func(st *WindowState, code string) (mode.Result, error) {
		t.Helper()
		sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{
			WithHostContext: func(ctx context.Context) context.Context {
				return WithWindowState(ctx, st)
			},
		}))
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()
		if err := BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
			t.Fatalf("BootstrapSession: %v", err)
		}
		return sess.Submit(context.Background(), mode.Request{
			Code:   code,
			Inputs: map[string]any{"exe": helperExe, "cfg": configSecret, "winA": winASecret},
		})
	}

	// Window A: must enforce BOTH configSecret (from shared w.secrets) AND winASecret (from stA.secrets).
	resA, err := runInWindow(stA, `
		let overrideErr = "";
		try {
			await exec.run(inputs.exe, ["env", "ALIAS_CFG"], { env: { ALIAS_CFG: inputs.cfg } });
		} catch (e) { overrideErr = String(e.message || e); }

		let procEnvErr = "";
		try {
			process.env.ALIAS_CFG = inputs.cfg;
		} catch (e) { procEnvErr = String(e.message || e); }

		const childEnv = await $`+"`${inputs.exe} env-multi LEAKED_CFG`"+`.json();
		const outEcho = await exec.run(inputs.exe, ["echo-args", inputs.cfg, inputs.winA]);
		const errEcho = await exec.run(inputs.exe, ["stderr-echo", inputs.cfg + ":" + inputs.winA]);
		const fileContent = (await fs.read("secrets.txt")).content;
		let notFoundErr = "";
		try {
			await exec.run("missing-" + inputs.cfg, [], { env: { PATH: null } });
		} catch (e) { notFoundErr = String(e.message || e); }
		({
			overrideErr,
			procEnvErr,
			leakedHidden: process.env.LEAKED_CFG === undefined &&
				!("LEAKED_CFG" in process.env) &&
				!Object.keys(process.env).includes("LEAKED_CFG") &&
				Object.getOwnPropertyDescriptor(process.env, "LEAKED_CFG") === undefined,
			safeVar: process.env.SAFE_VAR,
			childEnv,
			outEcho: outEcho.stdout,
			errEcho: errEcho.stderr,
			fileContent,
			notFoundErr,
		})
	`)
	if err != nil || resA.Status != mode.StatusCompleted {
		t.Fatalf("window A failed: status=%s err=%v resErr=%+v", resA.Status, err, resA.Error)
	}
	mA := resA.Value.(map[string]any)
	if mA["leakedHidden"] != true || mA["safeVar"] != "visible-a" {
		t.Fatalf("Window A process.env did not hide LEAKED_CFG or broke SAFE_VAR: %#v", mA)
	}
	if !strings.Contains(mA["overrideErr"].(string), "registered secret") {
		t.Fatalf("Window A allowed configSecret via exec.run env override: %q", mA["overrideErr"])
	}
	if !strings.Contains(mA["procEnvErr"].(string), "registered secret") {
		t.Fatalf("Window A allowed configSecret via process.env assignment: %q", mA["procEnvErr"])
	}
	if childEnv := mA["childEnv"].(map[string]any); childEnv["LEAKED_CFG"] != nil {
		t.Fatalf("Window A leaked configSecret in child env: %#v", childEnv)
	}
	for _, field := range []string{"outEcho", "errEcho", "fileContent", "notFoundErr"} {
		val := mA[field].(string)
		if strings.Contains(val, configSecret) {
			t.Fatalf("Window A %s leaked configSecret: %q", field, val)
		}
		if field != "notFoundErr" && strings.Contains(val, winASecret) {
			t.Fatalf("Window A %s leaked winASecret: %q", field, val)
		}
	}
	streamMu.Lock()
	joinedStream := strings.Join(streamChunks, "\n")
	streamMu.Unlock()
	if strings.Contains(joinedStream, configSecret) || strings.Contains(joinedStream, winASecret) {
		t.Fatalf("Window A OnExecOutput leaked secret: %q", joinedStream)
	}

	// Window B on the SAME shared registry: configSecret must still be redacted,
	// while winASecret must NOT have leaked into shared w.secrets.
	resB, err := runInWindow(stB, `
		const outEcho = await exec.run(inputs.exe, ["echo-args", inputs.cfg, inputs.winA]);
		({
			out: outEcho.stdout,
			winATag: process.env.WIN_A_TAG,
			safeVar: process.env.SAFE_VAR,
		})
	`)
	if err != nil || resB.Status != mode.StatusCompleted {
		t.Fatalf("window B failed: status=%s err=%v resErr=%+v", resB.Status, err, resB.Error)
	}
	mB := resB.Value.(map[string]any)
	outB := mB["out"].(string)
	if strings.Contains(outB, configSecret) {
		t.Fatalf("Window B leaked configSecret: %q", outB)
	}
	if !strings.Contains(outB, winASecret) {
		t.Fatalf("Window A's private secret mutated shared registry scrubber (redacted in Window B): %q", outB)
	}
	if mB["winATag"] != winASecret || mB["safeVar"] != "visible-b" {
		t.Fatalf("Window B process.env unexpectedly hid WIN_A_TAG or broke SAFE_VAR: %#v", mB)
	}
}

func TestHasPathSeparatorAndUnixBackslashCommandLookup(t *testing.T) {
	// Cross-platform unit verification of OS-aware separator classification.
	if hasPathSeparatorForOS(`a\b`, "linux") || hasPathSeparatorForOS(`a\b`, "darwin") {
		t.Fatalf("Unix must not treat backslash as a path separator")
	}
	if !hasPathSeparatorForOS(`a/b`, "linux") || !hasPathSeparatorForOS(`a/b`, "darwin") {
		t.Fatalf("Unix must treat forward slash as a path separator")
	}
	if !hasPathSeparatorForOS(`a\b`, "windows") || !hasPathSeparatorForOS(`a/b`, "windows") {
		t.Fatalf("Windows must treat both / and \\ as path separators")
	}
	if hasPathSeparatorForOS(`plain`, "windows") || hasPathSeparatorForOS(`plain`, "linux") {
		t.Fatalf("plain command name must not have path separator")
	}

	if runtime.GOOS == "windows" {
		return
	}

	// On Unix, a bare command name containing '\' (e.g. "a\b") must be resolved via
	// PATH rather than executing ./a\b in the current working directory.
	wsDir := t.TempDir()
	optDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, `a\b`), []byte("#!/bin/sh\necho FROM_CWD_HIJACK\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(optDir, `a\b`), []byte("#!/bin/sh\necho FROM_OPT_PATH\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	res, err := runBootstrappedCodingScript(t, ApplyOptions{
		WorkDir:    wsDir,
		InitialEnv: []string{"PATH=" + optDir},
	}, `
		const okRes = await exec.run("a\\b", [], { env: { PATH: inputs.optDir } });
		let nullPathErr = "";
		try {
			await exec.run("a\\b", [], { env: { PATH: null } });
		} catch (e) { nullPathErr = String(e.message || e); }
		({ out: okRes.stdout.trim(), nullPathErr })
	`, map[string]any{"optDir": optDir})
	if err != nil || res.Status != mode.StatusCompleted {
		t.Fatalf("Unix backslash command test failed: err=%v resErr=%+v", err, res.Error)
	}
	m := res.Value.(map[string]any)
	if m["out"] != "FROM_OPT_PATH" {
		t.Fatalf("exec.run(`a\\b`) executed wrong binary: %q, want FROM_OPT_PATH", m["out"])
	}
	if m["nullPathErr"] == "" {
		t.Fatalf("exec.run(`a\\b`, {env:{PATH:null}}) unexpectedly succeeded instead of ErrNotFound")
	}
}
