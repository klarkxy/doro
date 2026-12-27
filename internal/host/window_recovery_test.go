package host

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/preset"
	"github.com/klarkxy/doro/mode"
)

type waitForShutdownVM struct {
	historyVM
	started chan struct{}
}

func (w *waitForShutdownVM) Submit(ctx context.Context, req mode.Request) (mode.Result, error) {
	close(w.started)
	<-ctx.Done()
	return mode.Result{Status: mode.StatusCanceled}, ctx.Err()
}

func TestDirtyArchiveSurvivesBusyWakeShutdown(t *testing.T) {
	key := SessionKey{Name: "busy-shutdown"}
	disk, err := NewFileArchiveStore(FileArchiveStoreConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	m := newWindowTestManager(t, Config{ArchiveStore: disk, VMFactory: func(ctx context.Context, spec VMSpec) (VM, error) {
		if spec.VMGeneration == 1 {
			return ModeVMFactory(mode.Options{})(ctx, spec)
		}
		return &waitForShutdownVM{started: started}, nil
	}})
	if _, err := m.Submit(t.Context(), key, mode.Request{Code: "const keepOnDisk=9"}, SubmitOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Archive(t.Context(), key, ArchiveReasonManual); err != nil {
		t.Fatal(err)
	}
	before, err := disk.Load(t.Context(), key)
	if err != nil || before == nil || len(before.Archive.Bindings) == 0 {
		t.Fatalf("initial archive: %v %v", before, err)
	}
	if _, err := m.UpdateEnvironment(key, nil, map[string]string{"AFTER": "saved"}, nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := m.Submit(t.Context(), key, mode.Request{Code: "waiting"}, SubmitOptions{})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("wake did not start")
	}
	// Force the fast cancellation interleaving: the submitter clears busy
	// after Close starts, but before Close classifies VMs for archiving.
	cancel := m.closeCancel
	m.closeCancel = func() {
		cancel()
		select {
		case err := <-done:
			done <- err
		case <-time.After(5 * time.Second):
			t.Error("canceled submit did not drain before VM classification")
		}
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("busy turn should be canceled")
	}
	after, err := disk.Load(t.Context(), key)
	if err != nil || after == nil || after.Env["AFTER"] != "saved" || !reflect.DeepEqual(before.Archive, after.Archive) || !reflect.DeepEqual(before.History, after.History) || before.VMGeneration != after.VMGeneration {
		t.Fatalf("dirty archive replaced during shutdown: %v %+v", err, after)
	}
}

func TestLogicalTurnFloorWithNestedRequests(t *testing.T) {
	key := SessionKey{Name: "nested"}
	opts := SubmitOptions{LogicalTurnSeq: true}
	m := newWindowTestManager(t, Config{VMFactory: func(ctx context.Context, spec VMSpec) (VM, error) {
		reg := mode.NewStaticRegistry(nil)
		var sess *mode.Session
		ask := mode.NewFunc("ask", func(ctx context.Context, _ []any) (any, error) {
			return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "child"}, func(child context.Context) (any, error) {
				for range 2 {
					if _, err := sess.Submit(child, mode.Request{Actor: "child", Code: "42"}); err != nil {
						return nil, err
					}
				}
				return "ok", nil
			})
		})
		if err := reg.RegisterNative("floor", map[string]any{"ask": ask}); err != nil {
			return nil, err
		}
		var err error
		sess, err = mode.New(mode.Options{Modules: reg})
		if err != nil {
			return nil, err
		}
		return NewModeVM(sess), nil
	}})
	invalid, err := m.Submit(t.Context(), key, mode.Request{MinTurnSeq: -1, Code: "1"}, opts)
	if !errors.Is(err, mode.ErrInvalidInput) || invalid.Turn != 0 || invalid.Result.TurnSeq != 0 {
		t.Errorf("negative minimum: %v %+v", err, invalid)
	}
	outer, err := m.Submit(t.Context(), key, mode.Request{Actor: "user", Code: `await require("floor").ask()`}, opts)
	if err != nil || outer.Turn != 1 || outer.Result.TurnSeq != 1 || outer.Result.Value != "ok" {
		t.Fatalf("outer turn: %+v %v", outer, err)
	}
	if _, err := m.Reset(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	next, err := m.Submit(t.Context(), key, mode.Request{Code: "7"}, opts)
	history, _ := m.Get(key)
	if err != nil || next.Turn != 4 || next.Result.TurnSeq != 4 || len(history.History) != 2 || history.History[0].Turn != 1 || history.History[1].Turn != 4 {
		t.Fatalf("nested sequence reused: %v %+v history=%v", err, next, history.History)
	}
}

func TestWindowHostUpdatesUseWindowCaseRules(t *testing.T) {
	for _, fold := range []bool{false, true} {
		reg, err := preset.DefaultRegistry().Build(t.Context(), []string{"coding"}, preset.ApplyOptions{WorkDir: t.TempDir(), TrustMode: true, InitialEnv: []string{"Sample=base"}, EnvCaseInsensitive: &fold}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reg.Close() })
		m := newWindowTestManager(t, Config{VMFactory: ModeVMFactory(mode.Options{Modules: reg.Registry})})
		key := SessionKey{Name: "case"}
		submit := func(code string) any {
			t.Helper()
			res, err := m.Submit(t.Context(), key, mode.Request{Code: code}, SubmitOptions{})
			if err != nil {
				t.Fatal(err)
			}
			return res.Result.Value
		}
		submit(`require("process").env.Sample="old"`)
		if _, err := m.UpdateEnvironment(key, nil, map[string]string{"SAMPLE": "new"}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Reset(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		want := "old|new"
		if fold {
			want = "new|new"
		}
		if got := submit(`[require("process").env.Sample,require("process").env.SAMPLE].join("|")`); got != want {
			t.Errorf("fold=%v: %v want %v", fold, got, want)
		}
		if _, err := m.UpdateEnvironment(key, nil, nil, []string{"SAMPLE"}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Reset(t.Context(), key); err != nil {
			t.Fatal(err)
		}
		want = "old"
		if fold {
			want = "base"
		}
		if got := submit(`require("process").env.Sample`); got != want {
			t.Errorf("after removal fold=%v: %v want %v", fold, got, want)
		}
	}
}
