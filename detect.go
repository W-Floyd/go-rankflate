package rankflate

import (
	"io"
	"sort"
)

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

// settle finishes a ranking of the zlib family, ps: models' rivals race its
// best, K is capped at maxK, a registered model that fit, mp, races the
// best, and Upgraders replace what they can.
func settle(pc *parsed, ps []Params, maxK, n, sample int, mp Params, mok bool) []Params {
	// Rivals of the fit must win clearly: the sample is short for their
	// own, often deeper, search.
	for _, m := range models {
		r, ok := m.(Rival)
		if !ok {
			continue
		}
		vp, ok := r.Rival(ps[0], maxK)
		if !ok {
			continue
		}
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
	for i := range ps {
		for _, m := range models {
			if u, ok := m.(Upgrader); ok {
				if q, ok := u.Upgrade(ps[i]); ok {
					ps[i] = q
				}
			}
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
