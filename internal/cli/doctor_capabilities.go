package cli

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/mcpbridge"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/mode"
)

// Only counts leave discovery. Names, descriptions, summaries, loader errors
// and the paths returned by PATH lookup can all contain private data.
type doctorCapabilities struct {
	hostCaps, downstream, local   int
	visible, restricted, filtered int
	unverifiedNames               int
	unverifiedLocal               int
	cli, onPath, missing          int
	summaryBytes, maxSummaryBytes int
	trustRestricted, hasModuleDir bool
}

// Freeze the name scan for both catalog consumers. Even CommonJS resolution
// of a built-in package must never fall through to a user's source files.
type doctorPackages []string

func (p doctorPackages) ListPackages() []string    { return p }
func (doctorPackages) Load(string) ([]byte, error) { return nil, mode.ErrModuleNotFound }

func (a *App) readDoctorCapabilities(flags CommonFlags) (doctorCapabilities, string) {
	var c doctorCapabilities
	if err := flags.HostCaps.Validate(); err != nil {
		return c, "Invalid host capability declaration. Check host_caps in the MCP configuration."
	}
	caps := flags.HostCaps.Normalize()
	servers, err := mcpbridge.ParseMCPServerSpecs(flags.MCPServers)
	if err != nil {
		return c, "Check downstream declarations and use a unique name for each MCP server."
	}
	if err := validateMCPHints(flags.MCPHints, flags.MCPServers); err != nil {
		return c, "Check mcp_hints and the referenced server and tool names."
	}
	c.hostCaps, c.downstream, c.cli = len(caps.Names()), len(servers), len(flags.CLI)
	c.trustRestricted = CheckTrustMode(ModeMCP, flags.TrustMode, caps) != nil

	builtinNative := caps.NativeModules()
	builtinPackages := caps.PackageModules(false)
	reservedInternal := hostcap.ReservedInternalModules(caps, false)

	extraNames, err := validateExtraNativeModules(a.ExtraNativeModules)
	if err != nil {
		return c, "Invalid extra native module name. Check this build."
	}

	names := map[string]bool{"session": true}
	for _, pkg := range builtinPackages {
		names[pkg] = true
		names[pkg+"/index"] = true
		names[pkg+"/index.js"] = true
	}
	for _, name := range builtinNative {
		names[name] = true
	}
	for _, name := range reservedInternal {
		names[name] = true
	}
	for _, name := range extraNames {
		if names[name] {
			return c, "Extra native module conflicts with a reserved or built-in module name."
		}
		names[name] = true
	}
	if len(servers) > 0 {
		if names["mcp"] {
			return c, "Host capability conflicts with the downstream MCP namespace."
		}
		names["mcp"] = true
		c.unverifiedNames += 1 + len(servers) // bridge root and one module per server
		for _, server := range servers {
			if names["mcp/"+server.Name] {
				return c, "Host capability and downstream MCP module names conflict."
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
		const localConflict = "Local module name conflict. Check host capability, session and downstream MCP names."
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
	if caps.IsEmpty() && len(packages) == 0 {
		return c, ""
	}
	problem := c.inspectCatalog(flags, caps, builtinNative, builtinPackages, packages, a)
	c.filtered = max(0, len(builtinNative)+len(builtinPackages)+len(packages)-c.visible)
	return c, problem
}

// Check catalog eligibility without applying host modules or looking up commands.
// Only built-in declarations and the frozen package names can be verified.
func (c *doctorCapabilities) inspectRestricted(native []string, packages doctorPackages) string {
	reg := mode.NewStaticRegistry(packages)
	for _, name := range native {
		if err := reg.RegisterNative(name, nil); err != nil {
			return "Invalid built-in module name. Check this build."
		}
	}
	c.restricted = c.countCatalog(reg, nil)
	c.filtered = max(0, len(native)+len(packages)-c.restricted)
	return ""
}

func (c *doctorCapabilities) inspectCatalog(flags CommonFlags, caps hostcap.HostCaps, builtinNative, builtinPackages []string, packages doctorPackages, a *App) string {
	// Never attach a bridge, bootstrap a VM or pass a directory loader to this snapshot.
	snapshot, err := hostcap.Build(context.Background(), caps, hostcap.ApplyOptions{
		TrustMode:      flags.TrustMode,
		WorkDir:        flags.PrimaryWorkDir(a.workDir()),
		WorkDirs:       flags.EffectiveWorkDirs(a.workDir()),
		InitialEnv:     []string{},
		CompatLegacyFS: CompatLegacyFSEnabled(flags),
	}, packages)
	if err != nil {
		return "Cannot inspect built-in module metadata. Check the working directory."
	}
	defer snapshot.Close()
	scrubber := a.buildSecretScrubber()
	if err := addCLIMetadata(snapshot.Static, flags, scrubber); err != nil {
		return "Check CLI commands, descriptions and duplicate aliases."
	}
	declared := make(map[string]bool, len(builtinNative)+len(builtinPackages)+len(packages))
	for _, n := range builtinNative {
		declared[n] = true
	}
	for _, n := range builtinPackages {
		declared[n] = true
	}
	for _, n := range packages {
		declared[n] = true
	}
	c.visible = c.countCatalog(snapshot.Registry, declared)
	c.maxSummaryBytes = flags.MaxSummaryBytes
	c.summaryBytes = len(catalog.CapabilitySummaryWithBudget(snapshot.Registry, scrubber.Redact, c.maxSummaryBytes))
	return ""
}

func (c *doctorCapabilities) countCatalog(reg mode.ModuleRegistry, declared map[string]bool) int {
	var modules int
	for _, item := range mode.Capabilities(reg) {
		if !item.FitsWindowLimits() {
			continue
		}
		switch item.Source {
		case "module", "package":
			if declared != nil && !declared[item.Module] {
				continue
			}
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
	if c.hostCaps+c.downstream+c.local+c.cli == 0 && !c.hasModuleDir {
		r.skip("capabilities", "No optional MCP capabilities registered. The default window supports pure JS.")
		r.skip("summary", "No optional names to advertise.")
		return
	}
	message := fmt.Sprintf("Registered locally (host_caps=%d, downstream=%d, local modules=%d, CLI=%d).",
		c.hostCaps, c.downstream, c.local, c.cli)
	if c.unverifiedLocal == 0 {
		message += " No conflicts among inspected names."
	}
	r.pass("capabilities", message)
	if c.unverifiedLocal > 0 {
		r.skip("local conflicts", fmt.Sprintf("Unverified against local modules (names=%d).", c.unverifiedLocal))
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
