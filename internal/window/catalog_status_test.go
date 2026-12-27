package window

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

type statusRegistry struct{ *mode.StaticRegistry }

func (r statusRegistry) ListAvailable() []mode.ModuleInfo {
	var out []mode.ModuleInfo
	for _, name := range []string{"public", "redacted", "maskedID", " padded ", "x:y", "./relative", "\xff", "bad//path", "a\nline"} {
		out = append(out, mode.ModuleInfo{Name: name, Kind: "native"})
	}
	return out
}

func (r statusRegistry) LookupNative(name string) (*mode.NativeModule, bool) {
	return &mode.NativeModule{Name: name}, true
}

func TestWindowStatusRespectsCatalog(t *testing.T) {
	opts := mode.Options{Modules: statusRegistry{mode.NewStaticRegistry(nil)}, Redact: func(v string) string {
		if v == "redacted" || v == "module:maskedID:maskedID" {
			return "***"
		}
		return v
	}}
	for _, bridged := range []bool{false, true} {
		t.Run(fmt.Sprintf("bridge=%t", bridged), func(t *testing.T) {
			cfg := Config{ModeOptions: opts, RegisteredModules: []string{"private", "redacted", " padded ", "public"}}
			if bridged {
				key := host.SessionKey{Namespace: "tui", Name: "status"}
				bridge := NewHostBridge(key, opts)
				mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: bridge.VMFactory()})
				if err != nil {
					t.Fatal(err)
				}
				defer mgr.Close()
				if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{CWD: t.TempDir()}); err != nil {
					t.Fatal(err)
				}
				cfg.HostBridge = bridge
				cfg.HostSessionControl = mgr.SessionControl(key)
			}
			w, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			got, err := w.Session().Submit(t.Context(), mode.Request{Code: `[session.status().modules.join(),require.available().join()].join("|")`})
			if err != nil || got.Value != "public|public" {
				t.Fatalf("unexpected status and availability: %q %v", got.Value, err)
			}
		})
	}
}

func TestWindowBootstrapSeesOwnCatalog(t *testing.T) {
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("one", nil); err != nil {
		t.Fatal(err)
	}
	var observed []string
	w, err := New(Config{ModeOptions: mode.Options{Modules: reg}, OnSessionReady: func(ctx context.Context, s *mode.Session) error {
		res, err := s.Submit(ctx, mode.Request{Code: `session.status().modules.join()`})
		if err != nil {
			return err
		}
		observed = append(observed, fmt.Sprint(res.Value))
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := reg.RegisterNative("two", nil); err != nil {
		t.Fatal(err)
	}
	if err := w.initStandaloneSession(true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(observed, []string{"one", "one,two"}) {
		t.Fatalf("modules at bootstrap: %q", observed)
	}
}
