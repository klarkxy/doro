package cli

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	// EnvNested marks a subprocess launched by doro so nested doro Agent startups
	// are refused by default unless --allow-nested is explicitly passed.
	EnvNested = "DORO_NESTED"

	// EnvNestingDepth tracks the nesting depth across subprocess generations.
	EnvNestingDepth = "DORO_NESTING_DEPTH"
)

// ErrNestedInvocation is returned when a doro Agent mode (doro / doro -p) detects
// nesting markers in the environment and --allow-nested was not specified.
var ErrNestedInvocation = errors.New("refusing to start nested doro agent")

// NestingState describes the recursion-guard state observed from the environment.
type NestingState struct {
	Nested bool `json:"nested"`
	Depth  int  `json:"depth"`
}

// DetectNesting inspects getenv for DORO_NESTED and DORO_NESTING_DEPTH.
// Non-zero or malformed depth values fail closed as nested (depth >= 1).
func DetectNesting(getenv func(string) string) NestingState {
	if getenv == nil {
		getenv = os.Getenv
	}

	var state NestingState

	rawDepth := strings.TrimSpace(getenv(EnvNestingDepth))
	if rawDepth != "" {
		if d, err := strconv.Atoi(rawDepth); err == nil {
			if d > 0 {
				state.Nested = true
				state.Depth = d
			}
		} else {
			// Fail closed on corrupted non-empty depth marker.
			state.Nested = true
			state.Depth = 1
		}
	}

	rawFlag := strings.TrimSpace(getenv(EnvNested))
	if isTruthyEnv(rawFlag) {
		state.Nested = true
		if state.Depth < 1 {
			state.Depth = 1
		}
	}

	return state
}

// CheckNesting enforces the recursion guard for Agent modes (ModeAgent, ModePrompt).
// Non-agent modes (run, repl, mcp) are not blocked by nesting markers, though their
// detected NestingState is still returned for observability.
func CheckNesting(m Mode, allowNested bool, getenv func(string) string) (NestingState, error) {
	state := DetectNesting(getenv)
	if !m.isAgentMode() {
		return state, nil
	}
	if state.Nested && !allowNested {
		return state, fmt.Errorf(
			"%w: detected %s=1 (%s=%d); recursive agent invocations are blocked by default to prevent runaway loops — pass --allow-nested only if nested agent startup is explicitly intended",
			ErrNestedInvocation, EnvNested, EnvNestingDepth, state.Depth,
		)
	}
	return state, nil
}

// ChildEnv returns a new environment slice derived from base with recursion-guard
// markers (DORO_NESTED=1 and incremented DORO_NESTING_DEPTH) attached.
// It never mutates base. Subprocess-spawning presets (e.g. coding exec in #52)
// should pass os.Environ() or their custom env slice through ChildEnv.
func ChildEnv(base []string) []string {
	lookup := func(key string) string {
		// Last matching entry wins (matching POSIX/Windows env semantics).
		val := ""
		for _, entry := range base {
			k, v, ok := strings.Cut(entry, "=")
			if ok && strings.EqualFold(k, key) {
				val = v
			}
		}
		return val
	}

	cur := DetectNesting(lookup)
	nextDepth := cur.Depth + 1
	if nextDepth < 1 {
		nextDepth = 1
	}

	out := make([]string, 0, len(base)+2)
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok && (strings.EqualFold(k, EnvNested) || strings.EqualFold(k, EnvNestingDepth)) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out,
		EnvNested+"=1",
		EnvNestingDepth+"="+strconv.Itoa(nextDepth),
	)
	return out
}

func isTruthyEnv(v string) bool {
	if v == "" {
		return false
	}
	switch strings.ToLower(v) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}
