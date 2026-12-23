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
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// generatedCheck is one check of a generated request against a generated
// policy document.
type generatedCheck struct {
	policy string
	sent   string
	req    *op.Request
	action policy.Action
}

// generateCheck draws a write, the headers it sends and a policy of one or two
// statements conditioned on the keys those headers set, in their own spelling
// and in others.
func generateCheck(rng *rand.Rand) generatedCheck {
	pick := func(from ...string) string { return from[rng.IntN(len(from))] }
	write := []struct {
		method, key, query string
		action             policy.Action
		hdr                []string
	}{
		{http.MethodPut, "k", "", policy.S3PutObject, nil},
		{http.MethodPut, "k", "", policy.S3PutObjectAcl, nil},
		{http.MethodPut, "k", "acl", policy.S3PutObjectAcl, nil},
		{http.MethodPut, "", "acl", policy.S3PutBucketAcl, nil},
		{http.MethodPut, "k", "", policy.S3PutObject, []string{"X-Amz-Copy-Source", "/b/s", "X-Amz-Tagging-Directive", "REPLACE"}},
		{http.MethodPost, "k", "uploads", policy.S3PutObject, nil},
		{http.MethodPut, "k", "partNumber=1&uploadId=u", policy.S3PutObject, nil},
		{http.MethodPost, "k", "uploadId=u", policy.S3PutObject, nil},
	}[rng.IntN(8)]
	hdr := write.hdr
	for _, h := range []struct {
		name   string
		values []string
	}{
		{"X-Amz-Acl", []string{"", "private", "public-read", "bucket-owner-full-control"}},
		{"X-Amz-Grant-Read", []string{"", ",", `id="alice"`}},
		{"X-Amz-Tagging", []string{"Dept=a", "dept=a", "dept=", "Dept=a&dept=b", "Dept=a&dept=a"}},
		{"Referer", []string{"alice", "public-read"}},
	} {
		if rng.IntN(2) == 0 {
			hdr = append(hdr, h.name, pick(h.values...))
		}
	}

	condition := func() string {
		operator := policy.Operator(rng.IntN(int(policy.OpNull) + 1)).String()
		if rng.IntN(3) == 0 {
			operator = "Null"
		} else if rng.IntN(3) == 0 {
			operator += "IfExists"
		}
		spell := func(s string) string {
			switch rng.IntN(4) {
			case 0:
				return strings.ToUpper(s)
			case 1:
				return strings.ToLower(s)
			}
			return s
		}
		key := spell(pick("s3:x-amz-acl", "s3:x-amz-acl", "s3:x-amz-acl", "s3:x-amz-grant-read", "s3:RequestObjectTag/Dept",
			"aws:Referer", "aws:username", "aws:CurrentTime", "aws:EpochTime", "aws:SourceIp", "aws:SecureTransport"))
		values := []string{}
		for range rng.IntN(3) {
			values = append(values, pick("", "*", "private", "public-read", "public-*", "bucket-owner-full-control", "a", "b", "alice",
				"true", "false", "10.0.0.0/8", "2030-01-01T00:00:00Z", "5", `id="alice"`,
				"${"+spell("aws:username")+"}", "${"+spell("s3:x-amz-acl")+"}", "${"+spell("s3:RequestObjectTag/Dept")+"}"))
		}
		if len(values) == 0 && rng.IntN(4) > 0 {
			values = append(values, pick("true", "false", "private", "public-read"))
		}
		text, err := json.Marshal(map[string]any{operator: map[string]any{key: values}})
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSuffix(strings.TrimPrefix(string(text), "{"), "}")
	}
	var stmts []string
	for range 1 + rng.IntN(2) {
		conditions := condition()
		if rng.IntN(3) == 0 {
			conditions += ", " + condition()
		}
		stmts = append(stmts, `{"Effect": "`+pick("Allow", "Allow", "Allow", "Deny")+`", "Principal": "*", "Action": "s3:*", "Resource": "*", "Condition": {`+conditions+`}}`)
	}
	return generatedCheck{
		policy: doc(stmts...),
		sent:   fmt.Sprintf("%s %s?%s %q", write.method, write.key, write.query, hdr),
		req:    envRequest(write.method, "b", write.key, write.query, hdr...),
		action: write.action,
	}
}

// radosgwAllow is what an Allow's condition answered before it was read as
// Amazon S3 reads it too: radosgw's evaluation, and on Squid Null's only for an
// absent key under values that are all "true".
func radosgwAllow(c policy.Condition, env policy.Env, sem policy.Semantics) bool {
	if c.Op == policy.OpNull && !sem.NullTestsValues {
		if c.IfExists || len(c.Values) == 0 {
			return false
		}
		for _, v := range c.Values {
			if v != "true" {
				return false
			}
		}
	}
	return c.Eval(env, sem)
}

var _ = Describe("generated policies over generated writes", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It("grant nothing radosgw's evaluation of an Allow does not, and refuse only what an Allow alone granted, on "+rel.String(), func() {
			const checks = 60_000
			rng := rand.New(rand.NewPCG(31, uint64(rel)))
			cfg, sem := envConfig(rel), policy.SemanticsFor(rel)
			counts := map[string]int{}
			for range checks {
				g := generateCheck(rng)
				p, err := policy.Parse(g.policy, policy.ParseOptions{Release: rel})
				if err != nil {
					counts["unparsed"]++
					continue
				}
				env := authz.BuildEnv(cfg, g.req, g.action)
				res := policy.ObjectARN("", "b", "k")
				before := policy.Pass
				for _, s := range p.Statements {
					switch {
					case s.Effect == policy.Deny && s.Eval(env, nil, g.action, &res, sem) == policy.Deny:
						before = policy.Deny
					case s.Effect == policy.Allow && before == policy.Pass:
						holds := true
						for _, c := range s.Conditions {
							holds = holds && radosgwAllow(c, env, sem)
						}
						if holds {
							before = policy.Allow
						}
					}
				}
				got := p.Eval(env, nil, g.action, &res, sem)
				if got != before && (before != policy.Allow || got != policy.Pass) {
					Fail(fmt.Sprintf("%s answered %s and now %s, for %s of %s", g.policy, before, got, g.action, g.sent))
				}
				counts[before.String()+" to "+got.String()]++
			}
			GinkgoWriter.Println(counts)
			// Each kind of answer is drawn often enough to be compared.
			Expect(counts["unparsed"]).To(BeNumerically("<", checks/4))
			for kind, least := range map[string]int{"Allow to Allow": 1000, "Allow to Pass": 1000, "Pass to Pass": 1000, "Deny to Deny": 1000} {
				Expect(counts[kind]).To(BeNumerically(">=", least), "%s in %v", kind, counts)
			}
		})
	}
})
