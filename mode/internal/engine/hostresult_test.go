package engine

import (
	"sync"
	"testing"

	"github.com/dop251/goja"
)

func TestHostResultDefinitionFailureReturnsError(t *testing.T) {
	// Force a collision past validation. Neither a panic nor a recorded
	// warning is acceptable when JS never received the array.
	pv := preparedValue{kind: kindArray, objVal: []preparedEntry{
		{key: "same", val: preparedValue{kind: kindInt, iVal: 1}},
		{key: "same", val: preparedValue{kind: kindInt, iVal: 2}},
	}}
	scope := new(evalScope)
	_, err := new(Runtime).deliverHostResult(goja.New(), scope, pv, &SourceWarning{Source: "invalid"})
	if err == nil || len(scope.sourceWarnings) != 0 {
		t.Fatalf("error=%v warnings=%v", err, scope.sourceWarnings)
	}
}

func TestHostResultConcurrentWarningHandoff(t *testing.T) {
	// Model a forced return racing the last delivery on the event loop.
	// The transferred slice belongs exclusively to the caller, including
	// during redaction, even if the detached handler eventually returns.
	for range 100 {
		scope := new(evalScope)
		scope.recordSourceWarning(SourceWarning{Source: "first"})
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			for i := 1; i <= 12; i++ {
				scope.recordSourceWarning(SourceWarning{Source: "later", NextOffset: i})
			}
		})
		close(start)
		var res ExecResult
		scope.takeSourceWarnings(&res)
		res.SourceWarnings[0].Source = "redacted"
		wg.Wait()
		if len(res.SourceWarnings) > maxSourceWarnings || len(scope.sourceWarnings) != 0 ||
			res.SourceWarnings[0].Source != "redacted" || res.SourceWarningsDropped != scope.sourceWarningsDropped {
			t.Fatalf("unstable receipt: %+v", res)
		}
	}
}
