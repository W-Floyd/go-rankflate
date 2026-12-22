package sevenzip

import (
	"math"
	"slices"

	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// inexact codes blocks whose tokens are not the replay's, for a wrong price
// or two: the searches still offer nearly every token, so one is coded as
// the cheapest way on or not, by how much dearer the next is, and otherwise
// as its rank among the others.
type inexact struct {
	cGeneric core.Prob
	cOwn     core.Prob
	cHit     [2][2][numGaps]core.Prob // by whose prices, and whether every token of the segment was cheapest
	gRank    *core.Gamma
	gLen     *core.Gamma
	gDist    *core.Gamma
	cLong    core.Prob

	// The block's own code lengths against others.
	cSame [3][2]core.Prob
	cNone core.Prob
	cUp   [2]core.Prob
	gBy   *core.Gamma
	gNew  *core.Gamma

	rest [maxSegment + 1]uint32 // each node's cheapest cost to the path's end
	next [maxSegment + 1]gzip.Token
	ways []uint32 // cost << 9 | length
}

const numGaps = 8

func gapOf(d uint32) int {
	switch {
	case d < 4:
		return int(d)
	case d < 6:
		return 4
	case d < 9:
		return 5
	case d < 15:
		return 6
	}
	return numGaps - 1
}

func (x *inexact) initInexact() {
	core.InitProbs(&x.cGeneric, &x.cOwn, &x.cLong, &x.cNone, &x.cUp[0], &x.cUp[1])
	for i := range x.cHit {
		for j := range x.cHit[i] {
			for k := range x.cHit[i][j] {
				core.InitProbs(&x.cHit[i][j][k])
			}
		}
	}
	for i := range x.cSame {
		core.InitProbs(&x.cSame[i][0], &x.cSame[i][1])
	}
	x.gRank, x.gLen, x.gDist, x.gBy, x.gNew = core.NewGamma(), core.NewGamma(), core.NewGamma(), core.NewGamma(), core.NewGamma()
}

// codeInexact codes b, of size bytes (known encoding only), which ends at
// to or else after n tokens. c.toks,
// lens and priced are the replay's guess.
func (c *blockCoder) codeInexact(b *core.Block, size int, sp *span, lens, priced *codeLens, to, n int) error {
	m, cd, r := c.m, c.m.Coder, c.r
	from := m.Pos
	generic, own := false, false
	var ownLens codeLens
	if !cd.Dec {
		// Past a block's size the finder may have forgotten its start.
		generic = size > maxBlockBytes || c.unoffered(b.Tokens, from)*8 > len(b.Tokens)
		if !generic && b.Typ == 2 {
			ownLens, _ = parseHeader(b.Header)
			r.price(&ownLens)
			if to >= 0 {
				c.alt = r.emit(r.segs[sp.lo:sp.hi], c.alt[:0])
			} else {
				c.alt = r.follow(from, n, c.alt[:0])
			}
			own = missBits*missed(c.alt, b.Tokens)+lensBits(lens, &ownLens) < missBits*missed(c.toks, b.Tokens)
		}
	}
	cd.Cat = core.CatBlock
	if cd.Bit(&c.cGeneric, core.B2i(generic)) == 1 {
		return m.CodeHuffman(b)
	}
	if b.Typ == 2 {
		own = cd.Bit(&c.cOwn, core.B2i(own)) == 1
	}
	if cd.Stats != nil && b.Typ == 2 {
		cd.Stats.Dynamic++
	}
	if own {
		if !m.Fitting {
			cd.Cat = core.CatHeader
			if !c.codeLens(lens, &ownLens) {
				return core.ErrSide
			}
			var bits int
			c.hdr, bits = ownLens.header(c.hdr, b.Final)
			if err := m.CodeHeaderWith(b, c.hdr, bits); err != nil {
				return err
			}
			ownLens, _ = parseHeader(b.Header)
		}
		priced = &ownLens
	}
	r.price(priced)
	if err := c.codeTokens(b, core.B2i(own), to, n); err != nil {
		return err
	}
	if b.Typ == 2 && !own && !m.Fitting {
		return m.CodeHeader(b)
	}
	return nil
}

// missBits is about what a token missed costs.
const missBits = 7

// missed counts the tokens of toks not in guess, both covering the same
// text.
func missed(guess, toks []gzip.Token) int {
	n, k, at, pos := 0, 0, 0, 0
	for _, t := range toks {
		for k < len(guess) && at < pos {
			at += core.TokenLen(guess[k])
			k++
		}
		if k == len(guess) || at != pos || guess[k] != t {
			n++
		}
		pos += core.TokenLen(t)
	}
	return n
}

// unoffered counts the tokens the searches do not offer.
func (c *blockCoder) unoffered(toks []gzip.Token, pos int) int {
	n := 0
	var one [1]pair
	for _, t := range toks {
		if t.IsMatch() {
			l, d := t.Match()
			ps := c.r.f.at(pos, &one)
			k := 0
			for k < len(ps) && ps[k].length() < l {
				k++
			}
			if k == len(ps) || ps[k].dist() != d {
				n++
			}
		}
		pos += core.TokenLen(t)
	}
	return n
}

// lensBits is about what codeLens takes.
func lensBits(ref, l *codeLens) int {
	n := 100
	for i := range l.lit {
		n += 4 * core.B2i(l.lit[i] != ref.lit[i])
	}
	for i := range l.dist {
		n += 4 * core.B2i(l.dist[i] != ref.dist[i])
	}
	return n
}

// codeLens codes l given ref.
func (c *blockCoder) codeLens(ref, l *codeLens) bool {
	return c.codeLens1(ref.lit[:], l.lit[:]) && c.codeLens1(ref.dist[:], l.dist[:])
}

func (c *blockCoder) codeLens1(ref, l []uint8) bool {
	cd := c.m.Coder
	last := 0 // whether the last one in use differed
	for i, r := range ref {
		v := int(l[i])
		kind := 0
		if r > 0 {
			kind = 1
		}
		same := cd.Bit(&c.cSame[kind][last], core.B2i(v != int(r))) == 0
		if r > 0 || !same {
			last = core.B2i(!same)
		}
		switch {
		case same:
			v = int(r)
		case r == 0:
			w, ok := cd.Gamma(c.gNew, uint32(15-v))
			if !ok || w > 14 {
				return false
			}
			v = 15 - int(w)
		case cd.Bit(&c.cNone, core.B2i(v == 0)) == 1:
			v = 0
		default:
			up := cd.Bit(&c.cUp[core.B2i(r > 8)], core.B2i(v > int(r)))
			d := int(r) - v
			if up == 1 {
				d = -d
			}
			w, ok := cd.Gamma(c.gBy, uint32(d-1))
			if !ok || w > 14 {
				return false
			}
			if d = int(w) + 1; up == 0 {
				d = -d
			}
			if v = int(r) + d; v < 1 || v > 15 {
				return false
			}
		}
		l[i] = uint8(v)
	}
	return true
}

// codeTokens codes b's tokens against the cheapest ones at the costs set.
func (c *blockCoder) codeTokens(b *core.Block, own, to, n int) error {
	m, cd, r := c.m, c.m.Coder, c.r
	acts := b.Tokens
	if cd.Dec {
		b.Tokens = b.Tokens[:0]
	}
	pos, k := m.Pos, 0
	for pos < to || k < n {
		if pos >= len(r.buf) {
			return core.ErrSide
		}
		g := r.segmentAt(pos, nil)
		c.routes(g)
		cheapest := true
		for pos <= int(g.dpEnd) && pos < g.end() && (pos < to || k < n) {
			var act gzip.Token
			if !cd.Dec {
				act = acts[k]
			}
			pred, gap := c.waysOn(g, pos, cheapest)
			tok, err := c.codeToken(act, pred, &c.cHit[own][core.B2i(cheapest)][gap], pos)
			if err != nil {
				return err
			}
			if cd.Dec {
				b.Tokens = append(b.Tokens, tok)
			}
			if cd.Stats != nil {
				if tok.IsMatch() {
					cd.Stats.Matches++
					cd.Stats.LenExact += core.B2i(tok == pred)
					cd.Stats.DistExact += core.B2i(tok == pred)
				} else {
					cd.Stats.Literals++
				}
			}
			cheapest = cheapest && tok == pred
			pos += core.TokenLen(tok)
			k++
		}
	}
	m.Pos, m.PrevMatch = pos, 0
	return nil
}

// routes prepares waysOn for g: the cheapest path's tokens, and every
// node's cheapest cost on.
func (c *blockCoder) routes(g segment) {
	r := c.r
	s, d := int(g.start), int(g.dpEnd-g.start)
	if d < 2 {
		return
	}
	r.solve(g)
	for at := d; at > 0; {
		from := int(r.node[at] & (maxSegment - 1))
		if l := at - from; l == 1 {
			c.next[from] = gzip.LiteralToken(r.buf[s+from])
		} else {
			c.next[from] = gzip.MatchToken(l, r.edge(s+from, l).dist())
		}
		at = from
	}
	c.rest[d] = 0
	for at := d - 1; at >= 0; at-- {
		best := uint32(math.MaxUint32)
		r.offers(s+at, d-at, func(l int, cost uint32) {
			best = min(best, cost+c.rest[at+l])
		})
		c.rest[at] = best
	}
}

// offers calls fn with the length and cost of each way on from pos, no
// longer than most.
func (r *replay) offers(pos, most int, fn func(l int, cost uint32)) {
	fn(1, r.costs.lit[r.buf[pos]]>>costShift)
	l := core.MinMatch
	for _, p := range r.f.offered(pos) {
		for ; l <= min(p.length(), most); l++ {
			fn(l, (r.costs.dist[p.slot()]+r.costs.length[l-core.MinMatch])>>costShift)
		}
	}
}

// waysOn returns the token predicted at pos in g, and leaves the others in
// ways; gap tells how much dearer the next cheapest is. cheapest: the
// tokens since g's start were as predicted.
func (c *blockCoder) waysOn(g segment, pos int, cheapest bool) (pred gzip.Token, gap int) {
	r := c.r
	c.ways = c.ways[:0]
	at, d := pos-int(g.start), int(g.dpEnd-g.start)
	switch {
	case at == d:
		c.ways = append(c.ways, 1)
		return g.tail, numGaps - 1
	case d == 1:
		return gzip.LiteralToken(r.buf[pos]), numGaps - 1
	}
	best := uint32(math.MaxUint32)
	r.offers(pos, d-at, func(l int, cost uint32) {
		w := (cost+c.rest[at+l])<<9 | uint32(l)
		best = min(best, w)
		c.ways = append(c.ways, w)
	})
	l := int(best & 511)
	if cheapest {
		pred = c.next[at]
		l = core.TokenLen(pred)
	} else {
		pred = r.way(pos, l)
	}
	second := uint32(math.MaxUint32)
	kept := c.ways[:0]
	for _, w := range c.ways {
		if int(w&511) != l {
			second = min(second, w)
			kept = append(kept, w)
		}
	}
	if c.ways = kept; len(kept) == 0 {
		return pred, numGaps - 1
	}
	return pred, gapOf(second>>9 - best>>9)
}

// way is the token at pos going l on.
func (r *replay) way(pos, l int) gzip.Token {
	if l == 1 {
		return gzip.LiteralToken(r.buf[pos])
	}
	return gzip.MatchToken(l, r.edge(pos, l).dist())
}

// codeToken codes act: pred, another of ways, or a match given in full.
func (c *blockCoder) codeToken(act, pred gzip.Token, hit *core.Prob, pos int) (gzip.Token, error) {
	m, cd, r := c.m, c.m.Coder, c.r
	cd.Cat = core.CatLitDecision
	if act.IsMatch() {
		cd.Cat = core.CatMatchDecision
	}
	if cd.Bit(hit, core.B2i(act != pred)) == 0 {
		return pred, nil
	}
	slices.Sort(c.ways)
	rank := len(c.ways)
	if !cd.Dec {
		for k, w := range c.ways {
			if int(w&511) == core.TokenLen(act) && r.way(pos, int(w&511)) == act {
				rank = k
			}
		}
	}
	v, ok := cd.Gamma(c.gRank, uint32(rank))
	if rank = int(v); !ok || rank > len(c.ways) {
		return 0, core.ErrSide
	}
	if rank < len(c.ways) {
		return r.way(pos, int(c.ways[rank]&511)), nil
	}
	if !cd.Dec && !act.IsMatch() {
		return 0, m.Mismatch(pos)
	}
	cd.Cat = core.CatLength
	l, d := act.Match()
	v, ok = cd.Gamma(c.gLen, uint32(l-core.MinMatch))
	if l = int(v) + core.MinMatch; !ok || v > core.MaxMatch || l > m.Finder.MaxLen(pos) {
		return 0, m.Mismatch(pos)
	}
	cd.Cat = core.CatDist
	v, ok = cd.Gamma(c.gDist, uint32(d-1))
	if d = int(v) + 1; !ok || v >= core.WindowSize || d > pos || core.MatchLen(r.buf, pos-d, pos, l) != l {
		return 0, m.Mismatch(pos)
	}
	if l == core.MaxMatch && cd.Bit(&c.cLong, core.B2i(act.Long258())) == 1 {
		return gzip.Long258Token(d), nil
	}
	return gzip.MatchToken(l, d), nil
}
