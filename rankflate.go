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
//	        MinLength, EarlyExit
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
	for _, v := range []int{p.K, p.MaxLazy, p.GoodLength, p.NiceLength, p.MaxInsert, p.TooFar, p.MaxDist, p.Hash, p.MinLength, p.EarlyExit} {
		dst = binary.AppendUvarint(dst, uint64(v))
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
	vals := make([]int, 10)
	for i := range vals {
		v, n := binary.Uvarint(side)
		if n <= 0 || v > 1<<20 {
			return h, nil, errSide
		}
		vals[i], side = int(v), side[n:]
	}
	h.p = Params{vals[0], vals[1], vals[2], vals[3], vals[4], vals[5], vals[6], vals[7], vals[8], vals[9]}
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
	buf      []byte // window, then plain text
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
	pc := &parsed{window: len(window)}
	pc.buf = append(pc.buf, window...)
	huff := 0
	end, tr, tbits, err := gzip.ParseBlocks(r, size, startBit, window, func(b *gzip.Block, plain []byte) error {
		if endBit >= 0 && b.EndBit > endBit {
			return fmt.Errorf("rankflate: block %d-%d crosses end bit %d", b.StartBit, b.EndBit, endBit)
		}
		nb := blockOf(b)
		pc.blocks = append(pc.blocks, nb)
		pc.buf = append(pc.buf, plain...)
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
	m.fitting, m.check = fitting, check
	c.cat = catBlock
	c.gamma(m.gCount, uint32(len(pc.blocks)))
	for k := range pc.blocks {
		b := &pc.blocks[k]
		if err := m.codeBlock(b, b.padBits); err != nil {
			return nil, err
		}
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
	for _, t := range b.tokens {
		if l, _ := t.Match(); t.IsMatch() {
			n += l
		} else {
			n++
		}
	}
	return n
}

// blockOf copies what the model needs of a parsed block.
func blockOf(b *gzip.Block) blk {
	nb := blk{final: b.Final, typ: b.Type, pad: b.Pad, padBits: b.PadBits, len: b.Len, end: b.EndBit}
	if b.Type == 2 {
		nb.header, nb.headerBits = bytes.Clone(b.Header), b.HeaderBits
	}
	if b.Type != 0 {
		// Capacity for end-of-block, which emitting appends.
		t := append([]gzip.Token(nil), b.Tokens...)
		nb.tokens = t[:len(t)-1]
	}
	return nb
}
