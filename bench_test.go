package rankflate

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// benchStreams are the streams the benchmarks run on, each as one chunk:
// those in $RANKFLATE_CORPUS (.gz and .zz files, see scripts/corpus.sh),
// else Go source compressed by compress/flate (not zlib: its side
// information is large, so these time a poorly predicted stream).
func benchStreams(b *testing.B) map[string][]byte {
	out := map[string][]byte{}
	if dir := os.Getenv("RANKFLATE_CORPUS"); dir != "" {
		files, _ := filepath.Glob(filepath.Join(dir, "*"))
		for _, f := range files {
			if !strings.HasSuffix(f, ".gz") && !strings.HasSuffix(f, ".zz") {
				continue
			}
			raw, err := os.ReadFile(f)
			if err != nil {
				b.Fatal(err)
			}
			name := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f), ".gz"), ".zz")
			out[name] = rawDeflate(b, f, raw)
		}
		return out
	}
	text := testText(b, 4<<20)
	out["text.flate6"] = flateAt(b, text, 6)
	return out
}

// forStreams runs fn as a sub-benchmark per stream, with the stream cut at
// its end, the bit after its final block, and Detect's parameters.
func forStreams(b *testing.B, fn func(b *testing.B, comp []byte, end int64, p Params)) {
	ss := benchStreams(b)
	names := make([]string, 0, len(ss))
	for n := range ss {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		comp := ss[n]
		end := streamEnd(b, comp)
		comp = comp[:(end+7)/8]
		p, err := Detect(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, 4096)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(n, func(b *testing.B) { fn(b, comp, end, p) })
	}
}

// MB/s are of plain text, per core.

func BenchmarkDetect(b *testing.B) {
	forStreams(b, func(b *testing.B, comp []byte, _ int64, _ Params) {
		for b.Loop() {
			if _, err := Detect(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, 4096); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkAnalyze(b *testing.B) {
	forStreams(b, func(b *testing.B, comp []byte, end int64, p Params) {
		var plain bytes.Buffer
		for b.Loop() {
			plain.Reset()
			if _, err := Analyze(p, bytes.NewReader(comp), int64(len(comp)), 0, end, nil, &plain); err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(plain.Len()))
		}
	})
}

func BenchmarkRebuild(b *testing.B) {
	forStreams(b, func(b *testing.B, comp []byte, end int64, p Params) {
		var plain bytes.Buffer
		side, err := Analyze(p, bytes.NewReader(comp), int64(len(comp)), 0, end, nil, &plain)
		if err != nil {
			b.Fatal(err)
		}
		b.SetBytes(int64(plain.Len()))
		for b.Loop() {
			if _, _, err := Rebuild(p, side, plain.Bytes(), nil, 0, io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	})
}
