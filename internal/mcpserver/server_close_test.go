package mcpserver

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

// Pause the transport's deferred Close immediately before the real release.
func TestServerConcurrentCloseWaitsForMount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		writeLocalModule(t, dir, "answer.js", "module.exports = 42")
		srv, err := New(Config{TrustMode: true, ModulesDir: dir, DisableReaper: true})
		if err != nil {
			t.Fatal(err)
		}
		releasing, resume := make(chan struct{}), make(chan struct{})
		release := srv.closeModules
		wantErr := errors.New("mount close failed")
		srv.closeModules = func() error {
			close(releasing)
			<-resume
			return errors.Join(release(), wantErr)
		}

		_, _, disconnect := connectTestClient(t, srv)
		go disconnect()
		<-releasing
		done := make(chan error, 1)
		go func() { done <- srv.Close() }()
		synctest.Wait()
		if len(done) != 0 {
			t.Error("concurrent Close returned before the server released its mount")
		}
		close(resume)
		if err := <-done; !errors.Is(err, wantErr) {
			t.Errorf("concurrent Close error = %v, want mount error", err)
		}
		if _, err := srv.modeOpts.Modules.LoadSource("/node_modules/answer.js"); !errors.Is(err, mode.ErrInvalidSpecifier) {
			t.Errorf("mount still usable after Close: %v", err)
		}
		if err := srv.Close(); !errors.Is(err, wantErr) {
			t.Errorf("repeated Close error = %v, want mount error", err)
		}
	})
}

type shutdownArchive struct {
	saving chan host.VM
	resume chan struct{}
}

func (a shutdownArchive) Save(_ context.Context, _ host.PersistedSession, vm host.VM) (*host.ArchiveRecord, error) {
	a.saving <- vm
	<-a.resume
	return nil, nil
}

func (shutdownArchive) Load(context.Context, host.SessionKey) (*host.PersistedSession, error) {
	return nil, nil
}

func (shutdownArchive) Delete(context.Context, host.SessionKey) error { return nil }

func TestServerConcurrentCloseWaitsForArchiveWithInjectedRegistry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		writeLocalModule(t, dir, "answer.js", "module.exports = 42")
		reg, cleanup, err := NewDirModuleRegistry(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cleanup() }()
		store := shutdownArchive{make(chan host.VM), make(chan struct{})}
		srv, err := New(Config{
			TrustMode: true, DisableReaper: true, ArchiveStore: store,
			Modules: callerOwnedRegistry{reg, cleanup}, HasLocalModules: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, out, err := srv.handleRunCode(t.Context(), nil, RunCodeInput{Session: "active", Code: `require("answer")`})
		if err != nil || out.Result != int64(42) {
			t.Fatalf("load injected module: %+v, %v", out, err)
		}

		done := make(chan error, 2)
		go func() { done <- srv.Close() }()
		vm := <-store.saving
		go func() { done <- srv.Close() }()
		synctest.Wait()
		if len(done) != 0 || vm.Closed() {
			t.Error("Close returned or VM closed while its archive was still being saved")
		}
		if err := srv.tryAcquireKey(host.SessionKey{}); !errors.Is(err, host.ErrHostClosed) {
			t.Errorf("new work during shutdown: %v, want ErrHostClosed", err)
		}
		close(store.resume)
		for range 2 {
			if err := <-done; err != nil || !vm.Closed() {
				t.Errorf("Close returned %v, VM closed = %v", err, vm.Closed())
			}
		}
		if _, err := reg.LoadSource("/node_modules/answer.js"); err != nil {
			t.Errorf("server released caller-owned registry: %v", err)
		}
	})
}
