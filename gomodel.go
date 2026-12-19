package rankflate

import (
	"fmt"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

// goTableModel predicts the tokens of Go's compress/flate fast encoders
// (the goTables family) by running the encoder on the plain text.
type goTableModel struct{}

// modelGoTable is goTableModel's ID.
const modelGoTable = 1

func (goTableModel) ID() int      { return modelGoTable }
func (goTableModel) Name() string { return "go-table" }

func (goTableModel) params(table int) Params {
	if table < 0 || table >= len(goTables) {
		return Params{}
	}
	return Params{Model: modelGoTable, Table: table}
}

// recognizePieces bounds the replay: enough to tell, without Detect's
// halving over the zlib family.
const recognizePieces = 3

func (goTableModel) recognize(pc *parsed, bound int) (Params, int, int, bool) {
	var best Params
	bestMiss, bestTok := 0, 0
	found := false
	for ti := range goTables {
		g := &goTables[ti]
		misses, tokens, ok := replay(g, pc, bound)
		if !ok {
			continue
		}
		if !found || misses < bestMiss {
			best, bestMiss, bestTok, found = Params{Model: modelGoTable, Table: ti}, misses, tokens, true
			bound = misses
		}
	}
	clean := found && bestMiss == 0 && bestTok >= 32
	return best, bestMiss, bestTok, clean
}

// replay runs table family g over the start of pc, counting the tokens it
// mispredicts; ok is false once they pass bound.
func replay(g *goTable, pc *parsed, bound int) (misses, tokens int, ok bool) {
	e := newGoEnc(g)
	warm(e, pc.buf, pc.window)
	// The tokens' starts, from the blocks.
	pos := pc.window
	actual := make(map[int]gzip.Token)
	last := pc.window
	var toks []gzip.Token
	for _, b := range pc.blocks {
		if b.typ == 0 {
			pos += int(b.len)
			continue
		}
		toks = b.expand(toks[:0], pc.buf[pos:pos+b.plainLen()])
		for _, t := range toks {
			actual[pos] = t
			pos += tokenLen(t)
		}
		last = pos
		if len(actual) > recognizePieces*g.BlockSize/4 {
			break
		}
	}
	var pred []gzip.Token
	for s, n := pc.window, 0; s < last && n < recognizePieces; n++ {
		end := min(last, s+g.BlockSize)
		var m bool
		pred, m = e.block(pc.buf, s, end, pred[:0])
		_ = m
		p := s
		for _, t := range pred {
			if a, has := actual[p]; !has || a != t {
				misses++
				if bound >= 0 && misses > bound {
					return misses, tokens, false
				}
			}
			tokens++
			p += tokenLen(t)
		}
		s = end
	}
	return misses, tokens, true
}

// warm approximates the encoder's state at a chunk's start by running it
// over the window: whose entries matter are those within reach, and the
// coder codes deviations, so it need not be exact.
func warm(e *goEnc, buf []byte, window int) {
	var sink []gzip.Token
	for s := 0; s < window; s += e.g.BlockSize {
		sink, _ = e.block(buf, s, min(window, s+e.g.BlockSize), sink[:0])
	}
}

func (goTableModel) newCoder(m *model) blockCoder {
	g := &goTables[m.p.Table]
	c := &goCoder{m: m, g: g, enc: newGoEnc(g)}
	initProbs(&c.cFull, &c.cMore[0], &c.cMore[1], &c.cLong258)
	for i := range 2 {
		initProbs(&c.cHuff[i], &c.cExact[i], &c.cHit[i], &c.cIsMatch[i])
	}
	c.gPiece, c.gLen, c.gDist = newGamma(), newGamma(), newGamma()
	warm(c.enc, m.f.buf, m.pos)
	return c
}

// goCoder codes blocks as the Go encoder would have made them from the
// plain text: block by block it predicts the tokens, and whether they are
// all literals (the writer's Huffman-only blocks), and codes whether it was
// right, falling back to coding the tokens that differ.
type goCoder struct {
	m   *model
	g   *goTable
	enc *goEnc
	hf  goHuff

	pred  []gzip.Token
	pos   []int // pred's token starts
	hbuf  []byte
	cFull prob
	// cHuff: all literals, given the encoder's own rule; cExact: the tokens
	// are as predicted, given whether the piece before was.
	cHuff, cExact, cHit, cIsMatch [2]prob
	cMore                         [2]prob
	cLong258                      prob
	gPiece, gLen, gDist           *gamma
	prevExact, prevHit, prevMatch int
}

func (c *goCoder) stored(from, to int) {
	c.pred, _ = c.enc.block(c.m.f.buf, from, to, c.pred[:0])
}

// codeBlock codes the block as pieces of the encoder's input blocks: a
// new table's block may hold several when the encoder reuses a table.
func (c *goCoder) codeBlock(b *blk) error {
	m, cd := c.m, c.m.c
	buf := m.f.buf
	if cd.dec {
		b.tokens = b.tokens[:0]
	}
	ti := 0 // next actual token
	for first := true; ; first = false {
		pos := m.pos
		cd.cat = catBlock
		// The piece's length: the encoder's block size, or what remains.
		L := 0
		if !cd.dec {
			L = c.pieceLen(b.tokens[ti:])
		}
		if cd.bit(&c.cFull, b2i(L != c.g.BlockSize)) == 0 {
			L = c.g.BlockSize
		} else {
			v, ok := cd.gamma(c.gPiece, uint32(L))
			if !ok {
				return errSide
			}
			L = int(v)
		}
		if L > len(buf)-pos {
			return errSide
		}
		var matched bool
		c.pred, matched = c.enc.block(buf, pos, pos+L, c.pred[:0])
		predHuff := !matched || len(c.pred) > L-L>>4
		var piece []gzip.Token
		if !cd.dec {
			piece = b.tokens[ti : ti+c.pieceTokens(b.tokens[ti:], L)]
		}
		allLit := !cd.dec
		if !cd.dec {
			for _, t := range piece {
				if !t.IsLiteral() {
					allLit = false
					break
				}
			}
		}
		huff := cd.bit(&c.cHuff[b2i(predHuff)], b2i(allLit)) == 1
		start := len(b.tokens)
		switch {
		case huff:
			if cd.dec {
				for _, ch := range buf[pos : pos+L] {
					b.tokens = append(b.tokens, gzip.LiteralToken(ch))
				}
			}
			if cd.stats != nil {
				cd.stats.Literals += L
			}
		default:
			if err := c.codeTokens(b, piece, pos, L); err != nil {
				return err
			}
		}
		if !cd.dec {
			ti += len(piece)
		}
		m.pos = pos + L
		m.prevMatch = 0
		if first && b.typ == 2 && !m.fitting {
			if cd.stats != nil {
				cd.stats.Dynamic++
			}
			toks := piece
			if cd.dec {
				toks = b.tokens[start:]
			}
			var pn int
			c.hbuf, pn = c.hf.blockHeader(c.hbuf, b.final, toks, buf[pos:pos+L], huff)
			if err := m.codeHeaderWith(b, c.hbuf, pn); err != nil {
				return err
			}
		}
		cd.cat = catBlock
		more := 0
		if !cd.dec {
			more = b2i(ti < len(b.tokens))
		}
		if cd.bit(&c.cMore[b2i(!first)], more) == 0 {
			return nil
		}
		if L == 0 {
			return errSide
		}
	}
}

// pieceLen is the plain text of the longest prefix of toks of at most a
// block's size, whole tokens.
func (c *goCoder) pieceLen(toks []gzip.Token) int {
	n := 0
	for _, t := range toks {
		l := tokenLen(t)
		if n+l > c.g.BlockSize {
			break
		}
		n += l
	}
	return n
}

// pieceTokens is how many of toks cover l bytes of plain text.
func (c *goCoder) pieceTokens(toks []gzip.Token, l int) int {
	i := 0
	for ; l > 0 && i < len(toks); i++ {
		l -= tokenLen(toks[i])
	}
	return i
}

// codeTokens codes a piece's tokens at buf[pos:pos+L], act when encoding,
// against the predicted ones.
func (c *goCoder) codeTokens(b *blk, act []gzip.Token, pos, L int) error {
	cd := c.m.c
	cd.cat = catBlock
	exact := !cd.dec && len(act) == len(c.pred)
	if exact {
		for i, t := range act {
			if t != c.pred[i] {
				exact = false
				break
			}
		}
	}
	if cd.bit(&c.cExact[c.prevExact], b2i(!exact)) == 0 {
		c.prevExact = 1
		if cd.dec {
			b.tokens = append(b.tokens, c.pred...)
		}
		if cd.stats != nil {
			for _, t := range c.pred {
				if t.IsMatch() {
					cd.stats.Matches++
					cd.stats.LenExact++
					cd.stats.DistExact++
				} else {
					cd.stats.Literals++
				}
			}
		}
		return nil
	}
	c.prevExact = 0
	// Predicted tokens by start.
	c.pos = c.pos[:0]
	p := pos
	for _, t := range c.pred {
		c.pos = append(c.pos, p)
		p += tokenLen(t)
	}
	j, k := 0, 0
	end := pos + L
	for i := pos; i < end; {
		for j < len(c.pred) && c.pos[j] < i {
			j++
		}
		var a gzip.Token
		if !cd.dec {
			a = act[k]
		}
		var tok gzip.Token
		hit := false
		if j < len(c.pred) && c.pos[j] == i {
			cd.cat = catMatchDecision
			if !cd.dec && !a.IsMatch() {
				cd.cat = catLitDecision
			}
			hit = cd.bit(&c.cHit[c.prevHit], b2i(a != c.pred[j])) == 0
			c.prevHit = b2i(hit)
			if hit {
				tok = c.pred[j]
			}
		}
		if !hit {
			var err error
			if tok, err = c.explicit(a, i, end); err != nil {
				return err
			}
		}
		if cd.stats != nil {
			if tok.IsMatch() {
				cd.stats.Matches++
			} else {
				cd.stats.Literals++
			}
		}
		if cd.dec {
			b.tokens = append(b.tokens, tok)
		}
		i += tokenLen(tok)
		k++
	}
	if !cd.dec && k != len(act) {
		return fmt.Errorf("rankflate: piece tokens overrun")
	}
	return nil
}

// explicit codes a token the prediction does not give.
func (c *goCoder) explicit(a gzip.Token, i, end int) (gzip.Token, error) {
	m, cd := c.m, c.m.c
	cd.cat = catMatchDecision
	if !cd.dec && !a.IsMatch() {
		cd.cat = catLitDecision
	}
	if cd.bit(&c.cIsMatch[c.prevMatch], b2i(a.IsMatch())) == 0 {
		c.prevMatch = 0
		if !cd.dec && a.Literal() != m.f.buf[i] {
			return 0, fmt.Errorf("%w: the literal at %d", ErrPlainMismatch, i)
		}
		return gzip.LiteralToken(m.f.buf[i]), nil
	}
	c.prevMatch = 1
	al, ad := a.Match()
	cd.cat = catLength
	v, ok := cd.gamma(c.gLen, uint32(al-minMatch))
	if !ok || int(v) > maxMatch-minMatch {
		return 0, errSide
	}
	l := minMatch + int(v)
	cd.cat = catDist
	v, ok = cd.gamma(c.gDist, uint32(ad-1))
	if !ok || v >= windowSize {
		return 0, errSide
	}
	d := int(v) + 1
	if l > end-i || d > i || m.f.matchLen(i-d, i, l) != l {
		return 0, m.mismatch(i)
	}
	tok := gzip.MatchToken(l, d)
	if l == maxMatch && cd.bit(&c.cLong258, b2i(a.Long258())) == 1 {
		tok = gzip.Long258Token(d)
	}
	return tok, nil
}
