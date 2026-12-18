package rankflate

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"
)

// scalingStreams are the streams BenchmarkScaling runs on, those of
// benchStreams present.
var scalingStreams = []string{"go.gzip1", "go.gzip6", "go.gzip9", "storedheavy.gzip6", "text.flate6"}

// BenchmarkScaling runs AnalyzeStream, without and with Verify, and
// RebuildStream with 1-16 workers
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
		var plain, side bytes.Buffer
		res, err := AnalyzeStream(context.Background(), bytes.NewReader(comp), int64(len(comp)), &plain, &side, o)
		if err != nil {
			b.Fatal(err)
		}
		for _, op := range []string{"analyze", "analyze+verify", "rebuild"} {
			for _, n := range []int{1, 2, 4, 8, 16} {
				b.Run(fmt.Sprintf("%s/%s/workers=%d", name, op, n), func(b *testing.B) {
					o := *o
					o.Workers = n
					o.Verify = op == "analyze+verify"
					b.SetBytes(int64(plain.Len()))
					for b.Loop() {
						if op != "rebuild" {
							_, err = AnalyzeStream(context.Background(), bytes.NewReader(comp), int64(len(comp)), io.Discard, io.Discard, &o)
						} else {
							err = RebuildStream(context.Background(), &res.Index, bytes.NewReader(plain.Bytes()), bytes.NewReader(side.Bytes()), io.Discard, &o)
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
