package rankflate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"time"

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
	// Verify rebuilds each chunk on its worker and compares it with the
	// stream's bytes.
	Verify bool
	// MaxSide, if positive, gives up with ErrTooCostly once the side
	// information passes this fraction of the stream's bytes consumed,
	// checked as chunks finish, from MaxSideAfter bytes on (0: 4 MiB).
	MaxSide      float64
	MaxSideAfter int64
	// MaxChunk, if positive, fails with ErrChunkTooLarge on a chunk of more
	// plain text than this: one block larger than ChunkSize makes one.
	MaxChunk int
	// Progress, if set, is called with the stream's bytes consumed, in
	// order, at most once a second, and once at the end.
	Progress func(consumed int64)
}

// ErrTooCostly is AnalyzeStream giving up: the side information passed
// Options.MaxSide.
var ErrTooCostly = errors.New("rankflate: side information too costly")

// ErrChunkTooLarge is a chunk past Options.MaxChunk.
var ErrChunkTooLarge = errors.New("rankflate: chunk too large")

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
	return v
}

// Result is what AnalyzeStream found.
type Result struct {
	Index  Index
	Params Params
	// Stored is the plain text in stored blocks.
	Stored int64
}

type anaJob struct {
	start, end int64 // bits; end < 0: up to the final block
	plain      int64 // the plain text rapidgzip gave the chunk
	window     []byte
	side       []byte
	stored     int64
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
	p, err := streamParams(r, size, &opt)
	if err != nil {
		return nil, err
	}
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
					j.err = analyzeJob(p, r, size, j, opt.Verify)
				} else {
					j.err = context.Cause(ctx)
				}
				j.window = nil
				<-work
				close(j.done)
			}
		})
	}

	res := &Result{Params: p}
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		x := &res.Index
		last := time.Now()
		failed := false
		for j := range order {
			<-j.done
			<-reorder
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
			}
			if err == nil && opt.MaxSide > 0 && x.End >= opt.MaxSideAfter && float64(x.Side) > opt.MaxSide*float64(x.End) {
				err = fmt.Errorf("%w: %d bytes for the first %d of the stream", ErrTooCostly, x.Side, x.End)
			}
			if err != nil {
				cancel(err)
				failed = true
				continue
			}
			if opt.Progress != nil && time.Since(last) >= time.Second {
				opt.Progress(x.End)
				last = time.Now()
			}
		}
	}()

	perr := splitStream(ctx, r, size, &opt, plain, func(j *anaJob) bool {
		for _, sem := range []chan struct{}{reorder, work} {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return false
			}
		}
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
	if opt.Progress != nil {
		opt.Progress(res.Index.End)
	}
	return res, nil
}

// reorderChunks×Workers finished chunks may wait for a slower one before
// them; each holds only its side information.
const reorderChunks = 16

func streamParams(r io.ReaderAt, size int64, o *Options) (Params, error) {
	if o.Params != nil {
		if !o.Params.valid() {
			return Params{}, fmt.Errorf("rankflate: invalid params %v", *o.Params)
		}
		return *o.Params, nil
	}
	return Detect(r, size, 0, -1, nil, o.MaxK)
}

// analyzeJob parses and encodes one chunk, and verifies it if asked.
func analyzeJob(p Params, r io.ReaderAt, size int64, j *anaJob, verify bool) error {
	pc, err := parseChunk(r, size, j.start, j.end, j.window, -1)
	if err != nil {
		return err
	}
	if pl := int64(len(pc.buf) - pc.window); pl != j.plain {
		return fmt.Errorf("rankflate: chunk at bit %d parses to %d bytes, rapidgzip gave %d", j.start, pl, j.plain)
	}
	for _, b := range pc.blocks {
		if b.typ == 0 {
			j.stored += int64(b.len)
		}
	}
	j.ownedEnd = pc.ownedEnd()
	if j.side, err = encodeChunk(p, r, pc, j.start, nil); err != nil {
		return err
	}
	if !verify {
		return nil
	}
	var got bytes.Buffer
	if _, err := rebuild(j.side, pc.buf[pc.window:], j.window, &got); err != nil {
		return fmt.Errorf("rankflate: verifying the chunk at bit %d: %w", j.start, err)
	}
	want := make([]byte, j.ownedEnd-j.start>>3)
	if len(want) > 0 {
		if _, err := r.ReadAt(want, j.start>>3); err != nil {
			return err
		}
	}
	if !bytes.Equal(got.Bytes(), want) {
		return fmt.Errorf("rankflate: the chunk at bit %d rebuilds different bytes", j.start)
	}
	return nil
}

// splitStream decodes the stream with rapidgzip, writing its plain text to
// plain, and hands emit each chunk: its bits, plain text size and window.
// emit returns false to stop.
func splitStream(ctx context.Context, r io.ReaderAt, size int64, o *Options, plain io.Writer, emit func(*anaJob) bool) error {
	type cp struct{ bit, u int64 }
	var pending []cp
	rr, err := gzip.NewRawReaderAt(r, size, gzip.WithWorkers(o.Workers), gzip.WithLiveCheckpointWindows(false),
		gzip.WithLiveCheckpoints(func(c gzip.Checkpoint) { pending = append(pending, cp{c.CompressedBit, c.Uncompressed}) }))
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
			if _, err := plain.Write(buf[:k]); err != nil {
				return err
			}
			tail = append(tail, buf[:k]...)
			read += int64(k)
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
			if !emit(&anaJob{start: cut.bit, end: c.bit, plain: c.u - cut.u, window: window, done: make(chan struct{})}) {
				return nil
			}
			window, cut = bytes.Clone(tail[max(0, c.u-windowSize)-tailStart:c.u-tailStart]), c
		}
		pending = pending[:0]
		// Keep the windows of boundaries still to be reported: rapidgzip
		// reports one at most a read late.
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
	emit(&anaJob{start: cut.bit, end: -1, plain: read - cut.u, window: window, done: make(chan struct{})})
	return nil
}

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
					j.err = rebuildJob(j, opt.Params)
				}
				close(j.done)
			}
		})
	}
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		failed := false
		for j := range order {
			<-j.done
			<-slots
			if failed {
				continue
			}
			if j.err == nil {
				_, j.err = w.Write(j.out.Bytes())
			}
			if j.err != nil {
				cancel(j.err)
				failed = true
			}
			j.out = bytes.Buffer{}
		}
	}()

	perr := func() error {
		win := bytes.Clone(window[int64(len(window))-need:])
		for k := from; k < to; k++ {
			pn, sn, end := x.span(k)
			j := &rebJob{k: k, window: win, want: end - x.Chunks[k].Byte, done: make(chan struct{})}
			j.plain, j.side = make([]byte, pn), make([]byte, sn)
			if _, err := io.ReadFull(plain, j.plain); err != nil {
				return fmt.Errorf("rankflate: plain text of chunk %d: %w", k, err)
			}
			if _, err := io.ReadFull(side, j.side); err != nil {
				return fmt.Errorf("rankflate: side information of chunk %d: %w", k, err)
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return nil
			}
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
