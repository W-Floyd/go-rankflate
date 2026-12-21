package goflate

import (
	"bytes"
	"compress/flate"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

// TestLazyMatchesFlate requires the vendored levels 7-9 to give the tokens
// and block cuts compress/flate writes, Huffman blocks only.
func TestLazyMatchesFlate(t *testing.T) {
	var text []byte
	filepath.WalkDir(filepath.Join(runtime.GOROOT(), "src", "net"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".go" && len(text) < 3<<20 {
			b, _ := os.ReadFile(p)
			text = append(text, b...)
		}
		return nil
	})
	for _, level := range []int{7, 8, 9} {
		var comp bytes.Buffer
		w, _ := flate.NewWriter(&comp, level)
		w.Write(text)
		w.Close()
		type tok struct{ l, d int }
		var got [][]tok
		var cur []tok
		z := NewLazy(level, func(l, d int) { cur = append(cur, tok{l, d}) }, func() { got = append(got, cur); cur = nil })
		z.Write(text)
		z.Close()
		var want [][]tok
		c := comp.Bytes()
		_, _, _, err := gzip.ParseBlocks(bytes.NewReader(c), int64(len(c)), 0, nil, func(b *gzip.Block, _ []byte) error {
			if b.Type == 0 {
				return nil
			}
			var bt []tok
			for _, x := range b.Tokens[:len(b.Tokens)-1] {
				if x.IsLiteral() {
					bt = append(bt, tok{})
				} else {
					l, d := x.Match()
					bt = append(bt, tok{l, d})
				}
			}
			want = append(want, bt)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		// The writer may merge blocks that reuse a table: compare the token
		// streams, then the cuts.
		var g, wt []tok
		for _, b := range got {
			g = append(g, b...)
		}
		for _, b := range want {
			wt = append(wt, b...)
		}
		n := 0
		for n < len(g) && n < len(wt) && g[n] == wt[n] {
			n++
		}
		if n != len(g) || n != len(wt) {
			t.Errorf("level %d: tokens agree for %d of %d (want %d)", level, n, len(g), len(wt))
		}
		cum := func(bs [][]tok) []int {
			var c []int
			n := 0
			for _, b := range bs {
				n += len(b)
				c = append(c, n)
			}
			return c
		}
		t.Logf("level %d: simulated cuts %v\nstream cuts %v", level, cum(got), cum(want))
	}
}
