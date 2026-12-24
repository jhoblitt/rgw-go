package authz_test

import (
	"net/http"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// postFormQueries are query strings that make a POST another op.
var postFormQueries = []string{"", "uploads", "uploadId=u", "uploads&uploadId=u", "tagging", "acl", "versionId=v"}

// postFormActions are the actions an upload is authorized for.
var postFormActions = []policy.Action{policy.S3PutObject, policy.S3PutObjectAcl, policy.S3PutObjectTagging}

func postFormBob() meta.UserInfo {
	return meta.UserInfo{UserID: meta.ParseUserID("t$bob"), DisplayName: "Bob", Type: meta.IdentityRGW}
}

var _ = Describe("a POST object's environment", storeless.Spec, func() {
	var (
		cfg  authz.Config
		form *op.PostFormConditions
		// spoof are headers that set the ACL, the tags and the storage class of
		// any other write.
		spoof []string
	)
	BeforeEach(func() {
		cfg = envConfig(denc.Tentacle)
		form = &op.PostFormConditions{
			CannedACL: "public-read", StorageClass: "COLD",
			Tags: &tags.Set{Tags: []tags.Tag{{Key: "a", Value: "1"}, {Key: "b", Value: "2"}}},
		}
		spoof = []string{
			"X-Amz-Acl", "bucket-owner-full-control", "X-Amz-Grant-Read", `id="bob"`,
			"X-Amz-Tagging", "a=9", "X-Amz-Storage-Class", "STANDARD",
		}
	})
	// upload is a form's request for o with a query string and headers.
	upload := func(query string, hdr ...string) *op.Request {
		r := envRequest(http.MethodPost, "b", "o", query, hdr...)
		r.PostForm = form
		return r
	}
	It("holds the encryption the write takes, the form's ACL and the form's tags, whatever headers and query string come with it", func() {
		for _, q := range postFormQueries {
			r := upload(q, spoof...)
			r.CryptAttrs = map[string]string{"x-amz-server-side-encryption": "aws:kms"}
			pairs, tagsFirst := authz.EnvPairs(cfg, r, policy.S3PutObject)
			Expect(pairs).To(Equal(with(baseFor(""),
				"s3:x-amz-server-side-encryption", "aws:kms",
				"s3:x-amz-acl", "public-read",
				"s3:RequestObjectTag/a", "1", "s3:RequestObjectTag/b", "2")), "?"+q)
			Expect(tagsFirst).To(BeTrue(), "the bucket's tags come before them, ?%s", q)
		}
	})

	It("gives the permissions of the ACL and of the tags the form's own", func() {
		for _, q := range postFormQueries {
			r := upload(q, spoof...)
			Expect(pairsOf(cfg, r, policy.S3PutObjectAcl)).To(Equal(with(baseFor(""), "s3:x-amz-acl", "public-read")), "?"+q)
			Expect(pairsOf(cfg, r, policy.S3PutObjectTagging)).To(Equal(with(baseFor(""),
				"s3:RequestObjectTag/a", "1", "s3:RequestObjectTag/b", "2")), "?"+q)
		}
	})

	It("holds no key for what the form does not set, whatever the headers set", func() {
		form = &op.PostFormConditions{}
		r := upload("uploads", spoof...)
		Expect(pairsOf(cfg, r, policy.S3PutObject)).To(Equal(baseFor("")))
		env := authz.BuildEnv(cfg, r, policy.S3PutObject)
		for _, key := range []string{"s3:x-amz-acl", "s3:x-amz-grant-read", "s3:RequestObjectTag/a", "s3:x-amz-storage-class"} {
			Expect(env.Lookup(key)).To(BeEmpty(), key)
		}
	})

	It("gives a Deny the form's storage class, and none for a form without one", func() {
		class := func() [][2]string {
			ps := authz.AmazonPairs(cfg, upload("", spoof...), policy.S3PutObject)
			return slices.DeleteFunc(ps, func(p [2]string) bool { return p[0] != "s3:x-amz-storage-class" })
		}
		Expect(class()).To(Equal([][2]string{{"s3:x-amz-storage-class", "COLD"}}))
		form.StorageClass = ""
		Expect(class()).To(BeEmpty())
	})

	Describe("the stored tags", func() {
		// verify judges a form's upload by id to alice's bucket, tagged k=v
		// unless bucketTags says otherwise, under a policy of one statement. The
		// request has no store to read an object's tags from.
		verify := func(ctx SpecContext, id op.Identity, statement string, bucketTags []byte, query string, a policy.Action) error {
			owner := userOwner("t", "alice")
			r := upload(query)
			r.Identity, r.Env = id, &op.Env{}
			r.BucketRec = &op.BucketRecord{
				Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "b"}, Owner: owner},
				Attrs: map[string][]byte{
					meta.AttrACL:     aclAttr(ownerACL(owner)),
					op.AttrIAMPolicy: []byte(doc(statement)),
					tags.Attr:        bucketTags,
				},
			}
			return authz.New(cfg).VerifyBucket(ctx, r, a, acl.PermWrite)
		}
		DescribeTable("are the bucket's, as a PutObject's are, whatever op the query string names",
			func(ctx SpecContext, effect, condition string, user meta.UserInfo, want error) {
				for _, a := range postFormActions {
					statement := stmt(effect, `"*"`, a.String(), "*", condition)
					for _, q := range postFormQueries {
						err := verify(ctx, identityOf(user), statement, encodeTags("k", "v"), q, a)
						if want == nil {
							Expect(err).NotTo(HaveOccurred(), "%s ?%s", a, q)
						} else {
							Expect(err).To(MatchError(want), "%s ?%s", a, q)
						}
					}
				}
			},
			Entry("a Deny they meet", "Deny", `{"StringEquals": {"s3:ResourceTag/k": "v"}}`, aliceInfo(), op.ErrAccessDenied),
			Entry("a Deny they do not meet", "Deny", `{"StringEquals": {"s3:ResourceTag/k": "w"}}`, aliceInfo(), nil),
			Entry("a Deny of every bucket without the tag", "Deny", `{"StringNotEquals": {"s3:ResourceTag/k": "v"}}`, aliceInfo(), nil),
			Entry("a Deny of every bucket without another value", "Deny", `{"StringNotEquals": {"s3:ResourceTag/k": "w"}}`, aliceInfo(), op.ErrAccessDenied),
			Entry("an Allow they meet", "Allow", `{"StringEquals": {"s3:ResourceTag/k": "v"}}`, postFormBob(), nil),
			Entry("an Allow they do not meet", "Allow", `{"StringEquals": {"s3:ResourceTag/k": "w"}}`, postFormBob(), op.ErrAccessDenied),
		)

		It("refuse the upload when they do not decode and a policy names one, and not otherwise", func(ctx SpecContext) {
			for _, a := range postFormActions {
				named := stmt("Deny", `"*"`, a.String(), "*", `{"StringEquals": {"s3:ResourceTag/k": "w"}}`)
				Expect(verify(ctx, identityOf(aliceInfo()), named, []byte{0xff, '&'}, "", a)).To(MatchError(ContainSubstring("reading the tags of bucket b")), a.String())
				unnamed := stmt("Deny", `"*"`, a.String(), "*", `{"StringEquals": {"aws:username": "carol"}}`)
				Expect(verify(ctx, identityOf(aliceInfo()), unnamed, []byte{0xff, '&'}, "", a)).To(Succeed(), a.String())
			}
		})

		It("are never those of the object the upload replaces, which are not read", func(ctx SpecContext) {
			for _, a := range postFormActions {
				for _, q := range postFormQueries {
					statement := stmt("Deny", `"*"`, a.String(), "*", `{"StringEquals": {"s3:ExistingObjectTag/k": "v"}}`)
					Expect(verify(ctx, identityOf(aliceInfo()), statement, encodeTags("k", "v"), q, a)).To(Succeed(), "%s ?%s", a, q)
				}
			}
		})
	})
})
