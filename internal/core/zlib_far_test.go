package core

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// naiveBest is zlib's longest_match a byte at a time.
func naiveBest(f *Finder, i, k, nice, from int) (length, dist int) {
	max := min(MaxMatch, len(f.Buf)-i)
	if max < f.hashLen || from >= max {
		return 0, 0
	}
	length = from
	if length < 2 {
		length = 2
	}
	for c := int(f.Head[f.Hash(i)]); c >= 0 && i-c <= f.maxDist && !(f.SkipZero && c == 0) && k > 0; k-- {
		l := 0
		for l < max && f.Buf[c+l] == f.Buf[i+l] {
			l++
		}
		if l > length {
			length, dist = l, i-c
			if l >= min(nice, max) {
				break
			}
		}
		// Only the nearest entry may be maxDist back.
		if c = f.Next(c); i-c >= f.maxDist {
			break
		}
	}
	if dist == 0 {
		return 0, 0
	}
	return length, dist
}

// TestFarWalk holds searches by the far chains to the plain walk's, and
// that to naiveBest, the far chains expiring now and then.
func TestFarWalk(t *testing.T) {
	const size = 120 << 10
	r := rand.New(rand.NewPCG(1, 2))
	fill := func(fn func(b []byte) []byte) []byte {
		var b []byte
		for len(b) < size {
			b = fn(b)
		}
		return b[:size]
	}
	n := 0
	data := map[string][]byte{
		"zeros": make([]byte, size),
		"few":   fill(func(b []byte) []byte { return append(b, "ACGT"[r.IntN(4)]) }),
		"records": fill(func(b []byte) []byte {
			n++
			return fmt.Appendf(b, "%06d,s%d,%d;", n, r.IntN(8), r.IntN(100))
		}),
		"sparse": fill(func(b []byte) []byte { return append(append(b, make([]byte, r.IntN(300))...), byte(r.IntN(256))) }),
		// Matches overlapping themselves, a few bytes off now and then.
		"periods": fill(func(b []byte) []byte {
			p := make([]byte, 20+r.IntN(200))
			for i := range p {
				p[i] = byte(r.IntN(20) / 18)
			}
			for range 2 + r.IntN(6) {
				b = append(b, p...)
				b[len(b)-1-r.IntN(len(p))] ^= byte(r.IntN(2))
			}
			return b
		}),
		"copies": fill(func(b []byte) []byte {
			if len(b) < 100 || r.IntN(4) == 0 {
				return append(b, byte(r.IntN(8)))
			}
			from := r.IntN(len(b) - 50)
			return append(b, b[from:from+3+r.IntN(47)]...)
		}),
	}
	far, kept, dropped, undone := 0, 0, 0, 0
	for name, buf := range data {
		for trial := range 24 {
			ng := trial%4 == 3
			maxDist := []int{WindowSize, zlibMaxDist, 1 + r.IntN(WindowSize)}[trial%3]
			a, b := NewFinder(buf, maxDist, ng), NewFinder(buf, maxDist, ng)
			a.SkipZero = trial%2 == 0
			b.SkipZero = a.SkipZero
			b.farWorth = farWorth
			k := []int{17, 64, 128, 1024, 4096}[r.IntN(5)]
			made := r.IntN(size)
			both := func(fn func(f *Finder)) { fn(a); fn(b) }
			// step searches at i, then inserts up to the position it returns.
			step := func(i, end int) int {
				if b.far == nil && i >= made {
					b.makeFar(i)
				}
				if b.far != nil && !b.farProbing && r.IntN(100) == 0 {
					b.farUntil = i
				}
				had, probing := b.far != nil, b.farProbing
				nice := []int{MaxMatch, 32, 3 + r.IntN(256)}[r.IntN(3)]
				from := []int{0, 0, r.IntN(40), r.IntN(MaxMatch)}[r.IntN(4)]
				l, d, ex := a.best(i, k, nice, from)
				l2, d2, ex2 := b.best(i, k, nice, from)
				if r.IntN(16) == 0 { // slow
					if l3, d3 := naiveBest(a, i, k, nice, from); l != l3 || d != d3 {
						t.Fatalf("%s trial %d at %d, k %d nice %d from %d maxDist %d ng %v: plain %d,%d, naive %d,%d", name, trial, i, k, nice, from, maxDist, ng, l, d, l3, d3)
					}
				}
				// Whether the chain was exhausted matters where it held
				// nothing at all.
				if l != l2 || d != d2 || l == 0 && from == 0 && ex != ex2 {
					t.Fatalf("%s trial %d at %d, k %d nice %d from %d maxDist %d ng %v: far %d,%d,%v, plain %d,%d,%v", name, trial, i, k, nice, from, maxDist, ng, l2, d2, ex2, l, d, ex)
				}
				if had && b.far == nil {
					dropped++
				} else if probing && !b.farProbing {
					kept++
				}
				to := min(end, i+1+r.IntN(60))
				both(func(f *Finder) { f.insertRun(i, to) })
				return to
			}
			for i := 0; i < size-1; {
				if r.IntN(40) == 0 { // a dry run, kept or not
					both((*Finder).mark)
					to, end := i, min(size-1, i+r.IntN(3000))
					for to < end {
						to = step(to, end)
					}
					keep := r.IntN(2) == 0
					if !keep && b.far != nil && b.farFresh {
						undone++
					}
					both(func(f *Finder) { f.done(keep) })
					if keep {
						i = to
						continue
					}
				}
				i = step(i, size)
			}
			if b.far != nil {
				far++
			}
			both((*Finder).release)
		}
	}
	if far == 0 || kept == 0 || dropped == 0 || undone == 0 {
		t.Fatalf("far chains used in %d trials, kept %d times, dropped %d, undone %d", far, kept, dropped, undone)
	}
}
