package core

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
	side, pc, err := AnalyzeChunk(p, r, size, startBit, endBit, window, nil)
	if err != nil {
		return nil, err
	}
	if _, err := plain.Write(pc.Buf[pc.Window:]); err != nil {
		return nil, err
	}
	return side, nil
}

func AnalyzeChunk(p Params, r io.ReaderAt, size, startBit, endBit int64, window []byte, st *Stats) ([]byte, *Parsed, error) {
	if !p.Valid() {
		return nil, nil, fmt.Errorf("rankflate: invalid params %v", p)
	}
	if startBit < 0 || startBit >= size*8 || endBit >= 0 && (endBit <= startBit || endBit > size*8) {
		return nil, nil, fmt.Errorf("rankflate: bits %d-%d outside the stream", startBit, endBit)
	}
	pc, err := ParseChunk(r, size, startBit, endBit, window, -1)
	if err != nil {
		return nil, nil, err
	}
	side, err := EncodeChunk(p, r, pc, startBit, st, false)
	return side, pc, err
}

// encodeChunk codes a parsed chunk starting at start; check decodes every
// distance coded as a hop count back.
func EncodeChunk(p Params, r io.ReaderAt, pc *Parsed, start int64, st *Stats, check bool) ([]byte, error) {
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
	h.plainCRC = crc32.Checksum(pc.Buf[pc.Window:], castagnoli)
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
	h, _, err := ParseHeader(side)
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
	h, payload, err := ParseHeader(side)
	if err != nil {
		return h.p, err
	}
	p := h.p
	if !p.Valid() {
		return p, fmt.Errorf("rankflate: invalid params %v", p)
	}
	if crc32.Checksum(plain, castagnoli) != h.plainCRC {
		return p, errPlainText
	}
	window = window[len(window)-min(len(window), WindowSize):]
	buf := make([]byte, len(window)+len(plain))
	copy(buf, window)
	copy(buf[len(window):], plain)

	c := newDecoder(payload)
	m := newModel(p, c, buf, len(window))
	defer m.release()
	nb, ok := c.Gamma(m.gCount, 0)
	if !ok || uint64(nb) > uint64(len(plain))+uint64(len(payload))*4096+16 {
		return p, ErrSide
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
	var b Block
	var hdr [1]byte
	toks := make([]gzip.Token, 0, 1<<14)
	final := false
	for range nb {
		if final {
			return p, ErrSide
		}
		_, n := bw.Pending()
		b.Tokens = toks[:0]
		start := m.Pos
		if err := m.codeBlock(&b, uint8(-(n+3))&7); err != nil {
			return p, err
		}
		if c.overrun() {
			return p, ErrSide
		}
		toks = b.Tokens
		final = b.Final
		if err := emitBlk(bw, &b, buf[start:m.Pos], &hdr); err != nil {
			return p, ErrSide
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
	if m.Pos != len(buf) || c.overrun() {
		return p, ErrSide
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
func emitBlk(bw *gzip.BitWriter, b *Block, plain []byte, hdr *[1]byte) error {
	_, n := bw.Pending()
	hb := byte(B2i(b.Final)) | b.Typ<<1
	hdr[0] = hb
	gb := gzip.Block{Final: b.Final, Type: b.Typ, Header: hdr[:], HeaderBits: 3}
	switch b.Typ {
	case 0:
		gb.Pad, gb.PadBits, gb.Len = b.pad, uint8(-(n+3))&7, b.Len
	case 2:
		b.Header[0] = b.Header[0]&^7 | hb
		gb.Header, gb.HeaderBits = b.Header, b.headerBits
	}
	if b.Typ != 0 {
		gb.Tokens = append(b.Tokens, gzip.EndOfBlock)
	}
	return gzip.EmitBlock(bw, &gb, plain)
}

// emitParsed writes a parsed chunk's blocks back: the bytes it owns, about
// size, given its lead bits.
func EmitParsed(pc *Parsed, lead, leadBits uint8, size int) ([]byte, error) {
	bw := gzip.NewBitWriter(make([]byte, 0, size+8), lead, uint(leadBits))
	var hdr [1]byte
	var toks []gzip.Token
	pos := pc.Window
	for k := range pc.Blocks {
		b := pc.Blocks[k]
		n := b.PlainLen()
		if pos+n > len(pc.Buf) {
			return nil, fmt.Errorf("rankflate: block %d overruns the plain text", k)
		}
		toks = b.Expand(toks[:0], pc.Buf[pos:pos+n])
		b.Tokens = toks
		if err := emitBlk(bw, &b, pc.Buf[pos:pos+n], &hdr); err != nil {
			return nil, err
		}
		pos += n
	}
	if pos != len(pc.Buf) {
		return nil, fmt.Errorf("rankflate: blocks hold %d bytes of plain text, not %d", pos-pc.Window, len(pc.Buf)-pc.Window)
	}
	if n := len(pc.Blocks); n > 0 && pc.Blocks[n-1].Final && pc.tbits > 0 {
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
func encode(p Params, pc *Parsed, st *Stats, fitting, check bool) ([]byte, error) {
	c := newEncoder(nil, st)
	m := newModel(p, c, pc.Buf, pc.Window)
	defer m.release()
	m.Fitting, m.check = fitting, check
	c.Cat = CatBlock
	c.Gamma(m.gCount, uint32(len(pc.Blocks)))
	pos := pc.Window
	var toks []gzip.Token
	for k := range pc.Blocks {
		b := pc.Blocks[k]
		n := b.PlainLen()
		if pos+n > len(pc.Buf) {
			return nil, fmt.Errorf("rankflate: block %d overruns the plain text", k)
		}
		toks = b.Expand(toks[:0], pc.Buf[pos:pos+n])
		b.Tokens = toks
		if err := m.codeBlock(&b, b.padBits); err != nil {
			return nil, err
		}
		pos += n
	}
	if n := len(pc.Blocks); n > 0 && pc.Blocks[n-1].Final {
		m.codeTrailing(pc.trailing, pc.tbits)
	}
	return c.finish(), nil
}
