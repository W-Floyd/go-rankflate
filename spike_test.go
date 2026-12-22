package rankflate

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/W-Floyd/go-rankflate/internal/core"
	"github.com/W-Floyd/go-rankflate/internal/models/zlibexact"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

var (
	spikeCorpus = flag.String("spike", "", "spike: directory of .gz/.zz files to measure (see scripts/corpus.sh)")
	spikeRaw    = flag.String("spike.raw", "", "spike: write each raw deflate stream here, for preflate")
	spikeKs     = flag.String("spike.k", "1,4,8,16,32", "spike: K values")
)

// rawDeflate strips a gzip member's or zlib stream's wrapper.
func rawDeflate(t testing.TB, name string, b []byte) []byte {
	if strings.HasSuffix(name, ".zz") {
		return b[2:]
	}
	if len(b) < 18 || b[0] != 0x1f || b[1] != 0x8b {
		t.Fatalf("%s: not gzip", name)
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
	return b[p:]
}

// streamEnd returns the bit after the final block.
func streamEnd(t testing.TB, comp []byte) int64 {
	end, _, _, err := gzip.ParseBlocks(bytes.NewReader(comp), int64(len(comp)), 0, nil, func(*gzip.Block, []byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return end
}

type spikeRun struct {
	p          Params
	plain      []byte
	side       int
	st         Stats
	ana, rebld time.Duration
}

func runSpike(t testing.TB, comp []byte, end int64, p Params) spikeRun {
	var st Stats
	t0 := time.Now()
	side, pc, err := core.AnalyzeChunk(p, bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, &st)
	if err != nil {
		t.Fatalf("%v: %v", p, err)
	}
	ta := time.Since(t0)
	plain := pc.Buf[pc.Window:]
	var out bytes.Buffer
	t0 = time.Now()
	err = Rebuild(p, side, plain, nil, &out)
	tr := time.Since(t0)
	if err != nil {
		t.Fatalf("%v: rebuild: %v", p, err)
	}
	want := comp[:(end+7)/8]
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("%v: rebuilt %d bytes differ from %d at %d", p, out.Len(), len(want), firstDiff(out.Bytes(), want))
	}
	return spikeRun{p, plain, len(side), st, ta, tr}
}

func firstDiff(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

// TestSpike measures side information and speed per stream of a corpus:
//
//	go test -run Spike -spike DIR -v
//
// Each stream is one chunk. Parameters are fitted on its first MiB, then
// K varies; "chain" is the fitted zlib level's max_chain. The detail
// columns are for the smallest side information. K and the insert rule are
// the zlib family's: another model is measured as fitted only.
func TestSpike(t *testing.T) {
	if *spikeCorpus == "" {
		t.Skip("no -spike corpus")
	}
	files, _ := filepath.Glob(filepath.Join(*spikeCorpus, "*"))
	sort.Strings(files)
	var ks []int
	for _, s := range strings.Split(*spikeKs, ",") {
		var k int
		fmt.Sscan(s, &k)
		ks = append(ks, k)
	}
	hdr := "| stream | comp KB | stored % | fitted | "
	for _, k := range ks {
		hdr += fmt.Sprintf("K=%d | ", k)
	}
	fmt.Println(hdr + "K=chain | other ins | bits/match | bits/lit | hdr % of side | hdrs pred | ana MB/s K=32 | reb MB/s K=32 | ana MB/s chain | reb MB/s chain |")
	for _, path := range files {
		name := filepath.Base(path)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		comp := rawDeflate(t, name, b)
		end := streamEnd(t, comp)
		comp = comp[:(end+7)/8]
		if *spikeRaw != "" {
			os.WriteFile(filepath.Join(*spikeRaw, name+".raw"), comp, 0o644)
		}
		pc, err := core.ParseChunk(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, core.DetectSample)
		if err != nil {
			t.Fatal(err)
		}
		fp, err := core.Fit(pc, 1<<16)
		if err != nil {
			t.Fatal(err)
		}
		row := ""
		var best, k32, chain spikeRun
		zlib := fp.Model == 0 || fp.Model == zlibexact.ModelZlibExact
		for i, k := range append(slices.Clone(ks), fp.K) {
			if !zlib && i < len(ks) {
				row += "- | "
				continue
			}
			p := fp
			p.K = k
			r := runSpike(t, comp, end, p)
			row += fmt.Sprintf("%.3f | ", pct(r.side, len(comp)))
			if best.side == 0 || r.side < best.side {
				best = r
			}
			if k == 32 {
				k32 = r
			}
			chain = r
		}
		other, ana32, reb32 := "-", "-", "-"
		mb := func(d time.Duration) string {
			return fmt.Sprintf("%.0f", float64(len(chain.plain))/1e6/d.Seconds())
		}
		if zlib {
			o := best.p
			if o.MaxInsert == 0 {
				o.MaxInsert = 6
			} else {
				o.MaxInsert = 0
			}
			other = fmt.Sprintf("%.3f", pct(runSpike(t, comp, end, o).side, len(comp)))
		}
		if k32.side > 0 {
			ana32, reb32 = mb(k32.ana), mb(k32.rebld)
		}
		st := best.st
		plain := float64(len(chain.plain))
		mbits := st.Bits[core.CatMatchDecision] + st.Bits[core.CatLength] + st.Bits[core.CatDist]
		total := 0.0
		for _, x := range st.Bits {
			total += x
		}
		storedPct := 100 * float64(st.StoredBytes) / plain
		fmt.Printf("| %s | %d | %.1f | %s | %s%s | %.3f | %.4f | %.1f | %d/%d | %s | %s | %s | %s |\n",
			strings.TrimSuffix(strings.TrimSuffix(name, ".gz"), ".zz"), len(comp)/1024, storedPct, short(fp), row,
			other, mbits/float64(max(1, st.Matches)), st.Bits[core.CatLitDecision]/float64(max(1, st.Literals)),
			100*st.Bits[core.CatHeader]/total, st.HeadersPredicted, st.Dynamic, ana32, reb32, mb(chain.ana), mb(chain.rebld))
	}
}

func pct(a, b int) float64 { return 100 * float64(a) / float64(b) }

func short(p Params) string {
	if p.Model != 0 && p.Model != zlibexact.ModelZlibExact {
		return strings.TrimPrefix(p.String(), "model=")
	}
	ins := "all"
	if p.MaxInsert > 0 {
		ins = fmt.Sprint(p.MaxInsert)
	}
	h := ""
	if p.Hash == 1 {
		h = " ng"
	}
	if p.MinLength > 0 {
		h += fmt.Sprintf(" min%d", p.MinLength)
	}
	if p.EarlyExit > 0 {
		h += " early"
	}
	return fmt.Sprintf("K%d lz%d g%d n%d ins%s%s", p.K, p.MaxLazy, p.GoodLength, p.NiceLength, ins, h)
}
