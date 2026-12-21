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
// the plain text before startBit (its last 32 KiB is used). endBit < 0 means
// up to the final block. It returns the chunk's side information and writes
// its plain text to plain.
//
// Rebuild gives back the bytes the chunk owns (see the format in
// rankflate.go): from startBit's byte, which the side information completes
// with the bits before startBit, up to endBit's byte, which the next chunk
// owns; with the final block, up to the byte after the stream.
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
	if startBit < 0 || startBit >= size*8 || endBit >= 0 && (endBit <= startBit || endBit > size*8) {
		return nil, nil, fmt.Errorf("rankflate: bits %d-%d outside the stream", startBit, endBit)
	}
	pc, err := parseChunk(r, size, startBit, endBit, window, -1)
	if err != nil {
		return nil, nil, err
	}
	side, err := encodeChunk(p, r, pc, startBit, st, false)
	return side, pc, err
}

// encodeChunk codes a parsed chunk starting at start; check decodes every
// distance coded as a hop count back.
func encodeChunk(p Params, r io.ReaderAt, pc *parsed, start int64, st *Stats, check bool) ([]byte, error) {
	h := header{p: p, leadBits: uint8(start & 7)}
	if h.leadBits > 0 {
		var b [1]byte
		if _, err := r.ReadAt(b[:], start>>3); err != nil {
			return nil, err
		}
		h.lead = b[0] & (1<<h.leadBits - 1)
	}
	var err error
	if h.crc, err = sourceCRC(r, start>>3, pc.ownedEnd()); err != nil {
		return nil, err
	}
	h.plainCRC = crc32.Checksum(pc.buf[pc.window:], castagnoli)
	payload, err := encode(p, pc, st, false, check)
	if err != nil {
		return nil, err
	}
	side := appendHeader(make([]byte, 0, len(payload)+32), h)
	return append(side, payload...), nil
}

// sourceCRC checksums the stream's bytes from first to last.
func sourceCRC(r io.ReaderAt, first, last int64) (uint32, error) {
	buf := make([]byte, min(max(last-first, 0), 1<<20))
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
		crc = crc32.Update(crc, castagnoli, b)
		off += n
	}
	return crc, nil
}

// Rebuild writes the bytes a chunk owns from its side information, its
// plain text and the window before it, as Analyze took them. Malformed side
// information, or plain text or a window other than Analyze's, gives an
// error, never wrong bytes reported as right; on an error, what was written
// is garbage.
func Rebuild(p Params, side, plain, window []byte, w io.Writer) error {
	h, _, err := parseHeader(side)
	if err != nil {
		return err
	}
	if h.p != p {
		return fmt.Errorf("rankflate: side information made with %v, not %v", h.p, p)
	}
	_, err = rebuild(side, plain, window, w)
	return err
}

// rebuild is Rebuild with the parameters from the side information; it
// returns them.
func rebuild(side, plain, window []byte, w io.Writer) (Params, error) {
	h, payload, err := parseHeader(side)
	if err != nil {
		return h.p, err
	}
	p := h.p
	if !p.valid() {
		return p, fmt.Errorf("rankflate: invalid params %v", p)
	}
	if crc32.Checksum(plain, castagnoli) != h.plainCRC {
		return p, errPlainText
	}
	window = window[len(window)-min(len(window), windowSize):]
	buf := make([]byte, len(window)+len(plain))
	copy(buf, window)
	copy(buf[len(window):], plain)

	c := newDecoder(payload)
	m := newModel(p, c, buf, len(window))
	defer m.release()
	nb, ok := c.gamma(m.gCount, 0)
	if !ok || uint64(nb) > uint64(len(plain))+uint64(len(payload))*4096+16 {
		return p, errSide
	}
	out := make([]byte, 0, 1<<16)
	bw := gzip.NewBitWriter(out, h.lead, uint(h.leadBits))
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
	var hdr [1]byte
	toks := make([]gzip.Token, 0, 1<<14)
	final := false
	for range nb {
		if final {
			return p, errSide
		}
		_, n := bw.Pending()
		b.tokens = toks[:0]
		start := m.pos
		if err := m.codeBlock(&b, uint8(-(n+3))&7); err != nil {
			return p, err
		}
		if c.overrun() {
			return p, errSide
		}
		toks = b.tokens
		final = b.final
		if err := emitBlk(bw, &b, buf[start:m.pos], &hdr); err != nil {
			return p, errSide
		}
		if err := flush(false); err != nil {
			return p, err
		}
	}
	if final {
		if _, n := bw.Pending(); n > 0 {
			tb := uint8(-n & 7)
			bw.WriteBits(uint64(m.codeTrailing(0, tb)), uint(tb))
		}
	}
	if m.pos != len(buf) || c.overrun() {
		return p, errSide
	}
	// The partial last byte, if any, is the next chunk's.
	if err := flush(true); err != nil {
		return p, err
	}
	if sum != h.crc {
		return p, errChecksum
	}
	return p, nil
}

// emitBlk writes block b, whose plain text is plain. hdr holds the 3
// header bits of a block that has no header of its own: b's, written in
// place, would alias.
func emitBlk(bw *gzip.BitWriter, b *blk, plain []byte, hdr *[1]byte) error {
	_, n := bw.Pending()
	hb := byte(b2i(b.final)) | b.typ<<1
	hdr[0] = hb
	gb := gzip.Block{Final: b.final, Type: b.typ, Header: hdr[:], HeaderBits: 3}
	switch b.typ {
	case 0:
		gb.Pad, gb.PadBits, gb.Len = b.pad, uint8(-(n+3))&7, b.len
	case 2:
		b.header[0] = b.header[0]&^7 | hb
		gb.Header, gb.HeaderBits = b.header, b.headerBits
	}
	if b.typ != 0 {
		gb.Tokens = append(b.tokens, gzip.EndOfBlock)
	}
	return gzip.EmitBlock(bw, &gb, plain)
}

// emitParsed writes a parsed chunk's blocks back: the bytes it owns, about
// size, given its lead bits.
func emitParsed(pc *parsed, lead, leadBits uint8, size int) ([]byte, error) {
	bw := gzip.NewBitWriter(make([]byte, 0, size+8), lead, uint(leadBits))
	var hdr [1]byte
	var toks []gzip.Token
	pos := pc.window
	for k := range pc.blocks {
		b := pc.blocks[k]
		n := b.plainLen()
		if pos+n > len(pc.buf) {
			return nil, fmt.Errorf("rankflate: block %d overruns the plain text", k)
		}
		toks = b.expand(toks[:0], pc.buf[pos:pos+n])
		b.tokens = toks
		if err := emitBlk(bw, &b, pc.buf[pos:pos+n], &hdr); err != nil {
			return nil, err
		}
		pos += n
	}
	if pos != len(pc.buf) {
		return nil, fmt.Errorf("rankflate: blocks hold %d bytes of plain text, not %d", pos-pc.window, len(pc.buf)-pc.window)
	}
	if n := len(pc.blocks); n > 0 && pc.blocks[n-1].final && pc.tbits > 0 {
		bw.WriteBits(uint64(pc.trailing), uint(pc.tbits))
	}
	out := bw.Bytes()
	if _, n := bw.Pending(); n > 0 {
		out = out[:len(out)-1]
	}
	return out, nil
}

var errChecksum = errors.New("rankflate: rebuilt bits fail the checksum")

var errPlainText = errors.New("rankflate: plain text is not the chunk's")

// encode codes a parsed chunk's blocks; fitting skips the headers, which
// cost the same whatever the parameters; check is model.check.
func encode(p Params, pc *parsed, st *Stats, fitting, check bool) ([]byte, error) {
	c := newEncoder(nil, st)
	m := newModel(p, c, pc.buf, pc.window)
	defer m.release()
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
