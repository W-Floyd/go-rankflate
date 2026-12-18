package rankflate

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"runtime"
	"sync"

	gzip "github.com/W-Floyd/go-rapidgzip"
)

// Options tune AnalyzeStream and RebuildStream; nil means the defaults.
type Options struct {
	// Workers analyze or rebuild chunks in parallel; 0 means GOMAXPROCS.
	Workers int
	// ChunkSize is the plain text per chunk, cut at the next block
	// boundary; 0 means 1 MiB. Each chunk costs its window's hashing and a
	// few bytes of side information.
	ChunkSize int
	// Params, if set, skip Detect; MaxK bounds Detect's K (0: 4096).
	Params *Params
	MaxK   int
}

func (o *Options) workers() int {
	if o != nil && o.Workers > 0 {
		return o.Workers
	}
	return runtime.GOMAXPROCS(0)
}

func (o *Options) chunkSize() int {
	if o != nil && o.ChunkSize > 0 {
		return o.ChunkSize
	}
	return 1 << 20
}

// StreamVersion is the first byte of AnalyzeStream's side information.
const StreamVersion = 1

// Stream side information layout:
//
//	byte    StreamVersion
//	uvarint chunks
//	per chunk: uvarint plain length, uvarint side length
//	the chunks' side information (Analyze's), in order

type streamJob struct {
	pc         *parsed
	start, end int64
	plainLen   int
	side       []byte
	err        error
	done       chan struct{}
}

// AnalyzeStream analyzes the whole raw deflate stream in r (size bytes):
// from bit 0 to its final block and the bits after it up to the byte
// boundary. It writes the plain text to plain, in order, and returns the
// side information. One goroutine parses ahead, cutting chunks at block
// boundaries; o.Workers goroutines analyze them.
func AnalyzeStream(r io.ReaderAt, size int64, plain io.Writer, o *Options) ([]byte, error) {
	p, err := streamParams(r, size, o)
	if err != nil {
		return nil, err
	}
	n := o.workers()
	jobs := make(chan *streamJob, n)
	order := make(chan *streamJob, 2*n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			for j := range jobs {
				j.side, j.err = encodeChunk(p, r, j.pc, j.start)
				j.pc = nil
				close(j.done)
			}
		})
	}
	type result struct {
		out []byte
		err error
	}
	collected := make(chan result, 1)
	go func() {
		var table, sides []byte
		count := 0
		var first error
		for j := range order {
			<-j.done
			if j.err != nil && first == nil {
				first = j.err
			}
			table = binary.AppendUvarint(table, uint64(j.plainLen))
			table = binary.AppendUvarint(table, uint64(len(j.side)))
			sides = append(sides, j.side...)
			count++
		}
		out := binary.AppendUvarint([]byte{StreamVersion}, uint64(count))
		out = append(append(out, table...), sides...)
		collected <- result{out, first}
	}()

	perr := splitStream(r, size, o.chunkSize(), plain, func(j *streamJob) {
		order <- j
		jobs <- j
	})
	close(jobs)
	close(order)
	wg.Wait()
	res := <-collected
	if perr != nil {
		return nil, perr
	}
	if res.err != nil {
		return nil, res.err
	}
	return res.out, nil
}

func streamParams(r io.ReaderAt, size int64, o *Options) (Params, error) {
	if o != nil && o.Params != nil {
		if !o.Params.valid() {
			return Params{}, fmt.Errorf("rankflate: invalid params %v", *o.Params)
		}
		return *o.Params, nil
	}
	maxK := 4096
	if o != nil && o.MaxK > 0 {
		maxK = o.MaxK
	}
	return Detect(r, size, 0, -1, nil, maxK)
}

// splitStream parses the stream, writing its plain text to plain and handing
// each chunk of at least limit bytes of plain text, parsed, to emit.
func splitStream(r io.ReaderAt, size int64, limit int, plain io.Writer, emit func(*streamJob)) error {
	var cur *streamJob
	var hist []byte // the 32 KiB of plain text before cur
	end, tr, tbits, err := gzip.ParseBlocks(r, size, 0, nil, func(b *gzip.Block, pl []byte) error {
		if cur == nil {
			pc := &parsed{window: len(hist)}
			pc.buf = append(make([]byte, 0, len(hist)+limit+len(pl)), hist...)
			cur = &streamJob{pc: pc, start: b.StartBit, done: make(chan struct{})}
		}
		pc := cur.pc
		pc.blocks = append(pc.blocks, blockOf(b))
		pc.buf = append(pc.buf, pl...)
		if _, err := plain.Write(pl); err != nil {
			return err
		}
		if b.Final || len(pc.buf)-pc.window < limit {
			return nil
		}
		hist = append(hist[:0], pc.buf[max(0, len(pc.buf)-windowSize):]...)
		pc.endBit, cur.end, cur.plainLen = b.EndBit, b.EndBit, len(pc.buf)-pc.window
		emit(cur)
		cur = nil
		return nil
	})
	if err != nil {
		return err
	}
	if cur == nil {
		return fmt.Errorf("rankflate: stream ends at a chunk boundary")
	}
	pc := cur.pc
	pc.trailing, pc.tbits, pc.endBit = tr, tbits, end
	cur.end, cur.plainLen = end, len(pc.buf)-pc.window
	emit(cur)
	return nil
}

// blockOf copies what the model needs of a parsed block.
func blockOf(b *gzip.Block) blk {
	nb := blk{final: b.Final, typ: b.Type, pad: b.Pad, padBits: b.PadBits, len: b.Len}
	if b.Type == 2 {
		nb.header, nb.headerBits = bytes.Clone(b.Header), b.HeaderBits
	}
	if b.Type != 0 {
		nb.tokens = append([]gzip.Token(nil), b.Tokens[:len(b.Tokens)-1]...)
	}
	return nb
}

// encodeChunk is Analyze on an already parsed chunk starting at start.
func encodeChunk(p Params, r io.ReaderAt, pc *parsed, start int64) ([]byte, error) {
	payload, err := encode(p, pc, nil, false)
	if err != nil {
		return nil, err
	}
	crc, err := sourceCRC(r, start, pc.endBit+int64(pc.tbits))
	if err != nil {
		return nil, err
	}
	side := appendHeader(make([]byte, 0, len(payload)+32), p, uint8(start&7), crc)
	return append(side, payload...), nil
}

// RebuildStream writes the deflate stream AnalyzeStream took apart, from
// its side information and the plain text it wrote. Chunks rebuild on
// o.Workers goroutines, each reading its window and plain text from plain;
// one writer joins them in order. o.Params, if set, must match the side
// information's.
func RebuildStream(side []byte, plain io.ReaderAt, w io.Writer, o *Options) error {
	if len(side) == 0 || side[0] != StreamVersion {
		return fmt.Errorf("rankflate: not stream side information version %d", StreamVersion)
	}
	rest := side[1:]
	count, k := binary.Uvarint(rest)
	if k <= 0 || count > uint64(len(rest)) {
		return errSide
	}
	rest = rest[k:]
	type chunk struct {
		off, n int64
		side   []byte
		out    []byte
		v      uint8
		nb     uint
		err    error
		done   chan struct{}
	}
	cs := make([]*chunk, count)
	var off int64
	lens := make([]int, count)
	for i := range cs {
		pn, k1 := binary.Uvarint(rest)
		if k1 <= 0 {
			return errSide
		}
		sn, k2 := binary.Uvarint(rest[k1:])
		if k2 <= 0 || sn > uint64(len(rest)) || pn > 1<<40 {
			return errSide
		}
		rest = rest[k1+k2:]
		cs[i] = &chunk{off: off, n: int64(pn), done: make(chan struct{})}
		lens[i] = int(sn)
		off += int64(pn)
	}
	for i, c := range cs {
		if lens[i] > len(rest) {
			return errSide
		}
		c.side, rest = rest[:lens[i]], rest[lens[i]:]
	}
	if len(rest) != 0 {
		return errSide
	}

	n := o.workers()
	jobs := make(chan *chunk, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			for c := range jobs {
				c.err = func() error {
					p, lead, _, _, err := parseHeader(c.side)
					if err != nil {
						return err
					}
					if o != nil && o.Params != nil && *o.Params != p {
						return fmt.Errorf("rankflate: side information made with %v, not %v", p, *o.Params)
					}
					wl := min(c.off, windowSize)
					buf := make([]byte, wl+c.n)
					if k, err := plain.ReadAt(buf, c.off-wl); int64(k) < int64(len(buf)) {
						if err == nil || err == io.EOF {
							err = io.ErrUnexpectedEOF
						}
						return err
					}
					var out bytes.Buffer
					c.v, c.nb, err = Rebuild(p, c.side, buf[wl:], buf[:wl], uint(lead), &out)
					c.out = out.Bytes()
					return err
				}()
				close(c.done)
			}
		})
	}
	feedDone := make(chan struct{})
	go func() {
		defer close(feedDone)
		for _, c := range cs {
			jobs <- c
		}
		close(jobs)
	}()

	// Join in order: a chunk's first byte ORs the bits the chunks before
	// left pending.
	var carry uint8
	var carryBits uint
	var werr error
	for _, c := range cs {
		<-c.done
		if werr != nil {
			continue
		}
		if c.err != nil {
			werr = c.err
			continue
		}
		out := c.out
		if len(out) > 0 {
			out[0] |= carry
			carry, carryBits = 0, 0
			if _, err := w.Write(out); err != nil {
				werr = err
				continue
			}
		}
		carry |= c.v
		carryBits = c.nb
	}
	<-feedDone
	wg.Wait()
	if werr != nil {
		return werr
	}
	if carryBits != 0 {
		_, err := w.Write([]byte{carry})
		return err
	}
	return nil
}
