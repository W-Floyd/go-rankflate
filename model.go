package rankflate

import (
	"bytes"
	"fmt"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

// blk is a block as the model codes it: filled from a parse when encoding,
// by the model when decoding.
type blk struct {
	final      bool
	typ        uint8
	header     []byte // a dynamic block's header bits, BFINAL and BTYPE first
	headerBits int
	pad        uint8
	padBits    uint8 // known from the bit position, not coded
	len        uint16
	tokens     []gzip.Token // without end-of-block
	ctoks      []gzip.Token // a parsed block's, compact: see litRun
	end        int64        // the bit after the block, from the parse
}

const (
	kindNone  = iota // no candidate
	kindLazy         // a longer match one byte on: predict a literal
	kindMatch        // predict the match
	numKinds
)

const numLenBuckets = 8

func lenBucket(l int) int {
	switch {
	case l <= 3:
		return 0
	case l <= 4:
		return 1
	case l <= 5:
		return 2
	case l <= 7:
		return 3
	case l <= 11:
		return 4
	case l <= 31:
		return 5
	case l < maxMatch:
		return 6
	}
	return 7
}

// model is the predictor and its contexts, shared by analysis and rebuild.
type model struct {
	p Params
	// pp are the parameters of the predictor over the hash chains: p, or
	// for another model a fixed set its block coder falls back on.
	pp  Params
	c   *coder
	f   *finder
	pos int // next position in f.buf to code
	// hashed: positions below it have been considered for insertion.
	hashed int

	cachePos              int // the lookahead's position, or -1
	cacheLen, cacheDist   int
	cacheExhausted        bool
	prevMatch             int
	prevType              uint8
	prevCount, prevStored int

	cFinal     prob
	cType      [4][3]prob
	cPadZero   prob
	cStoredEq  prob
	cCountEq   prob
	gCount     *gamma
	gHdrBits   *gamma
	cDecision  [numKinds][2][numLenBuckets]prob
	cLenEq     [numKinds][numLenBuckets]prob
	cLonger    [numLenBuckets]prob
	gLonger    *gamma
	gShorter   *gamma
	gLen       *gamma
	cEsc       [2]prob
	gHop       [2]*gamma
	gRaw       *gamma
	cLong258   prob
	cTrailZero prob
	cHdrPred   prob
	tb         *treeBuilder // zlib's, made when a header is first coded
	fitting    bool
	// check decodes each hop count back as the decoder will, the one step
	// of the distance coding the two sides do differently.
	check  bool
	hdrBuf []byte
	// mc codes the blocks of a registered model (Params.Model != 0).
	mc blockCoder
	// tp, if set, predicts the tokens in place of the search over the
	// chains, which then serve only to code the distances it misses.
	tp tokenPredictor
	// searchFn, if set, replaces the chains' search (zlib's
	// longest_match): the longest match at i longer than from among k
	// entries, stopping at nice bytes, or 0.
	searchFn func(f *finder, i, k, nice, from int) (length, dist int)
	// exact codes a block that is the predictor's tokens in one bit.
	exact     bool
	cExact    [2]prob
	gExact    *gamma
	prevExact int
	saved     exactState
	// hdr, if set, predicts a dynamic block's header in place of zlib's.
	hdr func(dst []byte, final bool, toks []gzip.Token) ([]byte, int)
}

// A tokenPredictor is an encoder's match finder replayed over the plain
// text, its state following the tokens coded.
type tokenPredictor interface {
	// lookup is the encoder's match at i, length 0 for none, as its search
	// there, which it records, finds it.
	lookup(i int) (length, dist int)
	// took is told of the token at i, l bytes long: 1 for a literal.
	took(i, l int)
}

func newModel(p Params, c *coder, buf []byte, window int) *model {
	pp := predictorParams(p)
	m := &model{p: p, pp: pp, c: c, f: newFinder(buf, pp.maxDist(), pp.Hash == 1), pos: window, cachePos: -1, prevCount: -1, prevStored: -1}
	initProbs(&m.cExact[0], &m.cExact[1])
	initProbs(&m.cHdrPred, &m.cFinal, &m.cPadZero, &m.cStoredEq, &m.cCountEq, &m.cLong258, &m.cTrailZero, &m.cEsc[0], &m.cEsc[1])
	for i := range m.cType {
		initSlice(m.cType[i][:])
	}
	for i := range m.cDecision {
		for j := range m.cDecision[i] {
			initSlice(m.cDecision[i][j][:])
		}
		initSlice(m.cLenEq[i][:])
	}
	initSlice(m.cLonger[:])
	m.f.early = pp.EarlyExit == 1
	m.gCount, m.gHdrBits, m.gLonger, m.gShorter, m.gLen, m.gRaw = newGamma(), newGamma(), newGamma(), newGamma(), newGamma(), newGamma()
	m.gHop[0], m.gHop[1] = newGamma(), newGamma()
	m.gExact = newGamma()
	if p.Model != 0 {
		m.mc = modelByID(p.Model).NewCoder(m)
	}
	return m
}

func initProbs(ps ...*prob) {
	for _, p := range ps {
		*p = newProb()
	}
}

func initSlice(ps []prob) {
	for i := range ps {
		ps[i] = newProb()
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// release returns the model's tables for reuse.
func (m *model) release() {
	m.f.release()
	if r, ok := m.tp.(interface{ release() }); ok {
		r.release()
	}
}

// codeBlock codes a block's type, layout and contents. padBits is a stored
// block's padding width, known from its bit position.
func (m *model) codeBlock(b *blk, padBits uint8) error {
	c := m.c
	c.cat = catBlock
	if c.stats != nil {
		c.stats.Blocks++
	}
	b.final = c.bit(&m.cFinal, b2i(b.final)) == 1
	tc := &m.cType[m.prevType]
	t0 := c.bit(&tc[0], int(b.typ&1))
	t1 := c.bit(&tc[1+t0], int(b.typ>>1))
	b.typ = uint8(t0 | t1<<1)
	if b.typ == 3 {
		return errSide
	}
	m.prevType = b.typ
	if b.typ == 0 {
		from := m.pos
		if err := m.codeStored(b, padBits); err != nil {
			return err
		}
		if m.mc != nil {
			m.mc.stored(from, m.pos)
		}
		return nil
	}
	if m.mc != nil {
		return m.mc.codeBlock(b)
	}
	return m.codeHuffman(b)
}

// codeHuffman codes a Huffman block's token count, tokens and header.
func (m *model) codeHuffman(b *blk) error {
	c := m.c
	c.cat = catBlock
	n := len(b.tokens)
	if c.bit(&m.cCountEq, b2i(n != m.prevCount)) == 0 {
		n = m.prevCount
	} else {
		v, ok := c.gamma(m.gCount, uint32(n))
		if !ok {
			return errSide
		}
		n = int(v)
	}
	if n < 0 || n > len(m.f.buf)-m.pos {
		return errSide
	}
	m.prevCount = n
	m.catchUp()
	if c.dec {
		b.tokens = b.tokens[:0]
	}
	first := 0
	if m.exact {
		// One bit when the block is the predictor's tokens; else how many
		// of its first are, the rest coded one by one.
		k, done := 0, false
		if !c.dec {
			k = m.exactPrefix(b.tokens)
			done = k == n
		}
		c.cat = catBlock
		if c.bit(&m.cExact[m.prevExact], b2i(k != n)) == 0 {
			k = n
		} else if v, ok := c.gamma(m.gExact, uint32(k)); !ok || int(v) >= n {
			return errSide
		} else {
			k = int(v)
		}
		m.prevExact = b2i(k == n)
		for t := range k {
			var tok gzip.Token
			switch {
			case done: // the dry run left the predictor past the block
				tok = b.tokens[t]
			case m.pos >= len(m.f.buf):
				return errSide
			default:
				tok = m.predicted()
			}
			if c.dec {
				b.tokens = append(b.tokens, tok)
			}
			if c.stats != nil {
				if tok.IsMatch() {
					c.stats.Matches++
					c.stats.LenExact++
					c.stats.DistExact++
				} else {
					c.stats.Literals++
				}
			}
		}
		first = k
	}
	for t := first; t < n; t++ {
		var act gzip.Token
		if !c.dec {
			act = b.tokens[t]
		}
		tok, err := m.token(act)
		if err != nil {
			return err
		}
		if c.dec {
			b.tokens = append(b.tokens, tok)
		}
	}
	return m.codeTail(b)
}

// codeTail codes what follows a Huffman block's tokens: a dynamic one's
// header.
func (m *model) codeTail(b *blk) error {
	if b.typ == 2 && !m.fitting {
		if m.c.stats != nil {
			m.c.stats.Dynamic++
		}
		return m.codeHeader(b)
	}
	return nil
}

func (m *model) codeStored(b *blk, padBits uint8) error {
	c := m.c
	c.cat = catStored
	if c.stats != nil {
		c.stats.Stored++
		c.stats.StoredBytes += int(b.len)
	}
	if padBits > 0 && c.bit(&m.cPadZero, b2i(b.pad != 0)) == 1 {
		b.pad = uint8(c.direct(uint32(b.pad), uint(padBits)))
	} else if c.dec {
		b.pad = 0
	}
	if c.bit(&m.cStoredEq, b2i(int(b.len) != m.prevStored)) == 0 {
		if m.prevStored < 0 {
			return errSide
		}
		b.len = uint16(m.prevStored)
	} else {
		b.len = uint16(c.direct(uint32(b.len), 16))
	}
	m.prevStored = int(b.len)
	if int(b.len) > len(m.f.buf)-m.pos {
		return errSide
	}
	m.pos += int(b.len)
	return nil
}

// token codes the token at m.pos: act when encoding; decoding, it returns
// the token decoded.
func (m *model) token(act gzip.Token) (gzip.Token, error) {
	c, f, i := m.c, m.f, m.pos
	if i >= len(f.buf) {
		return 0, errSide
	}
	pl, pd, kind, exhausted := m.predict(i)
	lb := lenBucket(pl)
	isMatch := 0
	// Only zlib's hash chains hold every 3-byte match: no candidate there
	// means a literal.
	if kind != kindNone || !exhausted || m.pp.MaxInsert != 0 || m.pp.Hash != 0 {
		if !c.dec && c.stats != nil {
			c.cat = catLitDecision
			if act.IsMatch() {
				c.cat = catMatchDecision
			}
		}
		isMatch = c.bit(&m.cDecision[kind][m.prevMatch][lb], b2i(act.IsMatch()))
	} else if !c.dec && act.IsMatch() {
		return 0, fmt.Errorf("%w: a match at %d where the plain text has none", ErrPlainMismatch, i)
	}
	if isMatch == 0 {
		if !c.dec && act.Literal() != f.buf[i] {
			return 0, fmt.Errorf("%w: the literal at %d", ErrPlainMismatch, i)
		}
		if c.stats != nil {
			c.stats.Literals++
		}
		m.tookLiteral(i)
		return gzip.LiteralToken(f.buf[i]), nil
	}

	// Length.
	c.cat = catLength
	al, ad := act.Match()
	maxL := f.maxLen(i)
	l := al
	if pl >= minMatch {
		if c.bit(&m.cLenEq[kind][lb], b2i(al != pl)) == 0 {
			l = pl
		} else if c.bit(&m.cLonger[lb], b2i(al > pl)) == 1 {
			v, ok := c.gamma(m.gLonger, uint32(al-pl-1))
			if !ok || int(v) > maxMatch {
				return 0, errSide
			}
			l = pl + 1 + int(v)
		} else {
			v, ok := c.gamma(m.gShorter, uint32(pl-al-1))
			if !ok || int(v) > maxMatch {
				return 0, errSide
			}
			l = pl - 1 - int(v)
		}
	} else {
		v, ok := c.gamma(m.gLen, uint32(al-minMatch))
		if !ok || int(v) > maxMatch {
			return 0, errSide
		}
		l = minMatch + int(v)
	}
	if l < minMatch || l > maxL {
		return 0, m.mismatch(i)
	}

	// Distance.
	c.cat = catDist
	eq := l == pl
	skip := 0
	if eq {
		skip = pd
	}
	e := b2i(eq)
	hop, esc := 0, false
	if !c.dec {
		if !eq || ad != pd {
			h, ok := f.hops(i, l, skip, ad)
			hop, esc = h+e, !ok
			if ok && m.check {
				if d, _ := f.nth(i, l, skip, h); d != ad {
					return 0, fmt.Errorf("rankflate: distance %d at %d is hop %d, which decodes to %d", ad, i, h, d)
				}
			}
		}
	}
	d := ad
	if c.bit(&m.cEsc[e], b2i(esc)) == 0 {
		v, ok := c.gamma(m.gHop[e], uint32(hop))
		if !ok {
			return 0, errSide
		}
		switch {
		case eq && v == 0:
			d = pd
		case c.dec:
			d, ok = f.nth(i, l, skip, int(v)-e)
			if !ok {
				return 0, errSide
			}
		}
		if c.stats != nil && v == 0 {
			c.stats.DistExact++
		}
	} else {
		v, ok := c.gamma(m.gRaw, uint32(ad-1))
		if !ok || v >= windowSize {
			return 0, errSide
		}
		d = int(v) + 1
		if d > i || f.matchLen(i-d, i, l) != l {
			return 0, m.mismatch(i)
		}
		if c.stats != nil {
			c.stats.DistEscape++
		}
	}
	tok := gzip.MatchToken(l, d)
	if l == maxMatch && c.bit(&m.cLong258, b2i(act.Long258())) == 1 {
		tok = gzip.Long258Token(d)
	}
	if c.stats != nil {
		c.stats.Matches++
		if eq {
			c.stats.LenExact++
		}
	}
	m.tookMatch(i, l)
	return tok, nil
}

// tookLiteral moves the predictor past a literal at i.
func (m *model) tookLiteral(i int) {
	if m.tp != nil {
		m.tp.took(i, 1)
	}
	m.pos = i + 1
	m.prevMatch = 0
}

// tookMatch moves the predictor past a match at i, l long, inserting its
// positions as the encoder does.
func (m *model) tookMatch(i, l int) {
	if m.tp != nil {
		m.tp.took(i, l)
	}
	if m.pp.MaxInsert == 0 || l <= m.pp.MaxInsert {
		m.f.insertRun(i+1, i+l)
	} else if m.f.ng {
		m.f.insert(i + l - 1)
	}
	m.hashed = i + l
	m.pos = i + l
	m.prevMatch = 1
}

// predicted is the predictor's token at m.pos, the predictor moved past it.
func (m *model) predicted() gzip.Token {
	i := m.pos
	l, d, kind, _ := m.predict(i)
	if kind == kindMatch {
		m.tookMatch(i, l)
		return gzip.MatchToken(l, d)
	}
	m.tookLiteral(i)
	return gzip.LiteralToken(m.f.buf[i])
}

// exactState is the predictor's state besides the finder's tables, which
// log their writes, that a block's dry run starts from.
type exactState struct {
	pos, hashed, cachePos, cacheLen, cacheDist int
	prevMatch                                  int
	cacheExhausted                             bool
}

// exactPrefix is how many of toks, from the first, are the predictor's.
// If all are, the predictor is left past them; otherwise as it was.
func (m *model) exactPrefix(toks []gzip.Token) int {
	s, f := &m.saved, m.f
	f.mark()
	s.pos, s.hashed, s.cachePos, s.cacheLen, s.cacheDist = m.pos, m.hashed, m.cachePos, m.cacheLen, m.cacheDist
	s.prevMatch, s.cacheExhausted = m.prevMatch, m.cacheExhausted
	k := 0
	for _, t := range toks {
		if m.pos >= len(f.buf) || m.predicted() != t {
			break
		}
		k++
	}
	if k == len(toks) {
		f.done(true)
		return k
	}
	f.done(false)
	m.pos, m.hashed, m.cachePos, m.cacheLen, m.cacheDist = s.pos, s.hashed, s.cachePos, s.cacheLen, s.cacheDist
	m.prevMatch, m.cacheExhausted = s.prevMatch, s.cacheExhausted
	return k
}

// mismatch is the error for a match at i the plain text contradicts: when
// encoding, the plain text is not the tokens'; decoding, the side
// information is bad.
func (m *model) mismatch(i int) error {
	if m.c.dec {
		return errSide
	}
	return fmt.Errorf("%w: the match at %d", ErrPlainMismatch, i)
}

// codeHeader codes a dynamic block's header: as zlib would build it from
// the block's tokens, or its bits after BFINAL and BTYPE.
func (m *model) codeHeader(b *blk) error {
	c := m.c
	c.cat = catHeader
	var pred []byte
	var pn int
	if m.hdr != nil {
		pred, pn = m.hdr(m.hdrBuf, b.final, b.tokens)
	} else {
		if m.tb == nil {
			m.tb = new(treeBuilder)
		}
		pred, pn = m.tb.zlibHeader(m.hdrBuf, b.final, b.tokens)
	}
	m.hdrBuf = pred
	return m.codeHeaderWith(b, pred, pn)
}

// codeHeaderWith codes b's header against the prediction pred, pn bits.
func (m *model) codeHeaderWith(b *blk, pred []byte, pn int) error {
	c := m.c
	c.cat = catHeader
	miss := !c.dec && (pn != b.headerBits || !bytes.Equal(pred, b.header))
	if c.bit(&m.cHdrPred, b2i(miss)) == 0 {
		if c.dec {
			b.header, b.headerBits = append(b.header[:0], pred...), pn
		}
		if c.stats != nil {
			c.stats.HeadersPredicted++
		}
		return nil
	}
	n, ok := c.gamma(m.gHdrBits, uint32(b.headerBits-3))
	if !ok || n > maxHeaderBits {
		return errSide
	}
	if c.dec {
		b.headerBits = int(n) + 3
		b.header = append(b.header[:0], make([]byte, (b.headerBits+7)/8)...)
	}
	for k := 3; k < b.headerBits; k += 16 {
		w := min(16, b.headerBits-k)
		var v uint32
		if !c.dec {
			v = uint32(getBits(b.header, k, w))
		}
		v = c.direct(v, uint(w))
		if c.dec {
			putBits(b.header, k, w, v)
		}
	}
	return nil
}

// maxHeaderBits bounds a dynamic header: HLIT, HDIST, HCLEN, 19 code length
// code lengths and 316 code lengths of at most 7+7 bits.
const maxHeaderBits = 14 + 19*3 + 316*14

func getBits(b []byte, at, n int) uint64 {
	var v uint64
	for j := range n {
		v |= uint64(b[(at+j)>>3]>>((at+j)&7)&1) << j
	}
	return v
}

func putBits(b []byte, at, n int, v uint32) {
	for j := range n {
		b[(at+j)>>3] |= byte(v>>j&1) << ((at + j) & 7)
	}
}

// codeTrailing codes the bits after the final block up to the byte boundary.
func (m *model) codeTrailing(v, n uint8) uint8 {
	c := m.c
	c.cat = catBlock
	if n == 0 {
		return 0
	}
	if c.bit(&m.cTrailZero, b2i(v != 0)) == 0 {
		return 0
	}
	return uint8(c.direct(uint32(v), uint(n)))
}
