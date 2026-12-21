package rankflate

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"testing"
)

// smallStreams are members of the sizes archives hold most, compressed by
// each encoder installed: n bytes of Go source each.
func smallStreams(b testing.TB) []testStream {
	var ss []testStream
	text := testText(b, 600<<10)
	for _, n := range []int{1 << 10, 16 << 10, 256 << 10} {
		p := text[len(text)-n:]
		add := func(name string, comp []byte) {
			ss = append(ss, testStream{fmt.Sprintf("%dKiB/%s", n>>10, name), comp, p})
		}
		add("flate6", flateAt(b, p, 6))
		if _, err := exec.LookPath("gzip"); err == nil {
			cmd := exec.Command("gzip", "-6", "-c")
			cmd.Stdin = bytes.NewReader(p)
			out, err := cmd.Output()
			if err != nil {
				b.Fatal(err)
			}
			add("gzip6", rawDeflate(b, ".gz", out))
		}
		if _, err := exec.LookPath("libdeflate-gzip"); err == nil {
			add("libdeflate6", libdeflateAt(b, p, 6))
		}
	}
	return ss
}

// BenchmarkSmall times AnalyzeStream and RebuildStream per small stream,
// one call per stream as an archive's members come, and reports the side
// information and index per stream.
func BenchmarkSmall(b *testing.B) {
	ctx := context.Background()
	for _, s := range smallStreams(b) {
		b.Run(s.name, func(b *testing.B) {
			var side, idx int
			b.ReportAllocs()
			b.SetBytes(int64(len(s.want)))
			for b.Loop() {
				var plain, sd, out bytes.Buffer
				res, err := AnalyzeStream(ctx, bytes.NewReader(s.comp), int64(len(s.comp)), &plain, &sd, nil)
				if err != nil {
					b.Fatal(err)
				}
				x := res.Index
				if err := RebuildStream(ctx, &x, &plain, bytes.NewReader(sd.Bytes()), &out, nil); err != nil {
					b.Fatal(err)
				}
				side, idx = sd.Len(), len(x.Encode())
			}
			b.ReportMetric(float64(side), "side-B")
			b.ReportMetric(float64(idx), "index-B")
			b.ReportMetric(float64(len(s.comp)), "comp-B")
		})
	}
}
