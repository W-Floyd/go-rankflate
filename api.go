package rankflate

import (
	"errors"
	"fmt"
	"hash/crc32"
	"io"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

// Analyze reads a chunk: the deflate blocks from startBit to endBit, both
// block boundaries, of the raw deflate stream in r (size bytes), with window
// the plain text before startBit (its last 32 KiB is used). It returns the
// chunk's side information and writes its plain text to plain.
//
// If the chunk's last block is the final block, the chunk also holds the
// bits after it up to the byte boundary.
func Analyze(p Params, r io.ReaderAt, size, startBit, endBit int64, window []byte, plain io.Writer) ([]byte, error) {
	side, pc, err := analyze(p, r, size, startBit, endBit, window, nil)
	if err != nil {
		return nil, err
	}
	if _, err := plain.Write(pc.buf[pc.window:]); err != nil {
		return nil, err
	}
	return side, nil
}

func analyze(p Params, r io.ReaderAt, size, startBit, endBit int64, window []byte, st *Stats) ([]byte, *parsed, error) {
	if !p.valid() {
		return nil, nil, fmt.Errorf("rankflate: invalid params %v", p)
	}
	if endBit <= startBit || endBit > size*8 {
		return nil, nil, fmt.Errorf("rankflate: bits %d-%d outside the stream", startBit, endBit)
	}
	pc, err := parseChunk(r, size, startBit, endBit, window, 0)
	if err != nil {
		return nil, nil, err
	}
	crc, err := sourceCRC(r, startBit, pc.endBit+int64(pc.tbits))
	if err != nil {
		return nil, nil, err
	}
	payload, err := encode(p, pc, st, false)
	if err != nil {
		return nil, nil, err
	}
	side := appendHeader(make([]byte, 0, len(payload)+16), p, uint8(startBit&7), crc)
	return append(side, payload...), pc, nil
}

// sourceCRC checksums the stream's bits from start to end as Rebuild writes
// them: the bits outside the range in the first and last bytes zero.
func sourceCRC(r io.ReaderAt, start, end int64) (uint32, error) {
	first, last := start>>3, (end+7)>>3
	buf := make([]byte, min(last-first, 1<<20))
	crc := uint32(0)
	for off := first; off < last; {
		n := min(int64(len(buf)), last-off)
		b := buf[:n]
		if k, err := r.ReadAt(b, off); int64(k) < n {
			if err == nil || err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		if off == first {
			b[0] &^= 1<<(start&7) - 1
		}
		if off+n == last && end&7 != 0 {
			b[n-1] &= 1<<(end&7) - 1
		}
		crc = crc32.Update(crc, castagnoli, b)
		off += n
	}
	return crc, nil
}

// Rebuild writes the chunk's deflate bits from its side information, its
// plain text and the window before it, as Analyze took them. The bits start
// leadBits into their first byte, whose low bits the chunk before owns and
// Rebuild writes as zero; the last byte's pending bits are returned, not
// written, for the caller to join chunks rebuilt apart. Malformed side
// information, or plain text or a window other than Analyze's, gives an
// error, never wrong bits.
func Rebuild(p Params, side, plain, window []byte, leadBits uint, w io.Writer) (pending uint8, pendingBits uint, err error) {
	sp, lead, crc, payload, err := parseHeader(side)
	if err != nil {
		return 0, 0, err
	}
	if sp != p {
		return 0, 0, fmt.Errorf("rankflate: side information made with %v, not %v", sp, p)
	}
	if !p.valid() {
		return 0, 0, fmt.Errorf("rankflate: invalid params %v", p)
	}
	if uint(lead) != leadBits {
		return 0, 0, fmt.Errorf("rankflate: chunk starts at bit %d of its byte, not %d", lead, leadBits)
	}
	window = window[len(window)-min(len(window), windowSize):]
	buf := make([]byte, len(window)+len(plain))
	copy(buf, window)
	copy(buf[len(window):], plain)

	c := newDecoder(payload)
	m := newModel(p, c, buf, len(window))
	nb, ok := c.gamma(m.gCount, 0)
	if !ok || uint64(nb) > uint64(len(plain))+uint64(len(payload))*4096+16 {
		return 0, 0, errSide
	}
	out := make([]byte, 0, 1<<16)
	bw := gzip.NewBitWriter(out, 0, leadBits)
	sum := uint32(0)
	flush := func(force bool) error {
		full := bw.Bytes()
		v, n := bw.Pending()
		if n > 0 {
			full = full[:len(full)-1]
		}
		if !force && len(full) < 1<<20 {
			return nil
		}
		sum = crc32.Update(sum, castagnoli, full)
		if _, err := w.Write(full); err != nil {
			return err
		}
		bw = gzip.NewBitWriter(full[:0], v, n)
		return nil
	}
	var b blk
	var gb gzip.Block
	var hdr3 [1]byte
	toks := make([]gzip.Token, 0, 1<<14)
	final := false
	for range nb {
		if final {
			return 0, 0, errSide
		}
		_, n := bw.Pending()
		b.tokens = toks[:0]
		start := m.pos
		if err := m.codeBlock(&b, uint8(-(n+3))&7); err != nil {
			return 0, 0, err
		}
		if c.overrun() {
			return 0, 0, errSide
		}
		toks = b.tokens
		final = b.final
		h := byte(b2i(b.final)) | b.typ<<1
		hdr3[0] = h
		gb = gzip.Block{Final: b.final, Type: b.typ, Header: hdr3[:], HeaderBits: 3}
		switch b.typ {
		case 0:
			gb.Pad, gb.PadBits, gb.Len = b.pad, uint8(-(n+3))&7, b.len
		case 2:
			b.header[0] = b.header[0]&^7 | h
			gb.Header, gb.HeaderBits = b.header, b.headerBits
		}
		if b.typ != 0 {
			gb.Tokens = append(b.tokens, gzip.EndOfBlock)
		}
		if err := gzip.EmitBlock(bw, &gb, buf[start:m.pos]); err != nil {
			return 0, 0, errSide
		}
		if err := flush(false); err != nil {
			return 0, 0, err
		}
	}
	if final {
		_, n := bw.Pending()
		if n > 0 {
			tb := uint8(-n & 7)
			bw.WriteBits(uint64(m.codeTrailing(0, tb)), uint(tb))
		}
	}
	if m.pos != len(buf) || c.overrun() {
		return 0, 0, errSide
	}
	if err := flush(true); err != nil {
		return 0, 0, err
	}
	v, n := bw.Pending()
	if n > 0 {
		sum = crc32.Update(sum, castagnoli, []byte{v})
	}
	if sum != crc {
		return 0, 0, errChecksum
	}
	return v, n, nil
}

var errChecksum = errors.New("rankflate: rebuilt bits fail the checksum")
