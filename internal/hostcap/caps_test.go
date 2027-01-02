package hostcap

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/hostcap/capstate"
)

func TestHostCapsCanonicalCombinations(t *testing.T) {
	combos := capstate.CanonicalCombinations()
	if len(combos) != 9 {
		t.Fatalf("len(CanonicalCombinations()) = %d, want 9", len(combos))
	}

	want := []struct {
		caps         HostCaps
		names        []string
		formatted    string
		requiresTust bool
		hasFS        bool
		hasFSWrite   bool
		hasWorkspace bool
		nonRunProc   bool
		runProc      bool
	}{
		{HostCaps{FS: FSNone, Exec: false, Env: false}, []string{}, "none", false, false, false, false, false, true},
		{HostCaps{FS: FSNone, Exec: false, Env: true}, []string{"env"}, "env", true, false, false, false, true, true},
		{HostCaps{FS: FSNone, Exec: true, Env: true}, []string{"exec", "env"}, "exec,env", true, false, false, true, true, true},
		{HostCaps{FS: FSRead, Exec: false, Env: false}, []string{"fs:read"}, "fs:read", false, true, false, true, false, true},
		{HostCaps{FS: FSRead, Exec: false, Env: true}, []string{"fs:read", "env"}, "fs:read,env", true, true, false, true, true, true},
		{HostCaps{FS: FSRead, Exec: true, Env: true}, []string{"fs:read", "exec", "env"}, "fs:read,exec,env", true, true, false, true, true, true},
		{HostCaps{FS: FSReadWrite, Exec: false, Env: false}, []string{"fs"}, "fs", true, true, true, true, false, true},
		{HostCaps{FS: FSReadWrite, Exec: false, Env: true}, []string{"fs", "env"}, "fs,env", true, true, true, true, true, true},
		{HostCaps{FS: FSReadWrite, Exec: true, Env: true}, []string{"fs", "exec", "env"}, "fs,exec,env", true, true, true, true, true, true},
	}

	for i, tc := range want {
		got := combos[i]
		if got != tc.caps {
			t.Errorf("combo[%d] = %+v, want %+v", i, got, tc.caps)
		}
		if err := got.Validate(); err != nil {
			t.Errorf("combo[%d].Validate() = %v", i, err)
		}
		if !slices.Equal(got.Names(), tc.names) {
			t.Errorf("combo[%d].Names() = %v, want %v", i, got.Names(), tc.names)
		}
		if got.Names() == nil {
			t.Errorf("combo[%d].Names() returned nil slice, want non-nil", i)
		}
		if got.String() != tc.formatted {
			t.Errorf("combo[%d].String() = %q, want %q", i, got.String(), tc.formatted)
		}
		if got.RequiresTrustMode() != tc.requiresTust {
			t.Errorf("combo[%d] (%s) RequiresTrustMode() = %v, want %v", i, tc.formatted, got.RequiresTrustMode(), tc.requiresTust)
		}
		if got.HasFS() != tc.hasFS || got.HasFSWrite() != tc.hasFSWrite || got.HasWorkspace() != tc.hasWorkspace {
			t.Errorf("combo[%d] (%s) flags fs=%v write=%v ws=%v, want %v/%v/%v",
				i, tc.formatted, got.HasFS(), got.HasFSWrite(), got.HasWorkspace(), tc.hasFS, tc.hasFSWrite, tc.hasWorkspace)
		}
		if got.HasProcess(false) != tc.nonRunProc || got.HasProcess(true) != tc.runProc {
			t.Errorf("combo[%d] (%s) HasProcess(false/true) = %v/%v, want %v/%v",
				i, tc.formatted, got.HasProcess(false), got.HasProcess(true), tc.nonRunProc, tc.runProc)
		}

		// Round-trip Parse(formatted) and ParseList(names).
		parsed, err := Parse(tc.formatted)
		if err != nil || !parsed.Equal(tc.caps) {
			t.Errorf("Parse(%q) = (%+v, %v), want %+v", tc.formatted, parsed, err, tc.caps)
		}
		fromList, err := ParseList(tc.names)
		if err != nil || !fromList.Equal(tc.caps) {
			t.Errorf("ParseList(%v) = (%+v, %v), want %+v", tc.names, fromList, err, tc.caps)
		}
	}
}

func TestHostCapsParseAndNormalization(t *testing.T) {
	validCases := []struct {
		raw  string
		want HostCaps
		str  string
	}{
		{"none", None(), "none"},
		{"  none  ", None(), "none"},
		{"fs:read", ReadOnly(), "fs:read"},
		{"fs", HostCaps{FS: FSReadWrite}, "fs"},
		{"fs:read,fs", HostCaps{FS: FSReadWrite}, "fs"},
		{"fs,fs:read", HostCaps{FS: FSReadWrite}, "fs"},
		{"env", HostCaps{Env: true}, "env"},
		{"env,env", HostCaps{Env: true}, "env"},
		{"exec", HostCaps{Exec: true, Env: true}, "exec,env"},
		{"exec,env", HostCaps{Exec: true, Env: true}, "exec,env"},
		{"env,exec", HostCaps{Exec: true, Env: true}, "exec,env"},
		{"fs:read,exec", HostCaps{FS: FSRead, Exec: true, Env: true}, "fs:read,exec,env"},
		{"exec,fs:read", HostCaps{FS: FSRead, Exec: true, Env: true}, "fs:read,exec,env"},
		{"fs,exec", FullLocal(), "fs,exec,env"},
		{"exec,fs", FullLocal(), "fs,exec,env"},
		{"fs,exec,env", FullLocal(), "fs,exec,env"},
		{"fs:read,fs,env,exec", FullLocal(), "fs,exec,env"},
	}

	for _, tc := range validCases {
		got, err := Parse(tc.raw)
		if err != nil {
			t.Errorf("Parse(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("Parse(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
		if got.String() != tc.str {
			t.Errorf("Parse(%q).String() = %q, want %q", tc.raw, got.String(), tc.str)
		}
	}

	// Normalization of raw struct with Exec=true, Env=false implies Env=true.
	unnorm := HostCaps{FS: FSRead, Exec: true, Env: false}
	if !unnorm.Normalize().Env {
		t.Fatal("Normalize() did not imply Env when Exec=true")
	}
	if !unnorm.Equal(HostCaps{FS: FSRead, Exec: true, Env: true}) {
		t.Fatal("Equal() did not normalize Exec=>Env")
	}

	// ParseSpecs merges repeated CLI values cleanly.
	merged, err := ParseSpecs([]string{"fs:read", "exec", "fs"})
	if err != nil || merged != FullLocal() {
		t.Fatalf("ParseSpecs merge = (%+v, %v), want FullLocal", merged, err)
	}

	// ParseList accepts empty slice as None().
	emptyList, err := ParseList([]string{})
	if err != nil || !emptyList.IsEmpty() {
		t.Fatalf("ParseList([]) = (%+v, %v), want empty", emptyList, err)
	}
}

func TestHostCapsRejectInvalidInputs(t *testing.T) {
	invalidRaw := []struct {
		raw     string
		wantSub string
	}{
		{"", "empty"},
		{"   ", "empty"},
		{",", "empty"},
		{"fs,", "empty"},
		{",exec", "empty"},
		{"fs,,exec", "empty"},
		{"all", "not supported"},
		{"ALL", "not supported"},
		{"fs,all", "not supported"},
		{"none,fs", "standalone"},
		{"fs:read,none", "standalone"},
		{"none,env", "standalone"},
		{"none,none", "standalone"},
		{"coding", "unknown"},
		{"readonly", "unknown"},
		{"fs:write", "unknown"},
		{"process", "unknown"},
		{"FS", "unknown"},
	}

	for _, tc := range invalidRaw {
		_, err := Parse(tc.raw)
		if !errors.Is(err, ErrInvalidHostCap) {
			t.Errorf("Parse(%q) error = %v, want ErrInvalidHostCap", tc.raw, err)
			continue
		}
		if !strings.Contains(strings.ToLower(err.Error()), tc.wantSub) {
			t.Errorf("Parse(%q) error = %q, want substring %q", tc.raw, err.Error(), tc.wantSub)
		}
	}

	if _, err := ParseSpecs(nil); !errors.Is(err, ErrInvalidHostCap) {
		t.Errorf("ParseSpecs(nil) = %v, want ErrInvalidHostCap", err)
	}
	if _, err := ParseSpecs([]string{"none", "fs:read"}); !errors.Is(err, ErrInvalidHostCap) {
		t.Errorf("ParseSpecs([none, fs:read]) = %v, want ErrInvalidHostCap", err)
	}
	if _, err := ParseList([]string{"fs,exec"}); !errors.Is(err, ErrInvalidHostCap) {
		t.Errorf("ParseList([fs,exec]) = %v, want ErrInvalidHostCap", err)
	}
	if _, err := ParseList([]string{"none", "env"}); !errors.Is(err, ErrInvalidHostCap) {
		t.Errorf("ParseList([none, env]) = %v, want ErrInvalidHostCap", err)
	}
	if err := (HostCaps{FS: FSAccess(99)}).Validate(); !errors.Is(err, ErrInvalidHostCap) {
		t.Errorf("Validate(invalid FSAccess) = %v, want ErrInvalidHostCap", err)
	}
}
