package libdeflate

import "github.com/W-Floyd/go-rankflate/internal/core"

// ldFast is libdeflate's level-1 parse (deflate_compress_fastest): a hash
// table of two-entry buckets over 4 bytes (ht_matchfinder), every position
// inserted, the longest of the bucket's matches taken greedily, nice
// length 32.
type ldFast struct {
	buf      []byte
	tab      *[2 << ldHashOrder]int32 // bucket h's entries at 2h and 2h+1, newest first
	tb       *ldTables
	nextHash uint32
	// base is libdeflate's in_base, which slides by 32 KiB; clob is the
	// base before the last slide: entries at or below it were clobbered.
	base, clob int
	// undo, while logging, holds the buckets' values before each write.
	logging bool
	undo    []ldUndo
	saved   [3]int
}

type ldUndo struct {
	h   uint32
	old [2]int32
}

func (t *ldFast) block(int, bool) {}

func (t *ldFast) mark() {
	t.logging, t.undo = true, t.undo[:0]
	t.saved = [3]int{int(t.nextHash), t.base, t.clob}
}

func (t *ldFast) rollback() {
	for k := len(t.undo) - 1; k >= 0; k-- {
		u := t.undo[k]
		t.tab[2*u.h], t.tab[2*u.h+1] = u.old[0], u.old[1]
	}
	t.nextHash, t.base, t.clob = uint32(t.saved[0]), t.saved[1], t.saved[2]
}

func (t *ldFast) done(keep bool) {
	if !keep {
		t.rollback()
	}
	t.logging = false
}

const (
	ldHashOrder = 15
	ldNice1     = 32
	ldEmpty     = -1 << 30
)

func ldHash(v uint32) uint32 { return v * 0x1E35A7BD >> (32 - ldHashOrder) }

// newLDFast returns the parse at buf[start:], the table filled from the
// window before it: every position is inserted, in order. A window from
// the stream's start is exact: there, libdeflate's first position goes in
// bucket 0, whatever its hash.
func newLDFast(buf []byte, start int) *ldFast {
	tb := getLDTables(2<<ldHashOrder, len(buf))
	t := &ldFast{buf: buf, tab: (*[2 << ldHashOrder]int32)(tb.v), tb: tb, clob: ldEmpty}
	if start == 0 {
		return t
	}
	from := max(0, start-core.WindowSize)
	t.base = from
	if from > 0 {
		t.nextHash = ldHash(core.Le32(buf, from))
	}
	t.skip(from, start-from, len(buf))
	if start+4 <= len(buf) {
		t.nextHash = ldHash(core.Le32(buf, start))
	}
	return t
}

func (t *ldFast) valid(n, cur int) bool {
	return n > t.clob && cur-n < core.WindowSize
}

func (t *ldFast) release() { t.tb.put() }

// lookup is ht_matchfinder_longest_match at i, inserting i.
func (t *ldFast) Lookup(i int) (int, int) {
	buf := t.buf
	rem := len(buf) - i
	if rem < 5 {
		// libdeflate's tail of literals; inside the stream, the bytes past
		// the chunk are unknown.
		return 0, 0
	}
	maxLen := min(core.MaxMatch, rem)
	nice := min(ldNice1, maxLen)
	if i-t.base == core.WindowSize {
		t.clob, t.base = t.base, t.base+core.WindowSize
	}
	h := t.nextHash
	t.nextHash = ldHash(core.Le32(buf, i+1))
	seq := core.Le32(buf, i)
	b := t.tab[2*h : 2*h+2 : 2*h+2]
	if t.logging {
		t.undo = append(t.undo, ldUndo{h, [2]int32{b[0], b[1]}})
	}
	bias := t.tb.bias
	n0 := int(b[0]) - bias
	b[0] = int32(i + bias)
	if !t.valid(n0, i) {
		return 0, 0
	}
	n1 := int(b[1]) - bias
	b[1] = int32(n0 + bias)
	best, bestPos := 0, 0
	if core.Le32(buf, n0) == seq {
		best, bestPos = 4+core.MatchLen(buf, n0+4, i+4, maxLen-4), n0
		if !t.valid(n1, i) || best >= nice {
			return best, i - bestPos
		}
		if core.Le32(buf, n1) == seq {
			if l := 4 + core.MatchLen(buf, n1+4, i+4, maxLen-4); l > best {
				best, bestPos = l, n1
			}
		}
	} else if t.valid(n1, i) && core.Le32(buf, n1) == seq {
		best, bestPos = 4+core.MatchLen(buf, n1+4, i+4, maxLen-4), n1
	}
	if best == 0 {
		return 0, 0
	}
	return best, i - bestPos
}

// took is told of the token at i, l bytes long: a match's other positions
// are inserted as ht_matchfinder_skip_bytes does.
func (t *ldFast) Took(i, l int) {
	if l > 1 {
		t.skip(i+1, l-1, len(t.buf))
	}
}

// skip inserts positions s to s+count-1 as ht_matchfinder_skip_bytes.
func (t *ldFast) skip(s, count, end int) {
	if count <= 0 || count+5 > end-s {
		return
	}
	if s-t.base+count-1 >= core.WindowSize {
		t.clob, t.base = t.base, t.base+core.WindowSize
	}
	buf, tab, bias, logging := t.buf, t.tab, t.tb.bias, t.logging
	h := t.nextHash
	for j := s; j < s+count; j++ {
		k := h * 2 % uint32(len(tab))
		n0 := tab[k]
		if logging {
			t.undo = append(t.undo, ldUndo{h, [2]int32{n0, tab[k|1]}})
		}
		tab[k|1], tab[k] = n0, int32(j+bias)
		h = ldHash(core.Le32(buf, j+1))
	}
	t.nextHash = h
}
