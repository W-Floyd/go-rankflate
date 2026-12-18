package rankflate

import (
	"bytes"
	"encoding/binary"
	"math/bits"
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
	buf     []byte
	head    []int32
	prev    []int32
	maxDist int
	ng      bool // zlib-ng's hash
	hashLen int  // bytes hashed
	early   bool // zlib-ng's early exit
}

func newFinder(buf []byte, maxDist int, ng bool) *finder {
	bits, n := hashBits, 3
	if ng {
		bits, n = 16, 4
	}
	f := &finder{buf: buf, head: make([]int32, 1<<bits), prev: make([]int32, windowSize), maxDist: maxDist, ng: ng, hashLen: n}
	for i := range f.head {
		f.head[i] = -1
	}
	return f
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
	h := f.hash(i)
	f.prev[i&wmask] = f.head[h]
	f.head[h] = int32(i)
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
	lo := i - f.maxDist // exclusive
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
// is below i+max; bestLen < max <= len(buf)-i.
func walkBest(buf []byte, prev []int32, i, c, lo, k, bestLen, max, nice int) (int, int, int, int) {
	dist := 0
	for {
		if buf[c+bestLen] == buf[i+bestLen] && buf[c+bestLen-1] == buf[i+bestLen-1] &&
			buf[c] == buf[i] && buf[c+1] == buf[i+1] && buf[c+2] == buf[i+2] {
			if l := 3 + matchLen(buf, c+3, i+3, max-3); l > bestLen {
				bestLen, dist = l, i-c
				if l >= nice {
					return bestLen, dist, c, walkNice
				}
			}
		}
		c = int(prev[c&wmask])
		if c <= lo || c < 0 {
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
	lo := i - f.maxDist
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
		c = int(f.prev[c&wmask])
		if c <= lo || c < 0 {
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
		c = int(f.prev[c&wmask])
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
