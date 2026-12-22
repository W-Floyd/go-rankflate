// Package rankflate turns a raw deflate stream into its plain text plus
// side information, and rebuilds the exact original bits from the two.
//
// A predictor fed only plain text, a replay of the encoder's match finder
// and parse (zlib's, zlib-ng's, libdeflate's, 7-Zip's or Go's), guesses each
// token; the side information range-codes how the stream differs from the
// guesses. Streams are cut into chunks at block boundaries; each chunk needs
// only the 32 KiB of plain text before it, so chunks analyze and rebuild
// independently.
package rankflate

// The engine is internal/core; each model is a package under
// internal/models that registers itself with core from init, so adding
// one is a new package and an import below.

import (
	"context"
	"io"

	"github.com/W-Floyd/go-rankflate/internal/core"
	_ "github.com/W-Floyd/go-rankflate/internal/models/gotable"
	_ "github.com/W-Floyd/go-rankflate/internal/models/libdeflate"
	_ "github.com/W-Floyd/go-rankflate/internal/models/sevenzip"
	_ "github.com/W-Floyd/go-rankflate/internal/models/zlibexact"
	_ "github.com/W-Floyd/go-rankflate/internal/models/zlibng"
)

// Version is the format of the side information and the index, the first
// byte of each chunk's side information and of an encoded Index. It is
// frozen: side information and indexes written at Version V rebuild with
// every later release that still claims V (testdata/golden holds vectors
// TestGolden checks). A release that cannot keep that promise bumps it.
const Version = core.Version

// ErrTooCostly is AnalyzeStream giving up: the side information passed
// Options.MaxSide.
var ErrTooCostly = core.ErrTooCostly

// ErrPriorTooCostly is an ErrTooCostly of one of Options.Priors, where
// Detect finds other parameters: the stream may do without Priors, both
// outputs written anew.
var ErrPriorTooCostly = core.ErrPriorTooCostly

// ErrChunkTooLarge is a chunk past Options.MaxChunk.
var ErrChunkTooLarge = core.ErrChunkTooLarge

// ErrPlainMismatch is a chunk whose plain text, as AnalyzeStream wrote it,
// is not what its blocks give: a match its tokens contradict, or a stored
// block's bytes other than the stream's. (A literal's byte is the plain
// text's by construction; Verify checks its code.)
var ErrPlainMismatch = core.ErrPlainMismatch

// ErrVerify is a chunk failing Options.Verify or VerifySample.
var ErrVerify = core.ErrVerify

// Params are a stream's predictor settings; Detect fits them on a sample.
type Params = core.Params

// Options tune AnalyzeStream and RebuildChunks; nil means the defaults.
type Options = core.Options

// Result is what AnalyzeStream found.
type Result = core.Result

// Prior is parameters fitted on another stream, and the share of its start
// they cost there (Result.Share).
type Prior = core.Prior

// Index locates a stream's chunks in its plain text, its side information
// and the stream itself, to rebuild a range of the stream from the chunks
// that cover it.
type Index = core.Index

// Chunk is where a chunk starts in the plain text, the side information
// and the stream. It owns the stream's bytes from Byte up to the next
// chunk's Byte (or End); LeadBits of the first are the chunk before's,
// which the chunk's side information holds, so it rebuilds them whole.
type Chunk = core.Chunk

// Stats accounts a chunk's coded bits by what they encode.
type Stats = core.Stats

// Progress counts a run's work for callers to poll: pass one in
// Options.Progress and call Snapshot whenever, from any goroutine. Rankflate
// only updates it, never calls out, so a slow poller holds nothing up. Use
// a Progress for one run at a time.
type Progress = core.Progress

// Analyzed is a chunk's analysis, for Options.Checkpoint and Options.Resume.
type Analyzed = core.Analyzed

// ProgressSnapshot is a Progress at one moment.
type ProgressSnapshot = core.ProgressSnapshot

// Phase is what a run is doing.
type Phase = core.Phase

// A Pool runs the CPU-bound work of every analysis and rebuild given it:
// chunks, and Detect. At most its limit run at once, on goroutines it
// starts only while work waits, and at most its limit more wait queued, so
// the chunks held in memory are bounded by the pool, not by the number of
// calls times their Workers. Each call still runs at most its own Workers
// chunks at a time. Options.Pool nil means the package's default pool,
// GOMAXPROCS wide.
type Pool = core.Pool

// The phases of a Progress.
const (
	PhaseIdle       = core.PhaseIdle
	PhaseDetecting  = core.PhaseDetecting
	PhaseAnalyzing  = core.PhaseAnalyzing
	PhaseRebuilding = core.PhaseRebuilding
	PhaseDone       = core.PhaseDone
	PhaseFailed     = core.PhaseFailed
)

// Analyze reads a chunk: the deflate blocks from startBit to endBit, both
// block boundaries, of the raw deflate stream in r (size bytes), with window
// the plain text before startBit (its last 32 KiB is used). endBit < 0 means
// up to the final block. It returns the chunk's side information and writes
// its plain text to plain.
//
// Rebuild gives back the bytes the chunk owns (see the format in
// rankflate.go): from startBit's byte, which the side information completes
// with the bits before startBit, up to endBit's byte, which the next chunk
// owns; with the final block, up to the byte after the stream.
func Analyze(p Params, r io.ReaderAt, size, startBit, endBit int64, window []byte, plain io.Writer) ([]byte, error) {
	return core.Analyze(p, r, size, startBit, endBit, window, plain)
}

// Rebuild writes the bytes a chunk owns from its side information, its
// plain text and the window before it, as Analyze took them. Malformed side
// information, or plain text or a window other than Analyze's, gives an
// error, never wrong bytes reported as right; on an error, what was written
// is garbage.
func Rebuild(p Params, side, plain, window []byte, w io.Writer) error {
	return core.Rebuild(p, side, plain, window, w)
}

// Detect fits parameters on the start of a chunk (as Analyze takes it, but
// endBit may be -1 for "as far as needed"): on its first MiB of plain text
// in Huffman blocks, within its first 64 MiB. It tries zlib's levels, each
// with every position inserted and with zlib's fast-level rule, with zlib's
// and zlib-ng's hash, at their full search, and returns those giving the
// least side information, with K capped at maxK: the encoder's search
// replayed shorter, trading side information for speed. (Fitting at the
// cap instead picks deeper-searching levels, which cost as much again.)
func Detect(r io.ReaderAt, size, startBit, endBit int64, window []byte, maxK int) (Params, error) {
	return core.Detect(r, size, startBit, endBit, window, maxK)
}

// Estimate is Detect with a forecast: the side information the fitted
// parameters cost on the start of the stream, as a fraction of the bytes it
// came from. It reads about a MiB of plain text, so it judges a stream
// before AnalyzeStream (and its MaxSide) commit to all of it.
func Estimate(r io.ReaderAt, size int64, maxK int) (Params, float64, error) {
	return core.Estimate(r, size, maxK)
}

// ZlibParams returns the parameters emulating zlib's level 1-9 with k
// candidates; k = 0 takes the level's max_chain.
func ZlibParams(level, k int) Params {
	return core.ZlibParams(level, k)
}

// AnalyzeStream analyzes the raw deflate stream in r (size bytes) from bit
// 0 up to its final block; what follows, a gzip trailer or another member,
// is not read. It writes the plain text to plain and the side information
// to side, both in order, and returns the index and what it found.
//
// rapidgzip decodes the stream once, in parallel, handing over each block
// with its tokens and plain text; a chunk ends at the first block boundary
// ChunkSize or more past its start. Workers encode the chunks. At most
// 2×Workers chunks wait for or are in encoding, each holding its plain text
// and tokens (a run of literals is one), and up to 16×Workers finished ones
// wait in order holding only their side information; rapidgzip reads ahead
// 2×Workers chunks of its own. Peak RSS is about 20 MiB per worker at the
// default ChunkSize, VerifySample included, whatever the stream's size
// (BENCHMARKS.md's LARGE section), and grows with ChunkSize. One block
// larger than ChunkSize makes its chunk as large; MaxChunk bounds that.
func AnalyzeStream(ctx context.Context, r io.ReaderAt, size int64, plain, side io.Writer, o *Options) (*Result, error) {
	return core.AnalyzeStream(ctx, r, size, plain, side, o)
}

// RebuildStream writes the stream AnalyzeStream took apart, from its index,
// plain text and side information.
func RebuildStream(ctx context.Context, x *Index, plain, side io.Reader, w io.Writer, o *Options) error {
	return core.RebuildStream(ctx, x, plain, side, w, o)
}

// RebuildChunks writes the stream's bytes that chunks from to to-1 own:
// from chunk from's Byte up to chunk to's (or End). window is the plain
// text before chunk from (its last 32 KiB is used); plain and side start at
// chunk from's offsets. Workers rebuild chunks in parallel, at most
// 2×Workers in flight, each checked by its CRC: an error means some chunk's
// side information or plain text was not Analyze's, and what was written
// from that chunk on is garbage. If o.Params is set, every chunk must have
// been made with it.
func RebuildChunks(ctx context.Context, x *Index, from, to int, window []byte, plain, side io.Reader, w io.Writer, o *Options) error {
	return core.RebuildChunks(ctx, x, from, to, window, plain, side, w, o)
}

// NewPool returns a pool running at most n tasks at once; n <= 0 means
// GOMAXPROCS.
func NewPool(n int) *Pool {
	return core.NewPool(n)
}

// DefaultPool is the pool calls without Options.Pool share.
func DefaultPool() *Pool { return core.DefaultPool() }
