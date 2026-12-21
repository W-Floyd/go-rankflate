package gotable

import (
	"sort"

	"github.com/W-Floyd/go-rankflate/internal/core"
	"github.com/W-Floyd/go-rankflate/internal/models/gotable/goflate"
	"github.com/W-Floyd/go-rankflate/internal/models/gotable/goflateclassic"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// A simulator is a vendored compressor run over a chunk at once.
type simulator interface {
	Prime(dict []byte)
	Write(b []byte)
	Close()
	Stop()
}

// pieceTokens is the tokens a whole-chunk encoder hands its block writer
// at a time (maxFlateBlockTokens): go1.27's levels 7-9 (style 3) 32768,
// go1.8-1.26's levels 2-9 (style 4) 16384.
func pieceTokens(style int) int {
	if style == 3 {
		return 1 << 15
	}
	return 1 << 14
}

// lazyEnc is a compressor simulated over a chunk at once, the window
// primed in as NewWriterDict would: its tokens and where its pieces end.
// Analysis and rebuild both hold the chunk's plain text.
type lazyEnc struct {
	toks   []gzip.Token
	starts []int // toks' positions
	cuts   []int // where the pieces end
	piece  int   // tokens per piece
}

// newLazyEnc simulates g over buf[window:]. each, if set, sees every token
// as simulated, and stops the simulation by returning true.
func newLazyEnc(g *goTable, buf []byte, window int, each func(pos int, t gzip.Token) bool) *lazyEnc {
	e := &lazyEnc{piece: pieceTokens(g.Style)}
	pos := window
	var z simulator
	tok := func(l, d int) {
		t := gzip.LiteralToken(buf[pos])
		if l != 0 {
			t = gzip.MatchToken(l, d)
		}
		if each != nil {
			if each(pos, t) {
				z.Stop()
			}
		} else {
			e.toks, e.starts = append(e.toks, t), append(e.starts, pos)
		}
		pos += core.TokenLen(t)
	}
	end := func() { e.cuts = append(e.cuts, pos) }
	if g.Style == 3 {
		z = goflate.NewLazy(g.Level, tok, end)
	} else {
		z = goflateclassic.New(g.Level, tok, end)
	}
	z.Prime(buf[:window])
	z.Write(buf[window:])
	z.Close()
	return e
}

func (e *lazyEnc) block(buf []byte, start, end int, dst []gzip.Token) ([]gzip.Token, bool) {
	for i := sort.SearchInts(e.starts, start); i < len(e.starts) && e.starts[i] < end; i++ {
		dst = append(dst, e.toks[i])
	}
	return dst, true
}

// size is the plain text up to the next piece's end.
func (e *lazyEnc) size(pos int) int {
	if j := sort.SearchInts(e.cuts, pos+1); j < len(e.cuts) {
		return e.cuts[j] - pos
	}
	return pieceBytes
}

// cut is the plain text of toks' first piece's worth.
func (e *lazyEnc) cut(toks []gzip.Token, _ int) int {
	n := 0
	for _, t := range toks[:min(len(toks), e.piece)] {
		n += core.TokenLen(t)
	}
	return n
}
