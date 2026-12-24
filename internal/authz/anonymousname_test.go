//go:build integration

package authz_test

import (
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// nameAnswers are what a GetObject gets under a policy whose Deny, and under
// one whose only Allow, is conditioned on who asks: refused by the Deny, and
// granted by the Allow, for an anonymous request and for bob's signed one.
type nameAnswers struct {
	denyAnonymous, denyBob, allowAnonymous, allowBob bool
}

// nameCondition is a condition, the Referer both requests send, "" for none,
// and its answers on each release.
type nameCondition struct {
	condition, referer string
	squid, tentacle    nameAnswers
}

// answered is a condition on no Referer that both releases answer alike.
func answered(condition string, a nameAnswers) nameCondition {
	return nameCondition{condition: condition, squid: a, tentacle: a}
}

// referred is answered for requests that send referer.
func referred(condition, referer string, a nameAnswers) nameCondition {
	return nameCondition{condition: condition, referer: referer, squid: a, tentacle: a}
}

// handlerAs is a handler over f that takes every request as id's.
func handlerAs(f *fixture, id func() op.Identity) *s3.Handler {
	return writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: id()} })
}

// radosgw gives an anonymous request the aws:username anonymous and the
// aws:PrincipalType User, where Amazon S3's has no aws:username and is of the
// type Anonymous (docs/ceph-upstream-bugs.md, "radosgw gives an anonymous
// request the aws:username anonymous and the aws:PrincipalType User"). A Deny
// refuses where it holds on either, and an Allow grants where it holds on both.
var _ = Describe("a policy conditioned on who asks", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		DescribeTable("reads an anonymous request as radosgw does and as Amazon S3 does, on "+rel.String(), cephtest.On(rel),
			func(ctx SpecContext, c nameCondition) {
				f := newSiteFixture(ctx, rel)
				anonymous, signed := handlerAs(f, op.Anonymous), handlerAs(f, bob)
				get := func(h *s3.Handler) int {
					var hdr []string
					if c.referer != "" {
						hdr = []string{"Referer", c.referer}
					}
					return serve(ctx, h, http.MethodGet, "/polbkt/o", "", hdr...)
				}
				status := func(served bool) int {
					if served {
						return http.StatusOK
					}
					return http.StatusForbidden
				}
				want := c.squid
				if rel == denc.Tentacle {
					want = c.tentacle
				}
				under := func(effect string) string {
					return strings.TrimSuffix(strings.Replace(readPolbkt, `"Allow"`, `"`+effect+`"`, 1), "}") + `, "Condition": {` + c.condition + `}}`
				}

				f.setPolicy("polbkt", doc(readPolbkt, under("Deny")))
				Expect(get(anonymous)).To(Equal(status(!want.denyAnonymous)), "anonymous, under a Deny")
				Expect(get(signed)).To(Equal(status(!want.denyBob)), "bob, under a Deny")
				f.setPolicy("polbkt", doc(under("Allow")))
				Expect(get(anonymous)).To(Equal(status(want.allowAnonymous)), "anonymous, under an Allow")
				Expect(get(signed)).To(Equal(status(want.allowBob)), "bob, under an Allow")
			},
			Entry("Null aws:username true", answered(`"Null": {"aws:username": "true"}`, nameAnswers{true, false, false, false})),
			Entry("Null aws:username false", nameCondition{
				condition: `"Null": {"aws:username": "false"}`,
				// Squid's Null holds on an absent key alone in an Allow.
				squid:    nameAnswers{true, true, false, false},
				tentacle: nameAnswers{true, true, false, true},
			}),

			Entry("StringLike *", answered(`"StringLike": {"aws:username": "*"}`, nameAnswers{true, true, false, true})),
			Entry("StringNotLike *", answered(`"StringNotLike": {"aws:username": "*"}`, nameAnswers{true, false, false, false})),
			Entry("StringLikeIfExists *", answered(`"StringLikeIfExists": {"aws:username": "*"}`, nameAnswers{true, true, true, true})),
			Entry("StringNotLikeIfExists *", answered(`"StringNotLikeIfExists": {"aws:username": "*"}`, nameAnswers{true, false, false, false})),
			Entry("StringEquals bob", answered(`"StringEquals": {"aws:username": "bob"}`, nameAnswers{false, true, false, true})),
			Entry("StringNotEquals bob", answered(`"StringNotEquals": {"aws:username": "bob"}`, nameAnswers{true, false, true, false})),
			Entry("StringEqualsIfExists bob", answered(`"StringEqualsIfExists": {"aws:username": "bob"}`, nameAnswers{true, true, false, true})),
			Entry("StringNotEqualsIfExists bob", answered(`"StringNotEqualsIfExists": {"aws:username": "bob"}`, nameAnswers{true, false, true, false})),
			Entry("StringEqualsIgnoreCase BOB", answered(`"StringEqualsIgnoreCase": {"aws:username": "BOB"}`, nameAnswers{false, true, false, true})),
			Entry("StringNotEqualsIgnoreCase BOB", answered(`"StringNotEqualsIgnoreCase": {"aws:username": "BOB"}`, nameAnswers{true, false, true, false})),
			Entry("ForAnyValue:StringLike *", answered(`"ForAnyValue:StringLike": {"aws:username": "*"}`, nameAnswers{true, true, false, true})),
			Entry("ForAllValues:StringLike *", answered(`"ForAllValues:StringLike": {"aws:username": "*"}`, nameAnswers{true, true, true, true})),
			Entry("ForAllValues:StringEquals bob", answered(`"ForAllValues:StringEquals": {"aws:username": "bob"}`, nameAnswers{true, true, false, true})),
			Entry("ArnNotLike", answered(`"ArnNotLike": {"aws:username": "arn:aws:iam:::user/x"}`, nameAnswers{true, true, true, true})),

			Entry("StringEquals anonymous, named on purpose", answered(`"StringEquals": {"aws:username": "anonymous"}`, nameAnswers{true, false, false, false})),
			Entry("StringEqualsIfExists anonymous, named on purpose", answered(`"StringEqualsIfExists": {"aws:username": "anonymous"}`, nameAnswers{true, false, true, false})),
			Entry("StringNotEquals anonymous, named on purpose", answered(`"StringNotEquals": {"aws:username": "anonymous"}`, nameAnswers{true, true, false, true})),
			Entry("StringNotEqualsIfExists anonymous, named on purpose", answered(`"StringNotEqualsIfExists": {"aws:username": "anonymous"}`, nameAnswers{true, true, false, true})),

			Entry("StringLike * in another case", answered(`"StringLike": {"AWS:UserName": "*"}`, nameAnswers{true, true, false, false})),
			Entry("StringNotLike * in another case", answered(`"StringNotLike": {"AWS:UserName": "*"}`, nameAnswers{true, false, false, false})),
			// radosgw finds no key under another case, and an Allow holds only
			// where it holds on radosgw's value for the key too.
			Entry("Null true in another case", answered(`"Null": {"AWS:UserName": "true"}`, nameAnswers{true, true, false, false})),
			Entry("StringEqualsIfExists alice in another case", answered(`"StringEqualsIfExists": {"AWS:UserName": "alice"}`, nameAnswers{true, true, false, false})),

			Entry("StringEquals ${aws:username} on the name itself", answered(`"StringEquals": {"aws:username": "${aws:username}"}`, nameAnswers{true, true, false, true})),
			Entry("StringNotEquals ${aws:username} on the name itself", answered(`"StringNotEquals": {"aws:username": "${aws:username}"}`, nameAnswers{true, false, false, false})),
			Entry("StringEquals ${aws:username} on a Referer of anonymous",
				referred(`"StringEquals": {"aws:Referer": "${aws:username}"}`, "anonymous", nameAnswers{true, false, false, false})),
			Entry("StringNotEquals ${aws:username} on a Referer of anonymous",
				referred(`"StringNotEquals": {"aws:Referer": "${aws:username}"}`, "anonymous", nameAnswers{true, true, false, true})),
			Entry("StringEquals ${aws:username} on a Referer of bob",
				referred(`"StringEquals": {"aws:Referer": "${aws:username}"}`, "bob", nameAnswers{false, true, false, true})),
			Entry("StringNotEquals ${aws:username} on a Referer of bob",
				referred(`"StringNotEquals": {"aws:Referer": "${aws:username}"}`, "bob", nameAnswers{true, false, true, false})),
			Entry("StringNotLike with ${aws:username} inside its value",
				referred(`"StringNotLike": {"aws:Referer": "home/${aws:username}/*"}`, "home/anonymous/x", nameAnswers{true, true, true, true})),
			Entry("StringNotEquals ${aws:username} beside another value",
				nameCondition{
					condition: `"StringNotEquals": {"aws:Referer": ["${aws:username}", "x"]}`, referer: "anonymous",
					// radosgw takes the last value for the variable's key and
					// finds none, on which only Tentacle holds the condition.
					squid:    nameAnswers{true, true, false, false},
					tentacle: nameAnswers{true, true, true, true},
				}),
			Entry("StringEquals ${aws:username} with a default on a key an Allow does not have",
				answered(`"StringEquals": {"aws:SecureTransport": "${aws:username, 'false'}"}`, nameAnswers{true, false, false, false})),
			Entry("StringEquals ${aws:username} with a default",
				referred(`"StringEquals": {"aws:Referer": "${aws:username, 'x'}"}`, "x", nameAnswers{true, false, false, false})),

			Entry("StringEquals aws:PrincipalType Anonymous", answered(`"StringEquals": {"aws:PrincipalType": "Anonymous"}`, nameAnswers{true, false, false, false})),
			Entry("StringNotEquals aws:PrincipalType Anonymous", answered(`"StringNotEquals": {"aws:PrincipalType": "Anonymous"}`, nameAnswers{true, true, false, true})),
			Entry("StringEqualsIfExists aws:PrincipalType Anonymous", answered(`"StringEqualsIfExists": {"aws:PrincipalType": "Anonymous"}`, nameAnswers{true, false, false, false})),
			Entry("StringEquals aws:PrincipalType User", answered(`"StringEquals": {"aws:PrincipalType": "User"}`, nameAnswers{true, true, false, true})),
			Entry("StringNotEquals aws:PrincipalType User", answered(`"StringNotEquals": {"aws:PrincipalType": "User"}`, nameAnswers{true, false, false, false})),
			Entry("StringEquals aws:PrincipalType either", answered(`"StringEquals": {"aws:PrincipalType": ["User", "Anonymous"]}`, nameAnswers{true, true, true, true})),
			Entry("StringNotEquals aws:PrincipalType Account", answered(`"StringNotEquals": {"aws:PrincipalType": "Account"}`, nameAnswers{true, true, true, true})),
			Entry("Null aws:PrincipalType true", answered(`"Null": {"aws:PrincipalType": "true"}`, nameAnswers{})),
			Entry("StringEquals aws:PrincipalType Anonymous in another case", answered(`"StringEquals": {"AWS:principaltype": "Anonymous"}`, nameAnswers{true, false, false, false})),
			Entry("StringEquals aws:PrincipalType User in another case", answered(`"StringEquals": {"AWS:principaltype": "User"}`, nameAnswers{true, true, false, false})),
			Entry("StringEquals ${aws:PrincipalType} inside its value",
				referred(`"StringEquals": {"aws:Referer": "A${aws:PrincipalType}"}`, "AAnonymous", nameAnswers{true, false, false, false})),
			Entry("StringEquals ${aws:PrincipalType} after another colon in its value",
				referred(`"StringEquals": {"aws:Referer": "https://x/${aws:PrincipalType}"}`, "https://x/Anonymous", nameAnswers{true, false, false, false})),
			Entry("StringEquals aws:PrincipalType as the last value's key, by radosgw's cut of it, beside a variable",
				referred(`"StringEquals": {"aws:Referer": ["${aws:SourceIp}", "--aws:PrincipalType}"]}`, "Anonymous", nameAnswers{true, false, false, false})),
			// Amazon S3's own reading, of the type Anonymous and no name.
			Entry("the type against the name's default",
				answered(`"StringEquals": {"aws:PrincipalType": "A${aws:username, 'nonymous'}"}`, nameAnswers{true, false, false, false})),

			Entry("two conditions, each on another reading",
				answered(`"StringEquals": {"aws:PrincipalType": "Anonymous"}, "Null": {"aws:username": "true"}`, nameAnswers{true, false, false, false})),
			Entry("a condition both requests fail beside one they meet",
				answered(`"StringEquals": {"aws:PrincipalType": "Account"}, "StringLike": {"aws:username": "*"}`, nameAnswers{})),
		)

		It("still refuses an anonymous write that sends no ACL under a Deny on the name radosgw gives, on "+rel.String(), cephtest.On(rel), func(ctx SpecContext) {
			f := newSiteFixture(ctx, rel)
			f.setPolicy("polbkt", doc(
				`{"Effect": "Allow", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::polbkt/*"}`,
				`{"Effect": "Deny", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::polbkt/*",`+
					` "Condition": {"Null": {"s3:x-amz-acl": "true"}, "StringEquals": {"aws:username": "anonymous"}}}`))
			h := handlerAs(f, op.Anonymous)
			Expect(serve(ctx, h, http.MethodPut, "/polbkt/k", "x")).To(Equal(http.StatusForbidden))
			Expect(serve(ctx, h, http.MethodPut, "/polbkt/k", "x", "X-Amz-Acl", "private")).To(Equal(http.StatusOK))
		})

		It("answers ListBucket alike, and a missing key as one the request may not list, on "+rel.String(), cephtest.On(rel), func(ctx SpecContext) {
			f := newSiteFixture(ctx, rel)
			f.setPolicy("polbkt", doc(readPolbkt,
				`{"Effect": "Allow", "Principal": "*", "Action": "s3:ListBucket", "Resource": "arn:aws:s3:::polbkt", "Condition": {"StringLike": {"aws:username": "*"}}}`))
			anonymous, signed := handlerAs(f, op.Anonymous), handlerAs(f, bob)
			Expect(serve(ctx, signed, http.MethodGet, "/polbkt", "")).To(Equal(http.StatusOK))
			Expect(serve(ctx, anonymous, http.MethodGet, "/polbkt", "")).To(Equal(http.StatusForbidden))
			Expect(serve(ctx, signed, http.MethodGet, "/polbkt/absent", "")).To(Equal(http.StatusNotFound))
			Expect(serve(ctx, anonymous, http.MethodGet, "/polbkt/absent", "")).To(Equal(http.StatusForbidden))
		})
	}
})
