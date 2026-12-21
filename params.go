package rankflate

import "fmt"

// Params are a stream's predictor settings; Detect fits them on a sample.
type Params struct {
	// K is how many candidates, nearest first, the predicted match is the
	// longest of: zlib's max_chain, counting only true 3-byte matches.
	K int
	// MaxLazy: below this length the match one byte on is looked up, and a
	// longer one there predicts a literal (zlib's lazy evaluation). Zero
	// turns lazy evaluation off, as in zlib's fast levels.
	MaxLazy int
	// GoodLength: after a match this long the lookahead searches K/4.
	GoodLength int
	// NiceLength: a search stops at a match this long.
	NiceLength int
	// MaxInsert: zero inserts every position into the chains; otherwise
	// the inside of a match longer than this is not inserted (zlib's fast
	// levels), except, with zlib-ng's hash, its last position, as zlib-ng
	// does.
	MaxInsert int
	// TooFar: zero, or a length-3 match farther than this is not predicted
	// (zlib's TOO_FAR, 4096, in its lazy levels).
	TooFar int
	// MaxDist is the farthest match predicted: zero for 32768, zlib's
	// MAX_DIST is 32506.
	MaxDist int
	// Hash selects the chains' hash: 0 zlib's, 1 zlib-ng's.
	Hash int
	// MinLength: zero, or a shorter match is not predicted (zlib-ng takes
	// 4 in its fast levels).
	MinLength int
	// EarlyExit: 1 for zlib-ng's search below level 5, which stops at the
	// first candidate passing its prefilter that is not longer.
	EarlyExit int
	// Model selects the predictor family: 0 is the zlib family above;
	// other models may use those fields too (see Model).
	Model int
	// Table selects a model's variant (the go-table model's encoder).
	Table int
}

func (p Params) maxDist() int {
	if p.MaxDist == 0 {
		return windowSize
	}
	return p.MaxDist
}

func (p Params) valid() bool {
	if p.Model != 0 {
		m := modelByID(p.Model)
		return m != nil && m.Valid(p)
	}
	return p.Table == 0 && p.validZlib()
}

// validZlib says whether the zlib family's fields are valid parameters.
func (p Params) validZlib() bool {
	return p.K >= 1 && p.K <= 1<<16 && p.MaxLazy >= 0 && p.MaxLazy <= maxMatch+1 &&
		p.GoodLength >= 0 && p.GoodLength <= maxMatch+1 && p.NiceLength >= minMatch && p.NiceLength <= maxMatch &&
		p.MaxInsert >= 0 && p.MaxInsert <= maxMatch && p.TooFar >= 0 && p.TooFar <= windowSize &&
		p.MaxDist >= 0 && p.MaxDist <= windowSize && (p.MaxDist == 0 || p.MaxDist >= minMatch) && p.Hash >= 0 && p.Hash <= 1 &&
		p.MinLength >= 0 && p.MinLength <= maxMatch && p.EarlyExit >= 0 && p.EarlyExit <= 1
}

func (p Params) String() string {
	if p.Model == 0 {
		return p.zlibString()
	}
	if d, ok := modelByID(p.Model).(Describer); ok {
		return d.Describe(p)
	}
	return fmt.Sprintf("model=%s table=%d", modelName(p.Model), p.Table)
}

// zlibString formats the zlib family's fields.
func (p Params) zlibString() string {
	return fmt.Sprintf("K=%d lazy=%d good=%d nice=%d ins=%d far=%d dist=%d hash=%d min=%d early=%d", p.K, p.MaxLazy, p.GoodLength, p.NiceLength, p.MaxInsert, p.TooFar, p.MaxDist, p.Hash, p.MinLength, p.EarlyExit)
}

// zlibFields are the zlib family's fields in header order.
func (p Params) zlibFields() []int {
	return []int{p.K, p.MaxLazy, p.GoodLength, p.NiceLength, p.MaxInsert, p.TooFar, p.MaxDist, p.Hash, p.MinLength, p.EarlyExit}
}

// withZlibFields is p with the zlib family's fields set from v, in header
// order.
func (p Params) withZlibFields(v []int) Params {
	p.K, p.MaxLazy, p.GoodLength, p.NiceLength, p.MaxInsert, p.TooFar, p.MaxDist, p.Hash, p.MinLength, p.EarlyExit = v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7], v[8], v[9]
	return p
}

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
