package catalog

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

// DefaultDiscoverySummaryBytes is the default byte budget for the unified
// first-turn capability card shared across CLI, TUI, GUI, ACP, and MCP (#439).
const DefaultDiscoverySummaryBytes = 1536

// InstalledPackage describes an installed npm package visible to the window.
// Only structured metadata (never untrusted README prose) is accepted.
type InstalledPackage struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Format  string `json:"format,omitempty"` // "esm", "cjs", or "dual"
}

// DiscoveryOptions configures BuildDiscoverySnapshot.
type DiscoveryOptions struct {
	InstalledPackages  []InstalledPackage
	Redact             func(string) string
	SummaryBytes       int
	HasSessionControls *bool
	HasOtherCaps       bool
	DynamicWorkDir     bool
}

// CompletionKind classifies a TUI/GUI completion item produced from a
// DiscoverySnapshot.
type CompletionKind string

const (
	CompletionNodeBuiltin CompletionKind = "node_builtin"
	CompletionHelper      CompletionKind = "helper"
	CompletionHostAPI     CompletionKind = "host_api"
	CompletionSession     CompletionKind = "session"
	CompletionNPMPackage  CompletionKind = "npm_package"
	CompletionModule      CompletionKind = "module"
	CompletionMCP         CompletionKind = "mcp"
)

// CompletionCandidate is a single deterministic completion entry strictly
// backed by currently mounted capabilities.
type CompletionCandidate struct {
	Label  string         `json:"label"`
	Kind   CompletionKind `json:"kind"`
	Detail string         `json:"detail,omitempty"`
}

// DiscoverySnapshot is the single-source, deterministic projection of a live
// window's mounted capabilities used to render both the prefix-cache-stable
// first-turn capability card and TUI/GUI completion candidates (#439).
//
// Invariants:
//   - Never contains user variables, _n results, turn counts, or timestamps.
//   - Never embeds raw untrusted package READMEs or downstream MCP prose.
//   - Never advertises unauthorized or secret-tainted capabilities.
type DiscoverySnapshot struct {
	Caps              hostcap.HostCaps
	HasBoundaryMeta   bool
	WorkDirs          []string
	ConfineWorkDir    bool
	DynamicWorkDir    bool
	HasOtherCaps      bool
	RunMode           bool
	SummaryBytes      int
	NativeModules     []string
	LocalPackages     []string
	NodeBuiltins      []string
	Helpers           []string
	InstalledPackages []InstalledPackage
	VisibleCaps       []mode.Capability
	HasSessionDiff    bool
	HasSessionUndo    bool
	Partial           bool
}

// BuildDiscoverySnapshot projects a deterministic, redacted DiscoverySnapshot
// from live registry capabilities, compiled HostCaps boundary metadata, and
// optional installed npm package records.
func BuildDiscoverySnapshot(reg mode.ModuleRegistry, opts DiscoveryOptions) *DiscoverySnapshot {
	budget := opts.SummaryBytes
	if budget <= 0 {
		budget = DefaultDiscoverySummaryBytes
	}
	if budget < MinSummaryBytes {
		budget = MinSummaryBytes
	}
	if budget > MaxSummaryBytes {
		budget = MaxSummaryBytes
	}

	snap := &DiscoverySnapshot{
		SummaryBytes:   budget,
		DynamicWorkDir: opts.DynamicWorkDir,
		HasOtherCaps:   opts.HasOtherCaps,
	}

	// 1. Collect & filter live public capabilities through the secret redactor.
	rawItems := mode.Capabilities(reg)
	visible := make([]mode.Capability, 0, len(rawItems))
	nativeSet := make(map[string]bool)
	pkgSet := make(map[string]bool)
	for _, c := range rawItems {
		if isReservedInternalModule(c.Module) || isReservedInternalModule(c.Name) {
			continue
		}
		if opts.Redact != nil {
			if opts.Redact(c.ID) != c.ID || opts.Redact(c.Source) != c.Source ||
				(c.Source != "module" && opts.Redact(c.Status) != c.Status) ||
				opts.Redact(c.Name) != c.Name || opts.Redact(c.Module) != c.Module {
				snap.Partial = true
				continue
			}
			if c.FormatSummary != nil {
				c.Summary, _ = c.FormatSummary(opts.Redact)
				c.FormatSummary = nil
			}
			c.Summary = opts.Redact(c.Summary)
			if c.FormatDetail != nil {
				c.Detail = c.FormatDetail(opts.Redact)
				c.FormatDetail = nil
			}
			c.Detail = opts.Redact(c.Detail)
			if len(c.Keywords) > 0 {
				kw := make([]string, len(c.Keywords))
				for i, k := range c.Keywords {
					kw[i] = opts.Redact(k)
				}
				c.Keywords = kw
			}
		}
		visible = append(visible, c)
		if !c.FitsWindowLimits() || !mountIdentifier.MatchString(c.Module) {
			continue
		}
		switch c.Source {
		case "module":
			nativeSet[c.Module] = true
		case "package":
			pkgSet[c.Module] = true
		}
	}
	slices.SortFunc(visible, func(a, b mode.Capability) int {
		if n := cmp.Compare(b.Priority, a.Priority); n != 0 {
			return n
		}
		return cmp.Compare(a.ID, b.ID)
	})
	snap.VisibleCaps = visible

	for mod := range nativeSet {
		snap.NativeModules = append(snap.NativeModules, mod)
	}
	slices.Sort(snap.NativeModules)

	for pkg := range pkgSet {
		snap.LocalPackages = append(snap.LocalPackages, pkg)
	}
	slices.Sort(snap.LocalPackages)

	// 2. Extract compiled HostCaps boundary metadata when present, intersecting
	//    it against actual publicly visible mounts unless reg is a metadata-only
	//    prompt descriptor (direct HostCapBoundary with no mounted core host APIs).
	_, directBoundary := reg.(interface {
		HostCapBoundary() hostcap.BoundaryMetadata
	})
	hasMountedCoreHost := nativeSet["fs"] || pkgSet["fs"] || nativeSet["node:fs"] || nativeSet["node:fs/promises"] ||
		nativeSet["workspace"] || nativeSet["exec"] || pkgSet["$"] ||
		pkgSet["doro"] || nativeSet["doro/grep"] || nativeSet["doro/edit"] ||
		pkgSet["path"] || nativeSet["process"] || pkgSet["process"] || nativeSet["session"]
	metadataOnly := directBoundary && !hasMountedCoreHost

	if meta, ok := hostcap.BoundaryMetadataForRegistry(reg); ok {
		snap.HasBoundaryMeta = true
		snap.Caps = meta.Caps.Normalize()
		snap.ConfineWorkDir = meta.ConfineWorkDir
		snap.RunMode = meta.RunMode
		if !metadataOnly {
			// Compiled boundary acts as an upper bound; a narrowing wrapper that
			// hides mounted FS/exec/process modules must not advertise them.
			fsMounted := nativeSet["fs"] || pkgSet["fs"] || nativeSet["node:fs"] || nativeSet["node:fs/promises"]
			if !fsMounted {
				snap.Caps.FS = hostcap.FSNone
			}
			execMounted := nativeSet["exec"] || pkgSet["$"]
			if !execMounted {
				snap.Caps.Exec = false
			}
		}
		for _, wd := range meta.WorkDirs {
			clean := sanitizeWorkDir(wd)
			if clean == "" {
				continue
			}
			if opts.Redact != nil && opts.Redact(clean) != clean {
				snap.Partial = true
				continue
			}
			if !slices.Contains(snap.WorkDirs, clean) {
				snap.WorkDirs = append(snap.WorkDirs, clean)
			}
		}
	} else {
		// Conservative fallback when a caller constructs a raw StaticRegistry
		// without hostcap.Build: infer ONLY from explicitly mounted modules.
		snap.Caps = inferCapsFromVisible(visible, nativeSet, pkgSet)
	}

	// 3. Derive mounted standard Node built-ins strictly from active capabilities
	//    intersected with actually mounted modules (except metadata-only descriptors).
	builtinSet := make(map[string]bool)
	for _, mod := range snap.NativeModules {
		if strings.HasPrefix(mod, "node:") && isSafeDiscoveryToken(mod) {
			builtinSet[mod] = true
		}
	}
	fsMounted := nativeSet["fs"] || pkgSet["fs"] || nativeSet["node:fs"] || nativeSet["node:fs/promises"]
	hasNodeFS := metadataOnly && snap.Caps.HasFS()
	if !hasNodeFS && snap.Caps.HasFS() && fsMounted {
		hasNodeFS = nativeSet["node:fs/promises"] ||
			hasLoadableSource(reg, "/node_modules/fs/promises.js") ||
			hasDirectBuiltinSource(reg, "fs/promises")
	}
	if hasNodeFS {
		builtinSet["node:fs/promises"] = true
	}
	if (metadataOnly && snap.Caps.HasFS()) || nativeSet["node:path"] || pkgSet["path"] || nativeSet["path"] {
		builtinSet["node:path"] = true
	}
	if (metadataOnly && snap.Caps.HasFS()) || hasNodeFS || nativeSet["node:buffer"] || pkgSet["buffer"] || nativeSet["buffer"] || pkgSet["path"] {
		builtinSet["node:buffer"] = true
	}
	if (metadataOnly && (snap.Caps.HasProcess(snap.RunMode) || snap.Caps.HasFS())) ||
		nativeSet["node:process"] || nativeSet["process"] || pkgSet["process"] {
		builtinSet["node:process"] = true
	}
	for _, stdName := range []string{"assert", "child_process", "events", "os", "stream", "string_decoder", "timers", "tty", "url", "util"} {
		if pkgSet[stdName] || nativeSet[stdName] || nativeSet["node:"+stdName] {
			if stdName == "child_process" && snap.HasBoundaryMeta && !snap.Caps.Exec {
				continue
			}
			builtinSet["node:"+stdName] = true
		}
	}
	for b := range builtinSet {
		snap.NodeBuiltins = append(snap.NodeBuiltins, b)
	}
	slices.Sort(snap.NodeBuiltins)

	// 4. Derive authorized doro/* helpers strictly from mounted capabilities
	//    intersected with actually mounted doro/* entries. Note that
	//    /node_modules/doro/package.json exports only "./grep" and "./edit"
	//    (no "." root export), so verify LoadSource on the live registry
	//    alongside FS visibility (a narrowing wrapper hides fsMounted and
	//    refuses LoadSource).
	helperSet := make(map[string]bool)
	hasDoroGrep := (metadataOnly && snap.Caps.HasFS()) ||
		(snap.Caps.HasFS() && fsMounted && (nativeSet["doro/grep"] || hasLoadableSource(reg, "/node_modules/doro/grep.js"))) ||
		(!snap.HasBoundaryMeta && (nativeSet["doro/grep"] || hasLoadableSource(reg, "/node_modules/doro/grep.js")))
	hasDoroEdit := (metadataOnly && snap.Caps.HasFSWrite()) ||
		(snap.Caps.HasFSWrite() && fsMounted && (nativeSet["doro/edit"] || hasLoadableSource(reg, "/node_modules/doro/edit.js"))) ||
		(!snap.HasBoundaryMeta && (nativeSet["doro/edit"] || hasLoadableSource(reg, "/node_modules/doro/edit.js")))
	if hasDoroGrep {
		helperSet["doro/grep"] = true
	}
	if hasDoroEdit {
		helperSet["doro/edit"] = true
	}
	for h := range helperSet {
		snap.Helpers = append(snap.Helpers, h)
	}
	slices.Sort(snap.Helpers)

	// 5. Session diff/undo controls (gated by FS capability and actual session
	//    mount unless explicitly overridden or metadata-only descriptor).
	sessionEnabled := nativeSet["session"] || (metadataOnly && snap.Caps.HasFS())
	if opts.HasSessionControls != nil {
		sessionEnabled = *opts.HasSessionControls
	}
	if sessionEnabled {
		snap.HasSessionDiff = snap.Caps.HasFS() || nativeSet["session"]
		snap.HasSessionUndo = snap.Caps.HasFSWrite()
	}

	// 6. Sanitize, deduplicate, and sort installed npm packages; drop any
	//    invalid or secret-tainted entries.
	seenNPM := make(map[string]InstalledPackage)
	for _, p := range opts.InstalledPackages {
		name := strings.TrimSpace(p.Name)
		ver := strings.TrimSpace(p.Version)
		format := strings.ToLower(strings.TrimSpace(p.Format))
		if !isSafeNPMPackageName(name) {
			snap.Partial = true
			continue
		}
		if ver != "" && !isSafeVersionToken(ver) {
			snap.Partial = true
			continue
		}
		if format != "" && format != "esm" && format != "cjs" && format != "dual" {
			format = ""
		}
		if opts.Redact != nil {
			if opts.Redact(name) != name ||
				(ver != "" && opts.Redact(ver) != ver) ||
				(format != "" && opts.Redact(format) != format) {
				snap.Partial = true
				continue
			}
		}
		clean := InstalledPackage{Name: name, Version: ver, Format: format}
		key := name + "@" + ver
		seenNPM[key] = clean
	}
	for _, p := range seenNPM {
		snap.InstalledPackages = append(snap.InstalledPackages, p)
	}
	slices.SortFunc(snap.InstalledPackages, func(a, b InstalledPackage) int {
		if n := cmp.Compare(a.Name, b.Name); n != 0 {
			return n
		}
		return cmp.Compare(a.Version, b.Version)
	})

	if !snap.HasOtherCaps && len(snap.extraTaskIndexCapabilities()) > 0 {
		snap.HasOtherCaps = true
	}

	return snap
}

func isReservedInternalModule(name string) bool {
	return hostcap.IsReservedInternalModule(name) || strings.HasPrefix(name, "doro/internal/")
}

func hasLoadableSource(reg mode.ModuleRegistry, virtualPath string) bool {
	if reg == nil {
		return false
	}
	_, err := reg.LoadSource(virtualPath)
	return err == nil
}

func hasDirectBuiltinSource(reg mode.ModuleRegistry, bareName string) bool {
	if reg == nil {
		return false
	}
	type builtinLookup interface {
		LookupBuiltinSource(bareName string) ([]byte, bool)
	}
	if bl, ok := reg.(builtinLookup); ok {
		_, found := bl.LookupBuiltinSource(bareName)
		return found
	}
	return false
}

func inferCapsFromVisible(visible []mode.Capability, nativeSet, pkgSet map[string]bool) hostcap.HostCaps {
	var caps hostcap.HostCaps
	if nativeSet["exec"] || pkgSet["$"] {
		caps.Exec = true
		caps.Env = true
	}
	// Do NOT infer host env access merely from a JS "process" package (such as
	// standalone nodestdlib.Build(Options{}) where process.env is an empty
	// in-memory map). Only infer Env when a native "process" module explicitly
	// advertises host env operations or when exec is mounted.
	if nativeSet["process"] || nativeSet["node:process"] {
		for _, c := range visible {
			if (c.Module == "process" || c.Module == "node:process") && c.Name == "env" {
				caps.Env = true
				break
			}
		}
	}
	if nativeSet["fs"] || nativeSet["node:fs"] || nativeSet["node:fs/promises"] {
		caps.FS = hostcap.FSRead
		for _, c := range visible {
			if c.Module != "fs" && c.Module != "node:fs" && c.Module != "node:fs/promises" {
				continue
			}
			switch c.Name {
			case "write", "writeFile", "appendFile", "edit", "remove", "rm", "unlink", "mkdir", "rename", "copyFile":
				caps.FS = hostcap.FSReadWrite
			}
		}
	}
	return caps.Normalize()
}

// RenderCapabilityCard renders a deterministic, prefix-cache-stable, compact
// first-turn capability summary strictly bounded by s.SummaryBytes.
func (s *DiscoverySnapshot) RenderCapabilityCard() string {
	if s == nil {
		return ""
	}
	budget := s.SummaryBytes
	if budget <= 0 {
		budget = DefaultDiscoverySummaryBytes
	}

	const header = "Window runtime (persistent JS, top-level await, ESM `await import(...)` & CJS `require(...)`):"
	const footer = "- More APIs / options: `help(name)` or `help.search(query)`."

	if budget < len(searchCall) {
		return ""
	}
	if budget < len(header)+len(footer)+32 {
		return renderMinimalCard(s, budget)
	}

	profileLine := s.renderProfileLine()
	coreLines := []string{header, profileLine}
	if line := s.renderFSLine(); line != "" {
		coreLines = append(coreLines, line)
	}
	if line := s.renderHelpersLine(); line != "" {
		coreLines = append(coreLines, line)
	}
	if line := s.renderExecLine(); line != "" {
		coreLines = append(coreLines, line)
	}
	if line := s.renderEnvOnlyLine(); line != "" {
		coreLines = append(coreLines, line)
	}

	// Add optional installed npm packages and MCP/local task index within
	// remaining budget before final clamp.
	extraCaps := s.extraTaskIndexCapabilities()
	build := func(npmMax int, taskBudget int) string {
		lines := slices.Clone(coreLines)
		if npmLine := s.renderInstalledNPMLine(npmMax); npmLine != "" {
			lines = append(lines, npmLine)
		}
		if len(extraCaps) > 0 && taskBudget >= len(searchCall) {
			if idx := summarize(extraCaps, taskBudget); idx != "" {
				lines = append(lines, "- "+idx)
			}
		}
		lines = append(lines, footer)
		return strings.Join(lines, "\n")
	}

	// 1. Try generous allocation first.
	usedBase := len(strings.Join(coreLines, "\n")) + 1 + len(footer)
	remaining := budget - usedBase
	if remaining > 0 {
		npmBudget := remaining
		taskBudget := 0
		if len(extraCaps) > 0 {
			if len(s.InstalledPackages) > 0 {
				npmBudget = max(48, remaining/3)
				taskBudget = remaining - npmBudget - 3
			} else {
				npmBudget = 0
				taskBudget = remaining - 3
			}
		}
		if candidate := build(npmBudget, taskBudget); len(candidate) <= budget {
			return candidate
		}
		// 2. Retry with tightened taskBudget while preserving core + npm.
		npmLine := s.renderInstalledNPMLine(max(0, remaining/2))
		npmUsed := 0
		if npmLine != "" {
			npmUsed = len(npmLine) + 1
		}
		tightTask := remaining - npmUsed - 3
		if tightTask >= len(searchCall) {
			if candidate := build(max(0, remaining/2), tightTask); len(candidate) <= budget {
				return candidate
			}
		}
		// 3. Drop task index prose if budget is very small, keep npm list.
		if candidate := build(max(0, remaining-2), 0); len(candidate) <= budget {
			return candidate
		}
	}

	// 4. Compact core lines (trim verbose method descriptions) to stay within budget.
	compact := s.renderCompactCard(budget)
	if len(compact) <= budget {
		return compact
	}
	return renderMinimalCard(s, budget)
}

func (s *DiscoverySnapshot) renderProfileLine() string {
	profile := s.Caps.String()
	if s.Caps.IsEmpty() {
		extra := ""
		if len(s.NodeBuiltins) > 0 {
			extra = " Pure built-ins: " + formatInlineCodeList(s.NodeBuiltins) + "."
		}
		return fmt.Sprintf("- Host profile [none]: pure JS runtime; no host filesystem, subprocess, or environment access is mounted.%s", extra)
	}

	var notes []string
	if s.Caps.HasFS() {
		if s.DynamicWorkDir {
			if s.ConfineWorkDir {
				notes = append(notes, "FS confined to each session's working directory with PathGuard")
			} else {
				notes = append(notes, "FS anchored to each session's working directory (unconfined; PathGuard sensitive-path checks active)")
			}
		} else if s.ConfineWorkDir {
			if len(s.WorkDirs) > 0 {
				notes = append(notes, fmt.Sprintf("FS confined to workspace %s with PathGuard", formatWorkDirs(s.WorkDirs)))
			} else {
				notes = append(notes, "FS confined to workspace with PathGuard")
			}
		} else {
			if len(s.WorkDirs) > 0 {
				notes = append(notes, fmt.Sprintf("FS workspace %s (unconfined; PathGuard sensitive-path checks active)", formatWorkDirs(s.WorkDirs)))
			} else {
				notes = append(notes, "FS unconfined; PathGuard sensitive-path checks active")
			}
		}
	}
	if s.Caps.Exec {
		notes = append(notes, "exec subprocesses are NOT OS-sandboxed")
	}
	if len(notes) == 0 {
		return fmt.Sprintf("- Host profile [%s]:", profile)
	}
	return fmt.Sprintf("- Host profile [%s] (%s):", profile, strings.Join(notes, "; "))
}

func (s *DiscoverySnapshot) renderFSLine() string {
	if !s.Caps.HasFS() {
		return ""
	}
	hasNodeFS := slices.Contains(s.NodeBuiltins, "node:fs/promises")
	var extraBuiltins []string
	if slices.Contains(s.NodeBuiltins, "node:path") {
		extraBuiltins = append(extraBuiltins, "`node:path`")
	}
	if slices.Contains(s.NodeBuiltins, "node:buffer") {
		extraBuiltins = append(extraBuiltins, "`node:buffer`")
	}
	if slices.Contains(s.NodeBuiltins, "node:process") {
		if s.Caps.Env {
			extraBuiltins = append(extraBuiltins, "`node:process` (`cwd`, `chdir`, `env`)")
		} else {
			extraBuiltins = append(extraBuiltins, "`node:process` (`cwd`, `chdir`)")
		}
	}
	extras := ""
	if len(extraBuiltins) > 0 {
		extras = " + " + strings.Join(extraBuiltins, ", ")
	}
	var apiDesc string
	if s.Caps.HasFSWrite() {
		if hasNodeFS {
			apiDesc = "`import fs from \"node:fs/promises\"` (`readFile`, `writeFile`, `appendFile`, `readdir`, `stat`, `lstat`, `rm`, `mkdir`, `rename`, `copyFile`, `glob`)"
		} else {
			apiDesc = "`fs` (`read`, `write`, `edit`, `list`, `grep`, `glob`, `stat`, `remove`, `diff`)"
		}
		return "  - FS: " + apiDesc + extras + ". Writes are atomic and tracked for diff/undo."
	}
	if hasNodeFS {
		apiDesc = "`import fs from \"node:fs/promises\"` (`readFile`, `readdir`, `stat`, `lstat`, `realpath`, `glob`)"
	} else {
		apiDesc = "`fs` (`read`, `list`, `grep`, `glob`, `stat`, `diff`)"
	}
	if s.Caps.Exec {
		extra := ""
		if s.HasOtherCaps {
			extra = " Other mounted modules/MCP tools below may also have side effects."
		}
		return "  - FS (inspection-only): " + apiDesc + extras + ". No FS write access (exec subprocesses are NOT OS-sandboxed)." + extra
	}
	if s.HasOtherCaps {
		return "  - FS (inspection-only): " + apiDesc + extras + ". Other mounted modules/MCP tools below may have side effects."
	}
	return "  - FS (read-only): " + apiDesc + extras + ". No write or exec access."
}

func (s *DiscoverySnapshot) renderHelpersLine() string {
	var parts []string
	if slices.Contains(s.Helpers, "doro/edit") {
		parts = append(parts, "`doro/edit` (`edit` atomic hunk patch, BOM/CRLF-safe)")
	}
	if slices.Contains(s.Helpers, "doro/grep") {
		parts = append(parts, "`doro/grep` (`grep` .gitignore-aware streaming search)")
	}
	if s.HasSessionDiff {
		parts = append(parts, "`session.diff(path?)`")
	}
	if s.HasSessionUndo {
		parts = append(parts, "`session.undo(path?)`")
	}
	if len(parts) == 0 {
		return ""
	}
	return "  - Helpers: " + strings.Join(parts, ", ") + "."
}

func (s *DiscoverySnapshot) renderExecLine() string {
	if !s.Caps.Exec {
		return ""
	}
	return "  - Exec: `exec.run(cmd, args?, opts?)`, `exec.start(...)` (`logs`/`waitReady`/`stop`), ``$`cmd arg` `` (no shell; `.env`/`.secretEnv`/`.nothrow()`)."
}

func (s *DiscoverySnapshot) renderEnvOnlyLine() string {
	if s.Caps.HasFS() || s.Caps.Exec {
		return ""
	}
	if !s.Caps.Env && !s.RunMode {
		return ""
	}
	if s.Caps.Env {
		return "  - Process: `node:process` / `process` (`env`, `cwd`, `platform`, `argv`)."
	}
	return "  - Process: `node:process` / `process` (`cwd`, `platform`, `argv`; no `env`)."
}

func (s *DiscoverySnapshot) renderInstalledNPMLine(maxBytes int) string {
	if len(s.InstalledPackages) == 0 || maxBytes < 36 {
		return ""
	}
	const prefix = "- Installed npm packages: "
	const suffix = " (`require.available()` for full list)."
	formatPkg := func(p InstalledPackage) string {
		if p.Version != "" {
			return "`" + p.Name + "@" + p.Version + "`"
		}
		return "`" + p.Name + "`"
	}

	var shown []string
	room := maxBytes - len(prefix) - len(suffix)
	omitted := 0
	for i, p := range s.InstalledPackages {
		tok := formatPkg(p)
		sep := 0
		if len(shown) > 0 {
			sep = 2 // ", "
		}
		// Reserve space for ", +N more" if subsequent items remain.
		tailReserve := 0
		if i < len(s.InstalledPackages)-1 {
			tailReserve = len(fmt.Sprintf(", +%d more", len(s.InstalledPackages)-i-1))
		}
		if len(tok)+sep+tailReserve > room {
			omitted = len(s.InstalledPackages) - i
			break
		}
		shown = append(shown, tok)
		room -= len(tok) + sep
	}
	if len(shown) == 0 {
		line := fmt.Sprintf("%s%d installed (`require.available()`).", prefix, len(s.InstalledPackages))
		if len(line) <= maxBytes {
			return line
		}
		return ""
	}
	body := strings.Join(shown, ", ")
	if omitted > 0 {
		body += fmt.Sprintf(", +%d more", omitted)
	}
	return prefix + body + suffix
}

// extraTaskIndexCapabilities filters VisibleCaps to downstream MCP servers,
// CLI tools, and custom local modules/packages not already covered by the
// core host capability card.
func (s *DiscoverySnapshot) extraTaskIndexCapabilities() []mode.Capability {
	var out []mode.Capability
	for _, c := range s.VisibleCaps {
		switch c.Source {
		case "mcp", "cli":
			out = append(out, c)
		case "module", "package":
			if !isCoreHostModule(c.Module) {
				out = append(out, c)
			}
		}
	}
	return out
}

func isCoreHostModule(mod string) bool {
	switch mod {
	case "fs", "workspace", "exec", "$", "process", "session",
		"doro", "doro/edit", "doro/grep",
		"assert", "buffer", "child_process", "events", "fs/promises",
		"os", "path", "stream", "string_decoder", "timers", "tty", "url", "util",
		"node:assert", "node:buffer", "node:child_process", "node:events",
		"node:fs", "node:fs/promises", "node:os", "node:path", "node:process",
		"node:stream", "node:string_decoder", "node:timers", "node:tty",
		"node:url", "node:util":
		return true
	}
	return false
}

func (s *DiscoverySnapshot) renderCompactCard(budget int) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("Host profile [%s]", s.Caps.String()))
	if s.Caps.HasFS() {
		var fsItems []string
		fsMode := "ro"
		if s.Caps.HasFSWrite() {
			fsMode = "rw"
		}
		if slices.Contains(s.NodeBuiltins, "node:fs/promises") {
			fsItems = append(fsItems, "node:fs/promises ("+fsMode+")")
		} else {
			fsItems = append(fsItems, "fs ("+fsMode+")")
		}
		if slices.Contains(s.Helpers, "doro/edit") {
			fsItems = append(fsItems, "doro/edit")
		}
		if slices.Contains(s.Helpers, "doro/grep") {
			fsItems = append(fsItems, "doro/grep")
		}
		switch {
		case s.HasSessionDiff && s.HasSessionUndo:
			fsItems = append(fsItems, "session.diff/undo")
		case s.HasSessionDiff:
			fsItems = append(fsItems, "session.diff")
		case s.HasSessionUndo:
			fsItems = append(fsItems, "session.undo")
		}
		parts = append(parts, "FS: "+strings.Join(fsItems, ", "))
	}
	if s.Caps.Exec {
		parts = append(parts, "Exec: exec, $ (not OS-sandboxed)")
	}
	if len(s.InstalledPackages) > 0 {
		names := make([]string, 0, min(4, len(s.InstalledPackages)))
		for i := 0; i < len(s.InstalledPackages) && i < 4; i++ {
			names = append(names, s.InstalledPackages[i].Name)
		}
		suffix := ""
		if len(s.InstalledPackages) > 4 {
			suffix = fmt.Sprintf("+%d", len(s.InstalledPackages)-4)
		}
		parts = append(parts, "npm: "+strings.Join(names, ",")+suffix)
	}
	tail := ". " + searchCall
	for n := len(parts); n >= 1; n-- {
		body := strings.Join(parts[:n], "; ")
		if len(body)+len(tail) <= budget {
			return body + tail
		}
	}
	return renderMinimalCard(s, budget)
}

func renderMinimalCard(s *DiscoverySnapshot, budget int) string {
	tail := " " + searchCall
	if budget <= len(searchCall) {
		return truncateUTF8Bytes(searchCall, budget)
	}
	prefix := fmt.Sprintf("Profile [%s].", s.Caps.String())
	if len(prefix)+len(tail) <= budget {
		return prefix + tail
	}
	room := budget - len(tail) - len("…")
	if room <= 0 {
		return searchCall
	}
	return truncateUTF8Bytes(prefix, room) + "…" + tail
}

// CompletionCandidates returns a deterministic, deduplicated completion feed
// for TUI and Desktop frontends strictly matching currently mounted
// capabilities (zero unauthorized modules or tainted names).
func (s *DiscoverySnapshot) CompletionCandidates() []CompletionCandidate {
	if s == nil {
		return nil
	}
	seen := make(map[string]CompletionCandidate)
	add := func(label string, kind CompletionKind, detail string) {
		if label == "" {
			return
		}
		if _, exists := seen[label]; !exists {
			seen[label] = CompletionCandidate{Label: label, Kind: kind, Detail: detail}
		}
	}

	// Always-available window discovery helpers.
	add("help", CompletionHostAPI, "Inspect mounted modules and APIs")
	add("help.search", CompletionHostAPI, "Search operations by task")
	add("require.available", CompletionHostAPI, "List loadable module names")

	// Mounted standard Node built-ins.
	for _, b := range s.NodeBuiltins {
		detail := "Node built-in"
		if b == "node:fs/promises" && !s.Caps.HasFSWrite() && s.Caps.HasFS() {
			detail = "Node FS promises (read-only)"
		} else if b == "node:fs/promises" && s.Caps.HasFSWrite() {
			detail = "Node FS promises (read/write)"
		}
		add(b, CompletionNodeBuiltin, detail)
	}

	// Authorized doro/* helpers.
	for _, h := range s.Helpers {
		switch h {
		case "doro/edit":
			add(h, CompletionHelper, "Atomic multi-hunk file edit")
		case "doro/grep":
			add(h, CompletionHelper, "Streaming .gitignore-aware grep")
		default:
			add(h, CompletionHelper, "doro helper module")
		}
	}

	// Session controls.
	if s.HasSessionDiff {
		add("session.diff", CompletionSession, "Inspect tracked task file diffs")
	}
	if s.HasSessionUndo {
		add("session.undo", CompletionSession, "Undo tracked task file edits")
	}

	// Exec controls (strictly gated by Caps.Exec).
	if s.Caps.Exec {
		add("exec", CompletionHostAPI, "Subprocess execution module")
		add("exec.run", CompletionHostAPI, "Run command without shell")
		add("exec.start", CompletionHostAPI, "Start managed background process")
		add("$", CompletionHostAPI, "Tagged template command runner")
	}

	// Process global (strictly gated).
	if s.Caps.HasProcess(s.RunMode) || s.Caps.HasFS() {
		add("process", CompletionHostAPI, "Process CWD and environment")
	}

	// Installed npm packages.
	for _, p := range s.InstalledPackages {
		detail := "npm package"
		if p.Version != "" {
			detail = "npm@" + p.Version
		}
		add(p.Name, CompletionNPMPackage, detail)
	}

	// Mounted public local packages & custom/MCP modules.
	for _, mod := range s.NativeModules {
		if isCoreHostModule(mod) {
			continue
		}
		kind := CompletionModule
		detail := "mounted module"
		if strings.HasPrefix(mod, "mcp/") || mod == "mcp" {
			kind = CompletionMCP
			detail = "MCP server"
		}
		add(mod, kind, detail)
	}
	for _, pkg := range s.LocalPackages {
		if isCoreHostModule(pkg) {
			continue
		}
		add(pkg, CompletionModule, "mounted local package")
	}

	out := make([]CompletionCandidate, 0, len(seen))
	for _, c := range seen {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b CompletionCandidate) int {
		if n := cmp.Compare(completionKindOrder(a.Kind), completionKindOrder(b.Kind)); n != 0 {
			return n
		}
		return cmp.Compare(a.Label, b.Label)
	})
	return out
}

func completionKindOrder(k CompletionKind) int {
	switch k {
	case CompletionNodeBuiltin:
		return 1
	case CompletionHelper:
		return 2
	case CompletionSession:
		return 3
	case CompletionHostAPI:
		return 4
	case CompletionNPMPackage:
		return 5
	case CompletionMCP:
		return 6
	default:
		return 7
	}
}

func sanitizeWorkDir(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, r := range s {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return ""
		}
	}
	return filepath.ToSlash(filepath.Clean(s))
}

func formatWorkDirs(dirs []string) string {
	quoted := make([]string, 0, min(3, len(dirs)))
	for i := 0; i < len(dirs) && i < 3; i++ {
		quoted = append(quoted, fmt.Sprintf("%q", dirs[i]))
	}
	if len(dirs) > 3 {
		return strings.Join(quoted, ", ") + fmt.Sprintf(" (+%d more)", len(dirs)-3)
	}
	return strings.Join(quoted, ", ")
}

func formatInlineCodeList(items []string) string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = "`" + it + "`"
	}
	return strings.Join(out, ", ")
}

func isSafeDiscoveryToken(s string) bool {
	if s == "" || len(s) > 96 {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(":/_-@.", r) {
			return false
		}
	}
	return true
}

func isSafeNPMPackageName(name string) bool {
	if name == "" || len(name) > 214 || strings.Contains(name, "..") {
		return false
	}
	if strings.HasPrefix(name, "@") {
		scope, pkg, ok := strings.Cut(name[1:], "/")
		if !ok || scope == "" || pkg == "" || strings.Contains(pkg, "/") {
			return false
		}
		return isSafeNPMSegment(scope) && isSafeNPMSegment(pkg)
	}
	if strings.Contains(name, "/") {
		return false
	}
	return isSafeNPMSegment(name)
}

func isSafeNPMSegment(seg string) bool {
	if seg == "" || strings.HasPrefix(seg, ".") || strings.HasPrefix(seg, "_") {
		return false
	}
	for _, r := range seg {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-._~", r) {
			return false
		}
	}
	return true
}

func isSafeVersionToken(ver string) bool {
	if ver == "" || len(ver) > 64 {
		return false
	}
	for _, r := range ver {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(".-+", r) {
			return false
		}
	}
	return true
}
