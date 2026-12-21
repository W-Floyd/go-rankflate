// Package zlibexact is model 4: the zlib family, a block that is its
// prediction coded in one bit.
package zlibexact

import (
	"encoding/binary"
	"github.com/W-Floyd/go-rankflate/internal/core"
)

// zlibExactModel is the zlib family (model 0) with a block that is the
// predictor's tokens coded in one bit, which a block-by-block replay of
// zlib, gzip, pigz or zlib-ng mostly is: model 0 pays a fraction of a bit
// for every token. Its header carries model 0's parameters; Detect fits
// those and then takes this model.
type ZlibExactModel struct{}

func init() { core.Register(ZlibExactModel{}) }

// modelZlibExact is zlibExactModel's ID.
const ModelZlibExact = 4

func (ZlibExactModel) ID() int      { return ModelZlibExact }
func (ZlibExactModel) Name() string { return "zlib-exact" }

// Valid: its parameters are model 0's.
func (ZlibExactModel) Valid(p core.Params) bool { return p.Table == 0 && p.ValidZlib() }

func (ZlibExactModel) AppendParams(dst []byte, p core.Params) []byte {
	for _, v := range p.ZlibFields() {
		dst = binary.AppendUvarint(dst, uint64(v))
	}
	return dst
}

func (ZlibExactModel) ParseParams(p core.Params, next func() (int, bool)) (core.Params, bool) {
	v := make([]int, 10)
	for i := range v {
		var ok bool
		if v[i], ok = next(); !ok {
			return p, false
		}
	}
	return p.WithZlibFields(v), true
}

func (ZlibExactModel) Describe(p core.Params) string { return p.ZlibString() + " exact" }

func (ZlibExactModel) PredictorParams(p core.Params) core.Params {
	p.Model = 0
	return p
}

// Upgrade takes the zlib family's parameters.
func (ZlibExactModel) Upgrade(p core.Params) (core.Params, bool) {
	if p.Model != 0 {
		return p, false
	}
	p.Model = ModelZlibExact
	return p, true
}

func (ZlibExactModel) NewCoder(m *core.ModelState) core.BlockCoder {
	m.Finder.SkipZero = true
	m.Exact = true
	return core.ZlibCoder{M: m}
}
