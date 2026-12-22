package sevenzip

import (
	"math"
	"slices"
	"sync"

	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

const (
	sectionBytes  = 60923
	maxBlockBytes = 65535
	searchBudget  = 653286
	minHalfBytes  = 64
	minHalfTokens = 128
	fixedTokens   = 256
	unlimited     = math.MaxInt / 2
)

// settings are the encoder's, as Params carry them.
type settings struct {
	greedy             bool
	fb, cycles, passes int
}

func (s settings) depth() int { return min(s.passes, 10) }

func (s settings) refinements() int {
	switch {
	case s.passes == 1:
		return 1
	case s.passes <= 10:
		return 2
	}
	return s.passes - 8
}

// A segment covers start to dpEnd with a cheapest path, then tail, a
// match, if not 0. Its bounds do not depend on prices.
type segment struct {
	start, dpEnd int32
	tail         gzip.Token
}

func (g segment) end() int { return int(g.dpEnd) + int(g.tail>>16) }

// A span is a section or a part of one, segments lo to hi of the replay's.
type span struct {
	lo, hi int
	depth  int
	// refined: lens are its own, else those it is refined from.
	refined bool
	lens    codeLens
	tokens  int // its last parse's
}

// A replay follows the encoder's sections over buf.
type replay struct {
	settings
	buf []byte
	f   finder

	start  int // of the replay
	losses int
	carry  codeLens
	at     int       // where the section starts
	segs   []segment // the section's
	parts  []span    // the section's parts still to come, the next one last
	// toks are the section's first parse, single-pass's only one.
	toks []gzip.Token

	costs  prices
	costOf codeLens // what costs are set to
	n      counts
	node   [maxSegment + core.MaxMatch + 1]uint32
	path   [maxSegment + 1]uint16
}

var replayPool = sync.Pool{New: func() any { return new(replay) }}

// newReplay starts a replay at buf[start:], given the window before it.
func newReplay(s settings, buf []byte, start int) *replay {
	r := replayPool.Get().(*replay)
	r.buf, r.start = buf, start
	r.costOf = codeLens{}
	r.costs.set(&r.costOf)
	from := max(0, start-core.WindowSize)
	r.f.reset(buf, from, s.greedy, s.fb, s.cycles)
	r.restart(s)
	if start > 0 && !s.greedy {
		r.guessCarry(from, start)
	}
	r.f.forget(start)
	return r
}

// restart takes r back to its start as another number of passes would have
// it. The finder must not have forgotten it.
func (r *replay) restart(s settings) {
	r.settings = s
	r.segs, r.parts, r.toks = r.segs[:0], r.parts[:0], r.toks[:0]
	r.carry, r.losses = startLens, 0
}

func (r *replay) release() {
	r.buf, r.f.buf = nil, nil
	replayPool.Put(r)
}

// guessCarry stands in for the code lengths carried to start, unknown
// there, with the window's.
func (r *replay) guessCarry(from, start int) {
	for pos := from; pos < start; {
		g := r.segmentAt(pos, nil)
		r.segs = append(r.segs, g)
		pos = g.end()
	}
	sp := span{hi: len(r.segs), lens: startLens}
	r.refineN(&sp, 2)
	r.carry = sp.lens
}

func (r *replay) price(l *codeLens) {
	if r.costOf != *l {
		r.costOf = *l
		r.costs.set(l)
	}
}

// segmentAt searches the segment starting at s. budget, if not nil, is
// what the section's searches have cost.
func (r *replay) segmentAt(s int, budget *int) segment {
	var spare int
	if budget == nil {
		spare = -unlimited
		budget = &spare
	}
	f := &r.f
	g := segment{start: int32(s), dpEnd: int32(s + 1)}
	if r.greedy {
		f.link(s)
		p, n := f.longest(s)
		*budget += 1 + 2*n
		if p != 0 {
			g.dpEnd, g.tail = int32(s), gzip.MatchToken(p.length(), p.dist())
		}
		return g
	}
	reach := s + 1
	for c := s; ; c++ {
		if c > s && (c == reach || c-s == maxSegment || *budget >= searchBudget) {
			g.dpEnd = int32(c)
			return g
		}
		ps := f.at(c, nil)
		*budget += 1 + 2*len(ps)
		if len(ps) == 0 {
			continue
		}
		p := ps[len(ps)-1]
		if p.length() > r.fb {
			g.dpEnd, g.tail = int32(c), gzip.MatchToken(p.length(), p.dist())
			return g
		}
		reach = max(reach, c+p.length())
	}
}

// solve leaves in node each of g's positions' cheapest cost and the source
// of its last edge.
func (r *replay) solve(g segment) {
	s, n := int(g.start), int(g.dpEnd-g.start)
	node := r.node[:]
	for i := range node[1 : n+1] {
		node[1+i] = math.MaxUint32
	}
	node[0] = 0
	costs := &r.costs
	f := &r.f
	k := s - f.base
	ends := f.ends[k : k+n+1]
	from := ends[0]
	text := r.buf[s : s+n]
	for c := range text {
		base := node[c]&^(maxSegment-1) | uint32(c)
		if w := base + costs.lit[text[c]]; w < node[c+1] {
			node[c+1] = w
		}
		to := ends[c+1]
		if from == to {
			continue
		}
		at := 0 // length - 3
		dst := node[c+core.MinMatch : c+core.MaxMatch+1]
		for _, p := range f.pairs[from:to] {
			b := base + costs.dist[p>>9&31]
			top := int(p&0x1ff) - core.MinMatch + 1
			ls := costs.length[at:top]
			ds := dst[at:top]
			ds = ds[:len(ls)]
			ds = ds[:len(ls)]
			for j, l := range ls {
				ds[j] = min(ds[j], b+l)
			}
			at = top
		}
		from = to
	}
}

// edge returns the first pair at c at least l long.
func (r *replay) edge(c, l int) pair {
	for _, p := range r.f.offered(c) {
		if p.length() >= l {
			return p
		}
	}
	return 0
}

// tally adds the cheapest tokens of segs to n.
func (r *replay) tally(segs []segment, n *counts) {
	for _, g := range segs {
		switch d := int(g.dpEnd - g.start); d {
		case 0:
		case 1:
			n.lit[r.buf[g.start]]++
			n.tokens++
		default:
			r.solve(g)
			s := int(g.start)
			for c := d; c > 0; {
				from := int(r.node[c] & (maxSegment - 1))
				if c-from == 1 {
					n.lit[r.buf[s+from]]++
				} else {
					n.lit[257+int(core.LengthCode[c-from-core.MinMatch])]++
					n.dist[r.edge(s+from, c-from).slot()]++
				}
				n.tokens++
				c = from
			}
		}
		if g.tail != 0 {
			n.add(g.tail)
		}
	}
}

// emit appends the cheapest tokens of segs to dst.
func (r *replay) emit(segs []segment, dst []gzip.Token) []gzip.Token {
	for _, g := range segs {
		switch d := int(g.dpEnd - g.start); d {
		case 0:
		case 1:
			dst = append(dst, gzip.LiteralToken(r.buf[g.start]))
		default:
			r.solve(g)
			s, first := int(g.start), len(dst)
			for c := d; c > 0; {
				from := int(r.node[c] & (maxSegment - 1))
				if c-from == 1 {
					dst = append(dst, gzip.LiteralToken(r.buf[s+from]))
				} else {
					dst = append(dst, gzip.MatchToken(c-from, r.edge(s+from, c-from).dist()))
				}
				c = from
			}
			slices.Reverse(dst[first:])
		}
		if g.tail != 0 {
			dst = append(dst, g.tail)
		}
	}
	return dst
}

// open returns the span starting at pos, refined: the section's next part,
// or a new section.
func (r *replay) open(pos int) *span {
	if n := len(r.parts); n > 0 {
		sp := &r.parts[n-1]
		if from, _ := r.bounds(sp); from == pos {
			r.refine(sp)
			return sp
		}
		r.parts = r.parts[:0]
	}
	r.f.forget(pos)
	r.at, r.segs, r.toks = pos, r.segs[:0], r.toks[:0]
	r.parts = append(r.parts, span{lens: r.carry})
	sp := &r.parts[0]
	r.price(&sp.lens)
	r.n = counts{}
	budget := 0
	limit := 7168 + 4096*r.depth()
	for at := pos; at < len(r.buf) && at-pos < sectionBytes && sp.tokens < limit && (r.passes == 1 || budget < searchBudget); {
		b := &budget
		if r.passes == 1 {
			b = nil
		}
		g := r.segmentAt(at, b)
		r.segs = append(r.segs, g)
		one := r.segs[len(r.segs)-1:]
		if r.passes == 1 {
			n := len(r.toks)
			r.toks = r.emit(one, r.toks)
			sp.tokens += len(r.toks) - n
		} else {
			r.tally(one, &r.n)
			sp.tokens = r.n.tokens
		}
		at = g.end()
	}
	sp.hi = len(r.segs)
	if r.passes == 1 {
		r.n = *count(r.toks)
	}
	used := sp.lens
	r.n.lens(&sp.lens)
	sp.refined = true
	if !r.greedy && r.passes > 1 && sp.lens != used {
		r.refineN(sp, r.refinements()-1)
	}
	return sp
}

func (r *replay) refine(sp *span) {
	if !sp.refined {
		r.refineN(sp, r.refinements())
	}
}

// refineN parses sp and rebuilds its code lengths, n times.
func (r *replay) refineN(sp *span, n int) {
	sp.refined = true
	if r.greedy {
		sp.tokens = sp.hi - sp.lo
		return
	}
	for range n {
		used := sp.lens
		r.price(&used)
		r.n = counts{}
		r.tally(r.segs[sp.lo:sp.hi], &r.n)
		sp.tokens = r.n.tokens
		r.n.lens(&sp.lens)
		if sp.lens == used {
			break // as the passes left would be
		}
	}
}

// bounds returns the text sp covers.
func (r *replay) bounds(sp *span) (from, to int) {
	if sp.lo == sp.hi {
		return r.at, r.at
	}
	return int(r.segs[sp.lo].start), r.segs[sp.hi-1].end()
}

// cut returns the segment sp's second part would start at, or ok false if
// sp is too deep or short to be halved. That sp needs minHalfTokens too is
// left to the caller.
func (r *replay) cut(sp *span) (at int, ok bool) {
	if sp.depth >= r.depth()-1 || sp.lo == sp.hi {
		return 0, false
	}
	from, to := r.bounds(sp)
	target := from + (to-from)/2
	segs := r.segs[sp.lo:sp.hi]
	k, _ := slices.BinarySearchFunc(segs, target, func(g segment, t int) int { return g.end() - t })
	mid := segs[k].end()
	return sp.lo + k + 1, mid-from >= minHalfBytes && to-mid >= minHalfBytes
}

// halve replaces the open span, the last of parts, by its two parts and
// returns the first, refined.
func (r *replay) halve(at int) *span {
	n := len(r.parts)
	sp := &r.parts[n-1]
	if sp.depth == 0 {
		r.carry = sp.lens
	}
	first := span{lo: sp.lo, hi: at, depth: sp.depth + 1, lens: sp.lens}
	sp.lo, sp.depth, sp.refined = at, sp.depth+1, false
	r.parts = append(r.parts, first)
	sp = &r.parts[n]
	r.refine(sp)
	return sp
}

// plan returns how many halvings of the open span give one ending at end,
// or -1.
func (r *replay) plan(end int) int {
	sp := r.parts[len(r.parts)-1]
	for h := 0; ; h++ {
		_, to := r.bounds(&sp)
		if to == end {
			return h
		}
		at, ok := r.cut(&sp)
		if to < end || !ok {
			return -1
		}
		sp.hi = at
		sp.depth++
	}
}

// block appends the tokens of the open span as a block, and returns their
// code lengths and what priced them.
func (r *replay) block(sp *span, fixed bool, dst []gzip.Token) (toks []gzip.Token, lens, priced codeLens) {
	if r.passes == 1 {
		return append(dst, r.toks...), sp.lens, r.costOf
	}
	switch {
	case r.greedy:
	case fixed:
		priced = fixedLens
	default:
		priced = sp.lens
	}
	n := len(dst)
	if !r.greedy {
		r.price(&priced)
	}
	toks = r.emit(r.segs[sp.lo:sp.hi], dst)
	count(toks[n:]).lens(&lens)
	return toks, lens, priced
}

// follow appends the cheapest tokens from pos on, n of them if the text and
// a block's size allow.
func (r *replay) follow(pos, n int, dst []gzip.Token) []gzip.Token {
	first := len(dst)
	for end := min(len(r.buf), pos+maxBlockBytes); pos < end && len(dst)-first < n; {
		g := r.segmentAt(pos, nil)
		dst = r.emit([]segment{g}, dst)
		pos = g.end()
	}
	return dst[:min(len(dst), first+n)]
}

// close ends the open span, a block of the stream. lens, if not nil, are a
// dynamic block's.
func (r *replay) close(lens *codeLens) {
	sp := &r.parts[len(r.parts)-1]
	if sp.depth == 0 {
		r.carry = sp.lens
		if lens != nil {
			r.carry = *lens
		}
	}
	r.parts = r.parts[:len(r.parts)-1]
}

// lose gives up the section: the next block is taken to start one.
func (r *replay) lose(lens *codeLens) {
	r.losses++
	r.parts = r.parts[:0]
	if lens != nil {
		r.carry = *lens
	}
}

// astray says whether the blocks up to pos are not 7-Zip's: each one lost
// costs a section's searches, however short it is.
func (r *replay) astray(pos int) bool { return r.losses > 32+(pos-r.start)>>13 }

// stored follows a stored block ending at to.
func (r *replay) stored(from, to int) {
	if from == to || r.astray(from) {
		return
	}
	r.open(from)
	h := r.plan(to)
	if h < 0 {
		r.lose(nil)
		return
	}
	for range h {
		at, _ := r.cut(&r.parts[len(r.parts)-1])
		r.halve(at)
	}
	r.close(nil)
}
