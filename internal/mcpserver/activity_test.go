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
