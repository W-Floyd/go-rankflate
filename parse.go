package rankflate

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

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

// prefix returns the start of the chunk holding at least n bytes of plain
// text in Huffman blocks, or all of it. It may end inside a block, whose
// tokens it truncates: for fitting only, which skips headers.
func (pc *parsed) prefix(n int) *parsed {
	pos, huff := pc.window, 0
	for k, b := range pc.blocks {
		if b.typ == 0 {
			pos += int(b.len)
			continue
		}
		for i, t := range b.ctoks {
			l := tokenLen(t)
			if t&litRun != 0 && huff+l > n {
				l = max(1, n-huff) // a run is cut where the prefix ends
				t = litRun | gzip.Token(l)
			}
			pos += l
			huff += l
			if huff >= n && (k+1 < len(pc.blocks) || i+1 < len(b.ctoks) || t != b.ctoks[i]) {
				v := *pc
				cut := b
				cut.ctoks = append(slices.Clone(b.ctoks[:i]), t)
				cut.final, cut.end = false, -1
				v.blocks = append(slices.Clone(pc.blocks[:k]), cut)
				v.buf, v.tbits, v.endBit = pc.buf[:pos], 0, -1
				return &v
			}
		}
	}
	return pc
}

// ownedEnd is the byte after the last the chunk owns.
func (pc *parsed) ownedEnd() int64 { return (pc.endBit + int64(pc.tbits)) >> 3 }
