package policy

import "github.com/jhoblitt/rgw-go/internal/rgwtext"

// The matcher of this file is the one fnmatcher and classReader are held to: a
// transcription of internal_fnmatch that tries each place of the input, and
// reads a bracket expression again at each.

func glibcMatch(pattern, input string, caseInsensitive bool) bool {
	m := triedMatcher{pattern: rgwtext.CString(pattern), input: rgwtext.CString(input), fold: caseInsensitive}
	ok, _, _ := m.match(0, 0, false)
	return ok
}

type triedMatcher struct {
	pattern, input string
	fold           bool
}

func (m *triedMatcher) at(i int) byte {
	if i < len(m.pattern) {
		return m.pattern[i]
	}
	return 0
}

func (m *triedMatcher) lower(c byte) byte {
	if m.fold && 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

func (m *triedMatcher) match(p, n int, stopAtStar bool) (ok bool, star, starN int) {
	end := len(m.input)
next:
	for {
		c := m.at(p)
		if c == 0 {
			break
		}
		p++
		c = m.lower(c)
		switch c {
		case '?':
			if n == end {
				return false, -1, 0
			}
		case '\\':
			c = m.at(p)
			p++
			if c == 0 {
				return false, -1, 0
			}
			if n == end || m.lower(m.input[n]) != m.lower(c) {
				return false, -1, 0
			}
		case '*':
			if stopAtStar {
				return true, p - 1, n
			}
			c = m.at(p)
			p++
			for c == '?' || c == '*' {
				if c == '?' {
					if n == end {
						return false, -1, 0
					}
					n++
				}
				c = m.at(p)
				p++
			}
			if c == 0 {
				return true, -1, 0
			}
			first := c
			if first == '\\' {
				first = m.at(p)
			}
			first = m.lower(first)
			p--
			for ; n < end; n++ {
				if c != '[' && m.lower(m.input[n]) != first {
					continue
				}
				hit, nextP, nextN := m.match(p, n, true)
				if !hit {
					continue
				}
				if nextP < 0 {
					return true, -1, 0
				}
				p, n = nextP, nextN
				continue next
			}
			return false, -1, 0
		case '[':
			var ok bool
			if p, ok = m.bracket(p, n); !ok {
				return false, -1, 0
			}
		default:
			if n == end || c != m.lower(m.input[n]) {
				return false, -1, 0
			}
		}
		n++
	}
	return n == end, -1, 0
}

func (m *triedMatcher) bracket(p, n int) (int, bool) {
	if n == len(m.input) {
		return 0, false
	}
	pInit := p
	not := m.at(p) == '!' || m.at(p) == '^'
	if not {
		p++
	}
	raw := m.input[n]
	fn := m.lower(raw)
	c := m.at(p)
	p++
	for {
		var cold byte
		opensRange, normal := false, false
		switch {
		case c == '\\':
			if m.at(p) == 0 {
				return 0, false
			}
			c = m.lower(m.at(p))
			p++
			normal = true
		case c == '[' && m.at(p) == ':':
			name, next, state := m.className(p)
			switch state {
			case classTooLong:
				return 0, false
			case classUnclosed:
				c = '['
				normal = true
			case classClosed:
				member, known := isCType(name, raw)
				if !known {
					return 0, false
				}
				if member {
					return m.skip(next, not)
				}
				p = next
				c = m.at(p)
				p++
			}
		case c == '[' && m.at(p) == '=':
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
			if fn != '[' {
				return 0, false
			}
			return pInit, true
		case c == '[' && m.at(p) == '.':
			sym, next, ok := m.collatingSymbol(p)
			if !ok {
				return 0, false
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
					return 0, false
				}
				cend, p = sym, next
			} else {
				if cend == '\\' {
					cend = m.at(p)
					p++
				}
				if cend == 0 {
					return 0, false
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

func (m *triedMatcher) className(p int) (name string, next, state int) {
	start := p + 1
	for c1 := 0; ; c1++ {
		if c1 == charClassMaxLength {
			return "", 0, classTooLong
		}
		p++
		c := m.at(p)
		if c == ':' && m.at(p+1) == ']' {
			return m.pattern[start:p], p + 2, classClosed
		}
		if c < 'a' || c >= 'z' {
			return "", 0, classUnclosed
		}
	}
}

func (m *triedMatcher) collatingSymbol(p int) (sym byte, next int, ok bool) {
	start := p
	for {
		p++
		c := m.at(p)
		if c == '.' && m.at(p+1) == ']' {
			break
		}
		if c == 0 {
			return 0, 0, false
		}
	}
	if p-start-1 != 1 {
		return 0, 0, false
	}
	return m.at(start + 1), p + 2, true
}

func (m *triedMatcher) skip(p int, not bool) (int, bool) {
	for {
		c := m.at(p)
		p++
		switch {
		case c == ']':
			return p, !not
		case c == 0:
			return 0, false
		case c == '\\':
			if m.at(p) == 0 {
				return 0, false
			}
			p++
		case c == '[' && m.at(p) == ':':
			start := p
			for c1 := 1; ; c1++ {
				p++
				if c1 == charClassMaxLength {
					return 0, false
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
				return 0, false
			}
			p += 4
		case c == '[' && m.at(p) == '.':
			for {
				p++
				b := m.at(p)
				if b == 0 {
					return 0, false
				}
				if b == '.' && m.at(p+1) == ']' {
					break
				}
			}
			p += 2
		}
	}
}
