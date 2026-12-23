package policy

import (
	"math"
	"math/bits"
	"slices"
	"unicode/utf8"
)

// segment is what a pattern holds between two stars, or from its start to its
// first star, or from a star to its end, as the elements it is made of. Each
// uses up one byte of the value, and leads to another element or to the
// segment's end; a bracket expression may lead to different ones for
// different bytes.
//
// The matchers try a segment at each place of the value in turn, and take the
// first that matches. This one finds the places that match all at once, from
// the value's end back: whether the pattern matches from an element and a
// place depends on the element it leads to and the next place alone, so the
// elements that match from one place are those that match from the next,
// shifted, where they accept the byte between. It takes a word operation for
// each 64 elements and byte of the value, where a try at each place takes a
// step for each element.
type segment struct {
	// at is each element's place in the pattern, in order. An element that
	// ends the segment is a star, or the pattern's end.
	at    []int
	stars []int
	ended int
	// edges are what the elements lead to, those of element i from first[i]
	// up to first[i+1].
	edges []segmentEdge
	first []int32
	// sets are the bytes of the edges of bracket expressions.
	sets []byteSet
	// present are the bytes of the value of.
	of      string
	present byteSet
	// next and ends are what read has yet to read and has read, and words and
	// held what matches works in, kept from one segment to the next.
	next        []reach
	ends        []classEnd
	words, held []uint64
	// looked is what the last read costs besides its elements, in steps.
	looked int
}

// segmentEdge is what an element leads to after some bytes.
type segmentEdge struct {
	to int
	// set is the bytes' index in sets, or one of the edge kinds below.
	set int32
	// b is the byte of a oneByte edge, in lower case when fold is set, which
	// takes both of its cases.
	b    byte
	fold bool
}

// The edges that need no set.
const (
	oneByte = -1 - iota
	// anyByte is a '?'.
	anyByte
	// anyCharacter is a '?' that uses up a character.
	anyCharacter
)

// reach is an element some byte leads to: its place, and the fewest bytes used
// up on the way.
type reach struct{ at, used int }

// element is what is at a place of a pattern: a star, the pattern's end, or
// what uses up a byte and leads on to the places after it.
type element struct {
	star, end bool
	// kind is oneByte, anyByte or anyCharacter, which lead to next, or 0 for
	// a bracket expression, whose ends are appended to the ones given.
	kind int32
	b    byte
	next int
}

// read makes s the segment at p, as far as v from n on can take it: a byte v
// does not hold leads nowhere, nor does one past v's length.
func (s *segment) read(p int, v string, n int, fold bool, at func(p int, ends []classEnd) (element, []classEnd)) {
	s.at, s.stars, s.edges, s.first, s.sets = s.at[:0], s.stars[:0], s.edges[:0], s.first[:0], s.sets[:0]
	size := len(v) - n
	s.looked = 0
	if s.of != v {
		s.of, s.present = v, bytesOf(v)
		s.looked = len(v) / 4
	}
	s.ended = -1
	s.next = append(s.next[:0], reach{at: p})
	for len(s.next) > 0 {
		from := s.next[0]
		s.next = slices.Delete(s.next, 0, 1)
		i := len(s.at)
		s.at, s.first = append(s.at, from.at), append(s.first, int32(len(s.edges))) //nolint:gosec // no more edges than the pattern has bytes
		var e element
		e, s.ends = at(from.at, s.ends[:0])
		switch {
		case e.star:
			s.stars = append(s.stars, i)
		case e.end:
			s.ended = i
		case from.used == size:
		case e.kind == oneByte && !s.present.has(e.b) && (!fold || !s.present.has(asciiUpper(e.b))):
		case e.kind != 0:
			s.edges = append(s.edges, segmentEdge{to: e.next, set: e.kind, b: e.b, fold: fold})
			s.reach(e.next, from.used+1)
		default:
			for _, end := range s.ends {
				for k := range end.set {
					end.set[k] &= s.present[k]
				}
				if end.set.empty() {
					continue
				}
				s.edges = append(s.edges, segmentEdge{to: end.to, set: int32(len(s.sets))}) //nolint:gosec // as above
				s.sets = append(s.sets, end.set)
				s.looked += setSteps
				s.reach(end.to, from.used+1)
			}
		}
	}
	s.first = append(s.first, int32(len(s.edges))) //nolint:gosec // as above
	for i := range s.edges {
		s.edges[i].to, _ = slices.BinarySearch(s.at, s.edges[i].to)
	}
}

func (s *segment) reach(at, used int) {
	i, found := slices.BinarySearchFunc(s.next, at, func(r reach, at int) int { return r.at - at })
	if found {
		s.next[i].used = min(s.next[i].used, used)
		return
	}
	s.next = slices.Insert(s.next, i, reach{at: at, used: used})
}

// takes is whether b leads along e.
func (s *segment) takes(e segmentEdge, b byte) bool {
	switch e.set {
	case oneByte:
		return b == e.b || e.fold && asciiLower(b) == e.b
	case anyByte, anyCharacter:
		return true
	}
	return s.sets[e.set].has(b)
}

// wordsAStep is how many words of a segment matches works on in the time a try
// takes for a step.
const wordsAStep = 5

// setSteps is how many steps of a try it costs to read an edge of a bracket
// expression, which up to 256 bytes may take.
const setSteps = 16

// readSteps is what it took to read s.
func (s *segment) readSteps() int { return readCost*len(s.at) + s.looked }

// passSteps is about how many steps it takes to read a segment of size elements,
// bracket expressions of a few members among them, and to match it at n places.
// For no value that a request's headers hold, 64 KiB at most, is it more than
// requestSteps, with three elements and three places for each byte as
// likeUnitsLong has them.
func passSteps(n, size int) int {
	return n/4 + (readCost+setSteps+8*memberSteps)*size + runSteps(n, size)
}

// runSteps is what is left of passSteps once the segment is read.
func runSteps(n, size int) int { return 512 + n*(1+size/64/wordsAStep) }

// price is runSteps for s as it was read: an edge that leads past the next
// element costs a step at each place, and an anyCharacter a second look at every
// element.
func (s *segment) price(n int) int {
	if s.matchesNothing() {
		n = 0
	}
	jumps, looks := 0, 1
	for i := range len(s.at) {
		for _, e := range s.edges[s.first[i]:s.first[i+1]] {
			switch {
			case e.set == anyCharacter:
				looks = 2
			case e.to != i+1:
				jumps++
			}
		}
	}
	return looks*runSteps(n, len(s.at)) + jumps*n
}

// matchesNothing is whether no byte of the value read leads on from the
// segment's start, which does not end it.
func (s *segment) matchesNothing() bool {
	return s.first[1] == 0 && s.ended != 0 && len(s.stars) == 0
}

// match finds the first place from n on, or n alone when once is set, from
// which the segment matches v, up to its end where the segment ends the
// pattern. It returns the place in the pattern of the star the match reaches,
// or -1 for the pattern's end, and the place in v. next is the place a try
// after the one at n starts from.
func (s *segment) match(v string, n int, once bool, next func(n int) int) (ok bool, star, end int) {
	if s.matchesNothing() {
		return false, -1, 0
	}
	matches := s.matches(v, n)
	if !slices.ContainsFunc(matches[n>>6:], func(w uint64) bool { return w != 0 }) {
		return false, -1, 0
	}
	for ; matches[n>>6]&(1<<(n&63)) == 0; n = next(n) {
		if once || n >= len(v) {
			return false, -1, 0
		}
	}
	for i := 0; ; {
		_, isStar := slices.BinarySearch(s.stars, i)
		switch {
		case isStar:
			return true, s.at[i], n
		case i == s.ended:
			return true, -1, n
		case n == len(v):
			return false, -1, 0
		}
		for _, e := range s.edges[s.first[i]:s.first[i+1]] {
			if s.takes(e, v[n]) {
				i = e.to
				if e.set == anyCharacter {
					_, w := utf8.DecodeRuneInString(v[n:])
					n += w
				} else {
					n++
				}
				break
			}
		}
	}
}

// matches is the set of the places of v from n on from which the segment
// matches, or, when it holds an anyCharacter, gets to v's end.
func (s *segment) matches(v string, n int) []uint64 {
	words := (len(s.at) + 63) / 64
	// Row row[b] of steps is the elements byte b leads from to the next one,
	// and jumps are the edges to any other.
	var row [256]int
	rows := 1
	for b := range 256 {
		if s.present.has(byte(b)) {
			row[b] = rows
			rows++
		}
	}
	// held[k&7] are the elements that match from place k, for the places up
	// to a character's length on.
	var held [2 * utf8.UTFMax][]uint64
	s.words = slices.Grow(s.words[:0], (rows+len(held)+2)*words)[:(rows+len(held)+2)*words]
	clear(s.words)
	free := s.words
	block := func(rows int) []uint64 {
		b := free[:rows*words]
		free = free[rows*words:]
		return b
	}
	steps, stars, wide := block(rows), block(1), block(1)
	for k := range held {
		held[k] = block(1)
	}
	type jump struct {
		segmentEdge
		from int
	}
	var jumps []jump
	hasWide := false
	for i := range len(s.at) {
		w, bit := i>>6, uint64(1)<<(i&63)
		for _, e := range s.edges[s.first[i]:s.first[i+1]] {
			switch {
			case e.set == anyCharacter:
				wide[w] |= bit
				hasWide = true
			case e.to != i+1:
				jumps = append(jumps, jump{segmentEdge: e, from: i})
			case e.set == oneByte:
				steps[row[e.b]*words+w] |= bit
				if e.fold {
					steps[row[asciiUpper(e.b)]*words+w] |= bit
				}
			default:
				set := s.present
				if e.set != anyByte {
					for k := range set {
						set[k] = s.sets[e.set][k]
					}
				}
				for k, set := range set {
					for ; set != 0; set &= set - 1 {
						steps[row[k<<6+bits.TrailingZeros64(set)]*words+w] |= bit
					}
				}
			}
		}
	}
	// Row 0 is the bytes v does not hold.
	clear(steps[:words])
	for _, i := range s.stars {
		stars[i>>6] |= 1 << (i & 63)
	}
	last := held[len(v)&7]
	copy(last, stars)
	if s.ended >= 0 {
		last[s.ended>>6] |= 1 << (s.ended & 63)
	}
	if hasWide {
		// Amazon S3's matching ends at the first try that gets to the value's
		// end, though in a value that is not UTF-8 a later one could match. Each
		// element therefore holds there, and match refuses such a try.
		for w := range last {
			last[w] = math.MaxUint64
		}
	}
	s.held = slices.Grow(s.held[:0], len(v)>>6+1)[:len(v)>>6+1]
	clear(s.held)
	matches := s.held
	matches[len(v)>>6] |= last[0] & 1 << (len(v) & 63)
	for k := len(v) - 1; k >= n; k-- {
		after, now := held[(k+1)&7], held[k&7]
		copy(now, stars)
		shift(now, after, steps[row[v[k]]*words:][:words])
		if hasWide {
			_, size := utf8.DecodeRuneInString(v[k:])
			shift(now, held[(k+size)&7], wide)
		}
		for _, j := range jumps {
			if after[j.to>>6]&(1<<(j.to&63)) != 0 && s.takes(j.segmentEdge, v[k]) {
				now[j.from>>6] |= 1 << (j.from & 63)
			}
		}
		matches[k>>6] |= now[0] & 1 << (k & 63)
	}
	return matches
}

// shift adds to now the elements of step the next of which is in after.
func shift(now, after, step []uint64) {
	after, step = after[:len(now)], step[:len(now)]
	for w := range len(now) - 1 {
		now[w] |= (after[w]>>1 | after[w+1]<<63) & step[w]
	}
	w := len(now) - 1
	now[w] |= after[w] >> 1 & step[w]
}

// matchLong matches the segment at p of the reader's pattern as fnmatch does,
// from the first place of v from n on that it matches from, or from n alone
// when once is set. It returns the star the match reaches, or -1 at the
// pattern's end, and the place in v.
func (r *classReader) matchLong(v string, p, n int, once bool) (ok bool, star, end int) {
	s := r.t.workspace().segment()
	s.read(p, v, n, r.fold, func(p int, ends []classEnd) (element, []classEnd) {
		c := r.at(p)
		p++
		switch c {
		case 0:
			return element{end: true}, ends
		case '*':
			return element{star: true}, ends
		case '?':
			return element{kind: anyByte, next: p}, ends
		case '[':
			return element{}, r.class(ends, p)
		case '\\':
			if c = r.at(p); c == 0 {
				return element{}, ends
			}
			p++
		}
		return element{kind: oneByte, b: r.lower(c), next: p}, ends
	})
	r.t.work.budget.spend(s.readSteps())
	if !r.t.work.budget.affords(s.price(len(v) - n)) {
		return false, -1, 0
	}
	r.t.work.walked += len(s.at) * (1 + (len(v)-n)/64)
	return s.match(v, n, once, func(n int) int { return n + 1 })
}

// afterStars is the place of the first byte from p on that is not a star.
func (t *text) afterStars(p int) int {
	for p < t.end && t.at(p) == '*' {
		t.workspace().walk()
		p++
		if v := t.held(); v != nil {
			p = max(p, t.base+min(v.notStar(), len(t.cur)))
		}
	}
	return p
}

// likeLong matches the segment of d at p as amazonLike does, from the first
// character of v from place n on that it matches from. It returns the star the
// match reaches, or -1 at d's end, and the place in v.
func likeLong(v string, d *text, p, n int) (ok bool, star, end int) {
	s := d.workspace().segment()
	s.read(p, v, n, false, func(p int, ends []classEnd) (element, []classEnd) {
		if p == d.end {
			return element{end: true}, ends
		}
		switch c := d.at(p); c {
		case '*':
			return element{star: true}, ends
		case '?':
			return element{kind: anyCharacter, next: p + 1}, ends
		default:
			return element{kind: oneByte, b: c, next: p + 1}, ends
		}
	})
	d.work.budget.spend(s.readSteps())
	if !d.work.budget.affords(s.price(len(v) - n)) {
		return false, -1, 0
	}
	return s.match(v, n, false, func(n int) int {
		_, size := utf8.DecodeRuneInString(v[n:])
		return n + size
	})
}

// unitBytes is how many bytes stand for a UTF-16 unit in likeUnitsLong, whose
// segments take a value of bytes.
const unitBytes = 3

// unitSteps is how many steps it costs to write a byte's unit as unitBytes.
const unitSteps = 4

func unitByte(u rune, i int) byte { return byte(u >> (8 * i)) } //nolint:gosec // the i-th byte of u

// unitText is a value of the request as likeUnitsLong matches it, kept from one
// pattern to the next.
type unitText struct {
	of    string
	bytes string
	// at is each unit's place in of.
	at []unitAt
}

func (u *unitText) set(v *text) {
	if u.of == v.cur {
		return
	}
	u.of, u.at = v.cur, u.at[:0]
	b := make([]byte, 0, len(v.cur)*unitBytes)
	for p := (unitAt{}); p.at < v.end; {
		u.at = append(u.at, p)
		var x rune
		x, p = p.read(v)
		for i := range unitBytes {
			b = append(b, unitByte(x, i))
		}
	}
	u.bytes = string(b)
}

func (u unitAt) compare(v unitAt) int {
	if c := u.at - v.at; c != 0 || u.low == v.low {
		return c
	}
	if v.low {
		return -1
	}
	return 1
}

// likeUnitsLong is likeLong for amazonLikeUnits, from the unit at from. star is
// the place after the star the match reaches, when more is set.
func likeUnitsLong(v, d *text, p, from unitAt) (ok, more bool, star, end unitAt) {
	s, units := d.workspace().segment(), d.work.units
	if units == nil {
		units = new(unitText)
		d.work.units = units
	}
	if units.of != v.cur {
		d.work.budget.spend(unitSteps * len(v.cur))
	}
	units.set(v)
	start, _ := slices.BinarySearchFunc(units.at, from, unitAt.compare)
	// A place in the segment is a unit's in d, and one of its bytes.
	place := func(u unitAt) int {
		if u.low {
			return u.at*8 + 4
		}
		return u.at * 8
	}
	unit := func(p int) unitAt { return unitAt{at: p / 8, low: p%8 >= 4} }
	s.read(place(p), units.bytes, start*unitBytes, false, func(p int, ends []classEnd) (element, []classEnd) {
		u, i := unit(p), p%4
		if u.at == d.end {
			return element{end: true}, ends
		}
		y, next := u.read(d)
		e := element{kind: oneByte, b: unitByte(y, i), next: p + 1}
		if i == unitBytes-1 {
			e.next = place(next)
		}
		switch y {
		case '*':
			return element{star: true}, ends
		case '?':
			e.kind = anyByte
		}
		return e, ends
	})
	d.work.budget.spend(s.readSteps())
	if !d.work.budget.affords(s.price(len(units.bytes) - start*unitBytes)) {
		return false, false, star, end
	}
	ok, at, n := s.match(units.bytes, start*unitBytes, false, func(n int) int { return n + unitBytes })
	if !ok || at < 0 {
		return ok, false, star, end
	}
	_, star = unit(at).read(d)
	if n == len(units.bytes) {
		return true, true, star, unitAt{at: v.end}
	}
	return true, true, star, units.at[n/unitBytes]
}

func asciiUpper(c byte) byte {
	if 'a' <= c && c <= 'z' {
		return c - 'a' + 'A'
	}
	return c
}
