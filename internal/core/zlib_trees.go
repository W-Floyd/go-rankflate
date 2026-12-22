package core

import (
	"math/bits"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

// zlib's tree construction (trees.c), to predict a dynamic block's header
// from its token counts.

const (
	LCodes   = 286
	DCodes   = 30
	BlCodes  = 19
	heapSize = 2*LCodes + 1
)

var BlOrder = [BlCodes]int{16, 17, 18, 0, 8, 7, 9, 6, 10, 5, 11, 4, 12, 3, 13, 2, 14, 1, 15}

// lengthCode[l-3] is the length symbol less 257; distCode is distSym.
var LengthCode [256]uint8

func init() {
	base := []int{3, 4, 5, 6, 7, 8, 9, 10, 11, 13, 15, 17, 19, 23, 27, 31, 35, 43, 51, 59, 67, 83, 99, 115, 131, 163, 195, 227}
	for code, b := range base {
		end := 258
		if code+1 < len(base) {
			end = base[code+1]
		}
		for l := b; l < end && l < 258; l++ {
			LengthCode[l-3] = uint8(code)
		}
	}
	LengthCode[258-3] = 28
}

func DistCode(d int) int {
	x := d - 1
	if x < 4 {
		return x
	}
	l := bits.Len32(uint32(x)) - 1
	return 2*l + x>>(l-1)&1
}

// ZlibHeader is the dynamic header zlib writes for toks, appended to
// dst[:0], and its bit count.
func ZlibHeader(dst []byte, final bool, toks []gzip.Token) ([]byte, int) {
	return new(treeBuilder).zlibHeader(dst, final, toks)
}

type treeBuilder struct {
	freq    [heapSize]int
	length  [heapSize]int
	dad     [heapSize]int
	depth   [heapSize]uint8
	heap    [heapSize]int
	heapLen int
	heapMax int
	blCount [16]int
}

func (t *treeBuilder) smaller(n, m int) bool {
	return t.freq[n] < t.freq[m] || t.freq[n] == t.freq[m] && t.depth[n] <= t.depth[m]
}

func (t *treeBuilder) downHeap(k int) {
	v := t.heap[k]
	j := k << 1
	for j <= t.heapLen {
		if j < t.heapLen && t.smaller(t.heap[j+1], t.heap[j]) {
			j++
		}
		if t.smaller(v, t.heap[j]) {
			break
		}
		t.heap[k] = t.heap[j]
		k = j
		j <<= 1
	}
	t.heap[k] = v
}

// build assigns code lengths to freq[:elems] as zlib's build_tree and
// gen_bitlen do, leaving them in lens, and returns max_code.
func (t *treeBuilder) build(freq []int, maxLength int, lens []int) int {
	elems := len(freq)
	copy(t.freq[:], freq)
	t.heapLen, t.heapMax = 0, heapSize
	maxCode := -1
	for n := range elems {
		if t.freq[n] != 0 {
			t.heapLen++
			t.heap[t.heapLen] = n
			maxCode = n
			t.depth[n] = 0
		} else {
			t.length[n] = 0
		}
	}
	for t.heapLen < 2 {
		node := 0
		if maxCode < 2 {
			maxCode++
			node = maxCode
		}
		t.heapLen++
		t.heap[t.heapLen] = node
		t.freq[node] = 1
		t.depth[node] = 0
	}
	for n := t.heapLen / 2; n >= 1; n-- {
		t.downHeap(n)
	}
	node := elems
	for {
		n := t.heap[1]
		t.heap[1] = t.heap[t.heapLen]
		t.heapLen--
		t.downHeap(1)
		m := t.heap[1]
		t.heapMax--
		t.heap[t.heapMax] = n
		t.heapMax--
		t.heap[t.heapMax] = m
		t.freq[node] = t.freq[n] + t.freq[m]
		t.depth[node] = max(t.depth[n], t.depth[m]) + 1
		t.dad[n], t.dad[m] = node, node
		t.heap[1] = node
		node++
		t.downHeap(1)
		if t.heapLen < 2 {
			break
		}
	}
	t.heapMax--
	t.heap[t.heapMax] = t.heap[1]

	// gen_bitlen
	clear(t.blCount[:])
	t.length[t.heap[t.heapMax]] = 0
	overflow := 0
	h := t.heapMax + 1
	for ; h < heapSize; h++ {
		n := t.heap[h]
		bits := t.length[t.dad[n]] + 1
		if bits > maxLength {
			bits = maxLength
			overflow++
		}
		t.length[n] = bits
		if n > maxCode {
			continue
		}
		t.blCount[bits]++
	}
	if overflow > 0 {
		for overflow > 0 {
			bits := maxLength - 1
			for t.blCount[bits] == 0 {
				bits--
			}
			t.blCount[bits]--
			t.blCount[bits+1] += 2
			t.blCount[maxLength]--
			overflow -= 2
		}
		for bits := maxLength; bits != 0; bits-- {
			n := t.blCount[bits]
			for n != 0 {
				h--
				m := t.heap[h]
				if m > maxCode {
					continue
				}
				t.length[m] = bits
				n--
			}
		}
	}
	for n := range elems {
		lens[n] = 0
		if n <= maxCode {
			lens[n] = t.length[n]
		}
	}
	return maxCode
}

// rle runs zlib's scan_tree/send_tree over lens[:maxCode+1], calling fn
// with each code length symbol and its extra bits.
func rle(lens []int, maxCode int, fn func(sym, extra int)) {
	prevlen, nextlen := -1, lens[0]
	count, maxCount, minCount := 0, 7, 4
	if nextlen == 0 {
		maxCount, minCount = 138, 3
	}
	for n := 0; n <= maxCode; n++ {
		curlen := nextlen
		nextlen = -1 // the guard
		if n+1 <= maxCode {
			nextlen = lens[n+1]
		}
		count++
		if count < maxCount && curlen == nextlen {
			continue
		}
		switch {
		case count < minCount:
			for range count {
				fn(curlen, 0)
			}
		case curlen != 0:
			if curlen != prevlen {
				fn(curlen, 0)
				count--
			}
			fn(16, count-3)
		case count <= 10:
			fn(17, count-3)
		default:
			fn(18, count-11)
		}
		count, prevlen = 0, curlen
		switch {
		case nextlen == 0:
			maxCount, minCount = 138, 3
		case curlen == nextlen:
			maxCount, minCount = 6, 3
		default:
			maxCount, minCount = 7, 4
		}
	}
}

type HdrWriter struct {
	Out []byte
	N   int
}

func (w *HdrWriter) Bits(v, n int) {
	for j := range n {
		if w.N>>3 == len(w.Out) {
			w.Out = append(w.Out, 0)
		}
		w.Out[w.N>>3] |= byte(v>>j&1) << (w.N & 7)
		w.N++
	}
}

// zlibHeader predicts a dynamic block's header from its tokens, appending
// its bits to dst; it returns them and their count.
func (t *treeBuilder) zlibHeader(dst []byte, final bool, toks []gzip.Token) ([]byte, int) {
	var lf [LCodes]int
	var df [DCodes]int
	for _, tok := range toks {
		if tok.IsLiteral() {
			lf[tok.Literal()]++
			continue
		}
		l, d := tok.Match()
		s := 257 + int(LengthCode[l-3])
		if tok.Long258() {
			s = 284
		}
		lf[s]++
		df[DistCode(d)]++
	}
	lf[256] = 1
	var ll [LCodes]int
	var dl [DCodes]int
	lmax := t.build(lf[:], 15, ll[:])
	dmax := t.build(df[:], 15, dl[:])
	var bf [BlCodes]int
	count := func(sym, _ int) { bf[sym]++ }
	rle(ll[:], lmax, count)
	rle(dl[:], dmax, count)
	var bl [BlCodes]int
	t.build(bf[:], 7, bl[:])
	maxBl := BlCodes - 1
	for ; maxBl >= 3; maxBl-- {
		if bl[BlOrder[maxBl]] != 0 {
			break
		}
	}
	codes := Canonical(bl[:])
	w := HdrWriter{Out: dst[:0]}
	w.Bits(B2i(final)|2<<1, 3)
	w.Bits(lmax+1-257, 5)
	w.Bits(dmax+1-1, 5)
	w.Bits(maxBl+1-4, 4)
	for _, s := range BlOrder[:maxBl+1] {
		w.Bits(bl[s], 3)
	}
	send := func(sym, extra int) {
		w.Bits(codes[sym], bl[sym])
		switch sym {
		case 16:
			w.Bits(extra, 2)
		case 17:
			w.Bits(extra, 3)
		case 18:
			w.Bits(extra, 7)
		}
	}
	rle(ll[:], lmax, send)
	rle(dl[:], dmax, send)
	return w.Out, w.N
}

// canonical returns RFC 1951 codes for lengths, bit-reversed for writing
// LSB first.
func Canonical(lens []int) []int {
	var count, next [16]int
	for _, l := range lens {
		count[l]++
	}
	count[0] = 0
	code := 0
	for b := 1; b < 16; b++ {
		code = (code + count[b-1]) << 1
		next[b] = code
	}
	out := make([]int, len(lens))
	for s, l := range lens {
		if l == 0 {
			continue
		}
		c := next[l]
		next[l]++
		r := 0
		for j := range l {
			r |= (c >> j & 1) << (l - 1 - j)
		}
		out[s] = r
	}
	return out
}
