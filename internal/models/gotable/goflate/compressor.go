// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.


package goflate

// compressor is compress/flate's, less what its levels 7-9 do not use;
// its writeBlock hands each block's tokens to emit instead of writing.
type compressor struct {
	compressionLevel

	h *huffmanEncoder // huffman encoder, with state

	window     []byte // current window - size depends on encoder level
	windowEnd  int32  // filled bytes in window
	blockStart int32  // window index where current tokens start
	err        error  // stateful error

	// queued output tokens
	tokens tokens         // tokens store for each block
	state  *advancedState // chained encoder for level 7-9

	sync          bool // requesting flush
	byteAvailable bool // if true, still need to process window[index-1].

	// emit receives each block's tokens.
	emit func(t *tokens)
}

// writeBlock hands the block's tokens to emit (compress/flate writes them).
func (d *compressor) writeBlock(tok *tokens, index int32, eof bool) error {
	if index > 0 || eof {
		d.blockStart = index
		d.emit(tok)
	}
	return nil
}
