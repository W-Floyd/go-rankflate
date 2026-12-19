package rankflate

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestGoStreams(t *testing.T) {
	files, _ := filepath.Glob(os.Getenv("STREAMS") + "/*.deflate")
	names := []string{"block", "header", "litDecision", "matchDecision", "length", "dist", "stored"}
	for _, f := range files {
		comp, _ := os.ReadFile(f)
		var p Params
		var err error
		if os.Getenv("TABLE") != "" {
			p = Params{Model: 1}
			fmt.Sscan(os.Getenv("TABLE"), &p.Table)
		} else {
			p, err = Detect(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, 4096)
		}
		if err != nil {
			fmt.Println(f, err)
			continue
		}
		var st Stats
		side, _, err := analyze(p, bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, &st)
		if err != nil {
			fmt.Println(f, err)
			continue
		}
		fmt.Printf("%s: stream %d side %d (%.1f%%) %v; %d literals %d matches %d blocks (%d dynamic, %d headers predicted)\n  bytes:", filepath.Base(f), len(comp), len(side), 100*float64(len(side))/float64(len(comp)), p, st.Literals, st.Matches, st.Blocks, st.Dynamic, st.HeadersPredicted)
		for i, b := range st.Bits {
			fmt.Printf(" %s %.0f", names[i], b/8)
		}
		fmt.Printf("; exact lengths %d, exact dists %d, dist escapes %d\n", st.LenExact, st.DistExact, st.DistEscape)
	}
}
