package core

// A LensCoder codes a block's code lengths by how they differ from others.
type LensCoder struct {
	cSame [3][2]Prob
	cNone Prob
	cUp   [2]Prob
	gBy   *Gamma
	gNew  *Gamma
}

func (c *LensCoder) Init() {
	InitProbs(&c.cNone, &c.cUp[0], &c.cUp[1])
	for i := range c.cSame {
		InitProbs(&c.cSame[i][0], &c.cSame[i][1])
	}
	c.gBy, c.gNew = NewGamma(), NewGamma()
}

// Code codes l, or decodes into it, given ref.
func (c *LensCoder) Code(cd *coder, ref, l []uint8) bool {
	last := 0 // whether the last one in use differed
	for i, r := range ref {
		v := int(l[i])
		kind := 0
		if r > 0 {
			kind = 1
		}
		same := cd.Bit(&c.cSame[kind][last], B2i(v != int(r))) == 0
		if r > 0 || !same {
			last = B2i(!same)
		}
		switch {
		case same:
			v = int(r)
		case r == 0:
			w, ok := cd.Gamma(c.gNew, uint32(15-v))
			if !ok || w > 14 {
				return false
			}
			v = 15 - int(w)
		case cd.Bit(&c.cNone, B2i(v == 0)) == 1:
			v = 0
		default:
			up := cd.Bit(&c.cUp[B2i(r > 8)], B2i(v > int(r)))
			d := int(r) - v
			if up == 1 {
				d = -d
			}
			w, ok := cd.Gamma(c.gBy, uint32(d-1))
			if !ok || w > 14 {
				return false
			}
			if d = int(w) + 1; up == 0 {
				d = -d
			}
			if v = int(r) + d; v < 1 || v > 15 {
				return false
			}
		}
		l[i] = uint8(v)
	}
	return true
}
