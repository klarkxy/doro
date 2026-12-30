package host_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

func TestSessionControl_DiffTracksNodeFSAndDoroEditAndGuardsSensitivePaths(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "app.txt"), []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("API_SECRET=super_secret_token_999\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	built, err := hostcap.Build(ctx, hostcap.HostCaps{FS: hostcap.FSReadWrite}, hostcap.ApplyOptions{
		WorkDir:        ws,
		ConfineWorkDir: true,
		TrustMode:      true,
	}, nil)
	if err != nil {
		t.Fatalf("hostcap.Build: %v", err)
	}
	defer built.Close()

	key := host.SessionKey{Namespace: "diff-test", Name: "s1"}
	var mgr *host.Manager
	mgr, err = host.NewManager(host.Config{
		DisableReaper: true,
		DefaultCWD:    ws,
		VMFactory: host.ModeVMFactoryWithBuilder(func(_ context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
			ctrl := mgr.SessionControl(spec.Key)
			exports := ctrl.ModuleExportsWithCapabilities(mode.InputLimits{}, built.Caps.Names(), built.Modules)
			ov := &sessionOverlay{base: built.Registry, sessionExports: exports}
			mo := built.ApplyModeOptions(mode.Options{})
			mo.Modules = ov
			return mo, nil, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	res, err := mgr.Submit(ctx, key, mode.Request{
		Code: `
			const fsp = require("node:fs/promises");
			const { edit } = require("doro/edit");
			const session = require("session");
			await fsp.writeFile("created.txt", "hello\nworld\n", "utf8");
			await edit("app.txt", { target: "line2", replacement: "line2-updated" });
			const all = await session.diff();
			const one = await session.diff("app.txt");
			let envBlocked = false;
			try { await session.diff(".env"); } catch (_) { envBlocked = true; }
			({
				count: all.length,
				onePath: one ? one.path : "",
				oneUnified: one ? one.unified : "",
				oneCanUndo: one ? one.can_undo : false,
				envBlocked,
			})
		`,
	}, host.SubmitOptions{})
	if err != nil || res.Result.Status != mode.StatusCompleted {
		t.Fatalf("Submit failed: err=%v res=%+v", err, res.Result)
	}
	m := res.Result.Value.(map[string]any)
	if m["count"] != int64(2) {
		t.Fatalf("expected 2 tracked diffs from session.diff(), got %#v", m)
	}
	if m["onePath"] != "app.txt" || !strings.Contains(m["oneUnified"].(string), "+line2-updated") || m["oneCanUndo"] != true {
		t.Fatalf("unexpected single-file session.diff('app.txt'): %#v", m)
	}
	if m["envBlocked"] != true {
		t.Fatalf("expected session.diff('.env') to be blocked by PathGuard, got %#v", m)
	}
}

type sessionOverlay struct {
	base           mode.ModuleRegistry
	sessionExports map[string]any
}

func (s *sessionOverlay) LookupNative(name string) (*mode.NativeModule, bool) {
	if name == "session" {
		return &mode.NativeModule{Name: "session", Exports: s.sessionExports}, true
	}
	return s.base.LookupNative(name)
}

func (s *sessionOverlay) LoadSource(virtualPath string) ([]byte, error) {
	return s.base.LoadSource(virtualPath)
}

func (s *sessionOverlay) ListNative() []string {
	return append([]string{"session"}, s.base.ListNative()...)
}

func (s *sessionOverlay) UnwrapModuleSources() mode.ModuleRegistry {
	return s.base
}

func (s *sessionOverlay) HostContextInitializer() func(context.Context) {
	if p, ok := s.base.(interface{ HostContextInitializer() func(context.Context) }); ok {
		return p.HostContextInitializer()
	}
	return nil
}
