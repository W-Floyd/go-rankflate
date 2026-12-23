// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goflateclassic

import (
	"encoding/binary"
	"math/bits"
)

// compressor is compress/flate's (go1.26), less what its levels 2-9 do not
// use; its writeBlock hands each block's tokens to emit instead of writing.
type compressor struct {
	compressionLevel

	bulkHasher func([]byte, []uint32)

	// input window: unprocessed data is window[index:windowEnd]
	index         int
	window        []byte
	windowEnd     int
	blockStart    int  // window index where current tokens start
	byteAvailable bool // if true, still need to process window[index-1].

	sync bool // requesting flush

	// queued output tokens
	tokens []token

	// deflate state
	length         int
	offset         int
	maxInsertIndex int
	err            error

	// Input hash chains
	// hashHead[hashValue] contains the largest inputIndex with the specified hash value
	// If hashHead[hashValue] is within the current window, then
	// hashPrev[hashHead[hashValue] & windowMask] contains the previous index
	// with the same hash value.
	chainHead  int
	hashHead   [hashSize]uint32
	hashPrev   [windowSize]uint32
	hashOffset int

	// hashMatch must be able to contain hashes for the maximum match length.
	hashMatch [maxMatchLength - 1]uint32

	// emit receives each block's tokens.
	emit func(t []token)
}

// writeBlock hands the block's tokens to emit (compress/flate writes them).
func (d *compressor) writeBlock(tokens []token, index int) error {
	if index > 0 {
		d.blockStart = index
		d.emit(tokens)
	}
	return nil
}

// matchLen is compress/flate's, 8 bytes at a time: how many of a's and b's
// first max bytes match.
func matchLen(a, b []byte, max int) int {
	a, b = a[:max], b[:max]
	n := 0
	for ; max-n >= 8; n += 8 {
		if x := binary.LittleEndian.Uint64(a[n:]) ^ binary.LittleEndian.Uint64(b[n:]); x != 0 {
			return n + bits.TrailingZeros64(x)>>3
		}
	}
	for ; n < max && a[n] == b[n]; n++ {
	}
	return n
}
