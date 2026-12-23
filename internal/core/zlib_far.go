package core

import (
	"encoding/binary"
	"sync"
)

// farChains let a long walk down a hash chain skip the entries that cannot
// better the match in hand. One longer than l bytes shares every run of
// farBytes within its first l+1 with the text at i, so it is on the chain
// of any of them, and the rarest is walked. What zlib would have found is
// kept exact by numbering the entries of each hash chain: how many entries
// zlib visits before a candidate is the difference of two numbers.
type farChains struct {
	seq   []uint16 // by position, its number on its hash chain
	count []uint32 // by hash, the entries numbered

	// The chains over farBytes bytes, as Finder's: links back by position,
	// and by hash the newest entry and how many there were.
	prev []uint16
	head []farHead
	undo []farUndo
}

type farHead struct {
	pos int32
	n   uint32
}

type farUndo struct {
	h    uint32
	prev uint16
	head int32
}

const (
	farBytes = 5
	farBits  = 15
	// farAfter is how many entries are walked the plain way first.
	farAfter = 16
	// farMinK is the least search depth the chains are made for, when walks
	// past farAfter visit farWorth entries a byte over farSpan bytes, or
	// farWorthK/K if more: they save less of a shallower walk. A lower
	// farWorthK is faster at K=128 on an M4, but slower on Broadwell.
	farMinK   = 64
	farWorth  = 6
	farWorthK = 3072
	farSpan   = 8 << 10
	// farLife is how many bytes they serve before they must prove worth it
	// again: linking them costs every position, and long walks come in bursts.
	farLife = 256 << 10
	// farTries is how many chains are compared by length, and farCheck how
	// often a walk that finds nothing looks whether k allows more.
	farTries = 16
	farCheck = 32
)

var farPool sync.Pool

func newFarChains(hashes int) *farChains {
	x, _ := farPool.Get().(*farChains)
	if x == nil {
		x = &farChains{seq: make([]uint16, WindowSize), prev: make([]uint16, WindowSize), head: make([]farHead, 1<<farBits)}
	}
	if len(x.count) != hashes {
		x.count = make([]uint32, hashes)
	}
	clear(x.count)
	x.undo = x.undo[:0]
	for i := range x.head {
		x.head[i] = farHead{pos: noPos}
	}
	return x
}

func farHash(buf []byte, i int) uint32 {
	b := buf[i : i+farBytes]
	v := uint64(binary.LittleEndian.Uint32(b)) | uint64(binary.LittleEndian.Uint32(b[farBytes-4:]))<<32
	return uint32(v * 0x9E3779B97F4A7C15 >> (64 - farBits))
}

// link numbers position i, just put on hash chain h, and puts it on its
// far chain.
func (x *farChains) link(buf []byte, i int, h uint32, logging bool) {
	x.count[h]++
	x.seq[i&Wmask] = uint16(x.count[h])
	if i+farBytes > len(buf) {
		return
	}
	fh := farHash(buf, i)
	e := &x.head[fh]
	if logging {
		x.undo = append(x.undo, farUndo{fh, x.prev[i&Wmask], e.pos})
	}
	d := i - int(e.pos)
	if d > WindowSize {
		d = 0
	}
	x.prev[i&Wmask] = uint16(d)
	e.pos = int32(i)
	e.n++
}

func (x *farChains) unlink() {
	for k := len(x.undo) - 1; k >= 0; k-- {
		u := x.undo[k]
		e := &x.head[u.h]
		x.prev[int(e.pos)&Wmask] = u.prev
		e.pos = u.head
		e.n--
	}
}

// longWalk counts n entries a search at i walked past the first farAfter,
// and makes the far chains, or keeps those expired, once such walks cost
// more than they would.
func (f *Finder) longWalk(i, n int) {
	if i-f.farSince > farSpan {
		f.farSince, f.farWork = i, 0
	}
	if f.farWork += n; f.farWork < f.farWorth*farSpan {
		return
	}
	if f.far != nil {
		f.farProbing, f.farUntil = false, i+farLife
		return
	}
	f.makeFar(i)
}

// expireFar has searches from i on walk plainly, to count what the far
// chains would save, and drops those no longer worth it.
func (f *Finder) expireFar(i int) {
	if f.farProbing && i-f.farSince <= farSpan {
		return
	}
	if f.farProbing {
		f.dropFar()
	} else {
		f.farProbing = true
	}
	f.farSince, f.farWork = i, 0
}

func (f *Finder) dropFar() {
	farPool.Put(f.far)
	f.far, f.noting, f.farProbing = nil, f.logging, false
}

// makeFar makes the far chains of the window before i, every position of
// it inserted.
func (f *Finder) makeFar(i int) {
	f.noting, f.farFresh, f.farUntil = true, f.logging, i+farLife
	f.far = newFarChains(len(f.Head))
	for j := max(0, i-WindowSize); j < i && j+f.hashLen <= len(f.Buf); j++ {
		f.far.link(f.Buf, j, f.Hash(j), false)
	}
}

// walkFar goes on from chain entry c as walkBest would for k entries more,
// a match of bestLen bytes at dist (0 if not found by this search) in hand;
// ok is false if the far chains are no shorter, or not in use.
func (f *Finder) walkFar(i, c, lo, k, bestLen, dist, max, nice int) (length, distance int, ok bool) {
	x, buf := f.far, f.Buf
	if x == nil || f.farProbing || bestLen+1 < farBytes || c+1 >= i {
		return 0, 0, false
	}
	if lo < 0 {
		lo = -1
	}
	ring := (*[WindowSize]uint16)(x.prev)
	// The chain walked is that of the bytes at i+j; p is its entry. The
	// one with the byte past the match is likeliest rare.
	j, p, n := 0, 0, ^uint32(0)
	last := min(bestLen+1-farBytes, i-c-1)
	for o := last; o >= 0 && o > last-farTries; o-- {
		e := x.head[farHash(buf, i+o)]
		if int(e.pos)-o <= lo {
			return bestLen, dist, true
		}
		if e.n < n {
			j, p, n = o, int(e.pos), e.n
		}
	}
	if 2*n > x.count[f.Hash(i)] {
		return 0, 0, false
	}
	for p-j > c {
		d := int(ring[p&Wmask])
		if d == 0 {
			return bestLen, dist, true
		}
		p -= d
	}
	start := x.seq[c&Wmask]
	first := binary.LittleEndian.Uint32(buf[i:])
	tail := binary.LittleEndian.Uint16(buf[i+bestLen-1:])
	for check := farCheck; p-j > lo; check-- {
		c := p - j
		if binary.LittleEndian.Uint16(buf[c+bestLen-1:]) == tail && binary.LittleEndian.Uint32(buf[c:]) == first {
			if l := 4 + MatchLen(buf, c+4, i+4, max-4); l > bestLen {
				if int(start-x.seq[c&Wmask]) >= k {
					break
				}
				was := bestLen
				bestLen, dist = l, i-c
				if l >= nice {
					break
				}
				tail = binary.LittleEndian.Uint16(buf[i+bestLen-1:])
				// The chains of the bytes newly matched go on from here.
				last := min(l-farBytes, i-c-1)
				for o := last; o > was+1-farBytes && o > last-farTries; o-- {
					if e := x.head[farHash(buf, i+o)]; e.n < n {
						j, p, n = o, c+o, e.n
					}
				}
			}
		} else if check <= 0 && binary.LittleEndian.Uint32(buf[c:]) == first {
			// On i's hash chain too: is it past what k allows?
			if int(start-x.seq[c&Wmask]) >= k {
				break
			}
			check = farCheck
		}
		d := int(ring[p&Wmask])
		if d == 0 {
			break
		}
		p -= d
	}
	return bestLen, dist, true
}
