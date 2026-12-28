package mcpserver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/doro/internal/console"
	"github.com/klarkxy/doro/mode"
)

func budgetClient(t *testing.T, cfg Config) (windowClient, *jsonRPCValidatorWriter) {
	t.Helper()
	cfg.TrustMode, cfg.DisableArchive = true, true
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cs, wire, closeClient := connectTestClient(t, srv)
	t.Cleanup(closeClient)
	return windowClient{srv, cs, closeClient}, wire
}

func jsonBytes(t *testing.T, v any) int {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}

// Exercise actual SDK JSON-RPC framing over local pipes. The measured client
// never spills to disk. External host display policies require separate runs.
func TestMCPOutputBudgetMatrix(t *testing.T) {
	for _, n := range []int{8, 512, 2048} {
		for _, kind := range []string{"text", "array"} {
			t.Run(fmt.Sprintf("%s-%d", kind, n), func(t *testing.T) {
				c, wire := budgetClient(t, Config{})
				bytesSent := func() int {
					wire.mu.Lock()
					defer wire.mu.Unlock()
					return wire.buf.Len()
				}
				type measurement struct{ result, receipt, frame int }
				run := func(name, code string) (RunCodeOutput, measurement) {
					before := bytesSent()
					out := c.run(t, name, code)
					m := measurement{jsonBytes(t, out.Result), jsonBytes(t, out), bytesSent() - before}
					if !out.HasResult || m.result > mode.DefaultMaxResultBytes || m.frame <= m.receipt || m.receipt <= m.result {
						t.Fatalf("%s: %+v", name, m)
					}
					return out, m
				}
				generate := fmt.Sprintf(`const batch=Array.from({length:%d},(_,id)=>({id,path:"文😀/"+id,score:id%%7}));`, n)
				if kind == "text" {
					generate += `const data=batch.map(row=>JSON.stringify(row)).join("\n");`
				} else {
					generate += `const data=batch;`
				}
				const summarize = `const summarize = v => {
					const rows=typeof v==="string" ? v.split("\n").map(line=>JSON.parse(line)) : v;
					return {count:rows.length,sum:rows.reduce((n,r)=>n+r.score,0),sample:[rows[0].id,rows[rows.length-1].id]};
				};`
				direct, a := run("raw", generate+"data")
				again, b := run("raw", summarize+"summarize(_1)")
				compact, d := run("agg", generate+summarize+"summarize(data)")
				want := 0
				for i := range n {
					want += i % 7
				}
				expected := map[string]any{"count": float64(n), "sum": float64(want), "sample": []any{float64(0), float64(n - 1)}}
				if !reflect.DeepEqual(again.Result, expected) || !reflect.DeepEqual(compact.Result, expected) ||
					again.Truncated || compact.Truncated || d.result >= a.result || d.frame >= a.frame+b.frame {
					t.Fatalf("summary mismatch: %v/%v wanted %v, sizes %+v %+v", again.Result, compact.Result, expected, a, d)
				}
				if direct.Truncated != (n == 2048) || direct.Preview != direct.Truncated ||
					n == 512 && (a.result < 14<<10 || a.result > 42<<10) {
					t.Fatalf("unexpected sample band: %+v truncated=%t", a, direct.Truncated)
				}
				t.Logf("direct result=%d receipt=%d frame=%d truncated=%t; with recomputation frames=%d calls=2; summary result=%d receipt=%d frame=%d calls=1; display=inline extra_file_reads=0",
					a.result, a.receipt, a.frame, direct.Truncated, a.frame+b.frame, d.result, d.receipt, d.frame)
				wire.assertAllLinesValidJSONRPC(t)
			})
		}
	}
}

func TestMCPArrayReadOnce(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "rows.json")
	rows := make([]any, 3000)
	for i := range rows {
		rows[i] = map[string]any{"id": float64(i), "path": fmt.Sprintf("文件/%d", i)}
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	c := openWindowClient(t, root, "", "readonly")
	defer c.close()
	out := c.run(t, "rows", `const source=await fs.read("rows.json"); if(source.truncated)throw Error("partial");
		const rows=JSON.parse(source.content); rows`)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var n, h, start, end, omitted int
	_, err = fmt.Sscanf(out.Notice, "Result preview truncated. JS array: %d items. Samples [0,%d) and [%d,%d), %d whole items omitted.", &n, &h, &start, &end, &omitted)
	if err != nil || n != len(rows) || n != end || h < 1 || h >= start || start >= end || start-h != omitted ||
		!out.HasResult || !out.Preview || !out.Truncated || !strings.Contains(out.Notice, "Array.prototype.slice.call(_1, start, end)") {
		t.Fatal(out.Notice, err)
	}
	sample, ok := out.Result.(string)
	if !ok {
		t.Fatalf("expected JSON sample string, got %T", out.Result)
	}
	var preview []any
	if err := json.Unmarshal([]byte(sample), &preview); err != nil || len(preview) != n-omitted+1 ||
		!reflect.DeepEqual(preview[h], map[string]any{"omitted": float64(omitted)}) {
		t.Fatalf("wrong array sample: n=%d err=%v", len(preview), err)
	}
	if !reflect.DeepEqual(preview[:h], rows[:h]) || !reflect.DeepEqual(preview[h+1:], rows[start:end]) {
		t.Fatalf("sample differs from source ranges [0,%d) and [%d,%d)", h, start, end)
	}

	// Compare every saved row with the Go fixture, including the omitted
	// interval. A permutation can preserve identity, the sum and both ends.
	for lo := 0; lo < n; lo += 512 {
		hi := min(lo+512, n)
		page := c.run(t, out.SessionID, fmt.Sprintf(`Array.prototype.slice.call(_1,%d,%d)`, lo, hi))
		if !page.HasResult || page.Preview || page.Truncated || !reflect.DeepEqual(page.Result, rows[lo:hi]) {
			t.Fatalf("readback differs from source [%d,%d): %s", lo, hi, page.Notice)
		}
	}
	c.want(t, out.SessionID, fmt.Sprintf(`Array.prototype.slice.call(_1,%d,%d).map(x=>x.id).join("|")`, h, h+2), fmt.Sprintf("%d|%d", h, h+1))
	c.want(t, out.SessionID, `[rows===_1,_1.reduce((n,r)=>n+r.id,0),_1.at(-1).path].join("|")`, "true|4498500|文件/2999")
}

func TestMCPSourcePreviewAndLogBoundaries(t *testing.T) {
	root := t.TempDir()
	// Distinct six-byte lines keep the exact byte boundaries while making
	// repeated or reordered pages observable.
	var source strings.Builder
	for line := 1; line <= 16384; line++ {
		fmt.Fprintf(&source, "%05d\n", line)
	}
	if err := os.WriteFile(filepath.Join(root, "batch.txt"), []byte(source.String()), 0600); err != nil {
		t.Fatal(err)
	}
	c := openWindowClient(t, root, "", "readonly")
	defer c.close()

	// Inspect the read's own flag before returning the delivered byte count.
	// The scalar fits the output budget even though the file did not fit.
	small := c.run(t, "batch", `const partial=await fs.read("batch.txt",{maxBytes:73728});
		if(partial.truncated!==true) throw Error("missing source flag"); partial.bytes`)
	if !small.HasResult || small.Result != float64(73728) || small.Preview || small.Truncated || small.LogsTruncated {
		t.Fatal(small)
	}
	// The second read and its result preview are both cut. The reference
	// must recover exactly the prefix delivered by fs.read.
	partial := c.run(t, "batch", `const second=await fs.read("batch.txt",{maxBytes:73728});
		if(second.truncated!==true) throw Error("missing source flag"); second.content`)
	if !partial.HasResult || !partial.Preview || !partial.Truncated || partial.LogsTruncated ||
		strings.Contains(partial.Notice, "full untruncated value") || !strings.Contains(partial.Notice, "73728 UTF-16") ||
		!strings.Contains(partial.Notice, "available in _2 ") {
		t.Fatal(partial.Notice)
	}
	c.want(t, "batch", `[partial.truncated,second.truncated,_2.length,_2===second.content,_2===partial.content].join("|")`, "true|true|73728|true|true")

	exact := c.run(t, "batch", `const all=await fs.read("batch.txt",{maxBytes:98304});
		if(all.truncated!==false) throw Error("unexpected source flag"); all.content`)
	if !exact.HasResult || !exact.Preview || !exact.Truncated || exact.LogsTruncated || !strings.Contains(exact.Notice, "98304 UTF-16") {
		t.Fatal(exact.Notice)
	}
	logged := c.run(t, "batch", `console.log(all.content); all.bytes`)
	if logged.Result != float64(98304) || logged.Truncated || !logged.LogsTruncated || len(logged.Logs) != 1 ||
		len(logged.Logs[0].Message)+5 > DefaultMaxLogBytes {
		t.Fatalf("unexpected log flags: %t/%t", logged.Truncated, logged.LogsTruncated)
	}

	// Reassemble only verified line ranges. Never append a cut page.
	c.want(t, "batch", `const pages=[];
		for(let start=1;start<=16384;start+=4096){
			const part=await fs.read("batch.txt",{startLine:start,endLine:start+4095,maxBytes:24576});
			if(part.truncated!==false || part.bytes!==24576)throw Error("incomplete page at "+start);
			pages.push(part.content)
		}
		String(pages.join("")===all.content && all.content.slice(0,_1)===_2)`, "true")

	// Simulate an outer client with its own inline policy. Use the same
	// checked data, with no new source read and no doro truncation.
	const inlineBytes = 16 << 10
	attachment := filepath.Join(t.TempDir(), "reply.json")
	for _, tc := range []struct {
		code      string
		want      any
		wantReads int
	}{
		{`all.content.slice(0,24576)`, source.String()[:24576], 1},
		{`all.content.slice(0,24576).split("\n").length-1`, float64(4096), 0},
	} {
		out := c.run(t, "batch", tc.code)
		receipt, err := json.Marshal(out)
		if err != nil || !out.HasResult || out.Preview || out.Truncated || out.LogsTruncated {
			t.Fatalf("unexpected doro limit: %q, err=%v", out.Notice, err)
		}
		reads := 0
		if len(receipt) > inlineBytes {
			if err := os.WriteFile(attachment, receipt, 0600); err != nil {
				t.Fatal(err)
			}
			receipt, err = os.ReadFile(attachment)
			if err != nil {
				t.Fatal(err)
			}
			reads++
		}
		var shown RunCodeOutput
		if err := json.Unmarshal(receipt, &shown); err != nil || shown.Result != tc.want || reads != tc.wantReads {
			t.Fatalf("client: bytes=%d reads=%d err=%v", len(receipt), reads, err)
		}
		t.Logf("simulated inline limit=%d receipt=%d truncated=%t extra_file_reads=%d", inlineBytes, len(receipt), out.Truncated, reads)
	}
}

func TestMCPOutputKinds(t *testing.T) {
	c, _ := budgetClient(t, Config{MaxResultBytes: 128})
	for _, tc := range []struct{ name, code, hint, probe, want string }{
		{"object", `({id:1,body:"x".repeat(2000),path:"/end"})`, "Object.keys(_1).slice", `String(_1.body.length)`, "2000"},
		{"map", `new Map([["key","x".repeat(2000)]])`, "available in _1", `String(_1.get("key").length)`, "2000"},
		{"set", `new Set(["x".repeat(2000)])`, "available in _1", `String(_1.size)`, "1"},
		{"number", `10n ** 1024n`, "available in _1", `typeof _1`, "bigint"},
	} {
		got := c.run(t, tc.name, tc.code)
		if !got.Truncated || !strings.Contains(got.Notice, tc.hint) || strings.Contains(got.Notice, "_1.slice(") {
			t.Fatalf("%s: %q", tc.name, got.Notice)
		}
		c.want(t, tc.name, tc.probe, tc.want)
	}
	for _, code := range []string{`[]`, `""`, `0`, `false`, `null`, `undefined`, `"x".repeat(126)`, `({truncated:true})`} {
		got := c.run(t, "normal", code)
		if !got.HasResult || got.Truncated || got.Notice != "" {
			t.Fatalf("false positive %s: %+v", code, got)
		}
	}
}

func TestMCPOutputTinyBudget(t *testing.T) {
	c, _ := budgetClient(t, Config{MaxResultBytes: 1})
	for _, code := range []string{`"中😀"`, `[42]`, `({key:"value"})`, `undefined`} {
		got := c.run(t, "tiny", code)
		if !got.HasResult || !got.Preview || !got.Truncated || got.Result != nil || got.IsNull ||
			got.IsUndefined != (code == "undefined") || !strings.Contains(got.Notice, "available in _") {
			t.Fatalf("%s: %+v", code, got)
		}
	}
	check := c.run(t, "tiny", `_1.length+_2.length+Object.keys(_3).length`)
	if check.Truncated || check.Result != float64(5) {
		t.Fatal(check)
	}
}

func TestMCPOutputBudgetsIndependent(t *testing.T) {
	for _, limit := range []int{64, 4096} {
		c, _ := budgetClient(t, Config{MaxResultBytes: limit, MaxLogBytes: 64, Redact: func(s string) string {
			return strings.ReplaceAll(s, "private-text", "***")
		}})
		first := c.run(t, "limits", `const data="中😀\n".repeat(200); console.log("x".repeat(59)); data`)
		if first.LogsTruncated || len(first.Logs) != 1 || len(first.Logs[0].Message) != 59 ||
			first.Truncated != (limit == 64) || jsonBytes(t, first.Result) > limit {
			t.Fatalf("limit %d: %+v", limit, first)
		}
		before, _ := json.Marshal(first)
		renderer := console.NewRenderer(nil, console.RenderConfig{ResultFoldLines: 1})
		opts := console.ResultRenderOptions{TurnIndex: 1, Preview: first.Preview, Truncated: first.Truncated}
		_, folded := renderer.RenderResult(first.Result, opts)
		renderer.SetResultFoldLines(-1)
		_, unfolded := renderer.RenderResult(first.Result, opts)
		after, _ := json.Marshal(first)
		if folded == 0 || unfolded != 0 || string(before) != string(after) {
			t.Fatalf("folded=%d unfolded=%d", folded, unfolded)
		}
		single := c.run(t, "limits", `console.log("private-text"+data); _1.length`)
		if single.Truncated || !single.LogsTruncated || single.LogsDropped != 0 || len(single.Logs) != 1 || single.Result != float64(800) ||
			!utf8.ValidString(single.Logs[0].Message) || !strings.HasPrefix(single.Logs[0].Message, "***") ||
			len(single.Logs[0].Message) > 59 || strings.Contains(single.Notice, "available in _") {
			t.Fatal(single)
		}
		many := c.run(t, "limits", `for(let i=0;i<3;i++) console.log("x".repeat(27)); data===_1`)
		if many.Result != true || many.Truncated || !many.LogsTruncated || many.LogsDropped != 1 || len(many.Logs) != 2 {
			t.Fatal(many)
		}
		c.want(t, "limits", `data.slice(0,4)`, "中😀\n")
	}
}
