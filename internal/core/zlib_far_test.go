package core

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// TestFarWalk holds searches by the far chains to the plain walk's.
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
	far := 0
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
			for i := 0; i < size-1; {
				if b.far == nil && i >= made {
					b.makeFar(i)
				}
				if r.IntN(40) == 0 { // a dry run, kept or not
					to := min(size, i+r.IntN(3000))
					keep := r.IntN(2) == 0
					both(func(f *Finder) { f.mark(i); f.insertRun(i, to); f.done(keep) })
					if keep {
						i = to
						continue
					}
				}
				nice := []int{MaxMatch, 32, 3 + r.IntN(256)}[r.IntN(3)]
				from := []int{0, 0, r.IntN(40), r.IntN(MaxMatch)}[r.IntN(4)]
				l, d, ex := a.best(i, k, nice, from)
				l2, d2, ex2 := b.best(i, k, nice, from)
				// Whether the chain was exhausted matters where it held
				// nothing at all.
				if l != l2 || d != d2 || l == 0 && from == 0 && ex != ex2 {
					t.Fatalf("%s trial %d at %d, k %d nice %d from %d maxDist %d ng %v: far %d,%d,%v, plain %d,%d,%v", name, trial, i, k, nice, from, maxDist, ng, l2, d2, ex2, l, d, ex)
				}
				step := 1 + r.IntN(60)
				both(func(f *Finder) { f.insertRun(i, min(size, i+step)) })
				i += step
			}
			if b.far != nil {
				far++
			}
			both((*Finder).release)
		}
	}
	if far == 0 {
		t.Fatal("no search used the far chains")
	}
}
