package npmpkg

import (
	"errors"
	"slices"
	"testing"
)

func TestSemverParseAndCompare(t *testing.T) {
	validCases := []struct {
		raw  string
		want string
	}{
		{"1.2.3", "1.2.3"},
		{"v1.2.3", "1.2.3"},
		{"=1.2.3", "1.2.3"},
		{"  v= 0.0.0 ", "0.0.0"},
		{"1.0.0-alpha.1", "1.0.0-alpha.1"},
		{"1.0.0-0.3.7", "1.0.0-0.3.7"},
		{"1.0.0-x.7.z.92", "1.0.0-x.7.z.92"},
		{"1.0.0+20130313144700", "1.0.0+20130313144700"},
		{"1.0.0-beta+exp.sha.5114f85", "1.0.0-beta+exp.sha.5114f85"},
	}
	for _, tc := range validCases {
		v, err := ParseVersion(tc.raw)
		if err != nil {
			t.Fatalf("ParseVersion(%q) unexpected error: %v", tc.raw, err)
		}
		if got := v.String(); got != tc.want {
			t.Fatalf("ParseVersion(%q).String() = %q, want %q", tc.raw, got, tc.want)
		}
	}

	invalidCases := []string{
		"",
		"1",
		"1.2",
		"1.2.3.4",
		"01.2.3",
		"1.02.3",
		"1.2.03",
		"1.2.3-",
		"1.2.3+",
		"1.2.3-01",
		"1.2.3-alpha..1",
		"1.2.3-alpha_1",
		"abc.def.ghi",
	}
	for _, raw := range invalidCases {
		if _, err := ParseVersion(raw); !errors.Is(err, ErrSemverInvalid) {
			t.Fatalf("ParseVersion(%q) = %v, want ErrSemverInvalid", raw, err)
		}
	}

	// SemVer 2.0.0 canonical precedence chain.
	ordered := []string{
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-alpha.beta",
		"1.0.0-beta",
		"1.0.0-beta.2",
		"1.0.0-beta.11",
		"1.0.0-beta.9999999999999999999999",
		"1.0.0-rc.1",
		"1.0.0",
		"1.0.1",
		"1.1.0",
		"2.0.0-0",
		"2.0.0-alpha",
		"2.0.0",
	}
	for i := 0; i < len(ordered)-1; i++ {
		a, err := ParseVersion(ordered[i])
		if err != nil {
			t.Fatalf("parse %q: %v", ordered[i], err)
		}
		b, err := ParseVersion(ordered[i+1])
		if err != nil {
			t.Fatalf("parse %q: %v", ordered[i+1], err)
		}
		if cmp := CompareVersions(a, b); cmp >= 0 {
			t.Fatalf("CompareVersions(%q, %q) = %d, want < 0", ordered[i], ordered[i+1], cmp)
		}
		if cmp := CompareVersions(b, a); cmp <= 0 {
			t.Fatalf("CompareVersions(%q, %q) = %d, want > 0", ordered[i+1], ordered[i], cmp)
		}
	}

	// Build metadata must be ignored in precedence.
	v1, _ := ParseVersion("1.2.3+build.1")
	v2, _ := ParseVersion("1.2.3+build.999")
	if CompareVersions(v1, v2) != 0 {
		t.Fatalf("build metadata should not affect precedence")
	}

	shuffled := []string{"1.0.0", "2.0.0-alpha.1", "1.0.0-beta.2", "2.0.0", "1.0.0-beta.11"}
	SortVersionsDesc(shuffled)
	wantDesc := []string{"2.0.0", "2.0.0-alpha.1", "1.0.0", "1.0.0-beta.11", "1.0.0-beta.2"}
	if !slices.Equal(shuffled, wantDesc) {
		t.Fatalf("SortVersionsDesc = %v, want %v", shuffled, wantDesc)
	}
}

func TestSemverRangesNodeCompat(t *testing.T) {
	// Differential vectors aligned with node-semver (semver@7.8.6) default mode (includePrerelease: false).
	cases := []struct {
		rangeExpr string
		ver       string
		want      bool
	}{
		// Exact, wildcard, empty
		{"", "1.2.3", true},
		{"", "1.2.3-alpha.1", false},
		{"*", "0.0.1", true},
		{"*", "1.0.0-rc.1", false},
		{"x", "2.3.4", true},
		{"X", "2.3.4", true},
		{"1.2.3", "1.2.3", true},
		{"1.2.3", "1.2.4", false},
		{"=v1.2.3", "1.2.3", true},

		// X-ranges & partials
		{"1", "1.0.0", true},
		{"1", "1.9.9", true},
		{"1", "2.0.0-alpha.1", false},
		{"1", "2.0.0", false},
		{"1.2", "1.2.0", true},
		{"1.2", "1.2.9", true},
		{"1.2", "1.3.0-alpha.1", false},
		{"1.2.x", "1.2.5", true},
		{"1.2.X", "1.3.0", false},
		{"1.x", "1.5.0-alpha.1", false},

		// Caret ranges (^): major > 0, major == 0 minor > 0, major == 0 minor == 0
		{"^1.2.3", "1.2.3", true},
		{"^1.2.3", "1.9.9", true},
		{"^1.2.3", "1.2.2", false},
		{"^1.2.3", "2.0.0", false},
		{"^1.2.3", "2.0.0-alpha.1", false},
		{"^1.2.3", "1.5.0-alpha.1", false},
		{"^0.2.3", "0.2.3", true},
		{"^0.2.3", "0.2.9", true},
		{"^0.2.3", "0.3.0", false},
		{"^0.2.3", "0.3.0-alpha.1", false},
		{"^0.0.3", "0.0.3", true},
		{"^0.0.3", "0.0.4", false},
		{"^0.0.3", "0.0.4-alpha.1", false},
		{"^0.0.3-beta", "0.0.3-beta", true},
		{"^0.0.3-beta", "0.0.3-beta.2", true},
		{"^0.0.3-beta", "0.0.3", true},
		{"^0.0.3-beta", "0.0.4-alpha.1", false},
		{"^0.0.3-beta", "0.0.4", false},
		{"^1.2.3-beta.2", "1.2.3-beta.4", true},
		{"^1.2.3-beta.2", "1.2.3", true},
		{"^1.2.3-beta.2", "1.5.0", true},
		{"^1.2.3-beta.2", "1.2.4-beta.2", false},
		{"^1.2.3-beta.2", "1.2.3-beta.1", false},
		{"^0.0.x", "0.0.5", true},
		{"^0.0.x", "0.1.0", false},
		{"^0.x", "0.9.5", true},
		{"^0.x", "1.0.0", false},
		{"^1.2.x", "1.9.0", true},
		{"^1.2.x", "2.0.0", false},

		// Tilde ranges (~ and ~>)
		{"~1.2.3", "1.2.3", true},
		{"~1.2.3", "1.2.9", true},
		{"~1.2.3", "1.3.0", false},
		{"~1.2.3", "1.3.0-alpha.1", false},
		{"~>1.2.3", "1.2.5", true},
		{"~1.2", "1.2.9", true},
		{"~1.2", "1.3.0", false},
		{"~1", "1.9.9", true},
		{"~1", "2.0.0", false},
		{"~0.2.3", "0.2.9", true},
		{"~0.2.3", "0.3.0", false},
		{"~0.0.0", "0.0.5", true},
		{"~0.0.0", "0.1.0", false},

		// Hyphen ranges
		{"1.2.3 - 2.3.4", "1.2.3", true},
		{"1.2.3 - 2.3.4", "2.3.4", true},
		{"1.2.3 - 2.3.4", "1.2.2", false},
		{"1.2.3 - 2.3.4", "2.3.5", false},
		{"1.2 - 2.3.4", "1.2.0", true},
		{"1.2 - 2.3.4", "2.3.4", true},
		{"1.2.3 - 2.3", "2.3.9", true},
		{"1.2.3 - 2.3", "2.4.0", false},
		{"1.2.3 - 2", "2.9.9", true},
		{"1.2.3 - 2", "3.0.0", false},

		// Primitive comparators, whitespace, commas, and OR
		{">=1.0.0 <2.0.0", "1.5.0", true},
		{">=1.0.0 <2.0.0", "2.0.0", false},
		{">=1.0.0 <2.0.0", "2.0.0-alpha.1", false},
		{">= 1.0.0, < 2.0.0", "1.9.9", true},
		{">1.2.x", "1.3.0", true},
		{">1.2.x", "1.2.9", false},
		{">1.2.x", "1.3.0-alpha.1", false},
		{"<=2.x", "2.9.9", true},
		{"<=2.x", "3.0.0", false},
		{"<2.0.0", "2.0.0-alpha.1", false},
		{"^1.0.0 || ^3.0.0", "1.4.0", true},
		{"^1.0.0 || ^3.0.0", "2.0.0", false},
		{"^1.0.0 || ^3.0.0", "3.2.1", true},
		{"1.0.0 - 2.0.0 <1.5.0", "1.4.9", true},
		{"1.0.0 - 2.0.0 <1.5.0", "1.5.0", false},
	}

	for _, tc := range cases {
		r, err := ParseRange(tc.rangeExpr)
		if err != nil {
			t.Fatalf("ParseRange(%q) unexpected error: %v", tc.rangeExpr, err)
		}
		v, err := ParseVersion(tc.ver)
		if err != nil {
			t.Fatalf("ParseVersion(%q) unexpected error: %v", tc.ver, err)
		}
		if got := r.Match(v); got != tc.want {
			t.Errorf("Range(%q).Match(%q) = %v, want %v", tc.rangeExpr, tc.ver, got, tc.want)
		}
	}

	// Highest matching version selection.
	pool := []string{"1.0.0", "1.2.0", "1.9.3", "2.0.0-rc.1", "2.0.0", "2.1.0", "invalid"}
	best, found, err := MaxSatisfyingStrings(pool, "^1.2.0")
	if err != nil || !found || best != "1.9.3" {
		t.Fatalf("MaxSatisfyingStrings(^1.2.0) = (%q, %v, %v), want (1.9.3, true, nil)", best, found, err)
	}
	best, found, err = MaxSatisfyingStrings(pool, "^2.0.0-alpha.1")
	if err != nil || !found || best != "2.1.0" {
		t.Fatalf("MaxSatisfyingStrings(^2.0.0-alpha.1) = (%q, %v, %v), want (2.1.0, true, nil)", best, found, err)
	}
	best, found, err = MaxSatisfyingStrings([]string{"2.0.0-alpha.1", "2.0.0-rc.1", "2.1.0-alpha.1"}, "^2.0.0-alpha.1")
	if err != nil || !found || best != "2.0.0-rc.1" {
		t.Fatalf("MaxSatisfyingStrings prerelease tuple = (%q, %v, %v), want (2.0.0-rc.1, true, nil)", best, found, err)
	}
	if _, err := ParseRange("not-a-range"); !errors.Is(err, ErrSemverInvalid) {
		t.Fatalf("ParseRange(invalid) = %v, want ErrSemverInvalid", err)
	}
}
