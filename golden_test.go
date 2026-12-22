package rankflate

import (
	"bytes"
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

var goldenUpdate = flag.Bool("golden.update", false, "rewrite testdata/golden from the installed compressors")

// goldenNames are the corpus streams kept as golden vectors: one per
// encoder family and block mix.
var goldenNames = []string{
	"vec/gzip1", "vec/gzip6", "vec/gzip9", "vec/pigz6", "vec/zlib-ng1", "vec/zlib-ng6", "vec/zlib-ng9",
	"vec/libdeflate-gzip1", "vec/libdeflate-gzip6", "vec/libdeflate-gzip9", "vec/libdeflate-gzip12", "vec/7zz1", "vec/7zz5", "vec/7zz9", "vec/flate0", "vec/flate6", "vec/flate9", "short/flate6", "empty/flate6",
}

// goldenFixtures are golden vectors from streams kept in the repository,
// by encoders the tests cannot run: name to the stream's path.
var goldenFixtures = map[string]string{
	"go126.flate6": "internal/models/gotable/goflateclassic/testdata/l6.deflate",
}

const goldenChunk = 4 << 10

// TestGolden holds the format to Version: side information and indexes
// written by earlier releases (NAME@COMMIT files, kept when the analysis
// changed) must rebuild their streams exactly. It also
// requires analysis to give the same bytes again, which content-addressed
// stores rely on; if a change to the analysis is intended (its output still
// rebuilds), rewrite the vectors with -golden.update.
func TestGolden(t *testing.T) {
	dir := filepath.Join("testdata", "golden")
	if *goldenUpdate {
		writeGolden(t, dir)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.deflate"))
	if len(files) == 0 {
		t.Fatal("no golden vectors")
	}
	ctx := context.Background()
	for _, f := range files {
		base := strings.TrimSuffix(f, ".deflate")
		comp, _ := os.ReadFile(f)
		side, _ := os.ReadFile(base + ".side")
		enc, _ := os.ReadFile(base + ".index")
		var x Index
		if err := x.Parse(enc); err != nil {
			t.Fatalf("%s: index: %v", base, err)
		}
		var plain []byte
		if _, _, _, err := gzip.ParseBlocks(bytes.NewReader(comp), int64(len(comp)), 0, nil, func(_ *gzip.Block, p []byte) error {
			plain = append(plain, p...)
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", base, err)
		}
		var out bytes.Buffer
		if err := RebuildStream(ctx, &x, bytes.NewReader(plain), bytes.NewReader(side), &out, nil); err != nil {
			t.Fatalf("%s: rebuild: %v", base, err)
		}
		if !bytes.Equal(out.Bytes(), comp) {
			t.Fatalf("%s: rebuilt bytes differ at %d", base, firstDiff(out.Bytes(), comp))
		}
		if strings.Contains(base, "@") {
			continue // an earlier release's output: it must rebuild, not recur
		}
		var s2 bytes.Buffer
		res, err := AnalyzeStream(ctx, bytes.NewReader(comp), int64(len(comp)), &bytes.Buffer{}, &s2, &Options{ChunkSize: goldenChunk})
		if err != nil {
			t.Fatalf("%s: analyze: %v", base, err)
		}
		if !bytes.Equal(s2.Bytes(), side) || !bytes.Equal(res.Index.Encode(), enc) {
			t.Errorf("%s: analysis output changed (the stored vectors still rebuild); -golden.update if intended", base)
		}
	}
}

func writeGolden(t *testing.T, dir string) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, n := range goldenNames {
		want[n] = true
	}
	ctx := context.Background()
	for _, s := range toolStreams(t) {
		if !want[s.name] {
			continue
		}
		delete(want, s.name)
		starts := blockStarts(t, s.comp)
		comp := s.comp[:(starts[len(starts)-1]+7)/8]
		var side bytes.Buffer
		res, err := AnalyzeStream(ctx, bytes.NewReader(comp), int64(len(comp)), &bytes.Buffer{}, &side, &Options{ChunkSize: goldenChunk})
		if err != nil {
			t.Fatal(err)
		}
		base := filepath.Join(dir, strings.ReplaceAll(s.name, "/", "."))
		for ext, b := range map[string][]byte{".deflate": comp, ".side": side.Bytes(), ".index": res.Index.Encode()} {
			if err := os.WriteFile(base+ext, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for n := range want {
		t.Logf("no %s here (compressor not installed): its vector is not rewritten", n)
	}
	for name, path := range goldenFixtures {
		comp, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		starts := blockStarts(t, comp)
		comp = comp[:(starts[len(starts)-1]+7)/8]
		var side bytes.Buffer
		res, err := AnalyzeStream(ctx, bytes.NewReader(comp), int64(len(comp)), &bytes.Buffer{}, &side, &Options{ChunkSize: goldenChunk})
		if err != nil {
			t.Fatal(err)
		}
		base := filepath.Join(dir, name)
		for ext, b := range map[string][]byte{".deflate": comp, ".side": side.Bytes(), ".index": res.Index.Encode()} {
			if err := os.WriteFile(base+ext, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}
