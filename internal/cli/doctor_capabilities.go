package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

// Only counts leave discovery. Names, descriptions, summaries, loader errors
// and the paths returned by PATH lookup can all contain private data.
type doctorCapabilities struct {
	presets, downstream, local     int
	visible, restricted, filtered  int
	customPresets, unverifiedNames int
	unverifiedLocal                int
	cli, onPath, missing           int
	summaryBytes, maxSummaryBytes  int
	trustRestricted, hasModuleDir  bool
}

// Freeze the name scan for both catalog consumers. Even CommonJS resolution
// of a built-in package must never fall through to a user's source files.
type doctorPackages []string

func (p doctorPackages) ListPackages() []string    { return p }
func (doctorPackages) Load(string) ([]byte, error) { return nil, mode.ErrModuleNotFound }

// A host can replace either built-in with a preset of the same name.
func doctorBuiltinName(p preset.Preset) string {
	switch p.(type) {
	case preset.CodingPreset, *preset.CodingPreset:
		return preset.CodingPresetName
	case preset.ReadOnlyPreset, *preset.ReadOnlyPreset:
		return preset.ReadOnlyPresetName
	}
	return ""
}

func (a *App) readDoctorCapabilities(flags CommonFlags) (doctorCapabilities, string) {
	var c doctorCapabilities
	registry := a.presetRegistry()
	presets, err := registry.Resolve(flags.Presets)
	if errors.Is(err, preset.ErrPresetConflict) {
		// Resolve does not identify the conflicting pair structurally. Only
		// specialize the remedy when all selections are known built-ins.
		for _, name := range flags.Presets {
			p, _ := registry.Get(name)
			if doctorBuiltinName(p) == "" {
				return c, "Conflicting presets. Check the selection and remove mutually exclusive presets."
			}
		}
		return c, "Conflicting presets. Choose one filesystem preset."
	}
	if err != nil {
		return c, "Unregistered preset. Check preset names in the MCP configuration."
	}
	servers, err := preset.ParseMCPServerSpecs(flags.MCPServers)
	if err != nil {
		return c, "Check downstream declarations and use a unique name for each MCP server."
	}
	if err := validateMCPHints(flags.MCPHints, flags.MCPServers); err != nil {
		return c, "Check mcp_hints and the referenced server and tool names."
	}
	c.presets, c.downstream, c.cli = len(presets), len(servers), len(flags.CLI)
	c.trustRestricted = CheckTrustMode(ModeMCP, flags.TrustMode, presets) != nil

	// Register names without exports to use the same normalization and
	// validation as Apply. RegisterNative replaces duplicates, so compare
	// the resulting set with the number of declarations.
	declared := mode.NewStaticRegistry(nil)
	var declaredCount int
	var builtins, builtinNative, builtinPackages []string
	for _, p := range presets {
		var owned []string
		if provider, ok := p.(preset.PromptProvider); ok {
			owned = provider.OwnedModules()
		}
		if name := doctorBuiltinName(p); name != "" {
			builtins = append(builtins, name)
			builtinNative = append(builtinNative, owned...)
			if name == preset.CodingPresetName {
				builtinPackages = []string{"$", "process"} // OwnedModules lists only native modules.
			}
		} else {
			c.customPresets++
			c.unverifiedNames += len(owned)
		}
		for _, name := range owned {
			if err := declared.RegisterNative(name, nil); err != nil {
				return c, "Invalid preset module name. Check the preset's module declarations."
			}
			declaredCount++
		}
	}
	names := map[string]bool{"session": true}
	// Native names take precedence over every export of registerCodingPackage.
	// Reserve the exact aliases for conflicts without counting extra modules.
	for _, pkg := range builtinPackages {
		names[pkg] = true
		names[pkg+"/index"] = true
		names[pkg+"/index.js"] = true
	}
	reserved := len(names)
	for _, name := range declared.ListNative() {
		names[name] = true
	}
	if len(names) != reserved+declaredCount {
		return c, "Preset name conflict. Remove overlapping module declarations."
	}
	if len(servers) > 0 {
		if names["mcp"] {
			return c, "Preset conflicts with the downstream MCP namespace."
		}
		names["mcp"] = true
		c.unverifiedNames += 1 + len(servers) // bridge root and one module per server
		for _, server := range servers {
			if names["mcp/"+server.Name] {
				return c, "Preset and downstream MCP module names conflict."
			}
			names["mcp/"+server.Name] = true
		}
	}
	var packages doctorPackages
	if dir := strings.TrimSpace(flags.ModulesDir); dir != "" {
		c.hasModuleDir = true
		mount, err := mcpserver.NewModuleMount(dir)
		if err != nil {
			return c, "Check that --modules-dir exists and can be listed."
		}
		defer mount.Close()
		if !doctorDirectoryAccess(host.ResolveWorkspaceDir(dir), doctorListWorkspace) {
			return c, "Check that --modules-dir exists and can be listed."
		}
		loader, err := mount.Loader(flags.EffectiveWorkDirs(a.workDir()), flags.Guardrails)
		if err != nil {
			return c, "Cannot check local modules. Verify all working directories and workspace rules."
		}
		// Keep positive evidence from the listing even if exact probes run
		// out of budget. Only listed packages belong in the offline catalog.
		const localConflict = "Local module name conflict. Check preset, session and downstream MCP names."
		packages = mode.NewStaticRegistry(loader).ListSourcePackages()
		for _, name := range packages {
			if names[name] {
				return c, localConflict
			}
		}
		c.local = len(packages)

		// A package can export a subpath while hiding its root. Give every
		// declaration the same deterministic order and one shared budget.
		results := mcpserver.ProbeLocalModules(loader, slices.Sorted(maps.Keys(names)))
		for _, found := range results {
			if found {
				return c, localConflict
			}
		}
		c.unverifiedLocal = len(names) - len(results)
	}
	if c.trustRestricted {
		problem := c.inspectRestricted(builtinNative, append(packages, builtinPackages...))
		return c, problem
	}
	if len(builtins) == 0 && len(packages) == 0 {
		return c, ""
	}
	problem := c.inspectCatalog(flags, builtins, packages, a)
	c.filtered = len(builtinNative) + len(builtinPackages) + len(packages) - c.visible
	return c, problem
}

// Check catalog eligibility without applying a preset or looking up commands.
// Only built-in declarations and the frozen package names can be verified.
func (c *doctorCapabilities) inspectRestricted(native []string, packages doctorPackages) string {
	reg := mode.NewStaticRegistry(packages)
	for _, name := range native {
		if err := reg.RegisterNative(name, nil); err != nil {
			return "Invalid built-in module name. Check this build."
		}
	}
	c.restricted = c.countCatalog(reg)
	c.filtered = len(native) + len(packages) - c.restricted
	return ""
}

func (c *doctorCapabilities) inspectCatalog(flags CommonFlags, builtins []string, packages doctorPackages, a *App) string {
	// Only the two built-in Go registrations above supply real descriptions
	// and exec.run metadata. Never build the caller's registry, attach a
	// bridge, bootstrap a VM or pass a directory loader to this snapshot.
	snapshot, err := preset.DefaultRegistry().Build(context.Background(), builtins, preset.ApplyOptions{
		TrustMode: flags.TrustMode, WorkDir: flags.PrimaryWorkDir(a.workDir()),
		WorkDirs: flags.EffectiveWorkDirs(a.workDir()), InitialEnv: []string{},
	}, packages)
	if err != nil {
		return "Cannot inspect built-in module metadata. Check the working directory."
	}
	defer snapshot.Close()
	scrubber := a.buildSecretScrubber()
	if err := addCLIMetadata(snapshot.Registry, flags, scrubber); err != nil {
		return "Check CLI commands, descriptions and duplicate aliases."
	}
	c.visible = c.countCatalog(snapshot.Registry)
	c.maxSummaryBytes = flags.MaxSummaryBytes
	c.summaryBytes = len(preset.CapabilitySummaryWithBudget(snapshot.Registry, scrubber.Redact, c.maxSummaryBytes))
	return ""
}

func (c *doctorCapabilities) countCatalog(reg *mode.StaticRegistry) int {
	var modules int
	for _, item := range mode.Capabilities(reg) {
		if !item.FitsWindowLimits() {
			continue
		}
		switch item.Source {
		case "module", "package":
			modules++
		case "cli":
			switch item.Status {
			case "on_path":
				c.onPath++
			case "not_found":
				c.missing++
			}
		}
	}
	return modules
}

func (r *doctorReport) capabilities(c doctorCapabilities, problem string) {
	if problem != "" {
		r.fail("capabilities", problem)
		r.skip("summary", "Resolve the declaration errors first.")
		return
	}
	if c.hasModuleDir {
		r.skip("module scan", "Bounded package listing. Nested directory access and completeness unverified.")
	}
	if c.presets+c.downstream+c.local+c.cli == 0 && !c.hasModuleDir {
		r.skip("capabilities", "No optional MCP capabilities registered. The default window supports pure JS.")
		r.skip("summary", "No optional names to advertise.")
		return
	}
	message := fmt.Sprintf("Registered locally (presets=%d, downstream=%d, local modules=%d, CLI=%d).",
		c.presets, c.downstream, c.local, c.cli)
	if c.unverifiedLocal == 0 {
		message += " No conflicts among inspected names."
	}
	r.pass("capabilities", message)
	if c.unverifiedLocal > 0 {
		r.skip("local conflicts", fmt.Sprintf("Unverified against local modules (names=%d).", c.unverifiedLocal))
	}
	if c.customPresets != 0 {
		r.skip("preset names", fmt.Sprintf("%d custom presets unverified. Only declared names checked for conflicts.", c.customPresets))
	}
	if c.downstream != 0 {
		r.skip("downstream", "Unverified. Server names checked for conflicts only. No tools queried.")
	}
	if c.trustRestricted {
		r.skip("visibility", fmt.Sprintf("0 visible, %d restricted by MCP trust policy.", c.restricted))
	} else {
		r.pass("visibility", fmt.Sprintf("%d module names visible in the offline catalog.", c.visible))
	}
	if c.filtered+c.unverifiedNames > 0 {
		r.skip("module names", fmt.Sprintf("%d filtered by the catalog, %d unverified.", c.filtered, c.unverifiedNames))
	}
	if c.onPath > 0 {
		r.pass("CLI discovery", fmt.Sprintf("on_path=%d at startup. Execution unverified.", c.onPath))
	}
	if c.missing > 0 {
		r.skip("CLI discovery", fmt.Sprintf("not_found=%d. Check command names and startup PATH.", c.missing))
	}
	if hidden := c.cli - c.onPath - c.missing; hidden > 0 {
		r.skip("CLI visibility", fmt.Sprintf("%d restricted or filtered. Check trust, exec.run and public command names.", hidden))
	}
	switch {
	case c.summaryBytes == 0:
		r.skip("summary", "No eligible entries in the offline task index.")
	case c.summaryBytes > c.maxSummaryBytes:
		r.fail("summary", fmt.Sprintf("Offline task index uses %d bytes, exceeding the %d-byte budget. Check this build.", c.summaryBytes, c.maxSummaryBytes))
	default:
		r.pass("summary", fmt.Sprintf("Offline task index uses %d of %d bytes. Live contents unverified.", c.summaryBytes, c.maxSummaryBytes))
	}
	r.skip("live capabilities", "Untested. No user module, downstream service or business command was run.")
}
