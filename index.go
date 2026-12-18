package rankflate

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Index locates a stream's chunks in its plain text, its side information
// and the stream itself, to rebuild a range of the stream from the chunks
// that cover it.
type Index struct {
	Chunks []Chunk
	// Plain, Side and End are the totals: the plain text's and the side
	// information's sizes, and the bytes the stream used, its end rounded
	// up to a byte.
	Plain, Side, End int64
}

// Chunk is where a chunk starts in the plain text, the side information
// and the stream. It owns the stream's bytes from Byte up to the next
// chunk's Byte (or End); LeadBits of the first are the chunk before's,
// which the chunk's side information holds, so it rebuilds them whole.
type Chunk struct {
	Plain, Side, Byte int64
	LeadBits          uint8
}

// Index encoding:
//
//	byte    Version
//	uvarint chunks
//	per chunk: uvarint deltas of Plain, Side and Byte from the chunk
//	        before (from zero for the first), byte LeadBits
//	uvarint Plain, Side and End, less the last chunk's offsets

// Encode returns the index's encoding.
func (x *Index) Encode() []byte {
	out := binary.AppendUvarint([]byte{Version}, uint64(len(x.Chunks)))
	var prev Chunk
	for _, c := range x.Chunks {
		out = binary.AppendUvarint(out, uint64(c.Plain-prev.Plain))
		out = binary.AppendUvarint(out, uint64(c.Side-prev.Side))
		out = binary.AppendUvarint(out, uint64(c.Byte-prev.Byte))
		out = append(out, c.LeadBits)
		prev = c
	}
	out = binary.AppendUvarint(out, uint64(x.Plain-prev.Plain))
	out = binary.AppendUvarint(out, uint64(x.Side-prev.Side))
	return binary.AppendUvarint(out, uint64(x.End-prev.Byte))
}

var errIndex = errors.New("rankflate: malformed index")

// Parse sets x from an encoding Encode returned. It rejects any other
// version, an index whose first chunk does not start at zero, and chunks
// out of order: each must start after the one before in the side
// information and the stream, and no earlier in the plain text.
func (x *Index) Parse(b []byte) error {
	if len(b) == 0 {
		return errIndex
	}
	if b[0] != Version {
		return fmt.Errorf("rankflate: index version %d, want %d", b[0], Version)
	}
	b = b[1:]
	next := func() (int64, bool) {
		v, n := binary.Uvarint(b)
		if n <= 0 || v > 1<<62 {
			return 0, false
		}
		b = b[n:]
		return int64(v), true
	}
	n, ok := next()
	if !ok || n == 0 || n > int64(len(b)) {
		return errIndex
	}
	cs := make([]Chunk, n)
	var prev Chunk
	for i := range cs {
		dp, ok1 := next()
		ds, ok2 := next()
		db, ok3 := next()
		if !ok1 || !ok2 || !ok3 || len(b) == 0 || b[0] > 7 {
			return errIndex
		}
		c := Chunk{prev.Plain + dp, prev.Side + ds, prev.Byte + db, b[0]}
		b = b[1:]
		if i == 0 && (c != Chunk{}) || i > 0 && (ds == 0 || db == 0) {
			return errIndex
		}
		cs[i], prev = c, c
	}
	dp, ok1 := next()
	ds, ok2 := next()
	de, ok3 := next()
	if !ok1 || !ok2 || !ok3 || ds == 0 || de == 0 || len(b) != 0 {
		return errIndex
	}
	*x = Index{Chunks: cs, Plain: prev.Plain + dp, Side: prev.Side + ds, End: prev.Byte + de}
	return nil
}

// span returns chunk k's plain text and side information sizes and its
// owned bytes' end.
func (x *Index) span(k int) (plain, side, end int64) {
	c := x.Chunks[k]
	if k+1 < len(x.Chunks) {
		n := x.Chunks[k+1]
		return n.Plain - c.Plain, n.Side - c.Side, n.Byte
	}
	return x.Plain - c.Plain, x.Side - c.Side, x.End
}
