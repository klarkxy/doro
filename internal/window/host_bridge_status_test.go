package window

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/mode"
)

func TestHostBridgeStatusCWDDuringBootstrap(t *testing.T) {
	for _, action := range []string{"reset", "wake"} {
		t.Run(action, func(t *testing.T) {
			root := host.ResolveWorkspaceDir(t.TempDir())
			sub := filepath.Join(root, "sub")
			if err := os.Mkdir(sub, 0700); err != nil {
				t.Fatal(err)
			}
			reg, err := hostcap.Build(t.Context(), hostcap.FullLocal(), hostcap.ApplyOptions{
				WorkDir: root, ConfineWorkDir: true, TrustMode: true,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer reg.Close()
			key := host.SessionKey{Name: "ready-cwd"}
			bridge := NewHostBridge(key, mode.Options{Modules: reg.Registry})
			mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: bridge.VMFactory()})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Close()
			if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{CWD: root}); err != nil {
				t.Fatal(err)
			}
			first := bridge.CurrentSession()
			ctrl := mgr.SessionControl(key)
			w, err := New(Config{HostBridge: bridge, HostSessionControl: ctrl, OnSessionReady: func(ctx context.Context, sess *mode.Session) error {
				if sess == first {
					return nil
				}
				err := sess.Bootstrap(ctx, `
					const {cd, pwd} = require("workspace");
					cd("sub");
					const st = session.status();
					if (st.vm_generation !== 2 || st.cwd !== pwd()) throw Error(st.cwd + " != " + pwd());
				`)
				if view, e := ctrl.Status(); e != nil || view.CWD != root || view.VMGeneration != 1 {
					t.Errorf("candidate published early: %+v, err=%v", view, e)
				}
				return err
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			if action == "reset" {
				_, err = mgr.Reset(t.Context(), key)
			} else if _, err = mgr.Archive(t.Context(), key, host.ArchiveReasonManual); err == nil {
				_, err = mgr.Acquire(t.Context(), key, host.AcquireOptions{})
			}
			if err != nil {
				t.Fatal(err)
			}
			if view, err := ctrl.Status(); err != nil || view.CWD != sub || view.VMGeneration != 2 {
				t.Fatalf("published status: %+v, err=%v", view, err)
			}
		})
	}
}
