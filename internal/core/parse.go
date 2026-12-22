package core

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
type Parsed struct {
	Blocks   []Block
	toks     []gzip.Token // the blocks' compact tokens
	Buf      []byte       // window, then plain text
	Window   int
	trailing uint8 // bits after the final block, if the chunk ends with it
	tbits    uint8
	endBit   int64
}

// parseChunk reads blocks from startBit up to endBit (or, with endBit < 0,
// until the plain text in Huffman blocks passes limit bytes, all the plain
// text passes maxScan, or the final block; limit < 0 means the final block).
// Detect samples this way: a stream can open with megabytes of stored
// blocks, which say nothing of the encoder.
func ParseChunk(r io.ReaderAt, size, startBit, endBit int64, window []byte, limit int) (*Parsed, error) {
	window = window[len(window)-min(len(window), WindowSize):]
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
		if !b.Final && (b.EndBit == endBit || endBit < 0 && limit >= 0 && (huff >= limit || len(pc.Buf)-pc.Window >= maxScan)) {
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
func (b *Block) PlainLen() int {
	if b.Typ == 0 {
		return int(b.Len)
	}
	n := 0
	for _, t := range b.Ctoks {
		n += TokenLen(t)
	}
	return n
}

// litRun is, in a parsed block's compact tokens, a run of literals, their
// count in the low bits: the bytes are the plain text's, and literal-heavy
// text would otherwise cost 4 bytes of tokens per byte.
const LitRun gzip.Token = 1 << 29

// tokenLen is the plain text a compact token covers.
func TokenLen(t gzip.Token) int {
	switch {
	case t&LitRun != 0:
		return int(t &^ LitRun)
	case t.IsMatch():
		l, _ := t.Match()
		return l
	}
	return 1
}

// expand appends the block's tokens, its plain text from plain, to dst.
func (b *Block) Expand(dst []gzip.Token, plain []byte) []gzip.Token {
	pos := 0
	for _, t := range b.Ctoks {
		if t&LitRun == 0 {
			dst = append(dst, t)
			pos += TokenLen(t)
			continue
		}
		for _, c := range plain[pos : pos+int(t&^LitRun)] {
			dst = append(dst, gzip.LiteralToken(c))
		}
		pos += int(t &^ LitRun)
	}
	return dst
}

// newParsed returns an empty chunk after window (its last 32 KiB), with
// room for about size bytes of plain text.
func newParsed(window []byte, size int) *Parsed {
	window = window[len(window)-min(len(window), WindowSize):]
	buf := make([]byte, 0, len(window)+size+size/4)
	return &Parsed{Buf: append(buf, window...), Window: len(window)}
}

// release drops the chunk's buffers: pooling them cost memory, not CPU.
func (pc *Parsed) release() { pc.Buf, pc.toks, pc.Blocks = nil, nil, nil }

// add copies what the model needs of a parsed block, and its plain text.
func (pc *Parsed) add(b *gzip.Block, plain []byte) {
	nb := Block{Final: b.Final, Typ: b.Type, pad: b.Pad, padBits: b.PadBits, Len: b.Len, end: b.EndBit}
	if b.Type == 2 {
		nb.Header, nb.headerBits = bytes.Clone(b.Header), b.HeaderBits
	}
	if b.Type != 0 {
		s := len(pc.toks)
		pc.toks = compact(pc.toks, b.Tokens[:len(b.Tokens)-1])
		nb.Ctoks = pc.toks[s:len(pc.toks):len(pc.toks)]
	}
	pc.Blocks = append(pc.Blocks, nb)
	pc.Buf = append(pc.Buf, plain...)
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
			dst, run = append(dst, LitRun|gzip.Token(run)), 0
		}
		dst = append(dst, t)
	}
	if run > 0 {
		dst = append(dst, LitRun|gzip.Token(run))
	}
	return dst
}

// prefix returns the start of the chunk holding at least n bytes of plain
// text in Huffman blocks, or all of it. It may end inside a block, whose
// tokens it truncates: for fitting only, which skips headers.
func (pc *Parsed) Prefix(n int) *Parsed {
	pos, huff := pc.Window, 0
	for k, b := range pc.Blocks {
		if b.Typ == 0 {
			pos += int(b.Len)
			continue
		}
		for i, t := range b.Ctoks {
			l := TokenLen(t)
			if t&LitRun != 0 && huff+l > n {
				l = max(1, n-huff) // a run is cut where the prefix ends
				t = LitRun | gzip.Token(l)
			}
			pos += l
			huff += l
			if huff >= n && (k+1 < len(pc.Blocks) || i+1 < len(b.Ctoks) || t != b.Ctoks[i]) {
				v := *pc
				cut := b
				cut.Ctoks = append(slices.Clone(b.Ctoks[:i]), t)
				cut.Final, cut.end = false, -1
				v.Blocks = append(slices.Clone(pc.Blocks[:k]), cut)
				v.Buf, v.tbits, v.endBit = pc.Buf[:pos], 0, -1
				return &v
			}
		}
	}
	return pc
}

// Cut says whether pc's last block is one Prefix may have cut short.
func (pc *Parsed) Cut() bool { return pc.endBit < 0 }

// ownedEnd is the byte after the last the chunk owns.
func (pc *Parsed) ownedEnd() int64 { return (pc.endBit + int64(pc.tbits)) >> 3 }

// counts are the chunk's plain text, that of it in stored blocks, and the
// byte its stream ends at; a final chunk's trailing bits must be set first.
func (pc *Parsed) counts() (plain, stored, ownedEnd int64) {
	for _, b := range pc.Blocks {
		if b.Typ == 0 {
			stored += int64(b.Len)
		}
	}
	return int64(len(pc.Buf) - pc.Window), stored, pc.ownedEnd()
}

// final reports whether the chunk ends the stream.
func (pc *Parsed) final() bool { return len(pc.Blocks) > 0 && pc.Blocks[len(pc.Blocks)-1].Final }
