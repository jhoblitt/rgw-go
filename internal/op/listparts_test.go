//go:build integration

package op_test

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// brokenGrantsACL is an RGWAccessControlPolicy whose owner decodes and whose
// grant list does not: two bytes where RGWAccessControlList::decode wants a
// struct header. decode_policy reads the owner of it and nothing else
// (entryOwner, internal/driver/attrs_test.go), while a decode of the whole
// policy fails, as the authorizer's and ListParts' do. No S3 op writes one.
func brokenGrantsACL(owner acl.Owner) []byte {
	e := denc.NewEncoder()
	f := e.BeginStruct(2, 2)
	owner.Encode(e, denc.Squid)
	e.Raw([]byte{0xff, 0xff})
	e.EndStruct(f)
	return e.Bytes()
}

var _ = Describe("ListParts", cephtest.CheckCluster, func() {
	var (
		f  *writeFixture
		id string
	)
	BeforeEach(func(ctx SpecContext) {
		f = newMPSite(ctx)
		id = f.initUpload(ctx, "k")
	})
	// metaKey is the meta object of key's upload uploadID.
	metaKey := func(key, uploadID string) meta.ObjKey {
		return meta.ObjKey{Name: meta.MultipartMetaName(key, uploadID), NS: meta.NSMultipart}
	}
	// editMeta has fn change the attrs of the meta object of k's upload id.
	editMeta := func(id string, fn func(attrs map[string][]byte)) {
		GinkgoHelper()
		at := f.uploadOf("k", id)
		f.site().Site.Edit(at.pool, at.ns, at.oid, func(o *cephstate.Object) { fn(o.Xattrs) })
	}

	It("is radosgw's list_multipart, a read of s3:ListMultipartUploadParts", func() {
		o := &op.ListParts{}
		Expect(o.Name()).To(Equal("list_multipart"))
		Expect(o.Action()).To(Equal(policy.S3ListMultipartUploadParts))
		Expect(o.OpMask()).To(Equal(op.OpTypeRead))
	})
	It("lists a page of the parts past the marker, with the upload's owner and storage class", func(ctx SpecContext) {
		for n := range 3 {
			f.uploadPart(ctx, "k", id, n+1, []byte("x"))
		}
		o := &op.ListParts{UploadID: id, Marker: 1, MaxParts: 1}
		Expect(op.Run(ctx, o, f.req(http.MethodGet, "plain", "k"))).To(Succeed())
		Expect(o.Result.Parts).To(ConsistOf(HaveField("Number", 2)))
		Expect([]any{o.Result.NextMarker, o.Result.Truncated}).To(Equal([]any{2, true}))
		Expect(o.Owner).To(Equal(acl.Owner{ID: meta.ParseOwner("alice"), DisplayName: "Alice"}))
		Expect(o.StorageClass).To(Equal(meta.StorageClassStandard))
		Expect(o.Upload.ID).To(Equal(id))
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("lists the parts of the upload named, not another's of the key, from the marker for the page size", func(ctx SpecContext) {
		data := make([]string, 14)
		for i := range data {
			data[i] = "x"
		}
		attrs := map[string][]byte{meta.AttrACL: f.aliceACL}
		up := f.site().AddUpload(f.rec, meta.ObjKey{Name: "k"}, op.UploadParams{Placement: f.rec.Info.PlacementRule, Attrs: attrs}, data...)
		o := &op.ListParts{UploadID: up.ID, Marker: 4, MaxParts: 9}
		Expect(op.Run(ctx, o, f.req(http.MethodGet, "plain", "k"))).To(Succeed())
		numbers := make([]int, 0, len(o.Result.Parts))
		for _, p := range o.Result.Parts {
			numbers = append(numbers, p.Number)
		}
		Expect(numbers).To(Equal([]int{5, 6, 7, 8, 9, 10, 11, 12, 13}))
		other := &op.ListParts{UploadID: id, MaxParts: 9}
		Expect(op.Run(ctx, other, f.req(http.MethodGet, "plain", "k"))).To(Succeed())
		Expect(other.Result.Parts).To(BeEmpty())
	})
	DescribeTable("reports the upload's checksum algorithm and type, and each part's checksum, on Tentacle, and none on Squid",
		func(ctx SpecContext, algorithm, wantType string) {
			init := &op.InitMultipart{ACL: acl.DefaultPolicy(f.alice.Owner, "Alice"), ChecksumField: checksumFields("x-amz-checksum-algorithm", algorithm)}
			Expect(op.Run(ctx, init, f.req(http.MethodPost, "plain", "k"))).To(Succeed())
			f.uploadPart(ctx, "k", init.UploadID, 1, []byte("x"))
			o := &op.ListParts{UploadID: init.UploadID, MaxParts: 10}
			Expect(op.Run(ctx, o, f.req(http.MethodGet, "plain", "k"))).To(Succeed())
			t, _ := cksum.ParseName(algorithm)
			if f.store.Release() < denc.Tentacle {
				t = cksum.None
			}
			Expect([]any{o.ChecksumAlgorithm, o.ChecksumType}).To(Equal([]any{t, wantType}))
			Expect(o.Result.Parts).To(HaveExactElements(HaveField("Checksum", WithTransform(func(c *cksum.Cksum) cksum.Type {
				if c == nil {
					return cksum.None
				}
				return c.Type
			}, Equal(t)))))
		},
		Entry("a CRC32C upload on Tentacle, FULL_OBJECT", cephtest.On(denc.Tentacle), "CRC32C", cksum.FullObjectType),
		Entry("a SHA256 upload on Tentacle, COMPOSITE", cephtest.On(denc.Tentacle), "SHA256", cksum.CompositeType),
		Entry("a CRC32C upload on Squid, whose upload keeps no type", cephtest.On(denc.Squid), "CRC32C", ""),
	)
	It("authorizes s3:ListMultipartUploadParts on the upload's meta object, its attrs as the object's", func(ctx SpecContext) {
		fake := &opfakes.FakeAuthorizer{}
		var seen *op.ObjectState
		fake.VerifyObjectCalls(func(_ context.Context, r *op.Request, _ policy.Action, _ acl.Permission) error {
			seen = r.ObjState
			return nil
		})
		f.env.Authz = fake
		Expect(op.Run(ctx, &op.ListParts{UploadID: id, MaxParts: 10}, f.req(http.MethodGet, "plain", "k"))).To(Succeed())
		Expect(fake.VerifyObjectCallCount()).To(Equal(1))
		_, _, a, perm := fake.VerifyObjectArgsForCall(0)
		Expect([]any{a, perm}).To(Equal([]any{policy.S3ListMultipartUploadParts, acl.PermFor(policy.S3ListMultipartUploadParts)}))
		up, err := f.upload(ctx, "k", id)
		Expect(err).NotTo(HaveOccurred())
		Expect([]any{seen.Exists, seen.Key, seen.Bucket.Info.Bucket.Name}).To(Equal([]any{true, metaKey("k", id), "plain"}))
		Expect(seen.Attrs).To(Equal(up.Attrs))
	})
	It("authorizes against an upload's missing meta object, whose rule decides the answer, not NoSuchUpload", func(ctx SpecContext) {
		fake := &opfakes.FakeAuthorizer{}
		fake.VerifyObjectReturns(op.ErrNoSuchKey)
		f.env.Authz = fake
		r := f.req(http.MethodGet, "plain", "k")
		Expect(op.Run(ctx, &op.ListParts{UploadID: "2~nope", MaxParts: 10}, r)).To(MatchError(op.ErrNoSuchKey))
		Expect([]any{r.ObjState.Exists, r.ObjState.Key}).To(Equal([]any{false, metaKey("k", "2~nope")}))
	})
	It("answers NoSuchUpload for a missing upload when the missing-object rule lets it through", func(ctx SpecContext) {
		f.env.Authz = &opfakes.FakeAuthorizer{}
		Expect(op.Run(ctx, &op.ListParts{UploadID: "2~nope", MaxParts: 10}, f.req(http.MethodGet, "plain", "k"))).To(MatchError(op.ErrNoSuchUpload))
	})
	It("returns another error reading the upload as it is", func(ctx SpecContext) {
		f.site().Site.On(cephtap.Reads, f.at(f.uploadOf("k", id))).Refuse(cephtap.EIO)
		Expect(op.Run(ctx, &op.ListParts{UploadID: id, MaxParts: 10}, f.req(http.MethodGet, "plain", "k"))).To(MatchError(op.ErrUnknown))
	})
	Describe("an empty upload id", func() {
		It("authorizes against the object's own state, then answers NoSuchUpload", func(ctx SpecContext) {
			f.put(ctx, "k", []byte("x"))
			fake := &opfakes.FakeAuthorizer{}
			f.env.Authz = fake
			at := f.uploadOf("k", id)
			asked := f.site().Site.Record(cephtap.In(f.site().Site.Place(at.pool, at.ns)))
			r := f.req(http.MethodGet, "plain", "k")
			Expect(op.Run(ctx, &op.ListParts{MaxParts: 10}, r)).To(MatchError(op.ErrNoSuchUpload))
			Expect([]any{r.ObjState.Exists, r.ObjState.Key}).To(Equal([]any{true, meta.ObjKey{Name: "k"}}))
			Expect(fake.VerifyObjectCallCount()).To(Equal(1))
			Expect(asked.Ops()).To(BeEmpty(), "no upload is looked for")
		})
		It("takes a missing object's answer from read_obj_policy's rule", func(ctx SpecContext) {
			fake := &opfakes.FakeAuthorizer{}
			fake.VerifyObjectReturns(op.ErrAccessDenied)
			f.env.Authz = fake
			r := f.req(http.MethodGet, "plain", "k")
			Expect(op.Run(ctx, &op.ListParts{MaxParts: 10}, r)).To(MatchError(op.ErrAccessDenied))
			Expect(r.ObjState.Exists).To(BeFalse())
		})
	})
	It("reports no owner for an upload whose meta object has no ACL", func(ctx SpecContext) {
		editMeta(id, func(attrs map[string][]byte) { delete(attrs, meta.AttrACL) })
		f.env.Authz = &opfakes.FakeAuthorizer{}
		o := &op.ListParts{UploadID: id, MaxParts: 10}
		Expect(op.Run(ctx, o, f.req(http.MethodGet, "plain", "k"))).To(Succeed())
		Expect(o.Owner).To(Equal(acl.Owner{}))
	})
	It("answers 500 UnknownError, decode_policy's EIO, for a meta object ACL that does not decode, listing nothing", func(ctx SpecContext) {
		f.uploadPart(ctx, "k", id, 1, []byte("x"))
		editMeta(id, func(attrs map[string][]byte) { attrs[meta.AttrACL] = []byte{0xff} })
		f.env.Authz = &opfakes.FakeAuthorizer{}
		o := &op.ListParts{UploadID: id, MaxParts: 10}
		Expect(op.Run(ctx, o, f.req(http.MethodGet, "plain", "k"))).To(MatchError(op.ErrUnknown))
		Expect(o.Result.Parts).To(BeEmpty())
	})
	It("answers 500 UnknownError for a meta object ACL whose owner decodes and whose grants do not, naming no owner and listing nothing", func(ctx SpecContext) {
		owner := acl.Owner{ID: f.alice.Owner, DisplayName: "Alice"}
		f.uploadPart(ctx, "k", id, 1, []byte("x"))
		editMeta(id, func(attrs map[string][]byte) { attrs[meta.AttrACL] = brokenGrantsACL(owner) })
		f.env.Authz = &opfakes.FakeAuthorizer{}
		o := &op.ListParts{UploadID: id, MaxParts: 10}
		Expect(op.Run(ctx, o, f.req(http.MethodGet, "plain", "k"))).To(MatchError(op.ErrUnknown))
		Expect(o.Owner).To(Equal(acl.Owner{}), "the owner the policy names is not the result's")
		Expect(o.Result.Parts).To(BeEmpty())
	})
	It("lists nothing for a requester refused permission", func(ctx SpecContext) {
		r := f.req(http.MethodGet, "plain", "k")
		r.Identity = f.bob
		Expect(op.Run(ctx, &op.ListParts{UploadID: id, MaxParts: 10}, r)).To(MatchError(op.ErrAccessDenied))
	})
	It("refuses a bucket that does not exist before checking permissions", func(ctx SpecContext) {
		fake := &opfakes.FakeAuthorizer{}
		f.env.Authz = fake
		Expect(op.Run(ctx, &op.ListParts{UploadID: id}, f.req(http.MethodGet, "nope", "k"))).To(MatchError(op.ErrNoSuchBucket))
		Expect(fake.Invocations()).To(BeEmpty())
	})

	Describe("with radosgw's ACL evaluation, when no policy decides", func() {
		var bob op.Identity
		BeforeEach(func() {
			f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
			u := meta.NewUserInfo()
			u.UserID, u.DisplayName, u.Type = meta.UserID{ID: "bob"}, "Bob", meta.IdentityRGW
			bob = op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, AccessKey: "bob"}
		})
		readBy := func(who string) acl.Policy {
			p := acl.DefaultPolicy(f.alice.Owner, "Alice")
			p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner(who), Name: who, Permission: acl.PermRead})
			return p
		}
		// initWith starts alice's upload of key k under policy p.
		initWith := func(ctx context.Context, p acl.Policy) string {
			GinkgoHelper()
			o := &op.InitMultipart{ACL: p}
			Expect(op.Run(ctx, o, f.req(http.MethodPost, "plain", "k"))).To(Succeed())
			return o.UploadID
		}
		bobLists := func(ctx context.Context, uploadID string) (*op.ListParts, error) {
			r := f.req(http.MethodGet, "plain", "k")
			r.Identity = bob
			o := &op.ListParts{UploadID: uploadID, MaxParts: 10}
			return o, op.Run(ctx, o, r)
		}

		It("lets a grantee of the upload's own ACL list its parts", func(ctx SpecContext) {
			up := initWith(ctx, readBy("bob"))
			f.uploadPart(ctx, "k", up, 1, []byte("x"))
			o, err := bobLists(ctx, up)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Result.Parts).To(HaveLen(1))
		})
		It("refuses a grantee of the bucket alone, as the meta object's ACL decides, not the bucket's", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{meta.AttrACL: encodedPolicy(readBy("bob"))})
			_, err := bobLists(ctx, id)
			Expect(err).To(MatchError(op.ErrAccessDenied))
		})
		It("refuses a grantee of the object of the same key, whose ACL is not the upload's", func(ctx SpecContext) {
			f.putAttrs(ctx, "k", "x", map[string][]byte{meta.AttrACL: encodedPolicy(readBy("bob"))})
			_, err := bobLists(ctx, id)
			Expect(err).To(MatchError(op.ErrAccessDenied))
		})
		It("answers a requester who may not list the bucket AccessDenied whether or not the upload exists", func(ctx SpecContext) {
			_, existing := bobLists(ctx, id)
			_, missing := bobLists(ctx, "2~nope")
			Expect(existing).To(MatchError(op.ErrAccessDenied))
			Expect(missing).To(MatchError(op.ErrAccessDenied))
			Expect(messageOf(missing)).To(Equal(messageOf(existing)))
		})
		It("answers a requester who may list the bucket NoSuchKey for a missing upload, as read_obj_policy's ENOENT", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{meta.AttrACL: encodedPolicy(readBy("bob"))})
			_, err := bobLists(ctx, "2~nope")
			Expect(err).To(MatchError(op.ErrNoSuchKey))
		})
		It("gives a meta object without an ACL the bucket owner's default policy, which refuses others", func(ctx SpecContext) {
			f.uploadPart(ctx, "k", id, 1, []byte("x"))
			editMeta(id, func(attrs map[string][]byte) { delete(attrs, meta.AttrACL) })
			o, err := bobLists(ctx, id)
			Expect(err).To(MatchError(op.ErrAccessDenied))
			Expect(o.Result.Parts).To(BeEmpty())
			Expect(op.Run(ctx, &op.ListParts{UploadID: id, MaxParts: 10}, f.req(http.MethodGet, "plain", "k"))).To(Succeed(), "the bucket owner")
		})
		It("owns a meta object without an ACL by the bucket owner, not the upload's initiator", func(ctx SpecContext) {
			up := f.site().AddUpload(f.rec, meta.ObjKey{Name: "k"}, op.UploadParams{
				Owner: bob.Owner, OwnerName: "Bob", Attrs: map[string][]byte{meta.AttrACL: encodedPolicy(acl.DefaultPolicy(bob.Owner, "Bob"))},
			}, "x")
			_, err := bobLists(ctx, up.ID)
			Expect(err).NotTo(HaveOccurred(), "while the ACL is there")
			editMeta(up.ID, func(attrs map[string][]byte) { delete(attrs, meta.AttrACL) })
			_, err = bobLists(ctx, up.ID)
			Expect(err).To(MatchError(op.ErrAccessDenied), "the initiator")
			own := &op.ListParts{UploadID: up.ID, MaxParts: 10}
			Expect(op.Run(ctx, own, f.req(http.MethodGet, "plain", "k"))).To(Succeed(), "the bucket owner")
			Expect(own.Result.Parts).To(HaveLen(1))
		})
		It("refuses everyone a meta object whose ACL does not decode, before the op mask, listing nothing", func(ctx SpecContext) {
			f.uploadPart(ctx, "k", id, 1, []byte("x"))
			editMeta(id, func(attrs map[string][]byte) { attrs[meta.AttrACL] = []byte{0xff} })
			o, err := bobLists(ctx, id)
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(op.IsBeforeVerify(err)).To(BeTrue())
			own := &op.ListParts{UploadID: id, MaxParts: 10}
			Expect(op.Run(ctx, own, f.req(http.MethodGet, "plain", "k"))).To(MatchError(op.ErrUnknown))
			Expect(append(o.Result.Parts, own.Result.Parts...)).To(BeEmpty())
		})
		It("refuses the upload's owner and another user alike a meta object whose ACL names an owner but whose grants do not decode", func(ctx SpecContext) {
			owner := acl.Owner{ID: f.alice.Owner, DisplayName: "Alice"}
			f.uploadPart(ctx, "k", id, 1, []byte("x"))
			editMeta(id, func(attrs map[string][]byte) { attrs[meta.AttrACL] = brokenGrantsACL(owner) })
			o, err := bobLists(ctx, id)
			Expect(err).To(MatchError(op.ErrUnknown), "another user")
			Expect(op.IsBeforeVerify(err)).To(BeTrue(), "the policy read refuses it before the op mask")
			Expect(o.Result.Parts).To(BeEmpty())
			own := &op.ListParts{UploadID: id, MaxParts: 10}
			Expect(op.Run(ctx, own, f.req(http.MethodGet, "plain", "k"))).To(MatchError(op.ErrUnknown), "the upload's owner")
			Expect(own.Result.Parts).To(BeEmpty())
		})
		It("lists no upload's parts for an empty upload id, whatever the object's ACL grants", func(ctx SpecContext) {
			f.putAttrs(ctx, "k", "x", map[string][]byte{meta.AttrACL: encodedPolicy(readBy("bob"))})
			f.uploadPart(ctx, "k", id, 1, []byte("x"))
			o, err := bobLists(ctx, "")
			Expect(err).To(MatchError(op.ErrNoSuchUpload))
			Expect(o.Result.Parts).To(BeEmpty())
		})
	})
	It("reports the storage class of the upload's placement", func(ctx SpecContext) {
		f := newColdSite(ctx)
		f.env.Multipart = f.store
		up := f.site().AddUpload(f.rec, meta.ObjKey{Name: "k"}, op.UploadParams{
			Placement: meta.PlacementRule{Name: "default-placement", StorageClass: "COLD"}, Attrs: map[string][]byte{meta.AttrACL: f.aliceACL},
		})
		o := &op.ListParts{UploadID: up.ID, MaxParts: 10}
		Expect(op.Run(ctx, o, f.req(http.MethodGet, "plain", "k"))).To(Succeed())
		Expect(o.StorageClass).To(Equal("COLD"))
	})
})
