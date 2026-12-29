package acp

import (
	"os"
	"path/filepath"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/hostcap"
	"github.com/klarkxy/doro/internal/llm"
	"github.com/klarkxy/doro/mode"
)

func TestSharedRegistryACPWindow(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	result, err := hostcap.Build(t.Context(), hostcap.FullLocal(), hostcap.ApplyOptions{WorkDir: root, ConfineWorkDir: true, TrustMode: true, InitialEnv: []string{"FIXTURE=base"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Close()
	srv, err := NewServer(Config{LLMClient: llm.NewMockClient(), Model: "fixture", ModeOptions: mode.Options{Modules: result.Registry}, BootstrapScripts: result.BootstrapScripts, WorkDir: root})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	open := func() host.SessionKey {
		session, err := srv.NewSession(t.Context(), acpsdk.NewSessionRequest{Cwd: root})
		if err != nil {
			t.Fatal(err)
		}
		return host.SessionKey{Namespace: "acp", Name: string(session.SessionId)}
	}
	mgr := srv.HostManager()
	a, b := open(), open()
	want := func(key host.SessionKey, src, expect string) {
		t.Helper()
		res, err := mgr.Submit(t.Context(), key, mode.Request{Code: src}, host.SubmitOptions{})
		if err != nil || res.Result.Value != expect {
			t.Fatalf("%s: got %v, %v want %q", src, res.Result.Value, err, expect)
		}
	}
	const get = `[pwd().endsWith("/sub"),process.env.FIXTURE,typeof user.ask].join("|")`
	want(a, `cd("sub");process.env.FIXTURE="alice";`+get, "true|alice|function")
	want(b, get, "false|base|function")
	if _, err := mgr.Reset(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	want(a, get, "true|alice|function")
	want(a, `cd("..");`+get, "false|alice|function")
	want(b, get, "false|base|function")
}
