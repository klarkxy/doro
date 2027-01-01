package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/mode"
)

func newWindowTestManager(t *testing.T, cfg Config) *Manager {
	t.Helper()
	m, err := NewManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m
}

func TestLogicalTurnFloorAcrossGenerations(t *testing.T) {
	key := SessionKey{Name: "floor"}
	store, err := NewFileArchiveStore(FileArchiveStoreConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{ArchiveStore: store, VMFactory: ModeVMFactory(mode.Options{})}
	m := newWindowTestManager(t, cfg)
	submit := func(minimum int64, code string, want int) {
		t.Helper()
		got, err := m.Submit(t.Context(), key, mode.Request{MinTurnSeq: minimum, Code: code}, SubmitOptions{LogicalTurnSeq: true})
		if err != nil || got.Result.TurnSeq != int64(want) || got.Turn != want {
			t.Fatalf("floor %d: receipt=%d history=%d want %d err=%v", minimum, got.Result.TurnSeq, got.Turn, want, err)
		}
	}
	submit(40, "41", 40)
	rejected, err := m.Submit(t.Context(), key, mode.Request{MinTurnSeq: mode.MaxSafeInteger + 1, Code: "1"}, SubmitOptions{LogicalTurnSeq: true})
	if err == nil || rejected.Result.TurnSeq != 0 || rejected.Turn != 0 {
		t.Fatalf("rejected request acquired a public number: %+v, %v", rejected, err)
	}
	submit(2, "_40+1", 41)
	if _, err := m.Reset(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	submit(0, "1", 42)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = newWindowTestManager(t, cfg)
	submit(0, "2", 43)
	snap, _ := m.Get(key)
	var seq []int
	for _, rec := range snap.History {
		seq = append(seq, rec.Turn)
	}
	if !slices.Equal(seq, []int{40, 41, 42, 43}) || snap.TurnCount != 43 {
		t.Fatalf("history=%v high water mark=%d", seq, snap.TurnCount)
	}
}

func windowFixtureRoot(t *testing.T) string {
	t.Helper()
	root := ResolveWorkspaceDir(t.TempDir())
	if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestWindowArchivedMetadataAndImplicitRoot(t *testing.T) {
	root := windowFixtureRoot(t)
	key := SessionKey{Name: "archive-metadata"}
	store, err := NewFileArchiveStore(FileArchiveStoreConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{ArchiveStore: store, VMFactory: ModeVMFactoryWithBuilder(func(ctx context.Context, spec VMSpec) (mode.Options, func() error, error) {
		dir := spec.InitialCWD
		if dir == "" {
			dir = root
		}
		reg, err := hostcap.Build(ctx, hostcap.FullLocal(), hostcap.ApplyOptions{WorkDir: dir, ConfineWorkDir: true, TrustMode: true, InitialEnv: []string{"WINDOW_BASE=base"}}, nil)
		if err != nil {
			return mode.Options{}, nil, err
		}
		return mode.Options{Modules: reg.Registry}, reg.Close, nil
	})}
	m := newWindowTestManager(t, cfg)
	run := func(code string) any {
		t.Helper()
		got, err := m.Submit(t.Context(), key, mode.Request{Code: code}, SubmitOptions{})
		if err != nil {
			t.Fatalf("code %q: %v", code, err)
		}
		return got.Result.Value
	}
	run(`const keepOnDisk = 9; delete require("process").env.WINDOW_BASE; require("workspace").cd("sub")`)
	if _, err := m.Archive(t.Context(), key, ArchiveReasonManual); err != nil {
		t.Fatal(err)
	}
	before, err := store.Load(t.Context(), key)
	if err != nil || before == nil || !slices.Contains(before.UnsetEnv, "WINDOW_BASE") || len(before.Archive.Bindings) == 0 {
		t.Fatalf("missing initial archive data: %+v %v", before, err)
	}
	if _, err := m.UpdateEnvironment(key, nil, map[string]string{"WINDOW_EXTRA": "updated"}, []string{"WINDOW_BASE"}); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := store.Load(t.Context(), key)
	if err != nil || after == nil {
		t.Fatalf("missing updated archive: %v", err)
	}
	if after.InitialCWD != root {
		t.Errorf("initial directory=%q want %q", after.InitialCWD, root)
	}
	if after.Env["WINDOW_EXTRA"] != "updated" || len(after.UnsetEnv) != 0 {
		t.Errorf("archived environment not updated: %+v %v", after.Env, after.UnsetEnv)
	}
	if !after.Archive.ArchivedAt.Equal(before.Archive.ArchivedAt) || len(after.Archive.Bindings) != len(before.Archive.Bindings) || len(after.History) != 1 {
		t.Error("updating metadata replaced archive payload")
	}
	m = newWindowTestManager(t, cfg)
	if got := run(`[require("process").env.WINDOW_BASE, require("process").env.WINDOW_EXTRA].join("|")`); got != "base|updated" {
		t.Errorf("environment after restart: %v", got)
	}
	if got := run(`require("workspace").cd("..")`); got != filepath.ToSlash(root) {
		t.Errorf("restored directory %v", got)
	}
}

func TestWindowBootstrapLifecycle(t *testing.T) {
	root := windowFixtureRoot(t)
	reg, err := hostcap.Build(t.Context(), hostcap.FullLocal(), hostcap.ApplyOptions{WorkDir: root, ConfineWorkDir: true, TrustMode: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	key := SessionKey{Name: "boot"}
	var onChange, failed func(hostcap.WindowChange)
	fail := false
	cfg := Config{VMFactory: func(ctx context.Context, spec VMSpec) (VM, error) {
		onChange = spec.onWindowChange
		if fail {
			failed = onChange
			failed(hostcap.WindowChange{Key: "FAILED", Value: "discard"})
			return nil, errors.New("fixture factory failure")
		}
		opts := mode.Options{Modules: reg.Registry}
		spec.BindWindow(&opts)
		sess, err := mode.New(opts)
		if err != nil {
			return nil, err
		}
		code := fmt.Sprintf(`require("workspace").cd(%q); require("process").env.BOOT = "%d"`, filepath.ToSlash(filepath.Join(root, "sub")), spec.VMGeneration)
		if err := sess.Bootstrap(ctx, code); err != nil {
			_ = sess.Close()
			return nil, err
		}
		return NewModeVM(sess), nil
	}, ArchiveObserver: ArchiveObserverFuncs{Woken: func(snap SessionSnapshot, prev *ArchiveRecord) {
		onChange(hostcap.WindowChange{Key: "WOKEN", Value: "observed"})
	}}}
	m := newWindowTestManager(t, cfg)
	check := func(gen int) {
		t.Helper()
		snap, ok := m.Get(key)
		if !ok || snap.CWD != filepath.Join(root, "sub") || snap.Env["BOOT"] != fmt.Sprint(gen) || snap.Env["FAILED"] != "" {
			t.Errorf("generation %d state: cwd=%q env=%v", gen, snap.CWD, snap.Env)
		}
	}
	if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	check(1)
	old := onChange
	if _, err := m.Reset(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	old(hostcap.WindowChange{Key: "BOOT", Value: "stale"})
	check(2)
	if _, err := m.Archive(t.Context(), key, ArchiveReasonManual); err != nil {
		t.Fatal(err)
	}
	fail = true
	if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); err == nil {
		t.Fatal("expected failed wake")
	}
	check(2)
	fail = false
	if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	failed(hostcap.WindowChange{Key: "FAILED", Value: "late"})
	check(3)
	snap, _ := m.Get(key)
	if snap.Env["WOKEN"] != "observed" {
		t.Errorf("change during OnWoken lost")
	}
}

func TestWindowExternalStateAcrossFactories(t *testing.T) {
	for _, builder := range []bool{false, true} {
		t.Run(fmt.Sprintf("builder=%v", builder), func(t *testing.T) {
			root := windowFixtureRoot(t)
			for _, dir := range []string{root, filepath.Join(root, "sub")} {
				if err := os.WriteFile(filepath.Join(dir, "tag.txt"), []byte(filepath.Base(dir)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			opts := hostcap.ApplyOptions{WorkDir: root, TrustMode: true, InitialEnv: []string{"EXTERNAL=initial"}}
			state, err := hostcap.NewWindowState(opts)
			if err != nil {
				t.Fatal(err)
			}
			opts.WindowState = state
			reg, err := hostcap.Build(t.Context(), hostcap.FullLocal(), opts, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reg.Close() })
			options := mode.Options{Modules: reg.Registry}
			// session.save captures its directory without calling a host module.
			first := options
			VMSpec{CWD: filepath.Join(root, "sub")}.BindWindow(&first)
			saved := pathguard.CaptureCWD(first.WithHostContext(t.Context()))
			if got := pathguard.CWDFromContext(saved); got != root {
				t.Fatalf("first host capture used %q, want %q", got, root)
			}
			factory := ModeVMFactory(options)
			if builder {
				factory = ModeVMFactoryWithBuilder(func(context.Context, VMSpec) (mode.Options, func() error, error) { return options, nil, nil })
			}
			m := newWindowTestManager(t, Config{VMFactory: factory})
			key := SessionKey{Name: "externally-managed"}
			submit := func(code string) any {
				t.Helper()
				got, err := m.Submit(t.Context(), key, mode.Request{Code: code}, SubmitOptions{})
				if err != nil {
					t.Fatal(err)
				}
				return got.Result.Value
			}
			submit(`require("workspace").cd("sub"); require("process").env.EXTERNAL = "js"`)
			if value, _ := state.EnvGet("EXTERNAL"); value != "js" || state.CWD() != filepath.Join(root, "sub") {
				t.Errorf("JS changes did not reach external state")
			}
			snap, _ := m.Get(key)
			if snap.Env["EXTERNAL"] != "js" || snap.CWD != filepath.Join(root, "sub") {
				t.Error("logical state missed JS changes")
			}
			if err := state.EnvSet("EXTERNAL", "host"); err != nil {
				t.Fatal(err)
			}
			if _, err := state.CD(t.Context(), root); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if got := submit(`await require("node:fs/promises").readFile("tag.txt", "utf8")`); got != filepath.Base(root) {
					t.Errorf("first async read used stale cwd: %v", got)
				}
				if got := submit(`require("process").env.EXTERNAL + "|" + require("workspace").pwd()`); got != "host|"+filepath.ToSlash(root) {
					t.Errorf("host changes not visible: %v", got)
				}
				if _, err := m.Reset(t.Context(), key); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
