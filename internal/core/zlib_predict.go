package core

// search is the predictor's match at i among k candidates, if longer than
// from.
func (m *ModelState) search(i, k, from int) (int, int, bool) {
	var l, d int
	ex := false
	if m.SearchFn != nil {
		l, d = m.SearchFn(m.Finder, i, k, m.pp.NiceLength, from)
	} else {
		l, d, ex = m.Finder.best(i, k, m.pp.NiceLength, from)
	}
	if m.pp.TooFar > 0 && l == MinMatch && d > m.pp.TooFar || l < m.pp.MinLength {
		return 0, 0, false
	}
	return l, d, ex
}

// predict inserts i and returns the predicted match there and the kind of
// prediction.
func (m *ModelState) predict(i int) (length, dist, kind int, exhausted bool) {
	if m.Predictor != nil {
		length, dist = m.Predictor.Lookup(i)
		m.Finder.Insert(i)
		m.hashed = i + 1
		if length < MinMatch {
			return 0, 0, kindNone, false
		}
		return length, dist, kindMatch, false
	}
	if m.cachePos == i {
		length, dist, exhausted = m.cacheLen, m.cacheDist, m.cacheExhausted
	} else {
		length, dist, exhausted = m.search(i, m.pp.K, 0)
	}
	m.Finder.Insert(i)
	m.hashed = i + 1
	m.cachePos = -1
	if length < MinMatch {
		return 0, 0, kindNone, exhausted
	}
	if m.pp.MaxLazy == 0 || length >= m.pp.MaxLazy || i+1 >= len(m.Finder.Buf) {
		return length, dist, kindMatch, exhausted
	}
	k := m.pp.K
	if length >= m.pp.GoodLength {
		k = max(1, k>>2)
	}
	// As zlib, look only for a longer match: that is the best there too.
	if l1, d1, ex1 := m.search(i+1, k, length); l1 > length {
		m.cachePos, m.cacheLen, m.cacheDist, m.cacheExhausted = i+1, l1, d1, ex1
		return length, dist, kindLazy, exhausted
	}
	return length, dist, kindMatch, exhausted
}

// catchUp inserts the positions a stored run skipped, those still in reach.
func (m *ModelState) CatchUp() {
	m.Finder.insertRun(max(m.hashed, m.Pos-WindowSize), m.Pos)
	m.hashed = m.Pos
}
