package gotable

import (
	"math"
	"slices"

	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// The Go compress/flate writer's Huffman code construction and dynamic
// header, to predict a block's header from its tokens: a length-limited
// code built level by level, and a code-length run coding of its own.

type goNode struct{ lit, freq uint16 }

type goLevel struct {
	level, lastFreq, nextCharFreq, nextPairFreq, needed int32
}

type goHuff struct {
	bitCount  [17]int32
	freqcache [core.LCodes + 1]goNode
}

// lengths sets lens[i] to the length of symbol i's code for freq, limited
// to maxBits (below 16).
func (h *goHuff) lengths(freq []uint16, maxBits int32, lens []int) {
	list := h.freqcache[:len(freq)+1]
	count := 0
	for i, f := range freq {
		lens[i] = 0
		if f != 0 {
			list[count] = goNode{uint16(i), f}
			count++
		}
	}
	list[count] = goNode{}
	list = list[:count]
	if count <= 2 {
		for _, n := range list {
			lens[n.lit] = 1
		}
		return
	}
	slices.SortFunc(list, func(a, b goNode) int {
		return (int(a.freq)<<10 + int(a.lit)) - (int(b.freq)<<10 + int(b.lit))
	})
	bc := h.bitCounts(list, maxBits)
	for n, bits := range bc {
		if n == 0 || bits == 0 {
			continue
		}
		for _, nd := range list[len(list)-int(bits):] {
			lens[nd.lit] = n
		}
		list = list[:len(list)-int(bits)]
	}
}

func (h *goHuff) bitCounts(list []goNode, maxBits int32) []int32 {
	n := int32(len(list))
	list = list[:n+1]
	list[n] = goNode{math.MaxUint16, math.MaxUint16}
	if maxBits > n-1 {
		maxBits = n - 1
	}
	var levels [16]goLevel
	var leafCounts [16][16]int32
	for level := int32(1); level <= maxBits; level++ {
		levels[level] = goLevel{
			level:        level,
			lastFreq:     int32(list[1].freq),
			nextCharFreq: int32(list[2].freq),
			nextPairFreq: int32(list[0].freq) + int32(list[1].freq),
		}
		leafCounts[level][level] = 2
		if level == 1 {
			levels[level].nextPairFreq = math.MaxInt32
		}
	}
	levels[maxBits].needed = 2*n - 4
	level := uint32(maxBits)
	for level < 16 {
		l := &levels[level]
		if l.nextPairFreq == math.MaxInt32 && l.nextCharFreq == math.MaxInt32 {
			l.needed = 0
			levels[level+1].nextPairFreq = math.MaxInt32
			level++
			continue
		}
		prevFreq := l.lastFreq
		if l.nextCharFreq < l.nextPairFreq {
			n := leafCounts[level][level] + 1
			l.lastFreq = l.nextCharFreq
			leafCounts[level][level] = n
			e := list[n]
			if e.lit < math.MaxUint16 {
				l.nextCharFreq = int32(e.freq)
			} else {
				l.nextCharFreq = math.MaxInt32
			}
		} else {
			l.lastFreq = l.nextPairFreq
			save := leafCounts[level][level]
			leafCounts[level] = leafCounts[level-1]
			leafCounts[level][level] = save
			levels[l.level-1].needed = 2
		}
		if l.needed--; l.needed == 0 {
			if l.level == maxBits {
				break
			}
			levels[l.level+1].nextPairFreq = prevFreq + l.lastFreq
			level++
		} else {
			for levels[level-1].needed > 0 {
				level--
			}
		}
	}
	bitCount := h.bitCount[:maxBits+1]
	bits := 1
	counts := &leafCounts[maxBits]
	for level := maxBits; level > 0; level-- {
		bitCount[bits] = counts[level] - counts[level-1]
		bits++
	}
	return bitCount
}

// goCodegen is the writer's run-length coding of the code lengths: symbols
// with their extra bits, and the frequencies of the code length symbols.
func goCodegen(lens []int, freq *[core.BlCodes]uint16, out [][2]uint8) [][2]uint8 {
	clear(freq[:])
	out = out[:0]
	size := lens[0]
	count := 1
	for in := 1; ; in++ {
		next := -1
		if in < len(lens) {
			next = lens[in]
		}
		if next == size {
			count++
			continue
		}
		if size != 0 {
			out = append(out, [2]uint8{uint8(size)})
			freq[size]++
			count--
			for count >= 3 {
				n := min(6, count)
				out = append(out, [2]uint8{16, uint8(n - 3)})
				freq[16]++
				count -= n
			}
		} else {
			for count >= 11 {
				n := min(138, count)
				out = append(out, [2]uint8{18, uint8(n - 11)})
				freq[18]++
				count -= n
			}
			if count >= 3 {
				out = append(out, [2]uint8{17, uint8(count - 3)})
				freq[17]++
				count = 0
			}
		}
		count--
		for ; count >= 0; count-- {
			out = append(out, [2]uint8{uint8(size)})
			freq[size]++
		}
		if next < 0 {
			break
		}
		size = next
		count = 1
	}
	return out
}

// goHeader appends a dynamic header as the Go writer writes it: litLens and
// offLens are the code lengths (trailing zeros trimmed to numLit, numOff).
func (h *goHuff) header(dst []byte, final bool, litLens, offLens []int) ([]byte, int) {
	lens := make([]int, 0, len(litLens)+len(offLens))
	lens = append(append(lens, litLens...), offLens...)
	var cf [core.BlCodes]uint16
	cg := goCodegen(lens, &cf, nil)
	var bl [core.BlCodes]int
	h.lengths(cf[:], 7, bl[:])
	nc := core.BlCodes
	for nc > 4 && cf[core.BlOrder[nc-1]] == 0 {
		nc--
	}
	codes := core.Canonical(bl[:])
	w := core.HdrWriter{Out: dst[:0]}
	w.Bits(core.B2i(final)|2<<1, 3)
	w.Bits(len(litLens)-257, 5)
	w.Bits(len(offLens)-1, 5)
	w.Bits(nc-4, 4)
	for _, s := range core.BlOrder[:nc] {
		w.Bits(bl[s], 3)
	}
	for _, e := range cg {
		sym := int(e[0])
		w.Bits(codes[sym], bl[sym])
		switch sym {
		case 16:
			w.Bits(int(e[1]), 2)
		case 17:
			w.Bits(int(e[1]), 3)
		case 18:
			w.Bits(int(e[1]), 7)
		}
	}
	return w.Out, w.N
}

// goBlockHeader predicts the header of a block written with a new table
// from toks, or from the literals of plain when toks is nil (the writer's
// Huffman-only blocks).
func (h *goHuff) blockHeader(dst []byte, final bool, toks []gzip.Token, plain []byte, huffOnly bool) ([]byte, int) {
	var lf [core.LCodes + 3]uint16
	var df [32]uint16
	if huffOnly {
		for _, c := range plain {
			lf[c]++
		}
	} else {
		for _, tok := range toks {
			if tok.IsLiteral() {
				lf[tok.Literal()]++
				continue
			}
			l, d := tok.Match()
			s := 257 + int(core.LengthCode[l-3])
			lf[s]++
			df[core.DistCode(d)]++
		}
	}
	lf[256] = 1
	nl := len(lf)
	for lf[nl-1] == 0 {
		nl--
	}
	var ll [core.LCodes + 3]int
	h.lengths(lf[:core.LCodes], 15, ll[:core.LCodes])
	var dl [32]int
	no := 1
	if huffOnly {
		df[0] = 1
		h.lengths(df[:core.DCodes], 15, dl[:core.DCodes])
	} else {
		no = len(df)
		for no > 0 && df[no-1] == 0 {
			no--
		}
		if no == 0 {
			df[0], no = 1, 1
		}
		h.lengths(df[:core.DCodes], 15, dl[:core.DCodes])
	}
	if huffOnly {
		nl = 257
	}
	return h.header(dst, final, ll[:nl], dl[:no])
}
