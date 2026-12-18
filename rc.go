package rankflate

import (
	"errors"
	"math"
	"math/bits"
)

// prob is an adaptive binary context: p is P(bit = 0) in 1/65536 units, n
// counts updates so a young context learns fast and an old one precisely.
type prob struct {
	p uint16
	n uint8
}

func newProb() prob { return prob{p: 1 << 15} }

var rateShift = [...]uint8{1, 2, 2, 3, 3, 3, 4, 4, 4, 4, 5, 5, 5, 5, 5, 5, 5, 5, 6, 6, 6, 6, 6, 6, 6, 6, 6, 6, 6, 6, 6, 6, 7}

func (c *prob) update(bit int) {
	s := rateShift[c.n]
	if int(c.n) < len(rateShift)-1 {
		c.n++
	}
	if bit == 0 {
		c.p += uint16((65536 - uint32(c.p)) >> s)
	} else {
		c.p -= c.p >> s
	}
}

// category labels coded bits for the spike's accounting.
type category int

const (
	catBlock category = iota
	catHeader
	catLitDecision
	catMatchDecision
	catLength
	catDist
	catStored
	numCategories
)

// Stats accounts a chunk's coded bits by what they encode.
type Stats struct {
	Bits                            [numCategories]float64
	Literals, Matches, Blocks       int
	Stored, StoredBytes             int
	Dynamic, HeadersPredicted       int
	LenExact, DistExact, DistEscape int
}

var costTable [4096]float64

func init() {
	for i := range costTable {
		costTable[i] = -math.Log2((float64(i) + 0.5) / 4096)
	}
}

var errSide = errors.New("rankflate: malformed side information")

// coder is an LZMA-style binary range coder, encoding or decoding: the model
// calls the same methods either way, so analysis and rebuild cannot drift
// apart. When decoding, the value arguments are ignored.
type coder struct {
	dec bool

	// encoder
	low       uint64
	cache     byte
	cacheSize int64
	out       []byte

	// decoder
	code uint32
	in   []byte
	pos  int
	over int // bytes read past the input

	rng   uint32
	stats *Stats
	cat   category
}

func newEncoder(out []byte, st *Stats) *coder {
	return &coder{rng: 0xffffffff, cacheSize: 1, out: out, stats: st}
}

func newDecoder(in []byte) *coder {
	c := &coder{dec: true, rng: 0xffffffff, in: in}
	for range 5 {
		c.code = c.code<<8 | uint32(c.next())
	}
	return c
}

func (c *coder) next() byte {
	if c.pos < len(c.in) {
		b := c.in[c.pos]
		c.pos++
		return b
	}
	c.over++
	return 0
}

func (c *coder) shiftLow() {
	if uint32(c.low) < 0xff000000 || c.low>>32 != 0 {
		carry := byte(c.low >> 32)
		t := c.cache
		for {
			c.out = append(c.out, t+carry)
			t = 0xff
			c.cacheSize--
			if c.cacheSize == 0 {
				break
			}
		}
		c.cache = byte(c.low >> 24)
	}
	c.cacheSize++
	c.low = (c.low & 0x00ffffff) << 8
}

func (c *coder) finish() []byte {
	for range 5 {
		c.shiftLow()
	}
	return c.out
}

// overrun reports whether decoding read past the input: the encoder's flush
// covers every read a well-formed stream makes.
func (c *coder) overrun() bool { return c.over > 0 }

// bit codes one bit with an adaptive context.
func (c *coder) bit(p *prob, b int) int {
	bound := (c.rng >> 16) * uint32(p.p)
	if c.dec {
		if c.code < bound {
			c.rng, b = bound, 0
		} else {
			c.code -= bound
			c.rng -= bound
			b = 1
		}
		for c.rng < 1<<24 {
			c.rng <<= 8
			c.code = c.code<<8 | uint32(c.next())
		}
	} else {
		if c.stats != nil {
			q := uint32(p.p)
			if b != 0 {
				q = 65536 - q
			}
			c.stats.Bits[c.cat] += costTable[q>>4]
		}
		if b == 0 {
			c.rng = bound
		} else {
			c.low += uint64(bound)
			c.rng -= bound
		}
		for c.rng < 1<<24 {
			c.rng <<= 8
			c.shiftLow()
		}
	}
	p.update(b)
	return b
}

// direct codes the low n bits of v (n at most 32) at probability one half.
func (c *coder) direct(v uint32, n uint) uint32 {
	if c.dec {
		v = 0
		for range n {
			c.rng >>= 1
			var b uint32
			if c.code >= c.rng {
				c.code -= c.rng
				b = 1
			}
			v = v<<1 | b
			for c.rng < 1<<24 {
				c.rng <<= 8
				c.code = c.code<<8 | uint32(c.next())
			}
		}
		return v
	}
	if c.stats != nil {
		c.stats.Bits[c.cat] += float64(n)
	}
	for i := int(n) - 1; i >= 0; i-- {
		c.rng >>= 1
		if v>>uint(i)&1 != 0 {
			c.low += uint64(c.rng)
		}
		for c.rng < 1<<24 {
			c.rng <<= 8
			c.shiftLow()
		}
	}
	return v & (1<<n - 1)
}

// gamma codes v >= 0 as an adaptive Elias-gamma code of v+1: the bit length
// in unary, then the bits below the top, the first two with contexts.
type gamma struct {
	unary [maxGamma + 1]prob
	mant  [maxGamma + 1][3]prob
}

const maxGamma = 32

func newGamma() *gamma {
	g := new(gamma)
	for i := range g.unary {
		g.unary[i] = newProb()
		for j := range g.mant[i] {
			g.mant[i][j] = newProb()
		}
	}
	return g
}

// gamma returns the value coded; decoding, ok is false for a length past
// maxGamma.
func (c *coder) gamma(g *gamma, v uint32) (uint32, bool) {
	x := v + 1
	nb := bits.Len32(x) - 1
	if c.dec {
		nb = 0
		for c.bit(&g.unary[nb], 0) == 1 {
			nb++
			if nb > maxGamma {
				return 0, false
			}
		}
	} else {
		for k := range nb {
			c.bit(&g.unary[k], 1)
		}
		c.bit(&g.unary[nb], 0)
	}
	if nb == 0 {
		return 0, true
	}
	y := uint32(1)
	b1 := c.bit(&g.mant[nb][0], int(x>>(nb-1)&1))
	y = y<<1 | uint32(b1)
	rest := nb - 1
	if rest > 0 {
		b2 := c.bit(&g.mant[nb][1+b1], int(x>>(nb-2)&1))
		y = y<<1 | uint32(b2)
		rest--
	}
	if rest > 0 {
		y = y<<uint(rest) | c.direct(x, uint(rest))
	}
	return y - 1, true
}
