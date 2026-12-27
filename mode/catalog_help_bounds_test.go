package mode_test

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/doro/mode"
)

func TestLoadedHelpCountsOnlyPublicExports(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("lib", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	s, err := mode.New(mode.Options{Modules: reg, Redact: func(v string) string {
		if strings.HasPrefix(v, "hidden") {
			return "***"
		}
		return v
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	catalogEval(t, s, `const lib=require("lib"); for(let i=0;i<70;i++) lib["hidden"+i]=i`)
	for _, n := range []int{0, 1, 66} {
		got := catalogEval(t, s, fmt.Sprintf(`for(let i=0;i<%d;i++) lib["visible"+i]=i; help(lib)`, n)).(string)
		if strings.Contains(got, "hidden") || strings.Count(got, "  - visible") != min(n, 64) || strings.Contains(got, "more exports") != (n > 64) || n > 64 && !strings.Contains(got, "(2 more exports)") {
			t.Errorf("public=%d: %.120s", n, got)
		}
	}
}

func TestUnavailableHelpBoundsExpandedText(t *testing.T) {
	s, err := mode.New(mode.Options{UnavailableCapabilities: []mode.UnavailableCapability{{Name: "missing", Reason: "expand"}}, Redact: func(v string) string {
		if v == "expand" {
			return strings.Repeat("界", 6000)
		}
		return v
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := catalogEval(t, s, `help("missing")`).(string)
	if len(got) > 16<<10 || !utf8.ValidString(got) || !strings.HasSuffix(got, "[help truncated]") || !strings.Contains(got, "unavailable") {
		t.Errorf("unexpected help (%d bytes): %.50s", len(got), got)
	}
}
