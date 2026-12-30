package host

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

func currentWindowObserver(m *Manager, key SessionKey) func(hostcap.WindowChange) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[key].window.observe
}

func TestWindowObserverGenerationAndIdentity(t *testing.T) {
	m, key := historyManager(t, 8)
	initial, _ := m.Get(key)
	old := currentWindowObserver(m, key)
	old(hostcap.WindowChange{CWD: "work"})
	old(hostcap.WindowChange{Key: "Sample", Value: "initial"})
	old(hostcap.WindowChange{Key: "SAMPLE", Deleted: true, CaseInsensitive: true})
	snap, err := m.Reset(t.Context(), key)
	if err != nil || snap.CWD != "work" || len(snap.Env) != 0 || !slices.Equal(snap.UnsetEnv, []string{"SAMPLE"}) {
		t.Fatalf("reset: %+v %v", snap, err)
	}
	snap.UnsetEnv[0] = "mutated"
	old(hostcap.WindowChange{CWD: "stale"})
	old(hostcap.WindowChange{Key: "Sample", Value: "late", CaseInsensitive: true})
	current, _ := m.Get(key)
	if current.CWD != "work" || len(current.Env) != 0 || !slices.Equal(current.UnsetEnv, []string{"SAMPLE"}) {
		t.Fatalf("old generation changed current state: %+v", current)
	}
	active := currentWindowObserver(m, key)
	active(hostcap.WindowChange{Key: "Sample", Value: "active", CaseInsensitive: true})
	current, _ = m.Get(key)
	if current.Env["Sample"] != "active" || len(current.UnsetEnv) != 0 {
		t.Fatalf("current change lost: %+v", current)
	}
	if err := m.CloseSession(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Acquire(t.Context(), key, AcquireOptions{}); err != nil {
		t.Fatal(err)
	}
	old(hostcap.WindowChange{CWD: "old-session"})
	active(hostcap.WindowChange{Key: "late", Value: "late"})
	next, _ := m.Get(key)
	if next.CWD != "" || len(next.Env) != 0 || next.SessionID == initial.SessionID || next.VMGeneration != initial.VMGeneration {
		t.Fatalf("closed session affected replacement: %+v", next)
	}
}

func TestWindowEnvironmentOverrideRemoval(t *testing.T) {
	m, key := historyManager(t, 2)
	observe := currentWindowObserver(m, key)
	fold := runtime.GOOS == "windows"
	observe(hostcap.WindowChange{Key: "Sample", Value: "active", CaseInsensitive: fold})
	observe(hostcap.WindowChange{Key: "Other", Deleted: true, CaseInsensitive: fold})
	got, err := m.UpdateEnvironment(key, nil, map[string]string{"OTHER": "new"}, []string{"SAMPLE"})
	if err != nil || got.Env["OTHER"] != "new" {
		t.Fatalf("update: %+v err=%v", got, err)
	}
	_, hasSample := got.Env["Sample"]
	if hasSample == fold || slices.Contains(got.UnsetEnv, "Other") == fold {
		t.Fatalf("unexpected case folding on %s: %+v", runtime.GOOS, got)
	}
}

// Build a fresh confined registry from the logical workspace on every VM.
// A cd must survive cold restart without moving the root of that workspace.
func TestWindowInitialCWDThroughDiskRestart(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "root.txt"), []byte("root-tag"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	key := SessionKey{Namespace: "window", Name: "disk"}
	start := func() *Manager {
		t.Helper()
		store, err := NewFileArchiveStore(FileArchiveStoreConfig{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		mgr, err := NewManager(Config{
			ArchiveStore: store,
			VMFactory: ModeVMFactoryWithBuilder(func(ctx context.Context, spec VMSpec) (mode.Options, func() error, error) {
				if spec.InitialCWD != root {
					t.Errorf("generation %d root = %q, want %q", spec.VMGeneration, spec.InitialCWD, root)
				}
				r, err := hostcap.Build(ctx, hostcap.FullLocal(), hostcap.ApplyOptions{
					WorkDir: spec.InitialCWD, ConfineWorkDir: true, TrustMode: true,
				}, nil)
				if err != nil {
					return mode.Options{}, nil, err
				}
				return mode.Options{Modules: r.Registry}, r.Close, nil
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })
		return mgr
	}
	check := func(m *Manager, cwd, code, want string) {
		t.Helper()
		r, err := m.Submit(t.Context(), key, mode.Request{Code: code}, SubmitOptions{CWD: cwd})
		if err != nil || r.Result.Value != want {
			t.Fatalf("code %q: result = %+v, err = %v, want %q", code, r.Result, err, want)
		}
	}
	m := start()
	check(m, root, `require("workspace").cd("sub"); require("workspace").pwd().split("/").pop()`, "sub")
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m = start()
	check(m, t.TempDir(), `require("workspace").pwd().split("/").pop()`, "sub")
	if _, err := m.Reset(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	check(m, "", `require("workspace").cd(".."); await require("node:fs/promises").readFile("root.txt", "utf8")`, "root-tag")
	check(m, "", `(() => {try {require("workspace").cd(".."); return "escaped"} catch {return "confined"}})()`, "confined")
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	// The compact record omits initial_cwd when both directories match,
	// which is also the shape of archives written before this field existed.
	m = start()
	check(m, "", `await require("node:fs/promises").readFile("root.txt", "utf8")`, "root-tag")
}

func TestBindWindowTypedNilStaticRegistry(t *testing.T) {
	var reg *mode.StaticRegistry
	reg.SetHostContextInitializer(func(context.Context) {})
	if got := reg.HostContextInitializer(); got != nil {
		t.Fatalf("typed-nil HostContextInitializer() returned non-nil func")
	}
	opts := mode.Options{Modules: reg}
	VMSpec{CWD: t.TempDir()}.BindWindow(&opts)
	if opts.WithHostContext == nil {
		t.Fatalf("BindWindow did not attach WithHostContext")
	}
}
