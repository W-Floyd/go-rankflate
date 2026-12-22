// Package libdeflate is model 2: libdeflate's encoder.
package libdeflate

import (
	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// libdeflateModel predicts libdeflate's tokens by replaying its match
// finder and parse over the plain text (lib/deflate_compress.c, v1.27).
// Params.Table is the compression level, 1 to 12.
type LibdeflateModel struct{}

func init() { core.Register(LibdeflateModel{}) }

// modelLibdeflate is libdeflateModel's ID.
const ModelLibdeflate = 2

func (LibdeflateModel) ID() int      { return ModelLibdeflate }
func (LibdeflateModel) Name() string { return "libdeflate" }

func (LibdeflateModel) Valid(p core.Params) bool {
	return p.Table >= 1 && p.Table <= npLastLevel && p == core.Params{Model: ModelLibdeflate, Table: p.Table}
}

// An ldParser is a libdeflate level's match finder and parse, its state
// following the tokens coded.
type ldParser interface {
	core.TokenPredictor
	// block is told a block starts at i, the stream's last if final.
	block(i int, final bool)
	// mark saves the state for a dry run; done ends it, restoring the
	// state unless keep.
	mark()
	done(keep bool)
	// release returns its tables for reuse.
	release()
}

func newLDParser(level int, buf []byte, start int) ldParser {
	if level == 1 {
		return newLDFast(buf, start)
	}
	return newLDHC(level, buf, start)
}

func (LibdeflateModel) NewCoder(m *core.ModelState) core.BlockCoder {
	if m.Params.Table >= npFirstLevel {
		return newNearCoder(m)
	}
	c := &ldCoder{m: m, level: m.Params.Table, tp: newLDParser(m.Params.Table, m.Finder.Buf, m.Pos), hb: new(ldHeaderBuilder), gCount: core.NewGamma()}
	c.at = m.Pos
	m.Predictor, m.HeaderFn = c.tp, c.hb.header
	core.InitProbs(&c.cExact[0], &c.cExact[1])
	return c
}

// ldCoder codes a block in one bit when its tokens are the encoder's
// parse, ending where libdeflate's level 1 would end it or, at the other
// levels, after a coded count of tokens; otherwise as the zlib family
// does, its tokens predicted by the parse.
type ldCoder struct {
	m      *core.ModelState
	level  int
	tp     ldParser
	hb     *ldHeaderBuilder
	at     int // where the parse of stored blocks has reached
	cExact [2]core.Prob
	gCount *core.Gamma
	prev   int // whether the block before was exact
	// storedRun: the block before was stored and full, so the next stored
	// one may continue the same libdeflate block.
	storedRun bool
}

// Level 1's block ends (deflate_compress_fastest): the first token
// boundary FAST_SOFT_MAX_BLOCK_LENGTH on, or FAST_SEQ_STORE_LENGTH matches;
// the final block runs to the end.
const (
	ldFastBlock   = 65535
	ldFastMatches = 8192
)

func (c *ldCoder) Release() { c.tp.release() }

func (c *ldCoder) CodeBlock(b *core.Block) error {
	m, cd := c.m, c.m.Coder
	cd.Cat = core.CatBlock
	c.storedRun = false
	c.tp.block(m.Pos, b.Final)
	exact := false
	if !cd.Dec {
		exact = c.tryExact(b)
	}
	if cd.Bit(&c.cExact[c.prev], core.B2i(!exact)) == 1 {
		c.prev = 0
		err := m.CodeHuffman(b)
		c.at = m.Pos
		return err
	}
	c.prev = 1
	n := len(b.Tokens)
	if c.level != 1 {
		v, ok := cd.Gamma(c.gCount, uint32(n))
		if !ok || int(v) > len(m.Finder.Buf)-m.Pos {
			return core.ErrSide
		}
		n = int(v)
	}
	start := m.Pos
	if cd.Dec {
		b.Tokens = c.generate(b.Final, n, b.Tokens[:0])
	}
	if cd.Stats != nil {
		for _, t := range b.Tokens {
			if t.IsMatch() {
				cd.Stats.Matches++
				cd.Stats.LenExact++
				cd.Stats.DistExact++
			} else {
				cd.Stats.Literals++
			}
		}
	}
	plain := 0
	for _, t := range b.Tokens {
		plain += core.TokenLen(t)
	}
	m.Pos, c.at = start+plain, start+plain
	m.PrevMatch = 0
	if b.Typ == 2 && !m.Fitting {
		if cd.Stats != nil {
			cd.Stats.Dynamic++
		}
		return m.CodeHeader(b)
	}
	return nil
}

// ends says whether a block from start, k tokens and n matches in, ends
// at pos: at level 1 by libdeflate's rule, otherwise after count tokens.
func (c *ldCoder) ends(final bool, start, pos, k, n, count int) bool {
	if c.level != 1 {
		return k >= count
	}
	if final {
		return pos >= len(c.m.Finder.Buf)
	}
	return pos >= start+ldFastBlock || n >= ldFastMatches
}

// tryExact replays b's tokens through the parse; if they are its
// prediction and end where it would, the parse keeps its new state,
// otherwise it is rolled back.
func (c *ldCoder) tryExact(b *core.Block) bool {
	t := c.tp
	t.mark()
	start := c.m.Pos
	buf := c.m.Finder.Buf
	pos, n := start, 0
	ok := len(b.Tokens) > 0
	for k, tok := range b.Tokens {
		l, d := t.Lookup(pos)
		if tok.IsMatch() {
			al, ad := tok.Match()
			if al != l || ad != d || tok.Long258() {
				ok = false
				break
			}
			t.Took(pos, l)
			pos += l
			n++
		} else {
			if l != 0 || pos >= len(buf) || tok.Literal() != buf[pos] {
				ok = false
				break
			}
			t.Took(pos, 1)
			pos++
		}
		if c.ends(b.Final, start, pos, k+1, n, len(b.Tokens)) != (k == len(b.Tokens)-1) {
			ok = false
			break
		}
	}
	t.done(ok)
	return ok
}

// generate appends the parse's block at m.pos to dst, count tokens of it
// if not level 1.
func (c *ldCoder) generate(final bool, count int, dst []gzip.Token) []gzip.Token {
	t := c.tp
	buf := c.m.Finder.Buf
	start := c.m.Pos
	pos, k, n := start, 0, 0
	for pos < len(buf) && !(c.level != 1 && k >= count) {
		l, d := t.Lookup(pos)
		if l != 0 {
			dst = append(dst, gzip.MatchToken(l, d))
			t.Took(pos, l)
			pos += l
			n++
		} else {
			dst = append(dst, gzip.LiteralToken(buf[pos]))
			t.Took(pos, 1)
			pos++
		}
		k++
		if c.ends(final, start, pos, k, n, count) {
			break
		}
	}
	return dst
}

// stored runs the parse over a stored block: libdeflate chooses a block's
// type after parsing it, and writes one stored as runs of 65535 bytes.
func (c *ldCoder) Stored(from, to int) {
	if !c.storedRun || c.at != from {
		c.tp.block(from, to >= len(c.m.Finder.Buf))
	}
	c.storedRun = to-from == 65535
	c.at = ldParse(c.tp, max(c.at, from), to)
}

// ldParse runs the parse from from to the first token boundary at or past
// to, which it returns.
func ldParse(t core.TokenPredictor, from, to int) int {
	i := from
	for i < to {
		l, _ := t.Lookup(i)
		if l == 0 {
			t.Took(i, 1)
			i++
			continue
		}
		t.Took(i, l)
		i += l
	}
	return i
}

// ldTieOrder ranks levels whose parses coincide on all of a sample:
// libdeflate's default first, then the ends of the range.
var ldTieOrder = []int{6, 9, 1, 5, 7, 8, 4, 3, 2}

// Recognize tries levels 1 to 9, then, where the headers are libdeflate's,
// 10 to 12.
func (LibdeflateModel) Recognize(pc *core.Parsed, bound int) (core.Params, int, int, bool) {
	p, misses, tokens, clean := recognizeFast(pc, bound)
	if clean {
		return p, misses, tokens, true
	}
	l, m, t, c := recognizeNear(pc)
	if !c && t > 2*recognizeMatches {
		// Misses are compared as counts: of about as many tokens as the
		// others replay.
		m, t = m*2*recognizeMatches/t, 2*recognizeMatches
	}
	if c || t > 0 && (bound < 0 || m <= bound) && (tokens == 0 || m*tokens < misses*t) {
		return core.Params{Model: ModelLibdeflate, Table: l}, m, t, c
	}
	return p, misses, tokens, false
}

// recognizeFast replays each of levels 1 to 9 over the start of pc, then
// the best on more of it.
func recognizeFast(pc *core.Parsed, bound int) (core.Params, int, int, bool) {
	levels := ldTieOrder
	bestMiss, bestTok := -1, 0
	for _, budget := range []int{recognizeMatches / 16, recognizeMatches} {
		var keep []int
		b, more := bound, false
		bestMiss = -1
		for _, level := range levels {
			misses, tokens, matches, ok := ldReplay(level, pc, b, budget)
			more = more || matches >= budget
			if !ok || bestMiss >= 0 && misses > bestMiss {
				continue
			}
			if bestMiss < 0 || misses < bestMiss {
				keep, bestMiss, bestTok = keep[:0], misses, tokens
			}
			keep = append(keep, level)
			b = misses
		}
		if len(keep) == 0 {
			return core.Params{}, 0, 0, false
		}
		levels = keep
		if !more {
			break // the sample is all replayed
		}
	}
	return core.Params{Model: ModelLibdeflate, Table: levels[0]}, bestMiss, bestTok, bestMiss == 0 && bestTok >= 32
}

// recognizeMatches bounds libdeflate's: literals tell little of the level,
// and a stream can open with thousands (incompressible data, coded).
const recognizeMatches = 1 << 14

// ldReplay runs level's parse over the start of pc, following its tokens,
// and counts those it mispredicts, over about budget matches; ok is false
// once they pass bound.
func ldReplay(level int, pc *core.Parsed, bound, budget int) (misses, tokens, matches int, ok bool) {
	tp := newLDParser(level, pc.Buf, pc.Window)
	defer tp.release()
	pos := pc.Window
	storedRun := false
	at := pos
	for _, b := range pc.Blocks {
		if b.Typ == 0 {
			to := pos + int(b.Len)
			if !storedRun || at != pos {
				tp.block(pos, b.Final)
			}
			storedRun = b.Len == 65535
			at = ldParse(tp, max(at, pos), to)
			pos = to
			continue
		}
		storedRun = false
		tp.block(pos, b.Final)
		for _, t := range b.Ctoks {
			if t&core.LitRun != 0 {
				for range int(t &^ core.LitRun) {
					if l, _ := tp.Lookup(pos); l != 0 {
						misses++
					}
					tp.Took(pos, 1)
					tokens++
					pos++
				}
			} else {
				l, d := t.Match()
				if pl, pd := tp.Lookup(pos); pl != l || pd != d {
					misses++
				}
				tp.Took(pos, l)
				tokens++
				matches++
				pos += l
			}
			if bound >= 0 && misses > bound {
				return misses, tokens, matches, false
			}
			if matches >= budget {
				break
			}
		}
		at = pos
		if matches >= budget {
			break
		}
	}
	return misses, tokens, matches, true
}
