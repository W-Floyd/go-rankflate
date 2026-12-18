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

// Version is the side information's format, its first byte.
const Version = 1

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// side information layout:
//
//	byte    Version
//	uvarint K, MaxLazy, GoodLength, NiceLength, MaxInsert, TooFar, MaxDist, Hash,
//	        MinLength, EarlyExit
//	byte    the first block's bit offset in its byte
//	uint32  CRC-32C of the chunk's bits, LE, the first byte's lower bits and
//	        the last byte's upper bits not the chunk's zero
//	...     range-coded blocks

func appendHeader(dst []byte, p Params, lead uint8, crc uint32) []byte {
	dst = append(dst, Version)
	for _, v := range []int{p.K, p.MaxLazy, p.GoodLength, p.NiceLength, p.MaxInsert, p.TooFar, p.MaxDist, p.Hash, p.MinLength, p.EarlyExit} {
		dst = binary.AppendUvarint(dst, uint64(v))
	}
	dst = append(dst, lead)
	return binary.LittleEndian.AppendUint32(dst, crc)
}

func parseHeader(side []byte) (p Params, lead uint8, crc uint32, rest []byte, err error) {
	if len(side) == 0 {
		return p, 0, 0, nil, errSide
	}
	if side[0] != Version {
		return p, 0, 0, nil, fmt.Errorf("rankflate: side information version %d, want %d", side[0], Version)
	}
	side = side[1:]
	vals := make([]int, 10)
	for i := range vals {
		v, n := binary.Uvarint(side)
		if n <= 0 || v > 1<<20 {
			return p, 0, 0, nil, errSide
		}
		vals[i], side = int(v), side[n:]
	}
	p = Params{vals[0], vals[1], vals[2], vals[3], vals[4], vals[5], vals[6], vals[7], vals[8], vals[9]}
	if len(side) < 5 || side[0] > 7 {
		return p, 0, 0, nil, errSide
	}
	return p, side[0], binary.LittleEndian.Uint32(side[1:]), side[5:], nil
}

var errStop = errors.New("stop")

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
// until the plain text passes limit bytes or the final block).
func parseChunk(r io.ReaderAt, size, startBit, endBit int64, window []byte, limit int) (*parsed, error) {
	window = window[len(window)-min(len(window), windowSize):]
	pc := &parsed{window: len(window)}
	pc.buf = append(pc.buf, window...)
	end, tr, tbits, err := gzip.ParseBlocks(r, size, startBit, window, func(b *gzip.Block, plain []byte) error {
		if endBit >= 0 && b.EndBit > endBit {
			return fmt.Errorf("rankflate: block %d-%d crosses end bit %d", b.StartBit, b.EndBit, endBit)
		}
		nb := blk{final: b.Final, typ: b.Type, pad: b.Pad, padBits: b.PadBits, len: b.Len}
		if b.Type == 2 {
			nb.header, nb.headerBits = bytes.Clone(b.Header), b.HeaderBits
		}
		if b.Type != 0 {
			nb.tokens = append([]gzip.Token(nil), b.Tokens[:len(b.Tokens)-1]...)
		}
		pc.blocks = append(pc.blocks, nb)
		pc.buf = append(pc.buf, plain...)
		if !b.Final && (b.EndBit == endBit || endBit < 0 && len(pc.buf)-pc.window >= limit) {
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
// cost the same whatever the parameters.
func encode(p Params, pc *parsed, st *Stats, fitting bool) ([]byte, error) {
	c := newEncoder(nil, st)
	m := newModel(p, c, pc.buf, pc.window)
	m.fitting = fitting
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
