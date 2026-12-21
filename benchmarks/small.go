package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	rankflate "github.com/W-Floyd/go-rankflate"
)

// smallTool compresses a member; wrap is the bytes before and after the
// raw deflate stream (gzip's header is 10 bytes from these tools).
type smallTool struct {
	name       string
	cmd        []string
	head, tail int
}

var smallTools = []smallTool{
	{"gzip1", []string{"gzip", "-1", "-c"}, 10, 8},
	{"gzip6", []string{"gzip", "-6", "-c"}, 10, 8},
	{"libdeflate1", []string{"libdeflate-gzip", "-1", "-c"}, 10, 8},
	{"libdeflate6", []string{"libdeflate-gzip", "-6", "-c"}, 10, 8},
	{"zlibng6", []string{"python3", "-I", "-c", zlibNGScript, zlibNGLib, "6"}, 2, 4},
}

const zlibNGLib = "/opt/homebrew/opt/zlib-ng-compat/lib/libz.dylib"

const zlibNGScript = "import ctypes,sys\nz=ctypes.CDLL(sys.argv[1]);d=sys.stdin.buffer.read();n=ctypes.c_ulong(len(d)+len(d)//100+1024);o=ctypes.create_string_buffer(n.value)\nassert z.compress2(o,ctypes.byref(n),d,ctypes.c_ulong(len(d)),int(sys.argv[2]))==0\nsys.stdout.buffer.write(o.raw[:n.value])"

// smallSizes are the members' sizes; smallMembers how many of each per
// tool, drawn from the corpus's Go source and Markdown.
var smallSizes = []int{1 << 10, 16 << 10, 256 << 10}

const smallMembers = 32

// runSmall is the SMALL section: archive members one call each, side
// information and time per stream, against preflate-rs.
func runSmall(root string, args []string) error {
	fs, f := newFlags("small", root)
	_ = fs.Parse(args)
	comp, err := ensureCorpus(root, *f.corpus)
	if err != nil {
		return err
	}
	plainDir := filepath.Join(filepath.Dir(comp), "plain")
	var texts [][]byte
	for _, n := range []string{"go", "md"} {
		b, err := os.ReadFile(filepath.Join(plainDir, n))
		if err != nil {
			return err
		}
		texts = append(texts, b)
	}
	raw, err := os.MkdirTemp("", "rankflate-small")
	if err != nil {
		return err
	}
	defer os.RemoveAll(raw)

	type row struct {
		size               int
		tool               string
		files              []string
		comp, side, index  int64
		ana, anaPrior, reb time.Duration
		alloc              uint64
		pfSide, pfFail     int64
		pfAna, pfRec       float64
	}
	var rows []*row
	ctx := context.Background()
	for _, size := range smallSizes {
		for _, tl := range smallTools {
			if _, err := exec.LookPath(tl.cmd[0]); err != nil {
				continue
			}
			if tl.name == "zlibng6" {
				if _, err := os.Stat(zlibNGLib); err != nil {
					continue
				}
			}
			r := &row{size: size, tool: tl.name}
			log.Printf("small: %d KiB %s", size>>10, tl.name)
			var priors []rankflate.Prior
			for k := range smallMembers {
				text := texts[k%len(texts)]
				off := (k / len(texts)) * (len(text) - size) / (smallMembers / len(texts))
				plain := text[off : off+size]
				cmd := exec.Command(tl.cmd[0], tl.cmd[1:]...)
				cmd.Stdin = bytes.NewReader(plain)
				out, err := cmd.Output()
				if err != nil {
					return fmt.Errorf("%s: %w", tl.name, err)
				}
				stream := out[tl.head : len(out)-tl.tail]
				file := filepath.Join(raw, fmt.Sprintf("%d.%s.%d.raw", size, tl.name, k))
				if err := os.WriteFile(file, stream, 0o644); err != nil {
					return err
				}
				r.files = append(r.files, file)
				r.comp += int64(len(stream))

				var ms0, ms1 runtime.MemStats
				runtime.ReadMemStats(&ms0)
				var pl, side, back bytes.Buffer
				t := time.Now()
				res, err := rankflate.AnalyzeStream(ctx, bytes.NewReader(stream), int64(len(stream)), &pl, &side, &rankflate.Options{Workers: 1})
				if err != nil {
					return fmt.Errorf("%s member %d: %w", tl.name, k, err)
				}
				r.ana += time.Since(t)
				x := res.Index
				t = time.Now()
				if err := rankflate.RebuildStream(ctx, &x, bytes.NewReader(pl.Bytes()), bytes.NewReader(side.Bytes()), &back, &rankflate.Options{Workers: 1}); err != nil {
					return err
				}
				r.reb += time.Since(t)
				runtime.ReadMemStats(&ms1)
				r.alloc += ms1.TotalAlloc - ms0.TotalAlloc
				if !bytes.Equal(back.Bytes(), stream) {
					return fmt.Errorf("%s member %d: rebuilt bytes differ", tl.name, k)
				}
				r.side += int64(side.Len())
				r.index += int64(len(x.Encode()))
				// An archive's later members, given the first's fit.
				o := &rankflate.Options{Workers: 1, Priors: priors}
				if k == 0 {
					o.Fitted = func(p rankflate.Prior) { priors = append(priors, p) }
				}
				t = time.Now()
				if _, err := rankflate.AnalyzeStream(ctx, bytes.NewReader(stream), int64(len(stream)), &bytes.Buffer{}, &bytes.Buffer{}, o); err != nil {
					return err
				}
				r.anaPrior += time.Since(t)
			}
			rows = append(rows, r)
		}
	}

	pf := map[string][]string{}
	var all []string
	for _, r := range rows {
		all = append(all, r.files...)
	}
	if bin := buildPfbench(root, *f.toolchain); bin != "" {
		log.Printf("preflate-rs on %d streams", len(all))
		out, err := exec.Command(bin, all...).Output()
		if err != nil {
			log.Printf("preflate-rs: %v", err)
		}
		for _, line := range strings.Split(string(out), "\n") {
			if c := strings.Split(line, "\t"); len(c) >= 8 {
				pf[c[0]] = c
			}
		}
	}
	for _, r := range rows {
		for _, file := range r.files {
			c, ok := pf[file]
			num := func(i int) float64 { v, _ := strconv.ParseFloat(c[i], 64); return v }
			if !ok || num(3) < 0 {
				r.pfFail++
				continue
			}
			r.pfSide += int64(num(3))
			r.pfAna += num(6)
			r.pfRec += num(7)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "- Go: `%s`\n- Platform: `%s/%s`\n- CPU: %s\n\n%s\n", runtime.Version(), runtime.GOOS, runtime.GOARCH, cpuName(), smallLegend)
	b.WriteString("| member | compressor | comp B | side B | index B | analyze ms | analyze ms, prior | rebuild ms | alloc MB | preflate B | preflate analyze ms | preflate rebuild ms |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, r := range rows {
		n := float64(smallMembers)
		ms := func(d time.Duration) string { return fmt.Sprintf("%.2f", float64(d.Microseconds())/1e3/n) }
		pfs, pfa, pfr := "fails", "", ""
		if len(pf) == 0 {
			pfs = "" // not run
		} else if ok := n - float64(r.pfFail); ok > 0 {
			pfs = fmt.Sprintf("%.0f", float64(r.pfSide)/ok)
			if r.pfFail > 0 {
				pfs += fmt.Sprintf(" (%d fail)", r.pfFail)
			}
			pfa, pfr = fmt.Sprintf("%.2f", 1e3*r.pfAna/ok), fmt.Sprintf("%.2f", 1e3*r.pfRec/ok)
		}
		fmt.Fprintf(&b, "| %d KiB | %s | %.0f | %.1f | %.1f | %s | %s | %s | %.1f | %s | %s | %s |\n",
			r.size>>10, r.tool, float64(r.comp)/n, float64(r.side)/n, float64(r.index)/n,
			ms(r.ana), ms(r.anaPrior), ms(r.reb), float64(r.alloc)/n/(1<<20), pfs, pfa, pfr)
	}
	fmt.Print(b.String())
	return writeSection(*f.out, "SMALL", "small", b.String())
}

const smallLegend = `Archive members, one call each: 32 per row, slices of the corpus's Go
source and Markdown, compressed apart. Bytes and times are per member, one
worker; "analyze" includes Detect, "prior" is a later member of the same
archive given the first's fit (Options.Priors), which skips Detect. Side
information includes the chunk header (about 21 bytes: parameters, two
CRC-32Cs); the index is stored apart. alloc is bytes allocated per member
by analysis and rebuild. preflate-rs runs as in the CORPUS section.`

// buildPfbench builds the preflate-rs harness and returns its binary, or ""
// if it cannot.
func buildPfbench(root, toolchain string) string {
	dir := filepath.Join(root, "benchmarks", "preflate")
	args := []string{"build", "--release", "--quiet"}
	if toolchain != "" {
		args = append([]string{"+" + toolchain}, args...)
	}
	build := exec.Command("cargo", args...)
	build.Dir, build.Stdout, build.Stderr = dir, os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		log.Printf("preflate-rs harness: %v; skipping preflate", err)
		return ""
	}
	return filepath.Join(dir, "target", "release", "pfbench")
}
