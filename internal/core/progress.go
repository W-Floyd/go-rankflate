package core

import (
	"sync"
	"sync/atomic"
)

// Phase is what a run is doing.
type Phase int32

const (
	PhaseIdle Phase = iota
	PhaseDetecting
	PhaseAnalyzing
	PhaseRebuilding
	PhaseDone
	PhaseFailed
)

func (p Phase) String() string {
	return [...]string{"idle", "detecting", "analyzing", "rebuilding", "done", "failed"}[p]
}

// Progress counts a run's work for callers to poll: pass one in
// Options.Progress and call Snapshot whenever, from any goroutine. Rankflate
// only updates it, never calls out, so a slow poller holds nothing up. Use
// a Progress for one run at a time.
type Progress struct {
	mu    sync.Mutex // Phase, Total and Done change together at the end
	phase Phase
	total int64
	done  int64

	decodedCompressed, decodedPlain atomic.Int64
	chunksDone, inFlight, waiting   atomic.Int64
	busy                            atomic.Int64
	side, stored                    atomic.Int64
	plainRead, sideRead             atomic.Int64
}

// ProgressSnapshot is a Progress at one moment.
type ProgressSnapshot struct {
	Phase Phase
	// Total is the work in bytes: analyzing, the compressed stream's size
	// (lowered to the stream's end when the run finishes, if bytes follow
	// the stream); rebuilding, the bytes to write.
	Total int64
	// Done is the bytes finished in order: analyzing, of the compressed
	// stream whose chunks' side information is written; rebuilding, the
	// bytes written. It only grows, and equals Total only once Phase is
	// PhaseDone.
	Done int64

	// Analysis: how far rapidgzip has decoded, in compressed bytes (to the
	// last block boundary it reported) and plain text written.
	DecodedCompressed, DecodedPlain int64
	// Chunks finished in order; in flight, queued for or held by a worker;
	// waiting, finished but behind a slower one; and workers busy.
	ChunksDone, ChunksInFlight, ChunksWaiting, BusyWorkers int64
	// Side information written, and plain text in stored blocks so far.
	SideBytes, StoredBytes int64
	// Rebuild: plain text and side information read.
	PlainRead, SideRead int64
}

// Snapshot returns the counts now. A nil Progress gives a zero snapshot.
func (p *Progress) Snapshot() ProgressSnapshot {
	if p == nil {
		return ProgressSnapshot{}
	}
	p.mu.Lock()
	s := ProgressSnapshot{Phase: p.phase, Total: p.total, Done: p.done}
	p.mu.Unlock()
	s.DecodedCompressed, s.DecodedPlain = p.decodedCompressed.Load(), p.decodedPlain.Load()
	s.ChunksDone, s.ChunksInFlight, s.ChunksWaiting = p.chunksDone.Load(), p.inFlight.Load(), p.waiting.Load()
	s.BusyWorkers = p.busy.Load()
	s.SideBytes, s.StoredBytes = p.side.Load(), p.stored.Load()
	s.PlainRead, s.SideRead = p.plainRead.Load(), p.sideRead.Load()
	return s
}

// The methods below are no-ops on a nil Progress.

func (p *Progress) start(ph Phase, total int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.phase, p.total, p.done = ph, total, 0
	p.mu.Unlock()
	for _, c := range []*atomic.Int64{&p.decodedCompressed, &p.decodedPlain, &p.chunksDone, &p.inFlight, &p.waiting, &p.busy, &p.side, &p.stored, &p.plainRead, &p.sideRead} {
		c.Store(0)
	}
}

// restart takes back the counts of chunks given out; Done and what is
// decoded, which only grow, stay.
func (p *Progress) restart() {
	for _, c := range []*atomic.Int64{&p.chunksDone, &p.inFlight, &p.waiting, &p.busy, &p.side, &p.stored} {
		c.Store(0)
	}
}

func (p *Progress) setPhase(ph Phase) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.phase = ph
	p.mu.Unlock()
}

// advance raises Done to n, kept below Total until finish.
func (p *Progress) advance(n int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if n > p.done && n < p.total {
		p.done = n
	}
	p.mu.Unlock()
}

// finish ends a run: on success Total and Done become total together with
// the phase; on failure Done stays.
func (p *Progress) finish(err error, total int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if err != nil {
		p.phase = PhaseFailed
	} else {
		p.phase, p.total, p.done = PhaseDone, total, total
	}
	p.mu.Unlock()
}

func (p *Progress) add(c *atomic.Int64, n int64) {
	if p != nil {
		c.Add(n)
	}
}

func (p *Progress) raise(c *atomic.Int64, n int64) {
	if p == nil {
		return
	}
	for {
		v := c.Load()
		if n <= v || c.CompareAndSwap(v, n) {
			return
		}
	}
}
