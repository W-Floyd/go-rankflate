package rankflate

import (
	"bytes"
	"io"
	"os"
	"testing"
)

var benchFile = os.Getenv("RANKFLATE_BENCH")

func benchStream(b *testing.B) ([]byte, int64) {
	if benchFile == "" {
		b.Skip("RANKFLATE_BENCH unset")
	}
	raw, err := os.ReadFile(benchFile)
	if err != nil {
		b.Fatal(err)
	}
	comp := rawDeflate(b, benchFile, raw)
	end := streamEnd(b, comp)
	return comp[:(end+7)/8], end
}

// Benchmarks take one stream, RANKFLATE_BENCH (.gz or .zz), as one chunk;
// MB/s are of plain text, per core.

func detected(b *testing.B, comp []byte) Params {
	p, err := Detect(bytes.NewReader(comp), int64(len(comp)), 0, -1, nil, 4096)
	if err != nil {
		b.Fatal(err)
	}
	return p
}

func BenchmarkDetect(b *testing.B) {
	comp, _ := benchStream(b)
	for b.Loop() {
		detected(b, comp)
	}
}

func BenchmarkAnalyze(b *testing.B) {
	comp, end := benchStream(b)
	pc, _ := parseChunk(bytes.NewReader(comp), int64(len(comp)), 0, end, nil, 0)
	p := detected(b, comp)
	b.SetBytes(int64(len(pc.buf)))
	for b.Loop() {
		if _, err := Analyze(p, bytes.NewReader(comp), int64(len(comp)), 0, end, nil, &bytes.Buffer{}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRebuild(b *testing.B) {
	comp, end := benchStream(b)
	p := detected(b, comp)
	var plain bytes.Buffer
	side, err := Analyze(p, bytes.NewReader(comp), int64(len(comp)), 0, end, nil, &plain)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(plain.Len()))
	for b.Loop() {
		if _, _, err := Rebuild(p, side, plain.Bytes(), nil, 0, io.Discard); err != nil {
			b.Fatal(err)
		}
	}
}
