package rankflate

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

func TestGoPredict(t *testing.T) {
	files, _ := filepath.Glob(os.Getenv("STREAMS") + "/*.deflate")
	tab, _ := atoiEnv("TABLE")
	for _, f := range files {
		comp, _ := os.ReadFile(f)
		pc, err := parseChunk(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, -1)
		if err != nil {
			t.Fatal(err)
		}
		// actual tokens by position
		act := map[int]gzip.Token{}
		pos := 0
		types := map[uint8]int{}
		lens := map[int]int{}
		for _, b := range pc.blocks {
			types[b.typ]++
			lens[b.plainLen()]++
			if b.typ == 0 {
				pos += int(b.len)
				continue
			}
			for _, tk := range b.expand(nil, pc.buf[pos:pos+b.plainLen()]) {
				act[pos] = tk
				pos += tokenLen(tk)
			}
		}
		e := newGoEnc(&goTables[tab])
		total, same, pieces, nomatch := 0, 0, 0, 0
		var toks []gzip.Token
		for s := 0; s < len(pc.buf); s += 65535 {
			end := min(len(pc.buf), s+65535)
			var m bool
			toks, m = e.block(pc.buf, s, end, toks[:0])
			pieces++
			if !m {
				nomatch++
			}
			p := s
			for _, tk := range toks {
				a, ok := act[p]
				total++
				if ok && a == tk {
					same++
				}
				p += tokenLen(tk)
			}
		}
		fmt.Printf("%s: blocks %d types %v pieces %d nomatch %d tokens %d same %d (%.2f%%) actual %d\n", filepath.Base(f), len(pc.blocks), types, pieces, nomatch, total, same, 100*float64(same)/float64(total), len(act))
		n := 0
		for l, c := range lens {
			if n < 6 {
				fmt.Printf("   len %d x%d\n", l, c)
			}
			n++
		}
	}
}

func atoiEnv(k string) (int, error) {
	var v int
	_, err := fmt.Sscan(os.Getenv(k), &v)
	return v, err
}
