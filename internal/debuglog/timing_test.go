//go:build debug

package debuglog

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestProfileAccountsForOverlappingCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, timer := Start(t.Context())
		time.Sleep(time.Millisecond)
		timer.Resolved()
		call := Measure("fs.read", func(ctx context.Context, args []any) (any, error) {
			time.Sleep(5 * time.Millisecond)
			return nil, nil
		})
		go func() { _, _ = call(ctx, nil) }()
		time.Sleep(time.Millisecond)
		go func() { _, _ = call(ctx, nil) }()
		time.Sleep(time.Millisecond)
		_, pending := timer.Snapshot()
		if s := pending.Operations["fs.read"]; s.Pending != 2 || pending.ActiveUS != 2000 {
			t.Fatalf("pending: %+v", pending)
		}
		time.Sleep(5 * time.Millisecond)
		errCall := Measure("mcp.call", func(context.Context, []any) (any, error) {
			time.Sleep(time.Millisecond)
			return nil, errors.New("fixture failure")
		})
		_, _ = errCall(ctx, nil)
		duration, done := timer.Snapshot()
		if duration != 9*time.Millisecond || done.LookupUS != 1000 || done.ActiveUS != 7000 {
			t.Fatalf("overlap counted twice: %v %+v", duration, done)
		}
		if got := done.Operations["fs.read"]; got != (HostTiming{Calls: 2, TotalUS: 10000, MaxUS: 5000}) {
			t.Fatalf("parallel reads: %+v", got)
		}
		if got := done.Operations["mcp.call"]; got != (HostTiming{Calls: 1, Errors: 1, TotalUS: 1000, MaxUS: 1000}) {
			t.Fatalf("failed call: %+v", got)
		}
		if pending.Operations["fs.read"].Pending != 2 || len(pending.Operations) != 1 {
			t.Fatalf("late completion changed earlier profile: %+v", pending)
		}
	})
}
