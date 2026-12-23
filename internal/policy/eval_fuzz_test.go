package policy_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// maxFuzzValue is the longest key or value FuzzEval feeds.
const maxFuzzValue = 1 << 10

// operatorCount is how many condition operators there are, Null the last.
const operatorCount = int(policy.OpNull) + 1

// The bits of FuzzEval's flags: which values the request's environment
// holds, and how the condition is written.
const (
	envKeyValue      = 1 << iota // the condition's key holds the request value
	envKeyOwnValue               // the condition's key holds the condition's first value
	envOtherSpelling             // the key in another ASCII case holds the request value
	envOther                     // the other key holds the request value
	envOtherSecond               // the other key holds the condition's second value
	envUnsent                    // the condition's key is marked unsent
	envKeySecond                 // the condition's key holds the condition's second value too
	envCrowded                   // twenty-one other pairs come first
	envVariable                  // aws:username holds the request value
	condIfExists                 // the operator carries IfExists
	condOneValue                 // the condition holds its first value alone, not in a list
	condSecond                   // a second condition tests the other key
)

// swapCase is s with the case of its ASCII letters swapped.
func swapCase(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch {
		case 'a' <= c && c <= 'z':
			b[i] = c - 'a' + 'A'
		case 'A' <= c && c <= 'Z':
			b[i] = c - 'A' + 'a'
		}
	}
	return string(b)
}

// quoted is s as a JSON string.
func quoted(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// inOtherCase is whether the request holds c's key, or the key of the variable
// its last value names, under a name that differs from it in case alone.
func inOtherCase(held map[string][]string, c policy.Condition) bool {
	names := []string{c.Key}
	if n := len(c.Values); c.IsRuntime && len(c.Values[n-1]) > 2 {
		names = append(names, c.Values[n-1][2:len(c.Values[n-1])-1])
	}
	mapped := func(s string) string { return strings.ToLower(strings.ToUpper(s)) }
	for _, name := range names {
		for k, vs := range held {
			if len(vs) > 0 && k != name && (strings.EqualFold(k, name) || mapped(k) == mapped(name)) {
				return true
			}
		}
	}
	return false
}

// FuzzEval writes one statement around an arbitrary condition, once as a
// Deny and once as an Allow, parses both on each release, and evaluates them
// against an arbitrary request environment for the action and resource the
// statement names. The two must parse or fail together. A policy must answer
// the same every time, a Deny's only Deny or Pass and an Allow's only Allow
// or Pass, and must leave the environment as it found it. Whatever the Allow
// allows, the Deny must deny: a condition holds for a Deny wherever it holds
// for an Allow. A Pass gets radosgw's evaluation. An Allow holds nowhere
// radosgw's does not, and everywhere it does but for Null on Squid, which needs
// an absent key and values that are all "true", for a key marked unsent, and
// for a key, or a policy variable, the request holds in another case.
// A Deny never makes a policy public.
func FuzzEval(f *testing.F) {
	for _, s := range []struct {
		op          policy.Operator
		key, v1, v2 string
		other, val  string
	}{
		{policy.OpStringEquals, "k", "a", "b", "j", "a"},
		{policy.OpStringNotEquals, "aws:username", "${aws:username}", "x", "s3:prefix", "x"},
		{policy.OpStringNotEquals, "s3:prefix", "home/${aws:username}/", "${aws:username, 'none'}", "aws:username", "home/x/"},
		{policy.OpStringNotEquals, "s3:prefix", "${*}", "${?}", "j", "*"},
		{policy.OpStringLike, "k", "${$}a*", "a[b-c]?\\*", "j", "ab*"},
		{policy.OpStringNotLike, "s3:prefix", "home/${aws:username}/*", "*", "aws:username", "home/x/y"},
		{policy.OpStringEqualsIgnoreCase, "K", "Straße", "K", "k", "STRASSE"},
		{policy.OpStringNotEqualsIgnoreCase, "k", "İ", "i", "j", "I"},
		{policy.OpForAllValuesStringEquals, "k", "a", "b", "k", "c"},
		{policy.OpForAnyValueStringLike, "k", "a*", "?", "j", "\U0001F600"},
		{policy.OpForAllValuesStringLike, "k", "a${aws:username}*", "b", "aws:username", "ab"},
		{policy.OpForAnyValueStringEqualsIgnoreCase, "k", "A", "b", "K", "a"},
		{policy.OpNumericEquals, "k", "5", "5.0", "j", "0x5"},
		{policy.OpNumericNotEquals, "k", "x", "1e309", "j", "5"},
		{policy.OpNumericLessThan, "s3:max-keys", "10", "-0", "j", " 9"},
		{policy.OpNumericGreaterThanEquals, "k", "nan", "inf", "j", "1e400"},
		{policy.OpDateEquals, "aws:CurrentTime", "2024-01-01T00:00:00Z", "1704067200", "j", "2024-01-01"},
		{policy.OpDateNotEquals, "k", "x", "2024", "j", "2024-01-01T00:00:00+01:00"},
		{policy.OpDateLessThan, "aws:CurrentTime", "2600-01-01T00:00:00Z", "1969-12-31T23:59:59Z", "j", "-0.5"},
		{policy.OpDateGreaterThan, "k", "2024-02-30T00:00:00Z", "2024-01", "j", "2024-01-01T00:00:00.5Z"},
		{policy.OpBool, "aws:SecureTransport", "true", "FALSE", "j", "0"},
		{policy.OpBinaryEquals, "k", "aGVsbG8=", "aGVsbG8", "j", "hello"},
		{policy.OpIPAddress, "aws:SourceIp", "192.0.2.0/24", "2001:db8::/32", "j", "192.0.2.7"},
		{policy.OpNotIPAddress, "aws:SourceIp", "10.0.0.0/8", "::ffff:10.0.0.1", "AWS:sourceip", "::1"},
		{policy.OpArnEquals, "aws:SourceArn", "arn:aws:s3:::b/*", "arn:aws:s3:::${aws:username}", "aws:username", "arn:aws:s3:::b/k"},
		{policy.OpArnNotLike, "aws:SourceArn", "arn:aws:*:::b", "b/*", "j", "arn:aws:s3:x::b"},
		{policy.OpNull, "k", "true", "false", "j", ""},
		{policy.OpNull, "s3:x-amz-acl", "1", "", "s3:x-amz-acl", "private"},
	} {
		for _, flags := range []uint16{
			0, envKeyValue, envKeyValue | envKeyOwnValue | envKeySecond, envOtherSpelling | envVariable,
			envKeyValue | envOtherSpelling | envCrowded, envKeyValue | envUnsent | condIfExists, envOther | envOtherSecond | condSecond | condOneValue,
		} {
			f.Add(uint8(s.op), s.key, s.v1, s.v2, s.other, s.val, flags)
		}
	}
	const action = policy.S3GetObject
	resource := policy.ObjectARN("", "b", "k")
	f.Fuzz(func(t *testing.T, opIndex uint8, key, v1, v2, other, value string, flags uint16) {
		for _, s := range []string{key, v1, v2, other, value} {
			if len(s) > maxFuzzValue {
				return
			}
		}
		opName := func(shift int) string {
			name := policy.Operator((int(opIndex) + shift) % operatorCount).String()
			if flags&condIfExists != 0 {
				name += "IfExists"
			}
			return quoted(t, name)
		}
		values := "[" + quoted(t, v1) + "," + quoted(t, v2) + "]"
		if flags&condOneValue != 0 {
			values = quoted(t, v1)
		}
		conditions := opName(0) + ":{" + quoted(t, key) + ":" + values + "}"
		if flags&condSecond != 0 {
			conditions += "," + opName(7) + ":{" + quoted(t, other) + ":[" + quoted(t, v2) + "]}"
		}
		document := func(effect string) string {
			return `{"Version":"2012-10-17","Statement":[{"Effect":"` + effect +
				`","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::b/*","Condition":{` + conditions + `}}]}`
		}

		var env policy.Env
		if flags&envCrowded != 0 {
			for i := range 21 {
				env.Add("filler", string(rune('a'+i)))
			}
		}
		for _, pair := range []struct {
			bit      uint16
			key, val string
		}{
			{envKeyValue, key, value},
			{envKeyOwnValue, key, v1},
			{envOtherSpelling, swapCase(key), value},
			{envOther, other, value},
			{envOtherSecond, other, v2},
			{envKeySecond, key, v2},
			{envVariable, "aws:username", value},
		} {
			if flags&pair.bit != 0 {
				env.Add(pair.key, pair.val)
			}
		}
		if flags&envUnsent != 0 {
			env.MarkUnsent(key)
		}
		held := map[string][]string{}
		for _, k := range []string{key, swapCase(key), other, "aws:username", "filler"} {
			held[k] = env.Lookup(k)
		}

		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			sem := policy.SemanticsFor(rel)
			deny, denyErr := policy.Parse(document("Deny"), policy.ParseOptions{Release: rel})
			allow, allowErr := policy.Parse(document("Allow"), policy.ParseOptions{Release: rel})
			if (denyErr == nil) != (allowErr == nil) {
				t.Fatalf("on %s: %s parses with %v as a Deny and %v as an Allow", rel, document("*"), denyErr, allowErr)
			}
			if denyErr != nil {
				continue
			}
			if deny.IsPublic() {
				t.Fatalf("on %s: %s is public", rel, document("Deny"))
			}
			for _, id := range []policy.Identity{nil, fakeID(policy.WildcardPrincipal())} {
				denied := deny.Eval(env, id, action, &resource, sem)
				allowed := allow.Eval(env, id, action, &resource, sem)
				for range 3 {
					if d, a := deny.Eval(env, id, action, &resource, sem), allow.Eval(env, id, action, &resource, sem); d != denied || a != allowed {
						t.Fatalf("on %s: %s answers %s then %s as a Deny, %s then %s as an Allow", rel, document("*"), denied, d, allowed, a)
					}
				}
				if denied == policy.Allow || allowed == policy.Deny {
					t.Fatalf("on %s: %s answers %s as a Deny and %s as an Allow", rel, document("*"), denied, allowed)
				}
				if allowed == policy.Allow && denied != policy.Deny {
					t.Fatalf("on %s: %s allows as an Allow and answers %s as a Deny, for the request %v", rel, document("*"), denied, held)
				}
			}
			for _, c := range deny.Statements[0].Conditions {
				asAllow, asDeny := c.EvalFor(env, sem, policy.Allow), c.EvalFor(env, sem, policy.Deny)
				if asAllow && !asDeny {
					t.Fatalf("on %s: the condition %+v holds for an Allow and not for a Deny, for the request %v", rel, c, held)
				}
				radosgw := c.Eval(env, sem)
				if c.EvalFor(env, sem, policy.Pass) != radosgw {
					t.Fatalf("on %s: the condition %+v holds for Eval as %t, and otherwise for Pass", rel, c, radosgw)
				}
				before := radosgw
				if c.Op == policy.OpNull && rel == denc.Squid {
					allTrue := len(c.Values) > 0 && len(slices.DeleteFunc(slices.Clone(c.Values), func(v string) bool { return v == "true" })) == 0
					before = radosgw && allTrue && !c.IfExists
				}
				if asAllow && !before {
					t.Fatalf("on %s: the condition %+v holds for an Allow and not for radosgw, for the request %v", rel, c, held)
				}
				if before && !asAllow && flags&envUnsent == 0 && !inOtherCase(held, c) {
					t.Fatalf("on %s: the condition %+v holds for radosgw and not for an Allow, for the request %v", rel, c, held)
				}
			}
			deny.HasConditionKeyPrefix(strings.ToUpper(other))
			deny.HasConditionValuePrefix(value)
		}

		for k, want := range held {
			if got := env.Lookup(k); !slices.Equal(got, want) {
				t.Fatalf("evaluation left %q holding %q, not %q", k, got, want)
			}
		}
	})
}
