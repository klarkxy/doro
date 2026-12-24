package cli

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"
)

// ResolvedSystemPrompt holds validated, pre-loaded system prompt overrides and
// ordered appends resolved from CLI flags before any model call is issued.
// Replacing the base prompt alters only model instructions; it never changes
// mounted tools, permissions, deadlines, or runtime guardrails.
type ResolvedSystemPrompt struct {
	ReplaceBase bool
	BaseText    string
	Appends     []string
}

// IsZero reports whether neither replacement nor appends were configured.
func (p ResolvedSystemPrompt) IsZero() bool {
	return !p.ReplaceBase && len(p.Appends) == 0
}

// Build constructs the final system prompt string from defaultBase, applying
// full base replacement (if set) followed by all appends in CLI order.
func (p ResolvedSystemPrompt) Build(defaultBase string) string {
	var parts []string
	base := defaultBase
	if p.ReplaceBase {
		base = p.BaseText
	}
	if trimmed := strings.TrimSpace(base); trimmed != "" {
		parts = append(parts, trimmed)
	}
	for _, extra := range p.Appends {
		if trimmed := strings.TrimSpace(extra); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, "\n\n")
}

type systemPromptAppendKind int

const (
	appendKindText systemPromptAppendKind = iota + 1
	appendKindFile
)

type systemPromptAppendEntry struct {
	kind     systemPromptAppendKind
	flagName string
	value    string
}

// systemPromptFlags captures --system-prompt, --system-prompt-file,
// --append-system-prompt, --append-system-prompt-file, and the compatible
// --system alias while preserving exact CLI argument order for appends.
type systemPromptFlags struct {
	replaceTextSet bool
	replaceText    string
	replaceFileSet bool
	replaceFile    string
	appends        []systemPromptAppendEntry
}

func (f *systemPromptFlags) register(fs *flag.FlagSet) {
	fs.Var(funcFlagValue{
		get: func() string { return f.replaceText },
		set: func(v string) error {
			f.replaceTextSet = true
			f.replaceText = v
			return nil
		},
	}, "system-prompt", "replace the built-in base system prompt with the given text (mutually exclusive with --system-prompt-file)")

	fs.Var(funcFlagValue{
		get: func() string { return f.replaceFile },
		set: func(v string) error {
			f.replaceFileSet = true
			f.replaceFile = v
			return nil
		},
	}, "system-prompt-file", "replace the built-in base system prompt with UTF-8 file contents (mutually exclusive with --system-prompt)")

	fs.Var(funcFlagValue{
		set: func(v string) error {
			f.appends = append(f.appends, systemPromptAppendEntry{
				kind:     appendKindText,
				flagName: "--append-system-prompt",
				value:    v,
			})
			return nil
		},
	}, "append-system-prompt", "append text to the system prompt (repeatable, applied in CLI order)")

	fs.Var(funcFlagValue{
		set: func(v string) error {
			f.appends = append(f.appends, systemPromptAppendEntry{
				kind:     appendKindFile,
				flagName: "--append-system-prompt-file",
				value:    v,
			})
			return nil
		},
	}, "append-system-prompt-file", "append UTF-8 file contents to the system prompt (repeatable, applied in CLI order)")

	fs.Var(funcFlagValue{
		set: func(v string) error {
			f.appends = append(f.appends, systemPromptAppendEntry{
				kind:     appendKindText,
				flagName: "--system",
				value:    v,
			})
			return nil
		},
	}, "system", "compatible alias for --append-system-prompt")
}

// validateSyntax checks flag mutual exclusion, inline UTF-8 validity, and
// non-empty file path syntax without performing any disk I/O (safe to run
// before --show-config and recursion/trust guardrails).
func (f *systemPromptFlags) validateSyntax() error {
	if f == nil {
		return nil
	}
	if f.replaceTextSet && f.replaceFileSet {
		return errors.New("--system-prompt and --system-prompt-file are mutually exclusive")
	}
	if f.replaceTextSet && !utf8.ValidString(f.replaceText) {
		return errors.New("--system-prompt must be valid UTF-8")
	}
	if f.replaceFileSet && strings.TrimSpace(f.replaceFile) == "" {
		return errors.New("--system-prompt-file path must not be empty")
	}
	for _, entry := range f.appends {
		switch entry.kind {
		case appendKindText:
			if !utf8.ValidString(entry.value) {
				return fmt.Errorf("%s must be valid UTF-8", entry.flagName)
			}
		case appendKindFile:
			if strings.TrimSpace(entry.value) == "" {
				return fmt.Errorf("%s path must not be empty", entry.flagName)
			}
		}
	}
	return nil
}

// resolve validates flag syntax and reads/validates all referenced UTF-8 files
// eagerly so errors fail fast before any model request is initiated.
func (f *systemPromptFlags) resolve() (ResolvedSystemPrompt, error) {
	if f == nil {
		return ResolvedSystemPrompt{}, nil
	}
	if err := f.validateSyntax(); err != nil {
		return ResolvedSystemPrompt{}, err
	}

	var out ResolvedSystemPrompt
	switch {
	case f.replaceTextSet:
		out.ReplaceBase = true
		out.BaseText = f.replaceText
	case f.replaceFileSet:
		text, err := readUTF8PromptFile("--system-prompt-file", f.replaceFile)
		if err != nil {
			return ResolvedSystemPrompt{}, err
		}
		out.ReplaceBase = true
		out.BaseText = text
	}

	if len(f.appends) > 0 {
		out.Appends = make([]string, 0, len(f.appends))
		for _, entry := range f.appends {
			switch entry.kind {
			case appendKindText:
				out.Appends = append(out.Appends, entry.value)
			case appendKindFile:
				text, err := readUTF8PromptFile(entry.flagName, entry.value)
				if err != nil {
					return ResolvedSystemPrompt{}, err
				}
				out.Appends = append(out.Appends, text)
			}
		}
	}

	return out, nil
}

func readUTF8PromptFile(flagName, rawPath string) (string, error) {
	path := strings.TrimSpace(rawPath)
	if path == "" {
		return "", fmt.Errorf("%s path must not be empty", flagName)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s %q: %w", flagName, path, err)
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("%s %q is not valid UTF-8", flagName, path)
	}
	return strings.TrimPrefix(string(data), "\uFEFF"), nil
}

type funcFlagValue struct {
	get func() string
	set func(string) error
}

func (v funcFlagValue) String() string {
	if v.get != nil {
		return v.get()
	}
	return ""
}

func (v funcFlagValue) Set(raw string) error {
	if v.set != nil {
		return v.set(raw)
	}
	return nil
}
