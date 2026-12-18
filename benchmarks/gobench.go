package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// runGoBench runs the root package's benchmarks on the corpus and writes
// the BENCHMARKS section.
func runGoBench(root string, args []string) error {
	fs, fl := newFlags("go", root)
	benchtime := fs.String("benchtime", "1s", "go test -benchtime")
	count := fs.Int("count", 1, "go test -count")
	bench := fs.String("bench", "^Benchmark(Detect|Analyze|Rebuild)$", "go test -bench pattern")
	_ = fs.Parse(args)
	comp, err := ensureCorpus(root, *fl.corpus)
	if err != nil {
		return err
	}

	res, err := goCmd(root, []string{"RANKFLATE_CORPUS=" + comp}, "test", "-run", "^$", "-bench", *bench, "-benchmem",
		"-benchtime", *benchtime, "-count", fmt.Sprint(*count), "-timeout", "2h", ".")
	if err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "- Go: `%s`\n- Platform: `%s/%s`\n- CPU: %s\n- `-benchtime=%s -count=%d`, one stream per chunk, one core; MB/s of plain text\n\n",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, cpuName(), *benchtime, *count)
	b.WriteString("| benchmark | ns/op | MB/s | B/op | allocs/op |\n| --- | ---: | ---: | ---: | ---: |\n")
	sc := bufio.NewScanner(bytes.NewReader(res))
	for sc.Scan() {
		name, vals, ok := parseBenchLine(sc.Text())
		if !ok {
			continue
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", name, vals["ns/op"], vals["MB/s"], vals["B/op"], vals["allocs/op"])
	}
	return writeSection(*fl.out, "BENCHMARKS", "go", b.String())
}

// parseBenchLine splits a go test benchmark result line into its name,
// without the -GOMAXPROCS suffix, and its value/unit pairs.
func parseBenchLine(line string) (string, map[string]string, bool) {
	f := strings.Fields(line)
	if len(f) < 4 || !strings.HasPrefix(f[0], "Benchmark") {
		return "", nil, false
	}
	name := f[0]
	if i := strings.LastIndexByte(name, '-'); i > 0 && strings.Trim(name[i+1:], "0123456789") == "" {
		name = name[:i]
	}
	vals := map[string]string{}
	for i := 2; i+1 < len(f); i += 2 {
		vals[f[i+1]] = f[i]
	}
	return name, vals, true
}

func cpuName() string {
	if out, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output(); err == nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			return s
		}
	}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
				return strings.TrimSpace(v)
			}
		}
	}
	return "unknown"
}
