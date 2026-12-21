package libdeflate

import (
	"github.com/W-Floyd/go-rankflate/internal/core"
	"math"
	"sync"
)

// ldTables are a libdeflate parser's tables, pooled. An entry holds a
// position plus bias, and each use takes a bias past every entry of the
// last by more than a window, so stale entries read as out of reach and
// the tables need no clearing: a small stream's parse costs no 512 KiB
// fill. A fresh, zeroed table reads the same.
type ldTables struct {
	v    []int32
	bias int
	next int // the least bias the next use may take
}

var ldTablePools sync.Map // len(v) -> *sync.Pool

func getLDTables(n, bufLen int) *ldTables {
	pi, _ := ldTablePools.LoadOrStore(n, new(sync.Pool))
	t, _ := pi.(*sync.Pool).Get().(*ldTables)
	if t == nil {
		t = &ldTables{v: make([]int32, n), next: 2 * core.WindowSize}
	}
	t.bias = t.next
	if t.bias+bufLen+2*core.WindowSize > math.MaxInt32 {
		clear(t.v)
		t.bias = 2 * core.WindowSize
	}
	t.next = t.bias + bufLen + 2*core.WindowSize
	return t
}

func (t *ldTables) put() {
	pi, _ := ldTablePools.Load(len(t.v))
	pi.(*sync.Pool).Put(t)
}
