package mode_test

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func BenchmarkSessionNew(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		s, err := mode.New(mode.Options{})
		if err != nil {
			b.Fatal(err)
		}
		_ = s.Close()
	}
}

func BenchmarkSessionSubmitSimple(b *testing.B) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := s.Submit(ctx, mode.Request{Code: `1 + 2 * 3`}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSessionSubmitBootstrapLike(b *testing.B) {
	// Representative ~40-line JS snippet executed on turn-1 of fresh VMs.
	snippet := `"use strict";
(function() {
  const levels = ["log", "info", "debug", "warn", "error"];
  function fmt(v) {
    if (v === undefined) return "undefined";
    if (v === null) return "null";
    if (typeof v === "string") return v;
    return String(v);
  }
  const out = {};
  for (let i = 0; i < levels.length; i++) {
    out[levels[i]] = fmt(i);
  }
  globalThis.__benchInit = out;
})();`
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s, err := mode.New(mode.Options{})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := s.Submit(ctx, mode.Request{Code: snippet}); err != nil {
			_ = s.Close()
			b.Fatal(err)
		}
		_ = s.Close()
	}
}

func BenchmarkSessionRequireCJS(b *testing.B) {
	reg := mode.NewStaticRegistry(nil)
	src := strings.Repeat("function helper(x) { return x + 1; }\n", 80) + "module.exports = { run: helper };\n"
	if err := reg.RegisterSource("/node_modules/benchmod/index.js", []byte(src)); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		s, err := mode.New(mode.Options{Modules: reg})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := s.Submit(ctx, mode.Request{Code: `require("benchmod").run(41)`}); err != nil {
			_ = s.Close()
			b.Fatal(err)
		}
		_ = s.Close()
	}
}
