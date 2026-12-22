package libdeflate

import (
	"bytes"
	"slices"

	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// nearCoder codes a block of levels 10 to 12: where it ends, one bit if
// that is where the replay splits the text, and one bit if its tokens are
// the replay's. Otherwise they are coded as the zlib family's are, the
// replay's cheapest way on from each position predicting them, priced by
// the block's own code lengths, coded first, if that pays: what a chunk's
// first block started from is not known.
type nearCoder struct {
	m     *core.ModelState
	r     *near // made when a Huffman block first needs it
	start int
	// stored are the stored blocks not replayed yet: a chunk's last need
	// not be.
	stored [][2]int
	h      ldHeaderBuilder

	cEnd    [2]core.Prob
	cEOF    core.Prob
	gSize   *core.Gamma
	cExact  [2]core.Prob
	cOwn    core.Prob
	lens    core.LensCoder
	wasEnd  int
	wasMiss int
	// eof: the chunk is taken to end the stream, which can move the ends
	// of blocks within npMinBlock of it.
	eof bool

	toks  []gzip.Token
	items []uint32 // scratch
	end   int      // of the block being predicted
}

func newNearCoder(m *core.ModelState) *nearCoder {
	c := &nearCoder{m: m, start: m.Pos, gSize: core.NewGamma()}
	core.InitProbs(&c.cEnd[0], &c.cEnd[1], &c.cEOF, &c.cOwn, &c.cExact[0], &c.cExact[1])
	c.lens.Init()
	m.Predictor, m.HeaderFn = c, c.h.header
	return c
}

func (c *nearCoder) Release() {
	if c.r != nil {
		c.r.release()
		c.r = nil
	}
}

func (c *nearCoder) Stored(from, to int) { c.stored = append(c.stored, [2]int{from, to}) }

func (c *nearCoder) Lookup(i int) (int, int) {
	if k := i - c.r.from; i < c.end && k < len(c.r.items) {
		if it := c.r.items[k]; it >= 256 {
			return int(it >> 16), int(it & 0xffff)
		}
	}
	return 0, 0
}

func (c *nearCoder) Took(int, int) {}

// npMostBlock bounds the blocks replayed: libdeflate's are no longer, and
// costs in 32 bits could overflow.
const npMostBlock = 1 << 23

// ends returns where the open block may end: as the text ends the stream,
// or does not; and the splits after.
func (r *near) ends(eof, final bool) (b npBlock, next npSplit) {
	horizon := len(r.buf)
	if !final {
		// Past here what is found depends on whether the stream ends.
		horizon -= core.MaxMatch
	}
	b, next, ok := r.find(eof, horizon)
	if !ok || final {
		b.end = len(r.buf)
	}
	return b, next
}

// replayTo replays a block ending at end, b if it does.
func (r *near) replayTo(end int, b *npBlock, next *npSplit) {
	from := r.split.begin
	if end == len(r.buf) {
		*b, *next, _ = r.find(r.f.eof, end)
	}
	if b.end != end {
		*b = r.whole(end)
		*next = r.guessNext(end)
	}
	r.optimize(from, b)
}

func (c *nearCoder) replay() *near {
	if c.r == nil {
		c.r = newNear(c.m.Params.Table, c.m.Finder.Buf, c.start)
	}
	// libdeflate writes a block it stores in pieces of 65535 bytes.
	for len(c.stored) > 0 {
		n := 1
		for n < len(c.stored) && c.stored[n-1][1]-c.stored[n-1][0] == 65535 && c.stored[n][0] == c.stored[n-1][1] && c.stored[n][1]-c.stored[0][0] <= npMaxBlock+core.MaxMatch {
			n++
		}
		if to := c.stored[n-1][1]; to > c.r.split.begin {
			b, next := c.r.ends(c.eof, false)
			c.r.replayTo(to, &b, &next)
			c.r.advance(&b, next)
		}
		c.stored = c.stored[n:]
	}
	return c.r
}

func (c *nearCoder) CodeBlock(b *core.Block) error {
	m, cd := c.m, c.m.Coder
	r := c.replay()
	from := m.Pos
	size := 0
	for _, t := range b.Tokens {
		size += core.TokenLen(t)
	}
	if !cd.Dec && size > len(m.Finder.Buf)-from {
		return m.Mismatch(from)
	}

	cd.Cat = core.CatBlock
	r.f.eof = b.Final
	blk, next := r.ends(c.eof || b.Final, b.Final)
	miss := cd.Bit(&c.cEnd[c.wasEnd], core.B2i(blk.end != from+size)) == 1
	c.wasEnd = core.B2i(miss)
	if miss && !b.Final {
		if b2, n2 := r.ends(!c.eof, false); b2.end != blk.end {
			if cd.Bit(&c.cEOF, core.B2i(b2.end != from+size)) == 0 {
				blk, next, miss = b2, n2, false
				c.eof = !c.eof
			}
		}
	}
	end := blk.end
	if miss {
		v, ok := cd.Gamma(c.gSize, uint32(size))
		if !ok || int(v) > len(m.Finder.Buf)-from {
			return core.ErrSide
		}
		end = from + int(v)
	}
	if end-from > npMostBlock || end == from {
		c.end = 0
		err := m.CodeHuffman(b)
		c.stored = append(c.stored[:0], [2]int{from, m.Pos})
		return err
	}

	r.replayTo(end, &blk, &next)
	c.end = end
	c.toks = r.tokens(c.toks[:0])
	exact := !cd.Dec && slices.Equal(c.toks, b.Tokens)
	exact = cd.Bit(&c.cExact[c.wasMiss], core.B2i(!exact)) == 0
	c.wasMiss = core.B2i(!exact)
	if exact {
		if cd.Dec {
			b.Tokens = append(b.Tokens[:0], c.toks...)
		}
		if st := cd.Stats; st != nil {
			for _, t := range b.Tokens {
				if t.IsMatch() {
					st.Matches++
					st.LenExact++
					st.DistExact++
				} else {
					st.Literals++
				}
			}
		}
		m.Pos, m.PrevMatch = end, 0
		if b.Typ == 2 && !m.Fitting {
			if cd.Stats != nil {
				cd.Stats.Dynamic++
			}
			if err := m.CodeHeader(b); err != nil {
				return err
			}
		}
	} else {
		if b.Typ == 2 && !c.priceByOwn(b, from, end) {
			return core.ErrSide
		}
		if err := m.CodeHuffman(b); err != nil {
			return err
		}
		if m.Pos != end {
			return core.ErrSide
		}
		if b.Typ == 2 {
			// The codes a block ends up with mostly price the next.
			r.freqs.count(b.Tokens)
			r.h.codes(&r.freqs, &r.lens)
			r.costs.fromLens(&r.lens)
		}
	}
	r.advance(&blk, next)
	return nil
}

// missBits is about what a token missed costs.
const missBits = 9

// priceByOwn codes b's own code lengths and prices the replay's items by
// them, if that costs less than the tokens the items there miss.
func (c *nearCoder) priceByOwn(b *core.Block, from, end int) bool {
	r, cd := c.r, c.m.Coder
	var ref, own ldLens
	r.freqs.count(c.toks)
	r.h.codes(&r.freqs, &ref)
	use := false
	if !cd.Dec {
		r.freqs.count(b.Tokens)
		r.h.codes(&r.freqs, &own)
		before := missed(c.toks, b.Tokens)
		items := r.items
		r.items = c.items
		r.costs.fromLens(&own)
		r.path(from, end)
		c.toks = r.tokens(c.toks[:0])
		if use = missBits*(before-missed(c.toks, b.Tokens)) > lensBits(&ref, &own); !use {
			r.items, items = items, r.items
		}
		c.items = items
	}
	cd.Cat = core.CatHeader
	if cd.Bit(&c.cOwn, core.B2i(use)) == 0 {
		return true
	}
	if !c.lens.Code(cd, ref.lit[:], own.lit[:]) || !c.lens.Code(cd, ref.dist[:], own.dist[:]) {
		return false
	}
	if cd.Dec {
		r.costs.fromLens(&own)
		r.path(from, end)
	}
	return true
}

// lensBits is about what coding l given ref takes.
func lensBits(ref, l *ldLens) int {
	n := 0
	for i := range l.lit {
		n += 4 * core.B2i(l.lit[i] != ref.lit[i])
	}
	for i := range l.dist {
		n += 4 * core.B2i(l.dist[i] != ref.dist[i])
	}
	return n
}

// nearBlock is a sample's block, its tokens expanded; stored ones that
// libdeflate wrote as one are one.
type nearBlock struct {
	to    int
	final bool
	toks  []gzip.Token
}

// nearHeadersChecked is how many of a sample's dynamic headers must be
// libdeflate's.
const nearHeadersChecked = 4

// nearSample expands pc's whole blocks; ok is false if libdeflate did not
// write their headers.
func nearSample(pc *core.Parsed) (bs []nearBlock, ok bool) {
	var h ldHeaderBuilder
	var hdr []byte
	pos, checked, run := pc.Window, 0, false
	for k := range pc.Blocks {
		b := &pc.Blocks[k]
		if pc.Cut() && k == len(pc.Blocks)-1 {
			break
		}
		to := pos + b.PlainLen()
		if b.Typ == 0 {
			if run {
				bs[len(bs)-1].to = to
			} else if to > pos {
				bs = append(bs, nearBlock{to: to})
			}
			run, pos = b.Len == 65535, to
			continue
		}
		run = false
		toks := b.Expand(nil, pc.Buf[pos:to])
		if b.Typ == 2 && checked < nearHeadersChecked {
			if hdr, _ = h.header(hdr, b.Final, toks); !bytes.Equal(hdr, b.Header) {
				return nil, false
			}
			checked++
		}
		if to > pos {
			bs = append(bs, nearBlock{to, b.Final, toks})
		}
		pos = to
	}
	return bs, checked > 0
}

// nearTieOrder ranks levels 10 to 12 where a sample does not tell them
// apart.
var nearTieOrder = []int{12, 10, 11}

// recognizeNear replays levels 10 to 12 over the start of pc, all on its
// first block with matches and the best on the rest.
func recognizeNear(pc *core.Parsed) (level, misses, tokens int, clean bool) {
	bs, ok := nearSample(pc)
	if !ok {
		return 0, 0, 0, false
	}
	type try struct {
		level, misses, tokens int
		r                     *near
	}
	var ts []*try
	for _, l := range nearTieOrder {
		ts = append(ts, &try{level: l, r: newNear(l, pc.Buf, pc.Window)})
	}
	all := ts
	defer func() {
		for _, t := range all {
			t.r.release()
		}
	}()
	var toks []gzip.Token
	for k, b := range bs {
		for _, t := range ts {
			if b.to-t.r.split.begin > npMostBlock {
				return 0, 0, 0, false
			}
			t.r.f.eof = b.final
			blk, next := t.r.ends(b.final, b.final)
			t.r.replayTo(b.to, &blk, &next)
			if b.toks != nil {
				toks = t.r.tokens(toks[:0])
				t.misses += missed(toks, b.toks)
				t.tokens += len(b.toks)
			}
			t.r.advance(&blk, next)
		}
		if ts[0].tokens < 32 && k+1 < len(bs) {
			continue
		}
		least := slices.MinFunc(ts, func(a, b *try) int { return a.misses - b.misses }).misses
		// Mid-stream the first block is missed by all.
		slack := 0
		if pc.Window > 0 && k == 0 {
			slack = least / 2
		}
		ts = slices.DeleteFunc(slices.Clone(ts), func(t *try) bool { return t.misses > least+slack })
		if least*2 > ts[0].tokens {
			return 0, 0, 0, false
		}
	}
	if len(ts) == 0 || ts[0].tokens == 0 {
		return 0, 0, 0, false
	}
	t := slices.MinFunc(ts, func(a, b *try) int { return a.misses - b.misses })
	return t.level, t.misses, t.tokens, t.tokens >= 32 && (t.misses == 0 || pc.Window > 0 && t.misses*20 <= t.tokens)
}

// missed counts the tokens of toks not in guess.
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
