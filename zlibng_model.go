package rankflate

// zlibNGSlowModel is zlib-ng's deflate_slow above a max_chain of 1024
// (its level 9, deflate.c and match_tpl.h, v2.3): zlib's lazy evaluation
// and hash, without TOO_FAR, over longest_match_slow. Params.Table is the
// level. A block that is the replay's costs one bit.
type zlibNGSlowModel struct{}

// modelZlibNGSlow is zlibNGSlowModel's ID.
const modelZlibNGSlow = 3

func (zlibNGSlowModel) ID() int      { return modelZlibNGSlow }
func (zlibNGSlowModel) Name() string { return "zlib-ng-slow" }

func (zlibNGSlowModel) Valid(p Params) bool {
	return p == Params{Model: modelZlibNGSlow, Table: 9}
}

// zlibNGSlowParams are the zlib-family parameters it searches with.
func zlibNGSlowParams(level int) Params {
	p := ZlibParams(level, 0)
	p.TooFar = 0
	return p
}

func (zlibNGSlowModel) PredictorParams(p Params) Params { return zlibNGSlowParams(p.Table) }

func (zlibNGSlowModel) NewCoder(m *model) blockCoder {
	m.searchFn, m.exact, m.f.skipZero = bestSlow, true, true
	return zlibCoder{m}
}

// Rival: it does not recognize streams, the slow search costing too much
// to replay on every one; it races the zlib family's fit when that is the
// level it applies to, unless maxK caps the search.
func (zlibNGSlowModel) Rival(p Params, maxK int) (Params, bool) {
	q := ZlibParams(9, 0)
	if p.Model != 0 || p.K != q.K || p.MaxLazy != q.MaxLazy || p.GoodLength != q.GoodLength || p.NiceLength != q.NiceLength || maxK < q.K {
		return Params{}, false
	}
	return Params{Model: modelZlibNGSlow, Table: 9}, true
}

// bestSlow is zlib-ng's longest_match_slow (after fast_zlib), which it
// uses above a max_chain of 1024: the longest match at i longer than from
// (or 2), the first found of equals, k chain entries at most. It walks the
// chain of whichever position inside the match so far has the farthest
// head, the candidates being that chain's entries less the offset.
func bestSlow(f *finder, i, k, nice, from int) (int, int) {
	buf := f.buf
	maxL := f.maxLen(i)
	if maxL < minMatch {
		return 0, 0
	}
	nice = min(nice, maxL)
	hi := f.hash(i)
	// head is zlib-ng's, which holds i: it inserts before searching.
	head := func(p int) int {
		if h := f.hash(p); h != hi {
			return int(f.head[h])
		}
		return i
	}
	c := int(f.head[hi])
	limitBase := max(f.lo(i), -1)
	if c < 0 || c <= limitBase {
		return 0, 0
	}
	best, dist := max(from, minMatch-1), 0
	off, limit := 0, limitBase
	if best >= minMatch {
		// Continuing a lazy search: the farthest chain among the match's
		// positions not yet inserted, i+1 on.
		for j := 3; j <= best && i+j < len(buf); j++ {
			if p := head(i + j - 2); p < c {
				off, c = j-2, p
			}
		}
		limit = limitBase + off
		if c <= limit {
			return 0, 0
		}
	}
	for c < i {
		m := c - off
		if l := matchLen(buf, m, i, maxL); l > best {
			best, dist = l, i-m
			if best >= nice {
				return best, dist
			}
			if l > minMatch && m+l < i {
				// Re-root at the farthest chain among the match's positions,
				// or that of its last 3 bytes and the next.
				c, off = m, 0
				next := c
				for j := 0; j <= l-minMatch; j++ {
					if p := f.next(c + j); p < next {
						if p <= limitBase+j {
							return best, dist
						}
						next, off = p, j
					}
				}
				c = next
				if p := head(i + l - 4); p < c {
					off = l - 4
					if p <= limitBase+off {
						return best, dist
					}
					c = p
				}
				limit = limitBase + off
				continue
			}
		}
		if k--; k == 0 {
			break
		}
		if c = f.next(c); c <= limit {
			break
		}
	}
	if dist == 0 {
		return 0, 0
	}
	return best, dist
}
