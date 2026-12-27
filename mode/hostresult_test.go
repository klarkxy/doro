package mode_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func TestHostArrayPropertiesAndSourceWarnings(t *testing.T) {
	page := func(_ context.Context, _ []any) (any, error) {
		return mode.HostResult{
			Value:           []any{2, 1},
			ArrayProperties: map[string]any{"truncated": true, "nextOffset": 2},
			SourceWarning:   &mode.SourceWarning{Source: "lookup", Reason: "limit", Truncated: true, NextOffset: 2, Hint: "retry secret"},
		}, nil
	}
	sess, err := mode.New(mode.Options{
		Redact: func(s string) string { return strings.ReplaceAll(s, "secret", "***") },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	res, err := sess.Submit(t.Context(), mode.Request{
		Inputs: map[string]any{
			"sync":  mode.NewSyncFunc("sync", page),
			"async": mode.NewFunc("async", page),
			"echo":  mode.NewFunc("echo", func(_ context.Context, args []any) (any, error) { return args[0], nil }),
		},
		Code: `
            const rows = await inputs.async();
            const descriptor = Object.getOwnPropertyDescriptor(rows, "truncated");
            if (!Array.isArray(rows) || !rows.truncated || rows.nextOffset !== 2 ||
                !inputs.sync().truncated || descriptor.writable || descriptor.enumerable ||
                descriptor.configurable || Object.keys(rows).join() !== "0,1" ||
                JSON.stringify(rows) !== "[2,1]") throw Error("not a plain array with metadata");
            return await inputs.echo(rows.sort());
        `,
	})
	if err != nil || !reflect.DeepEqual(res.Value, []any{int64(1), int64(2)}) || res.Truncated {
		t.Fatalf("result = %+v, err = %v", res, err)
	}
	want := []mode.SourceWarning{{Source: "lookup", Reason: "limit", Truncated: true, NextOffset: 2, Hint: "retry ***"}}
	if !reflect.DeepEqual(res.SourceWarnings, want) || res.SourceWarningsDropped != 0 {
		t.Fatalf("warnings = %+v", res)
	}
	res, err = sess.Submit(t.Context(), mode.Request{
		Code: `return {source_warnings: [{source:"lookup"}], truncated: true, offset: rows.nextOffset}`,
	})
	if err != nil || len(res.SourceWarnings) != 0 || res.Value.(map[string]any)["offset"] != int64(2) {
		t.Fatalf("stale or forged warning: %+v, err = %v", res, err)
	}
}

func TestHostArrayPropertiesValidateTogether(t *testing.T) {
	for name, props := range map[string]map[string]any{
		"index":        {"0": 1},
		"length":       {"length": 42},
		"unsafe":       {"total": mode.MaxSafeInteger + 1},
		"function":     {"fn": mode.NewFunc("fn", nil)},
		"sharedBudget": {"info": strings.Repeat("x", 60)},
	} {
		t.Run(name, func(t *testing.T) {
			fn := mode.NewFunc("page", func(context.Context, []any) (any, error) {
				return mode.HostResult{Value: []any{strings.Repeat("y", 60)}, ArrayProperties: props,
					SourceWarning: &mode.SourceWarning{Source: "rejected"}}, nil
			})
			res, err := mode.Run(t.Context(), mode.Options{InputLimits: mode.InputLimits{MaxBytes: 128}}, mode.Request{
				Code:   `try { await inputs.page(); return "accepted" } catch (e) { return "rejected" }`,
				Inputs: map[string]any{"page": fn},
			})
			if err != nil || res.Value != "rejected" || len(res.SourceWarnings) != 0 {
				t.Fatalf("res=%+v err=%v", res, err)
			}
		})
	}
}

func TestHostSourceWarningsBoundedAndIndependentOfBudgets(t *testing.T) {
	page := mode.NewFunc("page", func(_ context.Context, args []any) (any, error) {
		return mode.HostResult{Value: 1, SourceWarning: &mode.SourceWarning{Source: "lookup", Reason: "limit", Truncated: true, NextOffset: int(args[0].(int64))}}, nil
	})
	res, err := mode.Run(t.Context(), mode.Options{MaxLogBytes: 16, MaxResultBytes: 32}, mode.Request{
		Inputs: map[string]any{"page": page},
		Code: `
            await Promise.all(Array.from({length:12}, (_,i)=>inputs.page(i+1)));
            console.log("x".repeat(512));
            return "x".repeat(512);
        `,
	})
	if err != nil || !res.LogsTruncated || !res.Truncated || len(res.SourceWarnings) != 8 || res.SourceWarningsDropped != 4 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestSourceNoticeNextOffset(t *testing.T) {
	res := mode.Result{SourceWarnings: []mode.SourceWarning{
		{Source: "lookup", Reason: "limit", Truncated: true, NextOffset: 12},
		{Source: "list", Reason: "limit", Truncated: true, NextOffset: 24, Hint: "Keep the same filter."},
		{Source: "grep", Reason: "limit", Truncated: true, NextOffset: 36, Hint: "Continue with offset: 36."},
		{Source: "other", Reason: "limit", Truncated: true, NextOffset: 4, Hint: "Maximum offset: 40."},
		{Source: "read", Reason: "ioError"},
	}}
	notice := res.AppendSourceNotice("Existing notice.")
	for _, want := range []string{"Existing notice.", "offset: 12", "Keep the same filter.", "offset: 24", "offset: 36", "offset: 4."} {
		if strings.Count(notice, want) != 1 {
			t.Errorf("expected %q once in %q", want, notice)
		}
	}
	if strings.Contains(notice, "offset: 0") {
		t.Errorf("invented continuation: %q", notice)
	}
}
