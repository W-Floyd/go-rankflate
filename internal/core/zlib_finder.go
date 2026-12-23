package core

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"sync"
)

const (
	WindowSize = 32768
	Wmask      = WindowSize - 1
	hashBits   = 15
	MinMatch   = 3
	MaxMatch   = 258
)

// finder holds hash chains over 3-byte prefixes of buf, the window then the
// chunk's plain text. Positions are indices into buf; a chain links each
// inserted position to the previous one with the same hash, newest first.
// The hash is zlib's (15 bits over 3 bytes, shift 5) or zlib-ng's (16 bits
// over 4 bytes), so a chain holds the same positions, collisions included,
// as theirs.
type Finder struct {
	Buf  []byte
	Head []int32
	// prev holds, as zlib's does, each position's link in a ring of the
	// window: here as the distance back, 0 for none or past the window,
	// which halves its cache footprint.
	prev    []uint16
	maxDist int
	ng      bool // zlib-ng's hash
	hashLen int  // bytes hashed
	early   bool // zlib-ng's early exit
	// logging records writes in undo, for a dry run.
	logging bool
	noting  bool // logging, or far is set
	undo    []finderUndo
	// skipZero: buf[0] is never a candidate, as zlib's window index 0
	// (its "no entry"), the stream's first byte, is not. Model 0 predates
	// it.
	SkipZero bool
	// far serves the long walks, made once their entries, farWork, add up to
	// farWorth a byte; 0 if it cannot, or searches are shallow.
	far      *farChains
	farWorth int
	farWork  int
	farSince int  // where counting farWork began
	farFresh bool // made during the dry run, which cannot undo them
	// From farUntil on, far is unused while farProbing, and dropped unless
	// it proves worth keeping.
	farUntil   int
	farProbing bool
}

// lo is the farthest candidate at i, exclusive.
func (f *Finder) Lo(i int) int {
	if f.SkipZero {
		return max(i-f.maxDist, 0)
	}
	return i - f.maxDist
}

// finderPools reuse the tables, one pool per hash; prev needs no clearing,
// since only inserted positions' links are read.
var finderPools [2]sync.Pool

func NewFinder(buf []byte, maxDist int, ng bool) *Finder {
	f, _ := finderPools[B2i(ng)].Get().(*Finder)
	if f == nil {
		bits := hashBits
		if ng {
			bits = 16
		}
		f = &Finder{Head: make([]int32, 1<<bits), prev: make([]uint16, WindowSize)}
	}
	f.Buf, f.maxDist, f.ng, f.hashLen, f.early, f.SkipZero = buf, maxDist, ng, 3, false, false
	f.farWorth, f.farWork, f.farSince, f.farFresh = 0, 0, 0, false
	f.farUntil, f.farProbing = 0, false
	f.noting = false
	if ng {
		f.hashLen = 4
	}
	for i := range f.Head {
		f.Head[i] = noPos
	}
	return f
}

// noPos marks an empty chain: negative, and farther back than any window.
const noPos = -1 << 30

// release returns the finder's tables for reuse.
func (f *Finder) release() {
	f.Buf = nil
	if f.far != nil {
		farPool.Put(f.far)
		f.far = nil
	}
	finderPools[B2i(f.ng)].Put(f)
}

func (f *Finder) Hash(i int) uint32 {
	if f.ng {
		return binary.LittleEndian.Uint32(f.Buf[i:]) * 2654435761 >> 16
	}
	b := f.Buf[i : i+3]
	return (uint32(b[0])<<10 ^ uint32(b[1])<<5 ^ uint32(b[2])) & (1<<hashBits - 1)
}

// insert adds position i, if the bytes hashed start there.
func (f *Finder) Insert(i int) {
	if i+f.hashLen > len(f.Buf) {
		return
	}
	h := f.Hash(i)
	if f.noting {
		f.note(i, h)
	}
	f.link(i, h)
}

// link puts i on chain h, after note if noting is set.
func (f *Finder) link(i int, h uint32) {
	d := i - int(f.Head[h])
	if d > WindowSize {
		d = 0
	}
	f.prev[i&Wmask] = uint16(d)
	f.Head[h] = int32(i)
}

// note logs what linking i overwrites, and links it on the far chains.
func (f *Finder) note(i int, h uint32) {
	if f.logging {
		u := finderUndo{h: h, head: f.Head[h], prev: f.prev[i&Wmask]}
		if f.far != nil {
			u.seq = f.far.seq[i&Wmask]
		}
		f.undo = append(f.undo, u)
	}
	if f.far != nil {
		f.far.link(f.Buf, i, h, f.logging)
	}
}

// finderUndo is a link's previous values: head[h], and the ring slot of
// the position head held, which the link overwrote.
type finderUndo struct {
	h    uint32
	head int32
	prev uint16
	seq  uint16 // farChains'
}

// mark starts logging the tables' writes; done stops, undoing them unless keep.
func (f *Finder) mark() {
	f.farFresh = false
	f.logging, f.noting, f.undo = true, true, f.undo[:0]
	if f.far != nil {
		f.far.undo = f.far.undo[:0]
	}
}

func (f *Finder) done(keep bool) {
	f.logging, f.noting = false, f.far != nil
	if keep {
		return
	}
	if f.far != nil && f.farFresh {
		f.dropFar()
	}
	for k := len(f.undo) - 1; k >= 0; k-- {
		u := f.undo[k]
		i := int(f.Head[u.h]) // the position this link inserted
		f.prev[i&Wmask] = u.prev
		f.Head[u.h] = u.head
		if f.far != nil {
			f.far.seq[i&Wmask] = u.seq
			f.far.count[u.h]--
		}
	}
	if f.far != nil {
		f.far.unlink()
	}
}

// insertRun inserts positions a to b-1, rolling zlib's hash along.
func (f *Finder) insertRun(a, b int) {
	b = min(b, len(f.Buf)-f.hashLen+1)
	if a >= b {
		return
	}
	noting := f.noting
	if f.ng {
		for j := a; j < b; j++ {
			h := f.Hash(j)
			if noting {
				f.note(j, h)
			}
			f.link(j, h)
		}
		return
	}
	h := f.Hash(a)
	buf := f.Buf
	for j := a; ; {
		if noting {
			f.note(j, h)
		}
		f.link(j, h)
		if j++; j >= b {
			return
		}
		h = (h<<5 ^ uint32(buf[j+2])) & (1<<hashBits - 1)
	}
}

// next is the entry after c on its chain, or -1.
func (f *Finder) Next(c int) int {
	d := int(f.prev[c&Wmask])
	if d == 0 {
		return -1
	}
	return c - d
}

// matchLen returns how many bytes, up to max, buf[a:] and buf[b:] share.
func (f *Finder) matchLen(a, b, max int) int { return MatchLen(f.Buf, a, b, max) }

func MatchLen(buf []byte, a, b, max int) int {
	n := 0
	for n+8 <= max {
		x := binary.LittleEndian.Uint64(buf[a+n:]) ^ binary.LittleEndian.Uint64(buf[b+n:])
		if x != 0 {
			return n + bits.TrailingZeros64(x)>>3
		}
		n += 8
	}
	for n < max && buf[a+n] == buf[b+n] {
		n++
	}
	return n
}

func (f *Finder) MaxLen(i int) int { return min(MaxMatch, len(f.Buf)-i) }

// best returns the longest match at i longer than from among the first k
// entries of its chain, the nearest of equals, stopping at one of nice
// bytes or more, as zlib's longest_match: the nearest entry may be maxDist back, the others
// less. exhausted reports that no chain entry in deflate's reach, 32 KiB,
// went unvisited.
func (f *Finder) best(i, k, nice, from int) (length, dist int, exhausted bool) {
	max := f.MaxLen(i)
	if max < f.hashLen || from >= max {
		return 0, 0, max < MinMatch
	}
	nice = min(nice, max)
	buf := f.Buf
	c := int(f.Head[f.Hash(i)])
	if c < 0 || i-c > f.maxDist {
		return 0, 0, c < 0 || i-c > WindowSize
	}
	if f.SkipZero && c == 0 {
		return 0, 0, false
	}
	lo := f.Lo(i)
	bestLen := MinMatch - 1
	if from > bestLen {
		bestLen = from
	}
	if f.early {
		return f.bestEarly(i, k, nice, bestLen, c)
	}
	first := k
	if f.farWorth > 0 {
		first = min(k, farAfter)
	}
	bestLen, dist, c, _, st := walkBest(buf, f.prev, i, c, lo, first, bestLen, max, nice)
	if st == walkK && k > first {
		if f.far != nil && i >= f.farUntil {
			f.expireFar(i)
		}
		if l, d, ok := f.walkFar(i, c, lo, k-first, bestLen, dist, max, nice); ok {
			return f.result(l, d, false)
		}
		had, left := dist, 0
		if bestLen, dist, c, left, st = walkBest(buf, f.prev, i, c, lo, k-first, bestLen, max, nice); dist == 0 {
			dist = had
		}
		if f.far == nil || f.farProbing {
			f.longWalk(i, k-first-left)
		}
	}
	switch st {
	case walkNice:
		return bestLen, dist, false
	case walkK:
		return f.result(bestLen, dist, false)
	}
	// Exhausted only if nothing in deflate's reach was left unvisited.
	return f.result(bestLen, dist, c < 0 || i-c > WindowSize)
}

// walkBest's outcomes.
const (
	walkNice = iota // a match of nice bytes
	walkK           // k entries visited
	walkEnd         // the chain left reach (lo, exclusive) or ended
)

// walkBest is zlib's longest_match loop from chain entry c: the longest
// match at i longer than bestLen, up to max bytes, the entry it would visit
// next, and what is left of k. Every position it reads
// is below i+max; bestLen < max <= len(buf)-i. Its entries are newer than
// i-windowSize, so no link it reads was overwritten by i's.
func walkBest(buf []byte, prev []uint16, i, c, lo, k, bestLen, max, nice int) (length, distance, next, left, how int) {
	dist := 0
	ring := (*[WindowSize]uint16)(prev)
	// A longer match shares the 4 bytes ending just past bestLen, or the
	// first 3 if there are no 4: one load and branch reject most entries.
	// Entries sit below i, so c+4 <= i+3 <= len.
	var tail uint32
	off, mask := 0, uint32(0xffffff)
	if bestLen > 2 {
		off, mask = bestLen-3, 0xffffffff
		tail = binary.LittleEndian.Uint32(buf[i+off:])
	} else {
		tail = uint32(buf[i]) | uint32(buf[i+1])<<8 | uint32(buf[i+2])<<16
	}
	for {
		if binary.LittleEndian.Uint32(buf[c+off:])&mask == tail {
			if l := MatchLen(buf, c, i, max); l > bestLen {
				bestLen, dist = l, i-c
				if l >= nice {
					return bestLen, dist, c, k, walkNice
				}
				off, mask = l-3, 0xffffffff
				tail = binary.LittleEndian.Uint32(buf[i+off:])
			}
		}
		d := int(ring[c&Wmask])
		if d == 0 {
			return bestLen, dist, -1, k, walkEnd
		}
		if c -= d; c <= lo {
			return bestLen, dist, c, k, walkEnd
		}
		k--
		if k == 0 {
			return bestLen, dist, c, 0, walkK
		}
	}
}

// bestEarly is zlib-ng's longest_match below level 5: a candidate passing
// its prefilter (two, four or eight bytes at the start and at the end of
// the best length so far) but not longer ends the search.
func (f *Finder) bestEarly(i, k, nice, bestLen, c int) (int, int, bool) {
	buf := f.Buf
	max := f.MaxLen(i)
	lo := f.Lo(i)
	dist := 0
	for {
		w := 2
		if bestLen >= 8 {
			w = 8
		} else if bestLen >= 4 {
			w = 4
		}
		off := bestLen + 1 - w
		if bytes.Equal(buf[c+off:c+off+w], buf[i+off:i+off+w]) && bytes.Equal(buf[c:c+w], buf[i:i+w]) {
			l := min(max, 2+f.matchLen(c+2, i+2, max-2))
			if l <= bestLen {
				return f.result(bestLen, dist, false)
			}
			bestLen, dist = l, i-c
			if l >= nice || l >= max {
				return bestLen, dist, false
			}
		}
		if c = f.Next(c); c <= lo || c < 0 {
			break
		}
		k--
		if k == 0 {
			return f.result(bestLen, dist, false)
		}
	}
	return f.result(bestLen, dist, c < 0 || i-c > WindowSize)
}

func (f *Finder) result(bestLen, dist int, exhausted bool) (int, int, bool) {
	if dist == 0 {
		return 0, 0, exhausted
	}
	return bestLen, dist, exhausted
}

const (
	maxHops  = 255  // qualifying candidates counted before the escape
	maxSteps = 4096 // chain entries walked for one distance
)

// walk visits, nearest first, the candidates at i matching at least length
// bytes, skipping distance skip, until fn returns true. It gives up after
// maxHops candidates or maxSteps chain entries.
func (f *Finder) walk(i, length, skip int, fn func(h, dist int) bool) {
	buf := f.Buf
	if i+f.hashLen > len(buf) {
		return
	}
	lo := i - f.maxDist
	c := int(f.Head[f.Hash(i)])
	last := length - 1
	h := 0
	for steps := 0; c >= 0 && c >= lo && steps < maxSteps; steps++ {
		if buf[c+last] == buf[i+last] && i-c != skip && f.matchLen(c, i, length) == length {
			if fn(h, i-c) {
				return
			}
			h++
			if h >= maxHops {
				return
			}
		}
		if c+WindowSize == i && i+f.hashLen <= len(buf) {
			// i, inserted before the walk, took c's slot in the ring: as
			// zlib's prev would, the walk follows i's link.
			c = f.Next(i)
		} else {
			c = f.Next(c)
		}
	}
}

// hops returns dist's index among the candidates walk visits, or false.
func (f *Finder) Hops(i, length, skip, dist int) (int, bool) {
	found := -1
	f.walk(i, length, skip, func(h, d int) bool {
		if d == dist {
			found = h
			return true
		}
		return false
	})
	return found, found >= 0
}

// nth returns the distance of the candidate walk visits h-th, or false.
func (f *Finder) Nth(i, length, skip, h int) (int, bool) {
	dist := 0
	f.walk(i, length, skip, func(j, d int) bool {
		if j == h {
			dist = d
			return true
		}
		return false
	})
	return dist, dist > 0
}

func Le32(b []byte, i int) uint32 { return binary.LittleEndian.Uint32(b[i:]) }

func Le64(b []byte, i int) uint64 { return binary.LittleEndian.Uint64(b[i:]) }
