package rankflate

import (
	"bytes"
	"compress/flate"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"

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
		{"7zz", []int{1, 5, 9}, func(l int) []string { return []string{"a", "-tgzip", "-mx=" + strconv.Itoa(l), "-si", "-so", "x.gz"} }, false},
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
// rebuilds each chunk apart, joins them and requires the original bytes and
// plain text. It returns the side information's total size.
func roundTrip(t testing.TB, p Params, comp, want []byte, cuts []int64) int {
	t.Helper()
	end := cuts[len(cuts)-1]
	n := int((end + 7) / 8)
	var plain, out []byte
	var carry uint8
	total := 0
	for k := 0; k+1 < len(cuts); k++ {
		start, stop := cuts[k], cuts[k+1]
		window := plain[len(plain)-min(len(plain), 32768):]
		var pb bytes.Buffer
		side, err := Analyze(p, bytes.NewReader(comp), int64(len(comp)), start, stop, window, &pb)
		if err != nil {
			t.Fatalf("analyze %d-%d: %v", start, stop, err)
		}
		total += len(side)
		var rb bytes.Buffer
		v, nb, err := Rebuild(p, side, pb.Bytes(), window, uint(start&7), &rb)
		if err != nil {
			t.Fatalf("rebuild %d-%d: %v", start, stop, err)
		}
		if uint(stop&7) != nb && k+2 < len(cuts) {
			t.Fatalf("chunk %d-%d: %d pending bits", start, stop, nb)
		}
		got := rb.Bytes()
		if len(got) > 0 {
			got[0] |= carry
			carry = 0
		}
		out = append(out, got...)
		carry |= v
		plain = append(plain, pb.Bytes()...)
	}
	if end&7 != 0 && carry != 0 || len(out) < n {
		out = append(out, carry)
	}
	if !bytes.Equal(plain, want) {
		t.Fatalf("plain %d bytes differ from %d at %d", len(plain), len(want), firstDiff(plain, want))
	}
	if !bytes.Equal(out, comp[:n]) {
		t.Fatalf("rebuilt %d bytes differ from %d at %d", len(out), n, firstDiff(out, comp[:n]))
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
// and with ones far off.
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
			roundTrip(t, p, comp, s.want, []int64{0, starts[len(starts)-1]})
			for range 3 {
				roundTrip(t, p, comp, s.want, randomCuts(r, starts, 1+r.IntN(8)))
			}
			// Every block a chunk of its own.
			roundTrip(t, p, comp, s.want, starts)
			for _, q := range []Params{{K: 1, NiceLength: 3}, {K: 7, MaxLazy: 259, GoodLength: 0, NiceLength: 258, MaxInsert: 3, TooFar: 1, MaxDist: 100}} {
				roundTrip(t, q, comp, s.want, randomCuts(r, starts, 3))
			}
		})
	}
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
		"params": func() error { _, _, err := Rebuild(q, side, plain, nil, 0, io.Discard); return err },
		"lead":   func() error { _, _, err := Rebuild(p, side, plain, nil, 3, io.Discard); return err },
		"plain":  func() error { _, _, err := Rebuild(p, side, other, nil, 0, io.Discard); return err },
		"short":  func() error { _, _, err := Rebuild(p, side, plain[:len(plain)-1], nil, 0, io.Discard); return err },
		"long": func() error {
			_, _, err := Rebuild(p, side, append(slices.Clone(plain), 'x'), nil, 0, io.Discard)
			return err
		},
		"window": func() error { _, _, err := Rebuild(p, side, plain, plain[:32768], 0, io.Discard); return err },
		"version": func() error {
			s := slices.Clone(side)
			s[0]++
			_, _, err := Rebuild(p, s, plain, nil, 0, io.Discard)
			return err
		},
		"empty":    func() error { _, _, err := Rebuild(p, nil, plain, nil, 0, io.Discard); return err },
		"truncate": func() error { _, _, err := Rebuild(p, side[:len(side)/2], plain, nil, 0, io.Discard); return err },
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
		ps := []Params{ZlibParams(6, 0), ZlibParams(1, 0), {K: 1 + r.IntN(64), MaxLazy: r.IntN(260), GoodLength: r.IntN(260), NiceLength: 3 + r.IntN(256), MaxInsert: r.IntN(259), TooFar: r.IntN(5000), MaxDist: r.IntN(32769)}}
		p := ps[r.IntN(len(ps))]
		if !p.valid() {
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
		side, err := Analyze(p, bytes.NewReader(comp), int64(len(comp)), start, stop, window, &pb)
		if err != nil {
			t.Fatal(err)
		}
		var good bytes.Buffer
		gv, gn, err := Rebuild(p, side, pb.Bytes(), window, uint(start&7), &good)
		if err != nil {
			t.Fatal(err)
		}
		bad := slices.Clone(side)
		if flip == 0 {
			bad = bad[:int(flipAt)%len(bad)]
		} else {
			bad[int(flipAt)%len(bad)] ^= flip
		}
		var got bytes.Buffer
		v, n, err := Rebuild(p, bad, pb.Bytes(), window, uint(start&7), &got)
		if err == nil && (!bytes.Equal(got.Bytes(), good.Bytes()) || v != gv || n != gn) {
			t.Fatalf("corrupt side information rebuilt different bits without an error")
		}
	})
}

// TestStream requires AnalyzeStream and RebuildStream to round-trip every
// corpus stream with one worker and with several, at a chunk size that
// cuts most streams many times.
func TestStream(t *testing.T) {
	for _, s := range toolStreams(t) {
		starts := blockStarts(t, s.comp)
		comp := s.comp[:(starts[len(starts)-1]+7)/8]
		for _, o := range []*Options{nil, {Workers: 1, ChunkSize: 1}, {Workers: 7, ChunkSize: 40 << 10}} {
			var plain, out bytes.Buffer
			side, err := AnalyzeStream(bytes.NewReader(comp), int64(len(comp)), &plain, o)
			if err != nil {
				t.Fatalf("%s %+v: %v", s.name, o, err)
			}
			if !bytes.Equal(plain.Bytes(), s.want) {
				t.Fatalf("%s %+v: plain differs", s.name, o)
			}
			if err := RebuildStream(side, bytes.NewReader(plain.Bytes()), &out, o); err != nil {
				t.Fatalf("%s %+v: rebuild: %v", s.name, o, err)
			}
			if !bytes.Equal(out.Bytes(), comp) {
				t.Fatalf("%s %+v: rebuilt %d bytes differ from %d at %d", s.name, o, out.Len(), len(comp), firstDiff(out.Bytes(), comp))
			}
			bad := slices.Clone(side)
			bad[len(bad)/2] ^= 0x10
			var got bytes.Buffer
			if err := RebuildStream(bad, bytes.NewReader(plain.Bytes()), &got, o); err == nil && !bytes.Equal(got.Bytes(), comp) {
				t.Errorf("%s %+v: corrupt side information rebuilt different bits without an error", s.name, o)
			}
		}
	}
}
