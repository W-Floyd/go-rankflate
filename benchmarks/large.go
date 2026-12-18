package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	rankflate "github.com/W-Floyd/go-rankflate"
)

// largeSource is go-reassemble's case in small: a tar-like plain text of
// incompressible data (zstd files there, random bytes here) with text
// between, gzip -6. It is generated, so the plain text needs no disk.
type largeSource struct {
	size  int64
	text  []byte
	block int64 // bytes per run of one kind
	off   int64
	cur   []byte
}

func newLargeSource(size int64, text []byte) *largeSource {
	return &largeSource{size: size, text: text, block: 1 << 20}
}

func (g *largeSource) Read(p []byte) (int, error) {
	if g.off >= g.size {
		return 0, io.EOF
	}
	if len(g.cur) == 0 {
		k := g.off / g.block
		n := min(g.block, g.size-g.off)
		g.cur = make([]byte, n)
		if k%5 < 3 { // 60% incompressible
			r := rand.New(rand.NewPCG(uint64(k), 99))
			for i := 0; i+8 <= len(g.cur); i += 8 {
				binary.LittleEndian.PutUint64(g.cur[i:], r.Uint64())
			}
		} else {
			start := (k * 7919 * 4096) % int64(len(g.text))
			for i := int64(0); i < n; {
				i += int64(copy(g.cur[i:], g.text[(start+i)%int64(len(g.text)):]))
			}
		}
	}
	n := copy(p, g.cur)
	g.cur = g.cur[n:]
	g.off += int64(n)
	return n, nil
}

// runLarge builds the large stream if missing, then analyzes and rebuilds
// it in a subprocess per worker count, for wall time and peak RSS, and
// writes the LARGE section.
func runLarge(root string, args []string) error {
	fs, fl := newFlags("large", root)
	gib := fs.Float64("gib", 2, "plain text size, GiB")
	workers := fs.String("workers", "1,2,4,8,16", "worker counts")
	_ = fs.Parse(args)
	comp, err := ensureCorpus(root, *fl.corpus)
	if err != nil {
		return err
	}
	size := int64(*gib * (1 << 30))
	gz := filepath.Join(*fl.corpus, fmt.Sprintf("large-%.0fM.gz", *gib*1024))
	if _, err := os.Stat(gz); err != nil {
		log.Printf("building %s: gzip -6 of %d bytes (a minute or two)", gz, size)
		text, err := os.ReadFile(filepath.Join(filepath.Dir(comp), "plain", "go"))
		if err != nil {
			return err
		}
		f, err := os.Create(gz + ".tmp")
		if err != nil {
			return err
		}
		cmd := exec.Command("gzip", "-6", "-c")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = newLargeSource(size, text), f, os.Stderr
		if err := cmd.Run(); err != nil {
			f.Close()
			return fmt.Errorf("gzip: %w", err)
		}
		f.Close()
		if err := os.Rename(gz+".tmp", gz); err != nil {
			return err
		}
	}
	st, _ := os.Stat(gz)
	wantCRC, err := sourceCRC(gz)
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	type row struct {
		n, op int
		wall  time.Duration
		cpu   time.Duration
		rss   int64
	}
	var rows []row
	var side, chunks, storedPc string
	for _, ws := range strings.Split(*workers, ",") {
		n, _ := strconv.Atoi(ws)
		dir, err := os.MkdirTemp("", "rankflate-large")
		if err != nil {
			return err
		}
		for k, op := range largeOps {
			log.Printf("%s, %d workers", op, n)
			cmd := exec.Command(self, "large-run", op, gz, dir, strconv.Itoa(n), strconv.FormatInt(size, 10))
			cmd.Stderr = os.Stderr
			t0 := time.Now()
			out, err := cmd.Output()
			d := time.Since(t0)
			if err != nil {
				os.RemoveAll(dir)
				return fmt.Errorf("%s %d workers: %w", op, n, err)
			}
			ps := cmd.ProcessState
			rows = append(rows, row{n: n, op: k, wall: d, cpu: ps.UserTime() + ps.SystemTime(), rss: maxRSS(ps)})
			if op != "rebuild" {
				f := strings.Fields(string(out))
				if len(f) == 3 {
					side, chunks, storedPc = f[0], f[1], f[2]
				}
			} else {
				if got := strings.TrimSpace(string(out)); got != wantCRC {
					os.RemoveAll(dir)
					return fmt.Errorf("rebuild %d workers: CRC and size %s, the source's %s", n, got, wantCRC)
				}
			}
		}
		os.RemoveAll(dir)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "- Go: `%s`\n- Platform: `%s/%s`\n- CPU: %s\n\n", runtime.Version(), runtime.GOOS, runtime.GOARCH, cpuName())
	fmt.Fprintf(&b, "A generated tar-like stream: %.1f GiB of plain text in 1 MiB runs, 60%% random bytes and 40%% Go source, "+
		"`gzip -6` (Apple's, zlib) to %.2f GB: %s chunks of 1 MiB, %s%% of the plain text stored, %s bytes of side "+
		"information. Each run is its own process, timed whole (Detect included); MB/s are of plain text; CPU-s/GB is "+
		"user and system time per GB of plain text; RSS is the process's peak. `analyze+verify` is Verify on (not "+
		"VerifySample). Rebuild reads the plain text from the generator and the side information from a file, and "+
		"checks the rebuilt stream's CRC against the source's.\n\n",
		*gib, float64(st.Size())/1e9, chunks, storedPc, side)
	b.WriteString("| workers | op | s | MB/s | CPU-s/GB | peak RSS MiB |\n")
	b.WriteString("| ---: | --- | ---: | ---: | ---: | ---: |\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "| %d | %s | %.1f | %.0f | %.2f | %d |\n", r.n, largeOps[r.op],
			r.wall.Seconds(), float64(size)/1e6/r.wall.Seconds(), r.cpu.Seconds()/(float64(size)/1e9), r.rss>>20)
	}
	return writeSection(*fl.out, "LARGE", "large", b.String())
}

func maxRSS(ps *os.ProcessState) int64 {
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return ru.Maxrss // bytes
	}
	return ru.Maxrss << 10 // KiB
}

var largeOps = []string{"analyze", "analyze+verify", "rebuild"}

// largeRun is the subprocess: large-run analyze|rebuild GZ DIR WORKERS SIZE.
func largeRun(args []string) error {
	if len(args) != 5 {
		return errors.New("large-run analyze|rebuild GZ DIR WORKERS SIZE")
	}
	op, gz, dir := args[0], args[1], args[2]
	workers, _ := strconv.Atoi(args[3])
	size, _ := strconv.ParseInt(args[4], 10, 64)
	f, err := os.Open(gz)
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
	ctx := context.Background()
	text, err := os.ReadFile(filepath.Join(filepath.Dir(gz), "plain", "go"))
	if err != nil {
		return err
	}
	o := &rankflate.Options{Workers: workers}
	switch op {
	case "analyze", "analyze+verify":
		o.Verify = op == "analyze+verify"
		side, err := os.Create(filepath.Join(dir, "side"))
		if err != nil {
			return err
		}
		res, err := rankflate.AnalyzeStream(ctx, raw, raw.Size(), io.Discard, side, o)
		if err != nil {
			return err
		}
		if err := side.Close(); err != nil {
			return err
		}
		if res.Index.Plain != size {
			return fmt.Errorf("plain text %d bytes, want %d", res.Index.Plain, size)
		}
		if err := os.WriteFile(filepath.Join(dir, "index"), res.Index.Encode(), 0o644); err != nil {
			return err
		}
		fmt.Printf("%d %d %.1f\n", res.Index.Side, len(res.Index.Chunks), 100*float64(res.Stored)/float64(res.Index.Plain))
	case "rebuild":
		enc, err := os.ReadFile(filepath.Join(dir, "index"))
		if err != nil {
			return err
		}
		var x rankflate.Index
		if err := x.Parse(enc); err != nil {
			return err
		}
		side, err := os.Open(filepath.Join(dir, "side"))
		if err != nil {
			return err
		}
		defer side.Close()
		h := crc32.NewIEEE()
		if err := rankflate.RebuildStream(ctx, &x, newLargeSource(size, text), side, h, o); err != nil {
			return err
		}
		fmt.Printf("%08x %d\n", h.Sum32(), x.End)
	default:
		return fmt.Errorf("unknown op %q", op)
	}
	return nil
}

// sourceCRC returns the raw stream's CRC-32 and size, as large-run rebuild
// prints them; the stream is the gzip member less its header and trailer.
func sourceCRC(gz string) (string, error) {
	f, err := os.Open(gz)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, _ := f.Stat()
	hdr, err := gzipHeaderLen(f)
	if err != nil {
		return "", err
	}
	n := st.Size() - hdr - 8
	h := crc32.NewIEEE()
	if _, err := io.Copy(h, io.NewSectionReader(f, hdr, n)); err != nil {
		return "", err
	}
	return fmt.Sprintf("%08x %d", h.Sum32(), n), nil
}

// gzipHeaderLen returns the length of the gzip member header at the start.
func gzipHeaderLen(r io.ReaderAt) (int64, error) {
	b := make([]byte, 4096)
	n, _ := r.ReadAt(b, 0)
	b = b[:n]
	if n < 10 || b[0] != 0x1f || b[1] != 0x8b {
		return 0, errors.New("not gzip")
	}
	flg, p := b[3], 10
	if flg&4 != 0 {
		p += 2 + int(b[p]) | int(b[p+1])<<8
	}
	for _, f := range []byte{8, 16} {
		if flg&f != 0 {
			p += bytes.IndexByte(b[p:], 0) + 1
		}
	}
	if flg&2 != 0 {
		p += 2
	}
	return int64(p), nil
}
