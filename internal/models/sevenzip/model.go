// Package sevenzip is model 5: 7-Zip's deflate encoder. SPEC.md describes
// what it replays.
package sevenzip

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// Model replays 7-Zip's deflate encoder. Its settings are in Params as
// Table the passes, K the cycles, NiceLength the fast bytes and MaxLazy 1
// for the optimal parse, 0 for the greedy one.
type Model struct{}

func init() { core.Register(Model{}) }

const ModelSevenZip = 5

const (
	// maxPasses, the most 7-Zip documents, bounds a rebuild's work.
	maxPasses = 15
	// maxCycles is as good as any more: a window holds no more candidates.
	maxCycles = core.WindowSize
)

func (Model) ID() int      { return ModelSevenZip }
func (Model) Name() string { return "7zip" }

func (s settings) params() core.Params {
	return core.Params{Model: ModelSevenZip, Table: s.passes, K: min(s.cycles, maxCycles), NiceLength: s.fb, MaxLazy: core.B2i(!s.greedy)}
}

func settingsOf(p core.Params) settings {
	return settings{greedy: p.MaxLazy == 0, fb: p.NiceLength, cycles: p.K, passes: p.Table}
}

func (Model) Valid(p core.Params) bool {
	return p.Table >= 1 && p.Table <= maxPasses && p.K >= 1 && p.K <= maxCycles &&
		p.NiceLength >= core.MinMatch && p.NiceLength <= core.MaxMatch && p.MaxLazy >= 0 && p.MaxLazy <= 1 &&
		p == settingsOf(p).params()
}

func (Model) AppendParams(dst []byte, p core.Params) []byte {
	for _, v := range []int{p.MaxLazy, p.NiceLength, p.K} {
		dst = binary.AppendUvarint(dst, uint64(v))
	}
	return dst
}

func (Model) ParseParams(p core.Params, next func() (int, bool)) (core.Params, bool) {
	for _, v := range []*int{&p.MaxLazy, &p.NiceLength, &p.K} {
		var ok bool
		if *v, ok = next(); !ok {
			return p, false
		}
	}
	return p, true
}

func (Model) Describe(p core.Params) string {
	parse := "optimal"
	if p.MaxLazy == 0 {
		parse = "greedy"
	}
	return fmt.Sprintf("model=7zip %s fb=%d cycles=%d passes=%d", parse, p.NiceLength, p.K, p.Table)
}

func (Model) NewCoder(m *core.ModelState) core.BlockCoder {
	c := &blockCoder{m: m, start: m.Pos, gCount: core.NewGamma()}
	c.initInexact()
	for _, ps := range [][]core.Prob{c.cLost[:], c.cHalve[0][:], c.cHalve[1][:], c.cExact[:]} {
		for i := range ps {
			core.InitProbs(&ps[i])
		}
	}
	m.HeaderFn = c.header
	return c
}

// blockCoder codes a block as the replay's: how many halvings of the open
// section part lead to it, and one bit if its tokens are the replay's. A
// block ending where no part does loses the section and codes its token
// count instead. Tokens that are not the replay's are coded against it
// (see inexact), or, where few are even offered by its searches, as the
// zlib family does.
type blockCoder struct {
	m     *core.ModelState
	r     *replay // made when a Huffman block first needs it
	start int
	// stored blocks not replayed yet: a chunk's last need not be.
	stored [][2]int

	cLost    [2]core.Prob
	cHalve   [2][10]core.Prob
	cExact   [2]core.Prob
	gCount   *core.Gamma
	wasLost  int
	wasExact int
	inexact

	toks, alt []gzip.Token
	hdr       []byte
}

func (c *blockCoder) Release() {
	if c.r != nil {
		c.r.release()
		c.r = nil
	}
}

func (c *blockCoder) Stored(from, to int) { c.stored = append(c.stored, [2]int{from, to}) }

// header predicts a dynamic header from its block's tokens.
func (c *blockCoder) header(dst []byte, final bool, toks []gzip.Token) ([]byte, int) {
	var l codeLens
	count(toks).lens(&l)
	return l.header(dst, final)
}

func (c *blockCoder) replay() *replay {
	if c.r == nil {
		c.r = newReplay(settingsOf(c.m.Params), c.m.Finder.Buf, c.start)
	}
	for _, s := range c.stored {
		c.r.stored(s[0], s[1])
	}
	c.stored = c.stored[:0]
	return c.r
}

func (c *blockCoder) CodeBlock(b *core.Block) error {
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
	if r.astray(from) {
		return m.CodeHuffman(b)
	}

	// Where the block ends: at to, or, lost, after n tokens.
	cd.Cat = core.CatBlock
	sp := r.open(from)
	halvings := 0
	if !cd.Dec {
		halvings = r.plan(from + size)
	}
	lost := cd.Bit(&c.cLost[c.wasLost], core.B2i(halvings < 0)) == 1
	c.wasLost = core.B2i(lost)
	to, n := -1, -1
	if lost {
		v, ok := cd.Gamma(c.gCount, uint32(len(b.Tokens)))
		if n = int(v); !ok || n > len(m.Finder.Buf)-from {
			return core.ErrSide
		}
	} else {
		for {
			at, ok := r.cut(sp)
			if !ok || cd.Bit(&c.cHalve[core.B2i(sp.tokens < minHalfTokens)][sp.depth], core.B2i(halvings > 0)) == 0 {
				break
			}
			sp = r.halve(at)
			halvings--
		}
		_, to = r.bounds(sp)
		to = max(to, from)
	}

	// The replay's tokens, their code lengths and what priced them.
	fixed := b.Typ == 1
	var lens, priced codeLens
	if lost {
		if priced = sp.lens; fixed && r.passes > 1 {
			priced = fixedLens
		}
		r.price(&priced)
		c.toks = r.follow(from, n, c.toks[:0])
		count(c.toks).lens(&lens)
	} else {
		c.toks, lens, priced = r.block(sp, fixed, c.toks[:0])
	}
	exact := !cd.Dec && slices.Equal(c.toks, b.Tokens)
	exact = cd.Bit(&c.cExact[c.wasExact], core.B2i(!exact)) == 0
	c.wasExact = core.B2i(exact)
	if exact {
		if cd.Dec {
			b.Tokens = append(b.Tokens[:0], c.toks...)
			size = 0
			for _, t := range b.Tokens {
				size += core.TokenLen(t)
			}
		}
		if b.Typ == 2 && !m.Fitting {
			if cd.Stats != nil {
				cd.Stats.Dynamic++
			}
			var bits int
			c.hdr, bits = lens.header(c.hdr, b.Final)
			if err := m.CodeHeaderWith(b, c.hdr, bits); err != nil {
				return err
			}
		}
		m.Pos, m.PrevMatch = from+size, 0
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
	} else if err := c.codeInexact(b, size, sp, &lens, &priced, to, n); err != nil {
		return err
	}
	if to >= 0 && m.Pos != to {
		return core.ErrSide
	}
	// What the block tells of the code lengths carried on.
	var own *codeLens
	if b.Typ == 2 {
		if !exact {
			lens, _ = parseHeader(b.Header)
		}
		own = &lens
	} else if r.passes == 1 && !exact {
		count(b.Tokens).lens(&lens)
		own = &lens
	}
	if lost {
		r.lose(own)
	} else {
		r.close(own)
	}
	return nil
}
