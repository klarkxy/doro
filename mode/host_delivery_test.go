package mode_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/doro/mode"
)

func TestSavedHostErrorBypassesInheritedValueSetter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := mode.New(mode.Options{MaxCallStackSize: 16})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		fail := mode.NewFunc("fail", func(context.Context, []any) (any, error) {
			time.Sleep(time.Millisecond)
			return nil, errors.New("upstream")
		})
		_, err = s.Submit(t.Context(), mode.Request{Inputs: map[string]any{"fail": fail}, Code: `
			let writes = 0;
			function overflow() { return overflow() }
			Object.defineProperty(Object.prototype, "value", { configurable: true,
				set() { writes++; overflow() }
			});
			const saved = inputs.fail().catch(e => e);
		`})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
		checkActivity(t, s, mode.BackgroundActivity{State: "idle"})
		got, err := s.Submit(t.Context(), mode.Request{Timeout: time.Second, Code: `
			delete Object.prototype.value;
			const e = await saved;
			return writes === 0 && e instanceof GoError &&
				e.value.Error() === e.message && e.message.includes("upstream");
		`})
		if err != nil || got.Value != true || len(got.BackgroundLogs) != 0 {
			t.Fatalf("host rejection: %+v, err=%v", got, err)
		}
	})
}
