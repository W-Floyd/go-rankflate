package core

import "slices"

const (
	huffSymBits  = 10
	huffSymMask  = 1<<huffSymBits - 1
	huffFreqMask = ^uint32(huffSymMask)
)

// HuffmanLengths is libdeflate's code construction
// (deflate_make_huffman_code in lib/deflate_compress.c, v1.27), 7-Zip's
// too: lens for freqs, at most maxLen bits. a is scratch of at least
// len(freqs).
func HuffmanLengths(freqs []uint32, maxLen int, lens []uint8, a []uint32) {
	// sort_symbols: used symbols by frequency, then symbol.
	a = a[:0]
	for s, f := range freqs {
		lens[s] = 0
		if f != 0 {
			a = append(a, uint32(s)|f<<huffSymBits)
		}
	}
	slices.Sort(a)
	n := len(a)
	if n < 2 {
		sym := 0
		if n == 1 {
			sym = int(a[0] & huffSymMask)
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
		case i+1 <= last && (b == e || a[i+1]&huffFreqMask <= a[b]&huffFreqMask):
			nf = a[i]&huffFreqMask + a[i+1]&huffFreqMask
			i += 2
		case b+2 <= e && (i > last || a[b+1]&huffFreqMask < a[i]&huffFreqMask):
			nf = a[b]&huffFreqMask + a[b+1]&huffFreqMask
			a[b] = uint32(e)<<huffSymBits | a[b]&huffSymMask
			a[b+1] = uint32(e)<<huffSymBits | a[b+1]&huffSymMask
			b += 2
		default:
			nf = a[i]&huffFreqMask + a[b]&huffFreqMask
			a[b] = uint32(e)<<huffSymBits | a[b]&huffSymMask
			i++
			b++
		}
		a[e] = nf | a[e]&huffSymMask
		if e++; e >= last {
			break
		}
	}
	// compute_length_counts.
	var counts [16]int
	counts[1] = 2
	root := n - 2
	a[root] &= huffSymMask
	for node := root - 1; node >= 0; node-- {
		parent := a[node] >> huffSymBits
		depth := int(a[parent]>>huffSymBits) + 1
		a[node] = a[node]&huffSymMask | uint32(depth)<<huffSymBits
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
			lens[a[i]&huffSymMask] = uint8(l)
			i++
		}
	}
}
