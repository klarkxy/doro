package npmcompat

import "github.com/klarkxy/doro/internal/hostcap"

// FailureBucket strictly implements #429's 6 failure classification buckets.
type FailureBucket string

const (
	BucketNone           FailureBucket = ""
	BucketFetch          FailureBucket = "fetch"
	BucketResolve        FailureBucket = "resolve"
	BucketLink           FailureBucket = "link"
	BucketMissingBuiltin FailureBucket = "missing_builtin"
	BucketRuntime        FailureBucket = "runtime"
	BucketPermission     FailureBucket = "permission"
)

// CompatCase defines one reproducible differential test executed identically
// in reference Node.js (separate process or recorded golden) and in doro's
// persistent mode.Session.
type CompatCase struct {
	ID                     string
	FixtureID              string
	Category               string
	Packages               []string
	EntryMode              string // "cjs", "esm", or "dual"
	Description            string
	HostCaps               hostcap.HostCaps
	TrustMode              bool
	SetupFiles             map[string]string
	ExpectSideEffects      []string
	InitTrackPackage       string // primary package name whose max per-module source load count is verified == 1 across turns (cache reuse check alongside in-JS sameInstance assertions)
	Turn1Code              string
	Turn2Code              string
	ExpectPermissionDenied bool
}

// BaselineCases returns the canonical #429 compatibility matrix covering all
// required categories without patching any package source.
func BaselineCases() []CompatCase {
	return []CompatCase{
		{
			ID:               "cjs_ms_basic",
			FixtureID:        "cjs-small",
			Category:         "small-pure-cjs",
			Packages:         []string{"ms@2.1.3"},
			EntryMode:        "cjs",
			Description:      "Pure CJS ms() duration parsing, formatting, and cross-turn cache reuse",
			InitTrackPackage: "ms",
			Turn1Code: `
const ms = require("ms");
globalThis.__caseState = { mod: ms };
return {
  twoDays: ms("2 days"),
  oneHour: ms("1h"),
  longFmt: ms(60000, { long: true }),
  shortFmt: ms(10 * 60000),
};
`,
			Turn2Code: `
const ms2 = require("ms");
return {
  sameInstance: ms2 === globalThis.__caseState.mod,
  tenSec: ms2("10s"),
};
`,
		},
		{
			ID:               "cjs_picocolors_basic",
			FixtureID:        "cjs-small",
			Category:         "small-pure-cjs",
			Packages:         []string{"picocolors@1.1.1"},
			EntryMode:        "cjs",
			Description:      "Pure CJS picocolors ANSI formatting (exercises unguarded global process under default caps)",
			InitTrackPackage: "picocolors",
			Turn1Code: `
const pc = require("picocolors");
globalThis.__caseState = { mod: pc };
const colors = pc.createColors(true);
const plain = pc.createColors(false);
return {
  boldLen: colors.bold("doro").length,
  hasAnsi: colors.green("ok").includes("\x1b[32m"),
  plainExact: plain.red("err"),
};
`,
			Turn2Code: `
const pc2 = require("picocolors");
return {
  sameInstance: pc2 === globalThis.__caseState.mod,
  cyan: pc2.createColors(false).cyan("cached"),
};
`,
		},
		{
			ID:               "cjs_semver_ranges",
			FixtureID:        "cjs-small",
			Category:         "small-pure-cjs",
			Packages:         []string{"semver@7.8.6"},
			EntryMode:        "cjs",
			Description:      "Pure CJS semver range matching, maxSatisfying, coercion, and JSON require",
			InitTrackPackage: "semver",
			Turn1Code: `
const semver = require("semver");
globalThis.__caseState = { mod: semver };
return {
  satisfiesCaret: semver.satisfies("1.4.2", "^1.2.0"),
  rejectsPrerelease: semver.satisfies("1.5.0-alpha.1", "^1.2.0"),
  maxMatch: semver.maxSatisfying(["1.0.0", "1.3.2", "1.9.0", "2.0.0-alpha.1"], "^1.2.0"),
  coerced: semver.coerce("v42.6.7.9.3-alpha").version,
  sorted: semver.sort(["2.0.0", "1.0.0-alpha.1", "1.0.0", "1.2.3"]),
};
`,
			Turn2Code: `
const semver2 = require("semver");
return {
  sameInstance: semver2 === globalThis.__caseState.mod,
  gt: semver2.gt("2.1.0", "2.0.9"),
};
`,
		},
		{
			ID:               "cjs_ms_esm_import",
			FixtureID:        "cjs-small",
			Category:         "cjs-esm-interop",
			Packages:         []string{"ms@2.1.3"},
			EntryMode:        "esm",
			Description:      "Dynamic ESM import() of pure CJS package ms (default export interop)",
			InitTrackPackage: "ms",
			Turn1Code: `
const mod = await import("ms");
const ms = mod.default;
globalThis.__caseState = { mod };
return {
  halfDay: ms("12h"),
  formatted: ms(3600000, { long: true }),
};
`,
			Turn2Code: `
const mod2 = await import("ms");
return {
  sameModule: mod2 === globalThis.__caseState.mod,
  fiveMin: mod2.default("5m"),
};
`,
		},
		{
			ID:               "zod_v3_cjs",
			FixtureID:        "zod-v3",
			Category:         "dual-entry-schema",
			Packages:         []string{"zod@3.25.76"},
			EntryMode:        "cjs",
			Description:      "Dual-entry zod@3.25.76 loaded via CJS require() conditional export",
			InitTrackPackage: "zod",
			Turn1Code: `
const { z } = require("zod");
const schema = z.object({
  name: z.string().min(2),
  count: z.number().int().positive(),
  tags: z.array(z.string()).default([]),
});
globalThis.__caseState = { z, schema };
const ok = schema.safeParse({ name: "doro", count: 3 });
const bad = schema.safeParse({ name: "x", count: -1 });
return {
  okSuccess: ok.success,
  okData: ok.success ? ok.data : null,
  badSuccess: bad.success,
  badIssueCount: bad.success ? 0 : bad.error.issues.length,
};
`,
			Turn2Code: `
const { z: z2 } = require("zod");
const parsed = globalThis.__caseState.schema.parse({ name: "mode", count: 7, tags: ["npm"] });
return {
  sameInstance: z2 === globalThis.__caseState.z,
  parsed,
};
`,
		},
		{
			ID:               "zod_v3_esm",
			FixtureID:        "zod-v3",
			Category:         "dual-entry-schema",
			Packages:         []string{"zod@3.25.76"},
			EntryMode:        "esm",
			Description:      "Dual-entry zod@3.25.76 loaded via ESM import() + ./v3 subpath export",
			InitTrackPackage: "zod",
			Turn1Code: `
const { z } = await import("zod");
const { z: zv3 } = await import("zod/v3");
globalThis.__caseState = { z };
const s = z.object({ id: z.string(), score: z.number() });
return {
  parsed: s.parse({ id: "t1", score: 99 }),
  v3String: zv3.string().parse("compat"),
};
`,
			Turn2Code: `
const { z: z2 } = await import("zod");
return {
  sameInstance: z2 === globalThis.__caseState.z,
  boolVal: z2.boolean().parse(true),
};
`,
		},
		{
			ID:               "unified_remark_parse",
			FixtureID:        "unified-remark",
			Category:         "esm-markdown-ast",
			Packages:         []string{"unified@11.0.5", "remark-parse@11.0.0"},
			EntryMode:        "esm",
			Description:      "Pure-ESM unified + remark-parse Markdown AST (43 pkgs, vfile #imports, ESM->CJS extend)",
			InitTrackPackage: "unified",
			Turn1Code: `
const { unified } = await import("unified");
const { default: remarkParse } = await import("remark-parse");
const processor = unified().use(remarkParse);
globalThis.__caseState = { unified, processor };
const tree = processor.parse("# Doro\n\n- alpha\n- \x60code\x60\n\n[link](https://example.com)\n");
return {
  rootType: tree.type,
  childTypes: tree.children.map((c) => c.type),
  headingText: tree.children[0].children[0].value,
  listItems: tree.children[1].children.length,
};
`,
			Turn2Code: `
const { unified: u2 } = await import("unified");
const tree2 = globalThis.__caseState.processor.parse("## Second\n");
return {
  sameInstance: u2 === globalThis.__caseState.unified,
  depth: tree2.children[0].depth,
  text: tree2.children[0].children[0].value,
};
`,
		},
		{
			ID:          "globby_14_async_gitignore",
			FixtureID:   "globby-14",
			Category:    "mixed-esm-cjs-fs-async",
			Packages:    []string{"globby@14.1.0"},
			EntryMode:   "esm",
			Description: "Mixed ESM+CJS+fs+path+async globby@14.1.0 with .gitignore filtering and workspace file output",
			HostCaps:    hostcap.HostCaps{FS: hostcap.FSReadWrite, Env: true},
			TrustMode:   true,
			SetupFiles: map[string]string{
				".gitignore":   "node_modules/\nignored/\n*.tmp\n",
				"src/a.js":     "export const a = 1;\n",
				"src/sub/b.js": "export const b = 2;\n",
				"src/skip.tmp": "temporary\n",
				"ignored/c.js": "export const c = 3;\n",
			},
			ExpectSideEffects: []string{"globby-out.json"},
			InitTrackPackage:  "globby",
			Turn1Code: `
const { globby, globbySync } = await import("globby");
const fsp = await import("node:fs/promises");
globalThis.__caseState = { globby };
const asyncFiles = (await globby(["**/*.js", "**/*.tmp"], { gitignore: true })).sort();
const syncFiles = globbySync(["**/*.js"], { gitignore: true }).sort();
const summary = { asyncFiles, syncFiles };
await fsp.writeFile("globby-out.json", JSON.stringify(summary) + "\n", "utf8");
return summary;
`,
			Turn2Code: `
const { globby: g2 } = await import("globby");
const again = (await g2(["src/*.js"], { gitignore: true })).sort();
return {
  sameInstance: g2 === globalThis.__caseState.globby,
  again,
};
`,
		},
		{
			ID:          "globby_14_permission_denied",
			FixtureID:   "globby-14",
			Category:    "permission-boundary",
			Packages:    []string{"globby@14.1.0"},
			EntryMode:   "esm",
			Description: "globby@14.1.0 under HostCaps=none must fail without reading host files",
			HostCaps:    hostcap.HostCaps{},
			SetupFiles: map[string]string{
				"secret.js": "export const secret = 'do-not-read';\n",
			},
			InitTrackPackage:       "globby",
			ExpectPermissionDenied: true,
			Turn1Code: `
let globby;
try {
  ({ globby } = await import("globby"));
} catch (err) {
  throw new Error("IMPORT_STAGE_FAILED: " + String(err && err.message || err));
}
const files = (await globby(["**/*.js"])).sort();
return { files };
`,
			Turn2Code: `
return { ok: true };
`,
		},
		{
			ID:               "csv_parse_sync",
			FixtureID:        "csv-parse",
			Category:         "dual-sync-and-stream",
			Packages:         []string{"csv-parse@7.0.3"},
			EntryMode:        "dual",
			Description:      "csv-parse/sync CJS subpath import with columns, quotes, and global Buffer",
			InitTrackPackage: "csv-parse",
			Turn1Code: `
const { parse } = require("csv-parse/sync");
globalThis.__caseState = { parse };
const rows = parse('name,count,note\n"alpha",1,"hello, world"\n"beta",2,"ok"\n', {
  columns: true,
  cast: true,
});
return { count: rows.length, rows };
`,
			Turn2Code: `
const { parse: p2 } = require("csv-parse/sync");
const rows2 = p2("k,v\nx,10\n", { columns: true, cast: true });
return {
  sameInstance: p2 === globalThis.__caseState.parse,
  rows2,
};
`,
		},
		{
			ID:               "csv_parse_stream",
			FixtureID:        "csv-parse",
			Category:         "dual-sync-and-stream",
			Packages:         []string{"csv-parse@7.0.3"},
			EntryMode:        "esm",
			Description:      "csv-parse streaming Transform parser fed across multiple async chunks",
			InitTrackPackage: "csv-parse",
			Turn1Code: `
const { parse } = await import("csv-parse");
globalThis.__caseState = { parse };
const rows = await new Promise((resolve, reject) => {
  const out = [];
  const parser = parse({ columns: true, cast: true });
  parser.on("readable", () => {
    let rec;
    while ((rec = parser.read()) !== null) out.push(rec);
  });
  parser.on("error", reject);
  parser.on("end", () => resolve(out));
  parser.write("id,val\n1,");
  parser.write("100\n2,200\n");
  parser.end();
});
return { count: rows.length, rows };
`,
			Turn2Code: `
const { parse: p2 } = await import("csv-parse");
return { sameInstance: p2 === globalThis.__caseState.parse };
`,
		},
		{
			ID:               "yaml_and_diff_roundtrip",
			FixtureID:        "data-dev",
			Category:         "dual-data-and-diff",
			Packages:         []string{"yaml@2.9.1", "diff@10.0.1"},
			EntryMode:        "dual",
			Description:      "yaml@2.9.1 (CJS node export) + diff@10.0.1 (CJS require export) roundtrip",
			InitTrackPackage: "yaml",
			Turn1Code: `
const YAML = require("yaml");
const Diff = require("diff");
globalThis.__caseState = { YAML, Diff };
const doc = YAML.parse("service: doro\nports:\n  - 8080\n  - 8443\n");
const before = "line1\nline2\nline3\n";
const after = "line1\nline2-edited\nline3\n";
const patch = Diff.createPatch("demo.txt", before, after, "old", "new");
const applied = Diff.applyPatch(before, patch);
return {
  service: doc.service,
  ports: doc.ports,
  appliedMatches: applied === after,
  hasHunk: patch.includes("@@ -1,3 +1,3 @@"),
};
`,
			Turn2Code: `
const YAML2 = require("yaml");
const Diff2 = require("diff");
return {
  sameYaml: YAML2 === globalThis.__caseState.YAML,
  sameDiff: Diff2 === globalThis.__caseState.Diff,
  dumped: YAML2.stringify({ ok: true }).trim(),
};
`,
		},
	}
}
