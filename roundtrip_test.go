package rankflate

import (
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/W-Floyd/go-rankflate/internal/core"
	"github.com/W-Floyd/go-rankflate/internal/models/gotable"
	"github.com/W-Floyd/go-rankflate/internal/models/libdeflate"
	"github.com/W-Floyd/go-rankflate/internal/models/sevenzip"
	"github.com/W-Floyd/go-rankflate/internal/models/zlibexact"
	"github.com/W-Floyd/go-rankflate/internal/models/zlibng"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// testText is Go source from GOROOT, n bytes.
func testText(t testing.TB, n int) []byte {
	var out []byte
	filepath.WalkDir(filepath.Join(runtime.GOROOT(), "src", "net"), func(p string, d os.DirEntry, err error) error {
		if err != nil || len(out) >= n || d.IsDir() || filepath.Ext(p) != ".go" {
			return nil
		}
		b, _ := os.ReadFile(p)
		out = append(out, b...)
		return nil
	})
	if len(out) < n {
		t.Fatalf("only %d bytes of text", len(out))
	}
	return out[:n]
}

func testPayloads(t testing.TB) map[string][]byte {
	r := rand.New(rand.NewPCG(1, 2))
	random := make([]byte, 200<<10)
	for i := range random {
		random[i] = byte(r.Uint32())
	}
	text := testText(t, 600<<10)
	// Mostly incompressible, with text between: stored blocks among Huffman ones.
	var mixed []byte
	for i := 0; len(mixed) < 800<<10; i++ {
		if i%3 == 2 {
			mixed = append(mixed, text[i*1000%len(text):][:min(30<<10, len(text)-i*1000%len(text))]...)
		} else {
			mixed = append(mixed, random[i*7919%len(random):][:min(70<<10, len(random)-i*7919%len(random))]...)
		}
	}
	return map[string][]byte{
		"text":  text,
		"rand":  random,
		"mixed": mixed,
		"zeros": make([]byte, 300<<10),
		// Golden vectors': small, with stored and Huffman blocks.
		"vec":   slices.Concat(text[:20<<10], random[:6<<10], text[20<<10:30<<10]),
		"short": []byte("hello, hello, hello world"),
		"empty": nil,
	}
}

func flateAt(t testing.TB, in []byte, level int) []byte {
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, level)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(in)
	w.Close()
	return buf.Bytes()
}

type testStream struct {
	name string
	comp []byte // raw deflate, ending at its last byte
	want []byte
}

// toolStreams compresses each payload with compress/flate at every level,
// and with each external compressor installed.
func toolStreams(t testing.TB) []testStream {
	var ss []testStream
	payloads := testPayloads(t)
	names := slices.Sorted(func(yield func(string) bool) {
		for k := range payloads {
			if !yield(k) {
				return
			}
		}
	})
	for _, name := range names {
		p := payloads[name]
		for _, l := range []int{flate.HuffmanOnly, 0, 1, 2, 4, 6, 9} {
			ss = append(ss, testStream{fmt.Sprintf("%s/flate%d", name, l), flateAt(t, p, l), p})
		}
	}
	if testing.Short() {
		return ss
	}
	in := filepath.Join(t.TempDir(), "in")
	type tool struct {
		bin    string
		levels []int
		args   func(l int) []string
		zlib   bool
	}
	zlibNG := "/opt/homebrew/opt/zlib-ng-compat/lib/libz.dylib"
	tools := []tool{
		{"gzip", []int{1, 3, 4, 6, 9}, func(l int) []string { return []string{"-" + strconv.Itoa(l), "-c"} }, false},
		{"pigz", []int{1, 6, 11}, func(l int) []string { return []string{"-" + strconv.Itoa(l), "-c"} }, false},
		{"libdeflate-gzip", []int{1, 6, 9, 12}, func(l int) []string { return []string{"-" + strconv.Itoa(l), "-c"} }, false},
		{"7zz", []int{1, 5, 7, 9}, func(l int) []string { return []string{"a", "-tgzip", "-mx=" + strconv.Itoa(l), "-si", "-so", "x.gz"} }, false},
		{"zopfli", []int{0}, func(int) []string { return []string{"-c", in} }, false},
		{"python3", []int{1, 6, 9}, func(l int) []string {
			return []string{"-I", "-c", "import ctypes,sys\nz=ctypes.CDLL(sys.argv[1]);d=sys.stdin.buffer.read();n=ctypes.c_ulong(len(d)+len(d)//100+1024);o=ctypes.create_string_buffer(n.value)\nassert z.compress2(o,ctypes.byref(n),d,ctypes.c_ulong(len(d)),int(sys.argv[2]))==0\nsys.stdout.buffer.write(o.raw[:n.value])", zlibNG, strconv.Itoa(l)}
		}, true},
	}
	for _, tl := range tools {
		if _, err := exec.LookPath(tl.bin); err != nil {
			continue
		}
		if tl.zlib {
			if _, err := os.Stat(zlibNG); err != nil {
				continue
			}
		}
		for _, name := range names {
			p := payloads[name]
			if err := os.WriteFile(in, p, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, l := range tl.levels {
				f, _ := os.Open(in)
				cmd := exec.Command(tl.bin, tl.args(l)...)
				cmd.Stdin = f
				out, err := cmd.Output()
				f.Close()
				if err != nil {
					t.Fatalf("%s -%d: %v", tl.bin, l, err)
				}
				label := tl.bin
				if tl.zlib {
					label = "zlib-ng"
				}
				ss = append(ss, testStream{fmt.Sprintf("%s/%s%d", name, label, l), rawDeflate(t, map[bool]string{true: ".zz", false: ".gz"}[tl.zlib], out), p})
			}
		}
	}
	return ss
}

// blockStarts returns every block's start bit, then the bit after the last.
func blockStarts(t testing.TB, comp []byte) []int64 {
	var starts []int64
	end, _, _, err := gzip.ParseBlocks(bytes.NewReader(comp), int64(len(comp)), 0, nil, func(b *gzip.Block, _ []byte) error {
		starts = append(starts, b.StartBit)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return append(starts, end)
}

// roundTrip analyzes comp in chunks cut at the given block boundaries,
// rebuilds each chunk apart, concatenates the bytes they own and requires
// the original bytes and plain text. It returns the side information's
// total size.
func roundTrip(t testing.TB, p Params, comp, want []byte, cuts []int64) int {
	t.Helper()
	var plain, out []byte
	total := 0
	for k := 0; k+1 < len(cuts); k++ {
		start, stop := cuts[k], cuts[k+1]
		if k+2 == len(cuts) {
			stop = -1
		}
		window := plain[len(plain)-min(len(plain), 32768):]
		var pb bytes.Buffer
		side, err := Analyze(p, bytes.NewReader(comp), int64(len(comp)), start, stop, window, &pb)
		if err != nil {
			t.Fatalf("analyze %d-%d: %v", start, stop, err)
		}
		total += len(side)
		var rb bytes.Buffer
		if err := Rebuild(p, side, pb.Bytes(), window, &rb); err != nil {
			t.Fatalf("rebuild %d-%d: %v", start, stop, err)
		}
		// Verify's checks: the parse written back is the rebuild, and the
		// hop counts decode back without changing the side information.
		pc, err := core.ParseChunk(bytes.NewReader(comp), int64(len(comp)), start, stop, window, -1)
		if err != nil {
			t.Fatal(err)
		}
		lb := uint8(start & 7)
		if em, err := core.EmitParsed(pc, comp[start>>3]&(1<<lb-1), lb, rb.Len()); err != nil || !bytes.Equal(em, rb.Bytes()) {
			t.Fatalf("chunk %d-%d: written back from the parse: %v", start, stop, err)
		}
		if again, err := core.EncodeChunk(p, bytes.NewReader(comp), pc, start, nil, true); err != nil || !bytes.Equal(again, side) {
			t.Fatalf("chunk %d-%d: checked encoding: %v", start, stop, err)
		}
		if k+2 < len(cuts) && int64(len(out)+rb.Len()) != stop>>3 {
			t.Fatalf("chunk %d-%d: owns up to byte %d, want %d", start, stop, len(out)+rb.Len(), stop>>3)
		}
		out = append(out, rb.Bytes()...)
		plain = append(plain, pb.Bytes()...)
	}
	if !bytes.Equal(plain, want) {
		t.Fatalf("plain %d bytes differ from %d at %d", len(plain), len(want), firstDiff(plain, want))
	}
	if !bytes.Equal(out, comp) {
		t.Fatalf("rebuilt %d bytes differ from %d at %d", len(out), len(comp), firstDiff(out, comp))
	}
	return total
}

// randomCuts picks block boundaries to cut at, always the first and last.
func randomCuts(r *rand.Rand, starts []int64, n int) []int64 {
	if len(starts) <= 2 {
		return starts
	}
	inner := starts[1 : len(starts)-1]
	pick := map[int64]bool{}
	for range min(n, len(inner)) {
		pick[inner[r.IntN(len(inner))]] = true
	}
	cuts := []int64{starts[0]}
	for _, s := range inner {
		if pick[s] {
			cuts = append(cuts, s)
		}
	}
	return append(cuts, starts[len(starts)-1])
}

// TestRoundTrip requires every corpus stream to rebuild exactly, whole and
// cut into chunks at random block boundaries, with parameters from Detect
// and with ones far off (the go-table model, too, on streams it does not
// predict).
func TestRoundTrip(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for _, s := range toolStreams(t) {
		t.Run(s.name, func(t *testing.T) {
			starts := blockStarts(t, s.comp)
			comp := s.comp[:(starts[len(starts)-1]+7)/8]
			p, err := Detect(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, 4096)
			if err != nil {
				t.Fatal(err)
			}
			if all := detectAll(t, comp); p != all {
				t.Errorf("Detect %v, every candidate on every round %v", p, all)
			}
			roundTrip(t, p, comp, s.want, []int64{0, starts[len(starts)-1]})
			for range 3 {
				roundTrip(t, p, comp, s.want, randomCuts(r, starts, 1+r.IntN(8)))
			}
			// Every block a chunk of its own.
			roundTrip(t, p, comp, s.want, starts)
			for _, q := range []Params{{K: 1, NiceLength: 3}, {K: 7, MaxLazy: 259, GoodLength: 0, NiceLength: 258, MaxInsert: 3, TooFar: 1, MaxDist: 100}, {Model: gotable.ModelGoTable}, {Model: gotable.ModelGoTable, Table: 1}, {Model: libdeflate.ModelLibdeflate, Table: 1}, {Model: libdeflate.ModelLibdeflate, Table: 6}, {Model: libdeflate.ModelLibdeflate, Table: 9}, {Model: libdeflate.ModelLibdeflate, Table: 10}, {Model: libdeflate.ModelLibdeflate, Table: 12}, {Model: zlibng.ModelZlibNGSlow, Table: 9}, {Model: sevenzip.ModelSevenZip, Table: 1, K: 32, NiceLength: 32}, {Model: sevenzip.ModelSevenZip, Table: 1, K: 3, NiceLength: 258, MaxLazy: 1}, {Model: sevenzip.ModelSevenZip, Table: 11, K: 100, NiceLength: 7, MaxLazy: 1}, {Model: zlibexact.ModelZlibExact, K: 1, NiceLength: 3}, {Model: zlibexact.ModelZlibExact, K: 7, MaxLazy: 259, NiceLength: 258, MaxInsert: 3, TooFar: 1, MaxDist: 100, Hash: 1}} {
				roundTrip(t, q, comp, s.want, randomCuts(r, starts, 3))
			}
		})
	}
}

// detectAll is Detect without its shortcuts: every candidate ranked on
// every round, for the tests to hold them to it.
func detectAll(t *testing.T, comp []byte) Params {
	t.Helper()
	pc, err := core.ParseChunk(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, core.DetectSample)
	if err != nil {
		t.Fatal(err)
	}
	mp, mok, clean := core.RaceModels(pc)
	if clean {
		return mp
	}
	ps := core.Candidates()
	for _, round := range []struct{ plain, keep int }{{core.DetectSample / 16, 8}, {core.DetectSample / 4, 2}, {core.DetectSample, 1}} {
		if ps, err = core.Rank(ps, pc.Prefix(round.plain), round.keep); err != nil {
			t.Fatal(err)
		}
	}
	return core.Settle(pc, ps, 4096, 1, core.DetectSample, mp, mok)[0]
}

// TestRebuildRejects requires errors for side information that does not
// fit the call.
func TestRebuildRejects(t *testing.T) {
	text := testText(t, 100<<10)
	comp := flateAt(t, text, 6)
	starts := blockStarts(t, comp)
	end := starts[len(starts)-1]
	p := ZlibParams(6, 0)
	var pb bytes.Buffer
	side, err := Analyze(p, bytes.NewReader(comp), int64(len(comp)), 0, end, nil, &pb)
	if err != nil {
		t.Fatal(err)
	}
	plain := pb.Bytes()
	other := slices.Clone(plain)
	other[len(other)/2] ^= 1
	q := p
	q.K++
	for name, call := range map[string]func() error{
		"params": func() error { return Rebuild(q, side, plain, nil, io.Discard) },
		"plain":  func() error { return Rebuild(p, side, other, nil, io.Discard) },
		"short":  func() error { return Rebuild(p, side, plain[:len(plain)-1], nil, io.Discard) },
		"long": func() error {
			return Rebuild(p, side, append(slices.Clone(plain), 'x'), nil, io.Discard)
		},
		"window": func() error { return Rebuild(p, side, plain, plain[:32768], io.Discard) },
		"version": func() error {
			s := slices.Clone(side)
			s[0]++
			return Rebuild(p, s, plain, nil, io.Discard)
		},
		"empty": func() error { return Rebuild(p, nil, plain, nil, io.Discard) },
		"lead": func() error {
			s := slices.Clone(side)
			s[len(s)-len(side)+leadAt(t, side)] = 1 // claims a lead bit at stream start
			return Rebuild(p, s, plain, nil, io.Discard)
		},
		"truncate": func() error { return Rebuild(p, side[:len(side)/2], plain, nil, io.Discard) },
	} {
		if call() == nil {
			t.Errorf("%s: rebuilt", name)
		}
	}
}

// TestAnalyzeRejects requires errors for chunks that are not block-bounded.
func TestAnalyzeRejects(t *testing.T) {
	comp := flateAt(t, testText(t, 100<<10), 6)
	starts := blockStarts(t, comp)
	end := starts[len(starts)-1]
	p := ZlibParams(6, 0)
	for _, c := range [][2]int64{{0, end - 1}, {1, end}, {0, end + 1}, {end, end}, {-1, end}} {
		if _, err := Analyze(p, bytes.NewReader(comp), int64(len(comp)), c[0], c[1], nil, io.Discard); err == nil {
			t.Errorf("%d-%d: analyzed", c[0], c[1])
		}
	}
	if _, err := Analyze(Params{}, bytes.NewReader(comp), int64(len(comp)), 0, end, nil, io.Discard); err == nil {
		t.Error("zero params: analyzed")
	}
}

// FuzzRoundTrip cuts a stream (the input if it is raw deflate, else the
// input compressed) into chunks and round-trips them, then rebuilds one
// chunk from corrupted side information, which must fail or, if harmless,
// give the same bits.
func FuzzRoundTrip(f *testing.F) {
	text := testText(f, 8<<10)
	for _, l := range []int{-2, 0, 1, 6, 9} {
		f.Add(text[:2<<10], int8(l), uint64(1), uint32(9), byte(1))
		f.Add(flateAt(f, text, l), int8(l), uint64(7), uint32(100), byte(0x80))
	}
	f.Add([]byte{0x01, 0x00, 0x00, 0xff, 0xff}, int8(0), uint64(0), uint32(0), byte(0))
	f.Fuzz(func(t *testing.T, data []byte, level int8, cutSeed uint64, flipAt uint32, flip byte) {
		comp, want := data, []byte(nil)
		var starts []int64
		end, _, _, err := gzip.ParseBlocks(bytes.NewReader(comp), int64(len(comp)), 0, nil, func(b *gzip.Block, p []byte) error {
			starts = append(starts, b.StartBit)
			want = append(want, p...)
			return nil
		})
		if err != nil || len(comp) == 0 {
			l := int(uint8(level))%12 - 2
			comp, want = flateAt(t, data, l), data
			starts = blockStarts(t, comp)
			end, starts = starts[len(starts)-1], starts[:len(starts)-1]
		}
		starts = append(starts, end)
		comp = comp[:(end+7)/8]
		r := rand.New(rand.NewPCG(cutSeed, 1))
		cuts := randomCuts(r, starts, 1+r.IntN(6))
		ps := []Params{ZlibParams(6, 0), ZlibParams(1, 0), {Model: libdeflate.ModelLibdeflate, Table: 1 + r.IntN(12)}, {Model: sevenzip.ModelSevenZip, Table: 1 + r.IntN(15), K: 1 + r.IntN(64), NiceLength: 3 + r.IntN(256), MaxLazy: r.IntN(2)}, {K: 1 + r.IntN(64), MaxLazy: r.IntN(260), GoodLength: r.IntN(260), NiceLength: 3 + r.IntN(256), MaxInsert: r.IntN(259), TooFar: r.IntN(5000), MaxDist: r.IntN(32769)}}
		p := ps[r.IntN(len(ps))]
		if !p.Valid() {
			p.MaxDist = 0
		}
		roundTrip(t, p, comp, want, cuts)

		// Corrupt one chunk's side information.
		k := r.IntN(len(cuts) - 1)
		start, stop := cuts[k], cuts[k+1]
		var plain []byte
		gzip.ParseBlocks(bytes.NewReader(comp), int64(len(comp)), 0, nil, func(b *gzip.Block, p []byte) error {
			if b.StartBit < start {
				plain = append(plain, p...)
			}
			return nil
		})
		window := plain[len(plain)-min(len(plain), 32768):]
		var pb bytes.Buffer
		if k+2 == len(cuts) {
			stop = -1
		}
		side, err := Analyze(p, bytes.NewReader(comp), int64(len(comp)), start, stop, window, &pb)
		if err != nil {
			t.Fatal(err)
		}
		var good bytes.Buffer
		if err := Rebuild(p, side, pb.Bytes(), window, &good); err != nil {
			t.Fatal(err)
		}
		bad := slices.Clone(side)
		if flip == 0 {
			bad = bad[:int(flipAt)%len(bad)]
		} else {
			bad[int(flipAt)%len(bad)] ^= flip
		}
		var got bytes.Buffer
		if err := Rebuild(p, bad, pb.Bytes(), window, &got); err == nil && !bytes.Equal(got.Bytes(), good.Bytes()) {
			t.Fatalf("corrupt side information rebuilt different bits without an error")
		}
	})
}

// TestStream requires AnalyzeStream and RebuildStream to round-trip every
// corpus stream, with the same side information and index whatever the
// worker count, and RebuildChunks to rebuild random ranges of chunks.
func TestStream(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 8))
	for _, s := range toolStreams(t) {
		t.Run(s.name, func(t *testing.T) { checkStream(t, s, r) })
	}
}

// storedBytes is the plain text in comp's stored blocks.
func storedBytes(t *testing.T, comp []byte) int64 {
	var n int64
	if _, _, _, err := gzip.ParseBlocks(bytes.NewReader(comp), int64(len(comp)), 0, nil, func(b *gzip.Block, _ []byte) error {
		if b.Type == 0 {
			n += int64(b.Len)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func checkStream(t *testing.T, s testStream, r *rand.Rand) {
	ctx := context.Background()
	{
		starts := blockStarts(t, s.comp)
		comp := s.comp[:(starts[len(starts)-1]+7)/8]
		// Bytes after the stream, as a gzip trailer, are not read.
		src := append(slices.Clone(comp), 1, 2, 3, 4, 5, 6, 7, 8)
		for _, cs := range []int{1, 40 << 10, 0} {
			var ref []byte
			var refIdx []byte
			// The first run's chunks checkpointed, the second resumes from the first half of
			// them: it encodes only the rest, and its output is the same.
			var saved []Analyzed
			var refParams Params
			for _, workers := range []int{1, 16} {
				pr := new(Progress)
				o := &Options{Workers: workers, ChunkSize: cs, Verify: true, VerifySample: 1 + workers/8, Progress: pr}
				var encoded []int
				var cp Params
				o.Checkpoint = func(p Params, k int, c Analyzed) {
					cp = p
					encoded = append(encoded, k)
					c.Side = slices.Clone(c.Side)
					saved = append(saved, c)
				}
				resumed := 0
				if saved != nil {
					resumed = len(saved) / 2
					keep := saved[:resumed]
					saved = nil
					o.Params = &refParams
					o.Resume = func(k int) (Analyzed, bool) {
						if k < len(keep) {
							return keep[k], true
						}
						return Analyzed{}, false
					}
				}
				var plain, side, out bytes.Buffer
				stop := pollProgress(t, pr)
				res, err := AnalyzeStream(ctx, bytes.NewReader(src), int64(len(src)), &plain, &side, o)
				stop()
				if err != nil {
					t.Fatalf("%s %+v: %v", s.name, o, err)
				}
				x := res.Index
				refParams = res.Params
				if len(encoded) > 0 && cp != res.Params {
					t.Fatalf("%s %+v: checkpointed with %v, the stream's are %v", s.name, o, cp, res.Params)
				}
				o.Params = nil // rebuilding with it requires every chunk made with it: not adapted ones
				if len(encoded) != len(x.Chunks)-resumed || len(encoded) > 0 && (encoded[0] != resumed || encoded[len(encoded)-1] != len(x.Chunks)-1) {
					t.Fatalf("%s %+v: %d of %d chunks resumed, then encoded %v", s.name, o, resumed, len(x.Chunks), encoded)
				}
				if sn := pr.Snapshot(); sn.Phase != PhaseDone || sn.Done != x.End || sn.Total != x.End || sn.SideBytes != x.Side ||
					sn.ChunksDone != int64(len(x.Chunks)) || sn.DecodedPlain != x.Plain || sn.ChunksInFlight != 0 || sn.ChunksWaiting != 0 {
					t.Fatalf("%s %+v: analysis progress at the end %+v", s.name, o, sn)
				}
				if !bytes.Equal(plain.Bytes(), s.want) {
					t.Fatalf("%s %+v: plain differs", s.name, o)
				}
				if want := storedBytes(t, comp); res.Stored != want {
					t.Fatalf("%s %+v: Stored %d, want %d", s.name, o, res.Stored, want)
				}
				if x.End != int64(len(comp)) || x.Plain != int64(plain.Len()) || x.Side != int64(side.Len()) {
					t.Fatalf("%s %+v: index totals %d/%d/%d, want %d/%d/%d", s.name, o, x.End, x.Plain, x.Side, len(comp), plain.Len(), side.Len())
				}
				enc := x.Encode()
				var y Index
				if err := y.Parse(enc); err != nil || !reflect.DeepEqual(&y, &x) {
					t.Fatalf("%s %+v: index does not parse back: %v", s.name, o, err)
				}
				if ref == nil {
					ref, refIdx = slices.Clone(side.Bytes()), enc
				} else if !bytes.Equal(ref, side.Bytes()) || !bytes.Equal(refIdx, enc) {
					t.Fatalf("%s chunk size %d: output depends on the worker count, or on resuming", s.name, cs)
				}
				stop = pollProgress(t, pr)
				err = RebuildStream(ctx, &x, bytes.NewReader(plain.Bytes()), bytes.NewReader(side.Bytes()), &out, o)
				stop()
				if err != nil {
					t.Fatalf("%s %+v: rebuild: %v", s.name, o, err)
				}
				if sn := pr.Snapshot(); sn.Phase != PhaseDone || sn.Done != int64(out.Len()) || sn.Total != sn.Done ||
					sn.PlainRead != x.Plain || sn.SideRead != x.Side || sn.ChunksDone != int64(len(x.Chunks)) {
					t.Fatalf("%s %+v: rebuild progress at the end %+v", s.name, o, sn)
				}
				if !bytes.Equal(out.Bytes(), comp) {
					t.Fatalf("%s %+v: rebuilt %d bytes differ from %d at %d", s.name, o, out.Len(), len(comp), firstDiff(out.Bytes(), comp))
				}
				// A range of chunks.
				from := r.IntN(len(x.Chunks))
				to := from + 1 + r.IntN(len(x.Chunks)-from)
				a, end := x.Chunks[from], x.End
				if to < len(x.Chunks) {
					end = x.Chunks[to].Byte
				}
				pl := plain.Bytes()
				out.Reset()
				err = RebuildChunks(ctx, &x, from, to, pl[max(0, a.Plain-32768):a.Plain],
					bytes.NewReader(pl[a.Plain:]), bytes.NewReader(side.Bytes()[a.Side:]), &out, o)
				if err != nil || !bytes.Equal(out.Bytes(), comp[a.Byte:end]) {
					t.Fatalf("%s %+v: chunks %d-%d: %v", s.name, o, from, to, err)
				}
				if sn := pr.Snapshot(); sn.Phase != PhaseDone || sn.Done != int64(out.Len()) || sn.Total != sn.Done || sn.ChunksDone != int64(to-from) {
					t.Fatalf("%s %+v: chunks %d-%d: progress at the end %+v", s.name, o, from, to, sn)
				}
				bad := slices.Clone(side.Bytes())
				bad[len(bad)/2] ^= 0x10
				out.Reset()
				err = RebuildStream(ctx, &x, bytes.NewReader(pl), bytes.NewReader(bad), &out, o)
				if err == nil && !bytes.Equal(out.Bytes(), comp) {
					t.Errorf("%s %+v: corrupt side information rebuilt different bytes without an error", s.name, o)
				}
				if sn := pr.Snapshot(); err != nil && (sn.Phase != PhaseFailed || sn.Done >= sn.Total) {
					t.Errorf("%s %+v: failed rebuild's progress %+v", s.name, o, sn)
				}
			}
		}
	}
}

// pollProgress samples p from a goroutine until stopped, requiring Done to
// grow monotonically within a run, stay within Total, and reach it only in
// PhaseDone.
func pollProgress(t *testing.T, p *Progress) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var last int64
		lastPhase := p.Snapshot().Phase
		for {
			sn := p.Snapshot()
			if (lastPhase == PhaseDone || lastPhase == PhaseFailed) && sn.Phase != lastPhase {
				last = 0 // a new run on the same Progress
			}
			lastPhase = sn.Phase
			if sn.Done < last || sn.Done > sn.Total && sn.Total > 0 || sn.Done == sn.Total && sn.Total > 0 && sn.Phase != PhaseDone {
				t.Errorf("progress %+v after Done %d", sn, last)
				return
			}
			last = sn.Done
			select {
			case <-quit:
				return
			default:
				runtime.Gosched()
			}
		}
	}()
	return func() { close(quit); <-done }
}

// TestPlainMismatch requires AnalyzeStream to fail when the plain text
// TestAnalysisChecks requires analysis to fail, and progress to end
// failed, on plain text from rapidgzip other than the parse's, and with
// Verify, on a parse that does not write back to the stream's bytes.
func TestAnalysisChecks(t *testing.T) {
	text := testText(t, 600<<10)
	comp := flateAt(t, text, 6)
	defer func() {
		core.TestDecodeHook = func([]byte, int64) {}
		core.TestParseHook = func(int, *core.Parsed) {}
	}()
	const at = 300 << 10 // inside the second 256 KiB chunk
	if text[at] == text[at+1] {
		t.Fatal("pick bytes that differ")
	}
	for _, c := range []struct {
		name   string
		decode func(b []byte, off int64)
		parse  func(k int, pc *core.Parsed)
		want   error
	}{
		{name: "plain", want: ErrPlainMismatch, decode: func(b []byte, off int64) {
			if i := at - off; i >= 0 && i+1 < int64(len(b)) {
				b[i], b[i+1] = b[i+1], b[i]
			}
		}},
		{name: "header", want: ErrVerify, parse: func(k int, pc *core.Parsed) {
			if k == 1 {
				pc.Blocks[0].Header[0] ^= 1 << 5 // HLIT
			}
		}},
	} {
		core.TestDecodeHook, core.TestParseHook = func([]byte, int64) {}, func(int, *core.Parsed) {}
		if c.decode != nil {
			core.TestDecodeHook = c.decode
		}
		if c.parse != nil {
			core.TestParseHook = c.parse
		}
		pr := new(Progress)
		_, err := AnalyzeStream(context.Background(), bytes.NewReader(comp), int64(len(comp)), io.Discard, io.Discard,
			&Options{ChunkSize: 256 << 10, Progress: pr, Verify: true})
		if !errors.Is(err, c.want) {
			t.Fatalf("%s: got %v, want %v", c.name, err, c.want)
		}
		if sn := pr.Snapshot(); sn.Phase != PhaseFailed || sn.Done >= sn.Total {
			t.Fatalf("%s: progress %+v", c.name, sn)
		}
	}
}

// TestIndexParse requires Parse to reject indexes out of order or not
// starting at zero.
func TestIndexParse(t *testing.T) {
	good := Index{Chunks: []Chunk{{Plain: 0, Side: 0, Byte: 0, LeadBits: 0}, {Plain: 100, Side: 40, Byte: 30, LeadBits: 3}}, Plain: 200, Side: 90, End: 70}
	var x Index
	if err := x.Parse(good.Encode()); err != nil || !reflect.DeepEqual(x, good) {
		t.Fatalf("good index: %v %+v", err, x)
	}
	for name, bad := range map[string]Index{
		"start":     {Chunks: []Chunk{{Plain: 1, Side: 0, Byte: 0, LeadBits: 0}}, Plain: 2, Side: 1, End: 1},
		"lead":      {Chunks: []Chunk{{Plain: 0, Side: 0, Byte: 0, LeadBits: 2}}, Plain: 2, Side: 1, End: 1},
		"side":      {Chunks: []Chunk{{Plain: 0, Side: 0, Byte: 0, LeadBits: 0}, {Plain: 1, Side: 0, Byte: 1, LeadBits: 0}}, Plain: 2, Side: 1, End: 2},
		"byte":      {Chunks: []Chunk{{Plain: 0, Side: 0, Byte: 0, LeadBits: 0}, {Plain: 1, Side: 1, Byte: 0, LeadBits: 0}}, Plain: 2, Side: 2, End: 2},
		"end":       {Chunks: []Chunk{{Plain: 0, Side: 0, Byte: 5, LeadBits: 0}}, Plain: 2, Side: 1, End: 5},
		"emptyside": {Chunks: []Chunk{{Plain: 0, Side: 0, Byte: 0, LeadBits: 0}}, Plain: 2, Side: 0, End: 1},
	} {
		if err := x.Parse(bad.Encode()); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	enc := good.Encode()
	for i := range enc {
		if err := x.Parse(enc[:i]); err == nil {
			t.Errorf("prefix %d: parsed", i)
		}
	}
	if err := x.Parse(append(slices.Clone(enc), 0)); err == nil {
		t.Error("trailing byte: parsed")
	}
}

// TestStreamLimits requires ErrTooCostly and ErrChunkTooLarge.
func TestStreamLimits(t *testing.T) {
	ctx := context.Background()
	text := testText(t, 600<<10)
	comp := flateAt(t, text, 6) // compress/flate: poorly predicted
	cost := new(Progress)
	_, err := AnalyzeStream(ctx, bytes.NewReader(comp), int64(len(comp)), io.Discard, io.Discard,
		&Options{ChunkSize: 16 << 10, MaxSide: 0.001, MaxSideAfter: 1, Progress: cost})
	if !errors.Is(err, ErrTooCostly) {
		t.Errorf("MaxSide: %v", err)
	}
	if sn := cost.Snapshot(); sn.Phase != PhaseFailed || sn.Done >= sn.Total {
		t.Errorf("MaxSide: progress %+v", sn)
	}
	_, err = AnalyzeStream(ctx, bytes.NewReader(comp), int64(len(comp)), io.Discard, io.Discard,
		&Options{ChunkSize: 16 << 10, MaxChunk: 1000})
	if !errors.Is(err, ErrChunkTooLarge) {
		t.Errorf("MaxChunk: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	pr := new(Progress)
	go func() {
		for pr.Snapshot().ChunksDone == 0 {
			runtime.Gosched()
		}
		cancel()
	}()
	if _, err := AnalyzeStream(cctx, bytes.NewReader(comp), int64(len(comp)), io.Discard, io.Discard, &Options{ChunkSize: 16 << 10, Progress: pr, Workers: 2}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
	if sn := pr.Snapshot(); sn.Phase != PhaseFailed || sn.Done >= sn.Total {
		t.Errorf("canceled: progress %+v", sn)
	}
}

// leadAt returns the offset of a chunk's lead bits byte in its side
// information.
func leadAt(t *testing.T, side []byte) int {
	_, rest, err := core.ParseHeader(side)
	if err != nil {
		t.Fatal(err)
	}
	return len(side) - len(rest) - 10
}

// TestEstimate requires Estimate's forecast to be near what a whole-stream
// analysis costs on streams it predicts well and on ones it does not.
func TestEstimate(t *testing.T) {
	text := testText(t, 600<<10)
	for _, s := range toolStreams(t) {
		if !bytes.Equal(s.want, text) {
			continue
		}
		starts := blockStarts(t, s.comp)
		comp := s.comp[:(starts[len(starts)-1]+7)/8]
		p, est, err := Estimate(bytes.NewReader(comp), int64(len(comp)), 4096)
		if err != nil {
			t.Fatal(err)
		}
		var side bytes.Buffer
		res, err := AnalyzeStream(context.Background(), bytes.NewReader(comp), int64(len(comp)), io.Discard, &side, &Options{Params: &p})
		if err != nil {
			t.Fatal(err)
		}
		got := float64(res.Index.Side) / float64(res.Index.End)
		if est > 2*got+0.002 || got > 2*est+0.002 {
			t.Errorf("%s: estimated %.4f, cost %.4f", s.name, est, got)
		}
	}
}

// splice joins raw deflate streams a and b into one: a's final block made
// non-final, b's bits after a's. b must hold no stored blocks, whose
// padding depends on the bit position.
func splice(t *testing.T, a, b []byte) []byte {
	sa, sb := blockStarts(t, a), blockStarts(t, b)
	last, endA, endB := sa[len(sa)-2], sa[len(sa)-1], sb[len(sb)-1]
	out := slices.Clone(a[:(endA+7)/8])
	out[last>>3] &^= 1 << (last & 7) // BFINAL
	if endA&7 != 0 {
		out[len(out)-1] &= 1<<(endA&7) - 1
	} else {
		out = append(out, 0)
	}
	bit := endA
	for i := int64(0); i < endB; i++ {
		if b[i>>3]>>(i&7)&1 != 0 {
			for int64(len(out)) <= bit>>3 {
				out = append(out, 0)
			}
			out[bit>>3] |= 1 << (bit & 7)
		}
		bit++
	}
	return out[:(bit+7)/8]
}

// TestAdapt requires per-chunk parameters to round-trip, to keep the
// output independent of Workers, and to pay where the encoder changes
// along the stream.
func TestAdapt(t *testing.T) {
	if _, err := exec.LookPath("gzip"); err != nil {
		t.Skip("no gzip")
	}
	text := testText(t, 1200<<10)
	gz := func(level string, in []byte) []byte {
		cmd := exec.Command("gzip", level, "-c")
		cmd.Stdin = bytes.NewReader(in)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return rawDeflate(t, ".gz", out)
	}
	comp := splice(t, gz("-1", text[:600<<10]), gz("-6", text[600<<10:]))
	ctx := context.Background()
	sizes := map[int]int64{}
	var ref []byte
	for _, adapt := range []int{-1, 0, 3} {
		for _, workers := range []int{1, 5} {
			var plain, side, out bytes.Buffer
			o := &Options{Workers: workers, ChunkSize: 128 << 10, Adapt: adapt}
			res, err := AnalyzeStream(ctx, bytes.NewReader(comp), int64(len(comp)), &plain, &side, o)
			if err != nil {
				t.Fatalf("adapt %d: %v", adapt, err)
			}
			if !bytes.Equal(plain.Bytes(), text) {
				t.Fatalf("adapt %d: plain differs", adapt)
			}
			if err := RebuildStream(ctx, &res.Index, bytes.NewReader(plain.Bytes()), bytes.NewReader(side.Bytes()), &out, o); err != nil || !bytes.Equal(out.Bytes(), comp) {
				t.Fatalf("adapt %d: rebuild: %v", adapt, err)
			}
			if workers == 1 {
				ref = slices.Clone(side.Bytes())
			} else if !bytes.Equal(ref, side.Bytes()) {
				t.Fatalf("adapt %d: output depends on Workers", adapt)
			}
			if adapt >= 0 && res.Adapted == 0 {
				t.Errorf("adapt %d: no chunk adapted", adapt)
			}
			sizes[adapt] = res.Index.Side
			t.Logf("adapt %d workers %d: %d bytes of side information, %d chunks adapted of %d", adapt, workers, res.Index.Side, res.Adapted, len(res.Index.Chunks))
		}
	}
	for _, a := range []int{0, 3} {
		if sizes[a] > sizes[-1]/4 {
			t.Errorf("adapt %d: %d bytes, not adapting %d", a, sizes[a], sizes[-1])
		}
	}
}

// TestPriors requires a prior from a stream of the same encoder to stand in
// for Detect, one from another to be passed over, and every stream to
// round-trip either way.
func TestPriors(t *testing.T) {
	if _, err := exec.LookPath("gzip"); err != nil {
		t.Skip("no gzip")
	}
	text := testText(t, 1200<<10)
	gz := func(level string, in []byte) []byte {
		cmd := exec.Command("gzip", level, "-c")
		cmd.Stdin = bytes.NewReader(in)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		comp := rawDeflate(t, ".gz", out)
		return comp[:(streamEnd(t, comp)+7)/8]
	}
	ctx := context.Background()
	analyze := func(comp []byte, o *Options) (*Result, []byte, []byte) {
		var plain, side bytes.Buffer
		res, err := AnalyzeStream(ctx, bytes.NewReader(comp), int64(len(comp)), &plain, &side, o)
		if err != nil {
			t.Fatal(err)
		}
		return res, plain.Bytes(), side.Bytes()
	}
	fit, _, _ := analyze(gz("-6", text[:600<<10]), nil)
	six := Prior{Params: fit.Params, Share: fit.Share}
	one := Prior{Params: ZlibParams(1, 0)}
	// Bad priors the sample does not give away: a search cut short, offered
	// with a share that admits it, and one that costs nothing on a start
	// without matches.
	short := Prior{Params: ZlibParams(6, 4), Share: 1}
	noise := make([]byte, 900<<10)
	rng := rand.New(rand.NewPCG(7, 8))
	for i := range noise {
		noise[i] = byte(' ' + rng.IntN(64))
	}
	late := gz("-6", slices.Concat(noise, testText(t, 3<<20)))
	lateShort := Prior{Params: ZlibParams(6, 4), Share: 0.001}
	for _, tt := range []struct {
		name      string
		comp      []byte
		priors    []Prior
		adapt     int
		fromPrior bool
		maxSide   float64
	}{
		{"same encoder", gz("-6", text[600<<10:]), []Prior{six}, 0, true, 0},
		{"another level", gz("-1", text[600<<10:]), []Prior{six}, 0, false, 0},
		{"the second fits", gz("-6", text[600<<10:]), []Prior{one, six}, 0, true, 0},
		{"adapt past 1", gz("-6", text[600<<10:]), []Prior{six}, 3, false, 0},
		{"dropped at MaxSide", gz("-6", text), []Prior{short}, 0, false, 0.05},
		{"dropped past its share", late, []Prior{lateShort}, -1, false, 0},
	} {
		var fitted []Prior
		res, plain, side := analyze(tt.comp, &Options{Priors: tt.priors, Adapt: tt.adapt, MaxSide: tt.maxSide, MaxSideAfter: 1, ChunkSize: 64 << 10, Fitted: func(p Prior) { fitted = append(fitted, p) }})
		if res.FromPrior != tt.fromPrior || tt.fromPrior && res.Params != six.Params {
			t.Errorf("%s: from prior %v (%v), want %v", tt.name, res.FromPrior, res.Params, tt.fromPrior)
		}
		// Offered for others exactly when fitted here, as the result has it.
		if want := []Prior{{Params: res.Params, Share: res.Share}}; tt.fromPrior && len(fitted) != 0 || !tt.fromPrior && !slices.Equal(fitted, want) {
			t.Errorf("%s: Fitted %v, want %v", tt.name, fitted, map[bool][]Prior{false: want}[tt.fromPrior])
		}
		var out bytes.Buffer
		if err := RebuildStream(ctx, &res.Index, bytes.NewReader(plain), bytes.NewReader(side), &out, nil); err != nil || !bytes.Equal(out.Bytes(), tt.comp) {
			t.Errorf("%s: rebuild: %v", tt.name, err)
		}
		t.Logf("%s: %d bytes of side information, share %.5f", tt.name, res.Index.Side, res.Share)
		if tt.fromPrior {
			continue
		}
		// A prior passed over or dropped leaves no trace in either output.
		_, plain2, side2 := analyze(tt.comp, &Options{Adapt: tt.adapt, ChunkSize: 64 << 10})
		if !bytes.Equal(plain, plain2) || !bytes.Equal(side, side2) {
			t.Errorf("%s: output differs from an analysis without priors", tt.name)
		}
	}
	defer func(n int64) { core.TestPriorTrial = n }(core.TestPriorTrial)
	core.TestPriorTrial = 1
	comp := gz("-6", text)
	for _, tt := range []struct {
		prior Prior
		err   error
		not   error
	}{
		{short, ErrPriorTooCostly, nil},
		{Prior{Params: fit.Params, Share: 1}, ErrTooCostly, ErrPriorTooCostly}, // Detect's own choice
	} {
		_, err := AnalyzeStream(ctx, bytes.NewReader(comp), int64(len(comp)), io.Discard, io.Discard,
			&Options{Priors: []Prior{tt.prior}, MaxSide: 1e-5, MaxSideAfter: 100 << 10, ChunkSize: 64 << 10})
		if !errors.Is(err, tt.err) || !errors.Is(err, ErrTooCostly) || tt.not != nil && errors.Is(err, tt.not) {
			t.Errorf("past the trial, prior %v: %v", tt.prior.Params, err)
		}
	}
}
