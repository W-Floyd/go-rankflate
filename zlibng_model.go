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

func (zlibNGSlowModel) params(level int) Params {
	if level != 9 {
		return Params{}
	}
	return Params{Model: modelZlibNGSlow, Table: level}
}

// zlibNGSlowParams are the zlib-family parameters it searches with.
func zlibNGSlowParams(level int) Params {
	p := ZlibParams(level, 0)
	p.TooFar = 0
	return p
}

// recognize never claims a stream: the slow search costs too much to
// replay on every one. Detect races the model when the zlib family's fit
// is the level it applies to (zlibNGSlowFor).
func (zlibNGSlowModel) recognize(*parsed, int) (Params, int, int, bool) {
	return Params{}, 0, 0, false
}

func (zlibNGSlowModel) newCoder(m *model) blockCoder {
	m.pp = zlibNGSlowParams(m.p.Table)
	m.slow, m.exact, m.f.skipZero = true, true, true
	return zlibCoder{m}
}

// zlibNGSlowFor is the zlib-ng model to race against the zlib family's
// fit p, if one applies.
func zlibNGSlowFor(p Params) (Params, bool) {
	q := ZlibParams(9, 0)
	if p.Model != 0 || p.K != q.K || p.MaxLazy != q.MaxLazy || p.GoodLength != q.GoodLength || p.NiceLength != q.NiceLength {
		return Params{}, false
	}
	return Params{Model: modelZlibNGSlow, Table: 9}, true
}
