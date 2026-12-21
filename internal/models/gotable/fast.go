package gotable

import (
	"math/bits"

	"github.com/W-Floyd/go-rankflate/internal/core"
	"github.com/W-Floyd/go-rankflate/internal/models/gotable/goflate"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// goTable are the parameters of the Go compress/flate fast encoders'
// single-table family: one candidate per hash entry, a skipping scan, and
// blocks of at most 65535 input bytes, each encoded on its own with the
// table kept across them.
type goTable struct {
	// Style 0 is the original BestSpeed encoder (hash of 4 bytes, entries
	// holding the bytes, one probe per step, no backward extension); 1 is
	// the newer one (hash of Bytes bytes, two probes per step, backward
	// extension, matches longer than 258 as several tokens); 2 is
	// compress/flate's own encoder for Level (2-6), vendored in goflate,
	// the other fields unused; 3 its levels 7-9
	// (deflateLazy), whose pieces end at 32768 tokens; 4 go1.8-1.26's
	// levels 2-9 (deflate, vendored in goflateclassic), 16384 tokens.
	Style      int
	Level      int
	TableBits  int
	Bytes      int // hashed bytes, 4..8
	Skip       int // log2 of the bytes scanned before the step grows
	Every      int // style 1: the step's base
	MaxOffset  int // farthest match
	multiplier uint64
}

// goTables are the registered table-family encoders, by Params.Table.
var goTables = []goTable{
	{Style: 1, Level: 1, TableBits: 15, Bytes: 5, Skip: 5, Every: 2, MaxOffset: 1 << 15, multiplier: 889523592379},
	{Style: 0, Level: 1, TableBits: 14, Bytes: 4, Skip: 5, Every: 1, MaxOffset: 1 << 15, multiplier: 0x1e35a7bd},
	// Levels 2-9 at their own Table.
	{Style: 2, Level: 2},
	{Style: 2, Level: 3},
	{Style: 2, Level: 4},
	{Style: 2, Level: 5},
	{Style: 2, Level: 6},
	{Style: 3, Level: 7},
	{Style: 3, Level: 8},
	{Style: 3, Level: 9},
	// go1.8-1.26's levels 2-9 at Table = level + 8.
	{Style: 4, Level: 2},
	{Style: 4, Level: 3},
	{Style: 4, Level: 4},
	{Style: 4, Level: 5},
	{Style: 4, Level: 6},
	{Style: 4, Level: 7},
	{Style: 4, Level: 8},
	{Style: 4, Level: 9},
}

// A pieceEncoder simulates an encoder piece by piece: what the writer
// hands its block writer at once.
type pieceEncoder interface {
	// block simulates the encoder on buf[start:end], the piece after
	// those it was given, and appends its tokens to dst. matched is false
	// when it found no match, which the writer stores.
	block(buf []byte, start, end int, dst []gzip.Token) (toks []gzip.Token, matched bool)
	// size is the plain text of the piece the encoder makes at pos.
	size(pos int) int
	// cut is the plain text of the first piece of toks, at pos.
	cut(toks []gzip.Token, pos int) int
}

// pieceBytes is the fast encoders' piece: an input block of at most
// 65535 bytes (maxStoreBlockSize).
const pieceBytes = 65535

// bytePieces are pieces of pieceBytes of input.
type bytePieces struct{}

func (bytePieces) size(int) int { return pieceBytes }

// cut is the longest prefix of toks of at most pieceBytes, whole tokens.
func (bytePieces) cut(toks []gzip.Token, _ int) int {
	n := 0
	for _, t := range toks {
		l := core.TokenLen(t)
		if n+l > pieceBytes {
			break
		}
		n += l
	}
	return n
}

// stdEnc runs compress/flate's encoder for a level (goflate).
type stdEnc struct {
	bytePieces
	e *goflate.Encoder
}

func (s stdEnc) block(buf []byte, start, end int, dst []gzip.Token) ([]gzip.Token, bool) {
	pos := start
	n := s.e.Block(buf[start:end], func(l, d int) {
		if l == 0 {
			dst = append(dst, gzip.LiteralToken(buf[pos]))
			pos++
			return
		}
		dst = append(dst, gzip.MatchToken(l, d))
		pos += l
	})
	return dst, n != 0
}

func (g *goTable) hash(u uint64) uint32 {
	if g.Style == 0 {
		return uint32(uint32(u)*uint32(g.multiplier)) >> (32 - g.TableBits)
	}
	return uint32(((u << (64 - 8*uint(g.Bytes))) * g.multiplier) >> (64 - g.TableBits))
}

// goEnc is a table-family encoder's state: entries are positions in buf
// plus one, zero for none.
type goEnc struct {
	bytePieces
	g     *goTable
	table []int32
	// style 0 keeps the bytes of the entry's position.
	val []uint32
}

// newEncoder returns g's encoder at buf[window:], its state rebuilt from
// the window before: approximately, the coder coding the deviations.
func newEncoder(g *goTable, buf []byte, window int) pieceEncoder {
	var e pieceEncoder
	switch g.Style {
	case 3, 4:
		return newLazyEnc(g, buf, window, nil)
	case 2:
		e = stdEnc{e: goflate.NewEncoder(g.Level)}
	default:
		e = newGoEnc(g)
	}
	var sink []gzip.Token
	for s := 0; s < window; s += pieceBytes {
		sink, _ = e.block(buf, s, min(window, s+pieceBytes), sink[:0])
	}
	return e
}

func newGoEnc(g *goTable) *goEnc {
	e := &goEnc{g: g, table: make([]int32, 1<<g.TableBits)}
	if g.Style == 0 {
		e.val = make([]uint32, 1<<g.TableBits)
	}
	return e
}

// matchRun is the common length of buf[s:end] and buf[t:], at most limit.
func matchRun(buf []byte, s, t, end int) int {
	n := 0
	for end-s-n >= 8 {
		d := core.Le64(buf, s+n) ^ core.Le64(buf, t+n)
		if d != 0 {
			return n + bits.TrailingZeros64(d)>>3
		}
		n += 8
	}
	for s+n < end && buf[s+n] == buf[t+n] {
		n++
	}
	return n
}

// block simulates the encoder on the block buf[start:end] and appends its
// tokens to dst. matched is false when it found no match, which the
// encoder's callers treat as "store the block".
func (e *goEnc) block(buf []byte, start, end int, dst []gzip.Token) ([]gzip.Token, bool) {
	if e.g.Style == 0 {
		return e.blockOld(buf, start, end, dst)
	}
	return e.blockNew(buf, start, end, dst)
}

func lits(dst []gzip.Token, b []byte) []gzip.Token {
	for _, c := range b {
		dst = append(dst, gzip.LiteralToken(c))
	}
	return dst
}

// blockNew follows the newer encoder's level 1 step for step.
func (e *goEnc) blockNew(buf []byte, start, end int, dst []gzip.Token) ([]gzip.Token, bool) {
	const inputMargin = 12 - 1
	g := e.g
	if end-start < 1+1+inputMargin {
		return lits(dst, buf[start:end]), false
	}
	maxOff := g.MaxOffset
	n0 := len(dst)
	sLimit := end - inputMargin
	s := start
	nextEmit := start
	cv := core.Le64(buf, s)
	var matched bool
	pos := func(p int) int32 { return int32(p + 1) }
	for {
		nextS := s
		var candidate int32
		var t int
		for {
			nextHash := g.hash(cv)
			candidate = e.table[nextHash]
			nextS = s + g.Every + (s-nextEmit)>>uint(g.Skip)
			if nextS > sLimit {
				goto emitRemainder
			}
			now := core.Le64(buf, nextS)
			e.table[nextHash] = pos(s)
			nextHash = g.hash(now)
			t = int(candidate) - 1
			if candidate != 0 && s-t < maxOff && uint32(cv) == core.Le32(buf, t) {
				e.table[nextHash] = pos(nextS)
				break
			}
			cv = now
			s = nextS
			nextS++
			candidate = e.table[nextHash]
			now >>= 8
			e.table[nextHash] = pos(s)
			t = int(candidate) - 1
			if candidate != 0 && s-t < maxOff && uint32(cv) == core.Le32(buf, t) {
				e.table[nextHash] = pos(nextS)
				break
			}
			cv = now
			s = nextS
		}
		for {
			l := matchRun(buf, s+4, t+4, end) + 4
			for t > 0 && s > nextEmit && buf[t-1] == buf[s-1] {
				s--
				t--
				l++
			}
			if nextEmit < s {
				dst = lits(dst, buf[nextEmit:s])
			}
			d := s - t
			for xl := l; xl > 0; {
				m := xl
				if m > 258 {
					if m > 258+3 {
						m = 258
					} else {
						m = 258 - 3
					}
				}
				xl -= m
				dst = append(dst, gzip.MatchToken(m, d))
			}
			matched = true
			s += l
			nextEmit = s
			if nextS >= s {
				s = nextS + 1
			}
			if s >= sLimit {
				if s+l+8 < end {
					e.table[g.hash(core.Le64(buf, s))] = pos(s)
				}
				goto emitRemainder
			}
			x := core.Le64(buf, s-2)
			o := s - 2
			e.table[g.hash(x)] = pos(o)
			x >>= 16
			currHash := g.hash(x)
			candidate = e.table[currHash]
			e.table[currHash] = pos(o + 2)
			t = int(candidate) - 1
			if candidate == 0 || s-t > maxOff || uint32(x) != core.Le32(buf, t) {
				cv = x >> 8
				s++
				break
			}
		}
	}
emitRemainder:
	if nextEmit < end {
		if len(dst) == n0 {
			return dst, false
		}
		dst = lits(dst, buf[nextEmit:end])
	}
	return dst, matched
}

// blockOld follows the original BestSpeed encoder. Its table entries hold
// the bytes at the position, as the encoder's do; a block's matches may
// start in the previous one.
func (e *goEnc) blockOld(buf []byte, start, end int, dst []gzip.Token) ([]gzip.Token, bool) {
	const inputMargin = 16 - 1
	g := e.g
	if end-start < 1+1+inputMargin {
		return lits(dst, buf[start:end]), false
	}
	sLimit := end - inputMargin
	nextEmit := start
	s := start
	cv := core.Le32(buf, s)
	nextHash := g.hash(uint64(cv))
	matched := false
	for {
		skip := 32
		nextS := s
		var cand int32
		var candVal uint32
		for {
			s = nextS
			between := skip >> 5
			nextS = s + between
			skip += between
			if nextS > sLimit {
				goto emitRemainder
			}
			cand, candVal = e.table[nextHash], e.val[nextHash]
			now := core.Le32(buf, nextS)
			e.table[nextHash], e.val[nextHash] = int32(s+1), cv
			nextHash = g.hash(uint64(now))
			if cand == 0 || s-(int(cand)-1) > g.MaxOffset || cv != candVal {
				cv = now
				continue
			}
			break
		}
		dst = lits(dst, buf[nextEmit:s])
		for {
			s += 4
			t := int(cand) - 1 + 4
			// The match may not run past the block or 258 bytes in all.
			lim := min(end, s+core.MaxMatch-4)
			l := matchRun(buf, s, t, lim)
			dst = append(dst, gzip.MatchToken(l+4, s-t))
			matched = true
			s += l
			nextEmit = s
			if s >= sLimit {
				goto emitRemainder
			}
			x := core.Le64(buf, s-1)
			e.table[g.hash(uint64(uint32(x)))], e.val[g.hash(uint64(uint32(x)))] = int32(s-1+1), uint32(x)
			x >>= 8
			ch := g.hash(uint64(uint32(x)))
			cand, candVal = e.table[ch], e.val[ch]
			e.table[ch], e.val[ch] = int32(s+1), uint32(x)
			if cand == 0 || s-(int(cand)-1) > g.MaxOffset || uint32(x) != candVal {
				cv = uint32(x >> 8)
				nextHash = g.hash(uint64(cv))
				s++
				break
			}
		}
	}
emitRemainder:
	if nextEmit < end {
		dst = lits(dst, buf[nextEmit:end])
	}
	return dst, matched
}
