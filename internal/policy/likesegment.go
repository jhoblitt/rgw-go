package policy

import (
	"strings"
	"unicode/utf8"
)

// afterLikeLiteral is text.afterLiteral for amazonLike and amazonLikeUnits: the
// d and v that are left when the parts of d before its first wildcard are what
// v starts with.
func afterLikeLiteral(d *text, v string) (restD *text, restV string, ok bool) {
	if len(d.parts) == 0 {
		return d, v, true
	}
	rest, n, ok := d.afterLiteral(v, likeSpecial, func(a, b string) bool { return a == b })
	if !ok {
		return nil, "", false
	}
	if n < len(v) && !utf8.RuneStart(v[n]) {
		return d, v, true
	}
	return rest, v[n:], true
}

// likeSpecial is the first of Amazon S3's wildcards in s, or -1.
func likeSpecial(s string) int { return firstOf(s, "*?") }

// likeSegment is what stands in a pattern of Amazon S3's between a star and
// the next, or the pattern's end, whose characters are whole. It is of use where
// the value is UTF-8, so that a '?' never takes a part of a character.
type likeSegment struct {
	lo, end int
	last    bool
	// size is the fewest bytes of a value it matches.
	size int
	// questions is whether it holds a '?'.
	questions bool
	// more is whether the segment goes on past what was read of it.
	more bool
}

// newLikeSegment is the segment of d at lo. It reads no further than a size above
// most, and returns false when what it read may not be UTF-8.
func newLikeSegment(d *text, lo, most int) (s likeSegment, ok bool) {
	s, ok = likeSegment{lo: lo, end: lo, last: true}, true
	for s.end < d.end {
		if s.end-lo > most {
			s.last, s.more = false, true
			break
		}
		if v := d.plainValue(s.end, likeSpecial); v != nil {
			ok = ok && v.utf8()
			s.end += len(v.s)
			continue
		}
		c := d.at(s.end)
		if c == '*' {
			s.last = false
			break
		}
		if c == '?' {
			s.questions = true
		}
		if c >= utf8.RuneSelf {
			r, n := d.runeAt(s.end)
			if r == utf8.RuneError && n == 1 {
				ok = false
			}
			s.end += n
			continue
		}
		s.end++
	}
	s.size = s.end - s.lo
	return s, ok
}

// literal is the segment, when it holds no wildcard and is in one part.
func (s *likeSegment) literal(d *text) (string, bool) {
	if s.questions || s.size == 0 {
		return "", false
	}
	d.at(s.lo)
	if s.end > d.base+len(d.cur) {
		return "", false
	}
	return d.cur[s.lo-d.base : s.end-d.base], true
}

// matchesEnd is whether the last segment matches the end of v. Each of its
// characters takes a set number of characters of v, or of UTF-16 units when
// units is set, so it is matched from its end.
func (s *likeSegment) matchesEnd(v string, d *text, units bool) bool {
	// low is whether what is left of v ends between the two units of its last
	// character.
	low, ok := false, false
	for j := s.end; j > s.lo; {
		if v == "" {
			return false
		}
		c := d.at(j - 1)
		if c == '?' {
			r, size := utf8.DecodeLastRuneInString(v)
			if units && r > 0xFFFF && !low {
				low = true
			} else {
				v, low = v[:len(v)-size], false
			}
			j--
			continue
		}
		if low || v[len(v)-1] != c {
			return false
		}
		if c < utf8.RuneSelf && !s.questions {
			// The rest of the part is compared at once.
			part := d.cur[max(s.lo-d.base, 0) : j-d.base]
			if v, ok = strings.CutSuffix(v, part); !ok {
				return false
			}
			j -= len(part)
			continue
		}
		j, v = j-1, v[:len(v)-1]
	}
	return true
}
