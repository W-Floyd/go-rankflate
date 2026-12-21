package rankflate

import (
	"bytes"
	"testing"

	"github.com/W-Floyd/go-rankflate/internal/core"
)

// FuzzHops requires nth to give back every distance hops numbers, the one
// step of the distance coding the decoder does differently: at every
// position, for every distance with a match of at least length bytes, with
// and without a distance skipped, either hash, inserts left out as the fast
// levels do, and maxDist anywhere up to the window.
func FuzzHops(f *testing.F) {
	f.Add([]byte("abcabcabcabdabcabcxabcabcabcabcabcaaaaaaaaaaaaaaaaaaaaaaaaaaabcab"), uint16(0), false, uint8(0))
	f.Add(bytes.Repeat([]byte("ab"), 300), uint16(40), true, uint8(3))
	f.Add(testText(f, 4<<10), uint16(1000), false, uint8(5))
	f.Fuzz(func(t *testing.T, buf []byte, md uint16, ng bool, gaps uint8) {
		if len(buf) > 4<<10 {
			buf = buf[:4<<10]
		}
		maxDist := core.MinMatch + int(md)%(core.WindowSize-core.MinMatch+1)
		fd := core.NewFinder(buf, maxDist, ng)
		for i := range buf {
			for _, l := range []int{3, 4, 7, 32} {
				if i+l > len(buf) {
					continue
				}
				skip := 0
				for d := 1; d <= min(i, core.WindowSize); d++ {
					if core.MatchLen(buf, i-d, i, l) != l {
						continue
					}
					for _, s := range []int{0, skip} {
						h, ok := fd.Hops(i, l, s, d)
						if !ok {
							continue
						}
						if got, ok := fd.Nth(i, l, s, h); !ok || got != d {
							t.Fatalf("i %d length %d skip %d: distance %d is hop %d, which gives %d", i, l, s, d, h, got)
						}
					}
					skip = d
				}
			}
			// Leave out runs of positions, as MaxInsert does inside long
			// matches.
			if gaps == 0 || i%16 >= int(gaps%16) {
				fd.Insert(i)
			}
		}
	})
}
