package preset

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestDefaultRegistryRegistersCodingAndReadOnlyButDefaultsToZeroActiveModules(t *testing.T) {
	reg := DefaultRegistry()
	wantNames := []string{CodingPresetName, ReadOnlyPresetName}
	if names := reg.Names(); !reflect.DeepEqual(names, wantNames) {
		t.Fatalf("DefaultRegistry().Names() = %v, want %v", names, wantNames)
	}
	list := reg.List()
	if len(list) != 2 ||
		list[0].Name != CodingPresetName || !list[0].RequiresTrustMode ||
		list[1].Name != ReadOnlyPresetName || list[1].RequiresTrustMode {
		t.Fatalf("DefaultRegistry().List() = %+v, want [coding(trust=true), readonly(trust=false)]", list)
	}

	// Omitting presets MUST still build zero modules across all modes.
	res, err := reg.Build(context.Background(), nil, ApplyOptions{}, nil)
	if err != nil {
		t.Fatalf("Build(nil) error: %v", err)
	}
	defer res.Close()

	if res.Registry != nil {
		t.Fatalf("expected nil mode registry when zero presets and no source loader")
	}
	if len(res.Presets) != 0 || len(res.Modules) != 0 {
		t.Fatalf("expected empty presets/modules, got presets=%v modules=%v", res.Presets, res.Modules)
	}
}

func TestRegistryRegisterValidationAndUnknownList(t *testing.T) {
	reg := NewRegistry()

	if _, err := reg.Resolve([]string{"missing"}); !errors.Is(err, ErrUnknownPreset) || !strings.Contains(err.Error(), "no presets are currently registered") {
		t.Fatalf("Resolve unknown on empty registry: got %v", err)
	}

	if err := reg.Register(nil); !errors.Is(err, ErrInvalidPresetName) {
		t.Fatalf("Register(nil) = %v, want ErrInvalidPresetName", err)
	}
	for _, bad := range []string{"", "UPPER", "-bad", "a/b", "a b"} {
		if err := reg.Register(FuncPreset{PresetName: bad}); !errors.Is(err, ErrInvalidPresetName) {
			t.Errorf("Register(%q) = %v, want ErrInvalidPresetName", bad, err)
		}
	}

	if err := reg.Register(FuncPreset{PresetName: "beta", PresetDescription: "second"}); err != nil {
		t.Fatalf("register beta: %v", err)
	}
	if err := reg.Register(FuncPreset{PresetName: "alpha", PresetDescription: "first"}); err != nil {
		t.Fatalf("register alpha: %v", err)
	}
	if err := reg.Register(FuncPreset{PresetName: "alpha"}); !errors.Is(err, ErrDuplicatePreset) {
		t.Fatalf("duplicate register = %v, want ErrDuplicatePreset", err)
	}

	if got := reg.Names(); !reflect.DeepEqual(got, []string{"alpha", "beta"}) {
		t.Fatalf("Names() = %v, want [alpha beta]", got)
	}

	_, err := reg.Resolve([]string{"gamma"})
	if !errors.Is(err, ErrUnknownPreset) {
		t.Fatalf("Resolve(gamma) err = %v, want ErrUnknownPreset", err)
	}
	if !strings.Contains(err.Error(), "alpha, beta") {
		t.Fatalf("unknown preset error should list known presets, got: %v", err)
	}
}

func TestRegistryBuildTrustModeModulesAndCleanup(t *testing.T) {
	reg := NewRegistry()

	var cleaned []string
	if err := reg.Register(FuncPreset{
		PresetName:        "safe",
		PresetDescription: "read-only helper",
		ApplyFunc: func(ctx context.Context, opts ApplyOptions, mreg *mode.StaticRegistry) error {
			opts.RegisterCleanup(func() error {
				cleaned = append(cleaned, "safe")
				return nil
			})
			return mreg.RegisterNative("safe/util", map[string]any{
				"answer": 42,
			})
		},
	}); err != nil {
		t.Fatalf("register safe: %v", err)
	}

	if err := reg.Register(FuncPreset{
		PresetName:        "trusted",
		PresetDescription: "requires trust mode",
		NeedsTrustMode:    true,
		ApplyFunc: func(ctx context.Context, opts ApplyOptions, mreg *mode.StaticRegistry) error {
			opts.RegisterCleanup(func() error {
				cleaned = append(cleaned, "trusted")
				return nil
			})
			return mreg.RegisterNative("trusted/exec", map[string]any{
				"ok": true,
			})
		},
	}); err != nil {
		t.Fatalf("register trusted: %v", err)
	}

	// Applying trusted preset without TrustMode must fail cleanly before Apply runs.
	if _, err := reg.Build(context.Background(), []string{"safe", "trusted"}, ApplyOptions{TrustMode: false}, nil); !errors.Is(err, ErrPresetRequiresTrustMode) {
		t.Fatalf("Build without TrustMode err = %v, want ErrPresetRequiresTrustMode", err)
	}
	if len(cleaned) != 0 {
		t.Fatalf("no preset should have run when trust check fails, cleaned=%v", cleaned)
	}

	// Applying both with TrustMode succeeds, deduplicates repeated names, and runs cleanups LIFO.
	res, err := reg.Build(context.Background(), []string{"safe", "trusted", "safe"}, ApplyOptions{TrustMode: true}, nil)
	if err != nil {
		t.Fatalf("Build with TrustMode: %v", err)
	}
	if !reflect.DeepEqual(res.Modules, []string{"safe/util", "trusted/exec"}) {
		t.Fatalf("Modules = %v, want [safe/util trusted/exec]", res.Modules)
	}
	if len(res.Presets) != 2 || res.Presets[0].Name != "safe" || res.Presets[1].Name != "trusted" {
		t.Fatalf("Presets = %+v", res.Presets)
	}

	// Verify registered modules actually execute in a doro mode session.
	runRes, err := mode.Run(context.Background(), mode.Options{Modules: res.Registry}, mode.Request{
		Code: `const u = require("safe/util"); const e = require("trusted/exec"); ({ a: u.answer, ok: e.ok })`,
	})
	if err != nil {
		t.Fatalf("mode.Run with preset modules: %v", err)
	}
	want := map[string]any{"a": int64(42), "ok": true}
	if !reflect.DeepEqual(runRes.Value, want) {
		t.Fatalf("mode.Run value = %#v, want %#v", runRes.Value, want)
	}

	if err := res.Close(); err != nil {
		t.Fatalf("res.Close: %v", err)
	}
	if !reflect.DeepEqual(cleaned, []string{"trusted", "safe"}) {
		t.Fatalf("cleanup order = %v, want [trusted safe]", cleaned)
	}
	// Closing twice is a safe no-op.
	if err := res.Close(); err != nil {
		t.Fatalf("second res.Close: %v", err)
	}
}

func TestRegistryBuildCleansUpOnPartialApplyFailure(t *testing.T) {
	reg := NewRegistry()
	var closedFirst bool
	boom := errors.New("apply boom")

	_ = reg.Register(FuncPreset{
		PresetName: "first",
		ApplyFunc: func(ctx context.Context, opts ApplyOptions, mreg *mode.StaticRegistry) error {
			opts.RegisterCleanup(func() error {
				closedFirst = true
				return nil
			})
			return nil
		},
	})
	_ = reg.Register(FuncPreset{
		PresetName: "second",
		ApplyFunc: func(ctx context.Context, opts ApplyOptions, mreg *mode.StaticRegistry) error {
			return boom
		},
	})

	_, err := reg.Build(context.Background(), []string{"first", "second"}, ApplyOptions{TrustMode: true}, nil)
	if !errors.Is(err, boom) {
		t.Fatalf("expected wrapped boom error, got %v", err)
	}
	if !closedFirst {
		t.Fatalf("expected cleanup of first preset to run when second preset fails")
	}
}
