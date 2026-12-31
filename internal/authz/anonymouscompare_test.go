package authz_test

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// generateNameCheck draws a read or a write, the headers it sends and a policy
// of one or two statements conditioned mostly on the keys of who asks, in their
// own spelling and in others.
func generateNameCheck(rng *rand.Rand) generatedCheck {
	pick := func(from ...string) string { return from[rng.IntN(len(from))] }
	spell := func(s string) string {
		switch rng.IntN(6) {
		case 0:
			return strings.ToUpper(s)
		case 1:
			return strings.ToLower(s)
		}
		return s
	}
	method, action := http.MethodGet, policy.S3GetObject
	var hdr []string
	if rng.IntN(3) == 0 {
		method, action = http.MethodPut, policy.S3PutObject
		if rng.IntN(2) == 0 {
			hdr = append(hdr, "X-Amz-Acl", pick("", "private", "public-read"))
		}
	}
	if rng.IntN(2) == 0 {
		hdr = append(hdr, "Referer", pick("anonymous", "Anonymous", "AAnonymous", "alice", "User", "x"))
	}
	condition := func() string {
		operator := policy.Operator(rng.IntN(int(policy.OpNull) + 1)).String()
		if rng.IntN(3) == 0 {
			operator = "Null"
		} else if rng.IntN(3) == 0 {
			operator += "IfExists"
		}
		key := spell(pick("aws:username", "aws:username", "aws:username", "aws:PrincipalType", "aws:PrincipalType",
			"aws:Referer", "aws:Referer", "aws:SecureTransport", "s3:x-amz-acl", "rgw:subuser", "aws:userid"))
		values := []string{}
		for range 1 + rng.IntN(3) {
			values = append(values, pick("", "*", "?*", "a*", "anonymous", "Anonymous", "ANONYMOUS", "alice", "User", "user", "private",
				"true", "false", "x", "0", "${"+spell("aws:username")+"}", "${"+spell("aws:PrincipalType")+"}",
				"${"+spell("aws:username")+", 'x'}", "A${aws:username, 'nonymous'}", "a${aws:username}*",
				"A${"+spell("aws:PrincipalType")+"}", "${"+spell("aws:username")+", 'false'}"))
		}
		if rng.IntN(12) == 0 {
			values = values[:0]
		}
		text, err := json.Marshal(map[string]any{operator: map[string]any{key: values}})
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSuffix(strings.TrimPrefix(string(text), "{"), "}")
	}
	stmts := []string{}
	if rng.IntN(2) == 0 {
		stmts = append(stmts, `{"Effect": "Allow", "Principal": "*", "Action": "s3:*", "Resource": "*"}`)
	}
	for range 1 + rng.IntN(2) {
		conditions := condition()
		if rng.IntN(3) == 0 {
			conditions += ", " + condition()
		}
		stmts = append(stmts, `{"Effect": "`+pick("Allow", "Deny")+`", "Principal": "*", "Action": "s3:*", "Resource": "*", "Condition": {`+conditions+`}}`)
	}
	return generatedCheck{
		policy: doc(stmts...),
		sent:   fmt.Sprintf("%s %q", method, hdr),
		req:    envRequest(method, "b", "k", "", hdr...),
		action: action,
	}
}

// radosgwEval is radosgw's evaluation of p, whose statements name every
// principal, action and resource.
func radosgwEval(p *policy.Policy, env policy.Env, sem policy.Semantics) policy.Effect {
	got := policy.Pass
	for _, s := range p.Statements {
		holds := true
		for _, c := range s.Conditions {
			holds = holds && c.Eval(env, sem)
		}
		switch {
		case holds && s.Effect == policy.Deny:
			return policy.Deny
		case holds:
			got = policy.Allow
		}
	}
	return got
}

// amazonEnv is Amazon S3's whole reading of r, an anonymous request: no
// aws:username, as BuildEnv gives a request of no user, the type Anonymous and the
// aws:userid anonymous.
func amazonEnv(cfg authz.Config, r *op.Request, a policy.Action) policy.Env {
	bare := *r
	bare.Identity = op.Identity{}
	env := authz.BuildEnv(cfg, &bare, a)
	env.Remove("aws:PrincipalType", "User")
	env.Add("aws:PrincipalType", "Anonymous")
	env.Add("aws:userid", "anonymous")
	return env
}

var _ = Describe("generated policies on who asks over generated anonymous requests", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It("grant nothing radosgw refuses, nor anything a user named anonymous is refused, and miss no Deny Amazon S3 holds, on "+rel.String(), func() {
			const checks = 60_000
			rng := rand.New(rand.NewPCG(34, uint64(rel)))
			cfg, sem := envConfig(rel), policy.SemanticsFor(rel)
			// A user in a namespace with the anonymous user's id has the keys
			// radosgw gives an anonymous request, and is signed. One of a tenant
			// has a second aws:userid in a Deny.
			named := op.Anonymous()
			named.Anonymous = false
			named.User = &meta.UserInfo{UserID: meta.UserID{NS: "n", ID: op.AnonymousUserID}}
			grants := map[policy.Effect]int{policy.Deny: 0, policy.Pass: 1, policy.Allow: 2}
			counts := map[string]int{}
			for range checks {
				g := generateNameCheck(rng)
				p, err := policy.Parse(g.policy, policy.ParseOptions{Release: rel})
				if err != nil {
					counts["unparsed"]++
					continue
				}
				res := policy.ObjectARN("", "b", "k")
				g.req.Identity = named
				namedEnv := authz.BuildEnv(cfg, g.req, g.action)
				before := p.Eval(namedEnv, nil, g.action, &res, sem)
				g.req.Identity = op.Anonymous()
				env := authz.BuildEnv(cfg, g.req, g.action)
				got := p.Eval(env, nil, g.action, &res, sem)
				// The variable's default is the anonymous request's value on Amazon S3,
				// and may so equal aws:SecureTransport's where the user's name does not.
				if grants[got] > grants[before] && !strings.Contains(g.policy, ", 'false'}") {
					Fail(fmt.Sprintf("%s answered %s and now %s, for %s of %s", g.policy, before, got, g.action, g.sent))
				}
				if by := radosgwEval(p, env, sem); got == policy.Allow && by != policy.Allow {
					Fail(fmt.Sprintf("%s grants where radosgw answers %s, for %s of %s", g.policy, by, g.action, g.sent))
				}
				amazon := amazonEnv(cfg, g.req, g.action)
				for _, s := range p.Statements {
					if s.Effect == policy.Deny && s.Eval(amazon, nil, g.action, &res, sem) == policy.Deny && got != policy.Deny {
						Fail(fmt.Sprintf("%s answers %s where a Deny holds as Amazon S3 reads the request, for %s of %s", g.policy, got, g.action, g.sent))
					}
				}
				counts[before.String()+" to "+got.String()]++
			}
			GinkgoWriter.Println(counts)
			// Each kind of answer is drawn often enough to be compared.
			Expect(counts["unparsed"]).To(BeNumerically("<", checks/4))
			for kind, least := range map[string]int{
				"Allow to Allow": 1000, "Allow to Pass": 100, "Allow to Deny": 1000, "Pass to Pass": 1000, "Pass to Deny": 1000, "Deny to Deny": 1000,
			} {
				Expect(counts[kind]).To(BeNumerically(">=", least), "%s in %v", kind, counts)
			}
		})
	}
})
