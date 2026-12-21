package rankflate

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/W-Floyd/go-rankflate/internal/core"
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
		side, _, err := core.AnalyzeChunk(p, bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, &st)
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

// TestGoChunked reports the side information of 1 MiB chunks, verified and
// rebuilt, against the whole stream's.
func TestGoChunked(t *testing.T) {
	files, _ := filepath.Glob(os.Getenv("STREAMS") + "/*.deflate")
	var sumSide, sumStream int
	for _, f := range files {
		comp, _ := os.ReadFile(f)
		var plain, side, out bytes.Buffer
		res, err := AnalyzeStream(context.Background(), bytes.NewReader(comp), int64(len(comp)), &plain, &side, &Options{ChunkSize: 1 << 20, Verify: true, VerifySample: 1})
		if err != nil {
			t.Fatal(f, err)
		}
		if err := RebuildStream(context.Background(), &res.Index, bytes.NewReader(plain.Bytes()), bytes.NewReader(side.Bytes()), &out, nil); err != nil || !bytes.Equal(out.Bytes(), comp) {
			t.Fatal(f, "rebuild", err)
		}
		fmt.Printf("%s: stream %d chunks %d side %d (%.4f%%) %v\n", filepath.Base(f), len(comp), len(res.Index.Chunks), side.Len(), 100*float64(side.Len())/float64(len(comp)), res.Params)
		sumSide += side.Len()
		sumStream += len(comp)
	}
	fmt.Printf("total: stream %d side %d\n", sumStream, sumSide)
}
