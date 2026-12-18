package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	rankflate "github.com/W-Floyd/go-rankflate"
)

// chunkStreams are the corpus streams the chunk size sweep covers; the
// large stream is added if built.
var chunkStreams = []string{"go.gzip6", "json.gzip9", "md.gzip1", "go.zlibng6", "go.libdeflate6", "storedheavy.gzip6"}

var chunkSizes = []int{64 << 10, 128 << 10, 256 << 10, 512 << 10, 1 << 20, 2 << 20, 4 << 20, 8 << 20, 16 << 20}

// runChunkSize analyzes each stream at each chunk size and writes the
// CHUNKSIZE section: side information as % of the stream, and its growth
// over the largest chunk size's.
func runChunkSize(root string, args []string) error {
	fs, fl := newFlags("chunksize", root)
	_ = fs.Parse(args)
	comp, err := ensureCorpus(root, *fl.corpus)
	if err != nil {
		return err
	}
	files := map[string]string{}
	var names []string
	for _, n := range chunkStreams {
		for _, ext := range []string{".gz", ".zz"} {
			if p := filepath.Join(comp, n+ext); exists(p) {
				files[n], names = p, append(names, n)
			}
		}
	}
	if large, _ := filepath.Glob(filepath.Join(*fl.corpus, "large-*.gz")); len(large) > 0 {
		n := strings.TrimSuffix(filepath.Base(large[0]), ".gz")
		files[n], names = large[0], append(names, n)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "- Go: `%s`\n- Platform: `%s/%s`\n- CPU: %s\n\n", runtime.Version(), runtime.GOOS, runtime.GOARCH, cpuName())
	b.WriteString("Side information as % of the stream's bytes by `ChunkSize`; in brackets, its growth over the 16 MiB size's. " +
		"Corpus streams hold 8 MiB of plain text, so their chunk count halves at each size up to 8 MiB. " +
		"The second table is analysis's CPU-s per GB of plain text (user and system, all cores), Detect aside: each chunk " +
		"hashes the 32 KiB window before it again.\n\n")
	var cpuRows strings.Builder
	b.WriteString("| stream |")
	for _, cs := range chunkSizes {
		fmt.Fprintf(&b, " %s |", sizeName(cs))
	}
	b.WriteString("\n| --- |" + strings.Repeat(" ---: |", len(chunkSizes)) + "\n")
	for _, n := range names {
		raw, err := rawStream(files[n])
		if err != nil {
			return err
		}
		p, err := rankflate.Detect(bytes.NewReader(raw), int64(len(raw)), 0, -1, nil, 4096)
		if err != nil {
			return err
		}
		pct := make([]float64, len(chunkSizes))
		fmt.Fprintf(&cpuRows, "| %s |", n)
		for i, cs := range chunkSizes {
			log.Printf("%s at %s", n, sizeName(cs))
			cpu0 := cpuTime()
			res, err := rankflate.AnalyzeStream(context.Background(), bytes.NewReader(raw), int64(len(raw)), io.Discard, io.Discard,
				&rankflate.Options{ChunkSize: cs, Params: &p})
			if err != nil {
				return fmt.Errorf("%s: %w", n, err)
			}
			pct[i] = 100 * float64(res.Index.Side) / float64(res.Index.End)
			fmt.Fprintf(&cpuRows, " %.2f |", (cpuTime()-cpu0).Seconds()/(float64(res.Index.Plain)/1e9))
		}
		cpuRows.WriteString("\n")
		fmt.Fprintf(&b, "| %s |", n)
		last := pct[len(pct)-1]
		for _, v := range pct {
			fmt.Fprintf(&b, " %.4f (×%.2f) |", v, v/last)
		}
		b.WriteString("\n")
	}
	b.WriteString("\n| stream, CPU-s/GB |")
	for _, cs := range chunkSizes {
		fmt.Fprintf(&b, " %s |", sizeName(cs))
	}
	b.WriteString("\n| --- |" + strings.Repeat(" ---: |", len(chunkSizes)) + "\n" + cpuRows.String())
	return writeSection(*fl.out, "CHUNKSIZE", "chunksize", b.String())
}

// cpuTime is the process's user and system time so far.
func cpuTime() time.Duration {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func sizeName(n int) string {
	if n >= 1<<20 {
		return fmt.Sprintf("%d MiB", n>>20)
	}
	return fmt.Sprintf("%d KiB", n>>10)
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// rawStream reads a .gz (one member) or .zz file's raw deflate stream; the
// bytes after it are left on, as AnalyzeStream ignores them.
func rawStream(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(path, ".zz") {
		return b[2:], nil
	}
	h, err := gzipHeaderLen(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	return b[h:], nil
}
