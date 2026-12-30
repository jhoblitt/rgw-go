//go:build integration

package op_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// countingBuckets is a bucket store that records the name of each bucket it
// loads.
type countingBuckets struct {
	op.BucketStore
	loaded *[]string
}

func (c countingBuckets) GetBucket(ctx context.Context, tenant, name string) (*op.BucketRecord, error) {
	*c.loaded = append(*c.loaded, name)
	return c.BucketStore.GetBucket(ctx, tenant, name)
}

// copyTags is an object store that notes the request id each copy comes with,
// which the driver keeps for no copy that writes the data anew.
type copyTags struct {
	op.ObjectStore
	tags []string
	dsts []*op.BucketRecord
}

func (s *copyTags) CopyObject(ctx context.Context, src *op.ObjectState, dst *op.BucketRecord, key meta.ObjKey, p op.CopyParams) (*op.PutResult, error) {
	s.tags, s.dsts = append(s.tags, p.Tag), append(s.dsts, dst)
	return s.ObjectStore.CopyObject(ctx, src, dst, key, p)
}

// addBucket creates name, id's.
func (f *writeFixture) addBucket(ctx context.Context, name string, id op.Identity, attrs map[string][]byte) *op.BucketRecord {
	GinkgoHelper()
	rec, err := f.store.CreateBucket(ctx, op.CreateBucketParams{
		Name: name, Owner: id.Owner, Zonegroup: f.store.ZoneGroup().ID, Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrs,
	})
	Expect(err).NotTo(HaveOccurred())
	return rec
}

// opMaskRefusesSources sets up a requester whose op mask refuses the write,
// on a destination that allows it, under the policy evaluator: alice's bucket
// "badpol", whose policy does not parse and which holds "src", is created,
// and the store's bucket loads and what it asks of the objects are recorded.
// It returns the request, the loads and the operations.
func (f *writeFixture) opMaskRefusesSources(ctx context.Context, key string) (*op.Request, *[]string, *cephtap.Log) {
	GinkgoHelper()
	f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
	rec := f.addBucket(ctx, "badpol", f.alice, map[string][]byte{meta.AttrACL: f.aliceACL, meta.AttrPrefix + "iam-policy": []byte("{")})
	_, err := f.store.PutObject(ctx, rec, meta.ObjKey{Name: "src"}, strings.NewReader("x"),
		op.PutParams{Size: 1, Attrs: map[string][]byte{meta.AttrACL: f.aliceACL}})
	Expect(err).NotTo(HaveOccurred())
	loaded := &[]string{}
	f.env.Buckets = countingBuckets{BucketStore: f.store, loaded: loaded}
	r := f.req(http.MethodPut, "plain", key)
	r.Identity.OpMask = op.OpTypeRead
	return r, loaded, f.objectOps()
}

// copyMsg is check_storage_class's message for a copy onto itself.
const copyMsg = "This copy request is illegal because it is trying to copy an object to itself without " +

	"changing the object's metadata, storage class, website redirect location or encryption attributes."

var _ = Describe("CopyObject", cephtest.CheckCluster, func() {
	var f *writeFixture
	BeforeEach(func(ctx SpecContext) {
		f = newWriteSite(ctx)
		f.putAttrs(ctx, "src", "hello", map[string][]byte{meta.AttrMetaPrefix + "k": []byte("v\x00")})
	})

	It("copies the source's data and metadata with the request's ACL and reports the source's ETag", func(ctx SpecContext) {
		o := f.copyOf("src")
		r := f.req(http.MethodPut, "plain", "dst")
		copies := &copyTags{ObjectStore: f.store}
		f.env.Objects = copies
		Expect(op.Run(ctx, o, r)).To(Succeed())
		Expect(copies.tags).To(Equal([]string{writeReqID}))
		Expect(o.ETag).To(Equal(md5Hex([]byte("hello"))))
		Expect(o.Mtime).To(Equal(smallMtime()))
		st := f.stat(ctx, "dst")
		Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrMetaPrefix+"k", []byte("v\x00")))
		Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrACL, f.aliceACL))
		// A copy that writes the data anew has a tag of its own, append_rand_alpha's
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L4936,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5164).
		Expect(strings.TrimSuffix(st.WriteTag, "\x00")).To(MatchRegexp(`^_[0-9A-Za-z_-]{31}$`))
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("passes the request's attrs, the ACL, the tag and the directive to the store", func(ctx SpecContext) {
		// The copy shares the tail of a source that has one, under the request's id.
		data := payload(4<<20 + 1)
		f.putAttrs(ctx, "src", string(data), map[string][]byte{meta.AttrMetaPrefix + "k": []byte("v\x00")})
		o := f.copyOf("src")
		o.Attrs = map[string][]byte{meta.AttrMetaPrefix + "n": []byte("w\x00")}
		o.Replace, o.StorageClass = true, meta.StorageClassStandard
		o.IfMatch, o.IfNoneMatch = new(`"`+md5Hex(data)+`"`), new("f")
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(Succeed())
		st := f.stat(ctx, "dst")
		Expect(st.Size).To(Equal(uint64(len(data))))
		Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrMetaPrefix+"n", []byte("w\x00")))
		Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrACL, f.aliceACL))
		Expect(st.Attrs).NotTo(HaveKey(meta.AttrMetaPrefix + "k"))
		Expect(st.StorageClass).To(BeElementOf("", meta.StorageClassStandard))
		Expect(strings.TrimSuffix(st.WriteTag, "\x00")).To(Equal(writeReqID), "the request id is the copy's tag")
		Expect(o.Attrs).To(HaveLen(1), "the request's attrs stay as the handler gave them")
		Expect(o.VersionID).To(BeEmpty(), "an object of a bucket never versioned has no version id")
	})
	It("passes the tag set REPLACE sets in RGWObjTags' encoding, none for none, and leaves the tags to the store under COPY", func(ctx SpecContext) {
		var set tags.Set
		Expect(set.Add("a", "b", tags.MaxObjectTags)).To(Succeed())
		var its tags.Set
		Expect(its.Add("its", "own", tags.MaxObjectTags)).To(Succeed())
		f.putAttrs(ctx, "src", "hello", map[string][]byte{tags.Attr: encodeTags(its)})
		for _, c := range []struct {
			name    string
			replace bool
			set     *tags.Set
			want    []byte
		}{
			{"COPY, beside the header's text among the request's attrs", false, &set, encodeTags(its)},
			{"REPLACE with a tag set", true, &set, encodeTags(set)},
			{"REPLACE without a tag header", true, nil, nil},
			{"REPLACE with an empty tag set", true, &tags.Set{}, nil},
		} {
			o := f.copyOf("src")
			o.Attrs = map[string][]byte{tags.Attr: []byte("a=b\x00")}
			o.ReplaceTags, o.TagSet = c.replace, c.set
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(Succeed(), c.name)
			if st := f.stat(ctx, "dst"); c.want == nil {
				Expect(st.Attrs).NotTo(HaveKey(tags.Attr), c.name)
			} else {
				Expect(st.Attrs).To(HaveKeyWithValue(tags.Attr, c.want), c.name)
			}
			Expect(o.Attrs).To(HaveKeyWithValue(tags.Attr, []byte("a=b\x00")), "%s: the request's attrs stay as the handler gave them", c.name)
		}
	})
	Describe("the source's prefetched head", func() {
		var lent *lender
		BeforeEach(func() {
			lent = &lender{ObjectStore: f.store}
			f.env.Objects = lent
		})
		It("is held while the store copies, and given back, dropped, when the op is over", func(ctx SpecContext) {
			Expect(op.Run(ctx, f.copyOf("src"), f.req(http.MethodPut, "plain", "dst"))).To(Succeed())
			Expect(lent.lent()).To(Equal(1))
			Expect(lent.copies.Load()).To(BeEquivalentTo(1))
			Expect(lent.releasedAtCopy.Load()).To(BeZero(), "the copy writes the head as its data, so the head was still held")
			Expect(lent.released.Load()).To(BeEquivalentTo(1))
			Expect(lent.prefetched[0].Head).To(BeNil())
			Expect(f.stat(ctx, "dst").ETag).To(Equal(md5Hex([]byte("hello"))))
		})
		DescribeTable("is given back however the op ends",
			func(ctx SpecContext, setup func(), want error) {
				setup()
				Expect(op.Run(ctx, f.copyOf("src"), f.req(http.MethodPut, "plain", "dst"))).To(MatchError(want))
				Expect(lent.lent()).To(Equal(1), "the head was prefetched")
				Expect(lent.released.Load()).To(BeEquivalentTo(1))
			},
			Entry("the store's copy fails", func() {
				f.site().Site.On(cephtap.Writes, f.at(f.headOf(meta.ObjKey{Name: "dst"}))).Refuse(cephtap.EIO)
			}, op.ErrUnknown),
			Entry("the source's read is refused", func() {
				authz := &opfakes.FakeAuthorizer{}
				authz.VerifyObjectInReturns(op.ErrAccessDenied)
				f.env.Authz = authz
			}, op.ErrAccessDenied),
		)
	})
	It("takes the request's metadata over the source's with REPLACE", func(ctx SpecContext) {
		o := f.copyOf("src")
		o.Replace = true
		o.Attrs = map[string][]byte{meta.AttrMetaPrefix + "n": []byte("w\x00")}
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(Succeed())
		st := f.stat(ctx, "dst")
		Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrMetaPrefix+"n", []byte("w\x00")))
		Expect(st.Attrs).NotTo(HaveKey(meta.AttrMetaPrefix + "k"))
	})
	It("refuses a source bucket that does not exist once the destination allows the request", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		f.env.Authz = authz
		o := f.copyOf("src")
		o.SrcBucket = "nope"
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrNoSuchBucket))
		Expect(authz.VerifyBucketCallCount()).To(Equal(1), "the destination is authorized before the source bucket is loaded")
	})
	It("refuses a destination storage class the placement lacks as InvalidArgument once the requester is authorized", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		f.env.Authz = authz
		o := f.copyOf("src")
		o.StorageClass = "GLACIAL"
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrInvalidArgument))
		Expect(authz.VerifyBucketCallCount()).To(Equal(1))
		Expect(authz.VerifyObjectInCallCount()).To(BeZero(), "init_permissions checks the placement before the source is read")
		f.env.Authz = op.OwnerOnly{}
		r := f.req(http.MethodPut, "plain", "dst")
		r.Identity = f.bob
		o = f.copyOf("src")
		o.StorageClass = "GLACIAL"
		Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied))
	})
	It("refuses a destination storage class the placement lacks ahead of the bucket's default encryption, as init_permissions comes first", func(ctx SpecContext) {
		f.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: {1}})
		o := f.copyOf("src")
		o.StorageClass = "GLACIAL"
		err := op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))
		Expect(err).To(MatchError(op.ErrInvalidArgument))
		Expect(messageOf(err)).To(BeEmpty(), "not the default's refusal, which has a message")
	})
	DescribeTable("answers a requester the destination refuses 403 before reading anything of the source",
		func(ctx SpecContext, srcBucket, srcKey string) {
			objects := f.objectOps()
			r := f.req(http.MethodPut, "plain", "dst")
			r.Identity = f.bob
			o := f.copyOf(srcKey)
			o.SrcBucket = srcBucket
			Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied))
			Expect(objects.Ops()).To(BeEmpty())
		},
		Entry("a source bucket that does not exist", "nope", "src"),
		Entry("a source key that does not exist", "plain", "nope"),
		Entry("a source that exists", "plain", "src"),
	)
	DescribeTable("answers a requester whose op mask refuses the write an identical 403 before reading anything of the source, as verify_op_mask precedes read_obj_policy",
		func(ctx SpecContext, srcBucket, srcKey string) {
			r, loaded, objects := f.opMaskRefusesSources(ctx, "dst")
			o := f.copyOf(srcKey)
			o.SrcBucket = srcBucket
			Expect(op.AsError(op.Run(ctx, o, r))).To(Equal(op.ErrAccessDenied))
			Expect(*loaded).To(Equal([]string{"plain"}), "only the destination is loaded")
			Expect(objects.Ops()).To(BeEmpty())
		},
		Entry("a source bucket that does not exist", "nope", "src"),
		Entry("a source key that does not exist", "plain", "nope"),
		Entry("a source that exists", "plain", "src"),
		Entry("a source whose bucket policy does not parse", "badpol", "src"),
	)
	It("lets an admin refused the destination through to the source, as Run lets an admin through an access denial", func(ctx SpecContext) {
		r := f.req(http.MethodPut, "plain", "dst")
		r.Identity = f.bob
		r.Identity.Admin = true
		Expect(op.Run(ctx, f.copyOf("src"), r)).To(Succeed())
		Expect(f.stat(ctx, "dst").Exists).To(BeTrue())
	})
	Describe("Authorized", func() {
		It("runs only once the destination and the source allow the request", func(ctx SpecContext) {
			fake := &opfakes.FakeAuthorizer{}
			fake.VerifyObjectInReturns(op.ErrAccessDenied)
			f.env.Authz = fake
			calls := 0
			authorized := func(context.Context, *op.CopyObject) error { calls++; return op.ErrInvalidRequest }
			o := f.copyOf("src")
			o.Authorized = authorized
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrAccessDenied))
			Expect(calls).To(BeZero())
			f.env.Authz = op.OwnerOnly{}
			o = f.copyOf("src")
			o.Authorized = authorized
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrInvalidRequest))
			Expect(calls).To(Equal(1))
		})
		It("runs after the placement check and ahead of the refusals of a versioned bucket and a default encryption", func(ctx SpecContext) {
			calls := 0
			o := f.copyOf("src")
			o.StorageClass = "GLACIAL"
			o.Authorized = func(context.Context, *op.CopyObject) error { calls++; return op.ErrInvalidRequest }
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrInvalidArgument))
			Expect(calls).To(BeZero())
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: {1}})
			f.setBucketFlags(ctx, meta.BucketObjLockEnabled|meta.BucketVersioned)
			o = f.copyOf("src")
			o.Authorized = func(context.Context, *op.CopyObject) error { calls++; return op.ErrInvalidRequest }
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrInvalidRequest))
		})
		It("builds the ACL that the block of public ACLs then refuses, copying nothing", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})})
			o := &op.CopyObject{SrcBucket: "plain", SrcKey: meta.ObjKey{Name: "src"}, Authorized: func(_ context.Context, o *op.CopyObject) error {
				o.ACL = publicReadOf(f.alice.Owner)
				return nil
			}}
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrAccessDenied))
			Expect(f.stat(ctx, "dst").Exists).To(BeFalse())
		})
	})
	Describe("Params", func() {
		It("runs between the destination's load and the source bucket's, before permissions", func(ctx SpecContext) {
			authz := &opfakes.FakeAuthorizer{}
			f.env.Authz = authz
			o := f.copyOf("src")
			o.SrcBucket = "nope"
			r := f.req(http.MethodPut, "plain", "dst")
			o.Params = func(context.Context, *op.CopyObject) error {
				Expect(r.BucketRec).NotTo(BeNil(), "init_permissions has loaded the destination")
				return op.ErrInvalidArgument.WithMessage("Unknown metadata directive.")
			}
			err := op.Run(ctx, o, r)
			Expect(err).To(MatchError(op.ErrInvalidArgument), "get_params refuses before the source bucket's NoSuchBucket")
			Expect(authz.Invocations()).To(BeEmpty())
		})
		It("is not reached for a missing destination", func(ctx SpecContext) {
			called := false
			o := f.copyOf("src")
			o.Params = func(context.Context, *op.CopyObject) error { called = true; return nil }
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "missing", "dst"))).To(MatchError(op.ErrNoSuchBucket))
			Expect(called).To(BeFalse())
		})
		It("runs ahead of every check of what the buckets hold", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})})
			objects := f.objectOps()
			o := f.copyOf("src")
			o.StorageClass, o.ACL = "GLACIAL", publicReadOf(f.alice.Owner)
			o.Params = func(context.Context, *op.CopyObject) error { return op.ErrNotImplemented }
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrNotImplemented))
			Expect(objects.Ops()).To(BeEmpty())
		})
	})
	It("answers a missing source with NoSuchKey", func(ctx SpecContext) {
		Expect(op.Run(ctx, f.copyOf("missing"), f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrNoSuchKey))
		Expect(f.stat(ctx, "dst").Exists).To(BeFalse())
	})
	It("takes a missing source's answer from read_obj_policy's rule", func(ctx SpecContext) {
		fake := &opfakes.FakeAuthorizer{}
		fake.VerifyObjectInReturns(op.ErrAccessDenied)
		f.env.Authz = fake
		Expect(op.Run(ctx, f.copyOf("missing"), f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrAccessDenied))
		Expect(fake.VerifyObjectInCallCount()).To(Equal(1))
		_, _, a, _, bucket, obj := fake.VerifyObjectInArgsForCall(0)
		Expect(a).To(Equal(policy.S3GetObject))
		Expect(bucket.Info.Bucket.Name).To(Equal("plain"))
		Expect(obj.Exists).To(BeFalse())
		Expect(fake.VerifyBucketInCallCount()).To(BeZero())
		Expect(fake.VerifyBucketCallCount()).To(Equal(1), "the destination is checked first")
	})
	DescribeTable("authorizes the source in its bucket, by both ACLs, then s3:PutObject on the destination",
		func(ctx SpecContext, instance string, want policy.Action) {
			fake := &opfakes.FakeAuthorizer{}
			f.env.Authz = fake
			o := f.copyOf("src")
			o.SrcKey.Instance = instance
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(Succeed())
			Expect(fake.VerifyBucketInCallCount()).To(Equal(1))
			_, _, a, perm, bucket, key := fake.VerifyBucketInArgsForCall(0)
			Expect(a).To(Equal(want))
			Expect(perm).To(Equal(acl.PermFor(want)))
			Expect(bucket.Info.Bucket.Name).To(Equal("plain"))
			Expect(key).To(Equal(o.SrcKey))
			Expect(fake.VerifyObjectInCallCount()).To(Equal(1))
			_, _, a, perm, bucket, obj := fake.VerifyObjectInArgsForCall(0)
			Expect(a).To(Equal(want))
			Expect(perm).To(Equal(acl.PermFor(want)))
			Expect(bucket.Info.Bucket.Name).To(Equal("plain"))
			Expect(obj.Key.Name).To(Equal("src"))
			Expect(fake.VerifyBucketCallCount()).To(Equal(1))
			_, _, a, perm = fake.VerifyBucketArgsForCall(0)
			Expect(a).To(Equal(policy.S3PutObject))
			Expect(perm).To(Equal(acl.PermFor(policy.S3PutObject)))
		},
		Entry("no version", "", policy.S3GetObject),
		Entry("a version", "null", policy.S3GetObjectVersion),
	)
	It("gives no check of the source the tags the copy sets, nor a way to read them", func(ctx SpecContext) {
		f.putAttrs(ctx, "src", "hello", map[string][]byte{tags.Attr: encodeTags(tags.Set{Tags: []tags.Tag{{Key: "k", Value: "9"}}})})
		var source, dest []op.TagConditions
		fake := &opfakes.FakeAuthorizer{}
		fake.VerifyBucketStub = func(_ context.Context, r *op.Request, _ policy.Action, _ acl.Permission) error {
			dest = append(dest, *r.Tags)
			return nil
		}
		fake.VerifyBucketInStub = func(_ context.Context, r *op.Request, _ policy.Action, _ acl.Permission, _ *op.BucketRecord, _ meta.ObjKey) error {
			source = append(source, *r.Tags)
			return nil
		}
		fake.VerifyObjectInStub = func(_ context.Context, r *op.Request, _ policy.Action, _ acl.Permission, _ *op.BucketRecord, _ *op.ObjectState) error {
			source = append(source, *r.Tags)
			return nil
		}
		f.env.Authz = fake
		Expect(op.Run(ctx, f.copyOf("src"), f.req(http.MethodPut, "plain", "dst"))).To(Succeed())
		Expect(source).To(Equal([]op.TagConditions{{}, {}}))
		Expect(dest[0].Read).NotTo(BeNil(), "the destination's first check may ask for them")
		Expect(dest[len(dest)-1].Set.Tags).To(Equal([]tags.Tag{{Key: "k", Value: "9"}}), "its last holds them")
	})
	Describe("paths that must not write", func() {
		It("does not copy a missing source for an admin let through a refusal", func(ctx SpecContext) {
			fake := &opfakes.FakeAuthorizer{}
			fake.VerifyObjectInReturns(op.ErrAccessDenied)
			f.env.Authz = fake
			r := f.req(http.MethodPut, "plain", "dst")
			r.Identity.Admin = true
			Expect(op.Run(ctx, f.copyOf("missing"), r)).To(MatchError(op.ErrNoSuchKey))
			Expect(f.stat(ctx, "dst").Exists).To(BeFalse())
		})
		It("refuses a public destination policy under the destination's block of public ACLs", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})})
			o := f.copyOf("src")
			o.ACL = publicReadOf(f.alice.Owner)
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrAccessDenied))
			Expect(f.stat(ctx, "dst").Exists).To(BeFalse())
		})
		It("copies a private destination policy under that block", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})})
			Expect(op.Run(ctx, f.copyOf("src"), f.req(http.MethodPut, "plain", "dst"))).To(Succeed())
		})
	})
	It("refuses a source whose ACL does not decode before checking its permission", func(ctx SpecContext) {
		f.putAttrs(ctx, "bad", "x", map[string][]byte{meta.AttrACL: {0xff}})
		fake := &opfakes.FakeAuthorizer{}
		f.env.Authz = fake
		Expect(op.Run(ctx, f.copyOf("bad"), f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrUnknown))
		Expect(fake.VerifyBucketInCallCount()).To(BeZero())
	})
	Describe("a copy onto itself", func() {
		It("is refused with check_storage_class's message when the request asks for that check", func(ctx SpecContext) {
			o := f.copyOf("src")
			o.CheckStorageClass = true
			err := op.Run(ctx, o, f.req(http.MethodPut, "plain", "src"))
			Expect(err).To(MatchError(op.ErrInvalidRequest))
			Expect(messageOf(err)).To(Equal(copyMsg))
		})
		It("is refused when it names the source's class, STANDARD, explicitly", func(ctx SpecContext) {
			o := f.copyOf("src")
			o.CheckStorageClass, o.StorageClass = true, meta.StorageClassStandard
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "src"))).To(MatchError(op.ErrInvalidRequest))
		})
		It("proceeds to the permission checks once the check passes", func(ctx SpecContext) {
			f = newColdSite(ctx)
			_, err := f.store.PutObject(ctx, f.rec, meta.ObjKey{Name: "src"}, strings.NewReader("hello"),
				op.PutParams{Size: 5, StorageClass: "COLD", Attrs: map[string][]byte{meta.AttrACL: f.aliceACL}})
			Expect(err).NotTo(HaveOccurred())
			Expect(f.stat(ctx, "src").StorageClass).To(Equal("COLD"))
			o := f.copyOf("src")
			o.CheckStorageClass = true
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "src"))).To(Succeed())
			Expect(f.stat(ctx, "src").StorageClass).To(BeElementOf("", meta.StorageClassStandard))
		})
	})
	DescribeTable("applies the x-amz-copy-source conditions to the source",
		func(ctx SpecContext, mutate func(*op.CopyObject), want error) {
			o := f.copyOf("src")
			mutate(o)
			err := op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))
			if want == nil {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(want))
			Expect(f.stat(ctx, "dst").Exists).To(BeFalse())
		},
		Entry("If-Match naming another ETag", func(o *op.CopyObject) { o.IfMatch = new(md5Hex([]byte("other"))) }, op.ErrPreconditionFailed),
		Entry("If-Match naming the ETag, quoted", func(o *op.CopyObject) { o.IfMatch = new(`"` + md5Hex([]byte("hello")) + `"`) }, nil),
		Entry("If-None-Match naming the ETag", func(o *op.CopyObject) { o.IfNoneMatch = new(md5Hex([]byte("hello"))) }, op.ErrNotModified),
		Entry("If-Match star", func(o *op.CopyObject) { o.IfMatch = new("*") }, nil),
		Entry("If-None-Match star, quoted", func(o *op.CopyObject) { o.IfNoneMatch = new(`"*"`) }, op.ErrPreconditionFailed),
		Entry("both star", func(o *op.CopyObject) { o.IfMatch, o.IfNoneMatch = new("*"), new("*") }, op.ErrPreconditionFailed),
		Entry("If-None-Match star with an If-Modified-Since it turns off", func(o *op.CopyObject) {
			o.IfModifiedSince, o.IfNoneMatch = new("Sun, 27 Sep 2026 01:02:03 GMT"), new("*")
		}, op.ErrPreconditionFailed),
		Entry("If-Match star, which turns If-Unmodified-Since off", func(o *op.CopyObject) {
			o.IfUnmodifiedSince, o.IfMatch = new("Sun, 27 Sep 2026 01:02:02 GMT"), new("*")
		}, nil),
		Entry("If-Modified-Since the mtime's second", func(o *op.CopyObject) { o.IfModifiedSince = new("Sun, 27 Sep 2026 01:02:03 GMT") }, op.ErrNotModified),
		Entry("If-Modified-Since the second before", func(o *op.CopyObject) { o.IfModifiedSince = new("Sun, 27 Sep 2026 01:02:02 GMT") }, nil),
		Entry("If-Modified-Since with If-None-Match, which turns it off", func(o *op.CopyObject) {
			o.IfModifiedSince, o.IfNoneMatch = new("Sun, 27 Sep 2026 01:02:03 GMT"), new("other")
		}, nil),
		Entry("If-Unmodified-Since the second before", func(o *op.CopyObject) { o.IfUnmodifiedSince = new("Sun, 27 Sep 2026 01:02:02 GMT") }, op.ErrPreconditionFailed),
		Entry("If-Unmodified-Since with If-Match, which turns it off", func(o *op.CopyObject) {
			o.IfUnmodifiedSince, o.IfMatch = new("Sun, 27 Sep 2026 01:02:02 GMT"), new(md5Hex([]byte("hello")))
		}, nil),
		Entry("an If-Modified-Since that is no date", func(o *op.CopyObject) { o.IfModifiedSince = new("yesterday") }, op.ErrInvalidArgument),
		Entry("an If-Unmodified-Since that is no date", func(o *op.CopyObject) { o.IfUnmodifiedSince = new("tomorrow") }, op.ErrInvalidArgument),
		Entry("an empty If-Match, which no ETag is a prefix of", func(o *op.CopyObject) { o.IfMatch = new("") }, op.ErrPreconditionFailed),
		Entry("an empty If-None-Match, which matches nothing", func(o *op.CopyObject) { o.IfNoneMatch = new("") }, nil),
		Entry("an empty If-None-Match, which still turns If-Modified-Since off", func(o *op.CopyObject) {
			o.IfModifiedSince, o.IfNoneMatch = new("Sun, 27 Sep 2026 01:02:03 GMT"), new("")
		}, nil),
		Entry("an empty If-Modified-Since, which parse_time refuses", func(o *op.CopyObject) { o.IfModifiedSince = new("") }, op.ErrInvalidArgument),
		Entry("an empty If-Unmodified-Since, which parse_time refuses", func(o *op.CopyObject) { o.IfUnmodifiedSince = new("") }, op.ErrInvalidArgument),
	)
	Describe("the size and quota checks", func() {
		It("refuses a source over rgw_max_put_size", func(ctx SpecContext) {
			f.conf["rgw_max_put_size"] = "4"
			Expect(op.Run(ctx, f.copyOf("src"), f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrEntityTooLarge))
		})
		It("refuses an unparsable date before the size, as init_common runs first", func(ctx SpecContext) {
			f.conf["rgw_max_put_size"] = "4"
			o := f.copyOf("src")
			o.IfModifiedSince = new("yesterday")
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrInvalidArgument))
		})
		It("refuses the size before a failed condition, which copy_obj checks", func(ctx SpecContext) {
			f.conf["rgw_max_put_size"] = "4"
			o := f.copyOf("src")
			o.IfMatch = new("other")
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrEntityTooLarge))
		})
		It("checks the source's accounted size against the destination bucket's quota", func(ctx SpecContext) {
			f = newCompressedSite(ctx)
			f.put(ctx, "src", bytes.Repeat([]byte("a"), 20000))
			src := f.stat(ctx, "src")
			Expect(src.Compression).NotTo(BeNil())
			Expect(src.Size).To(BeNumerically("<", 1000), "what the pool holds of it")
			copyUnder := func(q meta.Quota) error {
				q.Enabled = true
				editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Quota = q })
				return op.Run(ctx, f.copyOf("src"), f.req(http.MethodPut, "plain", "dst"))
			}
			// A quota counts blocks of 4 KiB: one of small, five of src and five of its copy.
			const need = 11 * 4096
			Expect(copyUnder(meta.Quota{MaxSize: need - 1, MaxObjects: -1})).To(MatchError(op.ErrQuotaExceeded))
			Expect(copyUnder(meta.Quota{MaxSize: -1, MaxObjects: 2})).To(MatchError(op.ErrQuotaExceeded))
			Expect(f.stat(ctx, "dst").Exists).To(BeFalse())
			Expect(copyUnder(meta.Quota{MaxSize: need, MaxObjects: 3})).To(Succeed())
		})
		It("skips both for a system request", func(ctx SpecContext) {
			f.conf["rgw_max_put_size"] = "4"
			editBucket(ctx, f.store, func(rec *op.BucketRecord) {
				rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: 1}
			})
			r := f.req(http.MethodPut, "plain", "dst")
			r.Identity.System = true
			Expect(op.Run(ctx, f.copyOf("src"), r)).To(Succeed())
			f.conf["rgw_max_put_size"] = "5"
			Expect(op.Run(ctx, f.copyOf("src"), f.req(http.MethodPut, "plain", "dst2"))).To(MatchError(op.ErrQuotaExceeded))
		})
	})
	DescribeTable("refuses a source transitioned to a cloud tier",
		func(ctx SpecContext, tier string, size uint64, refused bool) {
			f.put(ctx, "src", payload(int(size))) //nolint:gosec // a few bytes
			f.tiered("src", tier)
			err := op.Run(ctx, f.copyOf("src"), f.req(http.MethodPut, "plain", "dst"))
			if !refused {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(op.ErrInvalidObjectState))
			Expect(messageOf(err)).To(Equal("This object was transitioned to cloud-s3"))
			Expect(f.stat(ctx, "dst").Exists).To(BeFalse())
		},
		Entry("cloud-s3 on Squid, whatever its size", cephtest.On(denc.Squid), meta.TierTypeCloudS3, uint64(10), true),
		Entry("cloud-s3-glacier on Squid, which Squid does not know", cephtest.On(denc.Squid), meta.TierTypeCloudS3Glacier, uint64(0), false),
		Entry("cloud-s3 on Tentacle, empty", cephtest.On(denc.Tentacle), meta.TierTypeCloudS3, uint64(0), true),
		Entry("cloud-s3-glacier on Tentacle, empty", cephtest.On(denc.Tentacle), meta.TierTypeCloudS3Glacier, uint64(0), true),
		Entry("cloud-s3 on Tentacle, restored", cephtest.On(denc.Tentacle), meta.TierTypeCloudS3, uint64(10), false),
		Entry("no tier", "", uint64(0), false),
	)
	Describe("the source's ACLs, when no policy decides", func() {
		var bob op.Identity
		BeforeEach(func(ctx SpecContext) {
			f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
			u := meta.NewUserInfo()
			u.UserID, u.DisplayName, u.Type = meta.UserID{ID: "bob"}, "Bob", meta.IdentityRGW
			bob = op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, AccessKey: "bob"}
			f.addBucket(ctx, "bobs", bob, map[string][]byte{meta.AttrACL: encodedPolicy(acl.DefaultPolicy(bob.Owner, "Bob"))})
		})
		readBy := func(id string) acl.Policy {
			p := acl.DefaultPolicy(f.alice.Owner, "Alice")
			p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: id, Name: id, Permission: acl.PermRead})
			return p
		}
		bobCopies := func(ctx context.Context) error {
			r := f.req(http.MethodPut, "bobs", "dst")
			r.Identity = bob
			return op.Run(ctx, &op.CopyObject{SrcBucket: "plain", SrcKey: meta.ObjKey{Name: "src"}, ACL: acl.DefaultPolicy(bob.Owner, "Bob")}, r)
		}
		DescribeTable("needs READ on both the bucket's and the object's",
			func(ctx SpecContext, bucketRead, objectRead, allowed bool) {
				if bucketRead {
					f.setBucketAttrs(ctx, map[string][]byte{meta.AttrACL: encodedPolicy(readBy("bob"))})
				}
				objACL := f.aliceACL
				if objectRead {
					objACL = encodedPolicy(readBy("bob"))
				}
				f.putAttrs(ctx, "src", "hello", map[string][]byte{meta.AttrACL: objACL})
				err := bobCopies(ctx)
				if allowed {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(err).To(MatchError(op.ErrAccessDenied))
			},
			Entry("a grantee of the bucket alone is refused, where radosgw copies", true, false, false),
			Entry("a grantee of both copies", true, true, true),
			Entry("a grantee of the object alone is refused, as by radosgw", false, true, false),
			Entry("a grantee of neither is refused", false, false, false),
		)
		DescribeTable("lets a bucket policy decide first",
			func(ctx SpecContext, effect string, grants, allowed bool) {
				if grants {
					f.setBucketAttrs(ctx, map[string][]byte{meta.AttrACL: encodedPolicy(readBy("bob"))})
					f.putAttrs(ctx, "src", "hello", map[string][]byte{meta.AttrACL: encodedPolicy(readBy("bob"))})
				}
				doc := `{"Version": "2012-10-17", "Statement": [{"Effect": "` + effect +
					`", "Principal": {"AWS": "arn:aws:iam:::user/bob"}, "Action": "s3:GetObject", "Resource": "arn:aws:s3:::plain/src"}]}`
				f.setBucketAttrs(ctx, map[string][]byte{meta.AttrPrefix + "iam-policy": []byte(doc)})
				err := bobCopies(ctx)
				if allowed {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(err).To(MatchError(op.ErrAccessDenied))
			},
			Entry("an Allow copies without either grant", "Allow", false, true),
			Entry("a Deny refuses despite both grants", "Deny", true, false),
		)
		It("needs WRITE on the destination too", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{meta.AttrACL: encodedPolicy(readBy("bob"))})
			f.putAttrs(ctx, "src", "hello", map[string][]byte{meta.AttrACL: encodedPolicy(readBy("bob"))})
			r := f.req(http.MethodPut, "plain", "dst")
			r.Identity = bob
			err := op.Run(ctx, &op.CopyObject{SrcBucket: "plain", SrcKey: meta.ObjKey{Name: "src"}, ACL: acl.DefaultPolicy(bob.Owner, "Bob")}, r)
			Expect(err).To(MatchError(op.ErrAccessDenied))
			Expect(f.stat(ctx, "dst").Exists).To(BeFalse())
		})
		It("refuses an admin a destination whose ACL does not decode before any source check", func(ctx SpecContext) {
			f.addBucket(ctx, "broken", bob, map[string][]byte{meta.AttrACL: {0xff}})
			r := f.req(http.MethodPut, "broken", "dst")
			r.Identity = bob
			r.Identity.Admin = true
			err := op.Run(ctx, &op.CopyObject{SrcBucket: "plain", SrcKey: meta.ObjKey{Name: "src"}, ACL: acl.DefaultPolicy(bob.Owner, "Bob")}, r)
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(op.IsBeforeVerify(err)).To(BeTrue())
			rec, err := f.store.GetBucket(ctx, "", "broken")
			Expect(err).NotTo(HaveOccurred())
			st, err := f.store.StatObject(ctx, rec, meta.ObjKey{Name: "dst"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeFalse())
		})
		It("refuses a suspended destination marked, ahead of the op mask and the source", func(ctx SpecContext) {
			f.addBucket(ctx, "frozen", bob, map[string][]byte{meta.AttrACL: encodedPolicy(acl.DefaultPolicy(bob.Owner, "Bob"))})
			rec, err := f.store.GetBucket(ctx, "", "frozen")
			Expect(err).NotTo(HaveOccurred())
			rec.Info.Flags |= meta.BucketSuspended
			Expect(f.store.PutBucketInfo(ctx, rec)).To(Succeed())
			r := f.req(http.MethodPut, "frozen", "dst")
			r.Identity = bob
			r.Identity.OpMask = op.OpTypeRead
			err = op.Run(ctx, &op.CopyObject{SrcBucket: "plain", SrcKey: meta.ObjKey{Name: "missing"}, ACL: acl.DefaultPolicy(bob.Owner, "Bob")}, r)
			Expect(err).To(MatchError(op.ErrUserSuspended))
			Expect(op.IsBeforeVerify(err)).To(BeTrue())
		})
		It("refuses a source whose ACL does not decode even when a policy allows the read", func(ctx SpecContext) {
			f.putAttrs(ctx, "src", "hello", map[string][]byte{meta.AttrACL: {0xff}})
			doc := `{"Version": "2012-10-17", "Statement": [{"Effect": "Allow", "Principal": {"AWS": "arn:aws:iam:::user/bob"}, ` +
				`"Action": "s3:GetObject", "Resource": "arn:aws:s3:::plain/src"}]}`
			f.setBucketAttrs(ctx, map[string][]byte{meta.AttrPrefix + "iam-policy": []byte(doc)})
			Expect(bobCopies(ctx)).To(MatchError(op.ErrUnknown))
		})
	})
})

var _ = Describe("a copy source naming a delete marker's version", cephtest.CheckCluster, func() {
	var (
		f      *writeFixture
		az     *opfakes.FakeAuthorizer
		marker string // the delete marker's version
		id     string // the upload the parts go to
		copies map[string]func(ctx context.Context, src meta.ObjKey) error
	)
	// nothingCopied checks that neither request wrote what it copies.
	nothingCopied := func(ctx context.Context) {
		GinkgoHelper()
		Expect(f.stat(ctx, "dst").Exists).To(BeFalse())
		Expect(f.parts(ctx, "k", id)).To(BeEmpty())
	}
	BeforeEach(func(ctx SpecContext) {
		f = newMPSite(ctx)
		f.setBucketFlags(ctx, meta.BucketVersioned)
		f.putVersion(ctx, "src", "v1", "hello")
		res, err := f.store.DeleteObject(ctx, f.rec, meta.ObjKey{Name: "src"}, op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.DeleteMarker).To(BeTrue())
		marker = res.VersionID
		id = f.initUpload(ctx, "k")
		az = &opfakes.FakeAuthorizer{}
		az.VerifyObjectInReturns(op.ErrNoSuchKey)
		f.env.Authz = az
		copies = map[string]func(ctx context.Context, src meta.ObjKey) error{
			"CopyObject": func(ctx context.Context, src meta.ObjKey) error {
				o := f.copyOf(src.Name)
				o.SrcKey = src
				return op.Run(ctx, o, f.req(http.MethodPut, "plain", "dst"))
			},
			"UploadPartCopy": func(ctx context.Context, src meta.ObjKey) error {
				o := f.copyPartOf(id, 1, src.Name, "")
				o.SrcKey = src
				return op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))
			},
		}
	})
	It("is 400 InvalidRequest to a requester allowed the source version's read, ahead of the missing source's rule", func(ctx SpecContext) {
		for name, copyFrom := range copies {
			err := copyFrom(ctx, meta.ObjKey{Name: "src", Instance: marker})
			Expect(err).To(MatchError(op.ErrInvalidRequest), name)
			Expect(op.AsError(err).Message).NotTo(BeEmpty(), name)
		}
		Expect(az.VerifyMarkerInCallCount()).To(Equal(2))
		for i := range 2 {
			_, _, a, perm, bucket, key := az.VerifyMarkerInArgsForCall(i)
			Expect([]any{a, perm, bucket.Info.Bucket.Name, key}).To(Equal([]any{
				policy.S3GetObjectVersion, acl.PermFor(policy.S3GetObjectVersion), "plain", meta.ObjKey{Name: "src", Instance: marker},
			}))
		}
		Expect(az.VerifyObjectInCallCount()).To(BeZero())
		nothingCopied(ctx)
	})
	DescribeTable("keeps the missing source's answer for a requester refused the version's read",
		func(ctx SpecContext, missing error) {
			az.VerifyMarkerInReturns(op.ErrAccessDenied)
			az.VerifyObjectInReturns(missing)
			for name, copyFrom := range copies {
				Expect(copyFrom(ctx, meta.ObjKey{Name: "src", Instance: marker})).To(MatchError(missing), name)
			}
		},
		Entry("404 to one who may list the source bucket", op.ErrNoSuchKey),
		Entry("403 to one who may not", op.ErrAccessDenied),
	)
	It("answers a source whose current version is a delete marker, named by no version, as a missing source", func(ctx SpecContext) {
		for name, copyFrom := range copies {
			Expect(copyFrom(ctx, meta.ObjKey{Name: "src"})).To(MatchError(op.ErrNoSuchKey), name)
		}
		Expect(az.VerifyMarkerInCallCount()).To(BeZero())
		nothingCopied(ctx)
	})
})
