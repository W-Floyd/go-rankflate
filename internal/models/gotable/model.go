// Package gotable is model 1: Go's compress/flate fast encoders.
package gotable

import (
	"fmt"
	"math"

	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// goTableModel predicts the tokens of Go's compress/flate fast encoders
// (the goTables family) by running the encoder on the plain text.
type GoTableModel struct{}

func init() { core.Register(GoTableModel{}) }

// modelGoTable is goTableModel's ID.
const ModelGoTable = 1

func (GoTableModel) ID() int      { return ModelGoTable }
func (GoTableModel) Name() string { return "go-table" }

func (GoTableModel) Valid(p core.Params) bool {
	return p.Table >= 0 && p.Table < len(goTables) && p == core.Params{Model: ModelGoTable, Table: p.Table}
}

// levelRank orders levels whose encoders coincide on a sample: the
// default (6) first, then BestCompression and BestSpeed; tables 0 and 1
// are level 1.
func levelRank(level int) int {
	if level == 0 {
		level = 1
	}
	return [...]int{0, 2, 8, 7, 6, 3, 0, 4, 5, 1}[level]
}

// recognizePieces bounds the replay: enough to tell, without Detect's
// halving over the zlib family.
const recognizePieces = 3

func (GoTableModel) Recognize(pc *core.Parsed, bound int) (core.Params, int, int, bool) {
	type result struct{ table, misses, tokens int }
	var tied []result // the best so far, all of them
	s := newSample(pc, recognizePieces*pieceBytes/4)
	for ti := range goTables {
		misses, tokens, ok := replay(&goTables[ti], pc, s, bound)
		if !ok || len(tied) > 0 && misses > tied[0].misses {
			continue
		}
		if len(tied) > 0 && misses < tied[0].misses {
			tied = tied[:0]
		}
		tied = append(tied, result{ti, misses, tokens})
		bound = misses
	}
	if len(tied) == 0 {
		return core.Params{}, 0, 0, false
	}
	if len(tied) > 1 {
		// Encoders coinciding on the sample: replayed on all of it, where
		// they may part; else the more common level.
		all := newSample(pc, math.MaxInt)
		for i := range tied {
			tied[i].misses, tied[i].tokens, _ = replay(&goTables[tied[i].table], pc, all, -1)
		}
	}
	best := tied[0]
	for _, r := range tied[1:] {
		if r.misses < best.misses || r.misses == best.misses && levelRank(goTables[r.table].Level) < levelRank(goTables[best.table].Level) {
			best = r
		}
	}
	return core.Params{Model: ModelGoTable, Table: best.table}, best.misses, best.tokens, best.misses == 0 && best.tokens >= 32
}

// sample is the start of a chunk's tokens, by position, for replays.
type sample struct {
	pos    []int
	toks   []gzip.Token
	stored [][2]int // the stored blocks' plain text, which has no tokens
	last   int      // the end of the plain text sampled
	shaped [5]bool  // by style: the blocks could be a whole-chunk encoder's
}

// newSample takes pc's tokens up to about limit of them.
func newSample(pc *core.Parsed, limit int) *sample {
	s := &sample{last: pc.Window}
	s.shaped[3], s.shaped[4] = pieceShaped(pc, pieceTokens(3)), pieceShaped(pc, pieceTokens(4))
	pos := pc.Window
	var toks []gzip.Token
	for _, b := range pc.Blocks {
		if b.Typ == 0 {
			s.stored = append(s.stored, [2]int{pos, pos + int(b.Len)})
			pos += int(b.Len)
			continue
		}
		toks = b.Expand(toks[:0], pc.Buf[pos:pos+b.PlainLen()])
		for _, t := range toks {
			s.pos, s.toks = append(s.pos, pos), append(s.toks, t)
			pos += core.TokenLen(t)
		}
		s.last = pos
		if len(s.toks) > limit {
			break
		}
	}
	return s
}

// replay runs table family g over the start of pc, counting the tokens it
// mispredicts; ok is false once they pass bound. Predictions come in
// position order, so they are compared walking s.
func replay(g *goTable, pc *core.Parsed, s *sample, bound int) (misses, tokens int, ok bool) {
	at, st := 0, 0
	miss := func(p int, t gzip.Token) bool {
		for st < len(s.stored) && s.stored[st][1] <= p {
			st++
		}
		if st < len(s.stored) && s.stored[st][0] <= p {
			return false
		}
		for at < len(s.pos) && s.pos[at] < p {
			at++
		}
		if at == len(s.pos) || s.pos[at] != p || s.toks[at] != t {
			misses++
		}
		tokens++
		return bound >= 0 && misses > bound
	}
	if g.Style >= 3 {
		if !s.shaped[g.Style] {
			return 0, 0, false
		}
		// Compared as simulated, the simulation stopping on a clear miss.
		newLazyEnc(g, pc.Buf[:s.last], pc.Window, func(p int, t gzip.Token) bool {
			return miss(p, t) || tokens >= 2048 && misses*2 > tokens
		})
		return misses, tokens, !(bound >= 0 && misses > bound)
	}
	e := newEncoder(g, pc.Buf, pc.Window)
	var pred []gzip.Token
	for start, n := pc.Window, 0; start < s.last && n < recognizePieces; n++ {
		end := min(s.last, start+e.size(start))
		pred, _ = e.block(pc.Buf, start, end, pred[:0])
		p := start
		for _, t := range pred {
			if miss(p, t) {
				return misses, tokens, false
			}
			p += core.TokenLen(t)
		}
		start = end
	}
	return misses, tokens, true
}

// pieceShaped says whether pc's blocks could be a whole-chunk encoder's,
// which hands its writer piece tokens at a time: a Huffman block of a
// multiple of them, or none full. zlib's hold 16383, libdeflate's vary:
// this spares their streams the simulation.
func pieceShaped(pc *core.Parsed, piece int) bool {
	total := 0
	for _, b := range pc.Blocks {
		if b.Typ == 0 {
			continue
		}
		n := 0
		for _, t := range b.Ctoks {
			if t&core.LitRun != 0 {
				n += int(t &^ core.LitRun)
			} else {
				n++
			}
		}
		if n > 0 && n%piece == 0 {
			return true
		}
		total += n
	}
	return total < piece
}

func (GoTableModel) NewCoder(m *core.ModelState) core.BlockCoder {
	g := &goTables[m.Params.Table]
	c := &goCoder{m: m, g: g, enc: newEncoder(g, m.Finder.Buf, m.Pos)}
	core.InitProbs(&c.cFull, &c.cMore[0], &c.cMore[1])
	for i := range 2 {
		core.InitProbs(&c.cHuff[i], &c.cExact[i], &c.cHit[i])
	}
	c.gPiece = core.NewGamma()
	return c
}

// goCoder codes blocks as the Go encoder would have made them from the
// plain text: block by block it predicts the tokens, and whether they are
// all literals (the writer's Huffman-only blocks), and codes whether it was
// right, falling back to coding the tokens that differ.
type goCoder struct {
	m   *core.ModelState
	g   *goTable
	enc pieceEncoder
	hf  goHuff

	pred  []gzip.Token
	pos   []int // pred's token starts
	hbuf  []byte
	cFull core.Prob
	// cHuff: all literals, given the encoder's own rule; cExact: the tokens
	// are as predicted, given whether the piece before was.
	cHuff, cExact, cHit [2]core.Prob
	cMore               [2]core.Prob
	gPiece              *core.Gamma
	prevExact, prevHit  int
}

func (c *goCoder) Stored(from, to int) {
	c.pred, _ = c.enc.block(c.m.Finder.Buf, from, to, c.pred[:0])
}

// codeBlock codes the block as pieces of the encoder's input blocks: a
// new table's block may hold several when the encoder reuses a table.
func (c *goCoder) CodeBlock(b *core.Block) error {
	m, cd := c.m, c.m.Coder
	buf := m.Finder.Buf
	if cd.Dec {
		b.Tokens = b.Tokens[:0]
	}
	ti := 0 // next actual token
	for first := true; ; first = false {
		pos := m.Pos
		cd.Cat = core.CatBlock
		// The piece's length: the encoder's block size, or what remains.
		L := 0
		if !cd.Dec {
			L = c.enc.cut(b.Tokens[ti:], pos)
		}
		size := c.enc.size(pos)
		if cd.Bit(&c.cFull, core.B2i(L != size)) == 0 {
			L = size
		} else {
			v, ok := cd.Gamma(c.gPiece, uint32(L))
			if !ok {
				return core.ErrSide
			}
			L = int(v)
		}
		if L > len(buf)-pos {
			return core.ErrSide
		}
		var matched bool
		c.pred, matched = c.enc.block(buf, pos, pos+L, c.pred[:0])
		predHuff := !matched || len(c.pred) > L-L>>4
		var piece []gzip.Token
		if !cd.Dec {
			piece = b.Tokens[ti : ti+c.pieceTokens(b.Tokens[ti:], L)]
		}
		allLit := !cd.Dec
		if !cd.Dec {
			for _, t := range piece {
				if !t.IsLiteral() {
					allLit = false
					break
				}
			}
		}
		huff := cd.Bit(&c.cHuff[core.B2i(predHuff)], core.B2i(allLit)) == 1
		start := len(b.Tokens)
		switch {
		case huff:
			if cd.Dec {
				for _, ch := range buf[pos : pos+L] {
					b.Tokens = append(b.Tokens, gzip.LiteralToken(ch))
				}
			}
			if cd.Stats != nil {
				cd.Stats.Literals += L
			}
		default:
			if err := c.codeTokens(b, piece, pos, L); err != nil {
				return err
			}
		}
		if !cd.Dec {
			ti += len(piece)
		}
		m.Pos = pos + L
		m.PrevMatch = 0
		if first && b.Typ == 2 && !m.Fitting {
			if cd.Stats != nil {
				cd.Stats.Dynamic++
			}
			toks := piece
			if cd.Dec {
				toks = b.Tokens[start:]
			}
			var pn int
			c.hbuf, pn = c.hf.blockHeader(c.hbuf, b.Final, toks, buf[pos:pos+L], huff)
			if err := m.CodeHeaderWith(b, c.hbuf, pn); err != nil {
				return err
			}
		}
		cd.Cat = core.CatBlock
		more := 0
		if !cd.Dec {
			more = core.B2i(ti < len(b.Tokens))
		}
		if cd.Bit(&c.cMore[core.B2i(!first)], more) == 0 {
			return nil
		}
		if L == 0 {
			return core.ErrSide
		}
	}
}

// pieceTokens is how many of toks cover l bytes of plain text.
func (c *goCoder) pieceTokens(toks []gzip.Token, l int) int {
	i := 0
	for ; l > 0 && i < len(toks); i++ {
		l -= core.TokenLen(toks[i])
	}
	return i
}

// codeTokens codes a piece's tokens at buf[pos:pos+L], act when encoding,
// against the predicted ones.
func (c *goCoder) codeTokens(b *core.Block, act []gzip.Token, pos, L int) error {
	cd := c.m.Coder
	cd.Cat = core.CatBlock
	exact := !cd.Dec && len(act) == len(c.pred)
	if exact {
		for i, t := range act {
			if t != c.pred[i] {
				exact = false
				break
			}
		}
	}
	if cd.Bit(&c.cExact[c.prevExact], core.B2i(!exact)) == 0 {
		c.prevExact = 1
		if cd.Dec {
			b.Tokens = append(b.Tokens, c.pred...)
		}
		if cd.Stats != nil {
			for _, t := range c.pred {
				if t.IsMatch() {
					cd.Stats.Matches++
					cd.Stats.LenExact++
					cd.Stats.DistExact++
				} else {
					cd.Stats.Literals++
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
		p += core.TokenLen(t)
	}
	j, k := 0, 0
	end := pos + L
	for i := pos; i < end; {
		for j < len(c.pred) && c.pos[j] < i {
			j++
		}
		var a gzip.Token
		if !cd.Dec {
			a = act[k]
		}
		var tok gzip.Token
		hit := false
		if j < len(c.pred) && c.pos[j] == i {
			cd.Cat = core.CatMatchDecision
			if !cd.Dec && !a.IsMatch() {
				cd.Cat = core.CatLitDecision
			}
			hit = cd.Bit(&c.cHit[c.prevHit], core.B2i(a != c.pred[j])) == 0
			c.prevHit = core.B2i(hit)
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
		if cd.Stats != nil && hit {
			if tok.IsMatch() {
				cd.Stats.Matches++
			} else {
				cd.Stats.Literals++
			}
		}
		if cd.Dec {
			b.Tokens = append(b.Tokens, tok)
		}
		i += core.TokenLen(tok)
		k++
	}
	if !cd.Dec && k != len(act) {
		return fmt.Errorf("rankflate: piece tokens overrun")
	}
	return nil
}

// explicit codes a token the prediction does not give, as the zlib-family
// predictor over the hash chains would.
func (c *goCoder) explicit(a gzip.Token, i, end int) (gzip.Token, error) {
	m := c.m
	m.Pos = i
	m.CatchUp()
	tok, err := m.Token(a)
	if err == nil && i+core.TokenLen(tok) > end {
		return 0, m.Mismatch(i)
	}
	return tok, err
}
