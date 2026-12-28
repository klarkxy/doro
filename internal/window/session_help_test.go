package window

import (
	"context"
	"testing"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/mode"
)

func TestInteractiveSessionHelpUsesRealExports(t *testing.T) {
	for _, save := range []bool{false, true} {
		cfg := Config{}
		if save {
			cfg.SaveFileFunc = func(context.Context, string, []byte) (string, error) {
				t.Error("help invoked session.save")
				return "", nil
			}
		}
		w, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		s := w.currentSession()
		res, err := s.Submit(t.Context(), mode.Request{
			Inputs: map[string]any{"save": save},
			Code: `
				const markers = {status:"floor_depth", history:"folded_result", show:"logs_dropped",
					set:"result_fold", reset:"Live bindings", close:"discarded", archive:"host-managed", restore:"skipped"};
				const details = Object.entries(markers).every(([key, marker]) =>
					help(session[key]).includes(marker) && help(session[key]).includes("Example:"));
				details && dir().includes("session") && help().includes("Host globals") &&
					help("session").includes("session.show(n)") && !require.available().includes("session") &&
					require.resolve("session") === null && require.resolve("doro/window") === null &&
					!require.list().some(name => name.startsWith("doro/window")) &&
					help(session.history).includes("(sync)") && help(session.archive).includes("(async)") &&
					help(session).includes("session.save") === inputs.save &&
					help(session.save).includes("overwrite") === inputs.save
			`,
		})
		if err != nil || res.Value != true {
			t.Fatalf("save=%v: %+v, %v", save, res, err)
		}
	}
}

func TestSessionHelpDistinguishesRecordedAndLiveResults(t *testing.T) {
	w, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, code := range []string{"42", "session.reset()"} {
		if _, err := w.Submit(t.Context(), console.SubmitRequest{Code: code}, nil); err != nil {
			t.Fatal(err)
		}
	}
	res, err := w.Session().Submit(t.Context(), mode.Request{Code: `
		const first = session.history().find(row => row.turn_seq === 1);
		const saved = session.show(1);
		first.value_available && saved.value_available && saved.result === 42 && typeof _1 === "undefined" &&
			help(session.history).includes("end of that turn") && help(session.history).includes("live _n") &&
			help(session.show).includes("recorded output") &&
			help(session.reset).includes("host-managed reset deletes the stored archive") &&
			help(session.reset).includes("session.restore() cannot recover")
	`})
	if err != nil || res.Value != true {
		t.Fatalf("recorded result after reset: %+v, %v", res, err)
	}
}
