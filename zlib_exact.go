package rankflate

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

// params: its parameters are model 0's, not a table's.
func (zlibExactModel) params(int) Params { return Params{} }

func (zlibExactModel) recognize(*parsed, int) (Params, int, int, bool) {
	return Params{}, 0, 0, false
}

func (zlibExactModel) newCoder(m *model) blockCoder {
	// newModel took m.pp from m.p.
	m.f.skipZero = true
	m.exact = true
	return zlibCoder{m}
}

// zlibCoder codes blocks with the zlib family's coder, for models that
// only change its predictor.
type zlibCoder struct{ m *model }

func (c zlibCoder) codeBlock(b *blk) error { return c.m.codeHuffman(b) }
func (zlibCoder) stored(int, int)          {}

// exactOf is p with its blocks coded exactly, if it is model 0's.
func exactOf(p Params) Params {
	if p.Model == 0 {
		p.Model = modelZlibExact
	}
	return p
}
