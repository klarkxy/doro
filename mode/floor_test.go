package mode_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestMode_FloorStackPublicAPIAndZeroGojaBoundary(t *testing.T) {
	if mode.DefaultMaxFloorDepth != 16 {
		t.Fatalf("DefaultMaxFloorDepth = %d, want 16", mode.DefaultMaxFloorDepth)
	}

	var (
		sess   *mode.Session
		mu     sync.Mutex
		events []mode.TurnEvent
	)
	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("actors", map[string]any{
		"doroAsk": mode.NewFunc("doro.ask", func(ctx context.Context, _ []any) (any, error) {
			return sess.BorrowFloor(ctx, mode.BorrowOptions{TargetActor: "doro"}, func(c context.Context) (any, error) {
				r, err := sess.Submit(c, mode.Request{
					Actor: "doro",
					Code:  `const y = x * 2; y`,
				})
				if err != nil {
					return nil, err
				}
				return r.Value, nil
			})
		}),
	}); err != nil {
		t.Fatalf("RegisterNative: %v", err)
	}

	var err error
	sess, err = mode.New(mode.Options{
		Modules: reg,
		OnTurnEvent: func(ev mode.TurnEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	res, err := sess.Submit(context.Background(), mode.Request{
		Actor: "user",
		Code:  `const x = 21; const ans = await require("actors").doroAsk("double"); ans`,
	})
	if err != nil || res.Value != int64(42) || res.TurnSeq != 1 || res.Actor != "user" || res.FloorDepth != 0 {
		t.Fatalf("outer result = (%+v, %v)", res, err)
	}
	if sess.FloorDepth() != 0 {
		t.Fatalf("FloorDepth = %d, want 0", sess.FloorDepth())
	}

	mu.Lock()
	evtCount := len(events)
	mu.Unlock()
	if evtCount != 4 {
		t.Fatalf("expected 4 TurnEvents (2 starts + 2 ends), got %d: %+v", evtCount, events)
	}

	// Verify sentinel errors and exported floor stack methods expose zero JS engine types.
	if mode.ErrAskCycle == nil || mode.ErrMaxFloorDepth == nil || errors.Is(mode.ErrAskCycle, mode.ErrMaxFloorDepth) {
		t.Fatalf("sentinel errors malformed")
	}
	for _, fn := range []any{
		(*mode.Session).BorrowFloor,
		(*mode.Session).FloorTop,
		(*mode.Session).FloorDepth,
		(*mode.Session).InterruptTop,
		(*mode.Session).InterruptAll,
	} {
		ft := reflect.TypeOf(fn).String()
		if strings.Contains(ft, "goja") || strings.Contains(ft, "moejs") || strings.Contains(ft, "moego") {
			t.Fatalf("exported mode API exposes JS engine type: %s", ft)
		}
	}
}
