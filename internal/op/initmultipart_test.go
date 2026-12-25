//go:build integration

package op_test

import (
	"context"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("InitMultipart", cephtest.CheckCluster, func() {
	var f *writeFixture
	BeforeEach(func(ctx SpecContext) { f = newMPSite(ctx) })
	// uploads are the ids of the uploads that plain holds.
	uploads := func(ctx context.Context) (ids []string) {
		GinkgoHelper()
		f.site().Settle(f.rec)
		res, err := f.store.ListUploads(ctx, f.rec, op.ListUploadsParams{MaxUploads: 10})
		Expect(err).NotTo(HaveOccurred())
		for _, u := range res.Uploads {
			ids = append(ids, u.ID)
		}
		return ids
	}

	It("creates an upload holding the request's attrs, the ACL and the tags, owned by the requester", func(ctx SpecContext) {
		set := tags.Set{}
		Expect(set.Add("a", "b", tags.MaxObjectTags)).To(Succeed())
		attrs := map[string][]byte{meta.AttrContentType: []byte("text/plain\x00")}
		o := &op.InitMultipart{Attrs: attrs, ACL: acl.DefaultPolicy(f.alice.Owner, "Alice"), Tags: &set}
		Expect(op.Run(ctx, o, f.req(http.MethodPost, "plain", "k"))).To(Succeed())
		Expect(o.UploadID).To(HavePrefix(meta.MultipartUploadIDPrefix))
		Expect(o.UploadID).To(HaveLen(33), `"2~" and the 31 characters gen_rand_alphanumeric writes`)
		Expect(o.Upload).NotTo(BeNil())
		Expect(o.Upload.ID).To(Equal(o.UploadID))
		up, err := f.upload(ctx, "k", o.UploadID)
		Expect(err).NotTo(HaveOccurred())
		// Every system object's write adds these two.
		delete(up.Attrs, meta.AttrPrefix+"pg_ver")
		delete(up.Attrs, meta.AttrPrefix+"source_zone")
		Expect(up.Attrs).To(Equal(map[string][]byte{
			meta.AttrContentType: []byte("text/plain\x00"), meta.AttrACL: f.aliceACL, tags.Attr: encodedTags(set),
		}))
		Expect(up.Owner).To(Equal(f.alice.Owner))
		Expect(up.OwnerName).To(Equal("Alice"))
		Expect(up.Placement).To(Equal(meta.PlacementRule{Name: "default-placement"}))
		Expect(attrs).To(HaveLen(1), "the request's attrs stay as the handler gave them")
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("stores no tag attr for an empty tag set, as encode_obj_tags_attr skips one", func(ctx SpecContext) {
		o := &op.InitMultipart{ACL: acl.DefaultPolicy(f.alice.Owner, "Alice"), Tags: &tags.Set{}}
		Expect(op.Run(ctx, o, f.req(http.MethodPost, "plain", "k"))).To(Succeed())
		up, err := f.upload(ctx, "k", o.UploadID)
		Expect(err).NotTo(HaveOccurred())
		Expect(up.Attrs).NotTo(HaveKey(tags.Attr))
	})
	It("hands the store its retention and legal hold as the upload's, and none when it has none", func(ctx SpecContext) {
		stored := func(o *op.InitMultipart, key string) meta.MultipartUploadInfo {
			GinkgoHelper()
			o.ACL = acl.DefaultPolicy(f.alice.Owner, "Alice")
			Expect(op.Run(ctx, o, f.req(http.MethodPost, "plain", key))).To(Succeed())
			p := f.uploadOf(key, o.UploadID)
			d := denc.NewDecoder(f.site().Site.Object(p.pool, p.ns, p.oid).Data)
			info := meta.DecodeMultipartUploadInfo(d)
			Expect(d.Err()).NotTo(HaveOccurred())
			return info
		}
		retention := &meta.ObjectRetention{Mode: "COMPLIANCE", RetainUntil: time.Date(2030, 1, 2, 3, 4, 5, 6, time.UTC)}
		hold := &meta.ObjectLegalHold{Status: "ON"}
		info := stored(&op.InitMultipart{Retention: retention, LegalHold: hold}, "k")
		Expect(info.Retention).To(Equal(retention))
		Expect(info.LegalHold).To(Equal(hold))
		info = stored(&op.InitMultipart{}, "j")
		Expect(info.Retention).To(BeNil())
		Expect(info.LegalHold).To(BeNil())
	})
	It("takes the bucket's placement with the request's storage class as the upload's", func(ctx SpecContext) {
		f = newColdSite(ctx)
		f.env.Multipart = f.store
		o := &op.InitMultipart{ACL: acl.DefaultPolicy(f.alice.Owner, "Alice"), StorageClass: "COLD"}
		Expect(op.Run(ctx, o, f.req(http.MethodPost, "plain", "k"))).To(Succeed())
		up, err := f.upload(ctx, "k", o.UploadID)
		Expect(err).NotTo(HaveOccurred())
		Expect(up.Placement).To(Equal(meta.PlacementRule{Name: "default-placement", StorageClass: "COLD"}))
	})
	It("authorizes s3:PutObject on the bucket with its ACL permission", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		f.env.Authz = authz
		Expect(op.Run(ctx, &op.InitMultipart{}, f.req(http.MethodPost, "plain", "k"))).To(Succeed())
		Expect(authz.VerifyBucketCallCount()).To(Equal(1))
		_, _, a, perm := authz.VerifyBucketArgsForCall(0)
		Expect(a).To(Equal(policy.S3PutObject))
		Expect(perm).To(Equal(acl.PermFor(policy.S3PutObject)))
	})
	It("refuses a bucket that does not exist before checking permissions", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		f.env.Authz = authz
		Expect(op.Run(ctx, &op.InitMultipart{}, f.req(http.MethodPost, "nope", "k"))).To(MatchError(op.ErrNoSuchBucket))
		Expect(authz.Invocations()).To(BeEmpty())
	})
	It("refuses a storage class the bucket's placement lacks as InvalidArgument once the requester is authorized", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.InitMultipart{StorageClass: "GLACIAL"}, f.req(http.MethodPost, "plain", "k"))).To(MatchError(op.ErrInvalidArgument))
		r := f.req(http.MethodPost, "plain", "k")
		r.Identity = f.bob
		Expect(op.Run(ctx, &op.InitMultipart{StorageClass: "GLACIAL"}, r)).To(MatchError(op.ErrAccessDenied))
	})
	It("refuses a key-less request as InvalidArgument and creates nothing", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.InitMultipart{}, f.req(http.MethodPost, "plain", ""))).To(MatchError(op.ErrInvalidArgument))
		Expect(uploads(ctx)).To(BeEmpty())
	})
	Describe("a block of public ACLs, which radosgw does not check here", func() {
		It("refuses a public ACL once the requester is authorized and creates nothing", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})})
			o := &op.InitMultipart{ACL: publicReadOf(f.alice.Owner)}
			Expect(op.Run(ctx, o, f.req(http.MethodPost, "plain", "k"))).To(MatchError(op.ErrAccessDenied))
			Expect(uploads(ctx)).To(BeEmpty())
		})
		It("refuses a public ACL under a block that does not decode, which fails closed", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: {0xff}})
			r := f.req(http.MethodPost, "plain", "k")
			r.Identity.Admin = true
			Expect(op.Run(ctx, &op.InitMultipart{ACL: publicReadOf(f.alice.Owner)}, r)).To(MatchError(op.ErrAccessDenied))
			Expect(uploads(ctx)).To(BeEmpty())
		})
		It("creates an upload with a private ACL under the block", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})})
			Expect(op.Run(ctx, &op.InitMultipart{ACL: acl.DefaultPolicy(f.alice.Owner, "Alice")}, f.req(http.MethodPost, "plain", "k"))).To(Succeed())
			Expect(uploads(ctx)).To(HaveLen(1))
		})
		It("creates an upload with a public ACL under a block that does not block public ACLs", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: publicAccessAttr(acl.PublicAccessBlock{IgnorePublicACLs: true})})
			Expect(op.Run(ctx, &op.InitMultipart{ACL: publicReadOf(f.alice.Owner)}, f.req(http.MethodPost, "plain", "k"))).To(Succeed())
			Expect(uploads(ctx)).To(HaveLen(1))
		})
	})
	It("runs Precheck once the bucket is loaded and before the requester is authorized, its error ending the request", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		f.env.Authz = authz
		calls := 0
		precheck := func(context.Context, *op.InitMultipart) error { calls++; return op.ErrInvalidArgument }
		Expect(op.Run(ctx, &op.InitMultipart{Precheck: precheck}, f.req(http.MethodPost, "nope", "k"))).To(MatchError(op.ErrNoSuchBucket))
		Expect(calls).To(BeZero(), "a missing bucket answers first")
		Expect(op.Run(ctx, &op.InitMultipart{Precheck: precheck}, f.req(http.MethodPost, "plain", "k"))).To(MatchError(op.ErrInvalidArgument))
		Expect(calls).To(Equal(1))
		Expect(authz.Invocations()).To(BeEmpty(), "no check is made")
		Expect(uploads(ctx)).To(BeEmpty())
		pass := func(context.Context, *op.InitMultipart) error { calls++; return nil }
		Expect(op.Run(ctx, &op.InitMultipart{Precheck: pass}, f.req(http.MethodPost, "plain", "k"))).To(Succeed())
		Expect(calls).To(Equal(2))
		Expect(authz.VerifyBucketCallCount()).To(Equal(1))
		Expect(uploads(ctx)).To(HaveLen(1))
	})
	It("creates nothing for a requester refused write permission", func(ctx SpecContext) {
		r := f.req(http.MethodPost, "plain", "k")
		r.Identity = f.bob
		Expect(op.Run(ctx, &op.InitMultipart{ACL: acl.DefaultPolicy(f.bob.Owner, "Bob")}, r)).To(MatchError(op.ErrAccessDenied))
		Expect(uploads(ctx)).To(BeEmpty())
	})
	Describe("the protocol's hook and the checks of stored state, all once the requester is authorized", func() {
		It("runs Params only for an authorized requester, and its error ends the request", func(ctx SpecContext) {
			calls := 0
			params := func(context.Context, *op.InitMultipart) error { calls++; return op.ErrInvalidRequest }
			r := f.req(http.MethodPost, "plain", "k")
			r.Identity = f.bob
			Expect(op.Run(ctx, &op.InitMultipart{Params: params}, r)).To(MatchError(op.ErrAccessDenied))
			Expect(calls).To(BeZero())
			Expect(op.Run(ctx, &op.InitMultipart{Params: params}, f.req(http.MethodPost, "plain", "k"))).To(MatchError(op.ErrInvalidRequest))
			Expect(calls).To(Equal(1))
			Expect(uploads(ctx)).To(BeEmpty())
		})
		It("refuses the public ACL Params builds under the block, once authorized", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})})
			params := func(_ context.Context, o *op.InitMultipart) error { o.ACL = publicReadOf(f.alice.Owner); return nil }
			Expect(op.Run(ctx, &op.InitMultipart{Params: params}, f.req(http.MethodPost, "plain", "k"))).To(MatchError(op.ErrAccessDenied))
			Expect(uploads(ctx)).To(BeEmpty())
		})
		It("refuses a storage class the zone lacks, an SSE-C name beside another, a default that does not decode, then a KMS setting alone, before Params", func(ctx SpecContext) {
			calls := 0
			params := func(context.Context, *op.InitMultipart) error { calls++; return nil }
			alone := map[string]string{op.EncryptionKeyIDName: "k"}
			pair := map[string]string{op.EncryptionKeyIDName: "k", op.EncryptionCustomerPrefix + "key": "a2V5"}
			for _, c := range []struct {
				stored []byte
				o      *op.InitMultipart
				msg    string
			}{
				{[]byte{1}, &op.InitMultipart{StorageClass: "NOPE", AskedEncryption: pair, Params: params}, "invalid dest placement"},
				{[]byte{1}, &op.InitMultipart{AskedEncryption: pair, Params: params}, "can't do sse-c"},
				{[]byte{1}, &op.InitMultipart{AskedEncryption: alone, Params: params}, "can't decode bucket_encryption_conf"},
				{[]byte{1}, &op.InitMultipart{Params: params}, "can't decode bucket_encryption_conf"},
				{encryptionAttr(aesEncryption()), &op.InitMultipart{AskedEncryption: alone, Params: params}, "incomplete rest sse parms"},
			} {
				f.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: c.stored})
				err := op.Run(ctx, c.o, f.req(http.MethodPost, "plain", "k"))
				Expect(err).To(MatchError(op.ErrInvalidArgument))
				Expect(err).To(MatchError(ContainSubstring(c.msg)))
			}
			Expect(calls).To(BeZero())
			Expect(uploads(ctx)).To(BeEmpty())
		})
		It("refuses an upload that is to be encrypted once Params has run, whether the request or the bucket's default asks", func(ctx SpecContext) {
			calls := 0
			params := func(context.Context, *op.InitMultipart) error { calls++; return nil }
			run := func(asked map[string]string) error {
				return op.Run(ctx, &op.InitMultipart{AskedEncryption: asked, Secure: secureTransport, Params: params}, f.req(http.MethodPost, "plain", "k"))
			}
			Expect(run(map[string]string{op.EncryptionName: "ROT13"})).To(MatchError(ContainSubstring("aws:kms or AES256")))
			Expect(run(map[string]string{op.EncryptionCustomerPrefix + "algorithm": "AES256"})).To(MatchError(op.ErrNotImplemented))
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: encryptionAttr(aesEncryption())})
			Expect(run(nil)).To(MatchError(op.ErrInvalidArgument))
			Expect(calls).To(Equal(3))
			Expect(uploads(ctx)).To(BeEmpty())
		})
		It("answers a refused requester 403 whatever the bucket holds", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{
				op.AttrBucketEncryption: {1},
				op.AttrPublicAccess:     publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true}),
			})
			r := f.req(http.MethodPost, "plain", "k")
			r.Identity = f.bob
			o := &op.InitMultipart{StorageClass: "NOPE", ACL: publicReadOf(f.bob.Owner)}
			Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied))
			Expect(uploads(ctx)).To(BeEmpty())
		})
	})
})
