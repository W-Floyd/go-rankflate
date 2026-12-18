package rankflate

import (
	"bytes"
	"context"
	"fmt"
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
		b.Run(n, func(b *testing.B) {
			comp := ss[n]
			end := streamEnd(b, comp)
			comp = comp[:(end+7)/8]
			p, err := Detect(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, 4096)
			if err != nil {
				b.Fatal(err)
			}
			fn(b, comp, end, p)
		})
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
			if err := Rebuild(p, side, plain.Bytes(), nil, io.Discard); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkMaxK runs AnalyzeStream (Detect included) and RebuildStream on
// each stream with Detect's K capped at MaxK, on 1 and 16 workers, 1 MiB
// chunks: replaying a shorter search than the encoder's trades side
// information for speed. It reports side information as % of the stream's
// bytes and CPU-s per GB of plain text.
func BenchmarkMaxK(b *testing.B) {
	forStreams(b, func(b *testing.B, comp []byte, end int64, p Params) {
		for _, k := range []int{4096, 64, 32, 16} {
			o := &Options{MaxK: k}
			var plain, side bytes.Buffer
			res, err := AnalyzeStream(context.Background(), bytes.NewReader(comp), int64(len(comp)), &plain, &side, o)
			if err != nil {
				b.Fatal(err)
			}
			pct := 100 * float64(side.Len()) / float64(len(comp))
			for _, op := range []string{"analyze", "rebuild"} {
				for _, n := range []int{1, 16} {
					b.Run(fmt.Sprintf("maxk=%d/%s/workers=%d", k, op, n), func(b *testing.B) {
						o := *o
						o.Workers = n
						b.SetBytes(int64(plain.Len()))
						cpu0 := cpuTime()
						for b.Loop() {
							var err error
							if op == "analyze" {
								_, err = AnalyzeStream(context.Background(), bytes.NewReader(comp), int64(len(comp)), io.Discard, io.Discard, &o)
							} else {
								err = RebuildStream(context.Background(), &res.Index, bytes.NewReader(plain.Bytes()), bytes.NewReader(side.Bytes()), io.Discard, &o)
							}
							if err != nil {
								b.Fatal(err)
							}
						}
						b.ReportMetric((cpuTime()-cpu0).Seconds()/(float64(b.N)*float64(plain.Len())/1e9), "cpu-s/GB")
						b.ReportMetric(pct, "side%")
					})
				}
			}
		}
	})
}
