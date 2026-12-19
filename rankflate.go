// Package rankflate turns a raw deflate stream into its plain text plus
// side information, and rebuilds the exact original bits from the two.
//
// A predictor fed only plain text (hash chains over 3-byte prefixes, a
// zlib-like lazy rule) guesses each token; the side information range-codes
// how the stream differs from the guesses. Streams are cut into chunks at
// block boundaries; each chunk needs only the 32 KiB of plain text before it,
// so chunks analyze and rebuild independently.
package rankflate

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

// Version is the format of the side information and the index, the first
// byte of each chunk's side information and of an encoded Index. It is
// frozen: side information and indexes written at Version V rebuild with
// every later release that still claims V (testdata/golden holds vectors
// TestGolden checks). A release that cannot keep that promise bumps it.
const Version = 1

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// A chunk's side information:
//
//	byte    Version
//	uvarint K, MaxLazy, GoodLength, NiceLength, MaxInsert, TooFar, MaxDist, Hash,
//	        MinLength, EarlyExit; or, for another model, 0, Model, Table
//	byte    lead bits: the chunk's first bit's offset in its byte
//	byte    those bits, which the chunk before wrote: the chunk completes the
//	        byte and owns it
//	uint32  CRC-32C of the bytes the chunk owns, LE
//	uint32  CRC-32C of the chunk's plain text, LE
//	...     range-coded blocks
//
// A chunk owns the stream's bytes from the one holding its first bit up to,
// not including, the one holding its last bit's successor, which the next
// chunk owns; a chunk ending with the final block also owns the bits after
// it up to the byte boundary.

type header struct {
	p              Params
	lead, leadBits uint8
	crc, plainCRC  uint32
}

func appendHeader(dst []byte, h header) []byte {
	p := h.p
	dst = append(dst, Version)
	if p.Model != 0 {
		dst = append(dst, 0)
		dst = binary.AppendUvarint(dst, uint64(p.Model))
		dst = binary.AppendUvarint(dst, uint64(p.Table))
	} else {
		for _, v := range []int{p.K, p.MaxLazy, p.GoodLength, p.NiceLength, p.MaxInsert, p.TooFar, p.MaxDist, p.Hash, p.MinLength, p.EarlyExit} {
			dst = binary.AppendUvarint(dst, uint64(v))
		}
	}
	dst = append(dst, h.leadBits, h.lead)
	dst = binary.LittleEndian.AppendUint32(dst, h.crc)
	return binary.LittleEndian.AppendUint32(dst, h.plainCRC)
}

func parseHeader(side []byte) (h header, rest []byte, err error) {
	if len(side) == 0 {
		return h, nil, errSide
	}
	if side[0] != Version {
		return h, nil, fmt.Errorf("rankflate: side information version %d, want %d", side[0], Version)
	}
	side = side[1:]
	next := func() (int, bool) {
		v, n := binary.Uvarint(side)
		if n <= 0 || v > 1<<20 {
			return 0, false
		}
		side = side[n:]
		return int(v), true
	}
	vals := make([]int, 10)
	ok := true
	if vals[0], ok = next(); !ok {
		return h, nil, errSide
	}
	if vals[0] == 0 {
		// K is never 0 in the zlib family: 0 escapes to a model and its variant.
		var m, t int
		if m, ok = next(); ok {
			t, ok = next()
		}
		if !ok || m == 0 {
			return h, nil, errSide
		}
		h.p = Params{Model: m, Table: t}
	} else {
		for i := 1; i < len(vals) && ok; i++ {
			vals[i], ok = next()
		}
		if !ok {
			return h, nil, errSide
		}
		h.p = Params{K: vals[0], MaxLazy: vals[1], GoodLength: vals[2], NiceLength: vals[3], MaxInsert: vals[4], TooFar: vals[5], MaxDist: vals[6], Hash: vals[7], MinLength: vals[8], EarlyExit: vals[9]}
	}
	if len(side) < 10 || side[0] > 7 || side[1]>>side[0] != 0 {
		return h, nil, errSide
	}
	h.leadBits, h.lead = side[0], side[1]
	h.crc, h.plainCRC = binary.LittleEndian.Uint32(side[2:]), binary.LittleEndian.Uint32(side[6:])
	return h, side[10:], nil
}

var errStop = errors.New("stop")

// maxScan bounds the plain text Detect reads looking for Huffman blocks.
const maxScan = 64 << 20

// parsed is a chunk's blocks and plain text, with the window before it.
type parsed struct {
	blocks   []blk
	toks     []gzip.Token // the blocks' compact tokens
	buf      []byte       // window, then plain text
	window   int
	trailing uint8 // bits after the final block, if the chunk ends with it
	tbits    uint8
	endBit   int64
}

// parseChunk reads blocks from startBit up to endBit (or, with endBit < 0,
// until the plain text in Huffman blocks passes limit bytes, all the plain
// text passes maxScan, or the final block; limit < 0 means the final block).
// Detect samples this way: a stream can open with megabytes of stored
// blocks, which say nothing of the encoder.
func parseChunk(r io.ReaderAt, size, startBit, endBit int64, window []byte, limit int) (*parsed, error) {
	window = window[len(window)-min(len(window), windowSize):]
	pc := newParsed(window, 0)
	huff := 0
	end, tr, tbits, err := gzip.ParseBlocks(r, size, startBit, window, func(b *gzip.Block, plain []byte) error {
		if endBit >= 0 && b.EndBit > endBit {
			return fmt.Errorf("rankflate: block %d-%d crosses end bit %d", b.StartBit, b.EndBit, endBit)
		}
		pc.add(b, plain)
		if b.Type != 0 {
			huff += len(plain)
		}
		if !b.Final && (b.EndBit == endBit || endBit < 0 && limit >= 0 && (huff >= limit || len(pc.buf)-pc.window >= maxScan)) {
			return errStop
		}
		return nil
	})
	if err == errStop {
		err = nil
	} else if err == nil {
		pc.trailing, pc.tbits = tr, tbits
	}
	if err != nil {
		return nil, err
	}
	pc.endBit = end
	if endBit >= 0 && end != endBit {
		return nil, fmt.Errorf("rankflate: blocks end at bit %d, not %d", end, endBit)
	}
	return pc, nil
}

// encode codes a parsed chunk's blocks; fitting skips the headers, which
// cost the same whatever the parameters; check is model.check.
func encode(p Params, pc *parsed, st *Stats, fitting, check bool) ([]byte, error) {
	c := newEncoder(nil, st)
	m := newModel(p, c, pc.buf, pc.window)
	defer m.f.release()
	m.fitting, m.check = fitting, check
	c.cat = catBlock
	c.gamma(m.gCount, uint32(len(pc.blocks)))
	pos := pc.window
	var toks []gzip.Token
	for k := range pc.blocks {
		b := pc.blocks[k]
		n := b.plainLen()
		if pos+n > len(pc.buf) {
			return nil, fmt.Errorf("rankflate: block %d overruns the plain text", k)
		}
		toks = b.expand(toks[:0], pc.buf[pos:pos+n])
		b.tokens = toks
		if err := m.codeBlock(&b, b.padBits); err != nil {
			return nil, err
		}
		pos += n
	}
	if n := len(pc.blocks); n > 0 && pc.blocks[n-1].final {
		m.codeTrailing(pc.trailing, pc.tbits)
	}
	return c.finish(), nil
}

// plainLen is the plain text the block holds.
func (b *blk) plainLen() int {
	if b.typ == 0 {
		return int(b.len)
	}
	n := 0
	for _, t := range b.ctoks {
		n += tokenLen(t)
	}
	return n
}

// litRun is, in a parsed block's compact tokens, a run of literals, their
// count in the low bits: the bytes are the plain text's, and literal-heavy
// text would otherwise cost 4 bytes of tokens per byte.
const litRun gzip.Token = 1 << 29

// tokenLen is the plain text a compact token covers.
func tokenLen(t gzip.Token) int {
	switch {
	case t&litRun != 0:
		return int(t &^ litRun)
	case t.IsMatch():
		l, _ := t.Match()
		return l
	}
	return 1
}

// expand appends the block's tokens, its plain text from plain, to dst.
func (b *blk) expand(dst []gzip.Token, plain []byte) []gzip.Token {
	pos := 0
	for _, t := range b.ctoks {
		if t&litRun == 0 {
			dst = append(dst, t)
			pos += tokenLen(t)
			continue
		}
		for _, c := range plain[pos : pos+int(t&^litRun)] {
			dst = append(dst, gzip.LiteralToken(c))
		}
		pos += int(t &^ litRun)
	}
	return dst
}

// newParsed returns an empty chunk after window (its last 32 KiB), with
// room for about size bytes of plain text.
func newParsed(window []byte, size int) *parsed {
	window = window[len(window)-min(len(window), windowSize):]
	buf := make([]byte, 0, len(window)+size+size/4)
	return &parsed{buf: append(buf, window...), window: len(window)}
}

// release drops the chunk's buffers: pooling them cost memory, not CPU.
func (pc *parsed) release() { pc.buf, pc.toks, pc.blocks = nil, nil, nil }

// add copies what the model needs of a parsed block, and its plain text.
func (pc *parsed) add(b *gzip.Block, plain []byte) {
	nb := blk{final: b.Final, typ: b.Type, pad: b.Pad, padBits: b.PadBits, len: b.Len, end: b.EndBit}
	if b.Type == 2 {
		nb.header, nb.headerBits = bytes.Clone(b.Header), b.HeaderBits
	}
	if b.Type != 0 {
		s := len(pc.toks)
		pc.toks = compact(pc.toks, b.Tokens[:len(b.Tokens)-1])
		nb.ctoks = pc.toks[s:len(pc.toks):len(pc.toks)]
	}
	pc.blocks = append(pc.blocks, nb)
	pc.buf = append(pc.buf, plain...)
}

// compact appends toks to dst with each run of literals as one litRun.
func compact(dst, toks []gzip.Token) []gzip.Token {
	run := 0
	for _, t := range toks {
		if t.IsLiteral() {
			run++
			continue
		}
		if run > 0 {
			dst, run = append(dst, litRun|gzip.Token(run)), 0
		}
		dst = append(dst, t)
	}
	if run > 0 {
		dst = append(dst, litRun|gzip.Token(run))
	}
	return dst
}
