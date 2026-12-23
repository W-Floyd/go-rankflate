// Package zlibng is model 3: zlib-ng's level 9 (deflate_slow over
// longest_match_slow).
package zlibng

import "github.com/W-Floyd/go-rankflate/internal/core"

// zlibNGSlowModel is zlib-ng's deflate_slow above a max_chain of 1024
// (its level 9, deflate.c and match_tpl.h, v2.3): zlib's lazy evaluation
// and hash, without TOO_FAR, over longest_match_slow. Params.Table is the
// level. A block that is the replay's costs one bit.
type ZlibNGSlowModel struct{}

func init() { core.Register(ZlibNGSlowModel{}) }

// modelZlibNGSlow is zlibNGSlowModel's ID.
const ModelZlibNGSlow = 3

func (ZlibNGSlowModel) ID() int      { return ModelZlibNGSlow }
func (ZlibNGSlowModel) Name() string { return "zlib-ng-slow" }

func (ZlibNGSlowModel) Valid(p core.Params) bool {
	return p == core.Params{Model: ModelZlibNGSlow, Table: 9}
}

// zlibNGSlowParams are the zlib-family parameters it searches with.
func zlibNGSlowParams(level int) core.Params {
	p := core.ZlibParams(level, 0)
	p.TooFar = 0
	return p
}

func (ZlibNGSlowModel) PredictorParams(p core.Params) core.Params { return zlibNGSlowParams(p.Table) }

func (ZlibNGSlowModel) NewCoder(m *core.ModelState) core.BlockCoder {
	m.SearchFn, m.Exact, m.Finder.SkipZero = bestSlow, true, true
	return core.ZlibCoder{M: m}
}

// Rival: it does not recognize streams, the slow search costing too much
// to replay on every one; it races the zlib family's fit when that is the
// level it applies to, unless maxK caps the search.
func (ZlibNGSlowModel) Rival(p core.Params, maxK int) (core.Params, bool) {
	q := core.ZlibParams(9, 0)
	if p.Model != 0 || p.K != q.K || p.MaxLazy != q.MaxLazy || p.GoodLength != q.GoodLength || p.NiceLength != q.NiceLength || maxK < q.K {
		return core.Params{}, false
	}
	return core.Params{Model: ModelZlibNGSlow, Table: 9}, true
}

// bestSlow is zlib-ng's longest_match_slow (after fast_zlib), which it
// uses above a max_chain of 1024: the longest match at i longer than from
// (or 2), the first found of equals, k chain entries at most. It walks the
// chain of whichever position inside the match so far has the farthest
// head, the candidates being that chain's entries less the offset.
func bestSlow(f *core.Finder, i, k, nice, from int) (int, int) {
	buf := f.Buf
	maxL := f.MaxLen(i)
	if maxL < core.MinMatch || from >= maxL {
		return 0, 0
	}
	nice = min(nice, maxL)
	hi := f.Hash(i)
	// head is zlib-ng's, which holds i: it inserts before searching.
	head := func(p int) int {
		if h := f.Hash(p); h != hi {
			return int(f.Head[h])
		}
		return i
	}
	c := int(f.Head[hi])
	limitBase := max(f.Lo(i), -1)
	if c < 0 || c <= limitBase {
		return 0, 0
	}
	best, dist := max(from, core.MinMatch-1), 0
	off, limit := 0, limitBase
	if best >= core.MinMatch {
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
		if buf[m+best] != buf[i+best] || buf[m+best-1] != buf[i+best-1] {
			// no longer than best
		} else if l := core.MatchLen(buf, m, i, maxL); l > best {
			best, dist = l, i-m
			if best >= nice {
				return best, dist
			}
			if l > core.MinMatch && m+l < i {
				// Re-root at the farthest chain among the match's positions,
				// or that of its last 3 bytes and the next.
				c, off = m, 0
				next := c
				for j := 0; j <= l-core.MinMatch; j++ {
					if p := f.Next(c + j); p < next {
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
		if c = f.Next(c); c <= limit {
			break
		}
	}
	if dist == 0 {
		return 0, 0
	}
	return best, dist
}
