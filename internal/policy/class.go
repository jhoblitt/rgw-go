package policy

import (
	"iter"
	"math"
	"math/bits"
	"slices"
	"strings"
)

// byteSet is a set of byte values.
type byteSet [4]uint64

func (s *byteSet) has(b byte) bool { return s[b>>6]&(1<<(b&63)) != 0 }

func (s *byteSet) add(b byte) { s[b>>6] |= 1 << (b & 63) }

func (s *byteSet) empty() bool { return *s == byteSet{} }

func (s *byteSet) full() bool {
	return *s == byteSet{math.MaxUint64, math.MaxUint64, math.MaxUint64, math.MaxUint64}
}

// less is s without the bytes of o.
func (s *byteSet) less(o *byteSet) byteSet {
	return byteSet{s[0] &^ o[0], s[1] &^ o[1], s[2] &^ o[2], s[3] &^ o[3]}
}

func (s *byteSet) addAll(o *byteSet) {
	for i := range s {
		s[i] |= o[i]
	}
}

// all are the bytes of s, in order.
func (s *byteSet) all() iter.Seq[byte] {
	return func(yield func(byte) bool) {
		for i, w := range s {
			for ; w != 0; w &= w - 1 {
				if !yield(byte(i<<6 + bits.TrailingZeros64(w))) { //nolint:gosec // below 256
					return
				}
			}
		}
	}
}

// byteRange is the bytes from lo to hi, or, when fold, the bytes whose
// lower case is one of them.
func byteRange(lo, hi byte, fold bool) byteSet {
	var s byteSet
	for i := range s {
		first, last := max(int(lo), i*64), min(int(hi), i*64+63)
		if first <= last {
			s[i] = math.MaxUint64 >> (63 - (last - first)) << (first & 63)
		}
	}
	if fold {
		// A to Z are the bits 1 to 26 of the second word, a to z 33 to 58.
		const upper = 0x07FFFFFE
		s[1] = s[1]&^upper | s[1]>>32&upper
	}
	return s
}

// bytesOf is the bytes of v.
func bytesOf(v string) byteSet {
	var in [256]bool
	for i := range len(v) {
		in[v[i]] = true
	}
	var s byteSet
	for b, ok := range in {
		if ok {
			s.add(byte(b)) //nolint:gosec // below 256
		}
	}
	return s
}

// ctypeSets are the bytes of each class isCType knows.
var ctypeSets = func() map[string]*byteSet {
	sets := make(map[string]*byteSet)
	for _, name := range []string{
		"alnum", "alpha", "blank", "cntrl", "digit", "graph",
		"lower", "print", "punct", "space", "upper", "xdigit",
	} {
		sets[name] = new(byteSet)
		for b := range 256 {
			if member, _ := isCType(name, byte(b)); member {
				sets[name].add(byte(b))
			}
		}
	}
	return sets
}()

// classReader answers for a pattern's bracket expressions as
// fnmatcher.bracket does, but for every byte value in one walk of each. A walk
// goes from member to member, and what lies ahead of a place does not depend on
// the way there, so a walk remembers what it did for the next one, which may
// cover the same text: an expression that never closes is an ordinary '[', and
// the next one may start inside it.
//
// A walk takes a step for each member of the part of the text it starts in, and
// for each member of the policy's own text and of values shorter than
// minReplay. A longer value of the request takes it a few steps: one for the
// members it can be read as by itself, and one for each member that reads past
// its end, which only those in its last bytes do and one whose class name is
// still open there. A walk stops after at most every steps in text an earlier
// walk has covered. A table is kept for each every steps in text no walk has
// covered before, so the tables together take about two bytes for each byte of
// the policy: a variable is no shorter than its value's steps.
type classReader struct {
	t *text
	// end is where the pattern ends: its first NUL, or the text's end.
	end  int
	fold bool
	// every is how many steps of a walk lie between two places it remembers.
	every int
	// far is the furthest place read.
	far int
	// skips and tables are what the walks remember: where the rest of an
	// expression is left, and what one answers for each byte, in order.
	skips  []skipPoint
	tables []tablePoint
	// dots are the searches for ".]", in order.
	dots []dotSearch
	// The rest is what a walk works in.
	found []classHit
	hits  []classHit
	marks []classMark
	stops []int
}

// checkEvery is classReader's every: often enough to bound what is walked again,
// and seldom enough that a short expression remembers nothing.
const checkEvery = 1024

// classFailed is where a pattern goes on after a byte it does not match.
const classFailed = -1

type skipPoint struct{ at, end int }

type tablePoint struct {
	at    int
	table *classTable
}

// dotSearch is a search for ".]": the first from any place from from up to dot
// is at dot.
type dotSearch struct{ from, dot int }

// classTable is what an expression's members from one of them on match.
type classTable struct {
	// members are the bytes a member matches, and next the place after the
	// first that matches each.
	members byteSet
	next    [256]int
	classEnding
}

// classEnding is how a walk of an expression ended.
type classEnding struct {
	stop classStop
	// at is the place after the ']' of an expression that closed, or the place
	// a walk that goes on got to.
	at int
}

// classStop is how a walk of an expression ends, or that it has not.
type classStop uint8

const (
	// classGoesOn is a walk with members ahead of it, which it had no byte
	// left to look for in.
	classGoesOn classStop = iota
	// classCloses is a walk that reached the expression's ']'.
	classCloses
	// classRefuses is a malformed expression, which fails the match.
	classRefuses
	// classEnds is a walk that reached the pattern's end.
	classEnds
)

// classHit is bytes a member matches and none before it does, and the place
// after the member.
type classHit struct {
	set  byteSet
	next int
}

// classMark is a place a walk is to remember, and how many of its hits came
// before.
type classMark struct{ at, hits int }

// replayKey is a walk's way into a value of the request: the offset it
// entered at, and whether it folds case.
type replayKey struct {
	from int
	fold bool
}

// replay is what a walk does in a value of the request, all the way through it:
// the members it meets, at offsets in the value, and the offset it gets to,
// where the next step reads past the value or ends the walk.
type replay struct {
	hits []classHit
	to   int
}

func newClassReader(t *text, fold bool) *classReader {
	r := new(classReader)
	r.set(t, fold)
	return r
}

// set makes r a reader of t, in the memory it has.
func (r *classReader) set(t *text, fold bool) {
	end := t.index(t.lo, 0)
	if end < 0 {
		end = t.end
	}
	*r = classReader{
		t: t, end: end, fold: fold, every: checkEvery,
		skips: r.skips[:0], tables: r.tables[:0], dots: r.dots[:0],
		found: r.found[:0], hits: r.hits[:0], marks: r.marks[:0], stops: r.stops[:0],
	}
}

// reset drops what r holds of a pattern, and the memory of a long one.
func (r *classReader) reset() {
	r.t = nil
	clear(r.tables[:cap(r.tables)])
	if max(cap(r.skips), cap(r.tables), cap(r.dots), cap(r.hits), cap(r.marks), cap(r.stops)) > maxKept {
		*r = classReader{}
	}
}

func (r *classReader) at(i int) byte {
	r.far = max(r.far, i)
	if i >= r.end {
		return 0
	}
	return r.t.at(i)
}

func (r *classReader) lower(c byte) byte {
	if r.fold {
		return asciiLower(c)
	}
	return c
}

// classEnd is a set of bytes an element matches, and where the pattern goes on
// after them.
type classEnd struct {
	set byteSet
	to  int
}

// class appends to ends what the expression whose '[' is just before p
// matches.
func (r *classReader) class(ends []classEnd, p int) []classEnd {
	first := p
	not := r.at(p) == '!' || r.at(p) == '^'
	if not {
		first++
	}
	members, ending := r.walk(first)
	others := byteRange(0, 255, false)
	others = others.less(&members)
	switch ending.stop {
	case classCloses:
		if not {
			return append(ends, classEnd{set: others, to: ending.at})
		}
	case classEnds:
		// One that never closes is an ordinary '['.
		if others.has('[') {
			var bracket byteSet
			bracket.add('[')
			ends = append(ends, classEnd{set: bracket, to: p})
		}
	}
	if not {
		return ends
	}
	from := len(ends)
	// The ends are found from the last member back, so that each walk stops
	// at the next one's.
	known := skipPoint{at: -1}
	for _, m := range slices.Backward(r.found) {
		known = skipPoint{at: m.next, end: r.skip(m.next, known)}
		if known.end == classFailed {
			continue
		}
		i := slices.IndexFunc(ends[from:], func(e classEnd) bool { return e.to == known.end })
		if i < 0 {
			i = len(ends) - from
			ends = append(ends, classEnd{to: known.end})
		}
		ends[from+i].set.addAll(&m.set)
	}
	return ends
}

// walk goes over an expression from its first member, at h, where a ']' is a
// member, until each byte has one or the expression ends. It leaves the members
// that matched in found, in order, and returns the bytes they match.
func (r *classReader) walk(h int) (members byteSet, ending classEnding) {
	r.found, r.hits, r.marks = r.found[:0], r.hits[:0], r.marks[:0]
	// seen are the bytes matched since the last mark.
	var seen byteSet
	note := func(set byteSet, next int) {
		if s := set.less(&seen); !s.empty() {
			seen.addAll(&s)
			r.hits = append(r.hits, classHit{set: s, next: next})
		}
		if s := set.less(&members); !s.empty() {
			members.addAll(&s)
			r.found = append(r.found, classHit{set: s, next: next})
		}
	}
	// tail is what follows the last mark's hits.
	var tail *classTable
	var in textSpan
	point, _ := slices.BinarySearchFunc(r.tables, h, func(p tablePoint, h int) int { return p.at - h })
	for steps := 1; ; steps++ {
		if steps > 1 {
			if members.full() {
				ending = classEnding{stop: classGoesOn, at: h}
				break
			}
			for point < len(r.tables) && r.tables[point].at < h {
				point++
			}
			if point < len(r.tables) && r.tables[point].at == h {
				known := r.tables[point].table
				if known.stop != classGoesOn {
					tail, ending = known, known.classEnding
					known.each(&members, note)
					break
				}
				known.each(nil, note)
				h, in = known.at, textSpan{}
				continue
			}
			if r.at(h) == ']' {
				ending = classEnding{stop: classCloses, at: h + 1}
				break
			}
		}
		r.t.workspace().walked++
		if p := r.replay(h, &in); p != nil {
			for _, m := range p.hits {
				note(m.set, in.start+m.next)
			}
			h = in.start + p.to
		} else {
			r.far = h
			set, next, stop := r.member(h)
			if stop != classGoesOn {
				ending.stop = stop
				break
			}
			note(set, next)
			h = next
			if r.far >= in.end {
				// The value may be replayed from here on.
				in = textSpan{start: h, end: h}
			}
		}
		if steps%r.every == 0 {
			r.marks = append(r.marks, classMark{at: h, hits: len(r.hits)})
			seen = byteSet{}
		}
	}
	r.keep(tail, ending)
	return members, ending
}

// keep remembers the tables of the marks of a walk, each made from the one after
// it. tail is the table the walk ended at, nil when there was none.
func (r *classReader) keep(tail *classTable, ending classEnding) {
	to := len(r.hits)
	for _, m := range slices.Backward(r.marks) {
		t := &classTable{classEnding: ending}
		if tail != nil {
			*t = *tail
		}
		for _, hit := range r.hits[m.hits:to] {
			for b := range hit.set.all() {
				t.next[b] = hit.next
			}
			t.members.addAll(&hit.set)
		}
		tail, to = t, m.hits
		i, found := slices.BinarySearchFunc(r.tables, m.at, func(p tablePoint, h int) int { return p.at - h })
		// A walk must not go on from a place to the same one.
		if !found && (ending.stop != classGoesOn || ending.at != m.at) {
			r.tables = slices.Insert(r.tables, i, tablePoint{at: m.at, table: t})
		}
	}
}

// each gives the members of t to note, less the bytes of but.
func (t *classTable) each(but *byteSet, note func(set byteSet, next int)) {
	members := t.members
	if but != nil {
		members = members.less(but)
	}
	var set byteSet
	last := classFailed
	for b := range members.all() {
		if t.next[b] != last && !set.empty() {
			note(set, last)
			set = byteSet{}
		}
		last = t.next[b]
		set.add(b)
	}
	if !set.empty() {
		note(set, last)
	}
}

// skip is where the pattern goes on after an expression, one of whose members
// matched, h being the place after that member; classFailed for one that
// fails the match. known is a place whose answer the caller has.
func (r *classReader) skip(h int, known skipPoint) int {
	r.stops = r.stops[:0]
	var in textSpan
	end := classFailed
	point, _ := slices.BinarySearchFunc(r.skips, h, func(p skipPoint, h int) int { return p.at - h })
	for steps := 1; ; steps++ {
		if h == known.at {
			end = known.end
			break
		}
		for point < len(r.skips) && r.skips[point].at < h {
			point++
		}
		if point < len(r.skips) && r.skips[point].at == h {
			end = r.skips[point].end
			break
		}
		r.t.workspace().walked++
		if to := r.leaves(h, &in); to != h {
			h = to
		} else {
			r.far = h
			next, stop := r.pass(h)
			if stop == classCloses {
				end = next
			}
			if stop != classGoesOn {
				break
			}
			h = next
			if r.far >= in.end {
				in = textSpan{}
			}
		}
		if steps%r.every == 0 {
			r.stops = append(r.stops, h)
		}
	}
	for _, h := range r.stops {
		if i, found := slices.BinarySearchFunc(r.skips, h, func(p skipPoint, h int) int { return p.at - h }); !found {
			r.skips = slices.Insert(r.skips, i, skipPoint{at: h, end: end})
		}
	}
	return end
}

// textSpan is the part of a text a walk is in.
type textSpan struct{ start, end int }

// minReplay is the length of a value worth remembering a walk of.
const minReplay = 16

// value is the request's value h is in, when it is long enough, whole and
// before the pattern's end, and in was not set to it yet, which it then is.
func (r *classReader) value(h int, in *textSpan) *requestValue {
	if len(r.t.parts) == 0 || h >= r.end || h >= in.start && h < in.end {
		return nil
	}
	r.t.at(h)
	*in = textSpan{start: r.t.base, end: r.t.base + len(r.t.cur)}
	v := r.t.parts[r.t.part].v
	if v == nil || len(v.s) < minReplay || len(r.t.cur) < len(v.s) || in.end > r.end {
		return nil
	}
	return v
}

// replay is what a walk of members does from h on in a value of the request,
// when h is the walk's first place in it and the walk came from before it, or
// starts at its first byte. A step leaves the text before a value for one of a
// few offsets in it: up to six bytes in, or after its first ":]". So a value has
// few replays, however many expressions start inside it.
func (r *classReader) replay(h int, in *textSpan) *replay {
	starts := in.end == 0
	v := r.value(h, in)
	if v == nil || starts && h != in.start {
		return nil
	}
	key := replayKey{from: h - in.start, fold: r.fold}
	p := v.replays[key]
	if p == nil {
		p = r.record(h, *in)
		if v.replays == nil {
			v.replays = make(map[replayKey]*replay)
		}
		v.replays[key] = p
	}
	if p.to == key.from {
		return nil
	}
	return p
}

// record walks the members of the value in from h on, as far as a step reads
// nothing past it.
func (r *classReader) record(h int, in textSpan) *replay {
	p := new(replay)
	var seen byteSet
	for first := true; ; first = false {
		p.to = h - in.start
		if h == in.end || !first && r.at(h) == ']' {
			return p
		}
		r.t.work.walked++
		r.far = h
		set, next, stop := r.member(h)
		if stop != classGoesOn || r.far >= in.end {
			return p
		}
		if set = set.less(&seen); !set.empty() {
			seen.addAll(&set)
			p.hits = append(p.hits, classHit{set: set, next: next - in.start})
		}
		h = next
	}
}

// leaves is the place skip gets to from h on in a value of the request, where
// the next step reads past the value or ends the walk; h itself when h is in
// none, or in had been set to it. A value remembers the answer for each place
// on the way, so no place of it is walked twice.
func (r *classReader) leaves(h int, in *textSpan) int {
	v := r.value(h, in)
	if v == nil {
		return h
	}
	if len(v.leaves) == 0 {
		v.leaves = slices.Grow(v.leaves, len(v.s))[:len(v.s)]
		clear(v.leaves)
	}
	pass := func(h int) int {
		r.t.work.walked++
		r.far = h
		next, stop := r.pass(h)
		if stop != classGoesOn || r.far >= in.end {
			return h
		}
		return next
	}
	// An offset is kept with one added, so that none is 0.
	to := h
	for to < in.end {
		if known := v.leaves[to-in.start]; known != 0 {
			to = in.start + int(known) - 1
			break
		}
		next := pass(to)
		if next == to {
			break
		}
		to = next
	}
	for i := h; i < to && v.leaves[i-in.start] == 0; i = pass(i) {
		v.leaves[i-in.start] = int32(to - in.start + 1) //nolint:gosec // a header is shorter
	}
	return to
}

// member is a turn of fnmatcher.bracket's loop at the member at h: the bytes
// it matches, and the place after it, from which either walk goes on.
func (r *classReader) member(h int) (set byteSet, next int, stop classStop) {
	c, p := r.at(h), h+1
	switch {
	case c == 0:
		return set, 0, classEnds
	case c == '\\':
		if c = r.at(p); c == 0 {
			return set, 0, classRefuses
		}
		p++
	case c == '[' && r.at(p) == ':':
		name, next, state := r.className(p)
		switch state {
		case classTooLong:
			return set, 0, classRefuses
		case classClosed:
			s := ctypeSets[string(name.b[:name.n])]
			if s == nil {
				return set, 0, classRefuses
			}
			return *s, next, classGoesOn
		}
	case c == '[' && r.at(p) == '=':
		if x := r.at(p + 1); x != 0 && r.at(p+2) == '=' && r.at(p+3) == ']' {
			set.add(x)
			return set, p + 4, classGoesOn
		}
	case c == '[' && r.at(p) == '.':
		sym, ok := r.symbol(p)
		if !ok {
			return set, 0, classRefuses
		}
		p += 4
		if r.at(p) != '-' {
			set.add(sym)
			return set, p, classGoesOn
		}
		if r.at(p+1) == ']' {
			// Neither a range nor, to glibc, a member.
			return set, p, classGoesOn
		}
		return r.rangeFrom(sym, p+1)
	}
	c = r.lower(c)
	if r.at(p) == '-' && r.at(p+1) != ']' {
		return r.rangeFrom(c, p+1)
	}
	return byteRange(c, c, r.fold), p, classGoesOn
}

// rangeFrom is a range from lo, p after its '-'. One the pattern ends in
// fails the match.
func (r *classReader) rangeFrom(lo byte, p int) (set byteSet, next int, stop classStop) {
	hi := r.at(p)
	p++
	if hi == '[' && r.at(p) == '.' {
		sym, ok := r.symbol(p)
		if !ok {
			return set, 0, classRefuses
		}
		return byteRange(lo, sym, r.fold), p + 4, classGoesOn
	}
	if hi == '\\' {
		hi = r.at(p)
		p++
	}
	if hi == 0 {
		return set, 0, classRefuses
	}
	return byteRange(lo, r.lower(hi), r.fold), p, classGoesOn
}

// symbol reads a [.x.], p at its first '.', as fnmatcher.collatingSymbol.
func (r *classReader) symbol(p int) (sym byte, ok bool) {
	sym = r.at(p + 1)
	return sym, sym != 0 && r.at(p+2) == '.' && r.at(p+3) == ']'
}

// className is fnmatcher.className.
func (r *classReader) className(p int) (name ctypeName, next, state int) {
	n := r.nameBytes(p+1, charClassMaxLength)
	if n == charClassMaxLength {
		return name, 0, classTooLong
	}
	end := p + 1 + n
	if r.at(end) != ':' || r.at(end+1) != ']' {
		return name, 0, classUnclosed
	}
	for i := range min(n, len(name.b)) {
		name.add(r.at(p + 1 + i))
	}
	return name, end + 2, classClosed
}

// nameBytes is how many bytes from p on, up to most, a class's name may hold. It
// passes the rest of a request's value at once where all of it is such bytes, as
// a name left open in a value is read for each copy of the value.
func (r *classReader) nameBytes(p, most int) int {
	q := p
	for q < p+most {
		if !nameByte(r.at(q)) {
			return q - p
		}
		r.t.work.walked++
		if v := r.t.held(); v != nil && q-r.t.base >= v.nameTail() {
			q = r.t.base + len(r.t.cur)
		} else {
			q++
		}
	}
	return most
}

// nameByte is whether glibc reads c as part of a class's name.
func nameByte(c byte) bool { return c >= 'a' && c < 'z' }

// pass is a turn of fnmatcher.skip's loop at h.
func (r *classReader) pass(h int) (next int, stop classStop) {
	c, p := r.at(h), h+1
	switch {
	case c == ']':
		return p, classCloses
	case c == 0:
		return 0, classRefuses
	case c == '\\':
		if r.at(p) == 0 {
			return 0, classRefuses
		}
		return p + 1, classGoesOn
	case c == '[' && r.at(p) == ':':
		n := r.nameBytes(p+1, charClassMaxLength-1)
		if n == charClassMaxLength-1 {
			return 0, classRefuses
		}
		if end := p + 1 + n; r.at(end) == ':' && r.at(end+1) == ']' {
			return end + 2, classGoesOn
		}
		return p, classGoesOn
	case c == '[' && r.at(p) == '=':
		if r.at(p+1) == 0 || r.at(p+2) != '=' || r.at(p+3) != ']' {
			return 0, classRefuses
		}
		return p + 4, classGoesOn
	case c == '[' && r.at(p) == '.':
		q := r.dotClose(p + 1)
		if q == r.end {
			return 0, classRefuses
		}
		return q + 2, classGoesOn
	}
	return p, classGoesOn
}

// dotClose is the place of the first ".]" at or after p, or the pattern's end.
// Each place is searched once.
func (r *classReader) dotClose(p int) int {
	i, found := slices.BinarySearchFunc(r.dots, p, func(d dotSearch, p int) int { return d.from - p })
	if !found && i > 0 && p <= r.dots[i-1].dot {
		i, found = i-1, true
	}
	if !found {
		to := r.end
		if i < len(r.dots) {
			to = r.dots[i].from
		}
		switch dot := r.findDot(p, to); {
		case dot < to || i == len(r.dots):
			r.dots = slices.Insert(r.dots, i, dotSearch{from: p, dot: dot})
		default:
			r.dots[i].from = p
		}
	}
	dot := r.dots[i].dot
	r.far = max(r.far, min(dot+1, r.end))
	return dot
}

// findDot is the first ".]" from p on whose '.' is before to, or to.
func (r *classReader) findDot(p, to int) int {
	for p < to {
		r.t.at(p)
		cur, base := r.t.cur, r.t.base
		var i int
		if v := r.t.value(p); v != nil {
			i = v.dotClose()
		} else {
			i = strings.Index(cur[p-base:], ".]")
			if i >= 0 {
				i += p - base
			}
		}
		if i >= 0 && base+i+1 < r.end {
			return min(base+i, to)
		}
		p = base + len(cur)
		if cur[len(cur)-1] == '.' && p < r.end && r.t.at(p) == ']' {
			return min(p-1, to)
		}
	}
	return to
}
