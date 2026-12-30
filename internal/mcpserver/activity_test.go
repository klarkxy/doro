package mcpserver

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/internal/host"
	"github.com/klarkxy/doro/mode"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const readActivity = `
	const activity = (await session.status()).background_activity;
	[activity.state, activity.timers, activity.pending_calls, activity.unconfirmed_calls,
	 Object.keys(activity).length].join("|")
`

func TestMCPWindowStatusInputDepth(t *testing.T) {
	for _, tc := range []struct {
		name     string
		depth    int
		activity string
	}{
		{"flat", 1, "absent"},
		{"nested", 2, "running"},
		{"unlimited", mode.UnlimitedInputLimit, "running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			srv, err := New(Config{
				TrustMode: true, WorkDirs: []string{root}, DisableArchive: true, DisableReaper: true,
				InputLimits: mode.InputLimits{MaxDepth: tc.depth},
			})
			if err != nil {
				t.Fatal(err)
			}
			cs, _, cleanup := connectTestClient(t, srv)
			defer cleanup()
			c := windowClient{srv, cs, cleanup}
			first := c.run(t, "depth", `const timer = setInterval(() => {}, 60000)`)
			for _, api := range []string{"session", `require("session")`} {
				c.want(t, "depth", `
					const s = await `+api+`.status();
					[s.session_id, s.state, s.cwd, s.vm_generation,
					 "background_activity" in s ? s.background_activity.state : "absent"].join("|")
				`, first.SessionID+"|hot|"+host.ResolveWorkspaceDir(root)+"|1|"+tc.activity)
			}
			st, err := srv.HostManager().SessionControl(c.key("depth")).Status()
			if err != nil || st.BackgroundActivity != (mode.BackgroundActivity{State: "running", Timers: 1}) {
				t.Fatalf("Go status lost activity: %+v, err=%v", st, err)
			}
		})
	}
}

func TestMCPWindowBackgroundActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		c := openAsyncWindow(t, map[string]any{
			"wait": mode.NewFunc("probe.wait", func(ctx context.Context, _ []any) (any, error) {
				select {
				case <-release:
					return "ok", nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}),
		})
		c.want(t, "activity", readActivity, "idle|0|0|0|4")
		c.run(t, "activity", `
			const interval = setInterval(() => {}, 60000);
			const saved = require("probe").wait();
		`)
		c.want(t, "activity", readActivity, "running|1|1|0|4")

		res, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
			"session": "activity", "timeout_ms": 250,
			"code": `
				setInterval(() => {}, 60000);
				const abandoned = require("probe").wait();
				await saved;
				globalThis.resumed = true;
			`,
		}})
		if err != nil || !res.IsError || decodeRunCodeOutput(t, res).Status != "timeout" {
			t.Fatalf("expected timeout: %v, %v", res, err)
		}
		c.want(t, "activity", readActivity, "running|1|1|1|4")
		close(release)
		c.want(t, "activity", `clearInterval(interval); [await saved, typeof resumed].join("|")`, "ok|undefined")
		c.want(t, "activity", readActivity, "idle|0|0|1|4")
	})
}

func TestMCPWindowReclaimsBackgroundActivity(t *testing.T) {
	for _, action := range []string{"reset", "archive", "close"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testReclaimActivity(t, action)
			})
		})
	}
}

func testReclaimActivity(t *testing.T, action string) {
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	var marks atomic.Int32
	c := openAsyncWindow(t, map[string]any{
		"late": mode.NewFunc("probe.late", func(ctx context.Context, _ []any) (any, error) {
			started <- ctx
			<-release
			return mode.HostResult{Value: "late", SourceWarning: &mode.SourceWarning{Source: "old"}}, nil
		}),
		"mark": mode.NewSyncFunc("probe.mark", func(context.Context, []any) (any, error) {
			marks.Add(1)
			return nil, nil
		}),
	})
	seed := c.run(t, "recycle", `
		const probe = require("probe");
		const old = probe.late().then(probe.mark);
		setTimeout(probe.mark, 1000);
		setInterval(probe.mark, 1000);
	`)
	call := <-started
	c.want(t, "recycle", readActivity, "running|2|1|0|4")
	mgr, key := c.srv.HostManager(), c.key("recycle")
	ctrl := mgr.SessionControl(key)
	switch action {
	case "reset":
		c.run(t, "recycle", "await session.reset()")
	case "archive":
		if _, err := mgr.Archive(t.Context(), key, host.ArchiveReasonManual); err != nil {
			t.Fatal(err)
		}
		st, err := ctrl.Status()
		if err != nil || st.State != host.StateArchived || st.BackgroundActivity.State != "stopped" {
			t.Fatalf("archived status: %+v, %v", st, err)
		}
		if beat := c.run(t, "recycle", `throw Error("must not run")`); beat.Status != "session_archived" {
			t.Fatalf("wake: %+v", beat)
		}
	case "close":
		if closed := c.run(t, "recycle", "await session.close()"); !closed.SessionClosed {
			t.Fatalf("not closed: %+v", closed)
		}
		if _, err := ctrl.Status(); !errors.Is(err, host.ErrSessionNotFound) {
			t.Fatalf("closed session still visible: %v", err)
		}
	}
	synctest.Wait()
	if call.Err() == nil {
		t.Fatal("old host context is still live")
	}
	fresh := c.run(t, "recycle", "typeof old")
	if fresh.Result != "undefined" {
		t.Fatalf("old binding survived: %+v", fresh)
	}
	if action == "close" {
		if fresh.SessionID == seed.SessionID {
			t.Fatal("closed session identity reused")
		}
	} else if fresh.SessionID != seed.SessionID || fresh.VMGeneration != seed.VMGeneration+1 {
		t.Fatalf("expected a new VM in the same session: %+v", fresh)
	}
	// Deliver an uncooperative handler's result only after a fresh VM is active.
	finish()
	time.Sleep(2 * time.Second)
	synctest.Wait()
	if after := c.run(t, "recycle", readActivity); after.Result != "idle|0|0|0|4" || len(after.BackgroundSourceWarnings) != 0 {
		t.Fatalf("previous VM leaked work or warnings: %+v", after)
	}
	if got := marks.Load(); got != 0 {
		t.Fatalf("old callbacks ran after VM release: %d", got)
	}
}

// Use the real preset and cold archive. The gate controls exactly which
// public submission collects the delayed page, without timing file I/O.
func TestMCPWindowCrossTurnReadAndArchive(t *testing.T) {
	for _, preset := range []string{"readonly", "coding"} {
		t.Run(preset, func(t *testing.T) {
			root, archive := t.TempDir(), t.TempDir()
			for name, body := range map[string]string{"mark.txt": "root", "sub/mark.txt": "child"} {
				if err := writeFileForTest(root, name, body); err != nil {
					t.Fatal(err)
				}
			}
			c := openLegacyWindowClient(t, root, archive, preset)
			defer c.close()
			first := c.run(t, "reader", `
				cd("sub");
				const savedRead = fs.read("mark.txt");
				cd("..");
				let release;
				const gate = new Promise(resolve => { release = resolve });
				const readPage = async () => {
					const page = await fs.list(".", {maxEntries: 1});
					return [page.length, page[0].name, page.complete, page.truncated, page.nextOffset].join("|");
				};
				const deferredPage = gate.then(readPage);
			`)
			c.want(t, "reader", `[(await fs.read("mark.txt")).content, (await savedRead).content].join("|")`, "root|child")
			// Compare with a foreground call. A preset without pagination
			// returns a plain array and must not generate a receipt.
			page, _ := c.run(t, "reader", "await readPage()").Result.(string)
			wantWarnings := 0
			switch page {
			case "1|mark.txt|||":
			case "1|mark.txt|false|true|1":
				wantWarnings = 1
			default:
				t.Fatalf("unexpected foreground page: %q", page)
			}
			if err := writeFileForTest(root, "sub/mark.txt", "changed"); err != nil {
				t.Fatal(err)
			}
			got := c.run(t, "reader", `
				release();
				const checkpoint = (await savedRead).content;
				[checkpoint, (await fs.read("sub/mark.txt")).content, await deferredPage].join("|")
			`)
			if got.Result != "child|changed|"+page || got.Truncated || len(got.BackgroundSourceWarnings) != wantWarnings || got.BackgroundSourceWarningsDropped != 0 {
				t.Fatalf("cross-turn read: %+v", got)
			}
			for _, w := range got.BackgroundSourceWarnings {
				if w.TurnSeq != first.TurnSeq || w.Source != "fs.list" || !w.Truncated || w.NextOffset != 1 {
					t.Fatalf("page receipt: %+v, want original turn %d", w, first.TurnSeq)
				}
			}
			// Both settled and pending Promises stay with their original VM.
			repeat := c.run(t, "reader", `const unfinished = sleep(60000); await deferredPage`)
			if repeat.Result != page || len(repeat.BackgroundSourceWarnings) != 0 {
				t.Fatalf("replayed page: %+v", repeat)
			}
			c.want(t, "reader", readActivity, "running|1|0|0|4")
			if _, err := c.srv.HostManager().Archive(t.Context(), c.key("reader"), host.ArchiveReasonManual); err != nil {
				t.Fatal(err)
			}
			wake := c.run(t, first.SessionID, `throw Error("wake must not run")`)
			if wake.Status != "session_archived" || wake.SessionID != first.SessionID || wake.VMGeneration != first.VMGeneration+1 {
				t.Fatalf("wake: %+v", wake)
			}
			c.want(t, "reader", `
				const manifest = await session.archive();
				const names = ["savedRead", "deferredPage", "unfinished"];
				const dropped = names.every(n => manifest.bindings.some(b => b.name === n && !b.restorable));
				await session.restore([...names, "checkpoint"]);
				[dropped, checkpoint, typeof savedRead, typeof deferredPage, typeof unfinished].join("|")
			`, "true|child|undefined|undefined|undefined")
			c.want(t, "reader", readActivity, "idle|0|0|0|4")
		})
	}
}

// An active timer and a call dispatched by a completed turn do not renew
// the foreground lease. Drive the same sweep used by the periodic reaper.
func TestMCPWindowIdleSweepWithBackgroundActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan context.Context, 1)
		var ticks atomic.Int32
		c := openAsyncWindow(t, map[string]any{
			"wait": mode.NewFunc("probe.wait", func(ctx context.Context, _ []any) (any, error) {
				started <- ctx
				<-ctx.Done()
				return nil, ctx.Err()
			}),
			"tick": mode.NewSyncFunc("probe.tick", func(context.Context, []any) (any, error) {
				ticks.Add(1)
				return nil, nil
			}),
		})
		// Background work keeps the originating deadline. Let the idle
		// sweep run before that deadline, including the post-sweep check.
		res, err := c.cs.CallTool(t.Context(), &mcp.CallToolParams{Name: RunCodeToolName, Arguments: map[string]any{
			"session": "idle", "timeout_ms": (DefaultIdleTTL + 5*time.Minute).Milliseconds(),
			"code": `
				const probe = require("probe");
				setImmediate(() => { probe.wait() });
				setInterval(probe.tick, 60000);
			`,
		}})
		if err != nil || res.IsError || decodeRunCodeOutput(t, res).Status != "completed" {
			t.Fatalf("start background work: %v, %v", res, err)
		}
		call := <-started
		c.want(t, "idle", readActivity, "running|1|1|0|4")
		mgr := c.srv.HostManager()
		time.Sleep(DefaultIdleTTL - time.Millisecond)
		if mgr.SweepIdle(t.Context()) != 0 || call.Err() != nil || ticks.Load() == 0 {
			t.Fatalf("before idle expiry: ctx=%v, ticks=%d", call.Err(), ticks.Load())
		}
		time.Sleep(time.Millisecond)
		if n := mgr.SweepIdle(t.Context()); n != 1 {
			t.Fatalf("expected one idle VM to be reclaimed, got %d", n)
		}
		synctest.Wait()
		st, err := mgr.SessionControl(c.key("idle")).Status()
		if err != nil || st.State != host.StateArchived || st.BackgroundActivity.State != "stopped" || !errors.Is(call.Err(), context.Canceled) {
			t.Fatalf("idle sweep: status=%+v, err=%v, call=%v", st, err, call.Err())
		}
		before := ticks.Load()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if ticks.Load() != before {
			t.Fatal("interval survived idle expiry")
		}
	})
}
