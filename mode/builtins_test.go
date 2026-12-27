package mode_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestMode_WindowBuiltinsAndSlotsSnapshotZeroGojaBoundary(t *testing.T) {
	if mode.DefaultMaxVarSnapshotBytes != 1*1024*1024 || mode.DefaultMaxTotalSnapshotBytes != 8*1024*1024 {
		t.Fatalf("unexpected default snapshot bounds: var=%d total=%d",
			mode.DefaultMaxVarSnapshotBytes, mode.DefaultMaxTotalSnapshotBytes)
	}

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNativeWithDescription("demo", "Demo host module", map[string]any{
		"echo": mode.NewHostFunc(mode.HostFuncOptions{
			Name:        "demo.echo",
			Description: "echo(x) -> Promise<x>",
		}, func(_ context.Context, args []any) (any, error) {
			return args[0], nil
		}),
	}); err != nil {
		t.Fatalf("RegisterNativeWithDescription: %v", err)
	}

	var exitCodeSeen int
	var exited bool
	sess, err := mode.New(mode.Options{
		Modules: reg,
		UnavailableCapabilities: []mode.UnavailableCapability{
			{Name: "exec", Reason: "disabled in sandbox"},
		},
		MisuseHints: []mode.MisuseHint{
			{Module: "demo", Member: "echoSync", Message: "use await demo.echo(x)"},
		},
		OnExit: func(code int) {
			exited = true
			exitCodeSeen = code
		},
	})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}
	defer sess.Close()

	res, err := sess.Submit(context.Background(), mode.Request{
		Code: `const answer = await require("demo").echo(42); help("demo")`,
	})
	if err != nil || !strings.Contains(res.Value.(string), "echo(x) -> Promise<x>") {
		t.Fatalf("help('demo') = (%+v, %v)", res, err)
	}

	snaps, err := sess.InspectBindings(mode.SnapshotOptions{})
	if err != nil || len(snaps) != 1 || snaps[0].Name != "answer" || !snaps[0].Restorable || string(snaps[0].ValueJSON) != "42" {
		t.Fatalf("InspectBindings = (%+v, %v)", snaps, err)
	}

	sess2, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New 2: %v", err)
	}
	defer sess2.Close()
	if err := sess2.RestoreBinding(snaps[0].Name, snaps[0].ValueJSON, snaps[0].IsConst); err != nil {
		t.Fatalf("RestoreBinding: %v", err)
	}
	r2, err := sess2.Submit(context.Background(), mode.Request{Code: `answer + 1`})
	if err != nil || r2.Value != int64(43) {
		t.Fatalf("restored submit = (%+v, %v)", r2, err)
	}

	rExit, err := sess.Submit(context.Background(), mode.Request{Code: `exit(5)`})
	if err != nil || !rExit.ExitRequested || rExit.ExitCode != 5 || !exited || exitCodeSeen != 5 {
		t.Fatalf("exit(5) = (%+v, %v) exited=%v code=%d", rExit, err, exited, exitCodeSeen)
	}

	for _, fn := range []any{
		(*mode.Session).InspectBindings,
		(*mode.Session).RestoreBinding,
		(*mode.Session).RestoreBindingWithContext,
		(*mode.StaticRegistry).RegisterNativeWithDescription,
		(*mode.StaticRegistry).ListAvailable,
	} {
		ft := reflect.TypeOf(fn).String()
		if strings.Contains(ft, "goja") || strings.Contains(ft, "moejs") || strings.Contains(ft, "moego") {
			t.Fatalf("exported mode API exposes JS engine type: %s", ft)
		}
	}
}
