package main

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// runCorpus runs the root package's spike test over the corpus, and
// preflate-rs on the same raw streams, and writes the CORPUS section.
func runCorpus(root string, args []string) error {
	fs, fl := newFlags("corpus", root)
	_ = fs.Parse(args)
	out, corpus, ks, toolchain := fl.out, fl.corpus, fl.ks, fl.toolchain
	comp, err := ensureCorpus(root, *corpus)
	if err != nil {
		return err
	}
	raw := filepath.Join(*corpus, "raw")
	if err := os.MkdirAll(raw, 0o755); err != nil {
		return err
	}

	log.Printf("spike over %s (one row per stream)", comp)
	cmd := exec.Command("go", "test", "-run", "^TestSpike$", "-count=1", "-timeout", "2h", "-v", ".",
		"-spike", comp, "-spike.raw", raw, "-spike.k", *ks)
	cmd.Dir = root
	cmd.Stderr = os.Stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var rows []string
	sc := bufio.NewScanner(pipe)
	for sc.Scan() {
		if line := sc.Text(); strings.HasPrefix(line, "| ") {
			rows = append(rows, line)
			log.Print(strings.SplitN(line, "|", 3)[1])
		} else if strings.Contains(line, "FAIL") || strings.Contains(line, "_test.go") {
			log.Print(line)
		}
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("spike: %w", err)
	}
	if len(rows) < 2 {
		return fmt.Errorf("spike printed no table")
	}

	pf := preflate(root, raw, *toolchain)
	pfDir := filepath.Join(root, "..", "preflate-rs")
	pfRev := gitOut(pfDir, "rev-parse", "HEAD")
	if gitOut(pfDir, "status", "--porcelain") != "" {
		pfRev += " (with uncommitted changes)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "- Go: `%s`\n- Platform: `%s/%s`\n- CPU: %s\n- Corpus: `scripts/corpus.sh` (8 MiB each of Go source, Markdown, JSON; a stored-heavy tar of zstd files and text, gzip -6)\n\n",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, cpuName())
	b.WriteString(legend)
	if pf != nil {
		fmt.Fprintf(&b, "\npreflate-rs: `%s` at `%s`, the checkout beside this repository; a fork, not stock preflate-rs.\n",
			gitOut(pfDir, "remote", "get-url", "origin"), pfRev)
	}
	if pf == nil {
		b.WriteString("\npreflate-rs: not run (needs ../preflate-rs and cargo; see -toolchain).\n")
	}
	b.WriteString("\n")
	for i, row := range rows {
		b.WriteString(row)
		switch {
		case pf == nil:
		case i == 0:
			b.WriteString(" preflate % | preflate ana MB/s | preflate rec MB/s |")
		default:
			name := strings.TrimSpace(strings.SplitN(row, "|", 3)[1])
			if r, ok := pf[name]; ok {
				b.WriteString(r)
			} else {
				b.WriteString(" fails | | |")
			}
		}
		b.WriteString("\n")
		if i == 0 {
			n := strings.Count(row, "|") - 1
			if pf != nil {
				n += 3
			}
			b.WriteString("|" + strings.Repeat(" --- |", 4) + strings.Repeat(" ---: |", n-4) + "\n")
		}
	}
	return writeSection(*out, "CORPUS", "corpus", b.String())
}

const legend = `Each stream is one chunk. Parameters are fitted by Detect on its first MiB;
then K varies, "K=chain" being the fitted level's max_chain. Sizes are side
information as % of the compressed stream; "other ins" is the best K with
the other insert rule. The detail columns are for the smallest side
information: coded bits per match and per literal, the headers' share of the
side information, dynamic headers predicted. MB/s are of plain text, one
core: analysis (no check) and rebuild. preflate-rs runs with verification on
and its parallelism off; its MB/s are of CPU time, analysis including its
verification.
`

// preflate builds and runs the preflate-rs harness on every raw stream,
// returning table cells by stream name, or nil if it cannot run.
func preflate(root, raw, toolchain string) map[string]string {
	dir := filepath.Join(root, "benchmarks", "preflate")
	args := []string{"build", "--release", "--quiet"}
	if toolchain != "" {
		args = append([]string{"+" + toolchain}, args...)
	}
	build := exec.Command("cargo", args...)
	build.Dir, build.Stdout, build.Stderr = dir, os.Stderr, os.Stderr
	log.Print("building the preflate-rs harness")
	if err := build.Run(); err != nil {
		log.Printf("preflate-rs harness: %v; skipping preflate", err)
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(raw, "*.raw"))
	log.Printf("preflate-rs on %d streams", len(files))
	run := exec.Command(filepath.Join(dir, "target", "release", "pfbench"), files...)
	run.Stderr = os.Stderr
	res, err := run.Output()
	if err != nil {
		log.Printf("preflate-rs: %v; skipping preflate", err)
		return nil
	}
	cells := map[string]string{}
	for _, line := range strings.Split(string(res), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 8 {
			continue
		}
		name := filepath.Base(f[0])
		for _, s := range []string{".raw", ".gz", ".zz"} {
			name = strings.TrimSuffix(name, s)
		}
		num := func(i int) float64 { v, _ := strconv.ParseFloat(f[i], 64); return v }
		if num(3) < 0 {
			continue
		}
		cells[name] = fmt.Sprintf(" %.3f | %.0f | %.0f |", 100*num(3)/num(1), num(2)/1e6/num(6), num(2)/1e6/num(7))
	}
	return cells
}

func gitOut(dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}
