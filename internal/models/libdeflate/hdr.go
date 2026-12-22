package libdeflate

import (
	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// libdeflate's dynamic header (deflate_precompute_huffman_header and
// deflate_flush_block in lib/deflate_compress.c, v1.27).

// ldFreqs and ldLens are a block's symbol counts and its code lengths.
type ldFreqs struct {
	lit  [288]uint32
	dist [32]uint32
}

type ldLens struct {
	lit  [288]uint8
	dist [32]uint8
}

func (f *ldFreqs) count(toks []gzip.Token) {
	*f = ldFreqs{}
	for _, tok := range toks {
		if tok.IsLiteral() {
			f.lit[tok.Literal()]++
			continue
		}
		l, d := tok.Match()
		f.lit[257+int(core.LengthCode[l-3])]++
		f.dist[core.DistCode(d)]++
	}
	f.lit[256]++
}

// ldHeaderBuilder builds codes and headers; its fields are scratch.
type ldHeaderBuilder struct {
	freqs ldFreqs
	lens  ldLens
	all   [288 + 32]uint8
	a     [288]uint32
	pre   ldPrecode
}

// ldPrecode is a dynamic header's code lengths, coded.
type ldPrecode struct {
	nl, nd, ne int
	freqs      [19]uint32
	lens       [19]uint8
	items      [288 + 32]struct{ sym, extra uint8 }
	n          int
}

func (h *ldHeaderBuilder) codes(f *ldFreqs, l *ldLens) {
	core.HuffmanLengths(f.lit[:], 14, l.lit[:], h.a[:])
	core.HuffmanLengths(f.dist[:], 15, l.dist[:], h.a[:])
}

// precode is deflate_precompute_huffman_header.
func (h *ldHeaderBuilder) precode(l *ldLens) *ldPrecode {
	p := &h.pre
	nl := 288
	for nl > 257 && l.lit[nl-1] == 0 {
		nl--
	}
	nd := 32
	for nd > 1 && l.dist[nd-1] == 0 {
		nd--
	}
	lens := append(append(h.all[:0], l.lit[:nl]...), l.dist[:nd]...)

	// deflate_compute_precode_items.
	p.nl, p.nd, p.n = nl, nd, 0
	p.freqs = [19]uint32{}
	put := func(sym, extra int) {
		p.freqs[sym]++
		p.items[p.n] = struct{ sym, extra uint8 }{uint8(sym), uint8(extra)}
		p.n++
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
	core.HuffmanLengths(p.freqs[:], 7, p.lens[:], h.a[:])
	p.ne = 19
	for p.ne > 4 && p.lens[core.BlOrder[p.ne-1]] == 0 {
		p.ne--
	}
	return p
}

// header predicts a dynamic block's header from its tokens as libdeflate
// writes it, appending its bits to dst; it returns them and their count.
func (h *ldHeaderBuilder) header(dst []byte, final bool, toks []gzip.Token) ([]byte, int) {
	h.freqs.count(toks)
	h.codes(&h.freqs, &h.lens)
	p := h.precode(&h.lens)
	var bl [19]int
	for s, l := range p.lens {
		bl[s] = int(l)
	}
	codes := core.Canonical(bl[:])
	w := core.HdrWriter{Out: dst[:0]}
	w.Bits(core.B2i(final)|2<<1, 3)
	w.Bits(p.nl-257, 5)
	w.Bits(p.nd-1, 5)
	w.Bits(p.ne-4, 4)
	for _, s := range core.BlOrder[:p.ne] {
		w.Bits(bl[s], 3)
	}
	for _, it := range p.items[:p.n] {
		w.Bits(codes[it.sym], bl[it.sym])
		switch it.sym {
		case 16:
			w.Bits(int(it.extra), 2)
		case 17:
			w.Bits(int(it.extra), 3)
		case 18:
			w.Bits(int(it.extra), 7)
		}
	}
	return w.Out, w.N
}
