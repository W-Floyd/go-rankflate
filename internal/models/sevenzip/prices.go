package sevenzip

import (
	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

const (
	numLit  = 288
	numDist = 32
)

// codeLens are a block's code lengths, 0 for none.
type codeLens struct {
	lit  [numLit]uint8
	dist [numDist]uint8
}

var startLens, fixedLens = func() (s, f codeLens) {
	for i := range s.lit {
		s.lit[i], f.lit[i] = 5, 8
		if i < 256 {
			s.lit[i] = 8
		}
		if i >= 144 && i < 256 {
			f.lit[i] = 9
		} else if i >= 256 && i < 280 {
			f.lit[i] = 7
		}
	}
	for i := range s.dist {
		s.dist[i], f.dist[i] = 5, 5
	}
	return
}()

// counts are a parse's symbols.
type counts struct {
	lit    [numLit]uint32
	dist   [numDist]uint32
	tokens int
}

func (n *counts) add(t gzip.Token) {
	n.tokens++
	if t.IsLiteral() {
		n.lit[t.Literal()]++
		return
	}
	l, d := t.Match()
	n.lit[257+int(core.LengthCode[l-core.MinMatch])]++
	n.dist[core.DistCode(d)]++
}

func count(toks []gzip.Token) *counts {
	n := new(counts)
	for _, t := range toks {
		n.add(t)
	}
	return n
}

// lens builds the code of the counts.
func (n *counts) lens(out *codeLens) {
	limit := 9
	switch {
	case n.tokens > 18000:
		limit = 12
	case n.tokens > 7000:
		limit = 11
	case n.tokens > 2000:
		limit = 10
	}
	n.build(limit, limit, out)
}

func (n *counts) build(litLimit, distLimit int, out *codeLens) {
	n.lit[256] = 1
	var a [numLit]uint32
	core.HuffmanLengths(n.lit[:], litLimit, out.lit[:], a[:])
	core.HuffmanLengths(n.dist[:], distLimit, out.dist[:], a[:])
}

// costShift: a node's cost lies above the bits of the edge's source, so
// that the lesser of two is the cheaper, or of equals the earlier offered.
const (
	costShift  = 12
	maxSegment = 1 << costShift
)

// prices are in bits << costShift.
type prices struct {
	lit    [256]uint32
	length [256]uint32 // by length - 3
	dist   [32]uint32  // by slot
}

func (p *prices) set(l *codeLens) {
	for i := range p.lit {
		c := uint32(l.lit[i])
		if c == 0 {
			c = 11
		}
		p.lit[i] = c << costShift
	}
	for i := range p.length {
		s := int(core.LengthCode[i])
		c := uint32(l.lit[257+s])
		if c == 0 {
			c = 11
		}
		p.length[i] = (c + lengthExtra(s)) << costShift
	}
	for s := range p.dist {
		c := uint32(l.dist[s])
		if c == 0 {
			c = 6
		}
		p.dist[s] = (c + uint32(max(0, s/2-1))) << costShift
	}
}

func lengthExtra(s int) uint32 {
	if s < 8 || s == 28 {
		return 0
	}
	return uint32(s/4 - 1)
}

// headerWriter builds dynamic headers.
type headerWriter struct {
	out  []byte
	acc  uint64
	fill uint
	n    int
}

func (w *headerWriter) put(v uint64, n uint) {
	w.acc |= v << w.fill
	w.fill += n
	w.n += int(n)
	for w.fill >= 8 {
		w.out = append(w.out, byte(w.acc))
		w.acc >>= 8
		w.fill -= 8
	}
}

type runItem struct{ sym, extra uint8 }

// runs appends the run-length code of one of the header's two sequences.
func runs(dst []runItem, lens []uint8) []runItem {
	for i := 0; i < len(lens); {
		v, n := lens[i], 1
		for i+n < len(lens) && lens[i+n] == v {
			n++
		}
		i += n
		for first := true; n > 0; first = false {
			var k int
			switch {
			case v == 0:
				if k = min(n, 138); k >= 11 {
					dst = append(dst, runItem{18, uint8(k - 11)})
				} else if k >= 3 {
					dst = append(dst, runItem{17, uint8(k - 3)})
				}
				if n -= k; k >= 3 {
					continue
				}
			case first:
				if k = min(n, 7); k >= 4 {
					dst = append(dst, runItem{v, 0}, runItem{16, uint8(k - 4)})
					n -= k
					continue
				}
				n -= k
			default:
				k = min(n, 6)
				if n -= k; k >= 3 {
					dst = append(dst, runItem{16, uint8(k - 3)})
					continue
				}
			}
			for range k {
				dst = append(dst, runItem{v, 0})
			}
		}
	}
	return dst
}

// header appends to dst[:0] the dynamic header of l, and returns it and
// its bit count.
func (l *codeLens) header(dst []byte, final bool) ([]byte, int) {
	return l.headerRuns(dst, final, false)
}

// headerRuns is header, or with joined, the one whose runs may cross from
// literal/length to distance lengths, as libdeflate's.
func (l *codeLens) headerRuns(dst []byte, final, joined bool) ([]byte, int) {
	nl, nd := numLit, numDist
	for nl > 257 && l.lit[nl-1] == 0 {
		nl--
	}
	for nd > 1 && l.dist[nd-1] == 0 {
		nd--
	}
	var buf [numLit + numDist]runItem
	var items []runItem
	if joined {
		items = runs(buf[:0], append(l.lit[:nl:nl], l.dist[:nd]...))
	} else {
		items = runs(runs(buf[:0], l.lit[:nl]), l.dist[:nd])
	}
	var freq [19]uint32
	for _, it := range items {
		freq[it.sym]++
	}
	var cl [19]uint8
	var a [19]uint32
	core.HuffmanLengths(freq[:], 7, cl[:], a[:])
	nc := 19
	for nc > 4 && cl[core.BlOrder[nc-1]] == 0 {
		nc--
	}
	w := headerWriter{out: dst[:0]}
	w.put(uint64(core.B2i(final))|2<<1, 3)
	w.put(uint64(nl-257), 5)
	w.put(uint64(nd-1), 5)
	w.put(uint64(nc-4), 4)
	for _, s := range core.BlOrder[:nc] {
		w.put(uint64(cl[s]), 3)
	}
	var sizes [19]int
	for s, n := range cl {
		sizes[s] = int(n)
	}
	codes := core.Canonical(sizes[:])
	for _, it := range items {
		w.put(uint64(codes[it.sym]), uint(cl[it.sym]))
		switch it.sym {
		case 16:
			w.put(uint64(it.extra), 2)
		case 17:
			w.put(uint64(it.extra), 3)
		case 18:
			w.put(uint64(it.extra), 7)
		}
	}
	n := w.n
	if w.fill > 0 {
		w.put(0, 8-w.fill)
	}
	return w.out, n
}

// parseHeader reads the code lengths of a dynamic header, whoever wrote
// it; ok is false for a malformed one.
func parseHeader(b []byte) (l codeLens, ok bool) {
	at := 3
	get := func(n int) int {
		v := 0
		for j := range n {
			if k := at + j; k>>3 < len(b) {
				v |= int(b[k>>3]>>(k&7)&1) << j
			}
		}
		at += n
		return v
	}
	nl, nd, nc := get(5)+257, get(5)+1, get(4)+4
	var sizes [19]int
	for _, s := range core.BlOrder[:nc] {
		sizes[s] = get(3)
	}
	codes := core.Canonical(sizes[:])
	var table [128]uint8 // symbol<<3 | size
	for s, n := range sizes {
		if n > 0 {
			for v := codes[s] & 127; v < len(table); v += 1 << n {
				table[v] = uint8(s<<3 | n)
			}
		}
	}
	var lens [numLit + numDist]uint8
	for k := 0; k < nl+nd; {
		v := get(7)
		e := table[v]
		at -= 7 - int(e&7)
		if e == 0 || at > 8*len(b) {
			return codeLens{}, false
		}
		s, n, x := e>>3, 1, uint8(0)
		switch s {
		case 16:
			if n = 3 + get(2); k == 0 {
				return codeLens{}, false
			}
			x = lens[k-1]
		case 17:
			n = 3 + get(3)
		case 18:
			n = 11 + get(7)
		default:
			x = s
		}
		if k+n > nl+nd {
			return codeLens{}, false
		}
		for range n {
			lens[k] = x
			k++
		}
	}
	copy(l.lit[:], lens[:nl])
	copy(l.dist[:], lens[nl:nl+nd])
	return l, true
}
