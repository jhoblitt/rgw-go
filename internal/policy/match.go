package policy

import (
	"math"
	"strings"
	"sync"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// MatchWildcards is match_wildcards
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_string.cc#L7-L22):
// fnmatch(3) with no flags, or FNM_CASEFOLD when caseInsensitive is set.
// Without FNM_PATHNAME and FNM_PERIOD, * matches any run of bytes, '/' and
// a leading '.' included; ? matches one byte; [...] is a class with ranges,
// a leading ! or ^ negating it; and \ escapes the byte after it.
// match_wildcards hands fnmatch std::string::data(), so each string ends at
// its first NUL.
func MatchWildcards(pattern, input string, caseInsensitive bool) bool {
	return (*meter)(nil).wildcards(pattern, input, caseInsensitive)
}

// wildcards is MatchWildcards within m.
func (m *meter) wildcards(pattern, input string, caseInsensitive bool) bool {
	if m.refuses() {
		return false
	}
	f := fnmatcher{pattern: rgwtext.CString(pattern), input: rgwtext.CString(input), fold: caseInsensitive, budget: m}
	matches := f.match()
	if f.work != nil {
		f.work.reset()
		matchWorkPool.Put(f.work)
	}
	m.spend(pairSteps(len(pattern)+len(input)) + f.owes())
	return matches
}

// matchWorkPool holds the matchWork of patterns that no condition's texts hold.
var matchWorkPool = sync.Pool{New: func() any { return new(matchWork) }}

// maxJoined is the length up to which a pattern held in parts is joined to be
// matched. A condition's values are joined one at a time, in one place.
const maxJoined = 1 << 17

// matchText is MatchWildcards for a pattern held in parts.
func matchText(pattern *text, input string, caseInsensitive bool) bool {
	input = rgwtext.CString(input)
	// Where the bracket expressions of a request's value end is remembered beside
	// it. One that has none is matched faster as a string, and no try of it goes
	// further than the input's bytes do.
	if s, ok := pattern.whole(); ok && (pattern.held() == nil || pattern.held().indexByte('[') < 0) {
		m := fnmatcher{pattern: rgwtext.CString(s), input: input, fold: caseInsensitive, work: pattern.work, budget: pattern.budget()}
		matches := m.match()
		if pattern.work != nil {
			pattern.work.walked += m.steps
			m.budget.spend(byteSearchSteps(len(s)) + m.owes())
		}
		return matches
	}
	eq := func(a, b string) bool { return a == b }
	if caseInsensitive {
		eq = rgwtext.EqualFold
	}
	rest, n, ok := pattern.afterLiteral(input, fnmatchSpecial, eq)
	if !ok {
		return false
	}
	pattern, input = rest, input[n:]
	m := fnmatcher{input: input, fold: caseInsensitive, work: pattern.work, src: pattern, inParts: true, budget: pattern.budget()}
	matches := m.match()
	pattern.workspace().walked += m.steps
	m.budget.spend(m.owes())
	return matches
}

// fnmatchSpecial is the first byte of s that fnmatch does not match with itself
// alone, or -1.
func fnmatchSpecial(s string) int { return firstOf(s, "*?[\\\x00") }

// firstOf is the first byte of s that is one of a few, or -1. It looks for each
// in turn, since a condition may have nothing else to do with a long value.
func firstOf(s, few string) int {
	first := -1
	for i := range len(few) {
		if j := strings.IndexByte(s, few[i]); j >= 0 {
			first, s = j, s[:j]
		}
	}
	return first
}

// fnmatcher is the single-byte internal_fnmatch of glibc 2.34
// (posix/fnmatch_loop.c), the fnmatch in radosgw's el9 container images, as
// it runs in radosgw: in the C locale, which radosgw never leaves, so a byte
// is a character, tolower(3) folds ASCII only, a range compares byte values
// and a collating symbol or equivalence class names a single byte; and
// without POSIXLY_CORRECT in the environment, so ^ negates a class as ! does.
//
// It takes a try at each place of the input for what follows a star, as
// glibc does, which a pattern can make cost its length for each byte of the
// input. Once the tries have taken more than a few steps, it looks for a way
// that costs less and gives the same answer: segmentSize tells whether the
// pattern can match at one place alone or at none, or is bytes to search for,
// and classReader.matchLong takes over from tries that have cost as much as it.
type fnmatcher struct {
	// pattern ends at its first NUL, past which the matcher never reads.
	pattern string
	input   string
	fold    bool
	// steps are the bytes of pattern the tries walked, and limit how many
	// there may be up to the next star, or 0 for no limit.
	steps, limit int
	// skipped are the bytes of input searched for one that a try may start at,
	// and searches the steps it took to look for a segment, and to measure it.
	// budget is what the match may cost, and paid how much it has spent of that.
	skipped, searches, paid int
	budget                  *meter
	// cut is the element at which a try that the limit ended goes on, and short
	// whether the limit ended the walk of a bracket expression.
	cut   int
	short bool
	long  *classReader
	work  *matchWork
	// src, when set, is the text the pattern was joined from. While inParts is
	// set, pattern is only the part of it last read, whose first byte is at base.
	src     *text
	inParts bool
	base    int
	// walks, when set, is where the walks of pattern are remembered from
	// one input to the next.
	walks *patternWalks
}

// owes is how many steps the match has taken and not spent yet, but for
// matchLong's, which spends its own.
func (m *fnmatcher) owes() int {
	took := m.steps + byteSearchSteps(m.skipped) + m.searches
	owed := took - m.paid
	m.paid = took
	return owed
}

// charClassMaxLength is glibc's CHARCLASS_NAME_MAX, which bounds a [:name:].
const charClassMaxLength = 2048

// ctypeName is the name of a [:name:], cut one byte past "xdigit", the longest
// isCType knows.
type ctypeName struct {
	b [len("xdigit") + 1]byte
	n int
}

func (n *ctypeName) add(c byte) {
	if n.n < len(n.b) {
		n.b[n.n] = c
		n.n++
	}
}

// at is the pattern byte at i, NUL at and past the end as in a C string.
func (m *fnmatcher) at(i int) byte {
	if j := i - m.base; uint(j) < uint(len(m.pattern)) {
		return m.pattern[j]
	}
	return m.past(i)
}

// past is at for a byte outside pattern, which it moves to the byte's part.
func (m *fnmatcher) past(i int) byte {
	if !m.inParts {
		return 0
	}
	c := m.src.at(m.src.lo + i)
	m.pattern, m.base = m.src.cur, m.src.base-m.src.lo
	return c
}

// lower is fnmatch's FOLD.
func (m *fnmatcher) lower(c byte) byte {
	if m.fold && 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// tryBudget is how many steps the tries of a segment at the places of n bytes of
// a value may take before the segment is measured. It is more than an ordinary
// pattern takes.
func tryBudget(n int) int { return 1 + patience*(127+n/64) }

// patience scales what the tries may cost before they are given up. The specs
// set it to 0, for short patterns to be matched as long ones are.
var patience = 1

// readCost is about how many steps of a try it costs to read a byte of a segment
// for segment.matches.
const readCost = 12

// measureLimit is how many bytes of a segment to measure, over left bytes of a
// value, after the tries have taken so many steps: an eighth, so that measuring
// adds little to them.
func measureLimit(left, steps int) int {
	if patience == 0 {
		return left
	}
	return min(left, steps/8)
}

// fewPlaces is how many places of a value cost less to try than the pass that
// tries them all at once, however long the segment is, and fewSteps how many
// steps any segment may take there: about as many as the shortest pass costs, and
// no fewer than the longest class name takes once.
const (
	fewPlaces = 2 * readCost
	fewSteps  = charClassMaxLength
)

// passCost is about how many steps of a try segment.matches costs for a segment
// of size bytes over n bytes of a value. The tries may take as many, so that
// both together cost at most about twice the cheaper.
func passCost(n, size int) int { return patience * (512 + readCost*size + n*(1+size/64)) }

// stop is the place in the pattern a walk from p may not go past.
func (m *fnmatcher) stop(p int) int {
	if m.limit == 0 {
		return math.MaxInt
	}
	return p + m.limit - m.steps
}

// onceReads is how many times once reads the pattern before a pass takes over.
const onceReads = 4

// size is how many bytes the pattern holds.
func (m *fnmatcher) size() int {
	if m.inParts {
		return m.src.end - m.src.lo
	}
	return len(m.pattern)
}

// once is try for a segment that has one place to match, the pattern's first or
// its last. Its bracket expressions that never close are each walked to the
// pattern's end, which can cost its length for each byte of the input.
func (m *fnmatcher) once(p, n int) (reached tryEnd, nextP, nextN int) {
	m.limit = 0
	if m.walks == nil {
		m.limit = m.steps + 1 + patience*onceReads*m.size()
	}
	reached, nextP, nextN = m.try(p, n)
	m.steps += nextP - p
	if reached == tryIsLong {
		return m.matchLong(p, n, true)
	}
	return reached, nextP, nextN
}

// match is internal_fnmatch.
func (m *fnmatcher) match() bool {
	reached, p, n := m.once(0, 0)
	for reached == tryReachesStar {
		// p is just past the star.
		c := m.at(p)
		p++
		for c == '?' || c == '*' {
			m.steps++
			if c == '?' {
				if n == len(m.input) {
					return false
				}
				n++
			} else if m.walks != nil {
				p = m.walks.starsEnd(m.pattern, p)
			} else if m.src != nil {
				p = m.src.afterStars(m.src.lo+p) - m.src.lo
			}
			c = m.at(p)
			p++
		}
		if c == 0 {
			return true
		}
		first := c
		if first == '\\' {
			first = m.at(p)
		}
		first = m.lower(first)
		p--
		// Each start is tried only up to the pattern's next star: glibc
		// commits to the first start that gets there.
		reached = tryFails
		// pass is how many steps the tries may take once the segment is
		// measured, besides those for what it may be longer than it seemed.
		measured, pass, began := m.walks != nil, 0, m.steps
		m.limit = 0
		if !measured {
			left := len(m.input) - n
			m.limit = m.steps + tryBudget(left)
			if left <= fewPlaces {
				m.limit += patience * (fewSteps + m.unread(math.MaxInt, fewPlaces, began))
			}
		}
		for from := p; n < len(m.input); n++ {
			if c != '[' && m.lower(m.input[n]) != first {
				if m.fold {
					m.searches++
					continue
				}
				i := strings.IndexByte(m.input[n+1:], first)
				if i < 0 {
					m.skipped += len(m.input) - n
					return false
				}
				m.skipped += i
				n += 1 + i
			}
			var starN int
			reached, p, starN = m.try(from, n)
			m.steps += p - from
			if m.steps-m.paid > owedSteps {
				m.budget.spend(m.owes())
				if m.budget.refuses() {
					return false
				}
			}
			for reached == tryIsLong {
				// The try goes on from where it stopped.
				at, atN := m.cut, starN
				left := len(m.input) - n
				if measured {
					// A bracket expression can be longer than the measure tells.
					limit := pass + patience*m.unread(p-from, readCost, began)
					if limit <= m.steps {
						break
					}
					m.limit = limit
				} else {
					spent := m.steps - began
					most := measureLimit(left, spent)
					s := m.segmentSize(from, most)
					m.searches += min(s.about, most)
					switch {
					case s.least > left:
						return false
					case s.more && most < left:
						m.limit = m.steps + 3*spent
					case s.last:
						end, _, _ := m.once(from, len(m.input)-s.least)
						return end == tryReachesEnd
					case s.literal && m.join():
						i := strings.Index(m.input[n:], m.pattern[from:from+s.least])
						if i < 0 {
							m.searches += searchSteps(left, s.least)
							return false
						}
						m.searches += searchSteps(i, s.least)
						reached, p, starN = tryReachesStar, from+s.least+1, n+i+s.least
						continue
					default:
						m.join()
						measured, pass = true, m.steps+m.budget.tries(passCost(left, s.about), passSteps(left, s.about), m.unread(math.MaxInt, readCost, began))
						m.limit = pass
					}
				}
				reached, p, starN = m.try(at, atN)
				m.steps += p - at
			}
			if reached == tryIsLong {
				reached, p, starN = m.matchLong(from, n, false)
				n = starN
				break
			}
			if reached != tryFails {
				n = starN
				break
			}
		}
	}
	return reached == tryReachesEnd
}

// join makes the pattern one string, when it is not and may be.
func (m *fnmatcher) join() bool {
	if m.inParts && m.src.end-m.src.lo <= maxJoined {
		m.pattern, m.base, m.inParts = m.src.join(), 0, false
	}
	return !m.inParts
}

// unread is about how many steps it takes to read n bytes of the pattern so many
// times, or as much of them as classReader has to walk, less began, those the
// match has taken. The policy's own bytes count for each pattern. The request's
// values, which each of a list can name, count once for the condition, and
// again for what passes took, so that the tries of all its patterns together
// cost no more than about that one reading and the passes.
func (m *fnmatcher) unread(n, times, began int) int {
	if m.src == nil || len(m.src.parts) == 0 {
		return times * min(n, len(m.pattern))
	}
	values := 0
	for _, v := range m.src.values.used {
		values += len(v.s)
	}
	w := m.src.workspace()
	tried := w.walked - (1+fewPlaces)*w.passed
	left := times*m.src.written + max(times*values-tried, 0) - began
	return min(times*min(n, m.src.written+values), max(left, 0))
}

// segmentSize is how many bytes of the input a pattern uses up from a place to
// its next star or its end.
type segmentSize struct {
	// least is the fewest, up to the first bracket expression, which may close
	// at more than one place, and about is a guess at all of them.
	least, about int
	// last is whether the segment ends the pattern and least is exact, and
	// literal whether what stands there is the bytes to find before a star.
	last, literal bool
	// more is whether the segment goes on past what was read of it.
	more bool
}

// segmentSize reads the segment at p, no further than a size above most.
func (m *fnmatcher) segmentSize(p, most int) (s segmentSize) {
	s.literal = !m.fold
	exact := true
	use := func(n int) {
		s.about += n
		if exact {
			s.least += n
		}
	}
	for s.about <= most {
		if m.src != nil {
			if v := m.src.plainValue(m.src.lo+p, fnmatchSpecial); v != nil {
				use(len(v.s))
				p += len(v.s)
				continue
			}
		}
		c := m.at(p)
		p++
		switch c {
		case 0:
			s.last, s.literal = exact, false
			return s
		case '*':
			return s
		case '?':
			s.literal = false
		case '\\':
			s.literal = false
			if m.at(p) == 0 {
				use(1)
				return s
			}
			p++
		case '[':
			use(1)
			exact, s.literal = false, false
			// The expression is taken to close at the first ']' it may.
			if p = m.indexByte(p+1, ']') + 1; p == 0 {
				return s
			}
			continue
		}
		use(1)
	}
	s.literal, s.more = false, true
	return s
}

// indexByte is the place of the pattern's first c from p on, or -1.
func (m *fnmatcher) indexByte(p int, c byte) int {
	if m.inParts {
		if p = m.src.index(m.src.lo+p, c); p < 0 {
			return p
		}
		return p - m.src.lo
	}
	if p >= len(m.pattern) {
		return -1
	}
	i := strings.IndexByte(m.pattern[p:], c)
	if i < 0 {
		m.skipped += len(m.pattern) - p
		return -1
	}
	m.skipped += i
	return p + i
}

// tryEnd is how a try of the pattern up to its next star ends.
type tryEnd uint8

const (
	tryFails tryEnd = iota
	tryReachesStar
	// tryReachesEnd is a match up to the end of both strings.
	tryReachesEnd
	// tryIsLong is a try the budget ended.
	tryIsLong
)

// matchLong is try, at the first place from n on that it does not fail at, or at
// n alone when once is set, through classReader.matchLong.
func (m *fnmatcher) matchLong(p, n int, once bool) (reached tryEnd, nextP, nextN int) {
	m.budget.spend(m.owes())
	if m.long == nil {
		if m.work == nil {
			m.work = matchWorkPool.Get().(*matchWork) //nolint:errcheck,forcetypeassert // the pool holds nothing else
		}
		if m.src == nil {
			m.work.plain = plainText(m.pattern)
			m.src = &m.work.plain
			m.src.work = m.work
		}
		m.work.budget = m.budget
		m.long = &m.work.classes
		m.long.set(m.src, m.fold)
	}
	lo, walked := m.src.lo, m.src.work.walked
	ok, star, n := m.long.matchLong(m.input, p+lo, n, once)
	m.src.work.passed += m.src.work.walked - walked
	switch {
	case !ok:
		return tryFails, 0, 0
	case star < 0:
		return tryReachesEnd, 0, n
	}
	return tryReachesStar, star + 1 - lo, n
}

// try matches pattern[p:] against input[n:] up to the pattern's next star,
// and returns the place after that star, or the one it got to, and the place in
// the input. One that the limit ends leaves the place to go on from in cut.
func (m *fnmatcher) try(p, n int) (reached tryEnd, nextP, nextN int) {
	end, stop := len(m.input), m.stop(p)
	for {
		if p > stop {
			m.cut = p
			return tryIsLong, p, n
		}
		c := m.at(p)
		p++
		c = m.lower(c)
		switch c {
		case 0:
			if n < end {
				return tryFails, p, 0
			}
			return tryReachesEnd, p, n
		case '?':
			if n == end {
				return tryFails, p, 0
			}
		case '\\':
			c = m.at(p)
			p++
			if c == 0 || n == end || m.lower(m.input[n]) != m.lower(c) {
				return tryFails, p, 0
			}
		case '*':
			return tryReachesStar, p, n
		case '[':
			var ok bool
			open := p - 1
			m.short = false
			if p, ok = m.class(p, n); !ok {
				if m.short {
					m.cut = open
					return tryIsLong, p, n
				}
				return tryFails, p, 0
			}
		default:
			if n == end || c != m.lower(m.input[n]) {
				return tryFails, p, 0
			}
		}
		n++
	}
}

// class is bracket, through the walks remembered when there are any.
func (m *fnmatcher) class(p, n int) (int, bool) {
	if m.walks == nil || n == len(m.input) {
		return m.bracket(p, n)
	}
	return m.walks.class(m.pattern, p, m.input[n])
}

// bracket is the '[' case of internal_fnmatch, with p just past the '['. It
// returns where the pattern goes on and whether input[n] matched; false is
// FNM_NOMATCH for the whole match. The answer depends on no other byte of the
// input, which patternWalks relies on.
func (m *fnmatcher) bracket(p, n int) (int, bool) {
	if n == len(m.input) {
		return p, false
	}
	pInit, stop := p, m.stop(p)
	not := m.at(p) == '!' || m.at(p) == '^'
	if not {
		p++
	}
	raw := m.input[n]
	fn := m.lower(raw)
	c := m.at(p)
	p++
	for {
		if p > stop {
			m.short = true
			return p, false
		}
		// A member that may open a range leaves its byte in cold; every
		// member leaves c the byte after it, with p past c.
		var cold byte
		opensRange, normal := false, false
		switch {
		case c == '\\':
			if m.at(p) == 0 {
				return p, false
			}
			c = m.lower(m.at(p))
			p++
			normal = true
		case c == '[' && m.at(p) == ':':
			name, next, state := m.className(p)
			switch state {
			case classTooLong:
				return p, false
			case classUnclosed:
				c = '['
				normal = true
			case classClosed:
				member, known := isCType(string(name.b[:name.n]), raw)
				if !known {
					return p, false
				}
				if member {
					return m.skip(next, not)
				}
				p = next
				c = m.at(p)
				p++
			}
		case c == '[' && m.at(p) == '=':
			// The equivalence class [=x=] of the C locale is x alone.
			if x := m.at(p + 1); x != 0 && m.at(p+2) == '=' && m.at(p+3) == ']' {
				p += 4
				if raw == x {
					return m.skip(p, not)
				}
				c = m.at(p)
				p++
			} else {
				c = '['
				normal = true
			}
		case c == 0:
			// A class that never closes is an ordinary '['.
			if fn != '[' {
				return p, false
			}
			m.steps += p - pInit
			return pInit, true
		case c == '[' && m.at(p) == '.':
			sym, next, ok := m.collatingSymbol(p)
			if !ok {
				return p, false
			}
			p = next
			isRange := m.at(p) == '-' && m.at(p+1) != 0
			if !isRange && raw == sym {
				return m.skip(p, not)
			}
			cold = sym
			opensRange = true
			c = m.at(p)
			p++
		default:
			c = m.lower(c)
			normal = true
		}
		if normal {
			isRange := m.at(p) == '-' && m.at(p+1) != 0 && m.at(p+1) != ']'
			if !isRange && c == fn {
				return m.skip(p, not)
			}
			cold = c
			opensRange = true
			c = m.at(p)
			p++
		}
		if opensRange && c == '-' && m.at(p) != ']' {
			cend := m.at(p)
			p++
			if cend == '[' && m.at(p) == '.' {
				sym, next, ok := m.collatingSymbol(p)
				if !ok {
					return p, false
				}
				cend, p = sym, next
			} else {
				if cend == '\\' {
					cend = m.at(p)
					p++
				}
				if cend == 0 {
					return p, false
				}
				cend = m.lower(cend)
			}
			if cold <= fn && fn <= cend {
				return m.skip(p, not)
			}
			c = m.at(p)
			p++
		}
		if c == ']' {
			break
		}
	}
	return p, not
}

// The ways a [:name:] scan ends.
const (
	classClosed = iota
	classUnclosed
	classTooLong
)

// className scans the name of a [:name:], p at its ':'. A name glibc can
// close holds only 'a' to 'y'; on any other byte the '[' is an ordinary
// member, classUnclosed. next is past the closing ":]".
func (m *fnmatcher) className(p int) (name ctypeName, next, state int) {
	for c1 := 0; ; c1++ {
		if c1 == charClassMaxLength {
			return ctypeName{}, 0, classTooLong
		}
		p++
		c := m.at(p)
		if c == ':' && m.at(p+1) == ']' {
			return name, p + 2, classClosed
		}
		if c < 'a' || c >= 'z' {
			return ctypeName{}, 0, classUnclosed
		}
		name.add(c)
	}
}

// collatingSymbol reads a [.x.], p at its first '.'. The C locale defines no
// multi-byte symbols, so anything but one byte fails the match, as a
// symbol that never closes does. next is past the closing ".]".
func (m *fnmatcher) collatingSymbol(p int) (sym byte, next int, ok bool) {
	sym = m.at(p + 1)
	return sym, p + 4, sym != 0 && m.at(p+2) == '.' && m.at(p+3) == ']'
}

// skip passes over the rest of a class whose member matched, p past that
// member, and returns where the pattern goes on. A class that never closes
// fails the match: glibc 2.34 did not yet fall back to an ordinary '[' here.
func (m *fnmatcher) skip(p int, not bool) (int, bool) {
	stop := m.stop(p)
	for {
		if p > stop {
			m.short = true
			return p, false
		}
		c := m.at(p)
		p++
		switch {
		case c == ']':
			return p, !not
		case c == 0:
			return p, false
		case c == '\\':
			if m.at(p) == 0 {
				return p, false
			}
			p++
		case c == '[' && m.at(p) == ':':
			start := p
			for c1 := 1; ; c1++ {
				p++
				if c1 == charClassMaxLength {
					return p, false
				}
				if m.at(p) == ':' && m.at(p+1) == ']' {
					p += 2
					break
				}
				if b := m.at(p); b < 'a' || b >= 'z' {
					p = start
					break
				}
			}
		case c == '[' && m.at(p) == '=':
			if m.at(p+1) == 0 || m.at(p+2) != '=' || m.at(p+3) != ']' {
				return p, false
			}
			p += 4
		case c == '[' && m.at(p) == '.':
			for {
				p++
				b := m.at(p)
				if b == 0 {
					return p, false
				}
				if b == '.' && m.at(p+1) == ']' {
					break
				}
			}
			p += 2
		}
	}
}

// isCType is _ISCTYPE for the classes wctype(3) knows in the C locale, which
// class only ASCII bytes; known is false for any other name.
func isCType(name string, b byte) (member, known bool) {
	alpha := 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
	digit := '0' <= b && b <= '9'
	switch name {
	case "alnum":
		return alpha || digit, true
	case "alpha":
		return alpha, true
	case "blank":
		return b == ' ' || b == '\t', true
	case "cntrl":
		return b < 0x20 || b == 0x7f, true
	case "digit":
		return digit, true
	case "graph":
		return 0x21 <= b && b <= 0x7e, true
	case "lower":
		return 'a' <= b && b <= 'z', true
	case "print":
		return 0x20 <= b && b <= 0x7e, true
	case "punct":
		return 0x21 <= b && b <= 0x7e && !alpha && !digit, true
	case "space":
		return b == ' ' || '\t' <= b && b <= '\r', true
	case "upper":
		return 'A' <= b && b <= 'Z', true
	case "xdigit":
		return digit || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F', true
	}
	return false, false
}

// MatchPolicy matches input against pattern component by component: both are
// split at every ':', must have the same number of components, and each
// component of the input is matched against the pattern's with
// MatchWildcards. action folds case, as action names are matched; ARN
// components are matched case-sensitively.
//
// radosgw's match_policy instead hands substr the next colon's position as a
// length
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L2178-L2179 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L2241-L2242 at v20.2.4),
// comparing each component after the first together with the text after it.
// The two agree on action names, which have one colon; docs/differences.md
// records where they differ for ARNs.
func MatchPolicy(pattern, input string, action bool) bool {
	return (*meter)(nil).policy(pattern, input, action)
}

// policy is MatchPolicy within m.
func (m *meter) policy(pattern, input string, action bool) bool {
	for {
		p, patRest, patMore := strings.Cut(pattern, ":")
		in, inRest, inMore := strings.Cut(input, ":")
		if patMore != inMore || !m.wildcards(p, in, action) {
			return false
		}
		if !patMore {
			return true
		}
		pattern, input = patRest, inRest
	}
}

// MatchAction sets in dst every action of release r whose name matches
// pattern, as the parser's actpairs loop does for an Action or NotAction
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L637-L641 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L650-L654 at v20.2.4).
// Then, as
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L642-L677
// (v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L655-L690)
// do, it sets each service's All once every action of the service the release
// knows is in dst: radosgw tests its own release's range, which holds exactly
// those actions, where rgw-go's ranges also hold the actions a release lacks.
// It returns false when no action matched, which the parser reports as
// "`<pattern>` is not a valid action". radosgw's parser never matches a
// pattern that starts with '*': it takes any such pattern for "*" and sets
// allValue
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L632-L635,
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L645-L648).
func MatchAction(dst *ActionSet, pattern string, r denc.Release) bool {
	return addActions(dst, newActionMatcher().match(pattern), r)
}
