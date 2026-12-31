package policy

import (
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// Env is rgw::IAM::Environment
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.h#L326 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.h#L345 at v20.2.4),
// the condition keys of a request and their values. It is a
// std::unordered_multimap, so a key may hold several values, equal ones
// included, and a key with no values is absent, which is what the Null
// operator and IfExists test. The zero value is an empty Env. A copy shares
// its values, as a map does; Clone makes an independent one.
//
// libstdc++ keeps each key's values together in the table's list, and find
// returns the first of them, so which value a typed condition reads depends
// on where each value was linked. v19.2.6 is built with GCC 11.5, whose
// emplace links each value before the key's others (bits/hashtable.h:859-860,
// :1988-2001, :2040-2086). v20.2.4 is built with GCC 13.3, whose emplace
// links a value right after the key's first while the table holds 20 pairs
// or fewer, and before it once the table holds more
// (bits/hashtable.h:867-868, :2118-2159, :2198-2244; 20 is
// __small_size_threshold for std::hash<std::string>,
// bits/hashtable_policy.h:294-299, bits/basic_string.h:4453). Erasing a value
// and rehashing leave the others in place. Env keeps both orders so that Find
// answers as either release does.
type Env struct {
	keys map[string]*envValues
	// unsent are the keys MarkUnsent names.
	unsent []string
	// sentKeys are keys without those unsent names, where forAllow has built
	// them for every condition to read.
	sentKeys map[string]*envValues
	// absent are the keys MarkAbsent names.
	absent []string
	// also are the keys and values SetAlso sets.
	also map[string]string
	// allow are the readings SetForAllow and MarkAbsentForAllow record.
	allow []allowReading
	// allowUnknown are the keys MarkUnknownForAllow names.
	allowUnknown []string
	// deny are the keys SetForDeny and AddForDeny name, with the values they
	// give them.
	deny map[string]*envValues
	// denyOr are the second readings SetForDenyOr and SetForDenyOrAbsent
	// record, by key.
	denyOr map[string][]reading
	// denyUnknown are the keys SetForDenyUnknown names.
	denyUnknown []string
	// denyUnknownUnder are the prefixes SetForDenyUnknownUnder names.
	denyUnknownUnder []string
	// open is the prefix LeaveOpen names, "" for none.
	open string
	// other is what SetOtherForDeny sets, nil when it set nothing.
	other *otherEnv
	// source is what SetSource sets, nil when it set nothing.
	source *Source
	// budget is what SetBudget sets.
	budget *Budget
}

// reading is a reading of a key Amazon's texts leave open: value alone, or no
// value when absent is set.
type reading struct {
	value  string
	absent bool
}

// allowReading is Amazon S3's reading of key, which an Allow needs to hold on
// too.
type allowReading struct {
	key string
	reading
}

// otherEnv is an environment that differs from the one that holds it in keys
// that begin with prefix alone.
type otherEnv struct {
	prefix string
	env    Env
}

// envValues are one key's values.
type envValues struct {
	// added is in the order the values were added. v19.2.6's list holds them
	// in the reverse order.
	added []string
	// linked is the order v20.2.4's list holds them in.
	linked []string
}

// smallSizeThreshold is libstdc++'s __small_size_threshold for a table keyed
// by std::string, which GCC 13.3 has and GCC 11.5 lacks: up to this many
// pairs, emplace links a value after the first one of its key.
const smallSizeThreshold = 20

// RequestObjectTagKeys is the condition key that holds the key of each tag a
// request sets, which no radosgw sets. It is the one key a request may hold
// several values of by its meaning, which take a set operator: "Multivalued
// condition keys require a set operator"
// (https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_multi-value-conditions.md?plain=1#L46).
const RequestObjectTagKeys = "s3:RequestObjectTagKeys"

// namesTagKeys is whether one of c's values names, as a variable, the
// RequestObjectTagKeys that e holds, which has no meaning: "You can't use a
// multivalued condition key as a variable"
// (https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_variables.md?plain=1#L56).
func (e *Env) namesTagKeys(c Condition) bool {
	return e.keys[RequestObjectTagKeys] != nil && c.valueNames([]string{RequestObjectTagKeys})
}

// SetBudget makes the evaluations of the environment share budget, that of
// their request. Without it an evaluation costs whatever its policy makes it
// cost.
func (e *Env) SetBudget(budget *Budget) { e.budget = budget }

// Add is emplace: it adds value to key's values, an empty value included.
func (e *Env) Add(key, value string) {
	held := e.pairs()
	if e.keys == nil {
		e.keys = make(map[string]*envValues)
	}
	addValue(e.keys, key, value, held)
}

// addValue links value to key's in keys as emplace does in a table that holds
// held pairs.
func addValue(keys map[string]*envValues, key, value string, held int) {
	v := keys[key]
	if v == nil {
		keys[key] = &envValues{added: []string{value}, linked: []string{value}}
		return
	}
	v.added = append(v.added, value)
	at := 1
	if held > smallSizeThreshold {
		at = 0
	}
	v.linked = slices.Insert(v.linked, at, value)
}

// pairs is size(): every value of every key.
func (e *Env) pairs() int {
	n := 0
	for _, v := range e.keys {
		n += len(v.added)
	}
	return n
}

// Lookup returns a copy of key's values in the order they were added, or nil
// when key is absent. The operators that read every value of a key, through
// equal_range, do not depend on the order; the typed ones read one value,
// which Find gives.
func (e *Env) Lookup(key string) []string {
	if v := e.keys[key]; v != nil {
		return slices.Clone(v.added)
	}
	return nil
}

// Find is env.find(key)->second, the one value radosgw's typed condition
// operators, Numeric, Date, Bool, BinaryEquals, IpAddress and NotIpAddress,
// read
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L856,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_iam_policy.cc#L880 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L875,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L900 at v20.2.4):
// the first of key's values in libstdc++'s linked order, as the type's doc
// describes. Unless sem.FindKeepsFirstValue, that is the value added last.
// With it, that is the first value of v20.2.4's order, where a value added
// while the Env holds 20 pairs or fewer goes after the first and one added
// past 20 pairs goes before it; once the first is removed, the next in that
// order is first. ok is false when key is absent.
func (e *Env) Find(key string, sem Semantics) (value string, ok bool) {
	v := e.keys[key]
	if v == nil {
		return "", false
	}
	if sem.FindKeepsFirstValue {
		return v.linked[0], true
	}
	return v.added[len(v.added)-1], true
}

// keysFolding returns the keys e holds whose names equal name once ASCII
// letters are folded, name itself among them when e holds it, in no
// particular order.
func (e *Env) keysFolding(name string, budget *meter) []string {
	var keys []string
	for k := range e.keys {
		if len(k) == len(name) {
			budget.spend(foldSteps(name))
		}
		if rgwtext.EqualFold(k, name) {
			keys = append(keys, k)
		}
	}
	return keys
}

// Remove erases every pair equal to (key, value), as rgw_iam_remove_objtags
// erases a copy source's tags
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L651-L699 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L681-L729 at v20.2.4);
// a key left with no values is removed.
func (e *Env) Remove(key, value string) {
	v := e.keys[key]
	if v == nil {
		return
	}
	equal := func(s string) bool { return s == value }
	v.added = slices.DeleteFunc(v.added, equal)
	v.linked = slices.DeleteFunc(v.linked, equal)
	if len(v.added) == 0 {
		delete(e.keys, key)
	}
}

// Clone returns a copy of e that shares its Budget and no other storage.
func (e *Env) Clone() Env {
	c := Env{
		keys:   make(map[string]*envValues, len(e.keys)),
		unsent: slices.Clone(e.unsent),
		absent: slices.Clone(e.absent),
		also:   maps.Clone(e.also),
		allow:  slices.Clone(e.allow),
		deny:   make(map[string]*envValues, len(e.deny)),
		denyOr: make(map[string][]reading, len(e.denyOr)),
		budget: e.budget,

		allowUnknown: slices.Clone(e.allowUnknown),

		denyUnknown: slices.Clone(e.denyUnknown),
		open:        e.open,

		denyUnknownUnder: slices.Clone(e.denyUnknownUnder),
		source:           e.source,
	}
	for key, v := range e.keys {
		c.keys[key] = &envValues{added: slices.Clone(v.added), linked: slices.Clone(v.linked)}
	}
	for key, v := range e.deny {
		c.deny[key] = &envValues{added: slices.Clone(v.added), linked: slices.Clone(v.linked)}
	}
	for key, rs := range e.denyOr {
		c.denyOr[key] = slices.Clone(rs)
	}
	if e.other != nil {
		c.other = &otherEnv{prefix: e.other.prefix, env: e.other.env.Clone()}
	}
	return c
}

// MarkUnsent records that key holds only the value radosgw adds for a header
// the request does not send, or sends setting nothing, as it adds
// s3:x-amz-acl empty. A statement is judged with the key as radosgw holds it
// and without it: one that allows needs each condition to hold both ways
// (Condition.EvalFor), and one that denies holds where its conditions hold
// either way (Statement.EvalConditions).
func (e *Env) MarkUnsent(key string) {
	if !slices.Contains(e.unsent, key) {
		e.unsent = append(e.unsent, key)
	}
}

// MarkAbsent records that Amazon S3's request context holds no key where
// radosgw's holds one, as radosgw names the user of an anonymous request. Each
// condition of a statement is judged on both: one that allows needs each to
// hold on both, and one that denies takes each to hold where it holds on either
// (Statement.EvalConditions). MarkUnsent's keys are kept apart, since a Deny
// judges its conditions on those all together.
func (e *Env) MarkAbsent(key string) { e.absent = append(e.absent, key) }

// SetAlso records that Amazon S3's request context holds key with other alone,
// where radosgw's holds another value. Each condition of a statement is judged
// on both, as MarkAbsent describes.
func (e *Env) SetAlso(key, other string) {
	if e.also == nil {
		e.also = make(map[string]string)
	}
	e.also[key] = other
}

// SetForAllow records that Amazon S3's request context holds key with value
// alone, where radosgw's holds none: each condition of a statement that allows
// needs to hold on both. A statement that denies never reads it; SetForDeny
// gives it the key.
func (e *Env) SetForAllow(key, value string) {
	e.addForAllow(allowReading{key: key, value: value})
}

// MarkAbsentForAllow is MarkAbsent for a statement that allows alone.
func (e *Env) MarkAbsentForAllow(key string) {
	e.addForAllow(allowReading{key: key, absent: true})
}

// MarkUnknownForAllow records that no value of key would tell this requester
// from another. A condition of a statement that allows does not hold where it
// reads the key, as its own or as a variable, whatever its operator: with the key
// absent, an IfExists, a ForAllValues or a negated one would. A statement that
// denies reads the key's values as before.
func (e *Env) MarkUnknownForAllow(key string) {
	e.allowUnknown = append(e.allowUnknown, key)
}

// ForResource is e as a policy of the requested resource reads it, where such a
// policy names the requester otherwise than the requester's own policies do: with
// key holding value alone, which is all an Allow then reads, and, for a Deny,
// each value it held before beside it. It shares e's other storage, and marks no
// key itself, so neither is to be changed afterwards but by MarkUnknownForAllow.
func (e *Env) ForResource(key, value string) Env {
	c := *e
	c.allowUnknown = slices.Clip(c.allowUnknown)
	var before []string
	if v := e.keys[key]; v != nil {
		before = v.added
	}
	c.keys = maps.Clone(e.keys)
	if c.keys == nil {
		c.keys = make(map[string]*envValues)
	}
	c.keys[key] = &envValues{added: []string{value}, linked: []string{value}}
	or := slices.Clone(e.denyOr[key])
	for _, v := range before {
		or = append(or, reading{value: v})
	}
	c.denyOr = maps.Clone(e.denyOr)
	if c.denyOr == nil {
		c.denyOr = make(map[string][]reading)
	}
	c.denyOr[key] = slices.DeleteFunc(or, func(r reading) bool { return !r.absent && r.value == value })
	if e.other != nil {
		c.other = &otherEnv{prefix: e.other.prefix, env: e.other.env.ForResource(key, value)}
	}
	return c
}

func (e *Env) addForAllow(r allowReading) {
	if e.allow == nil {
		// Few requests have more readings than this.
		e.allow = make([]allowReading, 0, 3)
	}
	e.allow = append(e.allow, r)
}

// withAlso is a copy of e's keys, with each key SetAlso names holding the value
// it was set to, alone. It shares the other keys' values with e, which no
// evaluation changes.
func (e *Env) withAlso() map[string]*envValues {
	keys := make(map[string]*envValues, len(e.keys)+len(e.also))
	maps.Copy(keys, e.keys)
	for key, value := range e.also {
		keys[key] = &envValues{added: []string{value}, linked: []string{value}}
	}
	return keys
}

// forAllow is the request context an Allow's conditions also need to hold on
// where MarkAbsent, SetAlso, MarkAbsentForAllow or SetForAllow names a key: e
// with the values set, and with the absent keys as MarkUnsent's.
func (e *Env) forAllow() Env {
	c := Env{keys: e.withAlso(), unsent: slices.Concat(e.unsent, e.absent)}
	for _, r := range e.allow {
		if r.absent {
			c.unsent = append(c.unsent, r.key)
			continue
		}
		c.keys[r.key] = &envValues{added: []string{r.value}, linked: []string{r.value}}
	}
	c.sentKeys = c.sent().keys
	return c
}

// withoutUnsent is a copy of e with the keys MarkUnsent names absent, and
// whether it names any.
func (e *Env) withoutUnsent() (Env, bool) {
	if len(e.unsent) == 0 {
		return Env{}, false
	}
	c := e.Clone()
	for _, key := range c.unsent {
		delete(c.keys, key)
	}
	c.unsent = nil
	if c.other != nil {
		if other, ok := c.other.env.withoutUnsent(); ok {
			c.other = &otherEnv{prefix: c.other.prefix, env: other}
		}
	}
	return c, true
}

// onlyUnsent is whether the request sends name in no ASCII case and MarkUnsent
// names it in some: Amazon S3 finds the key absent where e holds it.
func (e *Env) onlyUnsent(name string, budget *meter) bool {
	folds := func(key string) bool { return rgwtext.EqualFold(key, name) }
	return slices.ContainsFunc(e.unsent, folds) &&
		!slices.ContainsFunc(e.keysFolding(name, budget), func(key string) bool { return !slices.Contains(e.unsent, key) })
}

// knownAbsent is whether Amazon S3's request context lacks the key name, in any
// case, wherever e does: a header or a parameter the request sends or not; a name
// or a subuser the requester has or not; a tag of the requester, which no user of
// radosgw has; a key MarkUnsent names; and one an Allow is judged on forAllow's
// reading of as well. Every other key e lacks may be one Amazon S3 sets.
func (e *Env) knownAbsent(name string) bool {
	folds := func(key string) bool { return rgwtext.EqualFold(key, name) }
	const tag = "aws:PrincipalTag/"
	return len(name) > len(tag) && rgwtext.EqualFold(name[:len(tag)], tag) ||
		slices.ContainsFunc([]string{"aws:Referer", "aws:UserAgent", "aws:username", "rgw:subuser", "s3:prefix", "s3:delimiter"}, folds) ||
		slices.ContainsFunc(e.unsent, folds) ||
		slices.ContainsFunc(e.allow, func(r allowReading) bool { return folds(r.key) })
}

// otherSpellings returns the keys the request sends whose names differ from
// name in the case of their letters alone, in no particular order, and whether
// ASCII's letters are all they differ in. A letter outside ASCII is compared by
// Unicode's simple folding and by case mapping, either of which may be Amazon
// S3's.
func (e *Env) otherSpellings(name string, budget *meter) (keys []string, settled bool) {
	settled = true
	d := plainText(name)
	for key := range e.keys {
		if key == name || slices.Contains(e.unsent, key) {
			continue
		}
		same, steps := d.compareRunes(key, simpleFolded)
		if !same {
			var more int
			same, more = d.compareRunes(key, caseMapped)
			steps += more
		}
		budget.spend(steps)
		if same {
			keys = append(keys, key)
			settled = settled && rgwtext.EqualFold(key, name)
		}
	}
	return keys, settled
}

// sent is e without the keys MarkUnsent names. It shares the other keys'
// values with e, which no evaluation changes.
func (e *Env) sent() Env {
	if len(e.unsent) == 0 {
		return *e
	}
	if e.sentKeys != nil {
		return Env{keys: e.sentKeys}
	}
	keys := maps.Clone(e.keys)
	for _, key := range e.unsent {
		delete(keys, key)
	}
	return Env{keys: keys}
}

// SetForDeny records that Amazon S3's request context holds key with value
// alone, where radosgw's holds no value for it or another one. A statement
// that allows never reads it. One that denies reads it in place of key's
// values here, beside radosgw's reading of the environment as built
// (Statement.EvalConditions).
func (e *Env) SetForDeny(key, value string) {
	if e.deny == nil {
		e.deny = make(map[string]*envValues)
	}
	e.deny[key] = &envValues{added: []string{value}, linked: []string{value}}
}

// AddForDeny is SetForDeny for a key that may hold several values: it adds value
// to those the calls before it gave key.
func (e *Env) AddForDeny(key, value string) {
	if e.deny == nil {
		e.deny = make(map[string]*envValues)
	}
	addValue(e.deny, key, value, 0)
}

// forDeny is e with each key SetForDeny and AddForDeny name holding the values
// they gave it, alone: the request context a Deny's conditions read. It shares the
// other keys' values with e, which no evaluation changes.
func (e *Env) forDeny() Env {
	if len(e.deny) == 0 {
		return *e
	}
	keys := make(map[string]*envValues, len(e.keys)+len(e.deny))
	maps.Copy(keys, e.keys)
	maps.Copy(keys, e.deny)
	return Env{keys: keys}
}

// SetForDenyOr records that Amazon's texts leave key open between the value
// SetForDeny sets and other: a Deny's condition also holds where it holds on
// Amazon S3's request context with key holding other alone. A statement that
// allows never reads it.
func (e *Env) SetForDenyOr(key, other string) {
	e.addDenyOr(key, reading{value: other})
}

// SetForDenyOrAbsent records that Amazon's texts leave key open between the
// value SetForDeny sets and none: a Deny's condition also holds where it
// holds on Amazon S3's request context without key. A statement that allows
// never reads it.
func (e *Env) SetForDenyOrAbsent(key string) {
	e.addDenyOr(key, reading{absent: true})
}

// SetForDenyUnknown records that Amazon S3's request context holds key with a
// value the gateway cannot tell. A Deny's condition that reads the key, as its
// own or as a variable, holds whatever its operator, since a value that is not
// known cannot show that the Deny does not apply. A statement that allows
// never reads it.
func (e *Env) SetForDenyUnknown(key string) {
	e.denyUnknown = append(e.denyUnknown, key)
}

// SetForDenyUnknownUnder is SetForDenyUnknown for every key that begins with
// prefix, whatever the case of ASCII's letters: which of them the request has is
// not known either.
func (e *Env) SetForDenyUnknownUnder(prefix string) {
	e.denyUnknownUnder = append(e.denyUnknownUnder, prefix)
}

// LeaveOpen makes the evaluations of e those most in the requester's favor that
// any values of the keys that begin with prefix, whatever the case of ASCII's
// letters, could give: a condition that reads one, as its own key or as a
// variable, holds in a statement that allows and does not hold in one that
// denies. What is refused so is refused whatever the values are, and needs none
// of them found. What is allowed so is not decided.
func (e *Env) LeaveOpen(prefix string) { e.open = prefix }

func (e *Env) addDenyOr(key string, r reading) {
	if e.denyOr == nil {
		e.denyOr = make(map[string][]reading)
	}
	e.denyOr[key] = append(e.denyOr[key], r)
}

// SetOtherForDeny records an environment a Deny is judged on beside e: each of
// its conditions also holds where it holds on other, by every reading a Deny
// has of an environment (Statement.EvalConditions). A statement that allows
// never reads it. other is e but for keys that begin with prefix, whatever the
// case of ASCII's letters, so a condition that reads none of those is judged on
// e alone.
func (e *Env) SetOtherForDeny(prefix string, other Env) {
	e.other = &otherEnv{prefix: prefix, env: other}
}

// readsForAllow is whether c reads a key that Amazon S3 reads otherwise for an
// Allow: one of apart, the keys setApart returns, or one SetForAllow or
// MarkAbsentForAllow names.
func (e *Env) readsForAllow(c Condition, apart []string) bool {
	return c.readsAny(apart) || slices.ContainsFunc(e.allow, func(r allowReading) bool { return c.readsAny([]string{r.key}) })
}

// setApart are the keys MarkAbsent and SetAlso name, whose readings go
// together: radosgw's values of them all, or Amazon S3's.
func (e *Env) setApart() []string {
	return slices.AppendSeq(slices.Clone(e.absent), maps.Keys(e.also))
}

// denyReading is a request context a Deny reads beside forDeny. differs are
// the sets of keys it holds otherwise than forDeny does.
type denyReading struct {
	env     Env
	differs [][]string
}

// forDenyOr is the request contexts a Deny reads beside forDeny: every
// combination of Amazon S3's reading of the keys set apart with the second
// readings SetForDenyOr and SetForDenyOrAbsent record, but
// the one forDeny is.
func (e *Env) forDenyOr() []denyReading {
	all := []denyReading{{env: e.forDeny()}}
	if apart := e.setApart(); len(apart) > 0 {
		amazon := all[0].env
		amazon.also = e.also
		keys := amazon.withAlso()
		for _, key := range e.absent {
			delete(keys, key)
		}
		all = append(all, denyReading{env: Env{keys: keys}, differs: [][]string{apart}})
	}
	for key, rs := range e.denyOr {
		for i := range all {
			from := &all[i]
			for _, r := range rs {
				keys := maps.Clone(from.env.keys)
				if keys == nil {
					keys = make(map[string]*envValues)
				}
				if r.absent {
					delete(keys, key)
				} else {
					keys[key] = &envValues{added: []string{r.value}, linked: []string{r.value}}
				}
				all = append(all, denyReading{env: Env{keys: keys}, differs: slices.Concat(from.differs, [][]string{{key}})})
			}
		}
	}
	return all[1:]
}

// answers is whether c is to be judged on r: it reads some key of each set r
// holds otherwise. Where it reads none of one, it answers as on the reading
// that leaves that set as forDeny has it.
func (r denyReading) answers(c Condition) bool {
	return !slices.ContainsFunc(r.differs, func(keys []string) bool { return !c.readsAny(keys) })
}

// readsAny is whether c reads one of keys, as its own key or as a variable, in
// any case of ASCII's letters. A value names a variable's key somewhere in its
// text, and radosgw takes the key from the last value of a condition that names
// a variable, whatever that value is (runtimeKey).
func (c Condition) readsAny(keys []string) bool {
	if len(keys) == 0 {
		return false
	}
	return slices.ContainsFunc(keys, func(key string) bool { return rgwtext.EqualFold(c.Key, key) }) || c.valueNames(keys)
}

// readsUnder is readsAny for every key that begins with prefix.
func (c Condition) readsUnder(prefix string) bool {
	return len(c.Key) >= len(prefix) && rgwtext.EqualFold(c.Key[:len(prefix)], prefix) || c.valueNames([]string{prefix})
}

// valueNames is whether one of c's values may name, as a variable, one of keys
// or a key that begins with one.
func (c Condition) valueNames(keys []string) bool {
	return slices.ContainsFunc(c.Values, func(v string) bool {
		if !c.IsRuntime && !strings.Contains(v, "$") {
			return false
		}
		c.budget.spend(len(keys) * (valueSteps + foldSteps(v) + strings.Count(v, ":")))
		return slices.ContainsFunc(keys, func(key string) bool { return containsFold(v, key) })
	})
}

// containsFold is whether s holds key, a condition key's name or the start of
// one that holds its colon, once ASCII letters are folded. It looks for that
// colon, which few texts repeat.
func containsFold(s, key string) bool {
	colon := strings.IndexByte(key, ':')
	for at := 0; ; at++ {
		i := strings.IndexByte(s[at:], ':')
		if i < 0 {
			return false
		}
		at += i
		if from := at - colon; from >= 0 && from+len(key) <= len(s) && rgwtext.EqualFold(s[from:from+len(key)], key) {
			return true
		}
	}
}

// readings are the request contexts an evaluation judges conditions on, each
// built when first asked for and then kept for every statement.
type readings struct {
	env Env
	// setApart are the keys env.setApart returns.
	setApart []string
	forDeny  func() Env
	others   func() []denyReading
	forAllow func() Env
	// bare is the readings of env without the keys MarkUnsent names, nil when
	// it names none.
	bare func() *readings
	// other is the readings of the environment env.SetOtherForDeny set, nil
	// when it set none.
	other func() *readings
	// respelled is the readings of env.respelled, nil when env has no
	// source.
	respelled func() *readings
	// budget is what the evaluation may cost: own, which bare, other and
	// respelled share.
	budget *meter
	own    meter
}

func newReadings(env Env) *readings {
	r := &readings{env: env, setApart: env.setApart(), own: meter{budget: env.budget}}
	r.budget = &r.own
	r.forDeny = sync.OnceValue(r.env.forDeny)
	r.others = sync.OnceValue(r.env.forDenyOr)
	r.forAllow = sync.OnceValue(r.env.forAllow)
	r.bare = sync.OnceValue(func() *readings {
		bare, ok := r.env.withoutUnsent()
		if !ok {
			return nil
		}
		b := newReadings(bare)
		b.budget = r.budget
		return b
	})
	if env.source != nil {
		r.respelled = sync.OnceValue(func() *readings {
			s := newReadings(r.env.respelled())
			s.budget = r.budget
			return s
		})
	}
	if env.other != nil {
		r.other = sync.OnceValue(func() *readings {
			o := newReadings(r.env.other.env)
			o.budget = r.budget
			return o
		})
	}
	return r
}
