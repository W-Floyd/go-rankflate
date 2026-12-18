package main

import (
	"bufio"
	"bytes"
	"fmt"
	"runtime"
	"strconv"
	"strings"
)

// runScaling runs BenchmarkScaling and writes the SCALING section: per
// stream and operation, total MB/s by worker count and the speedup over one.
func runScaling(root string, args []string) error {
	fs, fl := newFlags("scaling", root)
	benchtime := fs.String("benchtime", "1s", "go test -benchtime")
	_ = fs.Parse(args)
	comp, err := ensureCorpus(root, *fl.corpus)
	if err != nil {
		return err
	}
	res, err := goCmd(root, []string{"RANKFLATE_CORPUS=" + comp}, "test", "-run", "^$", "-bench", "^BenchmarkScaling$",
		"-benchtime", *benchtime, "-timeout", "2h", ".")
	if err != nil {
		return err
	}
	type key struct{ stream, op string }
	var keys []key
	mbs := map[key]map[int]float64{}
	cpu := map[key]map[int]string{}
	chunks := map[key]string{}
	var workers []int
	seen := map[int]bool{}
	sc := bufio.NewScanner(bytes.NewReader(res))
	for sc.Scan() {
		name, vals, ok := parseBenchLine(sc.Text())
		if !ok {
			continue
		}
		f := strings.Split(strings.TrimPrefix(name, "BenchmarkScaling/"), "/")
		if len(f) != 3 || !strings.HasPrefix(f[2], "workers=") {
			continue
		}
		n, _ := strconv.Atoi(strings.TrimPrefix(f[2], "workers="))
		v, _ := strconv.ParseFloat(vals["MB/s"], 64)
		k := key{f[0], f[1]}
		if mbs[k] == nil {
			mbs[k], cpu[k] = map[int]float64{}, map[int]string{}
			keys = append(keys, k)
		}
		mbs[k][n], chunks[k], cpu[k][n] = v, vals["chunks"], vals["cpu-s/GB"]
		if !seen[n] {
			seen[n] = true
			workers = append(workers, n)
		}
	}
	if len(keys) == 0 {
		return fmt.Errorf("no scaling results")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "- Go: `%s`\n- Platform: `%s/%s`, GOMAXPROCS %d\n- CPU: %s\n- `-benchtime=%s`\n\n",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), cpuName(), *benchtime)
	b.WriteString("Each stream is cut at block boundaries into chunks of about 256 KiB of plain text, each analyzed\n" +
		"(or rebuilt) on its own with the 32 KiB before it, by a pool of workers. MB/s are of plain text,\n" +
		"all workers together; ×N is the speedup over one worker. On a CPU with efficiency cores the last\n" +
		"rows run partly on them. CPU-s/GB is the process's user and system time per GB of plain text.\n" +
		"`analyze+verify` is Verify on; `analyze+verifyfull` adds VerifySample 1, every chunk rebuilt.\n\n")
	last := workers[len(workers)-1]
	b.WriteString("| stream | op | chunks |")
	for _, n := range workers {
		fmt.Fprintf(&b, " %d |", n)
	}
	fmt.Fprintf(&b, " CPU-s/GB, 1 | CPU-s/GB, %d |", last)
	b.WriteString("\n| --- | --- | ---: |" + strings.Repeat(" ---: |", len(workers)+2) + "\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "| %s | %s | %s |", k.stream, k.op, chunks[k])
		one := mbs[k][workers[0]]
		for _, n := range workers {
			v := mbs[k][n]
			if one > 0 && n != workers[0] {
				fmt.Fprintf(&b, " %.0f (×%.1f) |", v, v/one)
			} else {
				fmt.Fprintf(&b, " %.0f |", v)
			}
		}
		fmt.Fprintf(&b, " %s | %s |\n", cpu[k][workers[0]], cpu[k][last])
	}
	return writeSection(*fl.out, "SCALING", "scaling", b.String())
}
