package libdeflate

import (
	"math"

	"github.com/W-Floyd/go-rankflate/internal/core"
	gzip "github.com/W-Floyd/go-rapidgzip"
)

// npLevel is a near-optimal level's settings, as libdeflate names them.
type npLevel struct {
	depth, nice                     int
	passes                          int
	minImprovement, minBitsNonfinal uint32
	maxStatic                       int
}

var npLevels = [...]npLevel{
	{35, 75, 2, 32, 32, 0},
	{100, 150, 4, 16, 16, 1000},
	{300, 258, 10, 1, 1, 10000},
}

const (
	npFirstLevel = 10
	npLastLevel  = npFirstLevel + len(npLevels) - 1

	npMinBlock   = 5000
	npMaxBlock   = 300000
	npMaxCache   = npMaxBlock * 5
	npCheckEvery = 512
	npBitCost    = 16
)

// npCosts are struct deflate_costs, in sixteenths of a bit.
type npCosts struct {
	lit    [256]uint32
	length [core.MaxMatch + 1]uint32
	dist   [30]uint32
}

func ldLengthExtra(code int) uint32 {
	if code < 8 || code == 28 {
		return 0
	}
	return uint32(code/4 - 1)
}

func ldDistExtra(code int) uint32 {
	if code < 4 {
		return 0
	}
	return uint32(code/2 - 1)
}

// ldFixedLens are the static codes.
var ldFixedLens = func() (l ldLens) {
	for i := range l.lit {
		switch {
		case i < 144 || i >= 280:
			l.lit[i] = 8
		case i < 256:
			l.lit[i] = 9
		default:
			l.lit[i] = 7
		}
	}
	for i := range l.dist {
		l.dist[i] = 5
	}
	return l
}()

// fromLens is deflate_set_costs_from_codes.
func (c *npCosts) fromLens(l *ldLens) {
	or := func(v uint8, none uint32) uint32 {
		if v == 0 {
			return none
		}
		return uint32(v)
	}
	for i := range c.lit {
		c.lit[i] = or(l.lit[i], 13) * npBitCost
	}
	for i := core.MinMatch; i <= core.MaxMatch; i++ {
		s := int(core.LengthCode[i-core.MinMatch])
		c.length[i] = (or(l.lit[257+s], 13) + ldLengthExtra(s)) * npBitCost
	}
	for i := range c.dist {
		c.dist[i] = (or(l.dist[i], 10) + ldDistExtra(i)) * npBitCost
	}
}

// npObs are struct block_split_stats' observations: literals by three of
// their bits, matches by whether they are long.
type npObs struct {
	of [10]uint32
	n  uint32
}

func (o *npObs) add(p *npObs) {
	for i, v := range p.of {
		o.of[i] += v
	}
	o.n += p.n
}

// npSplit is what splitting the text into blocks carries from one to the
// next: the open block's start and, where the last one's end was found
// only by looking past it, what was seen there.
type npSplit struct {
	begin, next int
	fresh       npObs // new_observations
	freshLens   [core.MaxMatch + 1]uint32
	onlyLits    bool // prev_block_used_only_literals
}

// npBlock is a block split off.
type npBlock struct {
	end  int
	obs  npObs
	lens [core.MaxMatch + 1]uint32 // match_len_freqs
}

// near replays deflate_compress_near_optimal.
type near struct {
	npLevel
	buf   []byte
	f     *npFinder
	split npSplit
	first bool // the open block is the stream's first
	costs npCosts
	prev  npObs // prev_observations

	h       ldHeaderBuilder
	freqs   ldFreqs
	lens    ldLens
	saved   npCosts
	costEnd []uint32
	items   []uint32 // length<<16 | distance, or the literal
	// The pass before's items and codes, for when it was the better.
	prevItems []uint32
	prevLens  ldLens
	from      int // the position items start at
}

func newNear(level int, buf []byte, start int) *near {
	r := &near{npLevel: npLevels[level-npFirstLevel], buf: buf, first: start < 4096}
	// The costs and statistics a chunk's first block inherits are not
	// known: take the window's last half for the block before it.
	from := start
	if start >= 4096 {
		from = start - min(start, core.WindowSize)/2
	}
	r.f = newNPFinder(buf, start, from, r.depth, r.nice)
	r.split = npSplit{begin: from, next: from}
	if from < start {
		b := r.whole(start)
		r.first = true
		r.optimize(from, &b)
		r.advance(&b, r.guessNext(start))
	}
	return r
}

func (r *near) release() { r.f.tb.put() }

// observe takes in the greedy choice at p, libdeflate's statistics of a
// block, and returns where the next is made.
func (r *near) observe(p, minLen int, o *npObs, lens *[core.MaxMatch + 1]uint32) int {
	best := 0
	if ms := r.f.at(p); len(ms) > 0 {
		best = int(ms[len(ms)-1].len)
	}
	o.n++
	if best >= minLen {
		o.of[8+core.B2i(best >= 9)]++
		lens[best]++
		return p + best
	}
	c := r.buf[p]
	o.of[c>>5&6|c&1]++
	return p + 1
}

// minLen is the least match the open block's statistics count.
func (r *near) minLen(begin int, onlyLits bool) int {
	if onlyLits {
		return core.MaxMatch + 1
	}
	return ldMinLen(r.buf[begin:r.maxEnd(begin)], r.depth)
}

func (r *near) maxEnd(begin int) int {
	if len(r.buf)-begin < npMaxBlock+npMinBlock {
		return len(r.buf)
	}
	return begin + npMaxBlock
}

// find runs the splitting from the open block's start. eof: the text ends
// where the stream does. Short of horizon it finds the block's end and the
// split after it, else ok is false.
func (r *near) find(eof bool, horizon int) (b npBlock, after npSplit, ok bool) {
	s := r.split
	f := r.f
	maxEnd := r.maxEnd(s.begin)
	minLen := r.minLen(s.begin, s.onlyLits)
	seen, checked := s.next, -1
	for p := s.next; p < horizon; {
		for f.next <= p {
			f.step()
		}
		if p >= seen {
			seen = r.observe(p, minLen, &s.fresh, &s.freshLens)
		}
		k := p - f.base
		p += max(1, int(f.idx[k].step))
		cached := p - s.begin + int(f.idx[p-1-f.base].end) - r.endBefore(s.begin)
		if p >= maxEnd || cached >= npMaxCache {
			b.merge(&s)
			b.end = p
			return b, npSplit{begin: p, next: p}, true
		}
		if s.fresh.n < npCheckEvery || p-s.begin < npMinBlock || eof && len(r.buf)-p < npMinBlock {
			continue
		}
		if npDiffers(&b.obs, &s.fresh, p-s.begin) && checked >= 0 {
			b.end = checked
			s.begin, s.next = checked, p
			return b, s, true
		}
		b.merge(&s)
		checked = p
	}
	return b, s, false
}

func (r *near) endBefore(i int) int {
	if i == r.f.base {
		return r.f.forgot
	}
	return int(r.f.idx[i-1-r.f.base].end)
}

func (b *npBlock) merge(s *npSplit) {
	b.obs.add(&s.fresh)
	for i, v := range s.freshLens {
		b.lens[i] += v
	}
	s.fresh, s.freshLens = npObs{}, [core.MaxMatch + 1]uint32{}
}

// npDiffers is do_end_block_check.
func npDiffers(old, fresh *npObs, length int) bool {
	if old.n == 0 {
		return false
	}
	var delta uint32
	for i, o := range old.of {
		e, a := o*fresh.n, fresh.of[i]*old.n
		delta += max(a, e) - min(a, e)
	}
	items := old.n + fresh.n
	cutoff := fresh.n * 200 / 512 * old.n
	if length < 10000 && items < 8192 {
		cutoff += uint32(uint64(cutoff) * uint64(8192-items) / 8192)
	}
	return delta+uint32(length/4096)*old.n >= cutoff
}

// whole is the open block given that it ends at end.
func (r *near) whole(end int) (b npBlock) {
	s := r.split
	minLen := r.minLen(s.begin, s.onlyLits)
	for p, seen := s.begin, s.begin; p < end; {
		for r.f.next <= p {
			r.f.step()
		}
		if p >= seen {
			seen = r.observe(p, minLen, &b.obs, &b.lens)
		}
		p += max(1, int(r.f.idx[p-r.f.base].step))
	}
	for r.f.next < end {
		r.f.step()
	}
	b.end = end
	return b
}

// guessNext is the split after a block ending at end, had it ended for the
// text after it differing.
func (r *near) guessNext(end int) npSplit {
	s := npSplit{begin: end, next: end}
	if end >= len(r.buf) {
		return s
	}
	minLen := r.minLen(end, false)
	seen := end
	for p := end; p < len(r.buf)-core.MaxMatch && s.fresh.n < npCheckEvery; {
		for r.f.next <= p {
			r.f.step()
		}
		if p >= seen {
			seen = r.observe(p, minLen, &s.fresh, &s.freshLens)
		}
		p += max(1, int(r.f.idx[p-r.f.base].step))
		s.next = p
	}
	return s
}

// advance opens the block after b.
func (r *near) advance(b *npBlock, next npSplit) {
	next.onlyLits = r.split.onlyLits
	r.split, r.prev, r.first = next, b.obs, false
	r.f.forget(next.begin)
}

// initialCosts is deflate_set_initial_costs; r.freqs has the block's bytes.
func (r *near) initialCosts(size int, b *npBlock) {
	cutoff := uint32(size) >> 11
	used := 0
	for _, n := range r.freqs.lit[:256] {
		used += core.B2i(n > cutoff)
	}
	used = max(used, 1)
	lits, matches := uint32(size), uint32(0)
	for i := ldChooseMinLen(used, r.depth); i < len(b.lens); i++ {
		matches += b.lens[i]
		lits -= uint32(i) * b.lens[i]
	}
	if int32(lits) < 0 {
		lits = 0
	}
	k := 0
	if matches > lits {
		k = 2
	} else if matches*4 > lits {
		k = 1
	}
	lit, length := uint32(npDefaultCosts[k].lit[used]), npDefaultCosts[k].length

	mine, def := uint32(0), uint32(1) // the weights of the costs carried and the defaults
	if !r.first {
		var delta uint64
		for i := range b.obs.of {
			p, c := uint64(r.prev.of[i])*uint64(b.obs.n), uint64(b.obs.of[i])*uint64(r.prev.n)
			delta += max(p, c) - min(p, c)
		}
		cut := uint64(r.prev.n) * uint64(b.obs.n) * 200 / 512
		switch {
		case delta > 3*cut:
		case 4*delta > 9*cut:
			mine, def = 1, 3
		case 2*delta > 3*cut:
			mine, def = 3, 5
		case 2*delta > cut:
			mine, def = 1, 1
		default:
			mine, def = 3, 1
		}
	}
	mix := func(c *uint32, d uint32) { *c = (def*d + mine**c) / (def + mine) }
	c := &r.costs
	for i := range c.lit {
		mix(&c.lit[i], lit)
	}
	for i := core.MinMatch; i <= core.MaxMatch; i++ {
		mix(&c.length[i], length+ldLengthExtra(int(core.LengthCode[i-core.MinMatch]))*npBitCost)
	}
	for i := range c.dist {
		mix(&c.dist[i], 4*npBitCost+907*npBitCost/1000+ldDistExtra(i)*npBitCost)
	}
}

// path is deflate_find_min_cost_path over from..end: it leaves the items,
// their frequencies and codes, and returns the cost at r.costs.
func (r *near) path(from, end int) uint32 {
	n := end - from
	if cap(r.costEnd) < n+1 {
		r.costEnd = make([]uint32, n+1)
	}
	if cap(r.items) < n {
		r.items = make([]uint32, n)
	}
	cost, items := r.costEnd[:n+1], r.items[:n]
	r.from, r.items = from, items
	cost[n] = 0
	f, c := r.f, &r.costs
	idx := f.idx[from-f.base : end-f.base]
	hi := int(idx[n-1].end) - f.forgot
	for i := n - 1; i >= 0; i-- {
		lit := r.buf[from+i]
		best, item := cost[i+1]+c.lit[lit], uint32(lit)
		lo := r.endBefore(from+i) - f.forgot
		l, most := core.MinMatch, n-i
		for _, m := range f.matches[lo:hi] {
			to := min(int(m.len), most)
			if l > to {
				break
			}
			least, at := uint32(math.MaxUint32), 0
			lc := c.length[l : to+1]
			ce := cost[i+l:][:len(lc)]
			for k, v := range lc {
				if w := v + ce[k]; w < least {
					least, at = w, k
				}
			}
			if w := least + c.dist[core.DistCode(int(m.dist))]; w < best {
				best, item = w, uint32(l+at)<<16|uint32(m.dist)
			}
			l = to + 1
		}
		hi = lo
		cost[i], items[i] = best, item
	}
	// deflate_tally_item_list.
	r.freqs = ldFreqs{}
	for i := 0; i < n; {
		it := items[i]
		if it < 256 {
			r.freqs.lit[it]++
			i++
			continue
		}
		r.freqs.lit[257+int(core.LengthCode[it>>16-core.MinMatch])]++
		r.freqs.dist[core.DistCode(int(it&0xffff))]++
		i += int(it >> 16)
	}
	r.freqs.lit[256]++
	r.h.codes(&r.freqs, &r.lens)
	return cost[0]
}

func (r *near) allLiterals(from, end int) {
	r.freqs = ldFreqs{}
	for _, c := range r.buf[from:end] {
		r.freqs.lit[c]++
	}
	r.freqs.lit[256]++
	r.h.codes(&r.freqs, &r.lens)
}

// trueCost is deflate_compute_true_cost.
func (r *near) trueCost() uint32 {
	p := r.h.precode(&r.lens)
	cost := uint32(5 + 5 + 4 + 3*p.ne)
	for s, n := range p.freqs {
		cost += n * uint32(p.lens[s])
	}
	cost += 2*p.freqs[16] + 3*p.freqs[17] + 7*p.freqs[18]
	for s, n := range r.freqs.lit[:257] {
		cost += n * uint32(r.lens.lit[s])
	}
	for s, n := range r.freqs.lit[257:286] {
		cost += n * (uint32(r.lens.lit[257+s]) + ldLengthExtra(s))
	}
	for s, n := range r.freqs.dist[:30] {
		cost += n * (uint32(r.lens.dist[s]) + ldDistExtra(s))
	}
	return cost
}

// optimize is deflate_optimize_and_flush_block: it leaves b's items, from
// the block's start on.
func (r *near) optimize(from int, b *npBlock) {
	end := b.end
	r.allLiterals(from, end)
	onlyLits, static := r.trueCost(), uint32(math.MaxUint32)
	r.initialCosts(end-from, b)
	if end-from <= r.maxStatic {
		r.saved = r.costs
		r.costs.fromLens(&ldFixedLens)
		static = r.path(from, end)/npBitCost + 7
		r.costs = r.saved
	}
	best, cost := uint32(math.MaxUint32), uint32(0)
	for pass := r.passes; ; {
		r.items, r.prevItems, r.prevLens = r.prevItems, r.items, r.lens
		r.path(from, end)
		cost = r.trueCost()
		if cost+r.minImprovement > best && best != math.MaxUint32 {
			break
		}
		best, r.saved = cost, r.costs
		r.costs.fromLens(&r.lens)
		if pass--; pass == 0 || r.costs == r.saved {
			break
		}
	}
	r.split.onlyLits = false
	switch {
	case min(onlyLits, static) < best && onlyLits < static:
		r.allLiterals(from, end)
		r.costs.fromLens(&r.lens)
		r.split.onlyLits = true
		for i, c := range r.buf[from:end] {
			r.items[i] = uint32(c)
		}
	case min(onlyLits, static) < best:
		r.costs.fromLens(&ldFixedLens)
		r.path(from, end)
	case cost >= best+r.minBitsNonfinal:
		r.items, r.prevItems, r.lens = r.prevItems, r.items, r.prevLens
		r.costs.fromLens(&r.lens)
	}
}

// tokens appends the items chosen to dst.
func (r *near) tokens(dst []gzip.Token) []gzip.Token {
	for i := 0; i < len(r.items); {
		it := r.items[i]
		if it < 256 {
			dst = append(dst, gzip.LiteralToken(byte(it)))
			i++
			continue
		}
		dst = append(dst, gzip.MatchToken(int(it>>16), int(it&0xffff)))
		i += int(it >> 16)
	}
	return dst
}
