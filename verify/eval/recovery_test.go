package eval

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/internal/mcpserver"
	"github.com/klarkxy/doro/mode"
)

func submit(t *testing.T, mgr *host.Manager, key host.SessionKey, code string) host.SubmitResult {
	t.Helper()
	r, err := mgr.Submit(t.Context(), key, mode.Request{Code: code, Timeout: 15 * time.Second},
		host.SubmitOptions{WakePolicy: host.WakeTwoBeat, Participant: "mcp"})
	check(t, err)
	return r
}

func TestModuleRecompute(t *testing.T) {
	root := t.TempDir()
	f := files{
		"calc.js": []byte(`const rate = require("./rate"); module.exports = xs => xs.reduce((a,b) => a+b,0)*rate;`),
		"rate.js": []byte("module.exports = 2;"),
	}
	f.write(t, root)
	reg, cleanup, err := mcpserver.NewDirModuleRegistry(root)
	check(t, err)
	t.Cleanup(func() { check(t, cleanup()) })
	opts := mode.Options{Modules: reg}
	mgr, err := host.NewManager(host.Config{ModeOptions: opts, DisableReaper: true, DefaultCWD: root})
	check(t, err)
	t.Cleanup(func() { check(t, mgr.Close()) })
	key := host.SessionKey{Namespace: "eval", Name: "recompute"}
	const code = `require("calc")([14,26,35,45])`
	direct := func(want int) {
		r, err := mode.Run(t.Context(), opts, mode.Request{Code: code, Timeout: 15 * time.Second})
		check(t, err)
		equal(t, answer(t, r), want)
	}
	direct(240)
	first := submit(t, mgr, key, code)
	equal(t, answer(t, first.Result), 240)
	f.verify(t, root)

	// Change only a transitive dependency. The existing VM is allowed to
	// keep its cached module. Recompute explicitly on a new generation.
	change := files{"rate.js": []byte("module.exports = 3;")}
	change.write(t, root)
	f["rate.js"] = change["rate.js"]
	direct(360)
	cached := submit(t, mgr, key, code)
	equal(t, answer(t, cached.Result), 240)
	_, err = mgr.Reset(t.Context(), key)
	check(t, err)
	fresh := submit(t, mgr, key, code)
	if first.SessionID == "" || fresh.SessionID != first.SessionID || fresh.VMGeneration != first.VMGeneration+1 {
		t.Fatal("reset lost the logical session or reused the old VM")
	}
	equal(t, answer(t, fresh.Result), 360)
	f.verify(t, root)
	t.Log("direct 240 -> 360, window 240 -> cached 240 -> reset 360")
}

// Batch IDs are observable side effects. At most one commit per batch is
// permitted, including after a cancellation or a two-beat wake.
type batches struct {
	committed atomic.Int64
}

func (b *batches) mount(reg *mode.StaticRegistry) error {
	return reg.RegisterNative("batch", map[string]any{
		"commit": mode.NewSyncFunc("batch.commit", func(_ context.Context, args []any) (any, error) {
			if len(args) != 1 {
				return nil, errors.New("expected a single batch ID")
			}
			id, ok := args[0].(int64)
			if !ok || !b.committed.CompareAndSwap(id-1, id) {
				return nil, fmt.Errorf("out-of-order batch %v", args)
			}
			return nil, nil
		}),
	})
}

const start = `const progress = {done:0, sum:0};`
const advance = `
	const run = async (end, pauseAt) => {
		while (progress.done < end) {
			const limit = progress.done + 1000;
			let sum = progress.sum;
			for (let i=progress.done+1; i<=limit; i++) sum += i*i;
			require("batch").commit(limit/1000);
			progress.done = limit;
			progress.sum = sum;
			if (progress.done === pauseAt) {
				require("gate").stop();
				await new Promise(() => {});
			}
		}
		return [progress.done, progress.sum];
	};
`

// A direct reference can recompute the prefix without a VM or snapshots.
func prefix(n int64) [2]int64 {
	var sum int64
	for i := int64(1); i <= n; i++ {
		sum += i * i
	}
	return [2]int64{n, sum}
}

func TestInterruptResume(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reg := mode.NewStaticRegistry(nil)
	var b batches
	check(t, b.mount(reg))
	check(t, reg.RegisterNative("gate", map[string]any{
		"stop": mode.NewSyncFunc("gate.stop", func(context.Context, []any) (any, error) {
			cancel()
			return nil, nil
		}),
	}))
	s := newWindow(t, reg)
	equal(t, turn(t, s, start+advance+`await run(0)`, nil), prefix(0))
	// Signal from inside the turn, never race a sleep against JS execution.
	r, err := s.Submit(ctx, mode.Request{Code: `await run(100000,40000)`, Timeout: 15 * time.Second})
	if !errors.Is(err, mode.ErrInterrupted) || r.Status != mode.StatusInterrupted || !r.StatePartial || r.SessionClosed || s.Closed() {
		t.Fatalf("expected recoverable interrupt, status=%s partial=%v closed=%v err=%v", r.Status, r.StatePartial, r.SessionClosed, err)
	}
	equal(t, b.committed.Load(), 40)
	equal(t, turn(t, s, `[progress.done, progress.sum]`, nil), prefix(40_000))
	equal(t, turn(t, s, `await run(100000)`, nil), prefix(100_000))
	equal(t, b.committed.Load(), 100)
	t.Logf("interrupted after %v, resumed to %v, 100 ordered commits", prefix(40_000), prefix(100_000))
}

func TestArchiveResume(t *testing.T) {
	cfg := host.DefaultFileArchiveStoreConfig()
	cfg.Dir = t.TempDir()
	store, err := host.NewFileArchiveStore(cfg)
	check(t, err)
	var b batches
	var mgr *host.Manager
	mgr, err = host.NewManager(host.Config{
		DisableReaper: true, ArchiveStore: store, DefaultCWD: t.TempDir(),
		VMFactory: host.ModeVMFactoryWithBuilder(func(_ context.Context, spec host.VMSpec) (mode.Options, func() error, error) {
			reg := mode.NewStaticRegistry(nil)
			if err := b.mount(reg); err != nil {
				return mode.Options{}, nil, err
			}
			err := reg.RegisterNative("session", host.SessionModuleExports(mgr, spec.Key))
			return mode.Options{Modules: reg}, nil, err
		}),
	})
	check(t, err)
	t.Cleanup(func() { check(t, mgr.Close()) })
	key := host.SessionKey{Namespace: "eval", Name: "archive"}
	first := submit(t, mgr, key, start+advance+`await run(40000)`)
	equal(t, answer(t, first.Result), prefix(40_000))
	_, err = mgr.Archive(t.Context(), key, host.ArchiveReasonManual)
	check(t, err)
	wake := submit(t, mgr, key, `require("batch").commit(41)`)
	if wake.CodeExecuted || wake.Result.Status != host.StatusSessionArchived || wake.Notice == "" {
		t.Fatal("first beat must return the archive notice without execution")
	}
	equal(t, b.committed.Load(), 40)
	resumed := submit(t, mgr, key, `
		if (typeof progress !== "undefined") throw Error("unexpected auto-restore");
		await require("session").restore("progress");
		const before = [progress.done,progress.sum];
	`+advance+`[before,await run(100000)]`)
	if !resumed.CodeExecuted || first.SessionID == "" || resumed.SessionID != first.SessionID || resumed.VMGeneration != first.VMGeneration+1 || resumed.Turn != first.Turn+1 {
		t.Fatal("expected one executed turn in the next generation of the same session")
	}
	equal(t, answer(t, resumed.Result), [][2]int64{prefix(40_000), prefix(100_000)})
	equal(t, b.committed.Load(), 100)
	t.Logf("restored %v, resumed to %v, 100 ordered commits", prefix(40_000), prefix(100_000))
}
