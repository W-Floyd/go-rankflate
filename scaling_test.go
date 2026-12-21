package rankflate

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"syscall"
	"testing"
	"time"

	"github.com/W-Floyd/go-rankflate/internal/core"
)

// cpuTime is the process's user and system time so far.
func cpuTime() time.Duration {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// scalingStreams are the streams BenchmarkScaling runs on, those of
// benchStreams present.
var scalingStreams = []string{"go.gzip1", "go.gzip6", "go.gzip9", "storedheavy.gzip6", "text.flate6"}

// BenchmarkScaling runs AnalyzeStream, without Verify, with it, and with
// every chunk rebuilt too (VerifySample 1), and RebuildStream with 1-16
// workers and 256 KiB chunks; MB/s are of plain text, all workers together.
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
		for _, op := range []string{"analyze", "analyze+verify", "analyze+verifyfull", "rebuild"} {
			for _, n := range []int{1, 2, 4, 8, 16} {
				b.Run(fmt.Sprintf("%s/%s/workers=%d", name, op, n), func(b *testing.B) {
					o := *o
					o.Workers = n
					o.Verify = op != "analyze"
					o.VerifySample = core.B2i(op == "analyze+verifyfull")
					b.SetBytes(int64(plain.Len()))
					cpu0 := cpuTime()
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
					b.ReportMetric((cpuTime()-cpu0).Seconds()/(float64(b.N)*float64(plain.Len())/1e9), "cpu-s/GB")
				})
			}
		}
	}
}
