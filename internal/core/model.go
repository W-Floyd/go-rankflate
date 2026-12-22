package core

import (
	"bytes"
	"fmt"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

// blk is a block as the model codes it: filled from a parse when encoding,
// by the model when decoding.
type Block struct {
	Final      bool
	Typ        uint8
	Header     []byte // a dynamic block's header bits, BFINAL and BTYPE first
	headerBits int
	pad        uint8
	padBits    uint8 // known from the bit position, not coded
	Len        uint16
	Tokens     []gzip.Token // without end-of-block
	Ctoks      []gzip.Token // a parsed block's, compact: see litRun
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
	case l < MaxMatch:
		return 6
	}
	return 7
}

// model is the predictor and its contexts, shared by analysis and rebuild.
type ModelState struct {
	Params Params
	// pp are the parameters of the predictor over the hash chains: p, or
	// for another model a fixed set its block coder falls back on.
	pp     Params
	Coder  *coder
	Finder *Finder
	Pos    int // next position in f.buf to code
	// hashed: positions below it have been considered for insertion.
	hashed int

	cachePos              int // the lookahead's position, or -1
	cacheLen, cacheDist   int
	cacheExhausted        bool
	PrevMatch             int
	prevType              uint8
	prevCount, prevStored int

	cFinal     Prob
	cType      [4][3]Prob
	cPadZero   Prob
	cStoredEq  Prob
	cCountEq   Prob
	gCount     *Gamma
	gHdrBits   *Gamma
	cDecision  [numKinds][2][numLenBuckets]Prob
	cLenEq     [numKinds][numLenBuckets]Prob
	cLonger    [numLenBuckets]Prob
	gLonger    *Gamma
	gShorter   *Gamma
	gLen       *Gamma
	cEsc       [2]Prob
	gHop       [2]*Gamma
	gRaw       *Gamma
	cLong258   Prob
	cTrailZero Prob
	cHdrPred   Prob
	tb         *treeBuilder // zlib's, made when a header is first coded
	Fitting    bool
	// check decodes each hop count back as the decoder will, the one step
	// of the distance coding the two sides do differently.
	check  bool
	hdrBuf []byte
	// mc codes the blocks of a registered model (Params.Model != 0).
	mc BlockCoder
	// tp, if set, predicts the tokens in place of the search over the
	// chains, which then serve only to code the distances it misses.
	Predictor TokenPredictor
	// searchFn, if set, replaces the chains' search (zlib's
	// longest_match): the longest match at i longer than from among k
	// entries, stopping at nice bytes, or 0.
	SearchFn func(f *Finder, i, k, nice, from int) (length, dist int)
	// exact codes a block that is the predictor's tokens in one bit.
	Exact     bool
	cExact    [2]Prob
	gExact    *Gamma
	prevExact int
	saved     exactState
	// hdr, if set, predicts a dynamic block's header in place of zlib's.
	HeaderFn func(dst []byte, final bool, toks []gzip.Token) ([]byte, int)
}

// A tokenPredictor is an encoder's match finder replayed over the plain
// text, its state following the tokens coded.
type TokenPredictor interface {
	// lookup is the encoder's match at i, length 0 for none, as its search
	// there, which it records, finds it.
	Lookup(i int) (length, dist int)
	// took is told of the token at i, l bytes long: 1 for a literal.
	Took(i, l int)
}

func newModel(p Params, c *coder, buf []byte, window int) *ModelState {
	pp := predictorParams(p)
	m := &ModelState{Params: p, pp: pp, Coder: c, Finder: NewFinder(buf, pp.maxDist(), pp.Hash == 1), Pos: window, cachePos: -1, prevCount: -1, prevStored: -1}
	InitProbs(&m.cExact[0], &m.cExact[1])
	InitProbs(&m.cHdrPred, &m.cFinal, &m.cPadZero, &m.cStoredEq, &m.cCountEq, &m.cLong258, &m.cTrailZero, &m.cEsc[0], &m.cEsc[1])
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
	m.Finder.early = pp.EarlyExit == 1
	if pp.K >= farMinK && pp.MaxInsert == 0 && !m.Finder.early {
		m.Finder.farWorth = max(farWorth, farWorthK/int(pp.K))
	}
	m.gCount, m.gHdrBits, m.gLonger, m.gShorter, m.gLen, m.gRaw = NewGamma(), NewGamma(), NewGamma(), NewGamma(), NewGamma(), NewGamma()
	m.gHop[0], m.gHop[1] = NewGamma(), NewGamma()
	m.gExact = NewGamma()
	if p.Model != 0 {
		m.mc = modelByID(p.Model).NewCoder(m)
	}
	return m
}

func InitProbs(ps ...*Prob) {
	for _, p := range ps {
		*p = newProb()
	}
}

func initSlice(ps []Prob) {
	for i := range ps {
		ps[i] = newProb()
	}
}

func B2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// release returns the model's tables for reuse.
func (m *ModelState) release() {
	m.Finder.release()
	if r, ok := m.mc.(interface{ Release() }); ok {
		r.Release()
	}
}

// codeBlock codes a block's type, layout and contents. padBits is a stored
// block's padding width, known from its bit position.
func (m *ModelState) codeBlock(b *Block, padBits uint8) error {
	c := m.Coder
	c.Cat = CatBlock
	if c.Stats != nil {
		c.Stats.Blocks++
	}
	b.Final = c.Bit(&m.cFinal, B2i(b.Final)) == 1
	tc := &m.cType[m.prevType]
	t0 := c.Bit(&tc[0], int(b.Typ&1))
	t1 := c.Bit(&tc[1+t0], int(b.Typ>>1))
	b.Typ = uint8(t0 | t1<<1)
	if b.Typ == 3 {
		return ErrSide
	}
	m.prevType = b.Typ
	if b.Typ == 0 {
		from := m.Pos
		if err := m.codeStored(b, padBits); err != nil {
			return err
		}
		if m.mc != nil {
			m.mc.Stored(from, m.Pos)
		}
		return nil
	}
	if m.mc != nil {
		return m.mc.CodeBlock(b)
	}
	return m.CodeHuffman(b)
}

// codeHuffman codes a Huffman block's token count, tokens and header.
func (m *ModelState) CodeHuffman(b *Block) error {
	c := m.Coder
	c.Cat = CatBlock
	n := len(b.Tokens)
	if c.Bit(&m.cCountEq, B2i(n != m.prevCount)) == 0 {
		n = m.prevCount
	} else {
		v, ok := c.Gamma(m.gCount, uint32(n))
		if !ok {
			return ErrSide
		}
		n = int(v)
	}
	if n < 0 || n > len(m.Finder.Buf)-m.Pos {
		return ErrSide
	}
	m.prevCount = n
	m.CatchUp()
	if c.Dec {
		b.Tokens = b.Tokens[:0]
	}
	first := 0
	if m.Exact {
		// One bit when the block is the predictor's tokens; else how many
		// of its first are, the rest coded one by one.
		k, done := 0, false
		if !c.Dec {
			k = m.exactPrefix(b.Tokens)
			done = k == n
		}
		c.Cat = CatBlock
		if c.Bit(&m.cExact[m.prevExact], B2i(k != n)) == 0 {
			k = n
		} else if v, ok := c.Gamma(m.gExact, uint32(k)); !ok || int(v) >= n {
			return ErrSide
		} else {
			k = int(v)
		}
		m.prevExact = B2i(k == n)
		for t := range k {
			var tok gzip.Token
			switch {
			case done: // the dry run left the predictor past the block
				tok = b.Tokens[t]
			case m.Pos >= len(m.Finder.Buf):
				return ErrSide
			default:
				tok = m.predicted()
			}
			if c.Dec {
				b.Tokens = append(b.Tokens, tok)
			}
			if c.Stats != nil {
				if tok.IsMatch() {
					c.Stats.Matches++
					c.Stats.LenExact++
					c.Stats.DistExact++
				} else {
					c.Stats.Literals++
				}
			}
		}
		first = k
	}
	for t := first; t < n; t++ {
		var act gzip.Token
		if !c.Dec {
			act = b.Tokens[t]
		}
		tok, err := m.Token(act)
		if err != nil {
			return err
		}
		if c.Dec {
			b.Tokens = append(b.Tokens, tok)
		}
	}
	return m.codeTail(b)
}

// codeTail codes what follows a Huffman block's tokens: a dynamic one's
// header.
func (m *ModelState) codeTail(b *Block) error {
	if b.Typ == 2 && !m.Fitting {
		if m.Coder.Stats != nil {
			m.Coder.Stats.Dynamic++
		}
		return m.CodeHeader(b)
	}
	return nil
}

func (m *ModelState) codeStored(b *Block, padBits uint8) error {
	c := m.Coder
	c.Cat = catStored
	if c.Stats != nil {
		c.Stats.Stored++
		c.Stats.StoredBytes += int(b.Len)
	}
	if padBits > 0 && c.Bit(&m.cPadZero, B2i(b.pad != 0)) == 1 {
		b.pad = uint8(c.direct(uint32(b.pad), uint(padBits)))
	} else if c.Dec {
		b.pad = 0
	}
	if c.Bit(&m.cStoredEq, B2i(int(b.Len) != m.prevStored)) == 0 {
		if m.prevStored < 0 {
			return ErrSide
		}
		b.Len = uint16(m.prevStored)
	} else {
		b.Len = uint16(c.direct(uint32(b.Len), 16))
	}
	m.prevStored = int(b.Len)
	if int(b.Len) > len(m.Finder.Buf)-m.Pos {
		return ErrSide
	}
	m.Pos += int(b.Len)
	return nil
}

// token codes the token at m.pos: act when encoding; decoding, it returns
// the token decoded.
func (m *ModelState) Token(act gzip.Token) (gzip.Token, error) {
	c, f, i := m.Coder, m.Finder, m.Pos
	if i >= len(f.Buf) {
		return 0, ErrSide
	}
	pl, pd, kind, exhausted := m.predict(i)
	lb := lenBucket(pl)
	isMatch := 0
	// Only zlib's hash chains hold every 3-byte match: no candidate there
	// means a literal.
	if kind != kindNone || !exhausted || m.pp.MaxInsert != 0 || m.pp.Hash != 0 {
		if !c.Dec && c.Stats != nil {
			c.Cat = CatLitDecision
			if act.IsMatch() {
				c.Cat = CatMatchDecision
			}
		}
		isMatch = c.Bit(&m.cDecision[kind][m.PrevMatch][lb], B2i(act.IsMatch()))
	} else if !c.Dec && act.IsMatch() {
		return 0, fmt.Errorf("%w: a match at %d where the plain text has none", ErrPlainMismatch, i)
	}
	if isMatch == 0 {
		if !c.Dec && act.Literal() != f.Buf[i] {
			return 0, fmt.Errorf("%w: the literal at %d", ErrPlainMismatch, i)
		}
		if c.Stats != nil {
			c.Stats.Literals++
		}
		m.tookLiteral(i)
		return gzip.LiteralToken(f.Buf[i]), nil
	}

	// Length.
	c.Cat = CatLength
	al, ad := act.Match()
	maxL := f.MaxLen(i)
	l := al
	if pl >= MinMatch {
		if c.Bit(&m.cLenEq[kind][lb], B2i(al != pl)) == 0 {
			l = pl
		} else if c.Bit(&m.cLonger[lb], B2i(al > pl)) == 1 {
			v, ok := c.Gamma(m.gLonger, uint32(al-pl-1))
			if !ok || int(v) > MaxMatch {
				return 0, ErrSide
			}
			l = pl + 1 + int(v)
		} else {
			v, ok := c.Gamma(m.gShorter, uint32(pl-al-1))
			if !ok || int(v) > MaxMatch {
				return 0, ErrSide
			}
			l = pl - 1 - int(v)
		}
	} else {
		v, ok := c.Gamma(m.gLen, uint32(al-MinMatch))
		if !ok || int(v) > MaxMatch {
			return 0, ErrSide
		}
		l = MinMatch + int(v)
	}
	if l < MinMatch || l > maxL {
		return 0, m.Mismatch(i)
	}

	// Distance.
	c.Cat = CatDist
	eq := l == pl
	skip := 0
	if eq {
		skip = pd
	}
	e := B2i(eq)
	hop, esc := 0, false
	if !c.Dec {
		if !eq || ad != pd {
			h, ok := f.Hops(i, l, skip, ad)
			hop, esc = h+e, !ok
			if ok && m.check {
				if d, _ := f.Nth(i, l, skip, h); d != ad {
					return 0, fmt.Errorf("rankflate: distance %d at %d is hop %d, which decodes to %d", ad, i, h, d)
				}
			}
		}
	}
	d := ad
	if c.Bit(&m.cEsc[e], B2i(esc)) == 0 {
		v, ok := c.Gamma(m.gHop[e], uint32(hop))
		if !ok {
			return 0, ErrSide
		}
		switch {
		case eq && v == 0:
			d = pd
		case c.Dec:
			d, ok = f.Nth(i, l, skip, int(v)-e)
			if !ok {
				return 0, ErrSide
			}
		}
		if c.Stats != nil && v == 0 {
			c.Stats.DistExact++
		}
	} else {
		v, ok := c.Gamma(m.gRaw, uint32(ad-1))
		if !ok || v >= WindowSize {
			return 0, ErrSide
		}
		d = int(v) + 1
		if d > i || f.matchLen(i-d, i, l) != l {
			return 0, m.Mismatch(i)
		}
		if c.Stats != nil {
			c.Stats.DistEscape++
		}
	}
	tok := gzip.MatchToken(l, d)
	if l == MaxMatch && c.Bit(&m.cLong258, B2i(act.Long258())) == 1 {
		tok = gzip.Long258Token(d)
	}
	if c.Stats != nil {
		c.Stats.Matches++
		if eq {
			c.Stats.LenExact++
		}
	}
	m.tookMatch(i, l)
	return tok, nil
}

// tookLiteral moves the predictor past a literal at i.
func (m *ModelState) tookLiteral(i int) {
	if m.Predictor != nil {
		m.Predictor.Took(i, 1)
	}
	m.Pos = i + 1
	m.PrevMatch = 0
}

// tookMatch moves the predictor past a match at i, l long, inserting its
// positions as the encoder does.
func (m *ModelState) tookMatch(i, l int) {
	if m.Predictor != nil {
		m.Predictor.Took(i, l)
	}
	if m.pp.MaxInsert == 0 || l <= m.pp.MaxInsert {
		m.Finder.insertRun(i+1, i+l)
	} else if m.Finder.ng {
		m.Finder.Insert(i + l - 1)
	}
	m.hashed = i + l
	m.Pos = i + l
	m.PrevMatch = 1
}

// predicted is the predictor's token at m.pos, the predictor moved past it.
func (m *ModelState) predicted() gzip.Token {
	i := m.Pos
	l, d, kind, _ := m.predict(i)
	if kind == kindMatch {
		m.tookMatch(i, l)
		return gzip.MatchToken(l, d)
	}
	m.tookLiteral(i)
	return gzip.LiteralToken(m.Finder.Buf[i])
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
func (m *ModelState) exactPrefix(toks []gzip.Token) int {
	s, f := &m.saved, m.Finder
	f.mark(m.Pos)
	s.pos, s.hashed, s.cachePos, s.cacheLen, s.cacheDist = m.Pos, m.hashed, m.cachePos, m.cacheLen, m.cacheDist
	s.prevMatch, s.cacheExhausted = m.PrevMatch, m.cacheExhausted
	k := 0
	for _, t := range toks {
		if m.Pos >= len(f.Buf) || m.predicted() != t {
			break
		}
		k++
	}
	if k == len(toks) {
		f.done(true)
		return k
	}
	f.done(false)
	m.Pos, m.hashed, m.cachePos, m.cacheLen, m.cacheDist = s.pos, s.hashed, s.cachePos, s.cacheLen, s.cacheDist
	m.PrevMatch, m.cacheExhausted = s.prevMatch, s.cacheExhausted
	return k
}

// mismatch is the error for a match at i the plain text contradicts: when
// encoding, the plain text is not the tokens'; decoding, the side
// information is bad.
func (m *ModelState) Mismatch(i int) error {
	if m.Coder.Dec {
		return ErrSide
	}
	return fmt.Errorf("%w: the match at %d", ErrPlainMismatch, i)
}

// codeHeader codes a dynamic block's header: as zlib would build it from
// the block's tokens, or its bits after BFINAL and BTYPE.
func (m *ModelState) CodeHeader(b *Block) error {
	c := m.Coder
	c.Cat = CatHeader
	var pred []byte
	var pn int
	if m.HeaderFn != nil {
		pred, pn = m.HeaderFn(m.hdrBuf, b.Final, b.Tokens)
	} else {
		if m.tb == nil {
			m.tb = new(treeBuilder)
		}
		pred, pn = m.tb.zlibHeader(m.hdrBuf, b.Final, b.Tokens)
	}
	m.hdrBuf = pred
	return m.CodeHeaderWith(b, pred, pn)
}

// codeHeaderWith codes b's header against the prediction pred, pn bits.
func (m *ModelState) CodeHeaderWith(b *Block, pred []byte, pn int) error {
	c := m.Coder
	c.Cat = CatHeader
	miss := !c.Dec && (pn != b.headerBits || !bytes.Equal(pred, b.Header))
	if c.Bit(&m.cHdrPred, B2i(miss)) == 0 {
		if c.Dec {
			b.Header, b.headerBits = append(b.Header[:0], pred...), pn
		}
		if c.Stats != nil {
			c.Stats.HeadersPredicted++
		}
		return nil
	}
	n, ok := c.Gamma(m.gHdrBits, uint32(b.headerBits-3))
	if !ok || n > maxHeaderBits {
		return ErrSide
	}
	if c.Dec {
		b.headerBits = int(n) + 3
		b.Header = append(b.Header[:0], make([]byte, (b.headerBits+7)/8)...)
	}
	for k := 3; k < b.headerBits; k += 16 {
		w := min(16, b.headerBits-k)
		var v uint32
		if !c.Dec {
			v = uint32(getBits(b.Header, k, w))
		}
		v = c.direct(v, uint(w))
		if c.Dec {
			putBits(b.Header, k, w, v)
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
func (m *ModelState) codeTrailing(v, n uint8) uint8 {
	c := m.Coder
	c.Cat = CatBlock
	if n == 0 {
		return 0
	}
	if c.Bit(&m.cTrailZero, B2i(v != 0)) == 0 {
		return 0
	}
	return uint8(c.direct(uint32(v), uint(n)))
}

// zlibCoder codes blocks with the zlib family's coder, for models that
// only change its predictor.
type ZlibCoder struct{ M *ModelState }

func (c ZlibCoder) CodeBlock(b *Block) error { return c.M.CodeHuffman(b) }
func (ZlibCoder) Stored(int, int)            {}
