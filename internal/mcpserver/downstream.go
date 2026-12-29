package mcpserver

import (
	"fmt"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

// DownstreamSourceStatus describes the observed live health of one mounted
// downstream MCP server (`mcp/<name>`) without performing network or process I/O.
type DownstreamSourceStatus struct {
	Name   string `json:"name"`
	State  string `json:"state"` // "healthy" | "degraded" | "offline"
	Detail string `json:"detail,omitempty"`
}

func publicDownstreamMCPNames(reg mode.ModuleRegistry) []string {
	if reg == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var names []string
	for _, info := range mode.ModuleCandidates(reg) {
		if info.Kind != "native" {
			continue
		}
		srvName, ok := strings.CutPrefix(info.Name, "mcp/")
		if !ok || strings.TrimSpace(srvName) == "" {
			continue
		}
		if _, dup := seen[srvName]; dup {
			continue
		}
		seen[srvName] = struct{}{}
		names = append(names, srvName)
	}
	slices.Sort(names)
	return names
}

func hasPublicDownstreamMCPModules(reg mode.ModuleRegistry) bool {
	return len(publicDownstreamMCPNames(reg)) > 0
}

// inspectDownstreamSources inspects publicly visible mounted `mcp/<name>` native
// modules using their non-blocking Discover() snapshots (populated by mcpbridge's
// toolIndex). Non-public/filtered modules are never queried.
func inspectDownstreamSources(reg mode.ModuleRegistry) []DownstreamSourceStatus {
	srvNames := publicDownstreamMCPNames(reg)
	if len(srvNames) == 0 {
		return nil
	}
	out := make([]DownstreamSourceStatus, 0, len(srvNames))
	for _, srvName := range srvNames {
		mod, found := reg.LookupNative("mcp/" + srvName)
		if !found || mod == nil {
			continue
		}
		st := DownstreamSourceStatus{
			Name:  srvName,
			State: "healthy",
		}
		if mod.Discover != nil {
			ops := mod.Discover()
			for _, op := range ops {
				if op.Source != "index" {
					continue
				}
				switch op.Status {
				case "offline":
					st.State = "offline"
					st.Detail = "disconnected at runtime; reconnect required"
				case "incomplete":
					if st.State != "offline" {
						st.State = "degraded"
						st.Detail = "tool directory incomplete"
					}
				}
			}
		}
		out = append(out, st)
	}
	return out
}

func downstreamSourcesToJSList(sources []DownstreamSourceStatus, redact func(string) string) []any {
	if len(sources) == 0 {
		return nil
	}
	clean := func(s string) string {
		if redact != nil && s != "" {
			return redact(s)
		}
		return s
	}
	out := make([]any, 0, len(sources))
	for _, src := range sources {
		row := map[string]any{
			"name":  clean(src.Name),
			"state": src.State,
		}
		if src.Detail != "" {
			row["detail"] = clean(src.Detail)
		}
		out = append(out, row)
	}
	return out
}

// formatDownstreamFailureNotice builds a concise diagnostic notice when one or
// more downstream MCP calls failed or timed out mid-run, explicitly separating
// runtime disconnect/timeout from startup failure, confirming no silent retry
// occurred, and listing still-healthy downstream sources.
func formatDownstreamFailureNotice(summary receipts.TurnSummary, sources []DownstreamSourceStatus) string {
	if summary.Total == 0 {
		return ""
	}

	stateByName := make(map[string]string, len(sources))
	var healthy []string
	for _, src := range sources {
		stateByName[src.Name] = src.State
		if src.State == "healthy" {
			healthy = append(healthy, src.Name)
		}
	}

	var disconnected []string
	var timedOut []string
	addUnique := func(dst *[]string, name string) {
		if name == "" || slices.Contains(*dst, name) {
			return
		}
		*dst = append(*dst, name)
	}

	for _, item := range summary.Items {
		if item.Kind != receipts.KindMCPCall {
			continue
		}
		srvName := downstreamServerFromReceiptTarget(item.Target)
		if srvName == "" {
			continue
		}
		switch item.Status {
		case receipts.StatusUnknown:
			addUnique(&timedOut, srvName)
		case receipts.StatusFailed:
			if stateByName[srvName] == "offline" || looksLikeDownstreamDisconnect(item.ErrorBrief) {
				addUnique(&disconnected, srvName)
			}
		}
	}

	if len(disconnected) == 0 && len(timedOut) == 0 {
		return ""
	}

	var parts []string
	if len(disconnected) > 0 {
		parts = append(parts, fmt.Sprintf(
			"Downstream MCP server(s) disconnected at runtime: %s (no automatic retry was performed; inspect downstream state before retrying mutating calls).",
			strings.Join(disconnected, ", "),
		))
	}
	if len(timedOut) > 0 {
		parts = append(parts, fmt.Sprintf(
			"Downstream MCP call(s) to %s were interrupted or timed out in flight with unknown outcome (no automatic retry was performed).",
			strings.Join(timedOut, ", "),
		))
	}
	if len(sources) > 0 {
		if len(healthy) > 0 {
			parts = append(parts, fmt.Sprintf("Healthy downstream sources: %s.", strings.Join(healthy, ", ")))
		} else {
			parts = append(parts, "Healthy downstream sources: none.")
		}
	}
	return strings.Join(parts, " ")
}

func downstreamServerFromReceiptTarget(target string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(target), "mcp/")
	if !ok || rest == "" {
		return ""
	}
	srv, _, _ := strings.Cut(rest, ".")
	return strings.TrimSpace(srv)
}

func looksLikeDownstreamDisconnect(errMsg string) bool {
	lower := strings.ToLower(strings.TrimSpace(errMsg))
	if lower == "" {
		return false
	}
	for _, marker := range []string{
		"eof",
		"connection closed",
		"client is closing",
		"server is closing",
		"broken pipe",
		"connection reset",
		"use of closed",
		"mcp bridge is closed",
		"session closed",
		"transport closed",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
