package plugins

import "embed"

//go:embed sample/doro-workbench/plugin.json sample/doro-workbench/skills/quick-check/SKILL.md
var sampleFS embed.FS

// BundledSample loads the built-in local declarative sidebar sample plugin.
func BundledSample() *Plugin {
	return LoadFS(sampleFS, "sample/doro-workbench", "bundled:doro-workbench", true)
}
