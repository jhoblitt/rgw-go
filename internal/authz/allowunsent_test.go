package authz_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// effectAnswers are whether one condition holds in an Allow and in a Deny.
type effectAnswers struct{ allow, deny bool }

var noneHolds, bothHold = effectAnswers{}, effectAnswers{allow: true, deny: true}

// radosgw holds rgw:subuser empty for a request no subuser makes, a header's key
// empty for one sent empty, and no aws:SecureTransport for a request without TLS.
// Amazon S3 has no key for something the request does not send, and always has
// aws:SecureTransport. An Allow needs both readings to hold.
var _ = Describe("an Allow on a key of something the request does not send", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		judge := func(cfg authz.Config, r *op.Request, cond string) effectAnswers {
			GinkgoHelper()
			env, res := authz.BuildEnv(cfg, r, policy.S3GetObject), policy.ObjectARN("", "b", "k")
			eval := func(effect string) policy.Effect {
				p, err := policy.Parse(doc(stmt(effect, `"*"`, "s3:GetObject", "arn:aws:s3:::*", cond)), policy.ParseOptions{Release: rel})
				Expect(err).NotTo(HaveOccurred())
				return p.Eval(env, nil, policy.S3GetObject, &res, policy.SemanticsFor(rel))
			}
			return effectAnswers{allow: eval("Allow") == policy.Allow, deny: eval("Deny") == policy.Deny}
		}

		DescribeTable("reads a value radosgw holds empty as absent too, on "+rel.String(),
			func(operator, value string, unsent, sent bool) {
				for _, k := range []struct {
					key  string
					send func(r *op.Request, value string)
				}{
					{"rgw:subuser", func(r *op.Request, v string) { r.Identity.SubUser = v }},
					{"aws:Referer", func(r *op.Request, v string) { r.Header.Set("Referer", v) }},
					{"aws:UserAgent", func(r *op.Request, v string) { r.Header.Set("User-Agent", v) }},
				} {
					cond := `{"` + operator + `": {"` + k.key + `": ` + value + `}}`
					for v, want := range map[string]bool{"": unsent, "x": sent} {
						r := envRequest("GET", "b", "k", "")
						k.send(r, v)
						Expect(judge(envConfig(rel), r, cond).allow).To(Equal(want), "%s of %q", cond, v)
					}
				}
			},
			Entry("StringLike *", "StringLike", `"*"`, false, true),
			Entry("ForAnyValue:StringLike *", "ForAnyValue:StringLike", `"*"`, false, true),
			Entry("StringEquals the empty string", "StringEquals", `""`, false, false),
			Entry("StringEqualsIgnoreCase the empty string", "StringEqualsIgnoreCase", `["", "X"]`, false, true),
			Entry("Null false", "Null", `"false"`, false, true),
			Entry("Null true, which radosgw refuses", "Null", `"true"`, false, false),
			Entry("Bool false", "Bool", `"false"`, false, false),
			Entry("StringNotEquals another", "StringNotEquals", `"y"`, true, true),
			Entry("StringNotEquals its value", "StringNotEquals", `"x"`, true, false),
			Entry("StringNotLike another", "StringNotLike", `"y*"`, true, true),
			Entry("ArnNotEquals", "ArnNotEquals", `"arn:aws:iam:::user/x"`, true, true),
			Entry("StringLikeIfExists *", "StringLikeIfExists", `"*"`, true, true),
			Entry("StringEqualsIfExists a value, which radosgw refuses", "StringEqualsIfExists", `"x"`, false, true),
			Entry("ForAllValues:StringLike *", "ForAllValues:StringLike", `"*"`, true, true),
		)

		DescribeTable("reads aws:SecureTransport as false without TLS, on "+rel.String(),
			func(cond string, plain, secure effectAnswers) {
				cfg := envConfig(rel)
				r := envRequest("GET", "b", "k", "", "Forwarded", "proto=https")
				Expect(judge(cfg, r, cond)).To(Equal(plain), "over HTTP, from a proxy that is not trusted")
				cfg.TrustForwardedHTTPS = true
				Expect(judge(cfg, r, cond)).To(Equal(secure), "from a trusted proxy")
				Expect(judge(cfg, envRequest("GET", "b", "k", ""), cond)).To(Equal(plain), "over HTTP")
				r = envRequest("GET", "b", "k", "")
				r.TLS = true
				Expect(judge(cfg, r, cond)).To(Equal(secure), "over TLS")
			},
			Entry("BoolIfExists true", `{"BoolIfExists": {"aws:SecureTransport": "true"}}`, effectAnswers{deny: true}, bothHold),
			Entry("Bool true", `{"Bool": {"aws:SecureTransport": "true"}}`, noneHolds, bothHold),
			Entry("StringEqualsIfExists true", `{"StringEqualsIfExists": {"aws:SecureTransport": "true"}}`, effectAnswers{deny: true}, bothHold),
			Entry("StringNotEqualsIfExists false", `{"StringNotEqualsIfExists": {"aws:SecureTransport": "false"}}`, effectAnswers{deny: true}, bothHold),
			Entry("ForAllValues:StringEquals true", `{"ForAllValues:StringEquals": {"aws:SecureTransport": "true"}}`, effectAnswers{deny: true}, bothHold),
			Entry("Null true", `{"Null": {"aws:SecureTransport": "true"}}`, effectAnswers{deny: true}, noneHolds),
			Entry("BoolIfExists false", `{"BoolIfExists": {"aws:SecureTransport": "false"}}`, bothHold, noneHolds),
			Entry("Bool false, which radosgw refuses", `{"Bool": {"aws:SecureTransport": "false"}}`, effectAnswers{deny: true}, noneHolds),
			Entry("Null false, which radosgw refuses", `{"Null": {"aws:SecureTransport": "false"}}`, effectAnswers{deny: true}, bothHold),
			Entry("a variable's value", `{"StringEquals": {"aws:PrincipalType": "${aws:SecureTransport}"}}`, noneHolds, noneHolds),
			Entry("a variable's default", `{"StringNotEquals": {"aws:username": "${aws:SecureTransport, 'none'}"}}`, bothHold, bothHold),
		)

		It("reads a variable of such a key without a value too, on "+rel.String(), func() {
			unsent, sent := envRequest("GET", "b", "k", "", "Referer", "", "User-Agent", ""), envRequest("GET", "b", "k", "", "Referer", "x", "User-Agent", "x")
			sent.Identity.SubUser = "x"
			for _, key := range []string{"rgw:subuser", "aws:Referer", "aws:UserAgent"} {
				for _, value := range []string{`"${` + key + `}"`, `["zz", "${` + key + `}"]`, `"x${` + key + `}"`} {
					for _, operator := range []string{"StringNotEquals", "StringNotLike", "StringNotEqualsIfExists"} {
						cond := `{"` + operator + `": {"aws:username": ` + value + `}}`
						Expect(judge(envConfig(rel), unsent, cond)).To(Equal(effectAnswers{deny: true}), cond)
						Expect(judge(envConfig(rel), sent, cond)).To(Equal(bothHold), cond)
					}
				}
			}
		})

		It("reads a subuser that a NUL cuts to nothing as none, on "+rel.String(), func() {
			r := envRequest("GET", "b", "k", "")
			r.Identity.SubUser = "\x00x"
			for _, cond := range []string{`{"StringLike": {"rgw:subuser": "*"}}`, `{"StringEquals": {"rgw:subuser": ""}}`, `{"Null": {"rgw:subuser": "false"}}`} {
				Expect(judge(envConfig(rel), r, cond).allow).To(BeFalse(), cond)
			}
		})

		It("holds on several tag keys by a set operator alone, on "+rel.String(), func() {
			judgePut := func(tagging, cond string) bool {
				GinkgoHelper()
				env, res := authz.BuildEnv(envConfig(rel), envRequest("PUT", "b", "k", "", "X-Amz-Tagging", tagging), policy.S3PutObject), policy.ObjectARN("", "b", "k")
				p, err := policy.Parse(doc(stmt("Allow", `"*"`, "s3:PutObject", "arn:aws:s3:::*", cond)), policy.ParseOptions{Release: rel})
				Expect(err).NotTo(HaveOccurred())
				return p.Eval(env, nil, policy.S3PutObject, &res, policy.SemanticsFor(rel)) == policy.Allow
			}
			for operator, value := range map[string]string{
				"StringEquals": `["a", "b"]`, "StringEqualsIgnoreCase": `["a", "b"]`, "StringLike": `"*"`, "StringNotEquals": `"c"`, "StringNotLike": `"c"`, "StringNotEqualsIfExists": `"c"`,
			} {
				cond := `{"` + operator + `": {"s3:RequestObjectTagKeys": ` + value + `}}`
				Expect(judgePut("a=1", cond)).To(BeTrue(), "one tag, %s", cond)
				Expect(judgePut("a=1&b=2", cond)).To(BeFalse(), "two tags, %s", cond)
			}
			Expect(judgePut("a=1&b=2", `{"ForAllValues:StringEquals": {"s3:RequestObjectTagKeys": ["a", "b"]}}`)).To(BeTrue(), "ForAllValues")
		})

		It("leaves other conditions as radosgw reads them, on "+rel.String(), func() {
			for _, cond := range []string{
				`{"StringEquals": {"aws:PrincipalType": "User"}}`,
				`{"IpAddress": {"aws:SourceIp": "10.0.0.0/8"}}`,
				`{"StringLikeIfExists": {"aws:Referer": "http://a/*"}}`,
				`{"DateGreaterThan": {"aws:CurrentTime": "2000-01-01T00:00:00Z"}}`,
			} {
				Expect(judge(envConfig(rel), envRequest("GET", "b", "k", ""), cond)).To(Equal(bothHold), cond)
			}
			listing, bucket := authz.BuildEnv(envConfig(rel), envRequest("GET", "b", "", ""), policy.S3ListBucket), policy.BucketARN("", "b")
			p, err := policy.Parse(doc(stmt("Allow", `"*"`, "s3:ListBucket", "arn:aws:s3:::*", `{"NumericLessThanEquals": {"s3:max-keys": "1000"}}`)),
				policy.ParseOptions{Release: rel})
			Expect(err).NotTo(HaveOccurred())
			Expect(p.Eval(listing, nil, policy.S3ListBucket, &bucket, policy.SemanticsFor(rel))).To(Equal(policy.Allow), "a listing that names no max-keys")
		})
	}
})
