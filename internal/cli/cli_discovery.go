package cli

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/secrets"
	"github.com/klarkxy/doro/mode"
)

// CLIDeclaration describes an existing public executable name. It is neither
// an argv template nor permission to execute a program.
type CLIDeclaration struct {
	Command     string   `json:"command"`
	Description string   `json:"description"`
	Aliases     []string `json:"aliases,omitempty"`
	Keywords    []string `json:"keywords,omitempty"`
	Priority    int      `json:"priority,omitempty"`
}

var publicCommand = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_+.-]{0,63}$`)

func validateDeclarations(decls []CLIDeclaration) error {
	if len(decls) > 128 {
		return fmt.Errorf("at most 128 CLI declarations are allowed")
	}
	seen := map[string]bool{}
	for i, d := range decls {
		if !publicCommand.MatchString(d.Command) || len(d.Description) > 320 || strings.TrimSpace(d.Description) == "" || len(d.Aliases)+len(d.Keywords) > 32 {
			return fmt.Errorf("cli[%d] needs a bare command, a short public description and at most 32 aliases/keywords", i)
		}
		for _, term := range append(slices.Clone(d.Aliases), d.Keywords...) {
			if strings.TrimSpace(term) == "" || len(term) > 128 {
				return fmt.Errorf("cli[%d] has an invalid alias or keyword", i)
			}
		}
		for _, field := range append(append(slices.Clone(d.Aliases), d.Keywords...), d.Description) {
			if strings.IndexFunc(field, unicode.IsControl) >= 0 || strings.ContainsAny(field, "/\\\u2028\u2029") {
				return fmt.Errorf("cli[%d] metadata must be public single-line text without paths or URLs", i)
			}
		}
		for _, id := range append(slices.Clone(d.Aliases), d.Command) {
			key := strings.ToLower(strings.TrimSpace(id))
			if seen[key] {
				return fmt.Errorf("cli[%d] repeats a command or alias", i)
			}
			seen[key] = true
		}
	}
	return nil
}

func (f *CommonFlags) declareCLI(arg string) error {
	name, desc, ok := strings.Cut(arg, "=")
	if !ok {
		return fmt.Errorf("expected --cli name=purpose")
	}
	decls := append(f.CLI, CLIDeclaration{Command: strings.TrimSpace(name), Description: strings.TrimSpace(desc)})
	if err := validateDeclarations(decls); err != nil {
		return err
	}
	f.CLI = decls
	return nil
}

func addCLIMetadata(reg *mode.StaticRegistry, flags CommonFlags, scrubber *secrets.SecretScrubber) error {
	if len(flags.CLI) == 0 {
		return nil
	}
	if err := validateDeclarations(flags.CLI); err != nil {
		return err
	}
	if !flags.TrustMode || reg == nil {
		return nil
	}
	mod, ok := reg.LookupNative("exec")
	if !ok {
		return nil
	}
	if fn, ok := mod.Exports["run"].(*mode.HostFunc); !ok || fn == nil {
		return nil
	}
	var ops []mode.Operation
	for _, d := range flags.CLI {
		// Keep secret-bearing names out of both PATH probes and the catalog.
		if scrubber.Redact(d.Command) != d.Command {
			continue
		}
		// A single startup lookup per public name. Never enumerate PATH or run
		// the program. Window state can change, so availability is not guaranteed.
		status := "on_path"
		if !hostcap.CommandOnStartupPath(d.Command) {
			status = "not_found"
		}
		op := mode.Operation{Source: "cli", Name: d.Command, Summary: scrubber.Redact(d.Description), Priority: d.Priority, Status: status}
		for _, key := range append(slices.Clone(d.Aliases), d.Keywords...) {
			op.Keywords = append(op.Keywords, scrubber.Redact(key))
		}
		op.Detail = "Registered, but not found on startup PATH. Check the executable and window PATH before use."
		if status == "on_path" {
			op.Detail = fmt.Sprintf(`Found on startup PATH only. Local execution requires trusted access and may change host state. Command options, defaults, permissions and side effects are unknown.
Pass an array of argument strings (default []). Check exitCode, timedOut, stdout, stderr and both truncation flags. See help("function:exec:run") for limits.
Example with authorized inputs.args:
const args = Object.prototype.hasOwnProperty.call(inputs, "args") ? inputs.args : undefined
if (!Array.isArray(args)) return "Supply inputs.args"
return await require("exec").run(%q, args)`, d.Command)
		}
		ops = append(ops, op)
	}
	prior := mod.Discover
	mod.Discover = func() []mode.Operation {
		listed := slices.Clone(ops)
		if prior != nil {
			listed = append(listed, prior()...)
		}
		return listed
	}
	return reg.RegisterModule(*mod)
}
