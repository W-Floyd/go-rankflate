package rankflate

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"sync"
)

const (
	windowSize = 32768
	wmask      = windowSize - 1
	hashBits   = 15
	minMatch   = 3
	maxMatch   = 258
)

// finder holds hash chains over 3-byte prefixes of buf, the window then the
// chunk's plain text. Positions are indices into buf; a chain links each
// inserted position to the previous one with the same hash, newest first.
// The hash is zlib's (15 bits over 3 bytes, shift 5) or zlib-ng's (16 bits
// over 4 bytes), so a chain holds the same positions, collisions included,
// as theirs.
type finder struct {
	buf  []byte
	head []int32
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
	undo    []finderUndo
	// skipZero: buf[0] is never a candidate, as zlib's window index 0
	// (its "no entry"), the stream's first byte, is not. Model 0 predates
	// it.
	skipZero bool
}

// lo is the farthest candidate at i, exclusive.
func (f *finder) lo(i int) int {
	if f.skipZero {
		return max(i-f.maxDist, 0)
	}
	return i - f.maxDist
}

// finderPools reuse the tables, one pool per hash; prev needs no clearing,
// since only inserted positions' links are read.
var finderPools [2]sync.Pool

func newFinder(buf []byte, maxDist int, ng bool) *finder {
	f, _ := finderPools[b2i(ng)].Get().(*finder)
	if f == nil {
		bits := hashBits
		if ng {
			bits = 16
		}
		f = &finder{head: make([]int32, 1<<bits), prev: make([]uint16, windowSize)}
	}
	f.buf, f.maxDist, f.ng, f.hashLen, f.early, f.skipZero = buf, maxDist, ng, 3, false, false
	if ng {
		f.hashLen = 4
	}
	for i := range f.head {
		f.head[i] = noPos
	}
	return f
}

// noPos marks an empty chain: negative, and farther back than any window.
const noPos = -1 << 30

// release returns the finder's tables for reuse.
func (f *finder) release() {
	f.buf = nil
	finderPools[b2i(f.ng)].Put(f)
}

func (f *finder) hash(i int) uint32 {
	if f.ng {
		return binary.LittleEndian.Uint32(f.buf[i:]) * 2654435761 >> 16
	}
	b := f.buf[i : i+3]
	return (uint32(b[0])<<10 ^ uint32(b[1])<<5 ^ uint32(b[2])) & (1<<hashBits - 1)
}

// insert adds position i, if the bytes hashed start there.
func (f *finder) insert(i int) {
	if i+f.hashLen > len(f.buf) {
		return
	}
	f.link(i, f.hash(i))
}

func (f *finder) link(i int, h uint32) {
	d := i - int(f.head[h])
	if d > windowSize {
		d = 0
	}
	if f.logging {
		f.undo = append(f.undo, finderUndo{h, f.head[h], f.prev[i&wmask]})
	}
	f.prev[i&wmask] = uint16(d)
	f.head[h] = int32(i)
}

// finderUndo is a link's previous values: head[h], and the ring slot of
// the position head held, which the link overwrote.
type finderUndo struct {
	h    uint32
	head int32
	prev uint16
}

// mark starts logging the tables' writes; done stops, undoing them unless
// keep.
func (f *finder) mark() { f.logging, f.undo = true, f.undo[:0] }

func (f *finder) done(keep bool) {
	f.logging = false
	if keep {
		return
	}
	for k := len(f.undo) - 1; k >= 0; k-- {
		u := f.undo[k]
		i := int(f.head[u.h]) // the position this link inserted
		f.prev[i&wmask] = u.prev
		f.head[u.h] = u.head
	}
}

// insertRun inserts positions a to b-1, rolling zlib's hash along.
func (f *finder) insertRun(a, b int) {
	b = min(b, len(f.buf)-f.hashLen+1)
	if a >= b {
		return
	}
	if f.ng {
		for j := a; j < b; j++ {
			f.link(j, f.hash(j))
		}
		return
	}
	h := f.hash(a)
	buf := f.buf
	for j := a; ; {
		f.link(j, h)
		if j++; j >= b {
			return
		}
		h = (h<<5 ^ uint32(buf[j+2])) & (1<<hashBits - 1)
	}
}

// next is the entry after c on its chain, or -1.
func (f *finder) next(c int) int {
	d := int(f.prev[c&wmask])
	if d == 0 {
		return -1
	}
	return c - d
}

// matchLen returns how many bytes, up to max, buf[a:] and buf[b:] share.
func (f *finder) matchLen(a, b, max int) int { return matchLen(f.buf, a, b, max) }

func matchLen(buf []byte, a, b, max int) int {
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

func (f *finder) maxLen(i int) int { return min(maxMatch, len(f.buf)-i) }

// best returns the longest match at i longer than from among the first k
// entries of its chain, the nearest of equals, stopping at one of nice
// bytes or more, as zlib's longest_match: the nearest entry may be maxDist back, the others
// less. exhausted reports that no chain entry in deflate's reach, 32 KiB,
// went unvisited.
func (f *finder) best(i, k, nice, from int) (length, dist int, exhausted bool) {
	max := f.maxLen(i)
	if max < f.hashLen || from >= max {
		return 0, 0, max < minMatch
	}
	nice = min(nice, max)
	buf := f.buf
	c := int(f.head[f.hash(i)])
	if c < 0 || i-c > f.maxDist {
		return 0, 0, c < 0 || i-c > windowSize
	}
	if f.skipZero && c == 0 {
		return 0, 0, false
	}
	lo := f.lo(i)
	bestLen := minMatch - 1
	if from > bestLen {
		bestLen = from
	}
	if f.early {
		return f.bestEarly(i, k, nice, bestLen, c)
	}
	bestLen, dist, c, st := walkBest(buf, f.prev, i, c, lo, k, bestLen, max, nice)
	switch st {
	case walkNice:
		return bestLen, dist, false
	case walkK:
		return f.result(bestLen, dist, false)
	}
	// Exhausted only if nothing in deflate's reach was left unvisited.
	return f.result(bestLen, dist, c < 0 || i-c > windowSize)
}

// walkBest's outcomes.
const (
	walkNice = iota // a match of nice bytes
	walkK           // k entries visited
	walkEnd         // the chain left reach (lo, exclusive) or ended
)

// walkBest is zlib's longest_match loop from chain entry c: the longest
// match at i longer than bestLen, up to max bytes. Every position it reads
// is below i+max; bestLen < max <= len(buf)-i. Its entries are newer than
// i-windowSize, so no link it reads was overwritten by i's.
func walkBest(buf []byte, prev []uint16, i, c, lo, k, bestLen, max, nice int) (int, int, int, int) {
	dist := 0
	ring := (*[windowSize]uint16)(prev)
	// The 2 bytes ending at bestLen first, which reject most entries, then
	// the first 3 in one load: entries sit below i, so c+4 <= i+3 <= len.
	first := uint32(buf[i]) | uint32(buf[i+1])<<8 | uint32(buf[i+2])<<16
	tail := binary.LittleEndian.Uint16(buf[i+bestLen-1:])
	for {
		if binary.LittleEndian.Uint16(buf[c+bestLen-1:]) == tail && binary.LittleEndian.Uint32(buf[c:])&0xffffff == first {
			if l := 3 + matchLen(buf, c+3, i+3, max-3); l > bestLen {
				bestLen, dist = l, i-c
				if l >= nice {
					return bestLen, dist, c, walkNice
				}
				tail = binary.LittleEndian.Uint16(buf[i+bestLen-1:])
			}
		}
		d := int(ring[c&wmask])
		if d == 0 {
			return bestLen, dist, -1, walkEnd
		}
		if c -= d; c <= lo {
			return bestLen, dist, c, walkEnd
		}
		k--
		if k == 0 {
			return bestLen, dist, c, walkK
		}
	}
}

// bestEarly is zlib-ng's longest_match below level 5: a candidate passing
// its prefilter (two, four or eight bytes at the start and at the end of
// the best length so far) but not longer ends the search.
func (f *finder) bestEarly(i, k, nice, bestLen, c int) (int, int, bool) {
	buf := f.buf
	max := f.maxLen(i)
	lo := f.lo(i)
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
		if c = f.next(c); c <= lo || c < 0 {
			break
		}
		k--
		if k == 0 {
			return f.result(bestLen, dist, false)
		}
	}
	return f.result(bestLen, dist, c < 0 || i-c > windowSize)
}

func (f *finder) result(bestLen, dist int, exhausted bool) (int, int, bool) {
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
func (f *finder) walk(i, length, skip int, fn func(h, dist int) bool) {
	buf := f.buf
	if i+f.hashLen > len(buf) {
		return
	}
	lo := i - f.maxDist
	c := int(f.head[f.hash(i)])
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
		if c+windowSize == i && i+f.hashLen <= len(buf) {
			// i, inserted before the walk, took c's slot in the ring: as
			// zlib's prev would, the walk follows i's link.
			c = f.next(i)
		} else {
			c = f.next(c)
		}
	}
}

// hops returns dist's index among the candidates walk visits, or false.
func (f *finder) hops(i, length, skip, dist int) (int, bool) {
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
func (f *finder) nth(i, length, skip, h int) (int, bool) {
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

// bestSlow is zlib-ng's longest_match_slow (after fast_zlib), which it
// uses above a max_chain of 1024: the longest match at i longer than from
// (or 2), the first found of equals, k chain entries at most. It walks the
// chain of whichever position inside the match so far has the farthest
// head, the candidates being that chain's entries less the offset.
func (f *finder) bestSlow(i, k, nice, from int) (int, int) {
	buf := f.buf
	maxL := f.maxLen(i)
	if maxL < minMatch {
		return 0, 0
	}
	nice = min(nice, maxL)
	hi := f.hash(i)
	// head is zlib-ng's, which holds i: it inserts before searching.
	head := func(p int) int {
		if h := f.hash(p); h != hi {
			return int(f.head[h])
		}
		return i
	}
	c := int(f.head[hi])
	limitBase := max(f.lo(i), -1)
	if c < 0 || c <= limitBase {
		return 0, 0
	}
	best, dist := max(from, minMatch-1), 0
	off, limit := 0, limitBase
	if best >= minMatch {
		// Continuing a lazy search: the farthest chain among the match's
		// positions not yet inserted, i+1 on.
		for j := 3; j <= best && i+j < len(buf); j++ {
			if p := head(i + j - 2); p < c {
				off, c = j-2, p
			}
		}
		limit = limitBase + off
		if c <= limit {
			return 0, 0
		}
	}
	for c < i {
		m := c - off
		if l := matchLen(buf, m, i, maxL); l > best {
			best, dist = l, i-m
			if best >= nice {
				return best, dist
			}
			if l > minMatch && m+l < i {
				// Re-root at the farthest chain among the match's positions,
				// or that of its last 3 bytes and the next.
				c, off = m, 0
				next := c
				for j := 0; j <= l-minMatch; j++ {
					if p := f.next(c + j); p < next {
						if p <= limitBase+j {
							return best, dist
						}
						next, off = p, j
					}
				}
				c = next
				if p := head(i + l - 4); p < c {
					off = l - 4
					if p <= limitBase+off {
						return best, dist
					}
					c = p
				}
				limit = limitBase + off
				continue
			}
		}
		if k--; k == 0 {
			break
		}
		if c = f.next(c); c <= limit {
			break
		}
	}
	if dist == 0 {
		return 0, 0
	}
	return best, dist
}
