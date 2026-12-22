package sevenzip

import (
	"encoding/binary"
	"math/bits"
	"slices"

	"github.com/W-Floyd/go-rankflate/internal/core"
)

// A pair is a match a search offers: its length in the low 9 bits, its
// distance's slot in the next 5, its distance less one above them.
type pair uint32

func (p pair) length() int { return int(p & 0x1ff) }
func (p pair) slot() int   { return int(p >> 9 & 31) }
func (p pair) dist() int   { return int(p>>14) + 1 }

func newPair(l, d int) pair { return pair(l | core.DistCode(d)<<9 | (d-1)<<14) }

const (
	numBuckets = 1 << 16
	// kidRing holds twice the window: a node's children are examined up to a
	// window after it, and lie up to a window before.
	kidRing = 1 << 16
	// linkRing keeps a section's links and the window's before it, so that
	// any position of the section can be searched again.
	linkRing = 1 << 17
	noPos    = -1 << 30
	// noKid past the position writing it reads as out of reach from every
	// later one that can reach the node.
	noKid = 1 << 15
)

var crcTable = func() (t [256]uint16) {
	for i := range t {
		c := uint32(i)
		for range 8 {
			c = c>>1 ^ 0xEDB88320&-(c&1)
		}
		t[i] = uint16(c)
	}
	return
}()

func bucket(b []byte) uint16 {
	_ = b[2]
	return (uint16(b[2]) | uint16(b[0])<<8) ^ crcTable[b[1]]
}

// A finder answers the encoder's searches over buf. Positions are inserted
// in order, up to hi.
type finder struct {
	buf        []byte
	greedy     bool
	fb, cycles int
	hi         int
	head       [numBuckets]int32

	// Optimal: a position's smaller and larger child at twice its index in
	// the ring, as positions modulo 1<<16.
	kids [2 * kidRing]uint16
	// ends[k] is where the pairs of position base+k-1 end in pairs, which
	// start where the previous position's end.
	base  int
	ends  []int32
	pairs []pair

	// Greedy: the distance to the bucket's previous position, 0 for none in
	// reach.
	links [linkRing]uint16
}

func (f *finder) reset(buf []byte, start int, greedy bool, fb, cycles int) {
	f.buf, f.greedy, f.fb, f.cycles = buf, greedy, fb, cycles
	for i := range f.head {
		f.head[i] = noPos
	}
	f.hi = start
	f.base, f.ends, f.pairs = start, append(f.ends[:0], 0), f.pairs[:0]
}

// ahead is how far past the position asked for the finder inserts.
const ahead = 1 << 10

// ensure inserts the positions up to i.
func (f *finder) ensure(i int) {
	if i >= f.hi {
		f.insert(min(i+ahead, len(f.buf)))
	}
}

// forget drops the pairs of the positions before i, inserting them first.
func (f *finder) forget(i int) {
	if f.greedy {
		f.link(i - 1)
		return
	}
	for f.hi < i {
		f.base, f.ends, f.pairs = f.hi, append(f.ends[:0], 0), f.pairs[:0]
		f.insert(min(f.hi+1<<14, i))
	}
	k := i - f.base
	if k <= 0 {
		return
	}
	from := f.ends[k]
	n := copy(f.pairs, f.pairs[from:])
	f.pairs = f.pairs[:n]
	n = copy(f.ends, f.ends[k:])
	f.ends = f.ends[:n]
	for j := range f.ends {
		f.ends[j] -= from
	}
	f.base = i
}

// at returns the pairs at position i, not before base. Greedy: only the
// last one, in one.
func (f *finder) at(i int, one *[1]pair) []pair {
	if f.greedy {
		f.link(i)
		p, _ := f.longest(i)
		if p == 0 {
			return nil
		}
		one[0] = p
		return one[:]
	}
	f.ensure(i)
	return f.offered(i)
}

// offered returns the pairs at i, already searched.
func (f *finder) offered(i int) []pair {
	k := i - f.base
	return f.pairs[f.ends[k]:f.ends[k+1]]
}

func (f *finder) extend(i, l, d int) int {
	return l + core.MatchLen(f.buf, i-d+l, i+l, min(core.MaxMatch, len(f.buf)-i)-l)
}

// insert inserts the positions from hi to to-1 into their buckets' trees,
// appending the pairs each walk finds.
func (f *finder) insert(to int) {
	const mask = 2*kidRing - 1
	buf, kids := f.buf, &f.kids
	pairs, ends := f.pairs, f.ends
	// buf[runEnd-runDist] is the first to differ from buf[runEnd], or not
	// yet compared, the bytes from the last long match on.
	runDist, runEnd := 0, 0
	i := f.hi
	for ; i < to && i+core.MinMatch <= len(buf); i++ {
		limit := min(f.fb, len(buf)-i)
		h := bucket(buf[i : i+3])
		i16 := uint16(i)
		// The slots the next node below i's string goes in, and the next
		// above, and the prefixes shared with the last ones.
		low, high := uint32(i16)*2, uint32(i16)*2+1
		lowLen, highLen := 0, 0
		c := i16
		if p := int(f.head[h]); i-p <= core.WindowSize {
			c = uint16(p)
		}
		f.head[h] = int32(i)
		if cap(pairs)-len(pairs) < core.MaxMatch {
			pairs = slices.Grow(pairs, max(1<<12, len(pairs)))
		}
		best, found := core.MinMatch-1, 0
		got := pairs[len(pairs):cap(pairs)]
		// The words compared may reach 7 bytes past the limit.
		wide := i+limit+8 <= len(buf)
		for n := f.cycles; ; n-- {
			d := int(i16 - c)
			if d-1 >= core.WindowSize || d == 0 || n == 0 {
				kids[low&mask], kids[high&mask] = i16+noKid, i16+noKid
				break
			}
			// Both children, before knowing which: the walk is one long
			// dependency.
			at := uint32(c) * 2
			kidLow, kidHigh := kids[at&mask], kids[(at+1)&mask]
			k := highLen - lowLen
			k = lowLen + k&(k>>63) // the lesser
			below := 0             // -1 if the candidate is below
			if wide {
				x, y := binary.LittleEndian.Uint64(buf[i-d+k:]), binary.LittleEndian.Uint64(buf[i+k:])
				if x == y {
					if k += 8; d == runDist {
						k = max(k, runEnd-i)
					}
					for k < limit {
						if x, y = binary.LittleEndian.Uint64(buf[i-d+k:]), binary.LittleEndian.Uint64(buf[i+k:]); x != y {
							break
						}
						k += 8
					}
				}
				if k < limit {
					z := uint(bits.TrailingZeros64(x^y)) &^ 7
					k += int(z >> 3)
					below = (int(byte(x>>(z&63))) - int(byte(y>>(z&63)))) >> 63
				}
				k = min(k, limit)
			} else {
				for k < limit && buf[i-d+k] == buf[i+k] {
					k++
				}
				if k < limit {
					below = (int(buf[i-d+k]) - int(buf[i+k])) >> 63
				}
			}
			// Selects, not branches: whether k is a new best, and which way
			// the walk goes, are coin tosses.
			if uint(found) < uint(len(got)) {
				got[found] = newPair(k, d)
			}
			better := (best - k) >> 63 // -1 if so
			found -= better
			best ^= (best ^ k) & better
			if k == limit {
				if qd := i16 - kidLow; qd > core.WindowSize || qd == 0 {
					kidLow = i16 + noKid
				}
				if qd := i16 - kidHigh; qd > core.WindowSize || qd == 0 {
					kidHigh = i16 + noKid
				}
				kids[low&mask], kids[high&mask] = kidLow, kidHigh
				break
			}
			m := uint32(below)
			next := at - m
			kids[(high^(high^low)&m)&mask] = c
			low ^= (low ^ next) & m
			high ^= (high ^ next) &^ m
			lowLen ^= (lowLen ^ k) & below
			highLen ^= (highLen ^ k) &^ below
			c = kidLow ^ (kidLow^kidHigh)&uint16(m)
		}
		if found > 0 && best == f.fb {
			last := &got[found-1]
			d := last.dist()
			k := best
			if d == runDist {
				k = max(k, runEnd-i)
			}
			if most := min(core.MaxMatch, len(buf)-i); k < most {
				k += core.MatchLen(buf, i-d+k, i+k, most-k)
			}
			runDist, runEnd = d, i+k
			*last = newPair(min(k, core.MaxMatch), d)
		}
		pairs = pairs[:len(pairs)+found]
		ends = append(ends, int32(len(pairs)))
	}
	for ; i < to; i++ {
		ends = append(ends, int32(len(pairs)))
	}
	f.hi, f.pairs, f.ends = to, pairs, ends
}

// link inserts the positions up to i into their buckets' chains.
func (f *finder) link(i int) {
	buf := f.buf
	for ; f.hi <= i; f.hi++ {
		j := f.hi
		d := 0
		if j+core.MinMatch <= len(buf) {
			h := bucket(buf[j : j+3])
			if d = j - int(f.head[h]); d > core.WindowSize {
				d = 0
			}
			f.head[h] = int32(j)
		}
		f.links[j&(linkRing-1)] = uint16(d)
	}
}

// longest is the greedy search at i, already linked: the last pair, or 0,
// and how many there are.
func (f *finder) longest(i int) (pair, int) {
	buf := f.buf
	limit := min(f.fb, len(buf)-i)
	if limit < core.MinMatch {
		return 0, 0
	}
	best, bestDist, found := core.MinMatch-1, 0, 0
	p := i
	for n := f.cycles; n > 0; n-- {
		d := int(f.links[p&(linkRing-1)])
		p -= d
		if d == 0 || i-p > core.WindowSize {
			break
		}
		if buf[p+best] != buf[i+best] {
			continue
		}
		if l := core.MatchLen(buf, p, i, limit); l > best {
			best, bestDist = l, i-p
			found++
			if l == limit {
				break
			}
		}
	}
	if found == 0 {
		return 0, 0
	}
	if best == f.fb {
		best = f.extend(i, best, bestDist)
	}
	return newPair(best, bestDist), found
}
