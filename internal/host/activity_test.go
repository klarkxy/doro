package host

import (
	"testing"

	"github.com/klarkxy/doro/mode"
)

type cyclicActivityVM struct{ historyVM }

func (v *cyclicActivityVM) UnwrapVM() VM { return v }

func TestStatusWithoutObservableActivity(t *testing.T) {
	m, key := historyManager(t, 1)
	ctrl := m.SessionControl(key)
	check := func(state string) {
		t.Helper()
		got, err := ctrl.Status()
		if err != nil || got.BackgroundActivity != (mode.BackgroundActivity{State: state}) {
			t.Fatalf("expected %s, got %+v, err=%v", state, got, err)
		}
	}
	check("unknown") // a custom VM with no instrumentation
	if _, err := m.Archive(t.Context(), key, ArchiveReasonManual); err != nil {
		t.Fatal(err)
	}
	check("stopped") // the logical session has no attached VM
	if got := newManagedVM(&cyclicActivityVM{}).backgroundActivity(); got.State != "unknown" {
		t.Fatalf("cyclic wrapper: %+v", got)
	}
}
