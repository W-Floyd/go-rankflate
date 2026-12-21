package rankflate

import (
	"context"
	"runtime"
	"sync"
)

// A Pool runs the CPU-bound work of every analysis and rebuild given it:
// chunks, and Detect. At most its limit run at once, on goroutines it
// starts only while work waits, and at most its limit more wait queued, so
// the chunks held in memory are bounded by the pool, not by the number of
// calls times their Workers. Each call still runs at most its own Workers
// chunks at a time. Options.Pool nil means the package's default pool,
// GOMAXPROCS wide.
type Pool struct {
	mu      sync.Mutex
	limit   int
	running int // slots taken: goroutines running tasks and callers in do
	queue   []*poolTask
	space   chan struct{} // closed and replaced when the queue shrinks
	free    chan struct{} // closed and replaced when a slot frees
}

type poolTask struct {
	g  *poolGroup
	fn func()
}

// poolGroup is one call's share of a pool.
type poolGroup struct {
	p       *Pool
	max     int
	running int
}

var defaultPool = NewPool(0)

// NewPool returns a pool running at most n tasks at once; n <= 0 means
// GOMAXPROCS.
func NewPool(n int) *Pool {
	p := &Pool{space: make(chan struct{}), free: make(chan struct{})}
	p.SetLimit(n)
	return p
}

// DefaultPool is the pool calls without Options.Pool share.
func DefaultPool() *Pool { return defaultPool }

// SetLimit changes how many tasks run at once (n <= 0: GOMAXPROCS) and
// returns the previous limit. Tasks already running finish.
func (p *Pool) SetLimit(n int) (prev int) {
	if n <= 0 {
		n = runtime.GOMAXPROCS(0)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	prev, p.limit = p.limit, n
	p.spawn()
	p.wake(&p.free)
	return prev
}

func (p *Pool) wake(c *chan struct{}) {
	close(*c)
	*c = make(chan struct{})
}

// group returns a share of the pool running at most n tasks at once.
func (p *Pool) group(n int) *poolGroup { return &poolGroup{p: p, max: max(1, n)} }

// spawn starts goroutines while runnable tasks wait and the limit allows.
// mu is held.
func (p *Pool) spawn() {
	for p.running < p.limit && p.runnable() >= 0 {
		p.running++
		go p.run()
	}
}

// runnable is the first queued task whose group is under its share, or -1.
func (p *Pool) runnable() int {
	for i, t := range p.queue {
		if t.g.running < t.g.max {
			return i
		}
	}
	return -1
}

func (p *Pool) run() {
	p.mu.Lock()
	for {
		i := -1
		if p.running <= p.limit {
			i = p.runnable()
		}
		if i < 0 {
			break
		}
		t := p.queue[i]
		p.queue = append(p.queue[:i], p.queue[i+1:]...)
		t.g.running++
		p.wake(&p.space)
		p.mu.Unlock()
		t.fn()
		p.mu.Lock()
		t.g.running--
	}
	p.running--
	p.wake(&p.free)
	p.spawn()
	p.mu.Unlock()
}

// submit queues fn, waiting while the queue is full; false means ctx ended
// first and fn was not queued.
func (g *poolGroup) submit(ctx context.Context, fn func()) bool {
	p := g.p
	p.mu.Lock()
	for len(p.queue) >= p.limit {
		space := p.space
		p.mu.Unlock()
		select {
		case <-space:
		case <-ctx.Done():
			return false
		}
		p.mu.Lock()
	}
	p.queue = append(p.queue, &poolTask{g, fn})
	p.spawn()
	p.mu.Unlock()
	return true
}

// do runs fn on the calling goroutine once a slot is free; false means ctx
// ended first and fn did not run.
func (p *Pool) do(ctx context.Context, fn func()) bool {
	p.mu.Lock()
	for p.running >= p.limit {
		free := p.free
		p.mu.Unlock()
		select {
		case <-free:
		case <-ctx.Done():
			return false
		}
		p.mu.Lock()
	}
	p.running++
	p.mu.Unlock()
	fn()
	p.mu.Lock()
	p.running--
	p.wake(&p.free)
	p.spawn()
	p.mu.Unlock()
	return true
}
