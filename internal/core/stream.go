package core

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

// Options tune AnalyzeStream and RebuildChunks; nil means the defaults.
type Options struct {
	// Workers analyze or rebuild chunks in parallel; 0 means GOMAXPROCS.
	// The output does not depend on it.
	Workers int
	// Pool runs the chunks, and Detect, of every call given it: at most
	// its limit at once, however many calls, each call at most Workers of
	// its own. nil means DefaultPool.
	Pool *Pool
	// ChunkSize: a chunk ends at the first block boundary at least this
	// much plain text after its start; 0 means 1 MiB. The cuts depend only
	// on the stream and ChunkSize.
	ChunkSize int
	// Priors, if Params is not set and Adapt is at most 1, are tried before
	// Detect, in order, on the stream's start (adaptBase of plain text in
	// Huffman blocks): parameters fitted on another stream likely from the
	// same encoder, such as another member of one archive, with the share
	// of its sample they cost there (Result.Share). The first costing at
	// most PriorSlack times that share (0: 1.2), plus a tenth of a percent,
	// is the stream's, and Detect is skipped: one encode of the start
	// against Detect's dozens. If the stream then costs over twice that
	// share, plus a percent, or passes MaxSide, Detect runs after all: when
	// it finds other parameters the analysis starts over with them, as if
	// there were no Priors. Past the first 16 MiB of the stream, whose side
	// information is held back for this, it cannot, and passing MaxSide is
	// ErrPriorTooCostly.
	Priors     []Prior
	PriorSlack float64
	// Fitted, if set, is called once Detect has fitted the stream's
	// parameters, before its chunks are analyzed, with the share of the
	// start they cost: for a caller to offer them as a Prior to streams
	// analyzed alongside. Not called for Params or a prior kept.
	Fitted func(Prior)
	// Params, if set, skip Detect; MaxK caps the K Detect fits (0: 4096),
	// keeping the level it found. Replaying a shorter search than the
	// encoder's trades side information for speed in analysis and rebuild
	// alike: see BENCHMARKS.md's MAXK section.
	Params *Params
	MaxK   int
	// Verify checks each chunk on its worker, for a few percent more CPU.
	// The blocks parsed are written back and must give the stream's bytes:
	// the parse holds every bit (headers, stored LEN and padding, the bits
	// shared with the chunks either side, the bits after the final block).
	// And each distance coded as a hop count is decoded back. That leaves
	// the decoder's agreement with the encoder, the rest of the model, to
	// their being one code path, to the tests and fuzzing, and to
	// VerifySample.
	Verify bool
	// VerifySample, if positive, also rebuilds chunk 0, the last chunk and
	// every VerifySample-th chunk from their side information, as
	// RebuildChunks would, and compares them with the stream's bytes: a
	// chunk passing it is proven to rebuild. 1 rebuilds every chunk, about
	// doubling analysis's CPU.
	VerifySample int
	// MaxSide, if positive, gives up with ErrTooCostly once the side
	// information passes this fraction of the stream's bytes consumed,
	// checked as chunks finish, from MaxSideAfter bytes on (0: 4 MiB).
	MaxSide      float64
	MaxSideAfter int64
	// MaxChunk, if positive, fails with ErrChunkTooLarge on a chunk of more
	// plain text than this: one block larger than ChunkSize makes one.
	MaxChunk int
	// Progress, if set, is kept up to date for the caller to poll.
	Progress *Progress

	fromPrior bool // set by analyzeStream
	// Adapt chooses parameters chunk by chunk. By default (0) a chunk
	// keeps the stream's unless they code it badly, at over 1% of its
	// bytes and over 4× what Detect's sample cost: then it is fitted afresh
	// on a sample of its own (ChunkSize/16, 16-64 KiB, of plain text in
	// Huffman blocks) and keeps whichever of the two encodings is smaller.
	// Chunks the stream's parameters suit cost nothing more. Adapt > 1
	// also tries Detect's best Adapt for the stream on each chunk's sample,
	// switching on a 10% gain, at about 10-25% more analysis. Adapt < 0
	// keeps the stream's parameters everywhere. Choices depend only on the
	// chunk, so the output does not depend on Workers. With Params, only
	// the refit can change a chunk's.
	Adapt int
	// Checkpoint, if set, is given each chunk AnalyzeStream encodes, in
	// order, once the chunks before it are, with the stream's parameters
	// (Result.Params): what a later run on the same stream, with the same
	// Options and those Params, can Resume with.
	Checkpoint func(p Params, k int, c Analyzed)
	// Resume, if set, is asked for chunk k, in order from 0 until it
	// answers false, as the split reaches it: a chunk a run on the same
	// stream with the same Options (Params its) analyzed before. One
	// spanning the same bits is taken as is rather than encoded again; its
	// plain text is still written. The final chunk is always encoded.
	Resume func(k int) (Analyzed, bool)
}

// Analyzed is a chunk's analysis, as Checkpoint gives it and Resume takes
// it back: the bits its blocks span, its side information, and whether it
// chose other parameters than the stream's.
type Analyzed struct {
	Start, End int64
	Side       []byte
	Adapted    bool
}

// ErrTooCostly is AnalyzeStream giving up: the side information passed
// Options.MaxSide.
var ErrTooCostly = errors.New("rankflate: side information too costly")

// ErrPriorTooCostly is an ErrTooCostly of one of Options.Priors, where
// Detect finds other parameters: the stream may do without Priors, both
// outputs written anew.
var ErrPriorTooCostly = fmt.Errorf("%w with a prior's parameters", ErrTooCostly)

// ErrChunkTooLarge is a chunk past Options.MaxChunk.
var ErrChunkTooLarge = errors.New("rankflate: chunk too large")

// ErrPlainMismatch is a chunk whose plain text, as AnalyzeStream wrote it,
// is not what its blocks give: a match its tokens contradict, or a stored
// block's bytes other than the stream's. (A literal's byte is the plain
// text's by construction; Verify checks its code.)
var ErrPlainMismatch = errors.New("rankflate: plain text disagrees with the blocks")

func (o *Options) get() Options {
	var v Options
	if o != nil {
		v = *o
	}
	if v.Workers <= 0 {
		v.Workers = runtime.GOMAXPROCS(0)
	}
	if v.ChunkSize <= 0 {
		v.ChunkSize = 1 << 20
	}
	if v.MaxK <= 0 {
		v.MaxK = 4096
	}
	if v.PriorSlack <= 0 {
		v.PriorSlack = 1.2
	}
	if v.MaxSideAfter <= 0 {
		v.MaxSideAfter = 4 << 20
	}
	if v.Progress == nil {
		v.Progress = new(Progress)
	}
	if v.Pool == nil {
		v.Pool = defaultPool
	}
	return v
}

// Result is what AnalyzeStream found.
type Result struct {
	Index  Index
	Params Params // the stream's, Detect's best or Options.Params
	// Stored is the plain text in stored blocks.
	Stored int64
	// Adapted counts the chunks that chose other parameters than Params.
	Adapted int
	// Share is the side information Params cost on the stream's start, as
	// a share of the bytes it came from: a Prior's for another stream.
	Share float64
	// FromPrior says Params came from Options.Priors, Detect skipped.
	FromPrior bool
}

// Prior is parameters fitted on another stream, and the share of its start
// they cost there (Result.Share).
type Prior struct {
	Params Params
	Share  float64
}

// priorFloor is the share a prior may cost past its own, whatever its own.
const priorFloor = 0.001

// A prior is judged on the stream's chunks from priorJudge bytes of it on:
// a passing dear stretch is not the encoder. TestPriorTrial is how much of
// the stream it is on trial for, the side information held in memory.
const priorJudge = 1 << 20

var TestPriorTrial int64 = 16 << 20

// fitted is what streamParams finds.
type fitted struct {
	ps    []Params
	share float64
}

// errRefit abandons a prior on trial for the parameters Detect fitted.
type errRefit struct{ fit fitted }

func (*errRefit) Error() string { return "rankflate: the prior does not suit the stream" }

// restartWriter passes on what is written, less the first skip bytes.
type restartWriter struct {
	w             io.Writer
	written, skip int64
}

func (w *restartWriter) Write(b []byte) (int, error) {
	k := int(min(w.skip, int64(len(b))))
	w.skip -= int64(k)
	if k == len(b) {
		return k, nil
	}
	n, err := w.w.Write(b[k:])
	w.written += int64(n)
	return k + n, err
}

type anaJob struct {
	k          int
	start, end int64 // bits: the first block's start, the last's end
	pc         *Parsed
	side       []byte
	stored     int64
	adapted    bool
	plain      int64
	ownedEnd   int64
	resumed    bool // taken from Options.Resume, not encoded
	err        error
	done       chan struct{}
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
	opt := o.get()
	opt.Progress.start(PhaseDetecting, size)
	pw := &restartWriter{w: plain}
	res, err := analyzeStream(ctx, r, size, pw, side, &opt, nil)
	if re := (*errRefit)(nil); errors.As(err, &re) {
		// No side information or checkpoint is out yet; plain text is.
		pw.skip = pw.written
		opt.Progress.restart()
		opt.Priors, opt.Resume = nil, nil
		res, err = analyzeStream(ctx, r, size, pw, side, &opt, &re.fit)
	}
	var end int64
	if err == nil {
		end = res.Index.End
	}
	opt.Progress.finish(err, end)
	return res, err
}

// analyzeStream is AnalyzeStream with parameters fit, or if nil those
// streamParams finds.
func analyzeStream(ctx context.Context, r io.ReaderAt, size int64, plain, side io.Writer, o *Options, fit *fitted) (*Result, error) {
	opt := *o
	pr := opt.Progress
	if fit == nil {
		fit = new(fitted)
		var err error
		if !opt.Pool.do(ctx, func() { *fit, opt.fromPrior, err = streamParams(r, size, &opt) }) {
			return nil, context.Cause(ctx)
		}
		if err != nil {
			return nil, err
		}
	}
	ps, base := fit.ps, fit.share
	p := ps[0]
	if o.Fitted != nil && o.Params == nil && !opt.fromPrior {
		o.Fitted(Prior{p, base})
	}
	pr.setPhase(PhaseAnalyzing)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// work bounds the chunks parsed or being parsed, which hold their plain
	// text and tokens; reorder bounds the finished ones waiting for the
	// slower before them, which hold only their side information. Freeing
	// work at the collector instead would let one slow chunk at the head
	// stall every worker.
	n := opt.Workers
	g := opt.Pool.group(n)
	order := make(chan *anaJob, reorderChunks*n)
	work := make(chan struct{}, 2*n)
	reorder := make(chan struct{}, reorderChunks*n)
	var wg sync.WaitGroup
	runJob := func(j *anaJob) {
		defer wg.Done()
		if ctx.Err() == nil {
			pr.busy.Add(1)
			j.err = analyzeJob(ps, base, r, size, j, &opt)
			pr.busy.Add(-1)
		} else {
			j.err = context.Cause(ctx)
		}
		j.pc.release()
		j.pc = nil
		<-work
		pr.inFlight.Add(-1)
		pr.waiting.Add(1)
		close(j.done)
	}

	res := &Result{Params: p, Share: base, FromPrior: opt.fromPrior}
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		x := &res.Index
		failed := false
		// commit gives out a chunk's analysis, x.End being end after it.
		commit := func(j *anaJob, end int64) error {
			if _, err := side.Write(j.side); err != nil {
				return err
			}
			if opt.Checkpoint != nil && !j.resumed {
				opt.Checkpoint(p, j.k, Analyzed{j.start, j.end, j.side, j.adapted})
			}
			pr.chunksDone.Add(1)
			pr.side.Add(int64(len(j.side)))
			pr.stored.Add(j.stored)
			if j.end >= 0 { // the last chunk's end is Done's only at finish
				pr.advance(end)
			}
			return nil
		}
		// unproven: Detect may still find better than the prior in use.
		unproven, trial := opt.fromPrior, opt.fromPrior
		var held []*anaJob
		release := func() (err error) {
			for _, h := range held {
				if err == nil {
					err = commit(h, h.ownedEnd)
				}
			}
			held, trial = nil, false
			return err
		}
		take := func(j *anaJob) error {
			if j.err != nil {
				return j.err
			}
			x.Chunks = append(x.Chunks, Chunk{Plain: x.Plain, Side: x.Side, Byte: j.start >> 3, LeadBits: uint8(j.start & 7)})
			x.Side += int64(len(j.side))
			x.Plain += j.plain
			x.End = j.ownedEnd
			res.Stored += j.stored
			res.Adapted += B2i(j.adapted)

			costly := opt.MaxSide > 0 && x.End >= opt.MaxSideAfter && float64(x.Side) > opt.MaxSide*float64(x.End)
			tooCostly := ErrTooCostly
			if unproven && (costly || trial && x.End >= priorJudge && float64(x.Side) > (2*base+0.01)*float64(x.End)) {
				var f fitted
				var err error
				o := opt
				o.Priors = nil
				if !opt.Pool.do(ctx, func() { f, _, err = streamParams(r, size, &o) }) {
					return context.Cause(ctx)
				}
				switch {
				case err != nil:
					return err
				case f.ps[0] == p:
					unproven = false
				case trial:
					return &errRefit{f}
				default:
					tooCostly = ErrPriorTooCostly
				}
			}
			if !costly && trial && unproven && x.End < TestPriorTrial {
				held = append(held, j)
				return nil
			}
			if err := release(); err != nil {
				return err
			}
			if costly {
				return fmt.Errorf("%w: %d bytes for the first %d of the stream", tooCostly, x.Side, x.End)
			}
			return commit(j, x.End)
		}
		for j := range order {
			<-j.done
			<-reorder
			pr.waiting.Add(-1)
			if failed {
				continue
			}
			if err := take(j); err != nil {
				cancel(err)
				failed = true
			}
		}
		if !failed && ctx.Err() == nil {
			if err := release(); err != nil {
				cancel(err)
			}
		}
	}()

	k := 0
	resuming := opt.Resume != nil
	perr := splitStream(ctx, r, size, &opt, plain, func(j *anaJob) bool {
		j.k, k = k, k+1
		if resuming {
			if c, ok := opt.Resume(j.k); ok && c.Start == j.start && c.End == j.end && !j.pc.final() {
				j.side, j.adapted, j.resumed = c.Side, c.Adapted, true
				j.plain, j.stored, j.ownedEnd = j.pc.counts()
				j.pc.release()
				j.pc = nil
				select {
				case reorder <- struct{}{}:
				case <-ctx.Done():
					return false
				}
				pr.waiting.Add(1)
				close(j.done)
				order <- j
				return true
			}
			resuming = false
		}
		for _, sem := range []chan struct{}{reorder, work} {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return false
			}
		}
		pr.inFlight.Add(1)
		order <- j
		wg.Add(1)
		if !g.submit(ctx, func() { runJob(j) }) {
			wg.Done()
			j.err = context.Cause(ctx)
			<-work
			pr.inFlight.Add(-1)
			close(j.done)
			return false
		}
		return true
	})
	close(order)
	wg.Wait()
	<-collected
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if perr != nil {
		return nil, perr
	}
	return res, nil
}

// reorderChunks×Workers finished chunks may wait for a slower one before
// them; each holds only its side information.
const reorderChunks = 16

// streamParams returns the stream's parameters, the best first (with
// Adapt > 1, Detect's best Adapt), the share of its sample's bytes the best
// cost, and whether they are one of o.Priors.
func streamParams(r io.ReaderAt, size int64, o *Options) (fitted, bool, error) {
	pc, err := ParseChunk(r, size, 0, -1, nil, DetectSample)
	if err != nil {
		return fitted{}, false, err
	}
	// The baseline is the start's: a sample spanning a change of encoder
	// would raise it past the chunks the change made costly.
	head := pc.Prefix(adaptBase)
	var ps []Params
	if o.Params != nil {
		if !o.Params.Valid() {
			return fitted{}, false, fmt.Errorf("rankflate: invalid params %v", *o.Params)
		}
		ps = []Params{*o.Params}
	} else if p, share, ok := tryPriors(head, o); ok {
		return fitted{[]Params{p}, share}, true, nil
	} else if ps, err = fitRanked(pc, o.MaxK, max(1, o.Adapt)); err != nil {
		return fitted{}, false, err
	}
	side, err := encode(ps[0], head, nil, true, false)
	if err != nil {
		return fitted{}, false, err
	}
	return fitted{ps, float64(len(side)) / float64(max(1, compressedBytes(head)))}, false, nil
}

// tryPriors returns the first of o.Priors that codes head within its
// slack, and the share it costs.
func tryPriors(head *Parsed, o *Options) (Params, float64, bool) {
	if o.Adapt > 1 {
		return Params{}, 0, false
	}
	n := float64(max(1, compressedBytes(head)))
	for _, pr := range o.Priors {
		if !pr.Params.Valid() {
			continue
		}
		side, err := encode(pr.Params, head, nil, true, false)
		if err != nil {
			continue
		}
		if share := float64(len(side)) / n; share <= pr.Share*o.PriorSlack+priorFloor {
			return pr.Params, share, true
		}
	}
	return Params{}, 0, false
}

// adaptBase is the plain text in Huffman blocks Adapt's baseline is coded
// on.
const adaptBase = 64 << 10

// compressedBytes approximates the stream bytes behind a parsed sample,
// which may end inside a block: the bits its tokens take at 8 per literal
// and 24 per match are a fair proxy where the true end is unknown.
func compressedBytes(pc *Parsed) int64 {
	if pc.endBit > 0 {
		return pc.ownedEnd()
	}
	var bits int64
	for _, b := range pc.Blocks {
		if b.Typ == 0 {
			bits += 8 * int64(b.Len)
			continue
		}
		for _, t := range b.Ctoks {
			if t&LitRun != 0 {
				bits += 8 * int64(t&^LitRun)
			} else {
				bits += 24
			}
		}
	}
	return bits / 8
}

// analyzeJob parses and encodes one chunk, choosing its parameters as
// Options.Adapt says, and verifies it if asked.
func analyzeJob(ps []Params, base float64, r io.ReaderAt, size int64, j *anaJob, o *Options) error {
	pc := j.pc
	// Up to the byte holding the end bit, and a word to spare.
	b := make([]byte, min(size, j.end>>3+8)-j.start>>3)
	if _, err := r.ReadAt(b, j.start>>3); err != nil && (err != io.EOF || len(b) == 0) {
		return err
	}
	src := &srcAt{r: r, b: b, off: j.start >> 3}
	if last := pc.Blocks[len(pc.Blocks)-1]; last.Final {
		if pc.tbits = uint8(-j.end & 7); pc.tbits > 0 {
			pc.trailing = b[j.end>>3-src.off] >> (j.end & 7)
		}
	}
	TestParseHook(j.k, pc)
	if err := checkStored(pc, src, j.start); err != nil {
		return err
	}
	j.plain, j.stored, j.ownedEnd = pc.counts()
	var err error
	if j.side, j.adapted, err = encodeAdapted(ps, base, src, pc, j.start, o); err != nil {
		return err
	}
	full := o.VerifySample > 0 && (j.k%o.VerifySample == 0 || pc.Blocks[len(pc.Blocks)-1].Final)
	if !o.Verify && !full {
		return nil
	}
	want := b[:j.ownedEnd-src.off]
	if o.Verify {
		got, err := EmitParsed(pc, b[0]&(1<<(j.start&7)-1), uint8(j.start&7), len(want))
		if err == nil && !bytes.Equal(got, want) {
			err = errors.New("the blocks parsed write back other bytes")
		}
		if err != nil {
			return fmt.Errorf("%w: the chunk at bit %d: %w", ErrVerify, j.start, err)
		}
	}
	if !full {
		return nil
	}
	var got bytes.Buffer
	if _, err := rebuild(j.side, pc.Buf[pc.Window:], pc.Buf[:pc.Window], &got); err != nil {
		return fmt.Errorf("%w: rebuilding the chunk at bit %d: %w", ErrVerify, j.start, err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		return fmt.Errorf("%w: the chunk at bit %d rebuilds different bytes", ErrVerify, j.start)
	}
	return nil
}

// checkStored requires the chunk's stored blocks' plain text to be the
// stream's bytes; the encoder checks the Huffman blocks' tokens against it.
func checkStored(pc *Parsed, src *srcAt, start int64) error {
	pos, bit := pc.Window, start
	for _, b := range pc.Blocks {
		if b.Typ != 0 {
			pos += b.PlainLen()
			bit = b.end
			continue
		}
		data := (bit+3+int64(b.padBits))>>3 + 4
		n := int64(b.Len)
		if data < src.off || data+n > src.off+int64(len(src.b)) ||
			!bytes.Equal(src.b[data-src.off:data-src.off+n], pc.Buf[pos:pos+int(n)]) {
			return fmt.Errorf("%w: the stored block at bit %d", ErrPlainMismatch, bit)
		}
		pos += int(n)
		bit = b.end
	}
	return nil
}

// srcAt serves a chunk's source bytes from memory, read once, and the rest
// from r.
type srcAt struct {
	r   io.ReaderAt
	b   []byte
	off int64
}

func (s *srcAt) ReadAt(p []byte, off int64) (int, error) {
	if off < s.off || off >= s.off+int64(len(s.b)) {
		return s.r.ReadAt(p, off)
	}
	n := copy(p, s.b[off-s.off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// adaptRefit: a chunk whose side information, less adaptFixed, passes
// this share of its bytes, and adaptOver times the stream sample's share,
// is fitted afresh. adaptFixed is what a chunk costs whatever its contents
// (header, coder flush), which the sample's share leaves out.
const (
	adaptRefit = 0.01
	adaptOver  = 4
	adaptFixed = 32
)

// encodeAdapted encodes a chunk as Options.Adapt says: see there. base is
// the side information's share Detect's sample cost.
func encodeAdapted(ps []Params, base float64, r io.ReaderAt, pc *Parsed, start int64, o *Options) (side []byte, adapted bool, err error) {
	sample := min(max(o.ChunkSize/16, 16<<10), 64<<10)
	p := ps[0]
	if o.Adapt > 1 && len(ps) > 1 {
		view := pc.Prefix(sample)
		scores := make([]int, len(ps))
		for i, q := range ps {
			b, err := encode(q, view, nil, true, false)
			if err != nil {
				return nil, false, err
			}
			scores[i] = len(b)
		}
		best := 0
		for i := range ps {
			if scores[i] < scores[best] {
				best = i
			}
		}
		if float64(scores[best]) < 0.9*float64(scores[0]) {
			p = ps[best]
		}
	}
	if side, err = EncodeChunk(p, r, pc, start, nil, o.Verify); err != nil {
		return nil, false, err
	}
	owned := float64(max(1, pc.ownedEnd()-start>>3))
	if o.Adapt < 0 || float64(len(side)-adaptFixed) <= max(adaptRefit, adaptOver*base)*owned {
		return side, p != ps[0], nil
	}
	fresh, err := halve(pc.Prefix(sample), o.MaxK, 1, sample)
	if err != nil || fresh[0] == p {
		return side, p != ps[0], err
	}
	alt, err := EncodeChunk(fresh[0], r, pc, start, nil, o.Verify)
	if err != nil || len(alt) >= len(side) {
		return side, p != ps[0], err
	}
	return alt, true, nil
}

// splitStream decodes the stream with rapidgzip, which hands over each
// block, tokens and all, with its plain text, in order. It writes the plain
// text to plain and hands emit each chunk: its blocks, plain text and window.
// emit returns false to stop.
func splitStream(ctx context.Context, r io.ReaderAt, size int64, o *Options, plain io.Writer, emit func(*anaJob) bool) error {
	pr := o.Progress
	// Sized to the stream: a small one should not pay for a large one's.
	est := int(min(int64(o.ChunkSize), 4*size+4096))
	pw := bufio.NewWriterSize(plain, min(1<<20, est))
	var read int64
	var j *anaJob
	stopped := errors.New("stopped")
	rr, err := gzip.NewRawReaderAt(r, size, gzip.WithWorkers(o.Workers), gzip.WithLiveBlocks(func(b *gzip.Block, pl []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		TestDecodeHook(pl, read)
		if _, err := pw.Write(pl); err != nil {
			return err
		}
		read += int64(len(pl))
		pr.raise(&pr.decodedPlain, read)
		pr.raise(&pr.decodedCompressed, b.EndBit>>3)
		if j == nil {
			j = &anaJob{start: b.StartBit, pc: newParsed(nil, est), done: make(chan struct{})}
		} else if b.StartBit != j.end {
			return fmt.Errorf("rankflate: block at bit %d after one ending at %d", b.StartBit, j.end)
		}
		pc := j.pc
		pc.add(b, pl)
		j.end, pc.endBit = b.EndBit, b.EndBit
		n := len(pc.Buf) - pc.Window
		if o.MaxChunk > 0 && n > o.MaxChunk {
			return fmt.Errorf("%w: %d bytes of plain text at bit %d", ErrChunkTooLarge, n, j.start)
		}
		if n < o.ChunkSize && !b.Final {
			return nil
		}
		var next *anaJob
		if !b.Final {
			w := pc.Buf[len(pc.Buf)-min(len(pc.Buf), WindowSize):]
			next = &anaJob{start: b.EndBit, end: b.EndBit, done: make(chan struct{}),
				pc: newParsed(w, o.ChunkSize)}
		}
		if !emit(j) {
			return stopped
		}
		j = next
		return nil
	}))
	if err != nil {
		return err
	}
	defer rr.Close()
	for {
		if _, err := rr.ReadBuffer(); err == io.EOF {
			break
		} else if err == stopped || errors.Is(err, stopped) {
			return nil
		} else if err != nil {
			return err
		}
	}
	if j != nil {
		return fmt.Errorf("rankflate: the stream ended without a final block")
	}
	return pw.Flush()
}

// testParseHook lets tests corrupt chunk k's parse.
var TestParseHook = func(k int, pc *Parsed) {}

// ErrVerify is a chunk failing Options.Verify or VerifySample.
var ErrVerify = errors.New("rankflate: verify failed")

// testDecodeHook lets tests corrupt a block's plain text, at plain text
// offset off.
var TestDecodeHook = func(b []byte, off int64) {}

type rebJob struct {
	k             int
	plain, window []byte
	side          []byte
	want          int64
	out           bytes.Buffer
	err           error
	done          chan struct{}
}

// RebuildStream writes the stream AnalyzeStream took apart, from its index,
// plain text and side information.
func RebuildStream(ctx context.Context, x *Index, plain, side io.Reader, w io.Writer, o *Options) error {
	return RebuildChunks(ctx, x, 0, len(x.Chunks), nil, plain, side, w, o)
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
	opt := o.get()
	if from < 0 || to > len(x.Chunks) || from >= to {
		return fmt.Errorf("rankflate: chunks %d-%d of %d", from, to, len(x.Chunks))
	}
	need := min(x.Chunks[from].Plain, WindowSize)
	if int64(len(window)) < need {
		return fmt.Errorf("rankflate: window of %d bytes, chunk %d needs %d", len(window), from, need)
	}
	_, _, end := x.span(to - 1)
	total := end - x.Chunks[from].Byte
	opt.Progress.start(PhaseRebuilding, total)
	err := rebuildChunks(ctx, x, from, to, window[int64(len(window))-need:], plain, side, w, &opt)
	opt.Progress.finish(err, total)
	return err
}

func rebuildChunks(ctx context.Context, x *Index, from, to int, window []byte, plain, side io.Reader, w io.Writer, o *Options) error {
	opt, pr := *o, o.Progress
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	n := opt.Workers
	g := opt.Pool.group(n)
	order := make(chan *rebJob, 2*n)
	slots := make(chan struct{}, 2*n)
	var wg sync.WaitGroup
	runJob := func(j *rebJob) {
		defer wg.Done()
		if ctx.Err() != nil {
			j.err = context.Cause(ctx)
		} else {
			pr.busy.Add(1)
			j.err = rebuildJob(j, opt.Params)
			pr.busy.Add(-1)
		}
		pr.inFlight.Add(-1)
		pr.waiting.Add(1)
		close(j.done)
	}
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		failed := false
		var written int64
		for j := range order {
			<-j.done
			<-slots
			pr.waiting.Add(-1)
			if failed {
				continue
			}
			if j.err == nil {
				_, j.err = w.Write(j.out.Bytes())
			}
			if j.err != nil {
				cancel(j.err)
				failed = true
				continue
			}
			written += int64(j.out.Len())
			pr.chunksDone.Add(1)
			pr.advance(written)
			j.out = bytes.Buffer{}
		}
	}()

	perr := func() error {
		win := bytes.Clone(window)
		for k := from; k < to; k++ {
			pn, sn, end := x.span(k)
			j := &rebJob{k: k, window: win, want: end - x.Chunks[k].Byte, done: make(chan struct{})}
			j.plain, j.side = make([]byte, pn), make([]byte, sn)
			if _, err := io.ReadFull(plain, j.plain); err != nil {
				return fmt.Errorf("rankflate: plain text of chunk %d: %w", k, err)
			}
			pr.plainRead.Add(pn)
			if _, err := io.ReadFull(side, j.side); err != nil {
				return fmt.Errorf("rankflate: side information of chunk %d: %w", k, err)
			}
			pr.sideRead.Add(sn)
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return nil
			}
			pr.inFlight.Add(1)
			order <- j
			wg.Add(1)
			if !g.submit(ctx, func() { runJob(j) }) {
				wg.Done()
				j.err = context.Cause(ctx)
				pr.inFlight.Add(-1)
				close(j.done)
				return nil
			}
			next := append(bytes.Clone(win), j.plain...)
			win = next[len(next)-min(len(next), WindowSize):]
		}
		return nil
	}()
	close(order)
	wg.Wait()
	<-collected
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return perr
}

func rebuildJob(j *rebJob, want *Params) error {
	p, err := rebuild(j.side, j.plain, j.window, &j.out)
	if err != nil {
		return fmt.Errorf("rankflate: chunk %d: %w", j.k, err)
	}
	if want != nil && p != *want {
		return fmt.Errorf("rankflate: chunk %d made with %v, not %v", j.k, p, *want)
	}
	if int64(j.out.Len()) != j.want {
		return fmt.Errorf("rankflate: chunk %d rebuilt %d bytes, the index says %d", j.k, j.out.Len(), j.want)
	}
	return nil
}
