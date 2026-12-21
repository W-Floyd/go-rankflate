package libdeflate

import (
	"slices"

	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// libdeflate's Huffman code construction and dynamic header
// (deflate_make_huffman_code, deflate_precompute_huffman_header and
// deflate_flush_block in lib/deflate_compress.c, v1.27).

const (
	ldSymBits  = 10
	ldSymMask  = 1<<ldSymBits - 1
	ldFreqMask = ^uint32(ldSymMask)
)

// ldHuffman is libdeflate's code construction: lens for freqs, at most
// maxLen bits. a is scratch of at least len(freqs).
func ldHuffman(freqs []uint32, maxLen int, lens []uint8, a []uint32) {
	// sort_symbols: used symbols by frequency, then symbol.
	a = a[:0]
	for s, f := range freqs {
		lens[s] = 0
		if f != 0 {
			a = append(a, uint32(s)|f<<ldSymBits)
		}
	}
	slices.Sort(a)
	n := len(a)
	if n < 2 {
		sym := 0
		if n == 1 {
			sym = int(a[0] & ldSymMask)
		}
		nz := sym
		if nz == 0 {
			nz = 1
		}
		lens[0], lens[nz] = 1, 1
		return
	}
	// build_tree.
	last := n - 1
	i, b, e := 0, 0, 0
	for {
		var nf uint32
		switch {
		case i+1 <= last && (b == e || a[i+1]&ldFreqMask <= a[b]&ldFreqMask):
			nf = a[i]&ldFreqMask + a[i+1]&ldFreqMask
			i += 2
		case b+2 <= e && (i > last || a[b+1]&ldFreqMask < a[i]&ldFreqMask):
			nf = a[b]&ldFreqMask + a[b+1]&ldFreqMask
			a[b] = uint32(e)<<ldSymBits | a[b]&ldSymMask
			a[b+1] = uint32(e)<<ldSymBits | a[b+1]&ldSymMask
			b += 2
		default:
			nf = a[i]&ldFreqMask + a[b]&ldFreqMask
			a[b] = uint32(e)<<ldSymBits | a[b]&ldSymMask
			i++
			b++
		}
		a[e] = nf | a[e]&ldSymMask
		if e++; e >= last {
			break
		}
	}
	// compute_length_counts.
	var counts [16]int
	counts[1] = 2
	root := n - 2
	a[root] &= ldSymMask
	for node := root - 1; node >= 0; node-- {
		parent := a[node] >> ldSymBits
		depth := int(a[parent]>>ldSymBits) + 1
		a[node] = a[node]&ldSymMask | uint32(depth)<<ldSymBits
		if depth >= maxLen {
			depth = maxLen
			for {
				depth--
				if counts[depth] != 0 {
					break
				}
			}
		}
		counts[depth]--
		counts[depth+1] += 2
	}
	// gen_codewords: the longest lengths to the rarest symbols.
	i = 0
	for l := maxLen; l >= 1; l-- {
		for range counts[l] {
			lens[a[i]&ldSymMask] = uint8(l)
			i++
		}
	}
}

// ldHeaderBuilder holds the scratch of ldHeader.
type ldHeaderBuilder struct {
	lf   [288]uint32
	df   [32]uint32
	lens [288 + 32]uint8
	dl   [32]uint8
	a    [288]uint32
}

// ldHeader predicts a dynamic block's header from its tokens as libdeflate
// writes it, appending its bits to dst; it returns them and their count.
func (h *ldHeaderBuilder) header(dst []byte, final bool, toks []gzip.Token) ([]byte, int) {
	clear(h.lf[:])
	clear(h.df[:])
	for _, tok := range toks {
		if tok.IsLiteral() {
			h.lf[tok.Literal()]++
			continue
		}
		l, d := tok.Match()
		h.lf[257+int(core.LengthCode[l-3])]++
		h.df[core.DistCode(d)]++
	}
	h.lf[256]++
	ll := h.lens[:288]
	ldHuffman(h.lf[:], 14, ll, h.a[:])
	ldHuffman(h.df[:], 15, h.dl[:], h.a[:])
	nl := 288
	for nl > 257 && ll[nl-1] == 0 {
		nl--
	}
	nd := 32
	for nd > 1 && h.dl[nd-1] == 0 {
		nd--
	}
	lens := append(h.lens[:nl], h.dl[:nd]...)

	// deflate_compute_precode_items.
	var pf [19]uint32
	type item struct{ sym, extra int }
	var items [288 + 32]item
	ni := 0
	put := func(sym, extra int) {
		pf[sym]++
		items[ni] = item{sym, extra}
		ni++
	}
	for rs := 0; rs < len(lens); {
		l := lens[rs]
		re := rs + 1
		for re < len(lens) && lens[re] == l {
			re++
		}
		if l == 0 {
			for re-rs >= 11 {
				x := min(re-rs-11, 0x7f)
				put(18, x)
				rs += 11 + x
			}
			if re-rs >= 3 {
				x := min(re-rs-3, 7)
				put(17, x)
				rs += 3 + x
			}
		} else if re-rs >= 4 {
			put(int(l), 0)
			rs++
			for {
				x := min(re-rs-3, 3)
				put(16, x)
				rs += 3 + x
				if re-rs < 3 {
					break
				}
			}
		}
		for ; rs != re; rs++ {
			put(int(l), 0)
		}
	}
	var pl [19]uint8
	ldHuffman(pf[:], 7, pl[:], h.a[:])
	ne := 19
	for ne > 4 && pl[core.BlOrder[ne-1]] == 0 {
		ne--
	}
	var bl [19]int
	for s, l := range pl {
		bl[s] = int(l)
	}
	codes := core.Canonical(bl[:])
	w := core.HdrWriter{Out: dst[:0]}
	w.Bits(core.B2i(final)|2<<1, 3)
	w.Bits(nl-257, 5)
	w.Bits(nd-1, 5)
	w.Bits(ne-4, 4)
	for _, s := range core.BlOrder[:ne] {
		w.Bits(bl[s], 3)
	}
	for _, it := range items[:ni] {
		w.Bits(codes[it.sym], bl[it.sym])
		switch it.sym {
		case 16:
			w.Bits(it.extra, 2)
		case 17:
			w.Bits(it.extra, 3)
		case 18:
			w.Bits(it.extra, 7)
		}
	}
	return w.Out, w.N
}
