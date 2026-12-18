package rankflate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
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
	// ChunkSize: a chunk ends at the first block boundary at least this
	// much plain text after its start; 0 means 1 MiB. The cuts depend only
	// on the stream and ChunkSize.
	ChunkSize int
	// Params, if set, skip Detect; MaxK bounds Detect's K (0: 4096).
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
}

// ErrTooCostly is AnalyzeStream giving up: the side information passed
// Options.MaxSide.
var ErrTooCostly = errors.New("rankflate: side information too costly")

// ErrChunkTooLarge is a chunk past Options.MaxChunk.
var ErrChunkTooLarge = errors.New("rankflate: chunk too large")

// ErrPlainMismatch is a chunk whose plain text, as AnalyzeStream wrote it
// from rapidgzip's decode, differs from what its own parse of the chunk
// gives.
var ErrPlainMismatch = errors.New("rankflate: decoders disagree on the plain text")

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
	if v.MaxSideAfter <= 0 {
		v.MaxSideAfter = 4 << 20
	}
	if v.Progress == nil {
		v.Progress = new(Progress)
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
}

type anaJob struct {
	k          int
	start, end int64  // bits; end < 0: up to the final block
	plain      int64  // the plain text rapidgzip gave the chunk
	plainCRC   uint32 // its CRC-32C
	window     []byte
	side       []byte
	stored     int64
	adapted    bool
	ownedEnd   int64
	err        error
	done       chan struct{}
}

// AnalyzeStream analyzes the raw deflate stream in r (size bytes) from bit
// 0 up to its final block; what follows, a gzip trailer or another member,
// is not read. It writes the plain text to plain and the side information
// to side, both in order, and returns the index and what it found.
//
// rapidgzip decodes the plain text in parallel and reports every block
// boundary; a chunk ends at the first boundary ChunkSize or more past its
// start. Workers parse and encode the chunks. At most 2×Workers chunks are
// being parsed or encoded, each costing about 6× its plain text (plain
// text, tokens, side information), and up to 16×Workers finished ones wait
// in order holding only their side information, so memory is about
// 12×Workers×ChunkSize plus rapidgzip's read-ahead, whatever the stream's
// size. One block larger than ChunkSize
// makes its chunk as large; MaxChunk bounds that.
func AnalyzeStream(ctx context.Context, r io.ReaderAt, size int64, plain, side io.Writer, o *Options) (*Result, error) {
	opt := o.get()
	opt.Progress.start(PhaseDetecting, size)
	res, err := analyzeStream(ctx, r, size, plain, side, &opt)
	var end int64
	if err == nil {
		end = res.Index.End
	}
	opt.Progress.finish(err, end)
	return res, err
}

func analyzeStream(ctx context.Context, r io.ReaderAt, size int64, plain, side io.Writer, o *Options) (*Result, error) {
	opt := *o
	pr := opt.Progress
	ps, base, err := streamParams(r, size, &opt)
	if err != nil {
		return nil, err
	}
	pr.setPhase(PhaseAnalyzing)
	p := ps[0]
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// work bounds the chunks parsed or being parsed, which hold their plain
	// text and tokens; reorder bounds the finished ones waiting for the
	// slower before them, which hold only their side information. Freeing
	// work at the collector instead would let one slow chunk at the head
	// stall every worker.
	n := opt.Workers
	jobs := make(chan *anaJob, n)
	order := make(chan *anaJob, reorderChunks*n)
	work := make(chan struct{}, 2*n)
	reorder := make(chan struct{}, reorderChunks*n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			for j := range jobs {
				if ctx.Err() == nil {
					pr.busy.Add(1)
					j.err = analyzeJob(ps, base, r, size, j, &opt)
					pr.busy.Add(-1)
				} else {
					j.err = context.Cause(ctx)
				}
				j.window = nil
				<-work
				pr.inFlight.Add(-1)
				pr.waiting.Add(1)
				close(j.done)
			}
		})
	}

	res := &Result{Params: p}
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		x := &res.Index
		failed := false
		for j := range order {
			<-j.done
			<-reorder
			pr.waiting.Add(-1)
			if failed {
				continue
			}
			err := j.err
			if err == nil {
				x.Chunks = append(x.Chunks, Chunk{Plain: x.Plain, Side: x.Side, Byte: j.start >> 3, LeadBits: uint8(j.start & 7)})
				_, err = side.Write(j.side)
				x.Side += int64(len(j.side))
				x.Plain += j.plain
				x.End = j.ownedEnd
				res.Stored += j.stored
				res.Adapted += b2i(j.adapted)
			}
			if err == nil && opt.MaxSide > 0 && x.End >= opt.MaxSideAfter && float64(x.Side) > opt.MaxSide*float64(x.End) {
				err = fmt.Errorf("%w: %d bytes for the first %d of the stream", ErrTooCostly, x.Side, x.End)
			}
			if err != nil {
				cancel(err)
				failed = true
				continue
			}
			pr.chunksDone.Add(1)
			pr.side.Add(int64(len(j.side)))
			pr.stored.Add(j.stored)
			if j.end >= 0 { // the last chunk's end is Done's only at finish
				pr.advance(x.End)
			}
		}
	}()

	k := 0
	perr := splitStream(ctx, r, size, &opt, plain, func(j *anaJob) bool {
		j.k, k = k, k+1
		for _, sem := range []chan struct{}{reorder, work} {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return false
			}
		}
		pr.inFlight.Add(1)
		order <- j
		jobs <- j
		return true
	})
	close(jobs)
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
// Adapt > 1, Detect's best Adapt), and the share of its sample's bytes the
// best cost.
func streamParams(r io.ReaderAt, size int64, o *Options) ([]Params, float64, error) {
	pc, err := parseChunk(r, size, 0, -1, nil, detectSample)
	if err != nil {
		return nil, 0, err
	}
	var ps []Params
	if o.Params != nil {
		if !o.Params.valid() {
			return nil, 0, fmt.Errorf("rankflate: invalid params %v", *o.Params)
		}
		ps = []Params{*o.Params}
	} else if ps, err = fitRanked(pc, o.MaxK, max(1, o.Adapt)); err != nil {
		return nil, 0, err
	}
	// The baseline is the start's: a sample spanning a change of encoder
	// would raise it past the chunks the change made costly.
	head := pc.prefix(adaptBase)
	side, err := encode(ps[0], head, nil, true, false)
	if err != nil {
		return nil, 0, err
	}
	return ps, float64(len(side)) / float64(max(1, compressedBytes(head))), nil
}

// adaptBase is the plain text in Huffman blocks Adapt's baseline is coded
// on.
const adaptBase = 64 << 10

// compressedBytes approximates the stream bytes behind a parsed sample,
// which may end inside a block: the bits its tokens take at 8 per literal
// and 24 per match are a fair proxy where the true end is unknown.
func compressedBytes(pc *parsed) int64 {
	if pc.endBit > 0 {
		return pc.ownedEnd()
	}
	var bits int64
	for _, b := range pc.blocks {
		if b.typ == 0 {
			bits += 8 * int64(b.len)
			continue
		}
		for _, t := range b.tokens {
			if t.IsMatch() {
				bits += 24
			} else {
				bits += 8
			}
		}
	}
	return bits / 8
}

// analyzeJob parses and encodes one chunk, choosing its parameters as
// Options.Adapt says, and verifies it if asked.
func analyzeJob(ps []Params, base float64, r io.ReaderAt, size int64, j *anaJob, o *Options) error {
	src := io.ReaderAt(r)
	if j.end >= 0 {
		// Up to the byte holding the end bit, and a word for the bit
		// reader's refill.
		b := make([]byte, min(size, j.end>>3+8)-j.start>>3)
		if _, err := r.ReadAt(b, j.start>>3); err != nil {
			return err
		}
		src = &srcAt{r: r, b: b, off: j.start >> 3}
	}
	pc, err := parseChunk(src, size, j.start, j.end, j.window, -1)
	if err != nil {
		return err
	}
	testParseHook(j.k, pc)
	// The plain text stored is rapidgzip's; the side information is coded
	// against this parse's. They must agree byte for byte.
	if pl := pc.buf[pc.window:]; int64(len(pl)) != j.plain || crc32.Checksum(pl, castagnoli) != j.plainCRC {
		return fmt.Errorf("%w: the chunk at bit %d parses to %d bytes, rapidgzip gave %d, or other ones",
			ErrPlainMismatch, j.start, len(pl), j.plain)
	}
	for _, b := range pc.blocks {
		if b.typ == 0 {
			j.stored += int64(b.len)
		}
	}
	j.ownedEnd = pc.ownedEnd()
	if j.side, j.adapted, err = encodeAdapted(ps, base, src, pc, j.start, o); err != nil {
		return err
	}
	full := o.VerifySample > 0 && (j.k%o.VerifySample == 0 || j.end < 0)
	if !o.Verify && !full {
		return nil
	}
	var want []byte
	if s, ok := src.(*srcAt); ok {
		want = s.b[:j.ownedEnd-s.off]
	} else {
		want = make([]byte, j.ownedEnd-j.start>>3)
		if _, err := src.ReadAt(want, j.start>>3); len(want) > 0 && err != nil {
			return err
		}
	}
	if o.Verify {
		var lead [1]byte
		if _, err := src.ReadAt(lead[:], j.start>>3); err != nil {
			return err
		}
		got, err := emitParsed(pc, lead[0]&(1<<(j.start&7)-1), uint8(j.start&7), len(want))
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
	if _, err := rebuild(j.side, pc.buf[pc.window:], j.window, &got); err != nil {
		return fmt.Errorf("%w: rebuilding the chunk at bit %d: %w", ErrVerify, j.start, err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		return fmt.Errorf("%w: the chunk at bit %d rebuilds different bytes", ErrVerify, j.start)
	}
	return nil
}

// srcAt serves a chunk's source bytes from memory, read once, and the rest
// from r. A read running past them is cut short: rapidgzip's bit reader
// takes what it gets.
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

// adaptRefit: a chunk whose side information passes this share of its
// bytes, and adaptOver times the stream sample's share, is fitted afresh.
const (
	adaptRefit = 0.01
	adaptOver  = 4
)

// encodeAdapted encodes a chunk as Options.Adapt says: see there. base is
// the side information's share Detect's sample cost.
func encodeAdapted(ps []Params, base float64, r io.ReaderAt, pc *parsed, start int64, o *Options) (side []byte, adapted bool, err error) {
	sample := min(max(o.ChunkSize/16, 16<<10), 64<<10)
	p := ps[0]
	if o.Adapt > 1 && len(ps) > 1 {
		view := pc.prefix(sample)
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
	if side, err = encodeChunk(p, r, pc, start, nil, o.Verify); err != nil {
		return nil, false, err
	}
	owned := float64(max(1, pc.ownedEnd()-start>>3))
	if o.Adapt < 0 || float64(len(side)) <= max(adaptRefit, adaptOver*base)*owned {
		return side, p != ps[0], nil
	}
	fresh, err := halve(pc.prefix(sample), o.MaxK, 1, sample)
	if err != nil || fresh[0] == p {
		return side, p != ps[0], err
	}
	alt, err := encodeChunk(fresh[0], r, pc, start, nil, o.Verify)
	if err != nil || len(alt) >= len(side) {
		return side, p != ps[0], err
	}
	return alt, true, nil
}

// splitStream decodes the stream with rapidgzip, writing its plain text to
// plain, and hands emit each chunk: its bits, plain text size and window.
// emit returns false to stop.
func splitStream(ctx context.Context, r io.ReaderAt, size int64, o *Options, plain io.Writer, emit func(*anaJob) bool) error {
	type cp struct{ bit, u int64 }
	var pending []cp
	pr := o.Progress
	rr, err := gzip.NewRawReaderAt(r, size, gzip.WithWorkers(o.Workers), gzip.WithLiveCheckpointWindows(false),
		gzip.WithLiveCheckpoints(func(c gzip.Checkpoint) {
			pending = append(pending, cp{c.CompressedBit, c.Uncompressed})
			pr.raise(&pr.decodedCompressed, c.CompressedBit>>3)
		}))
	if err != nil {
		return err
	}
	defer rr.Close()

	const readSize = 1 << 20
	buf := make([]byte, readSize)
	var tail []byte // the plain text from tailStart up to read
	var tailStart, read int64
	var cut cp
	var window []byte
	// crc covers the plain text from cut.u to crcPos.
	var crc uint32
	var crcPos int64
	crcTo := func(to int64) error {
		if to < crcPos || crcPos < tailStart {
			return fmt.Errorf("rankflate: block boundary at %d of plain text behind %d", to, crcPos)
		}
		crc = crc32.Update(crc, castagnoli, tail[crcPos-tailStart:to-tailStart])
		crcPos = to
		return nil
	}
	tooLarge := func(n int64) error {
		if o.MaxChunk > 0 && n > int64(o.MaxChunk) {
			return fmt.Errorf("%w: %d bytes of plain text at bit %d", ErrChunkTooLarge, n, cut.bit)
		}
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		k, rerr := rr.Read(buf)
		if k > 0 {
			testDecodeHook(buf[:k], read)
			if _, err := plain.Write(buf[:k]); err != nil {
				return err
			}
			tail = append(tail, buf[:k]...)
			read += int64(k)
			pr.decodedPlain.Store(read)
		}
		for _, c := range pending {
			if c.bit == cut.bit || c.u-cut.u < int64(o.ChunkSize) {
				continue
			}
			if err := tooLarge(c.u - cut.u); err != nil {
				return err
			}
			if max(0, c.u-windowSize) < tailStart || c.u > read {
				return fmt.Errorf("rankflate: block boundary at %d of plain text outside %d-%d", c.u, tailStart, read)
			}
			if err := crcTo(c.u); err != nil {
				return err
			}
			if !emit(&anaJob{start: cut.bit, end: c.bit, plain: c.u - cut.u, plainCRC: crc, window: window, done: make(chan struct{})}) {
				return nil
			}
			window, cut, crc = bytes.Clone(tail[max(0, c.u-windowSize)-tailStart:c.u-tailStart]), c, 0
		}
		pending = pending[:0]
		// Keep the windows of boundaries still to be reported, and the text
		// not yet in crc: rapidgzip reports a boundary at most a read late.
		if to := read - 2*readSize; to > crcPos {
			if err := crcTo(to); err != nil {
				return err
			}
		}
		if keep := windowSize + 2*readSize; len(tail) > 2*keep {
			drop := len(tail) - keep
			tail = append(tail[:0], tail[drop:]...)
			tailStart += int64(drop)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if err := tooLarge(read - cut.u); err != nil {
		return err
	}
	if err := crcTo(read); err != nil {
		return err
	}
	emit(&anaJob{start: cut.bit, end: -1, plain: read - cut.u, plainCRC: crc, window: window, done: make(chan struct{})})
	return nil
}

// testParseHook lets tests corrupt chunk k's parse.
var testParseHook = func(k int, pc *parsed) {}

// ErrVerify is a chunk failing Options.Verify or VerifySample.
var ErrVerify = errors.New("rankflate: verify failed")

// testDecodeHook lets tests corrupt rapidgzip's output, at plain text
// offset off.
var testDecodeHook = func(b []byte, off int64) {}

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
	need := min(x.Chunks[from].Plain, windowSize)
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
	jobs := make(chan *rebJob, n)
	order := make(chan *rebJob, 2*n)
	slots := make(chan struct{}, 2*n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			for j := range jobs {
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
		})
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
			jobs <- j
			next := append(bytes.Clone(win), j.plain...)
			win = next[len(next)-min(len(next), windowSize):]
		}
		return nil
	}()
	close(jobs)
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
