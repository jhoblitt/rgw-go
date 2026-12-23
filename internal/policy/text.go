package policy

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// text is a condition value, or a pattern, read a byte at a time. A value
// that names policy variables is as long as the variables' values together,
// which is the length of the policy times that of a request's header or tag,
// so it is held as the parts it is made of, the policy's own text and the
// request's values, and never joined. It is not safe for concurrent use: it
// remembers the part last read.
type text struct {
	// parts are the text's parts, none of them empty. A text of one part has
	// none, only cur.
	parts []textPart
	// lo and end bound the text, which a component of a larger one shares
	// its indexes with.
	lo, end int
	// cur is the part last read, up to end, base its first byte's index and
	// part its place in parts.
	cur        string
	base, part int
}

// textPart is a part of a text, whose first byte is at start.
type textPart struct {
	s     string
	start int
}

// plainText is s as a text.
func plainText(s string) text { return text{cur: s, end: len(s)} }

// at is the byte at i, and NUL past the end, as in a C string.
func (t *text) at(i int) byte {
	if j := i - t.base; uint(j) < uint(len(t.cur)) {
		return t.cur[j]
	}
	return t.seek(i)
}

// seek is at for a byte outside the part last read, which it moves to.
func (t *text) seek(i int) byte {
	if i >= t.end || len(t.parts) == 0 {
		return 0
	}
	k := t.part + 1
	if k >= len(t.parts) || i < t.parts[k].start || i >= t.parts[k].start+len(t.parts[k].s) {
		var found bool
		k, found = slices.BinarySearchFunc(t.parts, i, func(p textPart, i int) int { return p.start - i })
		if !found {
			k--
		}
	}
	t.part, t.base, t.cur = k, t.parts[k].start, t.parts[k].s
	t.cur = t.cur[:min(len(t.cur), t.end-t.base)]
	return t.cur[i-t.base]
}

// slice is the text from lo up to hi, whose bytes keep their indexes.
func (t *text) slice(lo, hi int) text {
	s := *t
	s.lo, s.end = lo, hi
	if len(s.parts) == 0 {
		s.cur = s.cur[:hi]
	} else {
		s.cur, s.base = "", 0
	}
	return s
}

// index is the index of the first c at or after from, or -1.
func (t *text) index(from int, c byte) int {
	for from < t.end {
		t.at(from)
		if j := strings.IndexByte(t.cur[from-t.base:], c); j >= 0 {
			return from + j
		}
		from = t.base + len(t.cur)
	}
	return -1
}

// runeAt is utf8.DecodeRuneInString at i, a character that spans parts
// included.
func (t *text) runeAt(i int) (r rune, size int) {
	if i >= t.end {
		return utf8.RuneError, 0
	}
	if c := t.at(i); c < utf8.RuneSelf {
		return rune(c), 1
	}
	var b [utf8.UTFMax]byte
	n := 0
	for ; n < len(b) && i+n < t.end; n++ {
		b[n] = t.at(i + n)
	}
	return utf8.DecodeRune(b[:n])
}

// set makes t the condition value d with each ${key} replaced by the value
// values holds for key, and each ${key, 'default'} by that value, or by the
// default unless the request has exactly one value for key: "To add a default
// value to a variable, surround the default value with single quotes (' '),
// and separate the variable text and the default value with a comma and space
// (, )"
// (https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_variables.md?plain=1#L305).
// It returns false when a variable has no value, or several, and no default,
// which Amazon S3 takes for a null value: it takes only a single-valued key as
// a variable. A ${ that nothing closes is text.
func (t *text) set(values *foldedValues, d string) bool {
	*t = text{parts: t.parts[:0]}
	variables := strings.Count(d, "${")
	if variables == 0 {
		t.cur, t.end = d, len(d)
		return true
	}
	t.parts = slices.Grow(t.parts, 2*variables+1)
	for {
		i := strings.Index(d, "${")
		n := -1
		if i >= 0 {
			n = strings.IndexByte(d[i+2:], '}')
		}
		if n < 0 {
			t.add(d)
			break
		}
		name, def, hasDefault := strings.Cut(d[i+2:i+2+n], ", '")
		hasDefault = hasDefault && strings.HasSuffix(def, "'")
		val := strings.TrimSuffix(def, "'")
		if vals := values.of(name); len(vals) == 1 {
			val = vals[0]
		} else if !hasDefault {
			return false
		}
		t.add(d[:i])
		t.add(val)
		d = d[i+2+n+1:]
	}
	if len(t.parts) > 0 {
		t.cur = t.parts[0].s
	}
	if len(t.parts) == 1 {
		t.parts = t.parts[:0]
	}
	return true
}

func (t *text) add(part string) {
	if part == "" {
		return
	}
	t.parts = append(t.parts, textPart{s: part, start: t.end})
	t.end += len(part)
}

// foldedValues are valuesByFoldedKey's, looked up by a name in any case.
type foldedValues struct {
	byKey map[string][]string
	name  []byte
}

func (f *foldedValues) of(name string) []string {
	f.name = f.name[:0]
	for i := range len(name) {
		f.name = append(f.name, asciiLower(name[i]))
	}
	return f.byKey[string(f.name)]
}

// conditionTexts are a condition's values with their variables replaced,
// without the ones set finds null.
type conditionTexts struct {
	values foldedValues
	ds     []string
	// t is the one text, which each value overwrites, and few and key are
	// where its parts and a variable's folded key start out.
	t   text
	few [4]textPart
	key [32]byte
}

func newConditionTexts(env Env, ds []string) *conditionTexts {
	c := &conditionTexts{ds: ds}
	c.values = foldedValues{byKey: valuesByFoldedKey(env), name: c.key[:0]}
	c.t.parts = c.few[:0]
	return c
}

// contains is whether f holds for any of the texts. The text f is given holds
// until the next one.
func (c *conditionTexts) contains(f func(d *text) bool) bool {
	for _, d := range c.ds {
		if c.t.set(&c.values, d) && f(&c.t) {
			return true
		}
	}
	return false
}

// textMatch relates a request's value v to a condition's value d.
type textMatch func(v string, d *text) bool

// anyText is anyPair over a condition's texts.
func anyText(vs []string, ds *conditionTexts, f textMatch) bool {
	return ds.contains(func(d *text) bool {
		return slices.ContainsFunc(vs, func(v string) bool { return f(v, d) })
	})
}

// allTexts is allPairs over a condition's texts.
func allTexts(vs []string, ds *conditionTexts, f textMatch) bool {
	for i := range vs {
		if !anyText(vs[i:i+1], ds, f) {
			return false
		}
	}
	return true
}

// noText holds when no environment value matches a condition's text.
func noText(vs []string, ds *conditionTexts, f textMatch) bool { return !anyText(vs, ds, f) }

func textEqual(v string, d *text) bool {
	return d.eachPart(v, func(a, b string) bool { return a == b })
}

// textEqualFold is rgwtext.EqualFold.
func textEqualFold(v string, d *text) bool { return d.eachPart(v, rgwtext.EqualFold) }

// eachPart is whether v is as long as t, and eq holds for each part of t and
// what v holds in its place.
func (t *text) eachPart(v string, eq func(a, b string) bool) bool {
	if len(v) != t.end {
		return false
	}
	for i := 0; i < t.end; {
		t.at(i)
		if !eq(v[i:i+len(t.cur)], t.cur) {
			return false
		}
		i += len(t.cur)
	}
	return true
}

// eachRune is whether v and t hold as many characters, and eq holds for each
// two in the same place.
func (t *text) eachRune(v string, eq func(a, b rune) bool) bool {
	i := 0
	for _, x := range v {
		y, n := t.runeAt(i)
		if n == 0 || (x != y && !eq(x, y)) {
			return false
		}
		i += n
	}
	return i == t.end
}

// textSimpleFold is strings.EqualFold, Unicode's simple folding.
func textSimpleFold(v string, d *text) bool {
	return d.eachRune(v, func(a, b rune) bool {
		for r := unicode.SimpleFold(a); r != a; r = unicode.SimpleFold(r) {
			if r == b {
				return true
			}
		}
		return false
	})
}

// textCaseMapped is whether v and d are equal character by character once
// each character is mapped to upper case and, where the two still differ, to
// lower case from there. It calls U+0130 and U+0131, a capital I with a dot
// and a small i without one, equal to I and to i, which Unicode's simple
// folding does not.
func textCaseMapped(v string, d *text) bool {
	return d.eachRune(v, func(a, b rune) bool {
		a, b = unicode.ToUpper(a), unicode.ToUpper(b)
		return a == b || unicode.ToLower(a) == unicode.ToLower(b)
	})
}
