package goflateclassic

import (
	"bytes"
	"fmt"
	"os"
	"testing"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

// TestMatchesGo126 requires the vendored levels to give the tokens and
// block cuts Go 1.26's compress/flate wrote (testdata/gen.go).
func TestMatchesGo126(t *testing.T) {
	in, err := os.ReadFile("testdata/in.txt")
	if err != nil {
		t.Fatal(err)
	}
	type tok struct{ l, d int }
	for level := 2; level <= 9; level++ {
		comp, err := os.ReadFile(fmt.Sprintf("testdata/l%d.deflate", level))
		if err != nil {
			t.Fatal(err)
		}
		var want [][]tok
		if _, _, _, err := gzip.ParseBlocks(bytes.NewReader(comp), int64(len(comp)), 0, nil, func(b *gzip.Block, _ []byte) error {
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
		}); err != nil {
			t.Fatal(err)
		}
		var got [][]tok
		var cur []tok
		c := New(level, func(l, d int) { cur = append(cur, tok{l, d}) }, func() { got = append(got, cur); cur = nil })
		c.Write(in)
		c.Close()
		if len(got) != len(want) {
			t.Errorf("level %d: %d blocks, want %d", level, len(got), len(want))
			continue
		}
		for k := range want {
			n := 0
			for n < len(got[k]) && n < len(want[k]) && got[k][n] == want[k][n] {
				n++
			}
			if n != len(got[k]) || n != len(want[k]) {
				t.Errorf("level %d block %d: tokens agree for %d of %d (want %d)", level, k, n, len(got[k]), len(want[k]))
			}
		}
	}
}
