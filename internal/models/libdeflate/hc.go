package libdeflate

import (
	"github.com/W-Floyd/go-rankflate/internal/core"
	"math/bits"
	"sync"
)

// ldHC is libdeflate's parse at levels 2 to 9 (deflate_compress_greedy,
// deflate_compress_lazy, deflate_compress_lazy2) over its hash chains
// (hc_matchfinder): a one-entry table over 3 bytes, chains over 4, every
// position inserted.
type ldHC struct {
	buf          []byte
	lazy         int // 0 greedy, 1 lazy, 2 lazy2
	depth, nice0 int
	tb           *ldTables
	// Positions in buf plus tb.bias.
	h3         *[1 << ldHash3Order]int32
	h4         *[1 << ldHash4Order]int32
	next       *[core.WindowSize]int32
	saved      *[]int32 // the tables a dry run started from
	savedState ldHCState
	ldHCState
}

// ldHCState is the parse's state besides its tables.
type ldHCState struct {
	// nh is the position whose hashes the next insertion uses, -1 for the
	// stream's start, where libdeflate uses hash 0.
	nh int
	// at is libdeflate's in_next: the positions below it were looked up
	// or skipped.
	at int
	// The block's: libdeflate's min_len and when it is recalculated, from
	// the literals' frequencies so far.
	minLen, blockStart, nextRecalc int
	litFreq                        [256]uint32
	// pend is the match a lookahead found, which the parse takes after
	// literals up to its start; look is the last lookahead's result.
	pend, look ldLook
}

type ldLook struct{ pos, l, d int }

const (
	ldHash3Order = 15
	ldHash4Order = 16
	ldHCTables   = 1<<ldHash3Order + 1<<ldHash4Order + core.WindowSize
)

// ldLevelConfig is libdeflate's level table: the parser, max_search_depth
// and nice_match_length.
var ldLevelConfig = [10][3]int{
	{}, {}, {0, 6, 10}, {0, 12, 14}, {0, 16, 30}, {1, 16, 30}, {1, 35, 65}, {1, 100, 130}, {2, 300, 258}, {2, 600, 258},
}

func newLDHC(level int, buf []byte, start int) *ldHC {
	cfg := ldLevelConfig[level]
	tb := getLDTables(ldHCTables, len(buf))
	v := tb.v
	t := &ldHC{buf: buf, lazy: cfg[0], depth: cfg[1], nice0: cfg[2], tb: tb,

		h3:   (*[1 << ldHash3Order]int32)(v),
		h4:   (*[1 << ldHash4Order]int32)(v[1<<ldHash3Order:]),
		next: (*[core.WindowSize]int32)(v[1<<ldHash3Order+1<<ldHash4Order:])}
	t.nh, t.pend.pos, t.look.pos = start, -1, -1
	from := max(0, start-core.WindowSize)
	if from == 0 {
		t.nh = -1
	}
	t.insert(from, min(start, len(buf)-3))
	t.nh, t.at = start, start
	if start == 0 {
		t.nh = -1
	}
	t.block(start, false)
	return t
}

func (t *ldHC) hashes() (uint32, uint32) {
	if t.nh < 0 || t.nh+4 > len(t.buf) {
		return 0, 0
	}
	return ldHashes(core.Le32(t.buf, t.nh))
}

func ldHashes(v uint32) (uint32, uint32) {
	return (v & 0xffffff) * 0x1E35A7BD >> (32 - ldHash3Order), v * 0x1E35A7BD >> (32 - ldHash4Order)
}

// insert adds positions s to end-1, end+3 in buf, as skip_bytes does: the
// first with the pending hashes.
func (t *ldHC) insert(s, end int) {
	if s >= end {
		return
	}
	h3, h4 := t.hashes()
	buf, bias := t.buf, t.tb.bias
	t3, t4, next := t.h3, t.h4, t.next
	for j := s; ; {
		p := int32(j + bias)
		t3[h3] = p
		next[j&core.Wmask] = t4[h4]
		t4[h4] = p
		if j++; j >= end {
			break
		}
		h3, h4 = ldHashes(core.Le32(buf, j))
	}
	t.nh = end
}

// longest is hc_matchfinder_longest_match at i: the longest match longer
// than bestLen within depth chain entries, or bestLen and distance 0.
func (t *ldHC) longest(i, bestLen, depth int) (int, int) {
	buf := t.buf
	maxLen := min(core.MaxMatch, len(buf)-i)
	nice := min(t.nice0, maxLen)
	if maxLen < 5 {
		return bestLen, 0
	}
	h3, h4 := t.hashes()
	bias := t.tb.bias
	n3, n4 := int(t.h3[h3])-bias, int(t.h4[h4])-bias
	t.h3[h3], t.h4[h4] = int32(i+bias), int32(i+bias)
	t.next[i&core.Wmask] = int32(n4 + bias)
	t.nh = i + 1
	cutoff := i - core.WindowSize
	bestPos := i
	advance := func() bool {
		n4 = int(t.next[n4&core.Wmask]) - bias
		depth--
		return n4 > cutoff && depth != 0
	}
	seq4 := core.Le32(buf, i)
	if bestLen < 4 {
		if n3 <= cutoff {
			return bestLen, i - bestPos
		}
		if bestLen < 3 && core.Le32(buf, n3)&0xffffff == seq4&0xffffff {
			bestLen, bestPos = 3, n3
		}
		if n4 <= cutoff {
			return bestLen, i - bestPos
		}
		for core.Le32(buf, n4) != seq4 {
			if !advance() {
				return bestLen, i - bestPos
			}
		}
		bestPos = n4
		bestLen = 4 + core.MatchLen(buf, n4+4, i+4, maxLen-4)
		if bestLen >= nice || !advance() {
			return bestLen, i - bestPos
		}
	} else if n4 <= cutoff || bestLen >= nice {
		return bestLen, 0
	}
	for {
		for core.Le32(buf, n4+bestLen-3) != core.Le32(buf, i+bestLen-3) || core.Le32(buf, n4) != seq4 {
			if !advance() {
				return bestLen, i - bestPos
			}
		}
		if l := 4 + core.MatchLen(buf, n4+4, i+4, maxLen-4); l > bestLen {
			bestLen, bestPos = l, n4
			if bestLen >= nice {
				return bestLen, i - bestPos
			}
		}
		if !advance() {
			return bestLen, i - bestPos
		}
	}
}

// skip is hc_matchfinder_skip_bytes: positions s to s+count-1 inserted,
// unless they run within 5 bytes of the end.
func (t *ldHC) skip(s, count int) {
	if count <= 0 || count+5 > len(t.buf)-s {
		return
	}
	t.insert(s, s+count)
}

// ldMinLens maps the number of literals in use to min_len
// (choose_min_match_len); 3 past its end.
var ldMinLens = [...]uint8{
	9, 9, 9, 9, 9, 9, 8, 8, 7, 7, 6, 6, 6, 6, 6, 6,
	5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5,
	5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 5, 4, 4, 4,
	4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4,
	4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4,
}

func ldChooseMinLen(used, depth int) int {
	if used >= len(ldMinLens) {
		return 3
	}
	m := int(ldMinLens[used])
	switch {
	case depth >= 16:
	case depth < 5:
		m = min(m, 4)
	case depth < 10:
		m = min(m, 5)
	default:
		m = min(m, 7)
	}
	return m
}

// ldMinLen is libdeflate's min_len for a block of text, from the literals in
// its first 4 KiB (calculate_min_match_len).
func ldMinLen(text []byte, depth int) int {
	if len(text) < 512 {
		return core.MinMatch
	}
	var used [256]bool
	for _, c := range text[:min(len(text), 4096)] {
		used[c] = true
	}
	k := 0
	for _, u := range used {
		k += core.B2i(u)
	}
	return ldChooseMinLen(k, depth)
}

// block starts a block at i. Inside a chunk the block's length
// is unknown, but only a final block is shorter than 4 KiB.
func (t *ldHC) block(i int, _ bool) {
	n := len(t.buf) - i
	t.minLen = ldMinLen(t.buf[i:], t.depth)
	t.blockStart, t.nextRecalc = i, i+min(n, 10000)
	clear(t.litFreq[:])
	t.pend.pos, t.look.pos = -1, -1
}

// recalc is recalculate_min_match_len.
func (t *ldHC) recalc() {
	var sum uint32
	for _, f := range t.litFreq {
		sum += f
	}
	cut, k := sum>>10, 0
	for _, f := range t.litFreq {
		k += core.B2i(f > cut)
	}
	t.minLen = ldChooseMinLen(k, t.depth)
}

func bsr32(v int) int { return bits.Len32(uint32(v)) - 1 }

func (t *ldHC) Lookup(i int) (int, int) {
	if t.lazy == 0 {
		return t.lookupGreedy(i)
	}
	if t.pend.pos >= 0 {
		if i < t.pend.pos {
			return 0, 0 // a lookahead's literal
		}
		if i == t.pend.pos {
			p := t.pend
			t.pend.pos = -1
			return t.have(i, p.l, p.d)
		}
		t.pend.pos = -1
	}
	if i < t.at {
		// Off the parse: a position a lookahead searched.
		if t.look.pos == i && t.acceptable(t.look.l, t.look.d) {
			return t.look.l, t.look.d
		}
		return 0, 0
	}
	t.skip(t.at, i-t.at)
	if i >= t.nextRecalc {
		t.recalc()
		t.nextRecalc += min(len(t.buf)-t.nextRecalc, i-t.blockStart)
	}
	l, d := t.longest(i, t.minLen-1, t.depth)
	t.at = i + 1
	if !t.acceptable(l, d) {
		return 0, 0
	}
	return t.have(i, l, d)
}

func (t *ldHC) acceptable(l, d int) bool {
	return l >= t.minLen && !(l == core.MinMatch && d > 8192)
}

// have is the lazy parse given a match at i: taken if nice, else looked
// for one position on (two, lazy2) and given up for a better one there.
func (t *ldHC) have(i, l, d int) (int, int) {
	if l >= min(t.nice0, len(t.buf)-i) {
		return l, d
	}
	nl, nd := t.longest(i+1, l-1, t.depth>>1)
	t.at = i + 2
	t.look = ldLook{i + 1, nl, nd}
	if nl >= l && 4*(nl-l)+bsr32(d)-bsr32(nd) > 2 {
		t.pend = ldLook{i + 1, nl, nd}
		return 0, 0
	}
	if t.lazy == 2 {
		nl, nd = t.longest(i+2, l-1, t.depth>>2)
		t.at = i + 3
		t.look = ldLook{i + 2, nl, nd}
		if nl >= l && 4*(nl-l)+bsr32(d)-bsr32(nd) > 6 {
			t.pend = ldLook{i + 2, nl, nd}
			return 0, 0
		}
	}
	return l, d
}

func (t *ldHC) lookupGreedy(i int) (int, int) {
	if i < t.at {
		return 0, 0
	}
	t.skip(t.at, i-t.at)
	l, d := t.longest(i, t.minLen-1, t.depth)
	t.at = i + 1
	if l >= t.minLen && (l > core.MinMatch || d <= 4096) {
		return l, d
	}
	return 0, 0
}

func (t *ldHC) Took(i, l int) {
	if l == 1 {
		t.litFreq[t.buf[i]]++
		t.at = max(t.at, i+1)
		return
	}
	t.skip(t.at, i+l-t.at)
	t.at = max(t.at, i+l)
	if t.pend.pos >= 0 && t.pend.pos < i+l {
		t.pend.pos = -1
	}
}

// ldSavedPool holds copies of tables for dry runs: apart from the tables'
// own pool, as their entries' biases are another table's.
var ldSavedPool sync.Pool

func (t *ldHC) mark() {
	if t.saved == nil {
		t.saved, _ = ldSavedPool.Get().(*[]int32)
		if t.saved == nil {
			v := make([]int32, ldHCTables)
			t.saved = &v
		}
	}
	copy(*t.saved, t.tb.v)
	t.savedState = t.ldHCState
}

func (t *ldHC) done(keep bool) {
	if !keep {
		copy(t.tb.v, *t.saved)
		t.ldHCState = t.savedState
	}
}

func (t *ldHC) release() {
	t.tb.put()
	if t.saved != nil {
		ldSavedPool.Put(t.saved)
	}
}
