package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/projectctx"
	"github.com/klarkxy/doro/internal/window"
)

func TestFix425_BuildAgentSystemPromptIncludesDiagnosticsAndOmitted(t *testing.T) {
	// 1. Direct helper check for Diagnostics-only and Omitted-only contexts.
	pcDiag := &projectctx.Context{
		ProjectRoot: "/workspace",
		ActiveDir:   "/workspace",
		Diagnostics: []projectctx.Diagnostic{{
			Path:   "/workspace/AGENTS.md",
			Reason: "out_of_bounds",
			Detail: "blocked by path guardrail",
		}},
	}
	secDiag := window.RenderProjectContextPromptSection(pcDiag, false)
	if !strings.Contains(secDiag, "blocked by path guardrail") {
		t.Fatalf("expected diagnostics-only project context to render, got:\n%s", secDiag)
	}

	pcOmit := &projectctx.Context{
		ProjectRoot: "/workspace",
		ActiveDir:   "/workspace",
		Omitted:     []string{"/workspace/AGENTS.md (exceeded byte budget)"},
	}
	secOmit := window.RenderProjectContextPromptSection(pcOmit, true)
	if !strings.Contains(secOmit, "/workspace/AGENTS.md (exceeded byte budget)") {
		t.Fatalf("expected omitted-only project context to render, got:\n%s", secOmit)
	}
	if strings.Contains(secOmit, "read-only discovery") {
		t.Fatalf("expected exec-enabled section to avoid 'read-only discovery' phrasing, got:\n%s", secOmit)
	}

	// 2. End-to-end buildAgentSystemPrompt with a non-git dir whose AGENTS.md is blocked by PathGuard
	//    (producing 0 instructions and 1 diagnostic).
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "AGENTS.md"), []byte("BLOCKED-RULE\n"), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	eff := EffectiveConfig{
		WorkDir:        wsDir,
		WorkDirs:       []string{wsDir},
		ConfineWorkDir: true,
		HostCaps:       []string{"fs:read"},
		guardrails: pathguard.PathGuardConfig{
			ProtectedPaths: []string{"AGENTS.md"},
		},
	}
	prompt := buildAgentSystemPrompt(eff, "")
	if strings.Contains(prompt, "BLOCKED-RULE") {
		t.Fatalf("protected AGENTS.md content leaked into prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Project context") {
		t.Fatalf("expected buildAgentSystemPrompt to include project context diagnostic section even with 0 loaded instructions, got:\n%s", prompt)
	}
}
