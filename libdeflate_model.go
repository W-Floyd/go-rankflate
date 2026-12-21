package rankflate

import (
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// libdeflateModel predicts libdeflate's tokens by replaying its match
// finder and parse over the plain text (lib/deflate_compress.c, v1.27).
// Params.Table is the compression level, 1 to 9; 10 to 12 parse
// near-optimally, which this does not replay.
type libdeflateModel struct{}

// modelLibdeflate is libdeflateModel's ID.
const modelLibdeflate = 2

func (libdeflateModel) ID() int      { return modelLibdeflate }
func (libdeflateModel) Name() string { return "libdeflate" }

func (libdeflateModel) params(level int) Params {
	if level < 1 || level > 9 {
		return Params{}
	}
	return Params{Model: modelLibdeflate, Table: level}
}

// An ldParser is a libdeflate level's match finder and parse, its state
// following the tokens coded.
type ldParser interface {
	tokenPredictor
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

func (libdeflateModel) newCoder(m *model) blockCoder {
	c := &ldCoder{m: m, level: m.p.Table, tp: newLDParser(m.p.Table, m.f.buf, m.pos), hb: new(ldHeaderBuilder), gCount: newGamma()}
	c.at = m.pos
	m.tp, m.hdr = c.tp, c.hb.header
	initProbs(&c.cExact[0], &c.cExact[1])
	return c
}

// ldCoder codes a block in one bit when its tokens are the encoder's
// parse, ending where libdeflate's level 1 would end it or, at the other
// levels, after a coded count of tokens; otherwise as the zlib family
// does, its tokens predicted by the parse.
type ldCoder struct {
	m      *model
	level  int
	tp     ldParser
	hb     *ldHeaderBuilder
	at     int // where the parse of stored blocks has reached
	cExact [2]prob
	gCount *gamma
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

func (c *ldCoder) codeBlock(b *blk) error {
	m, cd := c.m, c.m.c
	cd.cat = catBlock
	c.storedRun = false
	c.tp.block(m.pos, b.final)
	exact := false
	if !cd.dec {
		exact = c.tryExact(b)
	}
	if cd.bit(&c.cExact[c.prev], b2i(!exact)) == 1 {
		c.prev = 0
		err := m.codeHuffman(b)
		c.at = m.pos
		return err
	}
	c.prev = 1
	n := len(b.tokens)
	if c.level != 1 {
		v, ok := cd.gamma(c.gCount, uint32(n))
		if !ok || int(v) > len(m.f.buf)-m.pos {
			return errSide
		}
		n = int(v)
	}
	start := m.pos
	if cd.dec {
		b.tokens = c.generate(b.final, n, b.tokens[:0])
	}
	if cd.stats != nil {
		for _, t := range b.tokens {
			if t.IsMatch() {
				cd.stats.Matches++
				cd.stats.LenExact++
				cd.stats.DistExact++
			} else {
				cd.stats.Literals++
			}
		}
	}
	plain := 0
	for _, t := range b.tokens {
		plain += tokenLen(t)
	}
	m.pos, c.at = start+plain, start+plain
	m.prevMatch = 0
	if b.typ == 2 && !m.fitting {
		if cd.stats != nil {
			cd.stats.Dynamic++
		}
		return m.codeHeader(b)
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
		return pos >= len(c.m.f.buf)
	}
	return pos >= start+ldFastBlock || n >= ldFastMatches
}

// tryExact replays b's tokens through the parse; if they are its
// prediction and end where it would, the parse keeps its new state,
// otherwise it is rolled back.
func (c *ldCoder) tryExact(b *blk) bool {
	t := c.tp
	t.mark()
	start := c.m.pos
	buf := c.m.f.buf
	pos, n := start, 0
	ok := len(b.tokens) > 0
	for k, tok := range b.tokens {
		l, d := t.lookup(pos)
		if tok.IsMatch() {
			al, ad := tok.Match()
			if al != l || ad != d || tok.Long258() {
				ok = false
				break
			}
			t.took(pos, l)
			pos += l
			n++
		} else {
			if l != 0 || pos >= len(buf) || tok.Literal() != buf[pos] {
				ok = false
				break
			}
			t.took(pos, 1)
			pos++
		}
		if c.ends(b.final, start, pos, k+1, n, len(b.tokens)) != (k == len(b.tokens)-1) {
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
	buf := c.m.f.buf
	start := c.m.pos
	pos, k, n := start, 0, 0
	for pos < len(buf) && !(c.level != 1 && k >= count) {
		l, d := t.lookup(pos)
		if l != 0 {
			dst = append(dst, gzip.MatchToken(l, d))
			t.took(pos, l)
			pos += l
			n++
		} else {
			dst = append(dst, gzip.LiteralToken(buf[pos]))
			t.took(pos, 1)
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
func (c *ldCoder) stored(from, to int) {
	if !c.storedRun || c.at != from {
		c.tp.block(from, to >= len(c.m.f.buf))
	}
	c.storedRun = to-from == 65535
	c.at = ldParse(c.tp, max(c.at, from), to)
}

// ldParse runs the parse from from to the first token boundary at or past
// to, which it returns.
func ldParse(t tokenPredictor, from, to int) int {
	i := from
	for i < to {
		l, _ := t.lookup(i)
		if l == 0 {
			t.took(i, 1)
			i++
			continue
		}
		t.took(i, l)
		i += l
	}
	return i
}

// ldTieOrder ranks levels whose parses coincide on all of a sample:
// libdeflate's default first, then the ends of the range.
var ldTieOrder = []int{6, 9, 1, 5, 7, 8, 4, 3, 2}

// recognize replays each level over the start of pc, then the best on
// more of it.
func (libdeflateModel) recognize(pc *parsed, bound int) (Params, int, int, bool) {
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
			return Params{}, 0, 0, false
		}
		levels = keep
		if !more {
			break // the sample is all replayed
		}
	}
	return Params{Model: modelLibdeflate, Table: levels[0]}, bestMiss, bestTok, bestMiss == 0 && bestTok >= 32
}

// recognizeMatches bounds libdeflate's: literals tell little of the level,
// and a stream can open with thousands (incompressible data, coded).
const recognizeMatches = 1 << 14

// ldReplay runs level's parse over the start of pc, following its tokens,
// and counts those it mispredicts, over about budget matches; ok is false
// once they pass bound.
func ldReplay(level int, pc *parsed, bound, budget int) (misses, tokens, matches int, ok bool) {
	tp := newLDParser(level, pc.buf, pc.window)
	defer tp.release()
	pos := pc.window
	storedRun := false
	at := pos
	for _, b := range pc.blocks {
		if b.typ == 0 {
			to := pos + int(b.len)
			if !storedRun || at != pos {
				tp.block(pos, b.final)
			}
			storedRun = b.len == 65535
			at = ldParse(tp, max(at, pos), to)
			pos = to
			continue
		}
		storedRun = false
		tp.block(pos, b.final)
		for _, t := range b.ctoks {
			if t&litRun != 0 {
				for range int(t &^ litRun) {
					if l, _ := tp.lookup(pos); l != 0 {
						misses++
					}
					tp.took(pos, 1)
					tokens++
					pos++
				}
			} else {
				l, d := t.Match()
				if pl, pd := tp.lookup(pos); pl != l || pd != d {
					misses++
				}
				tp.took(pos, l)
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
