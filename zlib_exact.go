package rankflate

import "encoding/binary"

// zlibExactModel is the zlib family (model 0) with a block that is the
// predictor's tokens coded in one bit, which a block-by-block replay of
// zlib, gzip, pigz or zlib-ng mostly is: model 0 pays a fraction of a bit
// for every token. Its header carries model 0's parameters; Detect fits
// those and then takes this model.
type zlibExactModel struct{}

// modelZlibExact is zlibExactModel's ID.
const modelZlibExact = 4

func (zlibExactModel) ID() int      { return modelZlibExact }
func (zlibExactModel) Name() string { return "zlib-exact" }

// Valid: its parameters are model 0's.
func (zlibExactModel) Valid(p Params) bool { return p.Table == 0 && p.validZlib() }

func (zlibExactModel) AppendParams(dst []byte, p Params) []byte {
	for _, v := range p.zlibFields() {
		dst = binary.AppendUvarint(dst, uint64(v))
	}
	return dst
}

func (zlibExactModel) ParseParams(p Params, next func() (int, bool)) (Params, bool) {
	v := make([]int, 10)
	for i := range v {
		var ok bool
		if v[i], ok = next(); !ok {
			return p, false
		}
	}
	return p.withZlibFields(v), true
}

func (zlibExactModel) Describe(p Params) string { return p.zlibString() + " exact" }

func (zlibExactModel) PredictorParams(p Params) Params {
	p.Model = 0
	return p
}

// Upgrade takes the zlib family's parameters.
func (zlibExactModel) Upgrade(p Params) (Params, bool) {
	if p.Model != 0 {
		return p, false
	}
	p.Model = modelZlibExact
	return p, true
}

func (zlibExactModel) NewCoder(m *model) blockCoder {
	m.f.skipZero = true
	m.exact = true
	return zlibCoder{m}
}

// zlibCoder codes blocks with the zlib family's coder, for models that
// only change its predictor.
type zlibCoder struct{ m *model }

func (c zlibCoder) codeBlock(b *blk) error { return c.m.codeHuffman(b) }
func (zlibCoder) stored(int, int)          {}
