package rankflate

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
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
//	        MinLength, EarlyExit; or, for another model, 0, Model, Table, and
//	        for model 4 those ten after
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
	}
	if p.Model == 0 || p.Model == modelZlibExact {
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
		if m == modelZlibExact {
			if vals[0], ok = next(); !ok {
				return h, nil, errSide
			}
		}
	}
	if h.p.Model == 0 || h.p.Model == modelZlibExact {
		for i := 1; i < len(vals) && ok; i++ {
			vals[i], ok = next()
		}
		if !ok {
			return h, nil, errSide
		}
		h.p = Params{K: vals[0], MaxLazy: vals[1], GoodLength: vals[2], NiceLength: vals[3], MaxInsert: vals[4], TooFar: vals[5], MaxDist: vals[6], Hash: vals[7], MinLength: vals[8], EarlyExit: vals[9], Model: h.p.Model, Table: h.p.Table}
	}
	if len(side) < 10 || side[0] > 7 || side[1]>>side[0] != 0 {
		return h, nil, errSide
	}
	h.leadBits, h.lead = side[0], side[1]
	h.crc, h.plainCRC = binary.LittleEndian.Uint32(side[2:]), binary.LittleEndian.Uint32(side[6:])
	return h, side[10:], nil
}
