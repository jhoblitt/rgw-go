package policy

import (
	"encoding/binary"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// text is a condition value, or a pattern, read a byte at a time. A value
// that names policy variables is as long as the variables' values together,
// which is the length of the policy times that of a request's header or tag,
// so it is held as the parts it is made of, the policy's own text and the
// request's values, and joined only to be matched and up to maxJoined bytes.
// It is not safe for concurrent use: it remembers the part last read.
type text struct {
	// parts are the text's parts, none of them empty. A text of the policy's
	// own alone has none, only cur.
	parts []textPart
	// written is how long the policy's value is that the parts come from, and
	// values are those of the request.
	written int
	values  *foldedValues
	// lo and end bound the text, which a component of a larger one shares
	// its indexes with.
	lo, end int
	// work, when set, is what matching the text works in.
	work *matchWork
	// cur is the part last read, up to end, base its first byte's index and
	// part its place in parts.
	cur        string
	base, part int
}

// matchWork is the memory a match works in, which the matches of a condition's
// values share.
type matchWork struct {
	joined []byte
	rest   text
	// plain is a pattern that no text holds.
	plain   text
	classes classReader
	long    *segment
	units   *unitText
	// walked is about how many bytes of patterns, times the places of the
	// input, the matches went over, and passed those that were not tries.
	walked, passed int
	// budget is what the matches may cost.
	budget *meter
}

// walk counts a step of a classReader, over a member of an expression as a rule.
func (w *matchWork) walk() {
	w.walked++
	w.budget.spend(memberSteps)
}

// memberSteps is what it costs to read a member of a bracket expression.
const memberSteps = 4

// maxKept is how many elements of each of its slices a matchWork keeps the
// memory of in a pool: about as many as a request's headers have bytes, so that
// each of a policy's conditions does not allocate it again.
const maxKept = 1 << 14

// reset drops what w holds of the policy and the request, and the memory a long
// pattern took but what maxJoined and maxKept bound.
func (w *matchWork) reset() {
	w.classes.reset()
	kept := matchWork{joined: w.joined, classes: w.classes}
	if s := w.long; s != nil && max(cap(s.at), cap(s.edges), cap(s.sets), cap(s.words)) <= maxKept {
		s.of, s.present = "", byteSet{}
		kept.long = s
	}
	*w = kept
}

// workspace is the text's matchWork.
func (t *text) workspace() *matchWork {
	if t.work == nil {
		t.work = new(matchWork)
	}
	return t.work
}

// budget is what matching the text may cost.
func (t *text) budget() *meter {
	if t.work == nil {
		return nil
	}
	return t.work.budget
}

func (w *matchWork) segment() *segment {
	if w.long == nil {
		w.long = new(segment)
	}
	return w.long
}

// textPart is a part of a text, whose first byte is at start.
type textPart struct {
	s     string
	start int
	// v is the request's value the part is, nil for the policy's own text.
	v *requestValue
}

// requestValue is a value of the request a variable stands for, and what has
// been asked of it, so that a text that holds it many times is not searched
// for the same thing each time.
type requestValue struct {
	s     string
	vals  []string
	known [askedCount]bool
	found [askedCount]int
	// replays are what classReader's walks do in s.
	replays map[replayKey]*replay
	// leaves are where classReader.skip leaves s from each place in it.
	leaves []int32
}

// The searches a requestValue remembers the first place of.
const (
	askedColon = iota
	askedQuestionMark
	askedNUL
	askedOpen
	askedClose
	askedDotClose
	askedNotStar
	askedWildcard
	askedSpecial
	askedNotUTF8
	askedNameTail
	askedCount
)

func (v *requestValue) first(asked int, search func(s string) int) int {
	if !v.known[asked] {
		v.known[asked], v.found[asked] = true, search(v.s)
	}
	return v.found[asked]
}

func (v *requestValue) dotClose() int {
	return v.first(askedDotClose, func(s string) int { return strings.Index(s, ".]") })
}

// nameTail is the place in v from which on it holds only bytes of a class's name.
func (v *requestValue) nameTail() int {
	return v.first(askedNameTail, func(s string) int {
		n := len(s)
		for n > 0 && nameByte(s[n-1]) {
			n--
		}
		return n
	})
}

// notStar is the place of v's first byte that is not a star, or its length.
func (v *requestValue) notStar() int {
	return v.first(askedNotStar, func(s string) int { return len(s) - len(strings.TrimLeft(s, "*")) })
}

// wildcard is whether v holds a wildcard of Amazon S3's.
func (v *requestValue) wildcard() bool {
	return v.first(askedWildcard, likeSpecial) >= 0
}

// utf8 is whether v is UTF-8.
func (v *requestValue) utf8() bool {
	return v.first(askedNotUTF8, func(s string) int {
		if utf8.ValidString(s) {
			return -1
		}
		return 0
	}) < 0
}

// notASCII is whether s holds a byte outside ASCII. It reads eight at a time,
// since a condition may have nothing else to do with a long value.
func notASCII(s string) bool {
	b := unsafe.Slice(unsafe.StringData(s), len(s)) //nolint:gosec // only read
	for ; len(b) >= 8; b = b[8:] {
		if binary.LittleEndian.Uint64(b)&0x8080808080808080 != 0 {
			return true
		}
	}
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return true
		}
	}
	return false
}

// indexByte is strings.IndexByte of v.
func (v *requestValue) indexByte(c byte) int {
	search := func(s string) int { return strings.IndexByte(s, c) }
	switch c {
	case ':':
		return v.first(askedColon, search)
	case '?':
		return v.first(askedQuestionMark, search)
	case 0:
		return v.first(askedNUL, search)
	case '[':
		return v.first(askedOpen, search)
	case ']':
		return v.first(askedClose, search)
	}
	return search(v.s)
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

// held is the request's value that the byte last read is in, if any.
func (t *text) held() *requestValue {
	if len(t.parts) == 0 {
		return nil
	}
	return t.parts[t.part].v
}

// value is the request's value that starts at i, when all of it is in the text.
func (t *text) value(i int) *requestValue {
	t.at(i)
	if len(t.parts) == 0 || i != t.base || len(t.cur) != len(t.parts[t.part].s) {
		return nil
	}
	return t.parts[t.part].v
}

// plainValue is value, when special finds no byte in it.
func (t *text) plainValue(i int, special func(s string) int) *requestValue {
	if len(t.parts) == 0 {
		return nil
	}
	if v := t.value(i); v != nil && v.first(askedSpecial, special) < 0 {
		return v
	}
	return nil
}

// whole is the text, when it is a part or a slice of one.
func (t *text) whole() (s string, ok bool) {
	if len(t.parts) > 0 {
		t.at(t.lo)
	}
	if t.lo < t.base || t.end > t.base+len(t.cur) {
		return "", t.lo == t.end
	}
	return t.cur[t.lo-t.base : t.end-t.base], true
}

// afterLiteral compares the parts of t before the first that special finds a
// byte in, whole, with the start of input. It returns what follows
// them, which has n bytes of input before it, and false when they differ. rest lasts until the next call.
func (t *text) afterLiteral(input string, special func(s string) int, eq func(a, b string) bool) (rest *text, n int, ok bool) {
	i := t.lo
	for i < t.end {
		v := t.value(i)
		part := t.cur[i-t.base:]
		t.budget().spend(1 + byteSearchSteps(len(part)))
		if v != nil && v.first(askedSpecial, special) >= 0 || v == nil && special(part) >= 0 {
			break
		}
		if len(part) > len(input)-n || !eq(input[n:n+len(part)], part) {
			return nil, 0, false
		}
		i, n = i+len(part), n+len(part)
	}
	rest = &t.workspace().rest
	*rest = t.slice(i, t.end)
	return rest, n, true
}

// join is the text in one piece, which lasts until the next join.
func (t *text) join() string {
	t.budget().spend(byteSearchSteps(t.end - t.lo))
	b := t.workspace().joined[:0]
	for i := t.lo; i < t.end; i = t.base + len(t.cur) {
		t.at(i)
		b = append(b, t.cur[i-t.base:]...)
	}
	t.work.joined = b
	return unsafe.String(unsafe.SliceData(b), len(b)) //nolint:gosec // nothing writes to b until the next join
}

// index is the index of the first c at or after from, or -1.
func (t *text) index(from int, c byte) int {
	steps := 0
	defer func() { t.budget().spend(steps) }()
	for from < t.end {
		steps++
		var j int
		if v := t.value(from); v != nil {
			j = v.indexByte(c)
		} else {
			j = strings.IndexByte(t.cur[from-t.base:], c)
			steps += byteSearchSteps(len(t.cur) - (from - t.base))
		}
		if j >= 0 {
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
	*t = text{parts: t.parts[:0], written: len(d), values: values, work: t.work}
	variables := strings.Count(d, "${")
	if variables == 0 {
		t.cur, t.end = d, len(d)
		return true
	}
	if cap(t.parts) < 2*variables+1 {
		// A ${ that nothing closes, and what follows it, is one part.
		variables = strings.Count(d[:strings.LastIndexByte(d, '}')+1], "${")
		t.parts = make([]textPart, 0, 2*min(variables, strings.Count(d, "}"))+1)
	}
	for {
		i := strings.Index(d, "${")
		n := -1
		if i >= 0 {
			n = strings.IndexByte(d[i+2:], '}')
		}
		if n < 0 {
			t.add(d, nil)
			break
		}
		name, def, hasDefault := strings.Cut(d[i+2:i+2+n], ", '")
		hasDefault = hasDefault && strings.HasSuffix(def, "'")
		val := strings.TrimSuffix(def, "'")
		v := values.of(name)
		if v != nil {
			val = v.s
		} else if !hasDefault {
			return false
		}
		t.add(d[:i], nil)
		t.add(val, v)
		d = d[i+2+n+1:]
	}
	if len(t.parts) > 0 {
		t.cur = t.parts[0].s
	}
	if len(t.parts) == 1 && t.parts[0].v == nil {
		t.parts = t.parts[:0]
	}
	return true
}

func (t *text) add(part string, v *requestValue) {
	if part == "" {
		return
	}
	t.parts = append(t.parts, textPart{s: part, start: t.end, v: v})
	t.end += len(part)
}

// foldedValues are addFoldedKeys's, looked up by a name in any case.
type foldedValues struct {
	byKey map[string][]string
	name  []byte
	// one is where the first of used is kept.
	one requestValue
	// used are the values looked up so far, no more than the request holds.
	used []*requestValue
	// budget is charged for what is asked of each.
	budget *meter
}

func (f *foldedValues) all(name string) []string {
	f.name = f.name[:0]
	for i := range len(name) {
		f.name = append(f.name, asciiLower(name[i]))
	}
	return f.byKey[string(f.name)]
}

// of is the one value the request has for name, nil when it has none or
// several.
func (f *foldedValues) of(name string) *requestValue {
	f.budget.spend(variableSteps)
	vals := f.all(name)
	if len(vals) != 1 {
		return nil
	}
	for _, v := range f.used {
		if &v.vals[0] == &vals[0] {
			return v
		}
	}
	v := &f.one
	if len(f.used) > 0 {
		v = new(requestValue)
	}
	v.s, v.vals = vals[0], vals
	f.budget.spend(askedCount * scanSteps(len(v.s)))
	f.used = append(f.used, v)
	return v
}

// notASCII is whether a value looked up holds a byte outside ASCII.
func (f *foldedValues) notASCII() bool {
	return slices.ContainsFunc(f.used, func(v *requestValue) bool { return notASCII(v.s) })
}

// conditionTexts are a condition's values with their variables replaced,
// without the ones set finds null.
type conditionTexts struct {
	values foldedValues
	ds     []string
	// t is the one text, which each value overwrites, and few, key and
	// used are where its parts, a variable's folded key and the values looked
	// up start out.
	t    text
	work matchWork
	few  [4]textPart
	key  [32]byte
	used [2]*requestValue
}

var conditionTextsPool = sync.Pool{New: func() any {
	return &conditionTexts{values: foldedValues{byKey: make(map[string][]string)}}
}}

// newConditionTexts takes the texts from a pool, to which release gives them
// back. What relates them to the request's values spends budget.
func newConditionTexts(env Env, ds []string, budget *meter) *conditionTexts {
	c := conditionTextsPool.Get().(*conditionTexts) //nolint:errcheck,forcetypeassert // the pool holds nothing else
	c.ds = ds
	budget.spend(addFoldedKeys(c.values.byKey, env))
	c.values.budget = budget
	c.values.name, c.values.used = c.key[:0], c.used[:0]
	c.t.parts, c.t.work = c.few[:0], &c.work
	c.work.budget = budget
	return c
}

// release drops what c holds of the policy and the request, and all the memory
// a long pattern took but what matchWork.reset and a request's value bound.
func (c *conditionTexts) release() {
	clear(c.values.byKey)
	c.work.reset()
	*c = conditionTexts{
		values: foldedValues{byKey: c.values.byKey, one: requestValue{leaves: c.values.one.leaves[:0]}},
		work:   c.work,
	}
	conditionTextsPool.Put(c)
}

// contains is whether f holds for any of the texts. The text f is given holds
// until the next one.
func (c *conditionTexts) contains(f func(d *text) bool) bool {
	for _, d := range c.ds {
		if c.work.budget.refuses() {
			return false
		}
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
		return slices.ContainsFunc(vs, func(v string) bool {
			d.budget().spend(pairSteps(len(v)))
			return f(v, d)
		})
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
func textEqualFold(v string, d *text) bool {
	return d.eachPart(v, func(a, b string) bool {
		d.budget().spend(foldSteps(a))
		return rgwtext.EqualFold(a, b)
	})
}

// foldSteps is what it costs to compare s without regard to ASCII's case.
func foldSteps(s string) int { return len(s) / 4 }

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
	same, steps := t.compareRunes(v, eq)
	t.budget().spend(steps)
	return same
}

func (t *text) compareRunes(v string, eq func(a, b rune) bool) (same bool, steps int) {
	i := 0
	for v != "" {
		if i >= t.end {
			return false, steps
		}
		t.at(i)
		part := t.cur[i-t.base:]
		part = part[:min(len(part), len(v))]
		k := 0
		for k < len(part) {
			x, y := v[k], part[k]
			if x >= utf8.RuneSelf || y >= utf8.RuneSelf {
				break
			}
			if x != y && asciiLower(x) != asciiLower(y) {
				return false, steps + k
			}
			k++
		}
		if k > 0 {
			i, v = i+k, v[k:]
			steps += k
			continue
		}
		steps += runeSteps
		x, m := utf8.DecodeRuneInString(v)
		y, n := t.runeAt(i)
		if x != y {
			steps += mapSteps
			if !eq(x, y) {
				return false, steps
			}
		}
		i, v = i+n, v[m:]
	}
	return i == t.end, steps
}

// runeSteps is what it costs to decode and compare a character outside ASCII, and
// mapSteps to look for the other cases of one.
const (
	runeSteps = 4
	mapSteps  = 8
)

// textSimpleFold is strings.EqualFold, Unicode's simple folding.
func textSimpleFold(v string, d *text) bool { return d.eachRune(v, simpleFolded) }

func simpleFolded(a, b rune) bool {
	for r := unicode.SimpleFold(a); r != a; r = unicode.SimpleFold(r) {
		if r == b {
			return true
		}
	}
	return false
}

// textCaseMapped is whether v and d are equal character by character once
// each character is mapped to upper case and, where the two still differ, to
// lower case from there. It calls U+0130 and U+0131, a capital I with a dot
// and a small i without one, equal to I and to i, which Unicode's simple
// folding does not.
func textCaseMapped(v string, d *text) bool { return d.eachRune(v, caseMapped) }

func caseMapped(a, b rune) bool {
	a, b = unicode.ToUpper(a), unicode.ToUpper(b)
	return a == b || unicode.ToLower(a) == unicode.ToLower(b)
}
