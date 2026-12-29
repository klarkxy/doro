package secrets

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSecretScrubberEnvAndRedaction(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/bin",
		"UNRELATED_VAR=keep-me",
		"DORO_NESTED=1",
		"DORO_NESTING_DEPTH=2",
		"DORO_API_KEY=sk-doro-primary-secret",
		"ANTHROPIC_API_KEY=sk-ant-secret",
		"ANTHROPIC_AUTH_TOKEN=tok-ant-auth",
		"OPENAI_API_KEY=sk-openai-secret",
		"GEMINI_API_KEY=AIza-gemini-secret",
		"ALIAS_TOKEN=sk-config-only-secret",
	}

	scrubber := NewSecretScrubberFromEnv(baseEnv, "sk-config-only-secret", "sk-config")
	scrubbed := scrubber.ScrubEnv(baseEnv)

	joined := strings.Join(scrubbed, "\n")
	for _, forbidden := range []string{
		"DORO_API_KEY",
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_AUTH_TOKEN",
		"OPENAI_API_KEY",
		"GEMINI_API_KEY",
		"ALIAS_TOKEN",
		"sk-doro-primary-secret",
		"sk-config-only-secret",
	} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("ScrubEnv failed to strip %q:\n%s", forbidden, joined)
		}
	}
	for _, kept := range []string{"PATH=/usr/bin", "UNRELATED_VAR=keep-me", "DORO_NESTED=1", "DORO_NESTING_DEPTH=2"} {
		if !strings.Contains(joined, kept) {
			t.Errorf("ScrubEnv unexpectedly removed %q:\n%s", kept, joined)
		}
	}

	// Longest-first redaction prevents partial leftovers when one secret is a prefix of another.
	sample := "key1=sk-doro-primary-secret key2=sk-config-only-secret short=sk-config ok=keep-me"
	redacted := scrubber.Redact(sample)
	want := "key1=*** key2=*** short=*** ok=keep-me"
	if redacted != want {
		t.Fatalf("Redact() = %q, want %q", redacted, want)
	}
}

func TestShortPlaceholderSecretPreservesNestingAndOrdinaryOutput(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/bin",
		"CI=1",
		"NODE_ENV=test",
		"DORO_NESTED=1",
		"DORO_NESTING_DEPTH=1",
		"DORO_API_KEY=1",
		"OPENAI_API_KEY=test",
	}

	scrubber := NewSecretScrubberFromEnv(baseEnv)
	scrubbed := scrubber.ScrubEnv(baseEnv)
	joined := strings.Join(scrubbed, "\n")

	for _, forbidden := range []string{"DORO_API_KEY=", "OPENAI_API_KEY="} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("ScrubEnv should still strip reserved var %q:\n%s", forbidden, joined)
		}
	}
	for _, kept := range []string{"CI=1", "NODE_ENV=test", "DORO_NESTED=1", "DORO_NESTING_DEPTH=1"} {
		if !strings.Contains(joined, kept) {
			t.Errorf("ScrubEnv corrupted unrelated/internal var %q:\n%s", kept, joined)
		}
	}
	if got := scrubber.Redact("version 1.1 latest"); got != "version 1.1 latest" {
		t.Fatalf("short env placeholder key corrupted ordinary output: %q", got)
	}

	explicitShort := NewSecretScrubber("local", "1", "test")
	if got := explicitShort.Redact("http://localhost:3425 version 1.1 latest"); got != "http://localhost:3425 version 1.1 latest" {
		t.Fatalf("short explicit token corrupted ordinary output: %q", got)
	}
	scrubbedShort := explicitShort.ScrubEnv([]string{"DORO_API_KEY=local", "DORO_NESTED=1", "CI=1", "NODE_ENV=test"})
	joinedShort := strings.Join(scrubbedShort, "\n")
	if strings.Contains(joinedShort, "DORO_API_KEY=") || !strings.Contains(joinedShort, "DORO_NESTED=1") ||
		!strings.Contains(joinedShort, "CI=1") || !strings.Contains(joinedShort, "NODE_ENV=test") {
		t.Fatalf("short explicit token ScrubEnv unexpected: %q", joinedShort)
	}
}

func TestSecretScrubberPreviewEdges(t *testing.T) {
	const key = "fixture-secret"
	s := NewSecretScrubber(key)
	for split := 1; split < len(key); split++ {
		pad := strings.Repeat("界😀", 20)
		head, changed := s.RedactPreviewEdge("seen"+key+pad+key[:split], false)
		tail, changedTail := s.RedactPreviewEdge(key[split:]+pad+key+"end", true)
		if !changed || !changedTail || !utf8.ValidString(head+tail) ||
			!strings.HasPrefix(head, "seen***") || !strings.HasSuffix(tail, "***end") ||
			strings.Trim(strings.TrimPrefix(head, "seen***"), "界😀") != "" ||
			strings.Trim(strings.TrimSuffix(tail, "***end"), "界😀") != "" {
			t.Fatalf("split=%d: %q / %q", split, head, tail)
		}
	}
}

func TestPreviewEdgesWithoutTextOrScrubber(t *testing.T) {
	var absent *SecretScrubber
	enabled := NewSecretScrubber("fixture-secret")
	for _, tail := range []bool{false, true} {
		if got, masked := absent.RedactPreviewEdge("unchanged", tail); masked || got != "unchanged" {
			t.Fatalf("nil scrubber: %q masked=%v", got, masked)
		}
		if got, masked := enabled.RedactPreviewEdge("", tail); masked || got != "" {
			t.Fatalf("empty text: %q masked=%v", got, masked)
		}
	}
}

func TestPreviewEdgesRedactLiteralsFormedByMasks(t *testing.T) {
	const inner = "synthetic-inner-value"
	const outer = "abcd***efgh"
	s := NewSecretScrubber(inner, outer)
	field := "visible-abcd" + inner + "efgh-end"
	want := s.Redact(field)
	if want != "visible-***-end" {
		t.Fatal(want)
	}
	guard := strings.Repeat(".", s.MaxSecretLen()-1)
	for _, tail := range []bool{false, true} {
		text := field + guard
		if tail {
			text = guard + field
		}
		if got, masked := s.RedactPreviewEdge(text, tail); !masked || got != want {
			t.Fatalf("tail=%t got %q masked=%t, want %q", tail, got, masked, want)
		}
	}
}

func TestOverlappingPreviewKeepsAdjacentMasks(t *testing.T) {
	const a, b = "synthetic-A", "synthetic-B"
	s := NewSecretScrubber(a, b)
	const text = "start-" + a + b + "-end"
	want := s.Redact(text)
	if got := s.RedactOverlapping(text); got != want {
		t.Fatalf("adjacent masks: got %q, want %q", got, want)
	}
	guard := strings.Repeat(".", s.MaxSecretLen()-1)
	if got, changed := s.RedactPreviewEdge(guard+text, true); !changed || got != want {
		t.Fatalf("adjacent masks in suffix: got %q changed=%v, want %q", got, changed, want)
	}
}

func TestPreviewBoundsDeepMaskCascades(t *testing.T) {
	s := NewSecretScrubber("synthetic-key", "***aaaaa")
	if got := s.RedactOverlapping("synthetic-key" + strings.Repeat("a", 50000)); got != SecretMask {
		t.Fatalf("deep cascade left %d bytes", len(got))
	}
}

func TestSecretScrubberCloneAndMergeDoNotMutateInputs(t *testing.T) {
	a := NewSecretScrubber("sk-alpha-secret-12345")
	b := NewSecretScrubber("sk-beta-secret-67890")

	merged := a.Merge(b)
	merged.AddValue("sk-gamma-secret-abcde")

	if !merged.MatchesValue("sk-alpha-secret-12345") || !merged.MatchesValue("sk-beta-secret-67890") || !merged.MatchesValue("sk-gamma-secret-abcde") {
		t.Fatalf("merged scrubber missing expected values")
	}
	if a.MatchesValue("sk-beta-secret-67890") || a.MatchesValue("sk-gamma-secret-abcde") {
		t.Fatalf("Merge mutated receiver scrubber a")
	}
	if b.MatchesValue("sk-alpha-secret-12345") || b.MatchesValue("sk-gamma-secret-abcde") {
		t.Fatalf("Merge mutated argument scrubber b")
	}

	// Nil safety on Clone and Merge.
	var nilScrubber *SecretScrubber
	if c := nilScrubber.Clone(); c == nil || c.MaxSecretLen() != 0 {
		t.Fatalf("nil.Clone() unexpected: %#v", c)
	}
	if m := nilScrubber.Merge(a); !m.MatchesValue("sk-alpha-secret-12345") {
		t.Fatalf("nil.Merge(a) missing a")
	}
	if m := a.Merge(nilScrubber); !m.MatchesValue("sk-alpha-secret-12345") {
		t.Fatalf("a.Merge(nil) missing a")
	}
}

func BenchmarkRedactSparseField(b *testing.B) {
	const key = "synthetic-key"
	s := NewSecretScrubber(key, "unmatched-key")
	text := key + strings.Repeat("x", 1<<20)
	b.ReportAllocs()
	for b.Loop() {
		_ = s.RedactOverlapping(text)
	}
}
