package rankflate

import (
	"io"
	"sort"
)

// zlibConfig is zlib's configuration table: good_length, max_lazy,
// nice_length and max_chain for levels 1-9.
var zlibConfig = [10][4]int{
	{}, {4, 4, 8, 4}, {4, 5, 16, 8}, {4, 6, 32, 32},
	{4, 4, 16, 16}, {8, 16, 32, 32}, {8, 16, 128, 128}, {8, 32, 128, 256}, {32, 128, 258, 1024}, {32, 258, 258, 4096},
}

// ZlibParams returns the parameters emulating zlib's level 1-9 with k
// candidates; k = 0 takes the level's max_chain.
func ZlibParams(level, k int) Params {
	c := zlibConfig[level]
	if k == 0 {
		k = c[3]
	}
	if level <= 3 {
		return Params{K: k, GoodLength: c[0], NiceLength: c[2], MaxInsert: c[1], MaxDist: zlibMaxDist}
	}
	return Params{K: k, MaxLazy: c[1], GoodLength: c[0], NiceLength: c[2], TooFar: 4096, MaxDist: zlibMaxDist}
}

// zlibMaxDist is zlib's MAX_DIST: 32 KiB less MIN_LOOKAHEAD.
const zlibMaxDist = windowSize - (maxMatch + minMatch + 1)

// detectSample is how much plain text in Huffman blocks Detect fits on,
// within the first maxScan bytes.
const detectSample = 1 << 20

// Detect fits parameters on the start of a chunk (as Analyze takes it, but
// endBit may be -1 for "as far as needed"): on its first MiB of plain text
// in Huffman blocks, within its first 64 MiB. It tries zlib's levels, each
// with every position inserted and with zlib's fast-level rule, with zlib's
// and zlib-ng's hash, with up to maxK candidates, and returns those giving
// the least side information.
func Detect(r io.ReaderAt, size, startBit, endBit int64, window []byte, maxK int) (Params, error) {
	pc, err := parseChunk(r, size, startBit, endBit, window, detectSample)
	if err != nil {
		return Params{}, err
	}
	return fit(pc, maxK)
}

// candidates are the parameter sets Detect tries.
func candidates(maxK int) []Params {
	var ps []Params
	for level := 1; level <= 9; level++ {
		p := ZlibParams(level, 0)
		p.K = min(p.K, maxK)
		q := p
		if level <= 3 {
			q.MaxInsert = 0
		} else {
			q.MaxInsert = 6
		}
		ps = append(ps, p, q)
		p.Hash, q.Hash = 1, 1
		ps = append(ps, p, q)
		p.MinLength, q.MinLength = 4, 4
		ps = append(ps, p, q)
		if level <= 4 {
			p.EarlyExit, q.EarlyExit = 1, 1
			ps = append(ps, p, q)
		}
	}
	// zlib-ng's deflate_quick.
	return append(ps, Params{K: 1, NiceLength: maxMatch, MaxInsert: minMatch, MaxDist: zlibMaxDist, Hash: 1, MinLength: 4})
}

// fit picks among the candidates by successive halving: all on the start
// of the sample, the best few on more, the best two on all of it.
func fit(pc *parsed, maxK int) (Params, error) {
	ps := candidates(maxK)
	for _, round := range []struct{ plain, keep int }{{64 << 10, 8}, {256 << 10, 2}, {detectSample, 1}} {
		view := pc.prefix(round.plain)
		type scored struct {
			p Params
			n int
		}
		var ss []scored
		for _, p := range ps {
			side, err := encode(p, view, nil, true)
			if err != nil {
				return Params{}, err
			}
			ss = append(ss, scored{p, len(side)})
		}
		sort.SliceStable(ss, func(a, b int) bool { return ss[a].n < ss[b].n })
		ps = ps[:0]
		for _, s := range ss[:min(round.keep, len(ss))] {
			ps = append(ps, s.p)
		}
	}
	return ps[0], nil
}

// prefix returns the chunk's first blocks holding at least n bytes of plain
// text in Huffman blocks, or all of it.
func (pc *parsed) prefix(n int) *parsed {
	pos, huff := pc.window, 0
	for k, b := range pc.blocks {
		if b.typ == 0 {
			pos += int(b.len)
		} else {
			for _, t := range b.tokens {
				l := 1
				if t.IsMatch() {
					l, _ = t.Match()
				}
				pos += l
				huff += l
			}
		}
		if huff >= n && k+1 < len(pc.blocks) {
			v := *pc
			v.blocks, v.buf, v.tbits = pc.blocks[:k+1], pc.buf[:pos], 0
			return &v
		}
	}
	return pc
}

// Estimate is Detect with a forecast: the side information the fitted
// parameters cost on the start of the stream, as a fraction of the bytes it
// came from. It reads about a MiB of plain text, so it judges a stream
// before AnalyzeStream (and its MaxSide) commit to all of it.
func Estimate(r io.ReaderAt, size int64, maxK int) (Params, float64, error) {
	pc, err := parseChunk(r, size, 0, -1, nil, detectSample)
	if err != nil {
		return Params{}, 0, err
	}
	p, err := fit(pc, maxK)
	if err != nil {
		return Params{}, 0, err
	}
	side, err := encode(p, pc, nil, false)
	if err != nil {
		return Params{}, 0, err
	}
	return p, float64(len(side)) / float64(max(1, pc.ownedEnd())), nil
}
