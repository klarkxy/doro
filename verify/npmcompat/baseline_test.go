package npmcompat

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testdataPath(t *testing.T) string {
	t.Helper()
	return filepath.Join("testdata")
}

func TestManifestAndFixtureIntegrity(t *testing.T) {
	td := testdataPath(t)
	m, err := LoadManifest(td)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}

	wantFixtures := []string{"cjs-small", "csv-parse", "data-dev", "globby-14", "unified-remark", "zod-v3"}
	gotFixtures := SortedFixtureIDs(m)
	if strings.Join(gotFixtures, ",") != strings.Join(wantFixtures, ",") {
		t.Fatalf("manifest fixtures = %v, want %v", gotFixtures, wantFixtures)
	}

	licensesRaw, err := os.ReadFile(filepath.Join(td, "THIRD_PARTY_LICENSES.md"))
	if err != nil {
		t.Fatalf("read THIRD_PARTY_LICENSES.md: %v", err)
	}
	licensesText := string(licensesRaw)

	var totalArchiveBytes int64
	for _, id := range gotFixtures {
		spec := m.Fixtures[id]
		archivePath := filepath.Join(td, filepath.FromSlash(spec.Archive))
		raw, err := os.ReadFile(archivePath)
		if err != nil {
			t.Fatalf("fixture %s archive missing: %v", id, err)
		}
		if int64(len(raw)) != spec.ArchiveBytes {
			t.Fatalf("fixture %s size = %d, manifest says %d", id, len(raw), spec.ArchiveBytes)
		}
		if err := VerifySRI(raw, spec.ArchiveSRI); err != nil {
			t.Fatalf("fixture %s SRI verification failed: %v", id, err)
		}
		totalArchiveBytes += int64(len(raw))

		if len(spec.Packages) != spec.PackageCount || spec.PackageCount == 0 {
			t.Fatalf("fixture %s package count mismatch: len=%d count=%d", id, len(spec.Packages), spec.PackageCount)
		}
		for _, pkg := range spec.Packages {
			if pkg.Integrity == "" || !strings.HasPrefix(pkg.Integrity, "sha512-") {
				t.Fatalf("fixture %s package %s@%s missing sha512 upstream integrity", id, pkg.Name, pkg.Version)
			}
			if pkg.License == "" || pkg.License == "UNKNOWN" {
				t.Fatalf("fixture %s package %s@%s missing license", id, pkg.Name, pkg.Version)
			}
			if !strings.Contains(licensesText, "`"+pkg.Name+"`") {
				t.Fatalf("THIRD_PARTY_LICENSES.md missing package %s", pkg.Name)
			}
		}
	}

	// Enforce compact footprint ceiling (<= 3 MiB for all offline archives).
	const maxTotalBytes = 3 << 20
	if totalArchiveBytes > maxTotalBytes {
		t.Fatalf("total fixture archive footprint = %d bytes, exceeds 3 MiB budget", totalArchiveBytes)
	}
	t.Logf("Verified %d fixtures (%d total bytes, SRI sha512 valid, licenses documented)", len(gotFixtures), totalArchiveBytes)
}

func TestExtractFixture_SecurityGuards(t *testing.T) {
	// 1. SRI mismatch must fail closed.
	if err := VerifySRI([]byte("hello"), "sha512-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="); err == nil {
		t.Fatal("expected SRI mismatch error, got nil")
	}

	makeTarGz := func(t *testing.T, hdr *tar.Header, body []byte) []byte {
		t.Helper()
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if len(body) > 0 {
			if _, err := tw.Write(body); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	// 2. Path traversal rejected.
	traversal := makeTarGz(t, &tar.Header{Name: "../evil.js", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg}, []byte("x\n"))
	if err := extractTarGzBytes(traversal, t.TempDir()); err == nil {
		t.Fatal("expected traversal tar entry to be rejected")
	}

	// 3. Symlink entry rejected.
	symlink := makeTarGz(t, &tar.Header{Name: "pkg/link.js", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink}, nil)
	if err := extractTarGzBytes(symlink, t.TempDir()); err == nil {
		t.Fatal("expected symlink tar entry to be rejected")
	}

	// 4. Directory-only archive exceeding maxExtractFiles must be rejected (933b9ac018df).
	var dirBuf bytes.Buffer
	gz := gzip.NewWriter(&dirBuf)
	tw := tar.NewWriter(gz)
	for i := range maxExtractFiles + 1 {
		name := filepath.ToSlash(filepath.Join("d", strings.Repeat("x", 1), string(rune('a'+(i%26))), strings.ReplaceAll(strings.TrimSpace(string(rune('a'+(i/26)%26))), "", "")))
		_ = name
		hdr := &tar.Header{
			Name:     "dirs/d" + strings.Repeat("0", 0) + "/" + itoaSmall(i) + "/",
			Mode:     0o755,
			Typeflag: tar.TypeDir,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := extractTarGzBytes(dirBuf.Bytes(), t.TempDir()); err == nil {
		t.Fatal("expected directory-only archive exceeding maxExtractFiles to be rejected")
	}
}

func itoaSmall(n int) string {
	if n == 0 {
		return "0"
	}
	var b [16]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestClassifyFailure_SixBuckets(t *testing.T) {
	tests := []struct {
		name   string
		status string
		msg    string
		perm   bool
		want   FailureBucket
	}{
		{"fetch_sri", "error", "fetch fixture globby-14: SRI mismatch", false, BucketFetch},
		{"permission", "runtime_error", "EACCES: permission denied reading workspace file", true, BucketPermission},
		{"missing_builtin_node_prefix", "runtime_error", `module not found: Node.js built-in "node:fs" is not provided by host`, false, BucketMissingBuiltin},
		{"missing_builtin_bare", "runtime_error", `module not found: "stream"`, false, BucketMissingBuiltin},
		{"missing_builtin_global", "runtime_error", `ReferenceError: Buffer is not defined`, false, BucketMissingBuiltin},
		{"link_esm_import", "syntax_error", `SyntaxError: dynamic import() is not supported`, false, BucketLink},
		{"link_unsupported_fmt", "runtime_error", `unsupported module format: ESM package "globby"`, false, BucketLink},
		{"resolve_exports", "runtime_error", `package subpath is not exported for CommonJS: "./sync"`, false, BucketResolve},
		{"runtime_mismatch", "completed", `turn1 output mismatch: doro=1 want=2`, false, BucketRuntime},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyFailure(tc.status, tc.msg, tc.perm); got != tc.want {
				t.Fatalf("ClassifyFailure(%q, %q) = %q, want %q", tc.status, tc.msg, got, tc.want)
			}
		})
	}
}

// TestNPMCompatBaseline runs the full 12-case #429 offline differential suite.
//
//   - Runs 100% offline against pinned, SRI-verified fixture archives and
//     recorded Node.js golden outputs even when `node` is not installed.
//   - When `node` IS installed (and DORO_NPMCOMPAT_OFFLINE != "1"), executes the
//     live Node.js subprocess oracle in an isolated process and verifies exact
//     parity with testdata/golden.json.
//   - Runs every case inside doro's mode.Session (zero Node fallback), classifies
//     any failure strictly into #429's 6 buckets, and fails on regressions while
//     tolerating documented Wave-1 gaps.
//
// Set DORO_NPMCOMPAT_UPDATE_GOLDEN=1 to regenerate testdata/golden.json from
// the local reference Node.js binary.
func TestNPMCompatBaseline(t *testing.T) {
	ctx := context.Background()
	td := testdataPath(t)
	manifest, err := LoadManifest(td)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}

	updateGolden := os.Getenv("DORO_NPMCOMPAT_UPDATE_GOLDEN") == "1"
	forceOffline := os.Getenv("DORO_NPMCOMPAT_OFFLINE") == "1"

	nodeBin := ""
	actualNodeVer := ""
	if !forceOffline {
		if found, lookErr := exec.LookPath("node"); lookErr == nil {
			ver, verErr := DetectNodeVersion(ctx, found)
			if verErr != nil {
				if updateGolden {
					t.Fatalf("DORO_NPMCOMPAT_UPDATE_GOLDEN=1 failed to detect node version: %v", verErr)
				}
				t.Logf("Skipping live Node oracle (%v); falling back to offline recorded golden", verErr)
			} else if ver != manifest.ReferenceNodeVersion {
				if updateGolden {
					t.Fatalf("DORO_NPMCOMPAT_UPDATE_GOLDEN=1 requires Node.js %s (manifest reference), found %s at %s", manifest.ReferenceNodeVersion, ver, found)
				}
				t.Logf("Local Node.js %s != manifest reference %s; switching to offline recorded golden", ver, manifest.ReferenceNodeVersion)
			} else {
				nodeBin = found
				actualNodeVer = ver
			}
		}
	}
	if updateGolden && nodeBin == "" {
		t.Fatalf("DORO_NPMCOMPAT_UPDATE_GOLDEN=1 requires Node.js %s on PATH", manifest.ReferenceNodeVersion)
	}

	var golden *GoldenFile
	if updateGolden {
		golden = &GoldenFile{
			SchemaVersion:        1,
			ReferenceNodeVersion: actualNodeVer,
			Cases:                make(map[string]GoldenResult),
		}
	} else {
		golden, err = LoadGolden(td)
		if err != nil {
			t.Fatalf("LoadGolden: %v", err)
		}
		if err := ValidateGolden(golden, manifest); err != nil {
			t.Fatalf("ValidateGolden: %v", err)
		}
	}

	// Wave-3 integrated expectation: ALL 12/12 real unmodified npm cases MUST PASS
	// (BucketNone) against both live Node.js v26.10.0 and offline recorded golden.
	wave3AllowedBuckets := map[string][]FailureBucket{
		"cjs_ms_basic":                {BucketNone},
		"cjs_picocolors_basic":        {BucketNone},
		"cjs_semver_ranges":           {BucketNone},
		"cjs_ms_esm_import":           {BucketNone},
		"zod_v3_cjs":                  {BucketNone},
		"zod_v3_esm":                  {BucketNone},
		"unified_remark_parse":        {BucketNone},
		"globby_14_async_gitignore":   {BucketNone},
		"globby_14_permission_denied": {BucketNone},
		"csv_parse_sync":              {BucketNone},
		"csv_parse_stream":            {BucketNone},
		"yaml_and_diff_roundtrip":     {BucketNone},
	}

	cases := BaselineCases()
	var reports []CaseReport

	for _, tc := range cases {
		spec, ok := manifest.Fixtures[tc.FixtureID]
		if !ok {
			t.Fatalf("case %s references unknown fixture %q", tc.ID, tc.FixtureID)
		}

		t.Run(tc.ID, func(t *testing.T) {
			// Extract fixture once per subtest into isolated workspace for Node oracle
			// and a separate isolated workspace for doro (zero cross-contamination).
			var oracle RunOutcome
			if nodeBin != "" {
				nodeWork := t.TempDir()
				if err := ExtractFixture(td, spec, filepath.Join(nodeWork, "node_modules")); err != nil {
					t.Fatalf("extract for node: %v", err)
				}
				if err := SetupWorkspace(nodeWork, tc.SetupFiles); err != nil {
					t.Fatalf("setup node workspace: %v", err)
				}
				var runErr error
				oracle, runErr = RunNodeOracle(ctx, nodeBin, tc, nodeWork)
				if runErr != nil {
					t.Fatalf("RunNodeOracle: %v", runErr)
				}
				if oracle.Error != "" {
					t.Fatalf("reference Node.js oracle errored on %s: %s", tc.ID, oracle.Error)
				}
				if updateGolden {
					golden.Cases[tc.ID] = GoldenResult{
						Turn1JSON:   oracle.Turn1JSON,
						Turn2JSON:   oracle.Turn2JSON,
						Error:       oracle.Error,
						InitCount:   oracle.InitCount,
						SideEffects: oracle.SideEffects,
					}
				} else {
					rec, exists := golden.Cases[tc.ID]
					if !exists {
						t.Fatalf("golden.json missing case %q (run with DORO_NPMCOMPAT_UPDATE_GOLDEN=1)", tc.ID)
					}
					if oracle.Turn1JSON != rec.Turn1JSON || oracle.Turn2JSON != rec.Turn2JSON ||
						oracle.InitCount != rec.InitCount || !equalStringMaps(oracle.SideEffects, rec.SideEffects) {
						t.Fatalf("live Node oracle drifted from golden.json for %s:\n  live:   t1=%s t2=%s init=%d side=%v\n  golden: t1=%s t2=%s init=%d side=%v",
							tc.ID, oracle.Turn1JSON, oracle.Turn2JSON, oracle.InitCount, oracle.SideEffects,
							rec.Turn1JSON, rec.Turn2JSON, rec.InitCount, rec.SideEffects)
					}
				}
			} else {
				rec, exists := golden.Cases[tc.ID]
				if !exists {
					t.Fatalf("offline mode: golden.json missing case %q", tc.ID)
				}
				oracle = RunOutcome{
					Engine:      "recorded_golden",
					Status:      "completed",
					Turn1JSON:   rec.Turn1JSON,
					Turn2JSON:   rec.Turn2JSON,
					Error:       rec.Error,
					InitCount:   rec.InitCount,
					SideEffects: rec.SideEffects,
				}
			}

			// Execute identically in doro's mode.Session (zero Node fallback).
			doroWork := t.TempDir()
			doroNM := filepath.Join(t.TempDir(), "node_modules")
			if err := ExtractFixture(td, spec, doroNM); err != nil {
				t.Fatalf("extract for doro: %v", err)
			}
			if err := SetupWorkspace(doroWork, tc.SetupFiles); err != nil {
				t.Fatalf("setup doro workspace: %v", err)
			}
			doroOut, err := RunDoroCase(ctx, tc, doroWork, doroNM)
			if err != nil {
				t.Fatalf("RunDoroCase infra error: %v", err)
			}

			rep := CompareOutcomes(tc, oracle, doroOut)
			reports = append(reports, rep)

			if rep.Passed {
				t.Logf("[PASS] %s (%s) oracle=%s initCount=%d", tc.ID, tc.EntryMode, oracle.Engine, doroOut.InitCount)
			} else {
				t.Logf("[BASELINE GAP] %s (%s) bucket=%s first_failure=%s", tc.ID, tc.EntryMode, rep.Bucket, rep.FirstFailure)
			}

			allowed, hasRule := wave3AllowedBuckets[tc.ID]
			if !hasRule {
				t.Fatalf("no baseline expectation rule configured for case %q", tc.ID)
			}
			matched := false
			for _, b := range allowed {
				if rep.Bucket == b {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("case %s regressed: got bucket=%q (passed=%v, err=%q), allowed=%v",
					tc.ID, rep.Bucket, rep.Passed, rep.FirstFailure, allowed)
			}
		})
	}

	if updateGolden {
		if t.Failed() || len(golden.Cases) != len(cases) {
			t.Fatalf("refusing to overwrite golden.json with incomplete/failed update (recorded=%d/%d, failed=%v); run full TestNPMCompatBaseline without -run subtest filter",
				len(golden.Cases), len(cases), t.Failed())
		}
		if err := WriteGolden(td, golden); err != nil {
			t.Fatalf("WriteGolden: %v", err)
		}
		t.Logf("Updated %s with %d golden cases (Node %s)", filepath.Join(td, "golden.json"), len(golden.Cases), golden.ReferenceNodeVersion)
	}

	passedCount := 0
	for _, r := range reports {
		if r.Passed {
			passedCount++
		}
	}
	t.Logf("NPM Compat Baseline Summary: %d/%d PASS (oracle=%s)", passedCount, len(reports), func() string {
		if nodeBin != "" {
			return "live_node+golden"
		}
		return "offline_golden"
	}())
}

// TestNPMCompat_InteractiveStaticImport438 verifies #438 interactive top-level
// static `import` statements (default, named, namespace, read-only enforcement,
// and cross-turn binding persistence) against real unmodified npm fixtures
// (zod@3.25.76, unified@11.0.5 + remark-parse@11.0.0, and ms@2.1.3).
func TestNPMCompat_InteractiveStaticImport438(t *testing.T) {
	ctx := context.Background()
	td := testdataPath(t)
	manifest, err := LoadManifest(td)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}

	nmDir := filepath.Join(t.TempDir(), "node_modules")
	for _, fid := range []string{"cjs-small", "zod-v3", "unified-remark"} {
		spec, ok := manifest.Fixtures[fid]
		if !ok {
			t.Fatalf("missing fixture %q", fid)
		}
		if err := ExtractFixture(td, spec, nmDir); err != nil {
			t.Fatalf("extract %s: %v", fid, err)
		}
	}

	tc := CompatCase{
		ID:               "interactive_static_import_438",
		InitTrackPackage: "zod",
		Turn1Code: `
import ms from "ms";
import { z } from "zod";
import { unified } from "unified";
import remarkParse from "remark-parse";
import * as zodNS from "zod";

const schema = z.object({ label: z.string(), msVal: z.number() });
const tree = unified().use(remarkParse).parse("# Live\n");
({
  parsed: schema.parse({ label: tree.children[0].children[0].value, msVal: ms("2h") }),
  sameNS: zodNS.z === z,
})
`,
		Turn2Code: `
let roThrown = false;
try { z = null; } catch (e) { roThrown = e instanceof TypeError; }
({
  roThrown,
  nextMs: ms("30s"),
  nextZod: z.string().parse("turn2"),
})
`,
	}

	out, err := RunDoroCase(ctx, tc, t.TempDir(), nmDir)
	if err != nil {
		t.Fatalf("RunDoroCase: %v", err)
	}
	if out.Status != "completed" || out.Error != "" {
		t.Fatalf("interactive static import failed: status=%s err=%s", out.Status, out.Error)
	}
	wantT1 := `{"parsed":{"label":"Live","msVal":7200000},"sameNS":true}`
	wantT2 := `{"nextMs":30000,"nextZod":"turn2","roThrown":true}`
	if out.Turn1JSON != wantT1 {
		t.Fatalf("turn1 = %s, want %s", out.Turn1JSON, wantT1)
	}
	if out.Turn2JSON != wantT2 {
		t.Fatalf("turn2 = %s, want %s", out.Turn2JSON, wantT2)
	}
	if out.InitCount != 1 {
		t.Fatalf("initCount = %d, want 1", out.InitCount)
	}
	t.Logf("[PASS] interactive_static_import_438 (zod + unified + remark-parse + ms, initCount=%d)", out.InitCount)
}

func TestMargo442_NPMCompatHarnessRegressions(t *testing.T) {
	// 1. 84ee2facc852: ValidateGolden rejects mismatched reference Node.js version.
	m := &Manifest{SchemaVersion: 1, ReferenceNodeVersion: "v26.10.0"}
	badGolden := &GoldenFile{SchemaVersion: 1, ReferenceNodeVersion: "v22.0.0"}
	if err := ValidateGolden(badGolden, m); err == nil {
		t.Fatal("expected ValidateGolden to reject mismatched ReferenceNodeVersion")
	}
	goodGolden := &GoldenFile{SchemaVersion: 1, ReferenceNodeVersion: "v26.10.0"}
	if err := ValidateGolden(goodGolden, m); err != nil {
		t.Fatalf("ValidateGolden rejected matching version: %v", err)
	}

	// 2. 40ae2e716f0a: WriteGolden writes atomically and round-trips cleanly.
	tmpDir := t.TempDir()
	goodGolden.Cases = map[string]GoldenResult{"c1": {Turn1JSON: "1", Turn2JSON: "2", InitCount: 1}}
	if err := WriteGolden(tmpDir, goodGolden); err != nil {
		t.Fatalf("WriteGolden: %v", err)
	}
	loaded, err := LoadGolden(tmpDir)
	if err != nil || loaded.ReferenceNodeVersion != "v26.10.0" || loaded.Cases["c1"].Turn1JSON != "1" {
		t.Fatalf("LoadGolden mismatch after atomic WriteGolden: loaded=%+v err=%v", loaded, err)
	}

	// 3. 34f5f2f41b27: DiffWorkspaceSideEffects catches extra writes and unexpected input modifications.
	ws := t.TempDir()
	if err := SetupWorkspace(ws, map[string]string{"src/a.js": "export const a = 1;\n"}); err != nil {
		t.Fatal(err)
	}
	before, err := SnapshotWorkspace(ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "globby-out.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "unexpected.tmp"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "src", "a.js"), []byte("MUTATED"), 0o644); err != nil {
		t.Fatal(err)
	}
	diff, err := DiffWorkspaceSideEffects(ws, before, []string{"globby-out.json"}, true)
	if err != nil {
		t.Fatalf("DiffWorkspaceSideEffects: %v", err)
	}
	if diff["unexpected.tmp"] != "junk" || diff["src/a.js"] != "MUTATED" || diff["globby-out.json"] != `{"ok":true}` {
		t.Fatalf("DiffWorkspaceSideEffects missed extra write or input modification: %+v", diff)
	}
	tcSide := CompatCase{ID: "side_test"}
	repSide := CompareOutcomes(
		tcSide,
		RunOutcome{Status: "completed", Turn1JSON: "1", Turn2JSON: "2", SideEffects: map[string]string{"globby-out.json": `{"ok":true}`}},
		RunOutcome{Status: "completed", Turn1JSON: "1", Turn2JSON: "2", SideEffects: diff},
	)
	if repSide.Passed {
		t.Fatal("CompareOutcomes passed despite unexpected extra file and modified input")
	}

	// 4. 66103091f47e: computeCrossTurnCacheInitCount distinguishes new Turn 2 subpaths from true reloads.
	initNewSub, readsNewSub := computeCrossTurnCacheInitCount(
		map[string]int{"zod/index.mjs": 4},
		map[string]int{"zod/index.mjs": 4, "zod/v3.mjs": 1},
	)
	if initNewSub != 1 || readsNewSub != 5 {
		t.Fatalf("new Turn 2 subpath misclassified as reload: init=%d reads=%d", initNewSub, readsNewSub)
	}
	initReload, _ := computeCrossTurnCacheInitCount(
		map[string]int{"zod/index.mjs": 1},
		map[string]int{"zod/index.mjs": 2},
	)
	if initReload != 2 {
		t.Fatalf("reloaded Turn 1 file not detected: init=%d", initReload)
	}

	// 5. 779e7be6b19d: permission-denied case must NOT pass on unrelated builtin failure, import failure, or build error.
	permCase := CompatCase{ID: "globby_14_permission_denied", ExpectPermissionDenied: true}
	oracleOK := RunOutcome{Status: "completed", Turn1JSON: `{"files":["secret.js"]}`}
	for _, bad := range []RunOutcome{
		{Status: "runtime_error", Error: `module "process" is unavailable in this window`},
		{Status: "runtime_error", Error: `IMPORT_STAGE_FAILED: EACCES: permission denied`},
		{Status: "build_error", Error: `permission denied during build`},
		{Status: "syntax_error", Error: `SyntaxError: permission denied`},
	} {
		rep := CompareOutcomes(permCase, oracleOK, bad)
		if rep.Passed {
			t.Fatalf("permission case falsely passed on %+v", bad)
		}
	}
	repGood := CompareOutcomes(permCase, oracleOK, RunOutcome{
		Status: "runtime_error",
		Error:  `EACCES: permission denied, scandir "."`,
	})
	if !repGood.Passed || repGood.Bucket != BucketNone {
		t.Fatalf("permission case failed on genuine EACCES: %+v", repGood)
	}
}
