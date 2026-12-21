package rankflate

// A Model is a family of predictors: how an encoder's tokens are guessed
// from the plain text. Model 0, the zlib family, is the coder's own
// (Params' other fields); a registered model brings its own block coder.
// IDs are frozen: they are written in each chunk's header.
type Model interface {
	ID() int
	Name() string
	// params returns the Params selecting variant table, or the zero Params
	// if there is none.
	params(table int) Params
	// recognize replays the start of pc as each variant would have encoded
	// it and scores the best one by the tokens it mispredicts. It stops a
	// variant once it mispredicts more than bound tokens (a negative bound
	// is none). clean means no token missed over enough of them to be
	// sure.
	recognize(pc *parsed, bound int) (p Params, misses, tokens int, clean bool)
	// newCoder returns the block coder of a chunk whose plain text, after
	// window bytes of the window, is in m's buffer.
	newCoder(m *model) blockCoder
}

// A blockCoder codes the blocks of Huffman type (fixed or dynamic) of a
// chunk, and keeps up with the stored ones. Like the rest of the coder it
// is one code path for encoding and decoding.
type blockCoder interface {
	// codeBlock codes b, its type and final flag already coded; encoding,
	// b.tokens are the block's.
	codeBlock(b *blk) error
	// stored is told of a stored block, the plain text from..to.
	stored(from, to int)
}

// models are the registered models, by ID from 1; model 0 is the zlib
// family.
var models = []Model{goTableModel{}, libdeflateModel{}, zlibNGSlowModel{}, zlibExactModel{}}

func modelByID(id int) Model {
	for _, m := range models {
		if m.ID() == id {
			return m
		}
	}
	return nil
}

func modelName(id int) string {
	if m := modelByID(id); m != nil {
		return m.Name()
	}
	return "unknown"
}

// raceModels recognizes pc against the registered models. A clean hit is
// returned at once (clean); otherwise the best candidate that missed on
// fewer than half its tokens, if any.
func raceModels(pc *parsed) (best Params, ok, clean bool) {
	bound := -1
	for _, m := range models {
		p, misses, tokens, c := m.recognize(pc, bound)
		if tokens == 0 || misses*2 > tokens {
			continue
		}
		if c {
			return p, true, true
		}
		if bound < 0 || misses < bound {
			best, ok, bound = p, true, misses
		}
	}
	return best, ok, false
}

// fallbackParams are the zlib-family predictor a model's block coder codes
// the tokens it did not predict with, cheaper than raw distances.
var fallbackParams = Params{K: 16, NiceLength: 64, MaxDist: zlibMaxDist}
