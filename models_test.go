package rankflate

import (
	"bytes"
	"compress/flate"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/W-Floyd/go-rankflate/internal/models/zlibexact"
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

// TestModels requires the encoders the registered models mimic to be
// recognized and coded in almost nothing, whole and cut at every block,
// and everything else to stay with the zlib family.
func TestModels(t *testing.T) {
	pay := testPayloads(t)
	oc, op := oldStream(t)
	type row struct {
		name      string
		comp      []byte
		want      []byte
		model     int
		table     int // -1 for any
		maxWhole  int // side information, whole stream
		maxPerCut int // side information per chunk, every block a chunk
	}
	rows := []row{
		{"old", oc, op, 1, 1, 40, 300},
		{"text", flateAt(t, pay["text"], 1), pay["text"], 1, 0, 40, 2500},
		{"mixed", flateAt(t, pay["mixed"], 1), pay["mixed"], 1, 0, 40, 2500},
		{"vec", flateAt(t, pay["vec"], 1), pay["vec"], 1, 0, 40, 2500},
		{"huffman-only", flateAt(t, pay["text"], flate.HuffmanOnly), pay["text"], 1, 0, 80, 2500},
	}
	// Go 1.8-1.26's levels 2-9, at Table = level + 8: streams Go 1.26
	// wrote (internal/models/gotable/goflateclassic/testdata).
	classic := "internal/models/gotable/goflateclassic/testdata/"
	in, err := os.ReadFile(classic + "in.txt")
	if err != nil {
		t.Fatal(err)
	}
	for l := 2; l <= 9; l++ {
		comp, err := os.ReadFile(fmt.Sprintf("%sl%d.deflate", classic, l))
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row{fmt.Sprintf("go1.26-flate%d", l), comp, in, 1, l + 8, 40, 2500})
	}
	// compress/flate's own encoders for levels 2-9, at Table = level.
	for l := 2; l <= 9; l++ {
		for _, p := range []string{"text", "mixed"} {
			rows = append(rows, row{fmt.Sprintf("flate%d-%s", l, p), flateAt(t, pay[p], l), pay[p], 1, l, 40, 2500})
		}
	}
	if _, err := os.Stat(zlibNGLib); err == nil {
		for _, p := range []string{"text", "mixed"} {
			rows = append(rows, row{"zlib-ng9-" + p, zlibNGAt(t, pay[p], 9), pay[p], 3, 9, 1200, 2500})
		}
	}
	if _, err := exec.LookPath("libdeflate-gzip"); err == nil {
		for _, l := range []int{1, 2, 4, 5, 6, 8, 9, 10, 11, 12} {
			for _, p := range []string{"text", "mixed"} {
				// Levels 8 and 9 parse mixed alike.
				tb := l
				if p == "mixed" && (l == 8 || l == 9) {
					tb = -1
				}
				rows = append(rows, row{fmt.Sprintf("libdeflate%d-%s", l, p), libdeflateAt(t, pay[p], l), pay[p], 2, tb, 80, 1500})
			}
		}
	}
	if _, err := exec.LookPath("7zz"); err == nil {
		for _, c := range []struct {
			args   string
			passes int // -1 where the stream does not tell
		}{
			{"-mx=1", 1}, {"-mx=5", 1}, {"-mx=7", 3}, {"-mx=9", 10},
			{"-mx=1 -mfb=100", 1}, {"-mx=1 -mpass=4", -1}, {"-mx=5 -mfb=3", -1}, {"-mx=9 -mfb=4", -1}, {"-mx=5 -mfb=64", 1}, {"-mx=9 -mfb=258", 10}, {"-mx=9 -mfb=77", -1},
			{"-mx=5 -mpass=4", -1}, {"-mx=9 -mpass=15", -1}, {"-mx=5 -mmc=8", 1}, {"-mx=9 -mmc=32", 10}, {"-mx=9 -mfb=258 -mpass=15 -mmc=1000", -1},
		} {
			for _, p := range []string{"text", "mixed"} {
				// Each stored block takes two bytes: its length.
				whole := map[string]int{"text": 60, "mixed": 150}[p]
				rows = append(rows, row{"7zip" + strings.ReplaceAll(c.args, " ", "") + "-" + p, sevenZipAt(t, pay[p], strings.Fields(c.args)...), pay[p], 5, c.passes, whole, 300})
			}
		}
	}
	if _, err := exec.LookPath("7zz"); err == nil {
		// So many matches that 7-Zip's search budget ends sections.
		rng := rand.New(rand.NewPCG(7, 8))
		dense := make([]byte, 200<<10)
		for i := range dense {
			dense[i] = 'a' + byte(rng.IntN(2))
		}
		rows = append(rows, row{"7zip-dense", sevenZipAt(t, dense, "-mx=9"), dense, 5, -1, 60, 300})
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			starts := blockStarts(t, r.comp)
			comp := r.comp[:(starts[len(starts)-1]+7)/8]
			p, err := Detect(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, 4096)
			if err != nil {
				t.Fatal(err)
			}
			if p.Model != r.model || r.model != zlibexact.ModelZlibExact && r.table >= 0 && p.Table != r.table {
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

const zlibNGLib = "/opt/homebrew/opt/zlib-ng-compat/lib/libz.dylib"

// zlibNGAt compresses in with zlib-ng's compress2 at level, raw deflate.
func zlibNGAt(t testing.TB, in []byte, level int) []byte {
	cmd := exec.Command("python3", "-I", "-c", "import ctypes,sys\nz=ctypes.CDLL(sys.argv[1]);d=sys.stdin.buffer.read();n=ctypes.c_ulong(len(d)+len(d)//100+1024);o=ctypes.create_string_buffer(n.value)\nassert z.compress2(o,ctypes.byref(n),d,ctypes.c_ulong(len(d)),int(sys.argv[2]))==0\nsys.stdout.buffer.write(o.raw[:n.value])", zlibNGLib, strconv.Itoa(level))
	cmd.Stdin = bytes.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return rawDeflate(t, ".zz", out)
}

// libdeflateAt compresses in with libdeflate-gzip at level, raw deflate.
func libdeflateAt(t testing.TB, in []byte, level int) []byte {
	cmd := exec.Command("libdeflate-gzip", "-"+strconv.Itoa(level), "-c")
	cmd.Stdin = bytes.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return rawDeflate(t, ".gz", out)
}

// sevenZipAt compresses in with 7-Zip as args say, raw deflate.
func sevenZipAt(t testing.TB, in []byte, args ...string) []byte {
	cmd := exec.Command("7zz", append(append([]string{"a", "-tgzip"}, args...), "-si", "-so", "x.gz")...)
	cmd.Stdin = bytes.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return rawDeflate(t, ".gz", out)
}

// TestModelStream runs the models through the stream API: chunked at
// 1 MiB and smaller, verified, rebuilt whole and in a range, and
// deterministic.
func TestModelStream(t *testing.T) {
	pay := testPayloads(t)
	oc, op := oldStream(t)
	ctx := context.Background()
	type stream struct {
		comp, want []byte
		model      int
	}
	streams := map[string]stream{
		"new": {flateAt(t, pay["text"], 1), pay["text"], 1},
		"old": {oc, op, 1},
	}
	if _, err := exec.LookPath("libdeflate-gzip"); err == nil {
		for _, l := range []int{1, 6, 10, 11, 12} {
			streams[fmt.Sprintf("libdeflate%d", l)] = stream{libdeflateAt(t, pay["mixed"], l), pay["mixed"], 2}
		}
	}
	if _, err := exec.LookPath("7zz"); err == nil {
		for _, a := range []string{"-mx=1", "-mx=5", "-mx=7", "-mx=9", "-mx=5 -mfb=64", "-mx=5 -mpass=4", "-mx=9 -mpass=15"} {
			streams["7zip "+a] = stream{sevenZipAt(t, pay["mixed"], strings.Fields(a)...), pay["mixed"], 5}
		}
	}
	for name, c := range streams {
		starts := blockStarts(t, c.comp)
		comp := c.comp[:(starts[len(starts)-1]+7)/8]
		for _, cs := range []int{20 << 10, 1 << 20} {
			var plain, side, side2, out bytes.Buffer
			o := &Options{ChunkSize: cs, Verify: true, VerifySample: 1}
			res, err := AnalyzeStream(ctx, bytes.NewReader(comp), int64(len(comp)), &plain, &side, o)
			if err != nil {
				t.Fatalf("%s %d: %v", name, cs, err)
			}
			if res.Params.Model != c.model {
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
