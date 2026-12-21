// Package goflate is compress/flate's fast encoders (levels 1-6, go1.27.4,
// from klauspost/compress), vendored to replay them: the standard library
// does not export them. The files but this one are compress/flate's, less
// what only its Writer uses.
package goflate

// shortBlock: an input block shorter than this gets no tokens, only a
// count (every level's minNonLiteralBlockSize).
const shortBlock = 1 + 1 + 12 - 1

// An Encoder runs one level's fast encoder over successive input blocks,
// as the Writer's deflateFast does, its history and tables carried over.
type Encoder struct {
	e fastEnc
	t tokens
}

// NewEncoder returns level's encoder, 1 to 6.
func NewEncoder(level int) *Encoder { return &Encoder{e: newFastEnc(level)} }

// Block encodes src, the input block after the ones before, and returns
// the token count deflateFast reads: 0 makes a stored block, more than
// len(src)-len(src)/16 a Huffman-only one. each, if not nil, is called for
// every token in order: length 0 for a literal, else a match of length at
// dist. Inputs too short to search are all literals.
func (e *Encoder) Block(src []byte, each func(length, dist int)) int {
	e.t.Reset()
	e.e.encode(&e.t, src)
	n := int(e.t.n)
	if each == nil {
		return n
	}
	if len(src) < shortBlock {
		for range src {
			each(0, 0)
		}
		return n
	}
	for _, t := range e.t.tokens[:n] {
		if t < matchType {
			each(0, 0)
			continue
		}
		each(int(t.length())+3, int(t.offset()&matchOffsetOnlyMask)+minOffsetSize)
	}
	return n
}
