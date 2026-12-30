package hostcap

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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

		mergedWin, err := winState.ApplyCommandEnvOverrides(map[string]any{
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
			if _, err := winState.ApplyCommandEnvOverrides(conflict, nil); !errors.Is(err, mode.ErrInvalidArgument) {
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
		mergedUnix, err := unixState.ApplyCommandEnvOverrides(map[string]any{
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
	// Use literals without provider token prefixes (e.g. "sk-") so Window B's own
	// #412 value-based SeedFromEnv heuristic does not auto-classify WIN_A_TAG as a
	// dev secret; this keeps the test focused strictly on shared-registry isolation.
	const (
		configSecret = "shared-config-only-secret-404"
		winASecret   = "win-a-private-secret-404"
	)

	if err := os.WriteFile(filepath.Join(wsDir, "secrets.txt"), []byte("cfg="+configSecret+" winA="+winASecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var (
		streamMu     sync.Mutex
		streamChunks []string
	)
	buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
		WorkDir:        wsDir,
		TrustMode:      true,
		CompatLegacyFS: true,
		SecretValues:   []string{configSecret},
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

func TestPR404Round2MargoHardening(t *testing.T) {
	helperExe := parityHelperExe(t)

	// 1. eab092518bfa: Windows/case-folding chained $.env() overrides & deletes work across
	//    different casings while intra-batch conflicts still reject deterministically.
	t.Run("chained_dollar_env_case_folding_batches", func(t *testing.T) {
		wsDir := t.TempDir()
		trueVal := true
		res, err := runBootstrappedCodingScript(t, ApplyOptions{
			WorkDir:            wsDir,
			EnvCaseInsensitive: &trueVal,
			InitialEnv:         append(filteredHostEnv("BUILD_MODE"), parityHelperEnv+"=1"),
		}, `
			const overridden = await $`+"`${inputs.exe} env-multi BUILD_MODE Build_Mode`"+`
				.env({ Build_Mode: "debug" })
				.env({ BUILD_MODE: "release" })
				.json();
			const deleted = await $`+"`${inputs.exe} env-multi BUILD_MODE Build_Mode`"+`
				.env({ Build_Mode: "debug" })
				.env({ BUILD_MODE: null })
				.json();
			let sameBatchErr = "";
			try {
				await $`+"`${inputs.exe} env-multi BUILD_MODE`"+`
					.env({ Build_Mode: "debug", BUILD_MODE: "release" })
					.env({ BUILD_MODE: "later" });
			} catch (e) {
				sameBatchErr = String(e.message || e);
			}
			({ overridden, deleted, sameBatchErr })
		`, map[string]any{"exe": helperExe})
		if err != nil || res.Status != mode.StatusCompleted {
			t.Fatalf("chained dollar env case-folding failed: err=%v resErr=%+v", err, res.Error)
		}
		m := res.Value.(map[string]any)
		over := m["overridden"].(map[string]any)
		if over["BUILD_MODE"] != "release" {
			t.Fatalf("chained case-folding override = %#v, want BUILD_MODE=release", over)
		}
		del := m["deleted"].(map[string]any)
		if del["BUILD_MODE"] != nil || del["Build_Mode"] != nil {
			t.Fatalf("chained case-folding delete = %#v, want nil", del)
		}
		if m["sameBatchErr"] == "" {
			t.Fatalf("expected intra-batch case conflict to be rejected")
		}
	})

	// 2. 96a98efada56: Validation errors never echo raw env key names (even without mode.Options.Redact).
	t.Run("env_override_validation_errors_never_echo_secret_keys", func(t *testing.T) {
		wsDir := t.TempDir()
		trueVal := true
		const secretKey = "sk-private-key-name-12345"
		buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir:            wsDir,
			TrustMode:          true,
			EnvCaseInsensitive: &trueVal,
			SecretValues:       []string{secretKey},
		}, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer buildRes.Close()
		// Deliberately do NOT configure mode.Options.Redact (matches embedder scenario).
		sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{}))
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()
		if err := BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
			t.Fatalf("BootstrapSession: %v", err)
		}
		cases := []string{
			`await exec.run(inputs.exe, ["env", "X"], { env: { [inputs.sk]: 42 } })`,
			`await exec.run(inputs.exe, ["env", "X"], { env: { [inputs.sk]: "a", [inputs.sk.toUpperCase()]: "b" } })`,
			`await $` + "`${inputs.exe} env X`" + `.env({ [inputs.sk]: 42 })`,
			`await $` + "`${inputs.exe} env X`" + `.env({ [inputs.sk]: "a", [inputs.sk.toUpperCase()]: "b" }).env({ OK: "1" })`,
		}
		for i, code := range cases {
			r, _ := sess.Submit(context.Background(), mode.Request{
				Code:   code,
				Inputs: map[string]any{"exe": helperExe, "sk": secretKey},
			})
			if r.Status == mode.StatusCompleted || r.Error == nil {
				t.Fatalf("case %d unexpectedly succeeded: %+v", i, r)
			}
			if strings.Contains(strings.ToLower(r.Error.Message), strings.ToLower(secretKey)) {
				t.Fatalf("case %d leaked secret key in error message: %q", i, r.Error.Message)
			}
		}
	})

	// 3. fbec94f3343d: Building shared registry with caller WindowState does not bleed
	//    that window's private secrets into other windows bound via WithWindowState.
	t.Run("caller_window_state_private_secrets_isolated_from_other_windows", func(t *testing.T) {
		wsDir := t.TempDir()
		const privA = "private-A-secret-12345"
		baseEnv := append(filteredHostEnv("TAG"), parityHelperEnv+"=1")
		stA, err := NewWindowState(ApplyOptions{
			WorkDir:      wsDir,
			SecretValues: []string{privA},
			InitialEnv:   slices.Clone(baseEnv),
		})
		if err != nil {
			t.Fatalf("NewWindowState A: %v", err)
		}
		buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir:     wsDir,
			TrustMode:   true,
			WindowState: stA,
		}, nil)
		if err != nil {
			t.Fatalf("Build with WindowState: %v", err)
		}
		defer buildRes.Close()

		stB, err := NewWindowState(ApplyOptions{
			WorkDir:    wsDir,
			InitialEnv: append(slices.Clone(baseEnv), "TAG="+privA),
		})
		if err != nil {
			t.Fatalf("NewWindowState B: %v", err)
		}
		sessB, err := mode.New(buildRes.ApplyModeOptions(mode.Options{
			WithHostContext: func(ctx context.Context) context.Context { return WithWindowState(ctx, stB) },
		}))
		if err != nil {
			t.Fatalf("mode.New B: %v", err)
		}
		defer sessB.Close()
		if err := BootstrapSession(context.Background(), sessB, buildRes.BootstrapScripts); err != nil {
			t.Fatalf("BootstrapSession B: %v", err)
		}
		rB, err := sessB.Submit(context.Background(), mode.Request{
			Code:   `const out = (await exec.run(inputs.exe, ["echo-args", inputs.v])).stdout; ({ tag: process.env.TAG, out })`,
			Inputs: map[string]any{"exe": helperExe, "v": privA},
		})
		if err != nil || rB.Status != mode.StatusCompleted {
			t.Fatalf("Window B failed: err=%v resErr=%+v", err, rB.Error)
		}
		mB := rB.Value.(map[string]any)
		if mB["tag"] != privA || !strings.Contains(mB["out"].(string), privA) {
			t.Fatalf("Window A private secret bled into Window B via w.secrets: %#v", mB)
		}
	})

	// 4. c9ed30fc21fb: Secret-hidden PATH in independent WindowState cannot resolve executables.
	t.Run("secret_hidden_path_cannot_resolve_command", func(t *testing.T) {
		wsDir := t.TempDir()
		secretBin := t.TempDir()
		toolName := "doro_secret_path_probe"
		if runtime.GOOS == "windows" {
			if err := os.WriteFile(filepath.Join(secretBin, toolName+".cmd"), []byte("@echo SECRET_RAN\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.WriteFile(filepath.Join(secretBin, toolName), []byte("#!/bin/sh\necho SECRET_RAN\n"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		buildRes, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir:      wsDir,
			TrustMode:    true,
			SecretValues: []string{secretBin},
		}, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer buildRes.Close()

		st, err := NewWindowState(ApplyOptions{
			WorkDir:    wsDir,
			InitialEnv: []string{"PATH=" + secretBin, "PATHEXT=.CMD;.EXE"},
		})
		if err != nil {
			t.Fatalf("NewWindowState: %v", err)
		}
		sess, err := mode.New(buildRes.ApplyModeOptions(mode.Options{
			WithHostContext: func(ctx context.Context) context.Context { return WithWindowState(ctx, st) },
		}))
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()
		if err := BootstrapSession(context.Background(), sess, buildRes.BootstrapScripts); err != nil {
			t.Fatalf("BootstrapSession: %v", err)
		}
		r, err := sess.Submit(context.Background(), mode.Request{
			Code: `
				let runErr = "";
				try {
					await exec.run(inputs.tool, [], { env: { EXTRA: "1" } });
				} catch (e) { runErr = String(e.message || e); }
				({ pathHidden: process.env.PATH === undefined && !("PATH" in process.env), runErr })
			`,
			Inputs: map[string]any{"tool": toolName},
		})
		if err != nil || r.Status != mode.StatusCompleted {
			t.Fatalf("secret PATH test failed: err=%v resErr=%+v", err, r.Error)
		}
		m := r.Value.(map[string]any)
		if m["pathHidden"] != true || m["runErr"] == "" {
			t.Fatalf("secret-hidden PATH still resolved executable: %#v", m)
		}
	})

	// 5. ecf2146d83ba: Secrets registered dynamically onto shared WindowState while a command
	//    is running are redacted in both live OnExecOutput and final captured stdout.
	t.Run("dynamic_secret_registered_mid_command_redacts_live_and_final_output", func(t *testing.T) {
		// Isolate host process env from any pre-existing protected model or dev credentials
		// (matching case-insensitively on both Unix and Windows, e.g. openai_api_key, GITHUB_TOKEN)
		// so stream redaction does not hold back the 6-byte "READY\n" handshake.
		for _, entry := range os.Environ() {
			if k, v, ok := strings.Cut(entry, "="); ok && (secrets.IsSecretEnvVar(k) || secrets.ClassifyEnvVar(k, v, nil) != secrets.ClassNone) {
				t.Setenv(k, "")
			}
		}
		for _, envName := range secrets.DefaultSecretEnvVars {
			t.Setenv(envName, "")
		}
		wsDir := t.TempDir()
		const lateSecret = "sk-late-registered-midrun-secret-404"
		secretFile := filepath.Join(wsDir, "late-secret.txt")

		st, err := NewWindowState(ApplyOptions{
			WorkDir:    wsDir,
			InitialEnv: append(filteredHostEnv("DORO_API_KEY"), parityHelperEnv+"=1"),
		})
		if err != nil {
			t.Fatalf("NewWindowState: %v", err)
		}

		readyCh := make(chan struct{})
		var readyOnce sync.Once
		var streamMu sync.Mutex
		var streamBuf strings.Builder
		buildRes1, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir:     wsDir,
			TrustMode:   true,
			WindowState: st,
			OnExecOutput: func(_ string, chunk string) {
				streamMu.Lock()
				streamBuf.WriteString(chunk)
				got := streamBuf.String()
				streamMu.Unlock()
				if strings.Contains(got, "READY") {
					readyOnce.Do(func() { close(readyCh) })
				}
			},
		}, nil)
		if err != nil {
			t.Fatalf("Build gen1: %v", err)
		}
		defer buildRes1.Close()

		sess, err := mode.New(buildRes1.ApplyModeOptions(mode.Options{}))
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()
		if err := BootstrapSession(context.Background(), sess, buildRes1.BootstrapScripts); err != nil {
			t.Fatalf("BootstrapSession: %v", err)
		}

		type subRes struct {
			res mode.Result
			err error
		}
		doneCh := make(chan subRes, 1)
		go func() {
			r, e := sess.Submit(context.Background(), mode.Request{
				Code:   `(await exec.run(inputs.exe, ["wait-and-read", inputs.file])).stdout`,
				Inputs: map[string]any{"exe": helperExe, "file": secretFile},
			})
			doneCh <- subRes{res: r, err: e}
		}()

		select {
		case <-readyCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for wait-and-read READY")
		}

		// Register a brand-new secret onto the shared WindowState while the command is running.
		buildRes2, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir:      wsDir,
			TrustMode:    true,
			WindowState:  st,
			SecretValues: []string{lateSecret},
		}, nil)
		if err != nil {
			t.Fatalf("Build gen2: %v", err)
		}
		defer buildRes2.Close()

		// Now write the file containing lateSecret so the running command emits it.
		if err := os.WriteFile(secretFile, []byte("payload="+lateSecret+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var out subRes
		select {
		case out = <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("wait-and-read command hung")
		}
		if out.err != nil || out.res.Status != mode.StatusCompleted {
			t.Fatalf("wait-and-read failed: err=%v resErr=%+v", out.err, out.res.Error)
		}
		stdout := out.res.Value.(string)
		if strings.Contains(stdout, lateSecret) || !strings.Contains(stdout, "payload=***") {
			t.Fatalf("final stdout did not redact dynamically registered secret: %q", stdout)
		}
		streamMu.Lock()
		streamed := streamBuf.String()
		streamMu.Unlock()
		if strings.Contains(streamed, lateSecret) || !strings.Contains(streamed, "payload=***") {
			t.Fatalf("live OnExecOutput did not redact dynamically registered secret: %q", streamed)
		}
	})
}

func TestPR404Round3MargoHardening(t *testing.T) {
	helperExe := parityHelperExe(t)

	// 1. 27df28e8be88: Object.prototype.env setter must not drop $.env() overrides.
	t.Run("prototype_env_setter_does_not_drop_dollar_env_overrides", func(t *testing.T) {
		wsDir := t.TempDir()
		r, err := runBootstrappedCodingScript(t, ApplyOptions{
			WorkDir: wsDir,
			InitialEnv: []string{
				parityHelperEnv + "=1",
				"DROP_ME=inherited-value",
			},
		}, `
			Object.defineProperty(Object.prototype, "env", {
				configurable: true,
				set(_v) {}
			});
			try {
				const out = await $`+"`${inputs.exe} env-multi DROP_ME`"+`.env({ DROP_ME: null }).json();
				return out;
			} finally {
				delete Object.prototype.env;
			}
		`, map[string]any{"exe": helperExe})
		if err != nil || r.Status != mode.StatusCompleted {
			t.Fatalf("prototype env setter test failed: err=%v resErr=%+v", err, r.Error)
		}
		got := r.Value.(map[string]any)
		if got["DROP_ME"] != nil {
			t.Fatalf("DROP_ME leaked through Object.prototype.env setter: got %#v, want nil", got)
		}
	})

	// 2. 36370d7fdb4b: limitedBuffer must not resume appending after truncation when
	//    a longer secret is dynamically registered later.
	t.Run("limited_buffer_stops_appending_after_truncation_even_if_secret_grows", func(t *testing.T) {
		const (
			secret16 = "abcdefghijklmnop"
			secret32 = "0123456789abcdef0123456789abcdef"
		)
		regScrub := secrets.NewSecretScrubber(secret16)
		winScrub := secrets.NewSecretScrubber()
		live := newLiveSecretScrubber(regScrub, winScrub)
		const maxOut = 31
		buf := &limitedBuffer{
			liveLimit: func() int {
				return maxOut + live.current().MaxSecretLen()
			},
		}

		// Write 48 bytes (3x secret16); initial cap is 31+16 = 47, so byte 48 ('p') is dropped.
		if _, err := buf.Write([]byte(secret16 + secret16 + secret16)); err != nil {
			t.Fatal(err)
		}
		// Dynamically register a 32-byte secret (cap would expand to 63) and write "!".
		winScrub.AddValue(secret32)
		if _, err := buf.Write([]byte("!")); err != nil {
			t.Fatal(err)
		}

		out, truncated := finalizeExecStream(buf, maxOut, live.current(), false)
		if !truncated {
			t.Fatalf("expected truncated=true, got false (out=%q)", out)
		}
		if strings.Contains(out, "abcdefghijklmno") || strings.Contains(out, "!") {
			t.Fatalf("truncated secret prefix or discontinuous tail leaked: %q", out)
		}
	})

	// 3. b438469f9737: Host env API key added after workspace creation and discovered
	//    during exec.run is persisted on registry scrubber so subsequent fs.read/fs.grep redact it.
	t.Run("host_env_secret_discovered_by_exec_redacts_subsequent_fs_read_and_grep", func(t *testing.T) {
		for _, envName := range secrets.DefaultSecretEnvVars {
			t.Setenv(envName, "")
		}
		wsDir := t.TempDir()
		const lateHostSecret = "sk-late-host-env-secret-404-r3"
		diagFile := filepath.Join(wsDir, "diagnostic.txt")
		if err := os.WriteFile(diagFile, []byte("diag-marker="+lateHostSecret+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir:        wsDir,
			TrustMode:      true,
			CompatLegacyFS: true,
			InitialEnv:     append(filteredHostEnv(secrets.DefaultSecretEnvVars...), parityHelperEnv+"=1"),
		}, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		defer res.Close()

		sess, err := mode.New(res.ApplyModeOptions(mode.Options{}))
		if err != nil {
			t.Fatalf("mode.New: %v", err)
		}
		defer sess.Close()
		if err := BootstrapSession(context.Background(), sess, res.BootstrapScripts); err != nil {
			t.Fatalf("BootstrapSession: %v", err)
		}

		// Update host env AFTER workspace creation.
		t.Setenv("DORO_API_KEY", lateHostSecret)

		r, err := sess.Submit(context.Background(), mode.Request{
			Code: `
				await exec.run(inputs.exe, ["echo-args", "ok"]);
				const rd = await fs.read("diagnostic.txt");
				const gr = await fs.grep("diag-marker", { path: "." });
				({ content: rd.content, matches: gr.matches })
			`,
			Inputs: map[string]any{"exe": helperExe},
		})
		if err != nil || r.Status != mode.StatusCompleted {
			t.Fatalf("exec + fs.read/grep failed: err=%v resErr=%+v", err, r.Error)
		}
		m := r.Value.(map[string]any)
		content := m["content"].(string)
		if strings.Contains(content, lateHostSecret) || !strings.Contains(content, "diag-marker=***") {
			t.Fatalf("fs.read leaked late host secret: %q", content)
		}
		matches := m["matches"].([]any)
		if len(matches) != 1 {
			t.Fatalf("expected 1 grep match, got %#v", matches)
		}
		text := matches[0].(map[string]any)["text"].(string)
		if strings.Contains(text, lateHostSecret) || !strings.Contains(text, "diag-marker=***") {
			t.Fatalf("fs.grep leaked late host secret: %q", text)
		}
	})

	// 4. dd38b02d0cae: On Windows, explicit relative path ./tool with PATHEXT=".EXE"
	//    must NOT fall back to host PATHEXT and execute tool.cmd.
	t.Run("windows_explicit_path_respects_per_command_pathext", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("Windows PATHEXT explicit-path resolution test")
		}
		wsDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(wsDir, "tool.cmd"), []byte("@echo RAN_CMD\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		r, err := runBootstrappedCodingScript(t, ApplyOptions{WorkDir: wsDir}, `
			let runErr = "";
			let out = "";
			try {
				const res = await exec.run("./tool", [], { env: { PATHEXT: ".EXE" } });
				out = res.stdout;
			} catch (e) {
				runErr = String(e);
			}
			({ runErr, out })
		`, nil)
		if err != nil || r.Status != mode.StatusCompleted {
			t.Fatalf("windows PATHEXT explicit-path test failed: err=%v resErr=%+v", err, r.Error)
		}
		m := r.Value.(map[string]any)
		if m["runErr"] == "" || strings.Contains(m["out"].(string), "RAN_CMD") {
			t.Fatalf("explicit ./tool bypassed per-command PATHEXT=.EXE: %#v", m)
		}
	})

	// 5. 15f2d2458e26: Live secrets on reused WindowState dynamically redact in-flight
	//    fs.read (bounded & ranged) and fs.grep when a second Build adds SecretValues.
	t.Run("live_secrets_redact_inflight_read_and_grep_on_reused_window_state", func(t *testing.T) {
		const lateSecret = "sk-inflight-fs-secret-404-r3"
		regScrub := secrets.NewSecretScrubber("sk-initial-reg-secret-00")
		winScrub := secrets.NewSecretScrubber()
		live := newLiveSecretScrubber(regScrub, winScrub)

		// 5a. readBoundedCoverageLive
		pr1, pw1 := io.Pipe()
		written1 := make(chan struct{})
		readyWrite2 := make(chan struct{})
		go func() {
			_, _ = pw1.Write([]byte("line1=safe\n"))
			close(written1)
			<-readyWrite2
			_, _ = pw1.Write([]byte("line2=" + lateSecret + "\n"))
			_ = pw1.Close()
		}()
		done1 := make(chan string, 1)
		go func() {
			got, _, err := readBoundedCoverageLive(context.Background(), pr1, 4096, live, 0)
			if err != nil {
				done1 <- "ERR:" + err.Error()
				return
			}
			done1 <- got
		}()
		<-written1
		winScrub.AddValue(lateSecret)
		close(readyWrite2)
		got1 := <-done1
		if strings.Contains(got1, lateSecret) || !strings.Contains(got1, "line2=***") {
			t.Fatalf("readBoundedCoverageLive leaked late WindowState secret: %q", got1)
		}

		// 5b. readRangeCoverageLive (multilineReader)
		winScrub2 := secrets.NewSecretScrubber()
		live2 := newLiveSecretScrubber(regScrub, winScrub2)
		pr2, pw2 := io.Pipe()
		ch2Ready := make(chan struct{})
		ch2Go := make(chan struct{})
		go func() {
			_, _ = pw2.Write([]byte("line1=safe\n"))
			close(ch2Ready)
			<-ch2Go
			_, _ = pw2.Write([]byte("line2=" + lateSecret + "\n"))
			_ = pw2.Close()
		}()
		done2 := make(chan string, 1)
		go func() {
			got, _, err := readRangeCoverageLive(context.Background(), pr2, 1, 2, 4096, false, live2, 0)
			if err != nil {
				done2 <- "ERR:" + err.Error()
				return
			}
			done2 <- got
		}()
		<-ch2Ready
		winScrub2.AddValue(lateSecret)
		close(ch2Go)
		got2 := <-done2
		if strings.Contains(got2, lateSecret) || !strings.Contains(got2, "line2=***") {
			t.Fatalf("readRangeCoverageLive leaked late WindowState secret: %q", got2)
		}

		// 5c. grepPage with liveSecrets across two scanned readers
		winScrub3 := secrets.NewSecretScrubber()
		live3 := newLiveSecretScrubber(regScrub, winScrub3)
		p := grepPage{
			grepMode: "content", maxMatches: 10,
			liveSecrets: live3,
			matcher:     func(b []byte) bool { return strings.Contains(string(b), "hit") },
			matches:     make([]any, 0),
		}
		var bufs grepBuffers
		if err := p.scanReader(context.Background(), &bufs, strings.NewReader("hit1=ok\n"), 8, "a.txt"); err != nil {
			t.Fatal(err)
		}
		winScrub3.AddValue(lateSecret)
		if err := p.scanReader(context.Background(), &bufs, strings.NewReader("hit2="+lateSecret+"\n"), 64, "b.txt"); err != nil {
			t.Fatal(err)
		}
		if len(p.matches) != 2 {
			t.Fatalf("expected 2 grep matches, got %#v", p.matches)
		}
		secondText := p.matches[1].(map[string]any)["text"].(string)
		if strings.Contains(secondText, lateSecret) || !strings.Contains(secondText, "hit2=***") {
			t.Fatalf("grepPage leaked late WindowState secret: %q", secondText)
		}
	})

	// 6. 845d4faa48a2: Chained $.env() validates earlier batches before later batches overwrite them,
	//    while preserving .env(null) reset semantics.
	t.Run("chained_dollar_env_validates_earlier_batches_before_overwrite", func(t *testing.T) {
		wsDir := t.TempDir()
		const secretVal = "sk-chained-batch-secret-404-r3"
		r, err := runBootstrappedCodingScript(t, ApplyOptions{
			WorkDir:      wsDir,
			SecretValues: []string{secretVal},
			InitialEnv:   []string{parityHelperEnv + "=1"},
		}, `
			async function captureErr(fn) {
				try { await fn(); return ""; } catch (e) { return String(e); }
			}
			const nulErr = await captureErr(() => $`+"`${inputs.exe} echo-args ok`"+`.env({ X: "a\0b" }).env({ X: "ok" }));
			const resErr = await captureErr(() => $`+"`${inputs.exe} echo-args ok`"+`.env({ DORO_API_KEY: "x" }).env({ DORO_API_KEY: null }));
			const secErr = await captureErr(() => $`+"`${inputs.exe} echo-args ok`"+`.env({ X: inputs.sec }).env({ X: "ok" }));
			const resetOut = await $`+"`${inputs.exe} echo-args ok`"+`.env({ X: "a\0b" }).env(null).json();
			({ nulErr, resErr, secErr, resetOut })
		`, map[string]any{"exe": helperExe, "sec": secretVal})
		if err != nil || r.Status != mode.StatusCompleted {
			t.Fatalf("chained $.env validation test failed: err=%v resErr=%+v", err, r.Error)
		}
		m := r.Value.(map[string]any)
		if m["nulErr"] == "" {
			t.Fatalf("overwritten NUL value in earlier $.env batch was not rejected: %#v", m)
		}
		if m["resErr"] == "" {
			t.Fatalf("overwritten reserved DORO_API_KEY in earlier $.env batch was not rejected: %#v", m)
		}
		if m["secErr"] == "" {
			t.Fatalf("overwritten secret value in earlier $.env batch was not rejected: %#v", m)
		}
		if !reflect.DeepEqual(m["resetOut"], []any{"ok"}) {
			t.Fatalf(".env(null) reset failed: %#v", m)
		}
	})

	// 7. f3d66b02e4e9: Lone UTF-16 surrogate env key must be rejected and never delete A\uFFFD.
	t.Run("lone_surrogate_env_key_rejected_without_deleting_replacement_char_var", func(t *testing.T) {
		wsDir := t.TempDir()
		r, err := runBootstrappedCodingScript(t, ApplyOptions{
			WorkDir: wsDir,
			InitialEnv: []string{
				parityHelperEnv + "=1",
				"A\ufffd=keep-me",
			},
		}, `
			let errMsg = "";
			try {
				await exec.run(inputs.exe, ["env-multi", "A\ufffd"], { env: { ["A\ud800"]: null } });
			} catch (e) {
				errMsg = String(e);
			}
			const check = await exec.run(inputs.exe, ["env-multi", "A\ufffd"]);
			({ errMsg, out: JSON.parse(check.stdout) })
		`, map[string]any{"exe": helperExe})
		if err != nil || r.Status != mode.StatusCompleted {
			t.Fatalf("lone surrogate env key test failed: err=%v resErr=%+v", err, r.Error)
		}
		m := r.Value.(map[string]any)
		if m["errMsg"] == "" {
			t.Fatalf("expected error for lone surrogate env key, got none: %#v", m)
		}
		outMap := m["out"].(map[string]any)
		if outMap["A\ufffd"] != "keep-me" {
			t.Fatalf("A\\ufffd was corrupted: %#v", m)
		}
	})

	// 8. aba96127e750 & 3e7a744ca1ae: Array.prototype["0"] setter AND Object.prototype.get/set
	//    must not swallow or throw on $.env() batches.
	t.Run("array_prototype_index_0_and_object_prototype_get_set_do_not_break_dollar_env", func(t *testing.T) {
		wsDir := t.TempDir()
		r, err := runBootstrappedCodingScript(t, ApplyOptions{
			WorkDir: wsDir,
			InitialEnv: []string{
				parityHelperEnv + "=1",
				"DEBUG=inherited",
			},
		}, `
			const p1 = $`+"`${inputs.exe} env-multi DEBUG`"+`;
			const p2 = $`+"`${inputs.exe} env-multi DEBUG EXTRA`"+`;
			Object.defineProperty(Array.prototype, "0", {
				configurable: true,
				set(_v) {}
			});
			Object.prototype.get = function () {};
			Object.prototype.set = function () {};
			try {
				const r1 = await p1.env({ DEBUG: null }).json();
				const r2 = await p2.env({ DEBUG: "a" }).env({ DEBUG: null, EXTRA: "ok" }).json();
				return { r1, r2 };
			} finally {
				delete Array.prototype[0];
				delete Object.prototype.get;
				delete Object.prototype.set;
			}
		`, map[string]any{"exe": helperExe})
		if err != nil || r.Status != mode.StatusCompleted {
			t.Fatalf("prototype pollution test failed: err=%v resErr=%+v", err, r.Error)
		}
		got := r.Value.(map[string]any)
		r1 := got["r1"].(map[string]any)
		r2 := got["r2"].(map[string]any)
		v1, ok1 := r1["DEBUG"]
		v2, ok2 := r2["DEBUG"]
		if !ok1 || v1 != nil || !ok2 || v2 != nil || r2["EXTRA"] != "ok" {
			t.Fatalf("DEBUG leaked or chained env failed through prototype pollution: %#v", got)
		}
	})

	// 9. dbc0fb6f1175: Host env secret discovered during exec.run on reused WindowState
	//    persists across registry rebuild even after host unsets DORO_API_KEY.
	t.Run("reused_window_state_retains_discovered_host_secret_after_rotation", func(t *testing.T) {
		for _, entry := range os.Environ() {
			if k, _, ok := strings.Cut(entry, "="); ok && secrets.IsSecretEnvVar(k) {
				t.Setenv(k, "")
			}
		}
		wsDir := t.TempDir()
		const rotatedKey = "sk-rotated-host-key-404-r4"
		diagFile := filepath.Join(wsDir, "rotated.txt")
		if err := os.WriteFile(diagFile, []byte("rotated="+rotatedKey+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := NewWindowState(ApplyOptions{
			WorkDir:    wsDir,
			InitialEnv: []string{parityHelperEnv + "=1"},
		})
		if err != nil {
			t.Fatalf("NewWindowState: %v", err)
		}

		res1, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir: wsDir, TrustMode: true, CompatLegacyFS: true, WindowState: st,
		}, nil)
		if err != nil {
			t.Fatalf("Build gen1: %v", err)
		}
		defer res1.Close()
		sess1, err := mode.New(res1.ApplyModeOptions(mode.Options{}))
		if err != nil {
			t.Fatalf("mode.New gen1: %v", err)
		}
		defer sess1.Close()
		if err := BootstrapSession(context.Background(), sess1, res1.BootstrapScripts); err != nil {
			t.Fatal(err)
		}

		// Set host DORO_API_KEY after gen1 creation, run exec.run to discover it, then remove it.
		t.Setenv("DORO_API_KEY", rotatedKey)
		if r1, err := sess1.Submit(context.Background(), mode.Request{
			Code:   `await exec.run(inputs.exe, ["echo-args", "ok"])`,
			Inputs: map[string]any{"exe": helperExe},
		}); err != nil || r1.Status != mode.StatusCompleted {
			t.Fatalf("gen1 exec.run failed: err=%v resErr=%+v", err, r1.Error)
		}
		t.Setenv("DORO_API_KEY", "")

		// Build gen2 reusing the same WindowState after DORO_API_KEY was cleared from host env.
		res2, err := Build(context.Background(), FullLocal(), ApplyOptions{
			WorkDir: wsDir, TrustMode: true, CompatLegacyFS: true, WindowState: st,
		}, nil)
		if err != nil {
			t.Fatalf("Build gen2: %v", err)
		}
		defer res2.Close()
		sess2, err := mode.New(res2.ApplyModeOptions(mode.Options{}))
		if err != nil {
			t.Fatalf("mode.New gen2: %v", err)
		}
		defer sess2.Close()
		if err := BootstrapSession(context.Background(), sess2, res2.BootstrapScripts); err != nil {
			t.Fatal(err)
		}
		r2, err := sess2.Submit(context.Background(), mode.Request{
			Code: `(await fs.read("rotated.txt")).content`,
		})
		if err != nil || r2.Status != mode.StatusCompleted {
			t.Fatalf("gen2 fs.read failed: err=%v resErr=%+v", err, r2.Error)
		}
		content := r2.Value.(string)
		if strings.Contains(content, rotatedKey) || !strings.Contains(content, "rotated=***") {
			t.Fatalf("gen2 fs.read leaked rotated host secret: %q", content)
		}
	})

	// 10. 70cdb0d286f3 & 11886c0e796f: Ordinary env var with surrounding whitespace (" DORO_NESTED")
	//     can be deleted/overridden AND still rejects registered secrets (while real DORO_NESTED stays protected).
	t.Run("whitespace_padded_doro_nested_is_overridable_and_rejects_secrets", func(t *testing.T) {
		wsDir := t.TempDir()
		const secretVal = "sk-whitespace-doro-nested-secret-404"
		r, err := runBootstrappedCodingScript(t, ApplyOptions{
			WorkDir:      wsDir,
			SecretValues: []string{secretVal},
			InitialEnv: []string{
				parityHelperEnv + "=1",
				" DORO_NESTED=ordinary",
			},
		}, `
			let secErr = "";
			try {
				await exec.run(inputs.exe, ["env-multi", " DORO_NESTED"], {
					env: { " DORO_NESTED": inputs.sec }
				});
			} catch (e) {
				secErr = String(e);
			}
			const res = await exec.run(inputs.exe, ["env-multi", " DORO_NESTED", "DORO_NESTED"], {
				env: { " DORO_NESTED": null, DORO_NESTED: null }
			});
			({ secErr, stdout: res.stdout })
		`, map[string]any{"exe": helperExe, "sec": secretVal})
		if err != nil || r.Status != mode.StatusCompleted {
			t.Fatalf("whitespace nesting env test failed: err=%v resErr=%+v", err, r.Error)
		}
		m := r.Value.(map[string]any)
		if m["secErr"] == "" {
			t.Fatalf(`" DORO_NESTED" accepted a registered secret value: %#v`, m)
		}
		out := m["stdout"].(string)
		if strings.Contains(out, "ordinary") {
			t.Fatalf(`" DORO_NESTED" was not deleted: %q`, out)
		}
		if !strings.Contains(out, `"DORO_NESTED":"1"`) {
			t.Fatalf("real DORO_NESTED was not preserved: %q", out)
		}
	})

	// 11. 642713a4acc4 / 458b341419e4: fs.grep context line shortened by secret redaction
	//     must NOT be pre-clipped or falsely marked textTruncated.
	t.Run("fs_grep_context_line_shortened_by_live_secret_not_preclipped", func(t *testing.T) {
		wsDir := t.TempDir()
		const sec32 = "sk-grep-context-secret-32-bytes!"
		line1 := sec32 + strings.Repeat("x", 1970) + "END\n"
		if err := os.WriteFile(filepath.Join(wsDir, "ctx.txt"), []byte(line1+"hit\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r, err := runBootstrappedCodingScript(t, ApplyOptions{
			WorkDir:      wsDir,
			SecretValues: []string{sec32},
		}, `await fs.grep("hit", { context: 1 })`, nil)
		if err != nil || r.Status != mode.StatusCompleted {
			t.Fatalf("fs.grep context test failed: err=%v resErr=%+v", err, r.Error)
		}
		m := r.Value.(map[string]any)
		if m["textTruncated"] == true {
			t.Fatalf("fs.grep context line falsely marked textTruncated: %#v", m)
		}
		hunks := m["matches"].([]any)
		if len(hunks) != 1 {
			t.Fatalf("expected 1 hunk, got %#v", hunks)
		}
		lines := hunks[0].(map[string]any)["lines"].([]any)
		ctxText := lines[0].(map[string]any)["text"].(string)
		if strings.Contains(ctxText, sec32) || !strings.HasSuffix(ctxText, "END") {
			t.Fatalf("context line truncated or unredacted: len=%d tail=%q", len(ctxText), ctxText[max(0, len(ctxText)-20):])
		}
	})
}
