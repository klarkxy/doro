package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func buildBenchSheetRows(n int, tailKind string) []*row {
	rows := make([]*row, 0, n+2)
	id := 1
	for len(rows)+4 <= n {
		i := id
		cid1 := fmt.Sprintf("bc%da", i)
		cid2 := fmt.Sprintf("bc%db", i)
		rows = append(rows,
			&row{id: id, kind: "tool", caption: "doro", text: "step()", eventID: "call:" + cid1, callID: cid1, status: traceStatusDone, duration: 2 * time.Millisecond},
			&row{id: id + 1, kind: "result", caption: "_1", text: "ok", callID: cid1},
			&row{id: id + 2, kind: "tool", caption: "doro", text: "verify()", eventID: "call:" + cid2, callID: cid2, status: traceStatusDone, duration: 3 * time.Millisecond},
			&row{id: id + 3, kind: "markdown", caption: "doro", live: ui.NewSignal("summary"), done: ui.NewSignal(true)},
		)
		id += 4
	}
	for len(rows) < n {
		rows = append(rows, &row{id: id, kind: "note", caption: "记录", text: "entry"})
		id++
	}
	if tailKind != "" {
		rows = append(rows, &row{id: id, kind: tailKind})
	}
	return rows
}

func newBenchSheet(rows []*row) *sheet {
	p := newSheetShell("bench-sheet", nil, "bench", titleDefault, stateHot)
	p.rows.Set(rows)
	p.number = len(rows)
	return p
}

func BenchmarkSheetBeforeBusy(b *testing.B) {
	const baseRows = 10000
	p := newBenchSheet(buildBenchSheetRows(baseRows, "busy"))
	nextID := baseRows + 10
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		nextID++
		p.beforeBusy(&row{id: nextID, kind: "log", caption: "日志", text: "line"})
	}
}

func BenchmarkSheetBeforeTail(b *testing.B) {
	const baseRows = 10000
	p := newBenchSheet(buildBenchSheetRows(baseRows, "prompt"))
	nextID := baseRows + 10
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		nextID++
		p.beforeTail(&row{id: nextID, kind: "note", caption: "提示", text: "view"})
	}
}

func BenchmarkSheetAppendAndReproject(b *testing.B) {
	const baseRows = 10000
	p := newBenchSheet(buildBenchSheetRows(baseRows, "busy"))
	_ = p.projectedItems()
	nextID := baseRows + 10
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		nextID++
		var r *row
		switch i % 4 {
		case 0:
			cid := fmt.Sprintf("live%d", i)
			r = &row{id: nextID, kind: "tool", caption: "doro", text: "run()", eventID: "call:" + cid, callID: cid, status: traceStatusRunning}
		case 1:
			cid := fmt.Sprintf("live%d", i-1)
			r = &row{id: nextID, kind: "result", caption: "_1", text: "ok", callID: cid}
		case 2:
			cid := fmt.Sprintf("live%d", i)
			r = &row{id: nextID, kind: "tool", caption: "doro", text: "check()", eventID: "call:" + cid, callID: cid, status: traceStatusDone}
		default:
			r = &row{id: nextID, kind: "markdown", caption: "doro", live: ui.NewSignal("reply"), done: ui.NewSignal(true)}
		}
		p.beforeBusy(r)
		items := p.projectedItems()
		if len(items) == 0 {
			b.Fatal("empty projection")
		}
	}
}

func BenchmarkSheetSessionCumulativeAppendAndReproject(b *testing.B) {
	const sessionRows = 2000
	b.ReportAllocs()
	for range b.N {
		p := newBenchSheet([]*row{{id: 1, kind: "busy"}})
		_ = p.projectedItems()
		nextID := 2
		for i := range sessionRows {
			nextID++
			var r *row
			switch i % 4 {
			case 0:
				cid := fmt.Sprintf("s%d", i)
				r = &row{id: nextID, kind: "tool", caption: "doro", text: "step()", eventID: "call:" + cid, callID: cid, status: traceStatusDone}
			case 1:
				cid := fmt.Sprintf("s%d", i-1)
				r = &row{id: nextID, kind: "result", caption: "_1", text: "ok", callID: cid}
			case 2:
				cid := fmt.Sprintf("s%d", i)
				r = &row{id: nextID, kind: "tool", caption: "doro", text: "verify()", eventID: "call:" + cid, callID: cid, status: traceStatusDone}
			default:
				r = &row{id: nextID, kind: "markdown", caption: "doro", live: ui.NewSignal("summary"), done: ui.NewSignal(true)}
			}
			p.beforeBusy(r)
			items := p.projectedItems()
			if len(items) == 0 {
				b.Fatal("empty projection")
			}
		}
	}
}
