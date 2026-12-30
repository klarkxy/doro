package mcpserver

import (
	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/mode"
)

// MCPDiscoveryOptions configures BuildMCPCapabilityCard and
// BuildMCPCompletionCandidates so MCP startup tool descriptions and server
// instructions share the exact same single-source #439 projection as CLI, TUI,
// GUI, and ACP.
type MCPDiscoveryOptions struct {
	InstalledPackages []catalog.InstalledPackage
	Redact            func(string) string
	SummaryBytes      int
}

// BuildMCPCapabilityCard builds a deterministic, KV-prefix-cache-stable
// first-turn capability card for MCP clients directly from reg's live public
// metadata without loading or initializing any package.
func BuildMCPCapabilityCard(reg mode.ModuleRegistry, opts MCPDiscoveryOptions) string {
	hasSession := true
	snap := catalog.BuildDiscoverySnapshot(reg, catalog.DiscoveryOptions{
		InstalledPackages:  opts.InstalledPackages,
		Redact:             opts.Redact,
		SummaryBytes:       opts.SummaryBytes,
		HasSessionControls: &hasSession,
	})
	// Keep private host filesystem paths out of public MCP tool descriptions
	// and server instructions while preserving confined-workspace semantics.
	snap.WorkDirs = nil
	return snap.RenderCapabilityCard()
}

// BuildMCPCompletionCandidates returns deterministic completion items strictly
// matching the capabilities mounted in reg.
func BuildMCPCompletionCandidates(reg mode.ModuleRegistry, opts MCPDiscoveryOptions) []catalog.CompletionCandidate {
	hasSession := true
	snap := catalog.BuildDiscoverySnapshot(reg, catalog.DiscoveryOptions{
		InstalledPackages:  opts.InstalledPackages,
		Redact:             opts.Redact,
		SummaryBytes:       opts.SummaryBytes,
		HasSessionControls: &hasSession,
	})
	return snap.CompletionCandidates()
}
