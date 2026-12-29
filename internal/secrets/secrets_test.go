package secrets

import (
	"strings"
	"sync"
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

func TestRegisterValueRawJSONAndURLEscapedVariants(t *testing.T) {
	const raw = `p@ss&word"123/a+b` + "\nline2"
	s := NewSecretScrubber()
	s.RegisterValue(raw)
	s.RegisterValue("short") // below MinRedactSecretLen -> ignored

	// Short value must not corrupt ordinary text.
	if got := s.RedactOverlapping("a short sentence"); got != "a short sentence" {
		t.Fatalf("short value corrupted output: %q", got)
	}

	cases := []struct {
		name  string
		input string
	}{
		{"raw", "before " + raw + " after"},
		{"json_go_html", `{"secret":"p@ss\u0026word\"123/a+b\nline2"}`},
		{"json_js_stringify", `{"secret":"p@ss&word\"123/a+b\nline2"}`},
		{"url_query_escape", "q=p%40ss%26word%22123%2Fa%2Bb%0Aline2&ok=1"},
		{"url_encode_uri_component", "u=" + encodeURIComponent(raw) + "&ok=1"},
	}
	for _, tc := range cases {
		got := s.RedactOverlapping(tc.input)
		if strings.Contains(got, "word") || strings.Contains(got, "line2") || !strings.Contains(got, SecretMask) {
			t.Errorf("%s: leaked or unmasked: %q", tc.name, got)
		}
	}

	// DSN registration also redacts the embedded password if printed standalone.
	const dsn = "postgres://app:SynthEmbeddedPass99@db.internal:5432/app"
	s2 := NewSecretScrubber()
	s2.RegisterValue(dsn)
	if got := s2.RedactOverlapping("auth failed for SynthEmbeddedPass99 on db"); got != "auth failed for *** on db" {
		t.Fatalf("embedded DSN password not redacted: %q", got)
	}
	if got := s2.RedactOverlapping("url=" + dsn); got != "url=***" {
		t.Fatalf("full DSN not redacted: %q", got)
	}

	// MySQL and libpq DSN registration also redacts embedded passwords standalone.
	s3 := NewSecretScrubber()
	s3.RegisterValue("appuser:SynthMySQLPass99@tcp(127.0.0.1:3306)/appdb")
	s3.RegisterValue("host=db.local port=5432 user=app password=SynthLibpqPass88 dbname=app")
	if got := s3.RedactOverlapping("mysql err: SynthMySQLPass99 / libpq err: SynthLibpqPass88"); got != "mysql err: *** / libpq err: ***" {
		t.Fatalf("embedded MySQL/libpq DSN passwords not redacted: %q", got)
	}
}

func TestSecretScrubberCloneAndMergeImmutability(t *testing.T) {
	a := NewSecretScrubber("secret-alpha-1111")
	b := NewSecretScrubber("secret-beta-2222")

	cp := a.Clone()
	cp.RegisterValue("secret-clone-only")
	if a.MatchesValue("secret-clone-only") {
		t.Fatalf("mutating clone unexpectedly mutated original")
	}
	a.RegisterValue("secret-orig-only")
	if cp.MatchesValue("secret-orig-only") {
		t.Fatalf("mutating original unexpectedly mutated clone")
	}

	merged := a.Merge(b)
	for _, v := range []string{"secret-alpha-1111", "secret-orig-only", "secret-beta-2222"} {
		if !merged.MatchesValue(v) {
			t.Errorf("merged missing %q", v)
		}
	}
	if a.MatchesValue("secret-beta-2222") || b.MatchesValue("secret-alpha-1111") {
		t.Fatalf("Merge unexpectedly mutated inputs")
	}
	merged.RegisterValue("secret-merged-only")
	if a.MatchesValue("secret-merged-only") || b.MatchesValue("secret-merged-only") {
		t.Fatalf("mutating merged result unexpectedly mutated inputs")
	}

	// Self-merge and nil receivers must not panic or deadlock.
	var nilScrub *SecretScrubber
	if empty := nilScrub.Clone(); empty == nil || empty.MaxSecretLen() != 0 {
		t.Fatalf("nil.Clone() unexpected: %v", empty)
	}
	if empty := nilScrub.Merge(nil); empty == nil || empty.MaxSecretLen() != 0 {
		t.Fatalf("nil.Merge(nil) unexpected: %v", empty)
	}
	if self := a.Merge(a); !self.MatchesValue("secret-alpha-1111") {
		t.Fatalf("self merge lost secret")
	}
	if leftNil := nilScrub.Merge(b); !leftNil.MatchesValue("secret-beta-2222") {
		t.Fatalf("nil.Merge(b) lost secret")
	}
	if rightNil := a.Merge(nil); !rightNil.MatchesValue("secret-alpha-1111") {
		t.Fatalf("a.Merge(nil) lost secret")
	}
}

func TestRedactOverlappingFixedPointCascades(t *testing.T) {
	// Shorter inner secret expands to "***" which forms a LONGER outer secret
	// and then a third-level secret; fixed-point scrubbing catches all levels.
	s := NewSecretScrubber("12345678", "abcd***efgh", "xy***zw12")
	got := s.RedactOverlapping("head xyabcd12345678efghzw12 tail")
	if got != "head *** tail" {
		t.Fatalf("multi-level cascade got %q, want %q", got, "head *** tail")
	}

	// Overlapping secrets with shared middle merge cleanly without leaking tail.
	sOverlap := NewSecretScrubber("abcdef1234", "1234ghijkl")
	if got := sOverlap.RedactOverlapping("before abcdef1234ghijkl after"); got != "before *** after" {
		t.Fatalf("overlap got %q, want %q", got, "before *** after")
	}
}

func TestSecretScrubberConcurrentMergeAndRegister(t *testing.T) {
	a := NewSecretScrubber("alpha-initial-1111")
	b := NewSecretScrubber("beta-initial-2222")
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 40 {
				if id%2 == 0 {
					a.RegisterValue("alpha-dyn-" + strings.Repeat("x", j%5+1) + "-9999")
					m := a.Merge(b)
					_ = m.RedactOverlapping("alpha-initial-1111 beta-initial-2222")
				} else {
					b.RegisterValue("beta-dyn-" + strings.Repeat("y", j%5+1) + "-8888")
					m := b.Merge(a)
					_ = m.Clone().RedactOverlapping("beta-initial-2222 alpha-initial-1111")
				}
			}
		}(i)
	}
	wg.Wait()
}
