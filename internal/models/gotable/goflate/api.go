// Package goflate is compress/flate's encoders, levels 1-9, vendored to
// replay them: the standard library does not export them. The generated
// files are compress/flate's as written (go generate; gen says how and
// version.go from which toolchain); api.go and compressor.go are this
// package's own.
package goflate

//go:generate go run ./gen -profile fast -toolchain go1.27.4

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

// A Lazy runs compress/flate's levels 7-9 (deflateLazy) over the input
// written to it, as a Writer does without Flush, reporting each block.
type Lazy struct {
	d    compressor
	stop bool
}

// Stop ends the simulation at the next window's worth of input.
func (z *Lazy) Stop() { z.stop = true }

// NewLazy returns level's compressor, 7 to 9; each gets every block's
// tokens in order, as Block's does.
func NewLazy(level int, each func(length, dist int), end func()) *Lazy {
	z := &Lazy{}
	d := &z.d
	d.state = &advancedState{}
	d.compressionLevel = levels[level]
	d.initDeflate()
	d.emit = func(t *tokens) {
		for _, tk := range t.tokens[:t.n] {
			if tk < matchType {
				each(0, 0)
				continue
			}
			each(int(tk.length())+3, int(tk.offset()&matchOffsetOnlyMask)+minOffsetSize)
		}
		end()
	}
	return z
}

// Prime gives the compressor the history before its input, as a Writer
// made by NewWriterDict (fillWindow): every position hashed, none pending.
func (z *Lazy) Prime(dict []byte) {
	d := &z.d
	s := d.state
	if len(dict) > windowSize {
		dict = dict[len(dict)-windowSize:]
	}
	n := int32(copy(d.window[d.windowEnd:], dict))
	loops := (n + 256 - minMatchLength) / 256
	for j := range loops {
		startindex := j * 256
		end := min(startindex+256+minMatchLength-1, n)
		tocheck := d.window[startindex:end]
		dstSize := len(tocheck) - minMatchLength + 1
		if dstSize <= 0 {
			continue
		}
		dst := s.hashMatch[:dstSize]
		bulkHash4(tocheck, dst)
		for i, val := range dst {
			di := int32(i) + startindex
			newH := val & hashMask
			s.hashPrev[di&windowMask] = s.hashHead[newH]
			s.hashHead[newH] = di + s.hashOffset
		}
	}
	d.windowEnd += n
	s.index = n
	d.blockStart = d.windowEnd
}

// Write adds b, as compressor.write does.
func (z *Lazy) Write(b []byte) {
	d := &z.d
	for len(b) > 0 && !z.stop {
		if int(d.windowEnd) == len(d.window) {
			d.deflateLazy()
		}
		b = b[d.fillDeflate(b):]
	}
}

// Close flushes what is left, as the Writer's close does.
func (z *Lazy) Close() {
	if z.stop {
		return
	}
	z.d.sync = true
	z.d.deflateLazy()
}
