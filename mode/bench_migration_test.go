package mode_test

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"testing"

	"github.com/klarkxy/doro/mode"
)

func buildMigrationLogPayload(targetBytes int) string {
	type logEntry struct {
		ID        int    `json:"id"`
		TS        string `json:"ts"`
		Level     string `json:"level"`
		Service   string `json:"service"`
		LatencyMS int    `json:"latency_ms"`
		OK        bool   `json:"ok"`
		Message   string `json:"msg"`
	}
	levels := []string{"info", "info", "warn", "error", "debug"}
	services := []string{"api-gateway", "auth-svc", "worker-pool", "storage-node", "search-idx"}
	entries := make([]logEntry, 0, targetBytes/120)
	for i := 0; ; i++ {
		lvl := levels[i%len(levels)]
		entries = append(entries, logEntry{
			ID:        i,
			TS:        fmt.Sprintf("2026-12-27T18:%02d:%02dZ", (i/60)%60, i%60),
			Level:     lvl,
			Service:   services[i%len(services)],
			LatencyMS: 12 + (i*37)%480,
			OK:        lvl != "error",
			Message:   fmt.Sprintf("handled request seq=%d partition=%d status=%s", i, i%16, lvl),
		})
		if len(entries)%100 == 0 {
			b, err := json.Marshal(entries)
			if err == nil && len(b) >= targetBytes {
				return string(b)
			}
		}
	}
}

func BenchmarkMigration_RuntimeCreate(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		s, err := mode.New(mode.Options{})
		if err != nil {
			b.Fatal(err)
		}
		if err := s.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMigration_FirstSubmit(b *testing.B) {
	ctx := context.Background()
	const code = `const xs = [1, 2, 3, 4, 5].map(n => n * 2); xs.reduce((a, b) => a + b, 0)`
	b.ReportAllocs()
	for b.Loop() {
		s, err := mode.New(mode.Options{})
		if err != nil {
			b.Fatal(err)
		}
		res, err := s.Submit(ctx, mode.Request{Code: code})
		if err != nil {
			_ = s.Close()
			b.Fatal(err)
		}
		if res.Value != int64(30) {
			_ = s.Close()
			b.Fatalf("unexpected value: %#v", res.Value)
		}
		if err := s.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMigration_HotRepeatSubmit(b *testing.B) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	ctx := context.Background()
	if _, err := s.Submit(ctx, mode.Request{Code: `const state = { count: 0, acc: 0 };`}); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		res, err := s.Submit(ctx, mode.Request{Code: `state.count += 1; state.acc += (state.count & 7); state.count`})
		if err != nil {
			b.Fatal(err)
		}
		if !res.HasResult {
			b.Fatal("expected result")
		}
	}
}

func BenchmarkMigration_JSCompute(b *testing.B) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	ctx := context.Background()
	const computeCode = `(() => {
  const limit = 10000;
  const sieve = new Uint8Array(limit + 1);
  const primes = [];
  for (let i = 2; i <= limit; i++) {
    if (!sieve[i]) {
      primes.push(i);
      for (let j = i * i; j <= limit; j += i) {
        sieve[j] = 1;
      }
    }
  }
  const filtered = primes.filter(p => p % 10 === 7).map(p => p * 3 + 1);
  let sum = 0;
  for (let i = 0; i < filtered.length; i++) sum += filtered[i];
  return primes.length * 1000000 + (sum % 1000000);
})()`

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		res, err := s.Submit(ctx, mode.Request{Code: computeCode})
		if err != nil {
			b.Fatal(err)
		}
		if res.Value != int64(1229266116) {
			b.Fatalf("unexpected compute result: %#v", res.Value)
		}
	}
}

func BenchmarkMigration_LargeJSONLogAgg(b *testing.B) {
	payload := buildMigrationLogPayload(200 * 1024)
	s, err := mode.New(mode.Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	ctx := context.Background()
	const code = `(() => {
  const rows = JSON.parse(inputs.raw);
  const byService = Object.create(null);
  let errors = 0;
  for (let i = 0; i < rows.length; i++) {
    const r = rows[i];
    if (!r.ok || r.latency_ms >= 300) {
      let bucket = byService[r.service];
      if (!bucket) {
        bucket = { count: 0, maxLatency: 0, sumLatency: 0 };
        byService[r.service] = bucket;
      }
      bucket.count++;
      bucket.sumLatency += r.latency_ms;
      if (r.latency_ms > bucket.maxLatency) bucket.maxLatency = r.latency_ms;
      if (!r.ok) errors++;
    }
  }
  return { total: rows.length, errors, services: Object.keys(byService).length };
})()`

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		res, err := s.Submit(ctx, mode.Request{
			Code:   code,
			Inputs: map[string]any{"raw": payload},
		})
		if err != nil {
			b.Fatal(err)
		}
		m, ok := res.Value.(map[string]any)
		if !ok || m["services"] != int64(5) {
			b.Fatalf("unexpected agg result: %#v", res.Value)
		}
	}
}

func BenchmarkMigration_GoJSHighFreq(b *testing.B) {
	stepFn := mode.NewSyncFunc("bench.step", func(_ context.Context, args []any) (any, error) {
		var acc, idx int64
		if len(args) >= 1 {
			if v, ok := args[0].(int64); ok {
				acc = v
			}
		}
		if len(args) >= 2 {
			if v, ok := args[1].(int64); ok {
				idx = v
			}
		}
		return acc + idx*2 + 1, nil
	})

	reg := mode.NewStaticRegistry(nil)
	if err := reg.RegisterNative("benchhost", map[string]any{"step": stepFn}); err != nil {
		b.Fatal(err)
	}

	s, err := mode.New(mode.Options{Modules: reg})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	ctx := context.Background()
	if _, err := s.Submit(ctx, mode.Request{Code: `const __step = require("benchhost").step;`}); err != nil {
		b.Fatal(err)
	}

	const code = `(() => {
  let acc = 0;
  for (let i = 0; i < 100; i++) {
    acc = __step(acc, i);
  }
  return acc;
})()`

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		res, err := s.Submit(ctx, mode.Request{Code: code})
		if err != nil {
			b.Fatal(err)
		}
		if res.Value != int64(10000) {
			b.Fatalf("unexpected step result: %#v", res.Value)
		}
	}
}

func BenchmarkMigration_CrossTurnPromise(b *testing.B) {
	s, err := mode.New(mode.Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := s.Submit(ctx, mode.Request{
			Code: `(() => { let r; globalThis.__p = new Promise(fn => { r = fn }); globalThis.__resolve = r; globalThis.__chained = globalThis.__p.then(v => v + 1); })()`,
		}); err != nil {
			b.Fatal(err)
		}
		res, err := s.Submit(ctx, mode.Request{
			Code: `globalThis.__resolve(41); await globalThis.__chained`,
		})
		if err != nil {
			b.Fatal(err)
		}
		if res.Value != int64(42) {
			b.Fatalf("unexpected cross-turn promise value: %#v", res.Value)
		}
	}
}

// BenchmarkMigration_ConcurrentWindows measures concurrent per-worker window
// throughput under b.RunParallel. Each worker initializes its own Session and
// counter once before its pb.Next() loop (amortized over b.N iterations per
// worker, identical between pre-cutover Goja and post-cutover MoeJS runs).
func BenchmarkMigration_ConcurrentWindows(b *testing.B) {
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		s, err := mode.New(mode.Options{})
		if err != nil {
			b.Error(err)
			return
		}
		defer func() { _ = s.Close() }()

		if _, err := s.Submit(ctx, mode.Request{Code: `let counter = 0;`}); err != nil {
			b.Error(err)
			return
		}
		for pb.Next() {
			res, err := s.Submit(ctx, mode.Request{
				Code: `counter += 1; await Promise.resolve(counter).then(v => v * 2)`,
			})
			if err != nil {
				b.Error(err)
				return
			}
			if !res.HasResult {
				b.Error("missing result")
				return
			}
		}
	})
}

func TestMigrationMemoryProfile(t *testing.T) {
	const turns = 200
	ctx := context.Background()

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	s, err := mode.New(mode.Options{})
	if err != nil {
		t.Fatalf("mode.New: %v", err)
	}

	if _, err := s.Submit(ctx, mode.Request{Code: `const ring = []; let total = 0;`}); err != nil {
		_ = s.Close()
		t.Fatalf("init submit: %v", err)
	}

	for i := range turns {
		res, err := s.Submit(ctx, mode.Request{
			Code: `ring.push(JSON.parse(inputs.payload));
if (ring.length > 20) ring.shift();
total += await Promise.resolve(ring[ring.length - 1].seq);
total`,
			Inputs: map[string]any{
				"payload": fmt.Sprintf(`{"seq":%d,"tag":"turn-%d","items":[1,2,3,4,5]}`, i+1, i+1),
			},
		})
		if err != nil {
			_ = s.Close()
			t.Fatalf("turn %d failed: %v", i+1, err)
		}
		if res.Status != mode.StatusCompleted {
			_ = s.Close()
			t.Fatalf("turn %d status=%s", i+1, res.Status)
		}
	}

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(s)

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	runtime.GC()
	runtime.GC()
	var closed runtime.MemStats
	runtime.ReadMemStats(&closed)

	t.Logf("MIGRATION_MEM_PROFILE turns=%d before_heap_alloc=%d before_heap_inuse=%d after_heap_alloc=%d after_heap_inuse=%d delta_heap_alloc=%d delta_heap_inuse=%d closed_heap_alloc=%d closed_heap_inuse=%d total_alloc_delta=%d num_gc_delta=%d",
		turns,
		before.HeapAlloc,
		before.HeapInuse,
		after.HeapAlloc,
		after.HeapInuse,
		int64(after.HeapAlloc)-int64(before.HeapAlloc),
		int64(after.HeapInuse)-int64(before.HeapInuse),
		closed.HeapAlloc,
		closed.HeapInuse,
		after.TotalAlloc-before.TotalAlloc,
		after.NumGC-before.NumGC,
	)
}
