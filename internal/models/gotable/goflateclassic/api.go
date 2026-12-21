// Package goflateclassic is compress/flate's levels 2-9 as Go 1.8 to 1.26
// wrote them (one hash-chain compressor; Go 1.27 replaced it), vendored to
// replay them. The generated files are compress/flate's as written (go
// generate; ../goflate/gen says how, version.go from which toolchain);
// api.go and compressor.go are this package's own.
package goflateclassic

//go:generate go run ../goflate/gen -profile classic -toolchain go1.26.0

// A Compressor runs a level's compressor over the input written to it, as
// a Writer does without Flush, reporting each block.
type Compressor struct {
	d    compressor
	stop bool
}

// New returns level's compressor, 2 to 9; each gets every block's tokens
// in order (length 0 for a literal, else a match of length at dist), end
// the end of each block.
func New(level int, each func(length, dist int), end func()) *Compressor {
	c := &Compressor{}
	d := &c.d
	d.compressionLevel = levels[level]
	d.initDeflate()
	d.emit = func(ts []token) {
		for _, t := range ts {
			if t < matchType {
				each(0, 0)
				continue
			}
			each(int(t.length())+baseMatchLength, int(t.offset())+baseMatchOffset)
		}
		end()
	}
	return c
}

// Stop ends the simulation at the next window's worth of input.
func (c *Compressor) Stop() { c.stop = true }

// Prime gives the compressor the history before its input, as a Writer
// made by NewWriterDict (fillWindow): every position hashed, none pending.
func (c *Compressor) Prime(dict []byte) {
	d := &c.d
	if len(dict) > windowSize {
		dict = dict[len(dict)-windowSize:]
	}
	n := copy(d.window[d.windowEnd:], dict)
	loops := (n + 256 - minMatchLength) / 256
	for j := range loops {
		index := j * 256
		end := min(index+256+minMatchLength-1, n)
		toCheck := d.window[index:end]
		dstSize := len(toCheck) - minMatchLength + 1
		if dstSize <= 0 {
			continue
		}
		dst := d.hashMatch[:dstSize]
		d.bulkHasher(toCheck, dst)
		for i, val := range dst {
			di := i + index
			hh := &d.hashHead[val&hashMask]
			d.hashPrev[di&windowMask] = *hh
			*hh = uint32(di + d.hashOffset)
		}
	}
	d.windowEnd += n
	d.index = n
	d.blockStart = d.windowEnd
}

// Write adds b, as compressor.write does.
func (c *Compressor) Write(b []byte) {
	d := &c.d
	for len(b) > 0 && !c.stop {
		d.deflate()
		b = b[d.fillDeflate(b):]
	}
}

// Close flushes what is left, as the Writer's close does.
func (c *Compressor) Close() {
	if c.stop {
		return
	}
	c.d.sync = true
	c.d.deflate()
}
