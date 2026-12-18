package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/pprof"
	"sync/atomic"
	"syscall"
	"time"

	rankflate "github.com/W-Floyd/go-rankflate"
)

type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

// runProbe is the probe subcommand: AnalyzeStream on one gzip file with
// go-reassemble's options, reporting wall and CPU time, CPU-s/GB, peak RSS,
// the heap's high-water mark and the Result; -heap and -cpu write profiles
// (the heap's at its peak).
func runProbe(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	workers := fs.Int("workers", 0, "Options.Workers")
	verify := fs.Bool("verify", false, "Options.Verify")
	sample := fs.Int("sample", 0, "Options.VerifySample")
	maxK := fs.Int("maxk", 0, "Options.MaxK")
	heap := fs.String("heap", "", "write a heap profile at the heap's peak here")
	cpu := fs.String("cpu", "", "write a CPU profile here")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("probe [flags] FILE.gz")
	}
	f, err := os.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	defer f.Close()
	st, _ := f.Stat()
	hdr, err := gzipHeaderLen(f)
	if err != nil {
		return err
	}
	raw := io.NewSectionReader(f, hdr, st.Size()-hdr)

	var peak atomic.Uint64
	stop := make(chan struct{})
	go func() {
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
			}
			runtime.ReadMemStats(&ms)
			if p := peak.Load(); ms.HeapInuse > p+p/20 {
				peak.Store(ms.HeapInuse)
				if *heap != "" {
					if out, err := os.Create(*heap); err == nil {
						pprof.Lookup("heap").WriteTo(out, 0)
						out.Close()
					}
				}
			}
		}
	}()
	if *cpu != "" {
		out, err := os.Create(*cpu)
		if err != nil {
			return err
		}
		pprof.StartCPUProfile(out)
		defer pprof.StopCPUProfile()
	}
	var plain, side countWriter
	t0 := time.Now()
	res, err := rankflate.AnalyzeStream(context.Background(), raw, raw.Size(), &plain, &side, &rankflate.Options{
		Workers: *workers, ChunkSize: 1 << 20, MaxSide: 0.25, MaxChunk: 256 << 20,
		Verify: *verify, VerifySample: *sample, MaxK: *maxK,
	})
	wall := time.Since(t0)
	close(stop)
	if err != nil {
		return err
	}
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	rss := ru.Maxrss << 10
	if runtime.GOOS == "darwin" {
		rss = ru.Maxrss
	}
	cpuS := float64(ru.Utime.Nano()+ru.Stime.Nano()) / 1e9
	fmt.Printf("wall %.1f s  cpu %.0f s (sys %.0f)  %.2f CPU-s/GB  peak RSS %d MB  heap peak %d MB\n",
		wall.Seconds(), cpuS, float64(ru.Stime.Nano())/1e9, cpuS/(float64(plain.n)/1e9), rss/1e6, peak.Load()/1e6)
	fmt.Printf("plain %d  side %d  chunks %d  stored %d  adapted %d  params %v\n",
		plain.n, side.n, len(res.Index.Chunks), res.Stored, res.Adapted, res.Params)
	return nil
}
