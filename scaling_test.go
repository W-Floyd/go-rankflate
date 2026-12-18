package rankflate

import (
	"bytes"
	"fmt"
	"io"
	"testing"
)

// scalingStreams are the streams BenchmarkScaling runs on, those of
// benchStreams present.
var scalingStreams = []string{"go.gzip1", "go.gzip6", "go.gzip9", "storedheavy.gzip6", "text.flate6"}

// BenchmarkScaling runs AnalyzeStream and RebuildStream with 1-16 workers
// and 256 KiB chunks; MB/s are of plain text, all workers together.
func BenchmarkScaling(b *testing.B) {
	ss := benchStreams(b)
	for _, name := range scalingStreams {
		comp, ok := ss[name]
		if !ok {
			continue
		}
		end := streamEnd(b, comp)
		comp = comp[:(end+7)/8]
		p, err := Detect(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, 4096)
		if err != nil {
			b.Fatal(err)
		}
		o := &Options{Params: &p, ChunkSize: 256 << 10}
		var plain bytes.Buffer
		side, err := AnalyzeStream(bytes.NewReader(comp), int64(len(comp)), &plain, o)
		if err != nil {
			b.Fatal(err)
		}
		for _, op := range []string{"analyze", "rebuild"} {
			for _, n := range []int{1, 2, 4, 8, 16} {
				b.Run(fmt.Sprintf("%s/%s/workers=%d", name, op, n), func(b *testing.B) {
					o := *o
					o.Workers = n
					b.SetBytes(int64(plain.Len()))
					for b.Loop() {
						if op == "analyze" {
							_, err = AnalyzeStream(bytes.NewReader(comp), int64(len(comp)), io.Discard, &o)
						} else {
							err = RebuildStream(side, bytes.NewReader(plain.Bytes()), io.Discard, &o)
						}
						if err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}
