package rankflate

import (
	"io"
	"slices"
	"sort"

	gzip "github.com/W-Floyd/go-rapidgzip"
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
// and zlib-ng's hash, at their full search, and returns those giving the
// least side information, with K capped at maxK: the encoder's search
// replayed shorter, trading side information for speed. (Fitting at the
// cap instead picks deeper-searching levels, which cost as much again.)
func Detect(r io.ReaderAt, size, startBit, endBit int64, window []byte, maxK int) (Params, error) {
	pc, err := parseChunk(r, size, startBit, endBit, window, detectSample)
	if err != nil {
		return Params{}, err
	}
	return fit(pc, maxK)
}

// candidates are the parameter sets Detect tries.
func candidates() []Params {
	var ps []Params
	for level := 1; level <= 9; level++ {
		p := ZlibParams(level, 0)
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
	ps, err := fitRanked(pc, maxK, 1)
	if err != nil {
		return Params{}, err
	}
	return ps[0], nil
}

// fitRanked is fit keeping the best n, best first.
func fitRanked(pc *parsed, maxK, n int) ([]Params, error) {
	return halve(pc, maxK, n, detectSample)
}

// halve ranks the candidates on pc by successive halving: all on a
// sixteenth of sample bytes of plain text in Huffman blocks, the best 8 on
// a quarter, the best n (2 at least) on all of it; then caps their K at
// maxK.
func halve(pc *parsed, maxK, n, sample int) ([]Params, error) {
	// A registered model that replays the stream's start cleanly wins
	// without the zlib family's search; one that merely fits races it below.
	mp, mok, clean := raceModels(pc)
	if clean {
		return []Params{mp}, nil
	}
	ps := prune(candidates(), pc)
	var last *parsed
	for _, round := range []struct{ plain, keep int }{{sample / 16, max(8, n)}, {sample / 4, max(2, n)}, {sample, n}} {
		view := pc.prefix(round.plain)
		if view == last {
			// A sample shorter than the last round's whole: ranking it again, a stable
			// sort of an order it gave, gives that order.
			ps = ps[:min(round.keep, len(ps))]
			continue
		}
		last = view
		var err error
		if ps, err = rank(ps, view, round.keep); err != nil {
			return nil, err
		}
	}
	return settle(pc, ps, maxK, n, sample, mp, mok), nil
}

// settle finishes a ranking of the zlib family, ps: a variant of its best
// with its own search races it, K is capped at maxK, and a registered
// model that fit, mp, races the best.
func settle(pc *parsed, ps []Params, maxK, n, sample int, mp Params, mok bool) []Params {
	// A variant of the fit with its own search, which MaxK cannot cap; it
	// must win clearly, the sample being short for so deep a search.
	if vp, ok := zlibNGSlowFor(ps[0]); ok && maxK >= ps[0].K {
		view := pc.prefix(sample / 4)
		a, errA := encode(vp, view, nil, true, false)
		b, errB := encode(ps[0], view, nil, true, false)
		if errA == nil && errB == nil && 4*len(a) < 3*len(b) {
			ps = append([]Params{vp}, ps...)[:max(n, 1)]
		}
	}
	for i := range ps {
		if ps[i].Model == 0 {
			ps[i].K = min(ps[i].K, maxK)
		}
	}
	if mok {
		view := pc.prefix(sample / 4)
		a, errA := encode(mp, view, nil, true, false)
		b, errB := encode(ps[0], view, nil, true, false)
		if errA == nil && errB == nil && len(a) < len(b) {
			ps = append([]Params{mp}, ps...)[:max(n, 1)]
		}
	}
	return ps
}

// prune drops the candidates that never emit a match of length 3, when pc
// has one. (Its having none rules out nothing: those emitting them can fit
// best on their other settings.)
func prune(ps []Params, pc *parsed) []Params {
	if !hasShortMatch(pc) {
		return ps
	}
	out := make([]Params, 0, len(ps))
	for _, p := range ps {
		if p.MinLength <= minMatch {
			out = append(out, p)
		}
	}
	return out
}

// hasShortMatch says whether pc holds a match of length 3.
func hasShortMatch(pc *parsed) bool {
	for _, b := range pc.blocks {
		for _, t := range b.ctoks {
			if t&litRun == 0 && t.IsMatch() {
				if l, _ := t.Match(); l == minMatch {
					return true
				}
			}
		}
	}
	return false
}

// rank returns the keep of ps coding pc in the least side information,
// best first, ties in ps's order.
func rank(ps []Params, pc *parsed, keep int) ([]Params, error) {
	out, _, err := rankSized(ps, pc, keep)
	return out, err
}

// rankSized is rank also returning the best's side information size.
func rankSized(ps []Params, pc *parsed, keep int) ([]Params, int, error) {
	type scored struct {
		p Params
		n int
	}
	ss := make([]scored, 0, len(ps))
	for _, p := range ps {
		side, err := encode(p, pc, nil, true, false)
		if err != nil {
			return nil, 0, err
		}
		ss = append(ss, scored{p, len(side)})
	}
	sort.SliceStable(ss, func(a, b int) bool { return ss[a].n < ss[b].n })
	out := make([]Params, 0, keep)
	for _, s := range ss[:min(keep, len(ss))] {
		out = append(out, s.p)
	}
	return out, ss[0].n, nil
}

// prefix returns the start of the chunk holding at least n bytes of plain
// text in Huffman blocks, or all of it. It may end inside a block, whose
// tokens it truncates: for fitting only, which skips headers.
func (pc *parsed) prefix(n int) *parsed {
	pos, huff := pc.window, 0
	for k, b := range pc.blocks {
		if b.typ == 0 {
			pos += int(b.len)
			continue
		}
		for i, t := range b.ctoks {
			l := tokenLen(t)
			if t&litRun != 0 && huff+l > n {
				l = max(1, n-huff) // a run is cut where the prefix ends
				t = litRun | gzip.Token(l)
			}
			pos += l
			huff += l
			if huff >= n && (k+1 < len(pc.blocks) || i+1 < len(b.ctoks) || t != b.ctoks[i]) {
				v := *pc
				cut := b
				cut.ctoks = append(slices.Clone(b.ctoks[:i]), t)
				cut.final, cut.end = false, -1
				v.blocks = append(slices.Clone(pc.blocks[:k]), cut)
				v.buf, v.tbits, v.endBit = pc.buf[:pos], 0, -1
				return &v
			}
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
	side, err := encode(p, pc, nil, false, false)
	if err != nil {
		return Params{}, 0, err
	}
	return p, float64(len(side)) / float64(max(1, pc.ownedEnd())), nil
}
