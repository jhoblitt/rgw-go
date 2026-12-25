package policy

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// The functions of this file are the ones text replaced: they join each value
// that names variables before they compare it, and the specs hold the answers
// over a text to theirs.

func wholeLike(v, d string) bool {
	star, from := -1, 0
	i, j := 0, 0
	for i < len(v) {
		if j < len(d) {
			switch d[j] {
			case '*':
				star, from = j, i
				j++
				continue
			case '?':
				_, n := utf8.DecodeRuneInString(v[i:])
				i += n
				j++
				continue
			}
			if v[i] == d[j] {
				i++
				j++
				continue
			}
		}
		if star < 0 {
			return false
		}
		_, n := utf8.DecodeRuneInString(v[from:])
		from += n
		i, j = from, star+1
	}
	for j < len(d) && d[j] == '*' {
		j++
	}
	return j == len(d)
}

func wholeComponents(v, d string, like func(v, d string) bool) bool {
	vs, ds := strings.SplitN(v, ":", 6), strings.SplitN(d, ":", 6)
	if len(vs) != 6 || len(ds) != 6 {
		return false
	}
	for k := range vs {
		if !like(vs[k], ds[k]) {
			return false
		}
	}
	return true
}

func wholeARNLike(v, d string) bool { return wholeComponents(v, d, wholeLike) }

func wholeARNLikeUnits(v, d string) bool { return wholeComponents(v, d, wholeLikeUnits) }

func wholeLikeUnits(v, d string) bool {
	vu, du := utf16Units(v), utf16Units(d)
	star, from := -1, 0
	i, j := 0, 0
	for i < len(vu) {
		if j < len(du) {
			if du[j] == '*' {
				star, from = j, i
				j++
				continue
			}
			if du[j] == '?' || du[j] == vu[i] {
				i++
				j++
				continue
			}
		}
		if star < 0 {
			return false
		}
		from++
		i, j = from, star+1
	}
	for j < len(du) && du[j] == '*' {
		j++
	}
	return j == len(du)
}

func utf16Units(s string) []rune {
	units := make([]rune, 0, len(s))
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			units = append(units, unicode.MaxRune+1+rune(s[i]))
		case r > 0xFFFF:
			hi, lo := utf16.EncodeRune(r)
			units = append(units, hi, lo)
		default:
			units = append(units, r)
		}
		i += n
	}
	return units
}

func wholeForm(op Operator) (match func(v, d string) bool, holds func(vs, ds []string, f func(v, d string) bool) bool, ok bool) {
	var unmetered *meter
	switch op {
	case OpStringEquals, OpForAnyValueStringEquals:
		return equal[string], anyPair, true
	case OpStringEqualsIgnoreCase, OpForAnyValueStringEqualsIgnoreCase:
		return rgwtext.EqualFold, anyPair, true
	case OpStringLike, OpForAnyValueStringLike:
		return unmetered.stringLike, anyPair, true
	case OpArnEquals, OpArnLike:
		return unmetered.arnLike, anyPair, true
	case OpForAllValuesStringEquals:
		return equal[string], allPairs, true
	case OpForAllValuesStringEqualsIgnoreCase:
		return rgwtext.EqualFold, allPairs, true
	case OpForAllValuesStringLike:
		return unmetered.stringLike, allPairs, true
	case OpStringNotEquals:
		return equal[string], nonePair, true
	case OpStringNotEqualsIgnoreCase:
		return rgwtext.EqualFold, nonePair, true
	case OpStringNotLike:
		return unmetered.stringLike, nonePair, true
	case OpArnNotEquals, OpArnNotLike:
		return unmetered.arnLike, nonePair, true
	}
	return nil, nil, false
}

func nonePair(vs, ds []string, f func(v, d string) bool) bool { return !anyPair(vs, ds, f) }

func wholeValue(values map[string][]string, d string) (value string, ok bool) {
	var b strings.Builder
	for {
		i := strings.Index(d, "${")
		if i < 0 {
			b.WriteString(d)
			return b.String(), true
		}
		n := strings.IndexByte(d[i+2:], '}')
		if n < 0 {
			b.WriteString(d)
			return b.String(), true
		}
		name, def, hasDefault := strings.Cut(d[i+2:i+2+n], ", '")
		hasDefault = hasDefault && strings.HasSuffix(def, "'")
		val := strings.TrimSuffix(def, "'")
		if vals := values[asciiLowerString(name)]; len(vals) == 1 {
			val = vals[0]
		} else if !hasDefault {
			return "", false
		}
		b.WriteString(d[:i])
		b.WriteString(val)
		d = d[i+2+n+1:]
	}
}

func wholeQuestionMark(s string) bool { return strings.Contains(s, "?") }

func caseMappedEqual(a, b string) bool {
	for a != "" && b != "" {
		x, n := utf8.DecodeRuneInString(a)
		y, m := utf8.DecodeRuneInString(b)
		x, y = unicode.ToUpper(x), unicode.ToUpper(y)
		if x != y && unicode.ToLower(x) != unicode.ToLower(y) {
			return false
		}
		a, b = a[n:], b[m:]
	}
	return a == "" && b == ""
}

func wholeHolds(c Condition, env Env, vs []string) bool {
	match, holds, ok := wholeForm(c.Op)
	if !ok {
		return false
	}
	named := false
	for _, d := range c.Values {
		if strings.Contains(d, "${*}") || strings.Contains(d, "${?}") || strings.Contains(d, "${$}") {
			return true
		}
		named = named || strings.Contains(d, "${")
	}
	if !named {
		return false
	}
	values := valuesByFoldedKey(env)
	var ds []string
	for _, d := range c.Values {
		if !strings.Contains(d, "${") {
			ds = append(ds, d)
		} else if v, ok := wholeValue(values, d); ok {
			ds = append(ds, v)
		}
	}
	if c.Op.negated() {
		return slices.ContainsFunc(vs, func(v string) bool { return holds([]string{v}, ds, match) })
	}
	return holds(vs, ds, match)
}

func wholeAnswer(c Condition, env Env) (holds, defined bool) {
	vs := env.Lookup(c.Key)
	if c.Op == OpNull {
		if c.IfExists || len(c.Values) != 1 || (c.Values[0] != "true" && c.Values[0] != "false") {
			return false, false
		}
		return c.Values[0] == "false", true
	}
	if len(c.Values) == 0 || (len(vs) > 1 && !c.Op.forSet()) {
		return false, false
	}
	if match, form, ok := wholeForm(c.Op); ok {
		values := valuesByFoldedKey(env)
		var ds []string
		for _, d := range c.Values {
			if !wholeDefined(values, d, c.Op.matchesPatterns()) {
				return false, false
			}
			if v, ok := wholeValue(values, d); ok {
				ds = append(ds, v)
			}
		}
		var units func(v, d string) bool
		switch {
		case c.Op.matchesARNs():
			if slices.ContainsFunc(append(slices.Clone(vs), ds...), lacksARNComponents) {
				return false, false
			}
			match, units = wholeARNLike, wholeARNLikeUnits
		case c.Op.matchesPatterns():
			match, units = wholeLike, wholeLikeUnits
		}
		holds = form(vs, ds, match)
		if units != nil && slices.ContainsFunc(ds, wholeQuestionMark) && slices.ContainsFunc(vs, beyondBMP) &&
			form(vs, ds, units) != holds {
			return false, false
		}
		if c.Op.ignoresCase() && (form(vs, ds, strings.EqualFold) != holds || form(vs, ds, caseMappedEqual) != holds) {
			return false, false
		}
		return holds, true
	}
	if slices.ContainsFunc(c.Values, func(d string) bool { return strings.Contains(d, "${") }) {
		return false, false
	}
	return c.amazonTyped(vs[0])
}

func wholeDefined(values map[string][]string, d string, patterns bool) bool {
	for {
		i := strings.Index(d, "${")
		if i < 0 {
			return true
		}
		n := strings.IndexByte(d[i+2:], '}')
		if n < 0 {
			return true
		}
		inner := d[i+2 : i+2+n]
		name, def, hasDefault := strings.Cut(inner, ", '")
		switch {
		case inner == "*" || inner == "?" || inner == "$":
			return false
		case hasDefault && (!strings.HasSuffix(def, "'") || strings.Contains(strings.TrimSuffix(def, "'"), "'")):
			return false
		case strings.ContainsAny(name, "',{} "):
			return false
		}
		vals := values[asciiLowerString(name)]
		if len(vals) > 1 || (patterns && len(vals) == 1 && strings.ContainsAny(vals[0], "*?")) {
			return false
		}
		if patterns && len(vals) == 0 && hasDefault && strings.ContainsAny(def, "*?") {
			return false
		}
		d = d[i+2+n+1:]
	}
}

// valuesByFoldedKey is addFoldedKeys as it was with the joined values.
func valuesByFoldedKey(env Env) map[string][]string {
	m := make(map[string][]string, len(env.keys))
	for key, v := range env.keys {
		b := []byte(key)
		for i, c := range b {
			b[i] = asciiLower(c)
		}
		m[string(b)] = append(m[string(b)], v.added...)
	}
	return m
}
