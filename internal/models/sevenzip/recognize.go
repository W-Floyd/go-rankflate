package sevenzip

import (
	"bytes"
	"slices"
	"sort"

	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

const (
	// headersChecked is how many of a sample's dynamic headers must be
	// 7-Zip's.
	headersChecked = 4
	// surveyBytes and trialBytes are how much of a sample the searches are
	// fitted on, and the whole encoder: of text in Huffman blocks.
	surveyBytes = 128 << 10
	trialBytes  = 256 << 10
	minTokens   = 32
)

// Recognize checks the first headers, which rules out other encoders at the
// cost of one, then tries the presets, and then infers the settings: those
// of the searches by where they contradict the tokens, whatever the
// prices, and the passes by replaying them.
func (Model) Recognize(pc *core.Parsed, bound int) (core.Params, int, int, bool) {
	sm, ok := newSample(pc)
	if !ok {
		return core.Params{}, 0, 0, false
	}
	var best verdict
	for _, s := range presets {
		if v := sm.try(s, best.limit()); v.better(best) {
			best = v
		}
		if best.exact() {
			break
		}
	}
	if !best.exact() {
		if v := sm.infer(best.limit()); v.better(best) {
			best = v
		}
	}
	if best.tokens == 0 {
		return core.Params{}, 0, 0, false
	}
	best = sm.settle(best)
	// Mid-stream the first blocks are missed for want of what came before.
	clean := best.tokens >= minTokens && best.missed*20 <= best.tokens
	if !sm.distinct && (!clean || best.missed > 0) {
		return core.Params{}, 0, 0, false
	}
	return best.params(), best.missed, best.tokens, clean
}

// presets are 7-Zip's levels, then those with the cycles of releases up to
// 9.20.1, and the usual ways past the highest.
var presets = []settings{
	{true, 32, 32, 1}, {false, 32, 32, 1}, {false, 64, 48, 3}, {false, 128, 80, 10}, {false, 64, 32, 3}, {false, 128, 32, 10}, {false, 258, 145, 10}, {false, 128, 80, 15}, {false, 258, 145, 15},
}

// A sample is the start of a chunk, its whole blocks' tokens expanded.
type sample struct {
	buf    []byte
	start  int
	blocks []sampleBlock
	// distinct: libdeflate, whose levels 10 to 12 have no model of their
	// own, would write one of the headers otherwise.
	distinct bool
}

type sampleBlock struct {
	typ      uint8
	from, to int
	before   int // text in Huffman blocks before it
	toks     []gzip.Token
	lens     codeLens
}

// newSample expands the blocks trials need of pc; ok is false if 7-Zip did
// not write them.
func newSample(pc *core.Parsed) (*sample, bool) {
	sm := &sample{buf: pc.Buf, start: pc.Window}
	pos, checked, zlibs := pc.Window, 0, true
	var hdr []byte
	huffman := 0
	for k := range pc.Blocks {
		b := &pc.Blocks[k]
		nb := sampleBlock{typ: b.Typ, from: pos, to: pos + b.PlainLen(), before: huffman}
		cut := pc.Cut() && k == len(pc.Blocks)-1
		if nb.to > len(pc.Buf) || huffman >= trialBytes {
			break
		}
		if b.Typ != 0 {
			nb.toks = b.Expand(nil, pc.Buf[pos:nb.to])
			huffman += nb.to - pos
		}
		if b.Typ == 2 {
			var ok bool
			if nb.lens, ok = parseHeader(b.Header); !ok {
				return nil, false
			}
			if checked < headersChecked {
				l := nb.lens
				if !cut {
					count(nb.toks).lens(&l)
				}
				hdr, _ = l.header(hdr, b.Final)
				if !bytes.Equal(hdr, b.Header) {
					return nil, false
				}
				checked++
				if !cut {
					hdr, _ = core.ZlibHeader(hdr, b.Final, nb.toks)
					zlibs = zlibs && bytes.Equal(hdr, b.Header)
					count(nb.toks).build(14, 15, &l)
					hdr, _ = l.headerRuns(hdr, b.Final, true)
					sm.distinct = sm.distinct || !bytes.Equal(hdr, b.Header)
				}
			}
		}
		if cut && len(sm.blocks) > 0 {
			break
		}
		sm.blocks = append(sm.blocks, nb)
		pos = nb.to
	}
	// zlib's streams could be claimed if it would write the same headers.
	return sm, !zlibs
}

// A verdict is how well settings replay a sample.
type verdict struct {
	settings
	missed, tokens int
	depth          int // the deepest part met
	deepest        int // how many blocks were that deep
	fullest        int // the most tokens of a section
}

func (v verdict) exact() bool { return v.tokens > 0 && v.missed == 0 }

// limit is how many tokens settings may miss to beat v.
func (v verdict) limit() int {
	if v.tokens == 0 {
		return unlimited
	}
	return v.missed
}

func (v verdict) better(w verdict) bool {
	return v.tokens > 0 && (w.tokens == 0 || v.missed < w.missed)
}

// try replays the sample; past limit tokens missed it gives up, the
// verdict's tokens 0.
func (sm *sample) try(s settings, limit int) verdict {
	r := newReplay(s, sm.buf, sm.start)
	defer r.release()
	return sm.replay(r, limit, trialBytes)
}

func (sm *sample) replay(r *replay, limit, size int) verdict {
	v := verdict{settings: r.settings}
	var toks []gzip.Token
	for k := range sm.blocks {
		b := &sm.blocks[k]
		if b.before >= size {
			break
		}
		if b.typ == 0 {
			r.stored(b.from, b.to)
			continue
		}
		sp := r.open(b.from)
		if sp.depth == 0 {
			v.fullest = max(v.fullest, sp.tokens)
		}
		h := r.plan(b.to)
		var own *codeLens
		if b.typ == 2 {
			own = &b.lens
		}
		v.tokens += len(b.toks)
		if h < 0 {
			priced := sp.lens
			r.price(&priced)
			toks = r.follow(b.from, len(b.toks), toks[:0])
			v.missed += max(1, missed(toks, b.toks))
			r.lose(own)
		} else {
			for range h {
				at, _ := r.cut(sp)
				sp = r.halve(at)
			}
			if sp.depth > v.depth {
				v.depth, v.deepest = sp.depth, 0
			}
			if sp.depth == v.depth {
				v.deepest++
			}
			toks, _, _ = r.block(sp, b.typ == 1, toks[:0])
			v.missed += missed(toks, b.toks)
			r.close(own)
		}
		if v.missed >= limit {
			v.tokens = 0
			return v
		}
	}
	return v
}

// infer fits settings that are no preset's, missing fewer than limit
// tokens.
func (sm *sample) infer(limit int) verdict {
	var best verdict
	greedy := sm.greedy()
	// With few fast bytes the optimal parse cuts hardly any match short.
	for _, g := range []bool{greedy, !greedy} {
		if best.tokens > 0 && best.missed*20 <= best.tokens || g != greedy && !greedy {
			break
		}
		for _, s := range sm.inferSearch(g) {
			if v := sm.inferPasses(s, min(limit, best.limit())); v.better(best) {
				best = v
			}
			if best.exact() {
				break
			}
		}
	}
	return best
}

// inferPasses is infer given the searches' settings.
func (sm *sample) inferPasses(s settings, limit int) verdict {
	// By how they replay the first section, or mid-stream, where that says
	// little, all of the sample.
	first := 1
	if sm.start > 0 {
		first = trialBytes
	}
	var tries []verdict
	r := newReplay(s, sm.buf, sm.start)
	defer func() { r.release() }()
	for _, p := range passOrder {
		s.passes = p
		if !s.greedy && r.f.base != sm.start || s.greedy || sm.start > 0 {
			r.release()
			r = newReplay(s, sm.buf, sm.start)
		} else {
			r.restart(s)
		}
		v := sm.replay(r, unlimited, first)
		if v.exact() {
			if v = sm.try(s, limit); v.exact() {
				return v
			}
			v.missed = 0
		}
		v.settings = s
		tries = append(tries, v)
		if len(tries) == 4 && !slices.ContainsFunc(tries, func(v verdict) bool { return v.missed*5 < v.tokens }) {
			break
		}
	}
	slices.SortStableFunc(tries, func(a, b verdict) int { return a.missed - b.missed })
	var best verdict
	for _, v := range tries[:3] {
		if v := sm.try(v.settings, min(limit, best.limit())); v.better(best) {
			best = v
		}
	}
	return best
}

// greedy says whether every match of the sample is as long as it could be:
// the optimal parse cuts many short.
func (sm *sample) greedy() bool {
	short, n := 0, 0
	for k := range sm.blocks {
		pos := sm.blocks[k].from
		for _, t := range sm.blocks[k].toks {
			if t.IsMatch() {
				l, d := t.Match()
				n++
				if l < core.MaxMatch && pos+l < len(sm.buf) && sm.buf[pos+l] == sm.buf[pos+l-d] {
					short++
				}
			}
			pos += core.TokenLen(t)
		}
	}
	return short*100 < n
}

func defaultCycles(fb int) int { return 16 + fb/2 }

// inferSearch fits the fast bytes and cycles, returning the settings worth
// a try. Too few of either miss
// matches the stream has; too many force some it has not, or offer nearer
// ones, but few.
func (sm *sample) inferSearch(greedy bool) []settings {
	s := settings{greedy: greedy, passes: 1}
	survey := func(fb, cycles int) (forced, missing int) {
		s.fb, s.cycles = fb, cycles
		forced, missing, _ = sm.contradictions(s)
		return
	}
	suits := func(fb, cycles int) bool {
		forced, missing := survey(fb, cycles)
		return forced+missing == 0
	}
	// fit leaves in s the least fast bytes whose searches offer what others
	// do, or round ones above that do as well.
	fit := func(cycles func(fb int) int) bool {
		grid := []int{8, 16, 32, 64, 96, 128, 192, core.MaxMatch}
		missed := make([]int, len(grid))
		for k, fb := range grid {
			_, missed[k] = survey(fb, cycles(fb))
		}
		most := slices.Min(missed) * 3 / 2
		k := slices.IndexFunc(missed, func(n int) bool { return n <= most })
		below := core.MinMatch - 1
		if k > 0 {
			below = grid[k-1]
		}
		least := below + 1 + sort.Search(grid[k]-below-1, func(j int) bool {
			_, missing := survey(below+1+j, cycles(below+1+j))
			return missing <= most
		})
		for _, fb := range []int{32, 64, 128, core.MaxMatch, 256, 200, 100, 48, 96, 192, (least + 7) &^ 7, (least + 9) / 10 * 10, least} {
			if fb >= least && fb <= min(least*5/4, core.MaxMatch) && suits(fb, cycles(fb)) {
				return true
			}
		}
		s.fb = least
		return false
	}
	if fit(defaultCycles) || fit(func(int) int { return 32 }) {
		return []settings{s}
	}
	// Nothing contradicts the most fast bytes, right or wrong.
	most := settings{greedy, core.MaxMatch, defaultCycles(core.MaxMatch), 1}
	if !fit(func(int) int { return surveyCycles }) {
		fb := s.fb
		_, floor := survey(fb, surveyCycles)
		cycles := 1 + sort.Search(surveyCycles-1, func(k int) bool {
			_, missing := survey(fb, 1+k)
			return missing <= floor
		})
		if !fit(func(int) int { return cycles }) {
			s.fb, s.cycles = fb, cycles
		}
	}
	return []settings{most, s}
}

// surveyCycles is more than a tree's walks take.
const surveyCycles = 1 << 10

// contradictions counts the tokens the searches of s cannot lead to,
// whatever the prices, of n: forced are where they would end a segment with
// a match the stream does not have, missing are matches they do not offer.
func (sm *sample) contradictions(s settings) (forced, missing, n int) {
	r := newReplay(s, sm.buf, sm.start)
	defer r.release()
	var one [1]pair
	for k := range sm.blocks {
		b := &sm.blocks[k]
		if b.before >= surveyBytes {
			break
		}
		if b.typ == 0 {
			continue
		}
		n += len(b.toks)
		pos := b.from
		r.f.forget(pos)
		for j := 0; j < len(b.toks); {
			g := r.segmentAt(pos, nil)
			for j < len(b.toks) && pos < int(g.dpEnd) {
				t := b.toks[j]
				if t.IsMatch() {
					l, d := t.Match()
					ps := r.f.at(pos, &one)
					i := 0
					for i < len(ps) && ps[i].length() < l {
						i++
					}
					if i == len(ps) || ps[i].dist() != d {
						missing++
					}
				}
				pos += core.TokenLen(t)
				j++
			}
			switch {
			case pos > int(g.dpEnd):
				forced += core.B2i(g.tail != 0)
				missing += core.B2i(g.tail == 0)
			case g.tail != 0 && j < len(b.toks):
				if t := b.toks[j]; t != g.tail {
					l, _ := t.Match()
					if g.tail>>16 < gzip.Token(l) {
						missing++
					} else {
						forced++
					}
				}
				pos += core.TokenLen(b.toks[j])
				j++
			}
		}
	}
	return forced, missing, n
}

// passOrder: more passes than 10 differ from 10 only once the code lengths
// have not settled by then.
var passOrder = func() []int {
	out := []int{1, 10, 3, maxPasses}
	for p := 2; p <= maxPasses; p++ {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}()

// settle picks among the passes the sample cannot tell from v's: they
// differ in how deep a section is halved and how many tokens end one.
func (sm *sample) settle(v verdict) verdict {
	if v.passes < 2 || v.passes > 10 {
		return v
	}
	fits := func(p int) bool { return p > v.depth && (v.fullest < 7168+4096*p || p == v.passes) }
	usual := 3
	if v.fb >= 128 {
		usual = 10
	}
	if fits(usual) {
		v.passes = usual
	} else if least := max(2, v.depth+1); v.deepest >= 4 && fits(least) {
		v.passes = least
	} else if fits(10) {
		v.passes = 10
	}
	return v
}
