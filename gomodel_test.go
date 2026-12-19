package rankflate

import (
	"bytes"
	"compress/flate"
	"context"
	"math/rand/v2"
	"os"
	"testing"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

// oldStream is a stream of an earlier Go toolchain's BestSpeed encoder,
// which the installed one no longer reproduces.
func oldStream(t testing.TB) (comp, plain []byte) {
	comp, err := os.ReadFile("testdata/gofast/old-addr.deflate")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := gzip.ParseBlocks(bytes.NewReader(comp), int64(len(comp)), 0, nil, func(_ *gzip.Block, p []byte) error {
		plain = append(plain, p...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return comp, plain
}

// TestGoModel requires the encoders the go-table model mimics to be
// recognized and coded in almost nothing, whole and cut at every block,
// and everything else to stay with the zlib family.
func TestGoModel(t *testing.T) {
	pay := testPayloads(t)
	oc, op := oldStream(t)
	type row struct {
		name      string
		comp      []byte
		want      []byte
		model     int
		table     int
		maxWhole  int // side information, whole stream
		maxPerCut int // side information per chunk, every block a chunk
	}
	rows := []row{
		{"old", oc, op, 1, 1, 40, 300},
		{"text", flateAt(t, pay["text"], 1), pay["text"], 1, 0, 40, 2500},
		{"mixed", flateAt(t, pay["mixed"], 1), pay["mixed"], 1, 0, 40, 2500},
		{"vec", flateAt(t, pay["vec"], 1), pay["vec"], 1, 0, 40, 2500},
		{"huffman-only", flateAt(t, pay["text"], flate.HuffmanOnly), pay["text"], 1, 0, 80, 2500},
		{"flate6", flateAt(t, pay["text"], 6), pay["text"], 0, 0, 1 << 20, 1 << 20},
		{"flate9", flateAt(t, pay["text"], 9), pay["text"], 0, 0, 1 << 20, 1 << 20},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			starts := blockStarts(t, r.comp)
			comp := r.comp[:(starts[len(starts)-1]+7)/8]
			p, err := Detect(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, 4096)
			if err != nil {
				t.Fatal(err)
			}
			if p.Model != r.model || r.model != 0 && p.Table != r.table {
				t.Fatalf("Detect chose %v, want model %d table %d", p, r.model, r.table)
			}
			if n := roundTrip(t, p, comp, r.want, []int64{0, starts[len(starts)-1]}); n > r.maxWhole {
				t.Errorf("whole stream: %d bytes of side information, want at most %d", n, r.maxWhole)
			}
			// Each block a chunk: the encoder's state at a chunk's start is
			// rebuilt from the 32 KiB window and only approximate.
			if n := roundTrip(t, p, comp, r.want, starts); n > r.maxPerCut*(len(starts)-1) {
				t.Errorf("every block a chunk: %d bytes of side information over %d chunks", n, len(starts)-1)
			}
			rng := rand.New(rand.NewPCG(5, 6))
			for range 3 {
				roundTrip(t, p, comp, r.want, randomCuts(rng, starts, 1+rng.IntN(8)))
			}
		})
	}
}

// TestGoModelStream runs the model through the stream API: chunked at
// 1 MiB and smaller, verified, rebuilt whole and in a range, and
// deterministic.
func TestGoModelStream(t *testing.T) {
	pay := testPayloads(t)
	oc, op := oldStream(t)
	ctx := context.Background()
	for name, c := range map[string]struct{ comp, want []byte }{
		"new": {flateAt(t, pay["text"], 1), pay["text"]},
		"old": {oc, op},
	} {
		starts := blockStarts(t, c.comp)
		comp := c.comp[:(starts[len(starts)-1]+7)/8]
		for _, cs := range []int{20 << 10, 1 << 20} {
			var plain, side, side2, out bytes.Buffer
			o := &Options{ChunkSize: cs, Verify: true, VerifySample: 1}
			res, err := AnalyzeStream(ctx, bytes.NewReader(comp), int64(len(comp)), &plain, &side, o)
			if err != nil {
				t.Fatalf("%s %d: %v", name, cs, err)
			}
			if res.Params.Model != 1 {
				t.Fatalf("%s %d: parameters %v", name, cs, res.Params)
			}
			if _, err := AnalyzeStream(ctx, bytes.NewReader(comp), int64(len(comp)), &bytes.Buffer{}, &side2, o); err != nil || !bytes.Equal(side.Bytes(), side2.Bytes()) {
				t.Fatalf("%s %d: analysis is not deterministic: %v", name, cs, err)
			}
			x := res.Index
			if err := RebuildStream(ctx, &x, bytes.NewReader(plain.Bytes()), bytes.NewReader(side.Bytes()), &out, nil); err != nil || !bytes.Equal(out.Bytes(), comp) {
				t.Fatalf("%s %d: rebuild: %v", name, cs, err)
			}
			if len(x.Chunks) > 1 {
				k := len(x.Chunks) - 1
				a := x.Chunks[k]
				out.Reset()
				pl := plain.Bytes()
				if err := RebuildChunks(ctx, &x, k, k+1, pl[max(0, a.Plain-32768):a.Plain], bytes.NewReader(pl[a.Plain:]), bytes.NewReader(side.Bytes()[a.Side:]), &out, nil); err != nil || !bytes.Equal(out.Bytes(), comp[a.Byte:]) {
					t.Fatalf("%s %d: last chunk: %v", name, cs, err)
				}
			}
			t.Logf("%s chunk %d: %d chunks, side %d of %d", name, cs, len(x.Chunks), side.Len(), len(comp))
		}
	}
}
