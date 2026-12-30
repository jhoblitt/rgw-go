//go:build integration

package authz_test

import (
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// tagRoute is a request that stores the tags its sets of keys name, each with the
// value 1.
type tagRoute struct {
	name, method, target string
	// actions are the actions it asks for that hold the tags' keys.
	actions []string
	send    func(keys []string) (body string, hdr []string)
}

// tagRoutes are the requests that store tags. The copies read acctbkt's objects,
// each named for the keys of its tags.
var tagRoutes = []tagRoute{
	{"PutObject", http.MethodPut, "/acctbkt/k", putAndTag, func(keys []string) (string, []string) { return "x", taggingHeader(keys) }},
	{"CreateMultipartUpload", http.MethodPost, "/acctbkt/k?uploads", putAndTag, func(keys []string) (string, []string) { return "", taggingHeader(keys) }},
	{"CopyObject, which keeps them", http.MethodPut, "/acctbkt/k", putAndTag, func(keys []string) (string, []string) {
		return "", []string{"X-Amz-Copy-Source", "/acctbkt/from-" + strings.Join(keys, "-")}
	}},
	{"CopyObject, which replaces them", http.MethodPut, "/acctbkt/k", putAndTag, func(keys []string) (string, []string) {
		return "", append([]string{"X-Amz-Copy-Source", "/acctbkt/from-secret", "X-Amz-Tagging-Directive", "REPLACE"}, taggingHeader(keys)...)
	}},
	{"PutObjectTagging", http.MethodPut, "/acctbkt/from-?tagging", []string{"s3:PutObjectTagging"}, func(keys []string) (string, []string) { return tagDocument(keys), nil }},
	{"a browser upload", http.MethodPost, "/acctbkt", putAndTag, func(keys []string) (string, []string) {
		const part = "--bb\r\nContent-Disposition: form-data; name="
		form := part + "\"key\"\r\n\r\nk\r\n"
		if len(keys) > 0 {
			form += part + "\"tagging\"\r\n\r\n" + tagDocument(keys) + "\r\n"
		}
		return form + part + "\"file\"; filename=\"f\"\r\n\r\nx\r\n--bb--\r\n", []string{"Content-Type", "multipart/form-data; boundary=bb"}
	}},
}

// tagDocument is the XML of tags of keys.
func tagDocument(keys []string) string {
	var b strings.Builder
	for _, k := range keys {
		b.WriteString("<Tag><Key>" + k + "</Key><Value>1</Value></Tag>")
	}
	return "<Tagging><TagSet>" + b.String() + "</TagSet></Tagging>"
}

var putAndTag = []string{"s3:PutObject", "s3:PutObjectTagging"}

func taggingHeader(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	return []string{"X-Amz-Tagging", strings.Join(keys, "=1&") + "=1"}
}

// tagKeySets are the keys of the tags the requests set.
var tagKeySets = [][]string{nil, {"open"}, {"secret"}, {"open", "secret"}}

// asks is whether r, setting tags of keys, is checked for action: a write that
// sets no tag is not for s3:PutObjectTagging, but for a copy that replaces its
// source's.
func (r tagRoute) asks(action string, keys []string) bool {
	return len(keys) > 0 || action == "s3:PutObject" || r.name == "PutObjectTagging" || strings.HasSuffix(r.name, "replaces them")
}

var _ = Describe("a condition on the keys of the tags a request sets", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), cephtest.On(rel), func() {
			var (
				f   *fixture
				who op.Identity
				h   *s3.Handler
			)
			BeforeEach(func(ctx SpecContext) {
				f = newSiteFixture(ctx, rel)
				h = writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
				for _, keys := range tagKeySets {
					var stored []byte
					if len(keys) > 0 {
						var kv []string
						for _, k := range keys {
							kv = append(kv, k, "1")
						}
						stored = encodeTags(kv...)
					}
					f.object("acctbkt", "from-"+strings.Join(keys, "-"), aclAttr(ownerACL(meta.AccountOwner(ownAcct))), stored)
				}
			})
			served := func(ctx SpecContext, r tagRoute, keys []string) bool {
				GinkgoHelper()
				body, hdr := r.send(keys)
				code := serve(ctx, h, r.method, r.target, body, hdr...)
				Expect(code).To(BeElementOf(200, 204, 403))
				return code != 403
			}

			// The four answers are for tagKeySets: no tag, open, secret and both.
			DescribeTable("refuses under a Deny every write whose keys meet it",
				func(ctx SpecContext, cond string, refused ...bool) {
					who = withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(allowS3))
					for _, r := range tagRoutes {
						for _, action := range r.actions {
							f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, action, "arn:aws:s3:::*", cond)))
							for i, keys := range tagKeySets {
								want := !refused[i] || !r.asks(action, keys)
								Expect(served(ctx, r, keys)).To(Equal(want), "%s of %q under a Deny of %s", r.name, keys, action)
							}
						}
					}
				},
				Entry("of any key", `{"ForAnyValue:StringEquals": {"s3:RequestObjectTagKeys": ["secret", "other"]}}`, false, false, true, true),
				Entry("of any key like a pattern, the key's name in another case", `{"ForAnyValue:StringLike": {"s3:requestobjecttagkeys": "sec*"}}`, false, false, true, true),
				Entry("of a key, without a set operator", `{"StringEquals": {"s3:RequestObjectTagKeys": "secret"}}`, false, false, true, true),
				Entry("of any other key", `{"StringNotEquals": {"s3:RequestObjectTagKeys": "open"}}`, true, false, true, true),
				Entry("of a key that is none of several", `{"StringNotEquals": {"s3:RequestObjectTagKeys": ["other", "secret"]}}`, true, true, false, true),
				Entry("of a key that is none of several, which hold them all", `{"StringNotEquals": {"s3:RequestObjectTagKeys": ["open", "secret"]}}`, true, false, false, false),
				Entry("of a key like none of several patterns", `{"StringNotLike": {"s3:RequestObjectTagKeys": ["op*", "sec*"]}}`, true, false, false, false),
				Entry("of a tag being set", `{"Null": {"s3:RequestObjectTagKeys": "false"}}`, false, true, true, true),
				Entry("of keys that are all in a list, as those of a request without tags are", `{"ForAllValues:StringEquals": {"s3:RequestObjectTagKeys": ["open", "other"]}}`, true, true, false, false),
				Entry("of no tag", `{"Null": {"s3:RequestObjectTagKeys": "true"}}`, true, false, false, false),
				Entry("of a variable, which the key is not", `{"StringEquals": {"aws:username": "${s3:RequestObjectTagKeys}"}}`, false, true, true, true),
				Entry("of a tag of a key and a value", `{"StringEquals": {"s3:RequestObjectTag/secret": "1"}}`, false, false, true, true),
				Entry("without a condition", "", true, true, true, true),
			)

			DescribeTable("grants under an Allow the writes whose keys meet it alone",
				func(ctx SpecContext, cond string, granted ...bool) {
					for _, r := range tagRoutes {
						for _, action := range r.actions {
							rest := []string{"s3:GetObject*"}
							for _, a := range putAndTag {
								if a != action {
									rest = append(rest, a)
								}
							}
							who = withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(policyStmt("Allow", "Action", "*", rest...),
								stmt("Allow", "", action, "arn:aws:s3:::*", cond)))
							for i, keys := range tagKeySets {
								want := granted[i] || !r.asks(action, keys)
								Expect(served(ctx, r, keys)).To(Equal(want), "%s of %q under an Allow of %s", r.name, keys, action)
							}
						}
					}
				},
				Entry("on keys that are all in a list", `{"ForAllValues:StringEquals": {"s3:RequestObjectTagKeys": ["open", "other"]}}`, true, true, false, false),
				Entry("on those and a tag being set", `{"ForAllValues:StringLike": {"s3:RequestObjectTagKeys": "op*"}, "StringLike": {"s3:RequestObjectTag/open": "*"}}`, false, true, false, false),
				Entry("on any key", `{"ForAnyValue:StringEquals": {"s3:RequestObjectTagKeys": ["open", "other"]}}`, false, true, false, true),
				Entry("on a key, without a set operator", `{"StringEquals": {"s3:RequestObjectTagKeys": "open"}}`, false, true, false, false),
				Entry("on any other key, without a set operator", `{"StringNotEquals": {"s3:RequestObjectTagKeys": "secret"}}`, false, true, false, false),
				Entry("on a key that is none of several", `{"StringNotEquals": {"s3:RequestObjectTagKeys": ["other", "secret"]}}`, false, true, false, false),
				Entry("on a key that is none of several, which hold them all", `{"StringNotEquals": {"s3:RequestObjectTagKeys": ["open", "secret"]}}`, false, false, false, false),
				Entry("on a key like none of several patterns", `{"StringNotLike": {"s3:RequestObjectTagKeys": ["oth*", "sec*"]}}`, false, true, false, false),
				Entry("on a key that is neither a value nor a variable's", `{"StringNotEquals": {"s3:RequestObjectTagKeys": ["open", "${aws:username}"]}}`, false, false, true, false),
				Entry("on a tag being set", `{"Null": {"s3:RequestObjectTagKeys": "false"}}`, false, true, true, true),
				Entry("on no tag", `{"Null": {"s3:RequestObjectTagKeys": "true"}}`, true, false, false, false),
				Entry("on tags being set whose keys are all in a list, as Amazon recommends",
					`{"ForAllValues:StringEquals": {"s3:RequestObjectTagKeys": ["open", "other"]}, "Null": {"s3:RequestObjectTagKeys": "false"}}`, false, true, false, false),
				Entry("on a variable, which the key is not", `{"StringNotEquals": {"aws:username": "${s3:RequestObjectTagKeys}"}}`, rel == denc.Tentacle, false, false, false),
			)

			It("holds for a PutObjectTagging whose tags cannot be told", func(ctx SpecContext) {
				who = withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(allowS3))
				f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:PutObjectTagging", "arn:aws:s3:::*",
					`{"ForAnyValue:StringEquals": {"s3:RequestObjectTagKeys": "secret"}}`)))
				Expect(serve(ctx, h, http.MethodPut, "/acctbkt/from-?tagging", "<Tagging>")).To(Equal(403))
			})
		})
	}
})
