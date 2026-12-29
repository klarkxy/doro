package hostcap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/klarkxy/doro/internal/pathguard"
)

func TestCaptureCWDBeforeFirstPresetCall(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	w, err := newWorkspace(ApplyOptions{WorkDir: root, ConfineWorkDir: true})
	if err != nil {
		t.Fatal(err)
	}
	// An embedder can leave the logical CWD empty to use the registry's
	// default root. A host-specific save may be the first async operation.
	ctx := BindWindow("", nil, nil, nil)(t.Context())
	saved := pathguard.CaptureCWD(ctx)
	if _, err := w.workspaceCD(ctx, []any{"sub"}); err != nil {
		t.Fatal(err)
	}
	if got := w.guard.EffectiveCWD(saved); got != w.guard.PrimaryRoot() {
		t.Fatalf("pending save followed a later cd to %q", got)
	}
	if got := w.guard.EffectiveCWD(ctx); got != filepath.Join(w.guard.PrimaryRoot(), "sub") {
		t.Fatalf("live directory not updated: %q", got)
	}
	saved = pathguard.CaptureCWD(ctx)
	if _, err := w.workspaceCD(ctx, []any{".."}); err != nil {
		t.Fatal(err)
	}
	if got := w.guard.EffectiveCWD(saved); got != filepath.Join(w.guard.PrimaryRoot(), "sub") {
		t.Fatalf("resolved directory not captured: %q", got)
	}
}

func TestBindWindowSharedStdin(t *testing.T) {
	const line = "shared fixture"
	w, err := newWorkspace(ApplyOptions{WorkDir: t.TempDir(), Stdin: strings.NewReader(line)})
	if err != nil {
		t.Fatal(err)
	}
	windows := []*WindowState{w.state}
	for range 8 {
		bind := BindWindow("", nil, nil, nil)
		windows = append(windows, w.activeState(bind(t.Context())))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := windows[1].ReadStdin(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// One reader belongs to the configured registry. All bindings of that
	// registry should see one cached result, even with concurrent first reads.
	var wg sync.WaitGroup
	for _, s := range windows {
		wg.Go(func() {
			for range 2 {
				if got, err := s.ReadStdin(t.Context()); err != nil || got != line {
					t.Errorf("stdin = %q, %v", got, err)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestBindWindowExplicitState(t *testing.T) {
	dir := t.TempDir()
	fixtureErr := errors.New("unreadable")
	w, err := newWorkspace(ApplyOptions{WorkDir: dir, InitialEnv: []string{"EXAMPLE=base"}, Stdin: iotest.ErrReader(fixtureErr)})
	if err != nil {
		t.Fatal(err)
	}
	bind := BindWindow(dir, map[string]string{"EXAMPLE": "fromBinding"}, nil, nil)
	explicit, err := NewWindowState(ApplyOptions{WorkDir: dir, InitialEnv: []string{"EXAMPLE=caller"}, Stdin: strings.NewReader("personal")})
	if err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []context.Context{bind(WithWindowState(t.Context(), explicit)), WithWindowState(bind(t.Context()), explicit)} {
		if w.activeState(ctx) != explicit {
			t.Fatal("lost explicitly supplied state")
		}
		if got, err := w.activeState(ctx).ReadStdin(ctx); err != nil || got != "personal" {
			t.Fatalf("stdin = %q, %v", got, err)
		}
	}
	state := w.activeState(bind(t.Context()))
	if got, _ := state.EnvGet("EXAMPLE"); got != "fromBinding" {
		t.Fatalf("binding = %q", got)
	}
	if got, _ := w.state.EnvGet("EXAMPLE"); got != "base" {
		t.Fatalf("base = %q", got)
	}
	if got, _ := explicit.EnvGet("EXAMPLE"); got != "caller" {
		t.Fatalf("explicit = %q", got)
	}
	for _, s := range []*WindowState{state, w.state} {
		if _, err := s.ReadStdin(t.Context()); !errors.Is(err, fixtureErr) {
			t.Fatal(err)
		}
	}
}
