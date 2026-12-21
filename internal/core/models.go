// Package core is rankflate's engine: the coder every model shares, the
// zlib family (model 0), the chunk format, Detect, and the chunk and stream
// APIs the root package re-exports. Models register with Register.
package core

import (
	"fmt"
	"slices"
)

// A Model is a family of predictors: how an encoder's tokens are guessed
// from the plain text. Model 0, the zlib family, is the coder's own
// (Params' other fields); a registered model brings its own block coder.
// IDs are frozen: they are written in each chunk's header. A model may
// also implement Recognizer, ParamCodec, Describer, Rival, Upgrader and
// PredictorParamser.
type Model interface {
	ID() int
	Name() string
	// Valid says whether p, whose Model is ID, is a set of the model's
	// parameters.
	Valid(p Params) bool
	// NewCoder returns the block coder of a chunk whose plain text, after
	// window bytes of the window, is in m's buffer.
	NewCoder(m *ModelState) BlockCoder
}

// A Recognizer replays the start of pc as each of its variants would have
// encoded it and scores the best one by the tokens it mispredicts. It
// stops a variant once it mispredicts more than bound tokens (a negative
// bound is none). clean means no token missed over enough of them to be
// sure.
type Recognizer interface {
	Recognize(pc *Parsed, bound int) (p Params, misses, tokens int, clean bool)
}

// A ParamCodec writes, in a chunk's header after the model and its Table,
// the rest of its parameters, and reads them back.
type ParamCodec interface {
	AppendParams(dst []byte, p Params) []byte
	ParseParams(p Params, next func() (int, bool)) (Params, bool)
}

// A Describer formats its parameters for Params.String.
type Describer interface {
	Describe(p Params) string
}

// A Rival offers, for the zlib family's fit, parameters of its own that
// Detect races against the fit on the sample, taking them only on a clear
// win. maxK is Detect's cap on K.
type Rival interface {
	Rival(fit Params, maxK int) (Params, bool)
}

// An Upgrader replaces parameters Detect settled on with its own, coding
// the same predictions in less.
type Upgrader interface {
	Upgrade(p Params) (Params, bool)
}

// A PredictorParamser gives the zlib-family parameters the chains are
// built and searched with: the model's own predictor, or what it falls
// back on (fallbackParams by default).
type PredictorParamser interface {
	PredictorParams(p Params) Params
}

// A blockCoder codes the blocks of Huffman type (fixed or dynamic) of a
// chunk, and keeps up with the stored ones. Like the rest of the coder it
// is one code path for encoding and decoding.
type BlockCoder interface {
	// codeBlock codes b, its type and final flag already coded; encoding,
	// b.tokens are the block's.
	CodeBlock(b *Block) error
	// stored is told of a stored block, the plain text from..to.
	Stored(from, to int)
}

// models are the registered models, by ID from 1; model 0 is the zlib
// family. Detect tries them in this order.
var models []Model

// Register adds a model; a model's package calls it from init. IDs must be
// unique: they are frozen in the side information.
func Register(m Model) {
	if m.ID() <= 0 || modelByID(m.ID()) != nil {
		panic(fmt.Sprintf("rankflate: model ID %d registered twice or invalid", m.ID()))
	}
	i := 0
	for i < len(models) && models[i].ID() < m.ID() {
		i++
	}
	models = slices.Insert(models, i, m)
}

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
func RaceModels(pc *Parsed) (best Params, ok, clean bool) {
	bound := -1
	for _, m := range models {
		r, isR := m.(Recognizer)
		if !isR {
			continue
		}
		p, misses, tokens, c := r.Recognize(pc, bound)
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

// predictorParams are the parameters model p's chains are built with.
func predictorParams(p Params) Params {
	if p.Model == 0 {
		return p
	}
	if pp, ok := modelByID(p.Model).(PredictorParamser); ok {
		return pp.PredictorParams(p)
	}
	return fallbackParams
}
