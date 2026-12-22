package libdeflate

import "github.com/W-Floyd/go-rankflate/internal/core"

// npMatch is a match found: struct lz_match.
type npMatch struct{ len, dist uint16 }

// npFinder is libdeflate's bt_matchfinder run over a chunk's text in order,
// its matches kept from the open block on. What it finds depends on the
// text alone, not on the parse.
type npFinder struct {
	buf         []byte
	depth, nice int
	h3, h4      []int32 // positions in buf plus tb.bias, h3 two ways
	child       []int32
	tb          *ldTables
	next        int // libdeflate's in_next
	eof         bool
	base        int // the position idx starts at
	idx         []npPos
	matches     []npMatch
	forgot      int // matches dropped, from before base
}

// npPos is a position searched: where its matches end in matches (plus
// forgot), and how far the search moved on from it, 0 for a position a
// very long match skipped.
type npPos struct {
	end  uint32
	step uint16
}

const (
	npHashOrder = 16
	npTables    = 3<<npHashOrder + 2*core.WindowSize
)

func newNPFinder(buf []byte, start, warm, depth, nice int) *npFinder {
	tb := getLDTables(npTables, len(buf))
	v := tb.v
	f := &npFinder{buf: buf, depth: depth, nice: nice, tb: tb, h3: v[:2<<npHashOrder], h4: v[2<<npHashOrder : 3<<npHashOrder], child: v[3<<npHashOrder:]}
	for i := max(0, start-core.WindowSize); i < warm; i++ {
		f.advance(i, min(nice, len(buf)-i), nice, false)
	}
	f.next, f.base = warm, warm
	return f
}

// advance is bt_matchfinder_advance_one_byte at i. Where the text is cut
// before the stream's end, a match reaching the cut ends the search: any
// longer is no use to a block ending there.
func (f *npFinder) advance(i, maxLen, nice int, record bool) {
	buf := f.buf
	if maxLen < core.MinMatch {
		return
	}
	bias := f.tb.bias
	var h3, h4 uint32
	var seq3 uint32
	if i+4 <= len(buf) {
		v := core.Le32(buf, i)
		seq3 = v & 0xffffff
		h4 = v * 0x1E35A7BD >> (32 - npHashOrder)
	} else {
		seq3 = uint32(buf[i]) | uint32(buf[i+1])<<8 | uint32(buf[i+2])<<16
	}
	h3 = seq3 * 0x1E35A7BD >> (32 - npHashOrder)
	if i == 0 {
		h3, h4 = 0, 0 // before libdeflate has hashed anything
	}
	cutoff := i - core.WindowSize
	way := f.h3[2*h3 : 2*h3+2]
	n1, n2 := int(way[0])-bias, int(way[1])-bias
	way[0], way[1] = int32(i+bias), way[0]
	if record && n1 > cutoff {
		if le24(buf, n1) == seq3 {
			f.matches = append(f.matches, npMatch{3, uint16(i - n1)})
		} else if n2 > cutoff && le24(buf, n2) == seq3 {
			f.matches = append(f.matches, npMatch{3, uint16(i - n2)})
		}
	}
	if maxLen < 4 {
		return
	}
	node := int(f.h4[h4]) - bias
	f.h4[h4] = int32(i + bias)
	child := f.child[:2*core.WindowSize]
	lt, gt := 2*(i&core.Wmask), 2*(i&core.Wmask)+1
	if node <= cutoff {
		child[lt], child[gt] = 0, 0
		return
	}
	bestLt, bestGt, l, best := 0, 0, 0, 3
	cur := buf[i : i+maxLen]
	for depth := f.depth; ; {
		m := buf[node : node+maxLen]
		c := 2 * (node & core.Wmask)
		if m[l] == cur[l] {
			l++
			l += core.MatchLen(buf, node+l, i+l, maxLen-l)
			if l > best {
				best = l
				if record {
					f.matches = append(f.matches, npMatch{uint16(l), uint16(i - node)})
				}
			}
			if l >= nice || l == maxLen {
				child[lt], child[gt] = child[c], child[c+1]
				return
			}
		}
		if m[l] < cur[l] {
			child[lt] = int32(node + bias)
			lt = c + 1
			node = int(child[lt]) - bias
			bestLt = l
			l = min(l, bestGt)
		} else {
			child[gt] = int32(node + bias)
			gt = c
			node = int(child[gt]) - bias
			bestGt = l
			l = min(l, bestLt)
		}
		if depth--; node <= cutoff || depth == 0 {
			child[lt], child[gt] = 0, 0
			return
		}
	}
}

func le24(b []byte, i int) uint32 {
	return uint32(b[i]) | uint32(b[i+1])<<8 | uint32(b[i+2])<<16
}

// step finds the matches at next and moves past it, and past the best if
// it is a nice one, whose positions get none.
func (f *npFinder) step() {
	i := f.next
	rem := len(f.buf) - i
	maxLen, nice := min(core.MaxMatch, rem), f.nice
	if f.eof {
		nice = min(nice, maxLen)
	}
	before := len(f.matches)
	if !f.eof || maxLen >= 5 {
		f.advance(i, maxLen, nice, true)
	}
	n := 1
	if len(f.matches) > before {
		if l := int(f.matches[len(f.matches)-1].len); l >= nice {
			n = l
		}
	}
	end := uint32(len(f.matches) + f.forgot)
	f.idx = append(f.idx, npPos{end, uint16(n)})
	for j := i + 1; j < i+n; j++ {
		if rem := len(f.buf) - j; !f.eof || rem >= 5 {
			f.advance(j, min(nice, rem), min(nice, rem), false)
		}
		f.idx = append(f.idx, npPos{end, 0})
	}
	f.next = i + n
}

// at returns the matches at i, by length, scanned already.
func (f *npFinder) at(i int) []npMatch {
	k := i - f.base
	from := uint32(f.forgot)
	if k > 0 {
		from = f.idx[k-1].end
	}
	return f.matches[int(from)-f.forgot : int(f.idx[k].end)-f.forgot]
}

// forget drops what was found before i.
func (f *npFinder) forget(i int) {
	k := min(i-f.base, len(f.idx))
	if k <= 0 {
		return
	}
	n := int(f.idx[k-1].end) - f.forgot
	f.matches = append(f.matches[:0], f.matches[n:]...)
	f.idx = append(f.idx[:0], f.idx[k:]...)
	f.forgot += n
	f.base += k
}
