package cli

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/klarkxy/doro/internal/mcpbridge"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// MCPHint annotates a listed operation, never registering a new callable.
type MCPHint struct {
	Server      string   `json:"server"`
	Tool        string   `json:"tool"`
	Description string   `json:"description,omitempty"`
	Keywords    []string `json:"keywords,omitempty"`
	Aliases     []string `json:"aliases,omitempty"`
	Priority    int      `json:"priority,omitempty"`
}

func (f *CommonFlags) declareMCPHint(s string) error {
	id, desc, ok := strings.Cut(s, "=")
	server, tool, sep := strings.Cut(id, "/")
	if !ok || !sep || strings.TrimSpace(desc) == "" {
		return fmt.Errorf("expected --mcp-hint server/tool=purpose")
	}
	f.MCPHints = append(f.MCPHints, MCPHint{Server: server, Tool: tool, Description: desc})
	return nil
}

func validateMCPHints(hints []MCPHint, servers []string) error {
	if len(hints) == 0 {
		return nil
	}
	if len(hints) > 512 {
		return fmt.Errorf("at most 512 MCP hints are allowed")
	}
	specs, err := mcpbridge.ParseMCPServerSpecs(servers)
	if err != nil {
		return err
	}
	seen := make(map[[2]string]bool)
	for i, h := range hints {
		key := [2]string{h.Server, h.Tool}
		if seen[key] || h.Tool == "" || strings.TrimSpace(h.Tool) != h.Tool || len(h.Tool) > 256 || strings.IndexFunc(h.Tool, unicode.IsControl) >= 0 || !slices.ContainsFunc(specs, func(s mcpbridge.MCPServerSpec) bool { return s.Name == h.Server }) {
			return fmt.Errorf("mcp_hints[%d] must identify a unique tool on a configured server", i)
		}
		seen[key] = true
		if len(h.Description) > 320 || len(h.Keywords)+len(h.Aliases) > 32 {
			return fmt.Errorf("mcp_hints[%d] metadata exceeds size limits", i)
		}
		terms := append(slices.Clone(h.Keywords), h.Aliases...)
		for _, term := range append(terms, h.Description) {
			if strings.IndexFunc(term, unicode.IsControl) >= 0 || strings.ContainsAny(term, "/\\[];<>\u2028\u2029") {
				return fmt.Errorf("mcp_hints[%d] must contain public single-line text", i)
			}
		}
		for _, term := range terms {
			if len(term) > 128 || strings.TrimSpace(term) == "" {
				return fmt.Errorf("mcp_hints[%d] invalid keyword or alias", i)
			}
		}
	}
	return nil
}

func applyMCPHints(reg *mode.StaticRegistry, hints []MCPHint, scrub *secrets.SecretScrubber) error {
	byServer := map[string]map[string]MCPHint{}
	for _, h := range hints {
		if byServer[h.Server] == nil {
			byServer[h.Server] = map[string]MCPHint{}
		}
		h.Description = scrub.Redact(h.Description)
		h.Keywords = append(slices.Clone(h.Keywords), h.Aliases...)
		for i, k := range h.Keywords {
			h.Keywords[i] = scrub.Redact(k)
		}
		byServer[h.Server][h.Tool] = h
	}
	for server, annotations := range byServer {
		mod, ok := reg.LookupNative("mcp/" + server)
		if !ok || mod.Discover == nil {
			continue
		}
		snapshot := mod.Discover
		mod.Discover = func() []mode.Operation {
			ops := slices.Clone(snapshot())
			for i, op := range ops {
				h, ok := annotations[op.Name]
				if !ok || op.Source != "mcp" {
					continue
				}
				if strings.TrimSpace(h.Description) != "" {
					ops[i].Summary = h.Description
					ops[i].FormatSummary = nil
				}
				ops[i].Keywords = append(slices.Clone(h.Keywords), op.Keywords...)
				if strings.TrimSpace(h.Description) != "" && len(ops[i].Keywords) < 32 {
					ops[i].Keywords = append(ops[i].Keywords, h.Description)
				}
				ops[i].Priority = h.Priority
			}
			return ops
		}
		if err := reg.RegisterModule(*mod); err != nil {
			return err
		}
	}
	return nil
}
