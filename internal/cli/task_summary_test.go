package cli

import (
	"strings"
	"testing"
)

func TestCapabilitySummaryHonorsSystemOverride(t *testing.T) {
	a := &App{}
	eff := EffectiveConfig{RegisteredModules: []string{"mcp/svc_a"}, taskIndex: "Task index: mcp/svc_a [查询章节]"}
	if s := a.buildAgentSystemPromptWithConfig(eff, ResolvedSystemPrompt{}, ""); !strings.Contains(s, eff.taskIndex) {
		t.Fatal(s)
	}
	if s := a.buildAgentSystemPromptWithConfig(eff, ResolvedSystemPrompt{ReplaceBase: true, BaseText: "custom"}, ""); s != "custom" {
		t.Fatal(s)
	}
}
