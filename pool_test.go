package rankflate

import (
	"bytes"
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/W-Floyd/go-rankflate/internal/core"
)

// TestPoolBounds runs many analyses and rebuilds of small streams at once
// on one pool: no more of their tasks run at once than its limit, and the
// goroutines they start stay near one per call, whatever Workers asks.
func TestPoolBounds(t *testing.T) {
	text := testText(t, 64<<10)
	comp := flateAt(t, text, 6)
	const calls, limit = 64, 3
	pool := NewPool(limit)
	var peak, cur atomic.Int64
	busy := func() func() {
		if n := cur.Add(1); n > peak.Load() {
			peak.Store(n)
		}
		return func() { cur.Add(-1) }
	}
	core.TestParseHook = func(int, *core.Parsed) { defer busy()(); time.Sleep(time.Millisecond) }
	defer func() { core.TestParseHook = func(int, *core.Parsed) {} }()
	base := runtime.NumGoroutine()
	var maxG atomic.Int64
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if g := int64(runtime.NumGoroutine()); g > maxG.Load() {
				maxG.Store(g)
			}
			time.Sleep(50 * time.Microsecond)
		}
	}()
	var wg sync.WaitGroup
	for range calls {
		wg.Go(func() {
			var plain, side, out bytes.Buffer
			o := &Options{Pool: pool, Workers: 16, ChunkSize: 8 << 10}
			res, err := AnalyzeStream(context.Background(), bytes.NewReader(comp), int64(len(comp)), &plain, &side, o)
			if err != nil {
				t.Error(err)
				return
			}
			x := res.Index
			if err := RebuildStream(context.Background(), &x, &plain, &side, &out, o); err != nil || !bytes.Equal(out.Bytes(), comp) {
				t.Errorf("rebuild: %v", err)
			}
		})
	}
	wg.Wait()
	close(stop)
	if p := peak.Load(); p > limit {
		t.Errorf("%d chunks analyzed at once on a pool of %d", p, limit)
	}
	// The callers, a collector each, the pool's and rapidgzip's pool's.
	if g, bound := maxG.Load()-int64(base), int64(2*calls+limit+runtime.GOMAXPROCS(0)); g > bound {
		t.Errorf("%d goroutines for %d calls, want at most %d", g, calls, bound)
	}
	t.Logf("peak %d tasks, %d goroutines over %d at rest, %d calls", peak.Load(), maxG.Load()-int64(base), base, calls)
}
