package policy

import (
	"maps"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// Source is the object that the value of a condition key names, as the source
// of a copy is the one x-amz-copy-source names. A request can spell one object
// in many ways and put text beside its name, so a condition on the key is also
// judged on the object itself.
type Source struct {
	// Key is the condition key and Sent the value the request gives it.
	Key, Sent string
	// Names are the object's plain names, without a version.
	Names []string
	// Version is the version read, "" while it is not known.
	Version string
}

const versionParam = "?versionId="

// versioned are the source's names with its version, none while it is not known.
func (s *Source) versioned() []string {
	if s.Version == "" {
		return nil
	}
	names := make([]string, len(s.Names))
	for i, name := range s.Names {
		names[i] = name + versionParam + s.Version
	}
	return names
}

// SetSource has the conditions on s.Key judged on the object s describes beside
// the value the request sends, so that the spelling decides nothing in the
// requester's favor:
//   - In a Deny an operator that is not negated also holds where it holds on a
//     name of the object, alone or with the version read, and in an Allow a
//     negated one holds only where it holds on them all.
//   - In a Deny a negated operator also holds, and in an Allow one that is not
//     negated holds only, by whether a value of the condition names the object
//     (Condition.names): what the request sends beside the object's name matches
//     no value. A Deny's operator that is not negated also holds where one names
//     it.
//   - In a Deny a leading "/" of a value or of the value sent decides nothing
//     (slashed, respelled).
//
// A condition of an Allow on a key the environment lacks, as radosgw's lacks
// it for a part copy, must hold with the value sent too.
func (e *Env) SetSource(s Source) { e.source = &s }

// slashed is s with each of its names also written after a "/".
func (s *Source) slashed() Source {
	d := *s
	d.Names = slices.Clone(s.Names)
	for _, name := range s.Names {
		d.Names = append(d.Names, "/"+name)
	}
	return d
}

// respelled is e with the value sent for its source's key written without its
// leading "/", or with one where it has none.
func (e *Env) respelled() Env {
	c := e.Clone()
	for _, keys := range []map[string]*envValues{c.keys, c.deny} {
		if keys[c.source.Key] == nil {
			continue
		}
		sent, ok := strings.CutPrefix(c.source.Sent, "/")
		if !ok {
			sent = "/" + sent
		}
		keys[c.source.Key] = &envValues{added: []string{sent}, linked: []string{sent}}
	}
	return c
}

// excludesSource is whether c is a string or an ARN condition by a negated
// operator on the key of env's source.
func (c Condition) excludesSource(env *readings) bool {
	s := env.env.source
	return s != nil && c.Op.negated() && c.Op.comparesText() && rgwtext.EqualFold(c.Key, s.Key)
}

// with is e with key holding value alone. It shares the other keys' values with
// e, which no evaluation changes.
func (e *Env) with(key, value string) Env {
	keys := maps.Clone(e.keys)
	if keys == nil {
		keys = make(map[string]*envValues)
	}
	keys[key] = &envValues{added: []string{value}, linked: []string{value}}
	return Env{keys: keys, unsent: e.unsent}
}

// deniesSource is whether c, a condition of a Deny, holds on the source env's
// environment has for its key.
func (c Condition) deniesSource(env *readings, sem Semantics) bool {
	s := env.env.source
	if s == nil || !rgwtext.EqualFold(c.Key, s.Key) {
		return false
	}
	ctx, d := env.forDeny(), s.slashed()
	if c.Op.negated() {
		return c.Op.comparesText() && !c.names(&d, &ctx, sem)
	}
	return slices.ContainsFunc(slices.Concat(d.Names, d.versioned()), func(name string) bool {
		return c.EvalFor(ctx.with(s.Key, name), sem, Deny)
	}) || c.Op.comparesText() && c.names(&d, &ctx, sem)
}

// allowsSource is whether c, a condition of an Allow, holds on the source env's
// environment has for its key, true where it has none.
func (c Condition) allowsSource(env *readings, sem Semantics) bool {
	s := env.env.source
	if s == nil || !rgwtext.EqualFold(c.Key, s.Key) {
		return true
	}
	on := []string{s.Sent}
	switch {
	case c.Op.negated():
		on = slices.Concat(on, s.Names, s.versioned())
	case c.Op.comparesText() && !c.names(s, &env.env, sem):
		return false
	}
	return !slices.ContainsFunc(on, func(value string) bool { return !c.EvalFor(env.env.with(s.Key, value), sem, Allow) })
}

// comparesText is whether o is a string or an ARN operator.
func (o Operator) comparesText() bool { return !o.typed() && o != OpNull }

// matching is the operator that holds on the values a negated o does not, and any
// other operator itself.
func (o Operator) matching() Operator {
	switch o {
	case OpStringNotEquals:
		return OpStringEquals
	case OpStringNotEqualsIgnoreCase:
		return OpStringEqualsIgnoreCase
	case OpStringNotLike:
		return OpStringLike
	case OpArnNotEquals, OpArnNotLike:
		return OpArnLike
	}
	return o
}

// names is whether one of c's values matches s. A value is read as the
// header is, less one leading "/" and with its escapes decoded, so that a policy
// may name the object by any spelling the header may. One that names a version
// is matched with the version read, and any other with the name alone, so that
// neither a version's id nor the parameter that holds it stands for a part of the
// key.
func (c Condition) names(s *Source, env *Env, sem Semantics) bool {
	c.Op, c.IfExists = c.Op.matching(), false
	return slices.ContainsFunc(c.Values, func(v string) bool {
		c.budget.spend(scanSteps(len(v)))
		v = decodedName(strings.TrimPrefix(v, "/"))
		on := s.Names
		if containsText(v, versionParam[1:]) {
			on = s.versioned()
		}
		one := c
		one.Values = []string{v}
		return slices.ContainsFunc(on, func(name string) bool { return one.EvalFor(env.with(s.Key, name), sem, Deny) })
	})
}

// decodedName is v with its escapes decoded, and v itself where one is malformed. A
// "?", a wildcard in some values, starts no query, in which a "+" would be a space.
func decodedName(v string) string {
	parts := strings.Split(v, "?")
	for i, part := range parts {
		decoded, ok := rgwtext.URLDecodeOK(part, false)
		if !ok {
			return v
		}
		parts[i] = decoded
	}
	return strings.Join(parts, "?")
}

// containsText is whether s holds text once ASCII letters are folded.
func containsText(s, text string) bool {
	for i := 0; i+len(text) <= len(s); i++ {
		if rgwtext.EqualFold(s[i:i+len(text)], text) {
			return true
		}
	}
	return false
}
