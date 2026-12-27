package window

import (
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

func TestHostBridgeHelpOnFirstAttachAfterPublicTurn(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		key := host.SessionKey{Namespace: "help", Name: "late"}
		bridge := NewHostBridge(key, mode.Options{})
		mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: bridge.VMFactory()})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()
		if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{CWD: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		s := bridge.CurrentSession()
		before := `globalThis.session = {status(){}}; 42`
		if replaced {
			// A user can change the cached export before the host mounts it.
			before = `require("doro/window").session = {status(){}}; 42`
		}
		if res, err := s.Submit(t.Context(), mode.Request{Code: before}); err != nil || res.Value != int64(42) {
			t.Fatal(res, err)
		}
		if err := s.Bootstrap(t.Context(), "void 0"); err != nil {
			t.Fatal(err)
		}
		if res, err := s.Submit(t.Context(), mode.Request{Code: `!dir().includes("session") && !help("session").includes("global session")`}); err != nil || res.Value != true {
			t.Fatalf("before attach: %+v, %v", res, err)
		}
		w, err := New(Config{HostBridge: bridge, HostSessionControl: mgr.SessionControl(key)})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		if w.Session() != s {
			t.Fatal("first attach replaced the live VM")
		}
		res, err := s.Submit(t.Context(), mode.Request{Code: `
			const flags = [dir().includes("session"), help().includes("Host globals"),
				help("session").includes("session.show(n)"), help(session).startsWith("global session"),
				help(session.status).includes("floor_depth")];
			_1 === 42 && flags.every(flag => flag === inputs.real)
		`, Inputs: map[string]any{"real": !replaced}})
		if err != nil || res.Value != true {
			t.Errorf("replaced=%v: %+v, %v", replaced, res, err)
		}
	}
}
