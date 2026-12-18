package main

import (
	"bufio"
	"bytes"
	"fmt"
	"runtime"
	"strings"
)

// maxkStreams are the streams the MAXK section covers.
const maxkStreams = "go.gzip6|go.gzip9|json.gzip6|md.gzip9|go.zlibng6|go.libdeflate6|go.gzip1|storedheavy.gzip6"

// runMaxK runs BenchmarkMaxK and writes the MAXK section: side information
// and CPU-s/GB by Detect's K cap.
func runMaxK(root string, args []string) error {
	fs, fl := newFlags("maxk", root)
	benchtime := fs.String("benchtime", "3x", "go test -benchtime")
	_ = fs.Parse(args)
	comp, err := ensureCorpus(root, *fl.corpus)
	if err != nil {
		return err
	}
	res, err := goCmd(root, []string{"RANKFLATE_CORPUS=" + comp}, "test", "-run", "^$", "-bench", "^BenchmarkMaxK$/^("+maxkStreams+")$/",
		"-benchtime", *benchtime, "-timeout", "2h", ".")
	if err != nil {
		return err
	}
	type key struct{ stream, k string }
	var keys []key
	vals := map[key]map[string]map[string]string{} // op/workers -> metric -> value
	sc := bufio.NewScanner(bytes.NewReader(res))
	for sc.Scan() {
		name, v, ok := parseBenchLine(sc.Text())
		if !ok {
			continue
		}
		f := strings.Split(strings.TrimPrefix(name, "BenchmarkMaxK/"), "/")
		if len(f) != 4 {
			continue
		}
		k := key{f[0], strings.TrimPrefix(f[1], "maxk=")}
		if vals[k] == nil {
			vals[k] = map[string]map[string]string{}
			keys = append(keys, k)
		}
		vals[k][f[2]+"/"+strings.TrimPrefix(f[3], "workers=")] = v
	}
	if len(keys) == 0 {
		return fmt.Errorf("no MaxK results")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "- Go: `%s`\n- Platform: `%s/%s`\n- CPU: %s\n- `-benchtime=%s`\n\n", runtime.Version(), runtime.GOOS, runtime.GOARCH, cpuName(), *benchtime)
	b.WriteString("Detect's K capped at `MaxK`: replaying a shorter search than the encoder's costs side information and saves the\n" +
		"search, which is most of analysis and rebuild on lazy zlib levels. Each analysis includes Detect; 1 MiB chunks.\n" +
		"Side information is % of the stream's bytes; CPU-s/GB is user and system time per GB of plain text; MB/s are of\n" +
		"plain text, 16 workers together.\n\n")
	b.WriteString("| stream | MaxK | side % | analyze CPU-s/GB | rebuild CPU-s/GB | analyze MB/s, 16 | rebuild MB/s, 16 |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, k := range keys {
		v := vals[k]
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s |\n", k.stream, k.k, v["analyze/1"]["side%"],
			v["analyze/1"]["cpu-s/GB"], v["rebuild/1"]["cpu-s/GB"], v["analyze/16"]["MB/s"], v["rebuild/16"]["MB/s"])
	}
	return writeSection(*fl.out, "MAXK", "maxk", b.String())
}
