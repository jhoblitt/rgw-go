//go:build integration

package op_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // a Content-MD5 is an MD5
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// partHead is the object that holds the head of part n of key's upload id in
// plain, as radosgw names it when the part is written once.
func (f *writeFixture) partHead(key, id string, n int) *cephstate.Object {
	GinkgoHelper()
	p := f.headOf(meta.ObjKey{Name: key})
	oid := fmt.Sprintf("%s__multipart_%s.%s.%d", f.rec.Info.Bucket.Marker, key, id, n)
	o := f.site().Site.Object(p.pool, p.ns, oid)
	Expect(o).NotTo(BeNil(), oid)
	return o
}

// copyLender is a store of uploads that notes in lent, as lender does for
// CopyObject, how many heads had been given back when a part's copy ended.
type copyLender struct {
	op.MultipartStore
	lent *lender
}

func (l copyLender) CopyPart(ctx context.Context, up *op.Upload, n int, src *op.ObjectState, rng op.ByteRange) (*op.PartResult, error) {
	l.lent.copies.Add(1)
	defer func() { l.lent.releasedAtCopy.Store(l.lent.released.Load()) }()
	return l.MultipartStore.CopyPart(ctx, up, n, src, rng)
}

// partParams is a store of uploads that notes the request id and the
// Content-MD5 each part comes with, which the driver leaves out of the part's
// head, as radosgw does.
type partParams struct {
	op.MultipartStore
	tags []string
	md5s [][]byte
}

func (s *partParams) PutPart(ctx context.Context, up *op.Upload, n int, body io.Reader, p op.PutParams) (*op.PartResult, error) {
	s.tags, s.md5s = append(s.tags, p.Tag), append(s.md5s, p.ContentMD5)
	return s.MultipartStore.PutPart(ctx, up, n, body, p)
}

// verdictAfter delivers data whole, with no error, and fails the Read after
// it with err, as a single-chunk payload's verifier gives its verdict only
// once the body has ended.
type verdictAfter struct {
	data []byte
	err  error
}

func (v *verdictAfter) Read(p []byte) (int, error) {
	if len(v.data) == 0 {
		return 0, v.err
	}
	n := copy(p, v.data)
	v.data = v.data[n:]
	return n, nil
}

var _ = Describe("UploadPart", cephtest.CheckCluster, func() {
	var (
		f  *writeFixture
		id string
	)
	BeforeEach(func(ctx SpecContext) {
		f = newMPSite(ctx)
		id = f.initUpload(ctx, "k")
	})

	It("stores the body as the part and reports its ETag", func(ctx SpecContext) {
		o := f.partOf(id, 3, "hello")
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
		Expect(o.ETag).To(Equal(md5Hex([]byte("hello"))))
		Expect(o.Mtime).To(Equal(smallMtime()))
		Expect(f.parts(ctx, "k", id)).To(ConsistOf(HaveField("Number", 3)))
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("passes the request's attrs with the ACL, the length, the Content-MD5 and the request id to the store", func(ctx SpecContext) {
		o := f.partOf(id, 2, "hello")
		o.Attrs = map[string][]byte{meta.AttrContentType: []byte("text/plain\x00")}
		sum := md5.Sum([]byte("hello")) //nolint:gosec // a Content-MD5 is an MD5
		o.ContentMD5 = sum[:]
		parts := &partParams{MultipartStore: f.store}
		f.env.Multipart = parts
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
		Expect(f.parts(ctx, "k", id)).To(ConsistOf(And(
			HaveField("Number", 2), HaveField("Size", uint64(5)), HaveField("ETag", md5Hex([]byte("hello"))))))
		Expect(f.partHead("k", id, 2).Xattrs).To(And(
			HaveKeyWithValue(meta.AttrContentType, []byte("text/plain\x00")), HaveKeyWithValue(meta.AttrACL, f.aliceACL)))
		Expect(parts.tags).To(Equal([]string{writeReqID}))
		Expect(parts.md5s).To(Equal([][]byte{sum[:]}))
		Expect(o.Attrs).To(HaveLen(1), "the request's attrs stay as the handler gave them")
	})
	It("reports BadDigest for a body whose MD5 is not the Content-MD5, storing nothing", func(ctx SpecContext) {
		sum := md5.Sum([]byte("other")) //nolint:gosec // a Content-MD5 is an MD5
		o := f.partOf(id, 1, "hello")
		o.ContentMD5 = sum[:]
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrBadDigest))
		Expect(f.parts(ctx, "k", id)).To(BeEmpty())
	})
	Describe("the body's verification verdict", func() {
		It("is surfaced from a body that fails as it ends, and stores nothing", func(ctx SpecContext) {
			o := f.partOf(id, 1, "")
			o.Body, o.Size = io.MultiReader(strings.NewReader("hel"), errReader{op.ErrContentSHA256Mismatch}), 3
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrContentSHA256Mismatch))
			Expect(f.parts(ctx, "k", id)).To(BeEmpty())
		})
		It("is surfaced by the Read after the Content-Length bytes, for a single chunk, and stores nothing", func(ctx SpecContext) {
			o := f.partOf(id, 1, "")
			o.Body, o.Size = &verdictAfter{data: []byte("hello"), err: op.ErrContentSHA256Mismatch}, 5
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrContentSHA256Mismatch))
			Expect(f.parts(ctx, "k", id)).To(BeEmpty())
		})
		It("is surfaced for a body of unknown length", func(ctx SpecContext) {
			o := f.partOf(id, 1, "")
			o.Body, o.Size = &verdictAfter{data: []byte("hello"), err: op.ErrContentSHA256Mismatch}, -1
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrContentSHA256Mismatch))
			Expect(f.parts(ctx, "k", id)).To(BeEmpty())
		})
	})
	It("answers NoSuchUpload for an upload that does not exist, the body unread", func(ctx SpecContext) {
		o := f.partOf("2~nope", 1, "")
		o.Body, o.Size = failingReader{}, 1
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrNoSuchUpload))
	})
	It("refuses a key-less request as InvalidArgument, the body unread", func(ctx SpecContext) {
		o := f.partOf(id, 1, "")
		o.Body, o.Size = failingReader{}, 1
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", ""))).To(MatchError(op.ErrInvalidArgument))
	})
	It("refuses a bucket that does not exist before checking permissions", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		f.env.Authz = authz
		o := f.partOf(id, 1, "")
		o.Body = failingReader{}
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "nope", "k"))).To(MatchError(op.ErrNoSuchBucket))
		Expect(authz.Invocations()).To(BeEmpty())
	})
	It("authorizes s3:PutObject on the bucket with its ACL permission", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		f.env.Authz = authz
		Expect(op.Run(ctx, f.partOf(id, 1, "x"), f.req(http.MethodPut, "plain", "k"))).To(Succeed())
		Expect(authz.VerifyBucketCallCount()).To(Equal(1))
		_, _, a, perm := authz.VerifyBucketArgsForCall(0)
		Expect(a).To(Equal(policy.S3PutObject))
		Expect(perm).To(Equal(acl.PermFor(policy.S3PutObject)))
		Expect(authz.VerifyBucketInCallCount()+authz.VerifyObjectInCallCount()).To(BeZero(), "no source to check")
	})
	It("writes nothing for a requester refused write permission", func(ctx SpecContext) {
		objects, uploads := f.objectOps(), f.site().Site.Record(f.at(f.uploadOf("k", id)))
		r := f.req(http.MethodPut, "plain", "k")
		r.Identity = f.bob
		o := f.partOf(id, 1, "")
		o.Body, o.Size = failingReader{}, 1
		Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied))
		Expect(objects.Ops()).To(BeEmpty())
		Expect(uploads.Ops()).To(BeEmpty())
	})
	Describe("a Content-Length over rgw_max_put_size", func() {
		BeforeEach(func() { f.conf["rgw_max_put_size"] = "10" })

		It("is EntityTooLarge once permitted, before the body is read", func(ctx SpecContext) {
			authz := &opfakes.FakeAuthorizer{}
			f.env.Authz = authz
			o := f.partOf(id, 1, "")
			o.Body, o.Size = failingReader{}, 11
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrEntityTooLarge))
			Expect(authz.VerifyBucketCallCount()).To(Equal(1), "verify_params runs after verify_permission")
			Expect(f.parts(ctx, "k", id)).To(BeEmpty())
		})
		It("is EntityTooLarge for a copy whose request declares it, as verify_params reads only the length", func(ctx SpecContext) {
			f.put(ctx, "src", []byte("hello"))
			o := f.copyPartOf(id, 1, "src", "")
			o.Size = 11
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrEntityTooLarge))
		})
		It("passes a length at the limit", func(ctx SpecContext) {
			Expect(op.Run(ctx, f.partOf(id, 1, "0123456789"), f.req(http.MethodPut, "plain", "k"))).To(Succeed())
		})
	})
	Describe("the quota", func() {
		// under has plain's quota be q. plain holds small, 1024 bytes, and the
		// upload, which counts as an object without a size.
		under := func(ctx context.Context, q meta.Quota) {
			GinkgoHelper()
			q.Enabled = true
			editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Quota = q })
		}
		// announce sends a part of size whose body fails when it is read.
		announce := func(ctx context.Context, size int64, system bool) error {
			o := f.partOf(id, 1, "")
			o.Body, o.Size = errReader{op.ErrRequestTimeout}, size
			r := f.req(http.MethodPut, "plain", "k")
			r.Identity.System = system
			return op.Run(ctx, o, r)
		}

		It("is checked against the announced size, one object, for the bucket's owner, before the body", func(ctx SpecContext) {
			under(ctx, meta.Quota{MaxSize: 1024 + 5, MaxObjects: 3, CheckOnRaw: true})
			Expect(announce(ctx, 6, false)).To(MatchError(op.ErrQuotaExceeded))
			Expect(announce(ctx, 5, false)).To(MatchError(op.ErrRequestTimeout), "the body is read")
			under(ctx, meta.Quota{MaxSize: -1, MaxObjects: 2})
			Expect(announce(ctx, 1, false)).To(MatchError(op.ErrQuotaExceeded))
			editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Quota.Enabled = false })
			Expect(announce(ctx, 1, false)).To(MatchError(op.ErrRequestTimeout), "the body is read")
			owner, err := f.store.GetUser(ctx, f.alice.User.UserID)
			Expect(err).NotTo(HaveOccurred())
			owner.Info.UserQuota = meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: 0}
			Expect(f.store.PutUser(ctx, owner, op.PutUserOptions{IfVersion: &owner.Version})).To(Succeed())
			Expect(announce(ctx, 1, false)).To(MatchError(op.ErrQuotaExceeded))
		})
		It("is checked for a copy against the request's own length, as radosgw's first check reads it", func(ctx SpecContext) {
			f.put(ctx, "src", []byte("12345"))
			under(ctx, meta.Quota{MaxSize: -1, MaxObjects: 1})
			checked, sent := &quotaWatch{StatsStore: f.store}, f.written()
			f.env.Stats, f.env.Authz = checked, &opfakes.FakeAuthorizer{}
			r := f.req(http.MethodPut, "plain", "k")
			r.Identity = f.bob
			Expect(op.Run(ctx, f.copyPartOf(id, 1, "src", ""), r)).To(MatchError(op.ErrQuotaExceeded))
			Expect(checked.checks).To(Equal([]quotaCheck{{bucket: "plain", owner: f.alice.Owner, bytes: 0, objs: 1}}), "the bucket's owner, not the requester")
			Expect(sent.Ops()).To(BeEmpty())
		})
		It("is not checked for a body of unknown length", func(ctx SpecContext) {
			under(ctx, meta.Quota{MaxSize: -1, MaxObjects: 1})
			Expect(announce(ctx, 1, false)).To(MatchError(op.ErrQuotaExceeded))
			Expect(announce(ctx, -1, false)).To(MatchError(op.ErrRequestTimeout), "the body is read")
			o := f.partOf(id, 1, "x")
			o.Size = -1
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrQuotaExceeded), "once its length is known")
		})
		It("is not checked for a system request", func(ctx SpecContext) {
			under(ctx, meta.Quota{MaxSize: -1, MaxObjects: 1})
			Expect(announce(ctx, 1, true)).To(MatchError(op.ErrRequestTimeout), "the body is read")
		})
	})

	Describe("with a copy source", func() {
		var src []byte
		BeforeEach(func(ctx SpecContext) {
			src = bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
			f.put(ctx, "src", src)
		})

		It("copies the range into the part", func(ctx SpecContext) {
			o := f.copyPartOf(id, 2, "src", "bytes=100-299")
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			Expect(o.ETag).To(Equal(md5Hex(src[100:300])))
			Expect(f.parts(ctx, "k", id)).To(ConsistOf(And(HaveField("Number", 2), HaveField("Size", uint64(200)))))
			Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
		})
		It("copies the whole source without a range", func(ctx SpecContext) {
			o := f.copyPartOf(id, 1, "src", "")
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			Expect(o.ETag).To(Equal(md5Hex(src)))
		})
		It("copies a range ending on the source's last byte", func(ctx SpecContext) {
			o := f.copyPartOf(id, 1, "src", "bytes=65535-65535")
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			Expect(o.ETag).To(Equal(md5Hex(src[65535:])))
		})
		DescribeTable("answers InvalidRange for a range past the source, writing nothing",
			func(ctx SpecContext, rng string) {
				Expect(op.Run(ctx, f.copyPartOf(id, 1, "src", rng), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrInvalidRange))
				Expect(f.parts(ctx, "k", id)).To(BeEmpty())
			},
			Entry("one starting at its end", "bytes=65536-70000"),
			Entry("one ending past its end, whose next piece range_to_ofs refuses", "bytes=0-65536"),
			Entry("one far past it", "bytes=0-99999999"),
		)
		It("copies nothing from an empty source, whatever the range", func(ctx SpecContext) {
			f.put(ctx, "empty", nil)
			o := f.copyPartOf(id, 1, "empty", "bytes=10-20")
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			Expect(o.ETag).To(Equal(md5Hex(nil)))
		})
		It("hands the store the source state it authorized, the range and the part's attrs", func(ctx SpecContext) {
			o := f.copyPartOf(id, 4, "src", "bytes=10-19")
			o.Attrs = map[string][]byte{meta.AttrContentType: []byte("text/plain\x00")}
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			Expect(o.ETag).To(Equal(md5Hex(src[10:20])))
			Expect(f.parts(ctx, "k", id)).To(ConsistOf(And(HaveField("Number", 4), HaveField("Size", uint64(10)))))
			Expect(f.partHead("k", id, 4).Xattrs).To(And(
				HaveKeyWithValue(meta.AttrContentType, []byte("text/plain\x00")), HaveKeyWithValue(meta.AttrACL, f.aliceACL)))
		})
		It("sizes the range by the source's uncompressed length", func(ctx SpecContext) {
			f = newCompressedSite(ctx)
			f.env.Multipart = f.store
			id = f.initUpload(ctx, "k")
			long := bytes.Repeat([]byte("0123456789"), 1000)
			f.put(ctx, "src", long)
			Expect(f.stat(ctx, "src").Size).To(BeNumerically("<", 5000), "what the pool holds of it")
			o := f.copyPartOf(id, 1, "src", "")
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			Expect(o.ETag).To(Equal(md5Hex(long)))
			o = f.copyPartOf(id, 2, "src", "bytes=5005-9999")
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			Expect(o.ETag).To(Equal(md5Hex(long[5005:])))
			Expect(op.Run(ctx, f.copyPartOf(id, 3, "src", "bytes=5005-10000"), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrInvalidRange))
		})
		Describe("the source's prefetched head", func() {
			var lent *lender
			BeforeEach(func() {
				lent = &lender{ObjectStore: f.store}
				f.env.Objects, f.env.Multipart = lent, copyLender{MultipartStore: f.store, lent: lent}
			})
			It("is held while the store copies the part, and given back, dropped, when the op is over", func(ctx SpecContext) {
				Expect(op.Run(ctx, f.copyPartOf(id, 1, "src", ""), f.req(http.MethodPut, "plain", "k"))).To(Succeed())
				Expect(lent.lent()).To(Equal(1))
				Expect(lent.copies.Load()).To(BeEquivalentTo(1))
				Expect(lent.releasedAtCopy.Load()).To(BeZero(), "the part reads the head while it is copied, so the head was still held")
				Expect(lent.released.Load()).To(BeEquivalentTo(1))
				Expect(lent.prefetched[0].Head).To(BeNil())
			})
			It("is given back when the store's copy fails", func(ctx SpecContext) {
				f.site().Site.On(cephtap.Writes, f.at(f.uploadOf("k", id))).Refuse(cephtap.EIO)
				Expect(op.Run(ctx, f.copyPartOf(id, 1, "src", ""), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrUnknown))
				Expect(lent.lent()).To(Equal(1))
				Expect(lent.released.Load()).To(BeEquivalentTo(1))
			})
		})
		DescribeTable("refuses a range radosgw's parse refuses before checking permissions",
			func(ctx SpecContext, rng string, want error) {
				authz := &opfakes.FakeAuthorizer{}
				f.env.Authz = authz
				o := f.copyPartOf(id, 1, "src", "")
				o.Range = new(rng)
				Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(want))
				Expect(authz.Invocations()).To(BeEmpty())
			},
			Entry("a malformed one", "5-10", op.ErrInvalidArgument),
			Entry("a header present and empty, whose value has no bytes= at its start", "", op.ErrInvalidArgument),
			Entry("a reversed one", "bytes=10-5", op.ErrInvalidRange),
			Entry("one past 2^63, which radosgw's comparison passes", "bytes=9223372036854775808-18446744073709551615", op.ErrInvalidRange),
		)
		It("refuses a source bucket that does not exist once the destination allows the request", func(ctx SpecContext) {
			o := f.copyPartOf(id, 1, "src", "")
			o.SrcBucket = "nope"
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrNoSuchBucket))
		})
		DescribeTable("authorizes the source in its bucket, by both ACLs, then s3:PutObject on the destination",
			func(ctx SpecContext, instance string, want policy.Action) {
				fake := &opfakes.FakeAuthorizer{}
				f.env.Authz = fake
				f.putVersion(ctx, "src", "v1", "one")
				o := f.copyPartOf(id, 1, "src", "")
				o.SrcKey.Instance = instance
				Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
				Expect(fake.VerifyBucketInCallCount()).To(Equal(1))
				_, _, a, perm, bucket, key := fake.VerifyBucketInArgsForCall(0)
				Expect([]any{a, perm, bucket.Info.Bucket.Name, key}).To(Equal([]any{want, acl.PermFor(want), "plain", o.SrcKey}))
				Expect(fake.VerifyObjectInCallCount()).To(Equal(1))
				_, _, a, perm, bucket, obj := fake.VerifyObjectInArgsForCall(0)
				Expect([]any{a, perm, bucket.Info.Bucket.Name, obj.Key.Name}).To(Equal([]any{want, acl.PermFor(want), "plain", "src"}))
				Expect(fake.VerifyBucketCallCount()).To(Equal(1))
				_, _, a, perm = fake.VerifyBucketArgsForCall(0)
				Expect([]any{a, perm}).To(Equal([]any{policy.S3PutObject, acl.PermFor(policy.S3PutObject)}))
			},
			Entry("no version", "", policy.S3GetObject),
			Entry("the null version", "null", policy.S3GetObjectVersion),
			Entry("a version", "v1", policy.S3GetObjectVersion),
		)
		DescribeTable("copies the version the source names, on any bucket",
			func(ctx SpecContext, flags uint32) {
				if flags != 0 {
					f.setBucketFlags(ctx, flags)
				}
				f.putVersion(ctx, "src", "v1", "one")
				o := f.copyPartOf(id, 1, "src", "")
				o.SrcKey.Instance = "v1"
				Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
				Expect(o.ETag).To(Equal(md5Hex([]byte("one"))), "v1's bytes, not the plain src's")
				Expect(f.parts(ctx, "k", id)).To(ConsistOf(And(HaveField("Number", 1), HaveField("Size", uint64(3)))))
			},
			Entry("an enabled bucket", uint32(meta.BucketVersioned)),
			Entry("a bucket with object lock", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled)),
			Entry("a bucket never versioned", uint32(0)),
		)
		DescribeTable("copies nothing when a source check refuses",
			func(ctx SpecContext, refuse func(*opfakes.FakeAuthorizer)) {
				fake := &opfakes.FakeAuthorizer{}
				refuse(fake)
				f.env.Authz = fake
				Expect(op.Run(ctx, f.copyPartOf(id, 1, "src", ""), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrAccessDenied))
				Expect(f.parts(ctx, "k", id)).To(BeEmpty())
			},
			Entry("the source bucket's", func(a *opfakes.FakeAuthorizer) { a.VerifyBucketInReturns(op.ErrAccessDenied) }),
			Entry("the source object's", func(a *opfakes.FakeAuthorizer) { a.VerifyObjectInReturns(op.ErrAccessDenied) }),
			Entry("the destination's", func(a *opfakes.FakeAuthorizer) { a.VerifyBucketReturns(op.ErrAccessDenied) }),
		)
		It("answers a missing source with NoSuchKey", func(ctx SpecContext) {
			Expect(op.Run(ctx, f.copyPartOf(id, 1, "missing", ""), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrNoSuchKey))
			Expect(f.parts(ctx, "k", id)).To(BeEmpty())
		})
		It("takes a missing source's answer from read_obj_policy's rule", func(ctx SpecContext) {
			fake := &opfakes.FakeAuthorizer{}
			fake.VerifyObjectInReturns(op.ErrAccessDenied)
			f.env.Authz = fake
			Expect(op.Run(ctx, f.copyPartOf(id, 1, "missing", ""), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrAccessDenied))
			_, _, _, _, _, obj := fake.VerifyObjectInArgsForCall(0)
			Expect(obj.Exists).To(BeFalse())
			Expect(fake.VerifyBucketInCallCount()).To(BeZero())
		})
		It("refuses a missing source itself when the authorizer lets it through, reaching no store", func(ctx SpecContext) {
			f.env.Authz = &opfakes.FakeAuthorizer{}
			Expect(op.Run(ctx, f.copyPartOf(id, 1, "missing", ""), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrNoSuchKey))
			Expect(f.parts(ctx, "k", id)).To(BeEmpty())
		})
		It("does not copy a missing source for an admin let through a refusal", func(ctx SpecContext) {
			fake := &opfakes.FakeAuthorizer{}
			fake.VerifyObjectInReturns(op.ErrAccessDenied)
			f.env.Authz = fake
			r := f.req(http.MethodPut, "plain", "k")
			r.Identity.Admin = true
			Expect(op.Run(ctx, f.copyPartOf(id, 1, "missing", ""), r)).To(MatchError(op.ErrNoSuchKey))
			Expect(f.parts(ctx, "k", id)).To(BeEmpty())
		})
		It("refuses a source whose ACL does not decode before checking its permission", func(ctx SpecContext) {
			f.putAttrs(ctx, "bad", "x", map[string][]byte{meta.AttrACL: {0xff}})
			fake := &opfakes.FakeAuthorizer{}
			f.env.Authz = fake
			Expect(op.Run(ctx, f.copyPartOf(id, 1, "bad", ""), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrUnknown))
			Expect(fake.VerifyBucketInCallCount()).To(BeZero())
		})
		It("answers NoSuchUpload for an upload that does not exist ahead of the source's state", func(ctx SpecContext) {
			Expect(op.Run(ctx, f.copyPartOf("2~nope", 1, "src", "bytes=99999-99999"), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrNoSuchUpload))
		})
		DescribeTable("refuses a source transitioned to a cloud tier, with a range or not",
			func(ctx SpecContext, tier, body, rng string, refused bool) {
				f.put(ctx, "src", []byte(body))
				f.tiered("src", tier)
				err := op.Run(ctx, f.copyPartOf(id, 1, "src", rng), f.req(http.MethodPut, "plain", "k"))
				if !refused {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(err).To(MatchError(op.ErrInvalidObjectState))
				Expect(messageOf(err)).To(Equal("This object was transitioned to cloud-s3"))
				Expect(f.parts(ctx, "k", id)).To(BeEmpty())
			},
			Entry("cloud-s3", meta.TierTypeCloudS3, "", "", true),
			Entry("cloud-s3 with a range, which radosgw does not check", meta.TierTypeCloudS3, "", "bytes=0-1", true),
			Entry("cloud-s3-glacier", meta.TierTypeCloudS3Glacier, "", "", true),
			Entry("cloud-s3-glacier with a range", meta.TierTypeCloudS3Glacier, "", "bytes=0-1", true),
			Entry("cloud-s3, restored for a time", meta.TierTypeCloudS3, "0123456789", "", false),
			Entry("cloud-s3, restored for a time, with a range", meta.TierTypeCloudS3, "0123456789", "bytes=0-1", false),
			Entry("cloud-s3-glacier, restored for a time", meta.TierTypeCloudS3Glacier, "0123456789", "", false),
			Entry("no tier", "", "0123456789", "", false),
		)
		DescribeTable("checks the x-amz-copy-source-if-* conditions against the state it copies, which radosgw ignores",
			func(ctx SpecContext, set func(o *op.UploadPart), want error) {
				o := f.copyPartOf(id, 1, "src", "")
				set(o)
				err := op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
					Expect(f.parts(ctx, "k", id)).To(HaveLen(1))
					return
				}
				Expect(err).To(MatchError(want))
				Expect(f.parts(ctx, "k", id)).To(BeEmpty())
			},
			Entry("If-Match naming the source's ETag, quoted, copies", func(o *op.UploadPart) { o.IfMatch = new(`"` + md5Hex(src) + `"`) }, nil),
			Entry("If-Match naming another ETag fails", func(o *op.UploadPart) { o.IfMatch = new(md5Hex([]byte("other"))) }, op.ErrPreconditionFailed),
			Entry("an empty If-Match fails", func(o *op.UploadPart) { o.IfMatch = new("") }, op.ErrPreconditionFailed),
			Entry("If-None-Match naming the source's ETag is NotModified", func(o *op.UploadPart) { o.IfNoneMatch = new(md5Hex(src)) }, op.ErrNotModified),
			Entry("If-Match star copies", func(o *op.UploadPart) { o.IfMatch = new(`"*"`) }, nil),
			Entry("If-None-Match star fails", func(o *op.UploadPart) { o.IfNoneMatch = new("*") }, op.ErrPreconditionFailed),
			Entry("If-Match star turns If-Unmodified-Since off", func(o *op.UploadPart) {
				o.IfUnmodifiedSince, o.IfMatch = new(smallMtime().Add(-48*time.Hour).Format(http.TimeFormat)), new("*")
			}, nil),
			Entry("If-None-Match naming another ETag copies", func(o *op.UploadPart) { o.IfNoneMatch = new("other") }, nil),
			Entry("If-Modified-Since at the source's mtime is NotModified", func(o *op.UploadPart) {
				o.IfModifiedSince = new(smallMtime().Format(http.TimeFormat))
			}, op.ErrNotModified),
			Entry("If-Unmodified-Since before the source's mtime fails", func(o *op.UploadPart) {
				o.IfUnmodifiedSince = new(smallMtime().Add(-48 * time.Hour).Format(http.TimeFormat))
			}, op.ErrPreconditionFailed),
			Entry("a date radosgw does not parse is InvalidArgument", func(o *op.UploadPart) { o.IfModifiedSince = new("yesterday") }, op.ErrInvalidArgument),
		)
		It("reads the version the source names and hands the store that state", func(ctx SpecContext) {
			f.putVersion(ctx, "src", "v1", "one")
			reads := f.site().Site.Record(cephtap.Reads, f.at(f.headOf(meta.ObjKey{Name: "src", Instance: "v1"})))
			o := f.copyPartOf(id, 1, "src", "")
			o.SrcKey.Instance = "v1"
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
			Expect(reads.Ops()).To(HaveLen(1), "the store copies what the op read, and reads no head again")
			Expect(o.ETag).To(Equal(md5Hex([]byte("one"))))
			Expect(f.parts(ctx, "k", id)).To(ConsistOf(HaveField("Size", uint64(3))))
		})

		Describe("the source's ACLs, when no policy decides", func() {
			var (
				bob   op.Identity
				bobID string
			)
			BeforeEach(func(ctx SpecContext) {
				f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
				u := meta.NewUserInfo()
				u.UserID, u.DisplayName, u.Type = meta.UserID{ID: "bob"}, "Bob", meta.IdentityRGW
				bob = op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, AccessKey: "bob"}
				f.addBucket(ctx, "bobs", bob, map[string][]byte{meta.AttrACL: encodedPolicy(acl.DefaultPolicy(bob.Owner, "Bob"))})
				r := f.req(http.MethodPost, "bobs", "dst")
				r.Identity = bob
				init := &op.InitMultipart{ACL: acl.DefaultPolicy(bob.Owner, "Bob")}
				Expect(op.Run(ctx, init, r)).To(Succeed())
				bobID = init.UploadID
			})
			readBy := func(id string) acl.Policy {
				p := acl.DefaultPolicy(f.alice.Owner, "Alice")
				p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner(id), Name: id, Permission: acl.PermRead})
				return p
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
					r := f.req(http.MethodPut, "bobs", "dst")
					r.Identity = bob
					o := &op.UploadPart{UploadID: bobID, PartNumber: 1, CopySource: true, SrcBucket: "plain", SrcKey: meta.ObjKey{Name: "src"}, ACL: acl.DefaultPolicy(bob.Owner, "Bob")}
					err := op.Run(ctx, o, r)
					if allowed {
						Expect(err).NotTo(HaveOccurred())
						Expect(o.ETag).To(Equal(md5Hex([]byte("hello"))))
						return
					}
					Expect(err).To(MatchError(op.ErrAccessDenied))
				},
				Entry("a grantee of the object alone is refused, where radosgw copies", false, true, false),
				Entry("a grantee of the bucket alone is refused, as by radosgw", true, false, false),
				Entry("a grantee of both copies", true, true, true),
				Entry("a grantee of neither is refused", false, false, false),
			)
		})
	})
	Describe("the protocol's hooks and the checks of stored state", func() {
		It("refuses a storage class the zone lacks once the requester is authorized", func(ctx SpecContext) {
			o := f.partOf(id, 1, "x")
			o.StorageClass = "NOPE"
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrInvalidArgument))
			r := f.req(http.MethodPut, "plain", "k")
			r.Identity = f.bob
			o = f.partOf(id, 1, "x")
			o.StorageClass = "NOPE"
			Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied))
			o = f.partOf(id, 1, "x")
			o.StorageClass = meta.StorageClassStandard
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(Succeed())
		})
		It("refuses a storage class the zone lacks ahead of a bucket's default encryption, as init_permissions comes first", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: {1}})
			o := f.partOf(id, 1, "x")
			o.StorageClass = "NOPE"
			err := op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))
			Expect(err).To(MatchError(op.ErrInvalidArgument))
			Expect(messageOf(err)).To(BeEmpty())
			Expect(messageOf(op.Run(ctx, f.partOf(id, 1, "x"), f.req(http.MethodPut, "plain", "k")))).To(Equal(undecodableDefault))
		})
		It("returns SourceErr, a parse of the request, before the range and Params, and before checking permissions", func(ctx SpecContext) {
			authz := &opfakes.FakeAuthorizer{}
			f.env.Authz = authz
			o := f.partOf(id, 1, "")
			o.SourceErr, o.CopySource, o.Range = op.ErrInvalidArgument, true, new("bytes=3-1")
			o.Params = func(context.Context, *op.UploadPart) error { return op.ErrMissingContentLength }
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrInvalidArgument))
			Expect(authz.Invocations()).To(BeEmpty())
		})
		It("runs Params, which reads the request alone, before checking permissions", func(ctx SpecContext) {
			authz := &opfakes.FakeAuthorizer{}
			f.env.Authz = authz
			o := f.partOf(id, 1, "")
			o.Params = func(context.Context, *op.UploadPart) error { return op.ErrMissingContentLength }
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrMissingContentLength))
			Expect(authz.Invocations()).To(BeEmpty())
		})
		It("refuses a bucket whose default encryption does not decode once the requester is authorized, before Authorized, storing nothing", func(ctx SpecContext) {
			f.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: {1}})
			calls := 0
			o := f.partOf(id, 1, "x")
			o.Authorized = func(context.Context, *op.UploadPart) error { calls++; return nil }
			Expect(messageOf(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k")))).To(Equal(undecodableDefault))
			Expect(calls).To(BeZero())
			r := f.req(http.MethodPut, "plain", "k")
			r.Identity = f.bob
			Expect(op.Run(ctx, f.partOf(id, 1, "x"), r)).To(MatchError(op.ErrAccessDenied))
			Expect(f.parts(ctx, "k", id)).To(BeEmpty())
		})
		It("runs Authorized only for an authorized requester, before the body is read", func(ctx SpecContext) {
			calls := 0
			authorized := func(context.Context, *op.UploadPart) error { calls++; return op.ErrInvalidDigest }
			r := f.req(http.MethodPut, "plain", "k")
			r.Identity = f.bob
			o := f.partOf(id, 1, "")
			o.Body, o.Authorized = failingReader{}, authorized
			Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied))
			Expect(calls).To(BeZero())
			o = f.partOf(id, 1, "")
			o.Body, o.Authorized = failingReader{}, authorized
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrInvalidDigest))
			Expect(calls).To(Equal(1))
			Expect(f.parts(ctx, "k", id)).To(BeEmpty())
		})
		It("refuses a copy's storage class the zone lacks before reading the source, as init_permissions checks it", func(ctx SpecContext) {
			objects := f.objectOps()
			o := f.copyPartOf(id, 1, "src", "")
			o.SrcBucket, o.StorageClass = "nope", "NOPE"
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrInvalidArgument))
			Expect(objects.Ops()).To(BeEmpty())
		})
		DescribeTable("answers a requester whose op mask refuses the write an identical 403 before reading anything of the source, as verify_op_mask precedes read_obj_policy",
			func(ctx SpecContext, srcBucket, srcKey string) {
				r, loaded, objects := f.opMaskRefusesSources(ctx, "k")
				o := f.copyPartOf(id, 1, srcKey, "")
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
		DescribeTable("answers a requester the destination refuses 403 before reading anything of the source",
			func(ctx SpecContext, srcBucket, srcKey string) {
				objects := f.objectOps()
				r := f.req(http.MethodPut, "plain", "k")
				r.Identity = f.bob
				o := &op.UploadPart{UploadID: id, PartNumber: 1, CopySource: true, SrcBucket: srcBucket, SrcKey: meta.ObjKey{Name: srcKey}}
				Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied))
				Expect(objects.Ops()).To(BeEmpty())
			},
			Entry("a source bucket that does not exist", "nope", "src"),
			Entry("a source key that does not exist", "plain", "nope"),
			Entry("a source that exists", "plain", "src"),
		)
	})
})
