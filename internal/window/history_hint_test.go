package window

import (
	"errors"
	"strings"
	"testing"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
)

func TestWindowHistoryHints(t *testing.T) {
	submit := func(t *testing.T, w *Window, code string) PublicTurn {
		t.Helper()
		out, err := w.Submit(t.Context(), console.SubmitRequest{Code: code}, nil)
		if err != nil {
			t.Fatal(err)
		}
		turn, ok := w.Record().Get(int64(out.TurnIndex))
		if !ok {
			t.Fatalf("missing public turn for %q", code)
		}
		return turn
	}
	checkHint := func(t *testing.T, turn PublicTurn, managed bool) {
		t.Helper()
		msg := turn.ErrorMessage
		if turn.Status != mode.StatusRuntimeError || !strings.Contains(msg, "session.history()") ||
			strings.Contains(msg, internalWindowModuleName) || strings.Contains(msg, `require("session")`) ||
			strings.Contains(msg, "await session.archive()") != managed ||
			strings.Contains(msg, "await session.restore(name)") != managed {
			t.Fatalf("managed=%v: %q", managed, msg)
		}
	}
	t.Run("standalone", func(t *testing.T) {
		w, err := New(Config{})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		checkHint(t, submit(t, w, "_1"), false)
		if got := submit(t, w, `session.history()[0].code`); got.Result != "_1" {
			t.Fatalf("session.history: %+v", got)
		}
	})
	t.Run("host archive and detach", func(t *testing.T) {
		key := host.SessionKey{Namespace: "tui", Name: "history"}
		bridge := NewHostBridge(key, mode.Options{})
		store, err := host.NewFileArchiveStore(host.FileArchiveStoreConfig{Dir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		mgr, err := host.NewManager(host.Config{DisableReaper: true, VMFactory: bridge.VMFactory(), ArchiveStore: store})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()
		if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{CWD: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		w, err := New(Config{HostBridge: bridge, HostSessionControl: mgr.SessionControl(key)})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		if got := submit(t, w, "const saved = 42; saved"); got.Result != int64(42) || got.VMSeq != 1 {
			t.Fatalf("initial result: %+v", got)
		}
		if _, err := mgr.Archive(t.Context(), key, host.ArchiveReasonManual); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.Acquire(t.Context(), key, host.AcquireOptions{}); err != nil {
			t.Fatal(err)
		}
		checkHint(t, submit(t, w, "_1"), true)
		got := submit(t, w, `
			const name = (await session.archive()).bindings.find(b => b.restorable).name
			await session.restore(name);
			[(await session.history())[0].turn_seq, saved, typeof _1].join("|")
		`)
		if got.Result != "1|42|undefined" {
			t.Fatalf("history and restored binding: %+v", got)
		}
		submit(t, w, "exit()")
		res, err := bridge.CurrentSession().Submit(t.Context(), mode.Request{Code: "_1"})
		if !errors.Is(err, mode.ErrRuntime) || res.Error == nil || strings.Contains(res.Error.Message, "session.") {
			t.Fatalf("detached bridge advertised unavailable controls: %+v, %v", res, err)
		}
	})
}
