//go:build integration

package op_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // a Content-MD5 is an MD5
	"encoding/hex"
	"net/http"
	"net/url"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

func md5Hex(b []byte) string {
	sum := md5.Sum(b) //nolint:gosec // an S3 ETag is an MD5
	return hex.EncodeToString(sum[:])
}

var _ = Describe("GetObject", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		env   *op.Env
		alice op.Identity
		sink  *captureSink
	)
	BeforeEach(func(ctx SpecContext) {
		store = cephsite.New(ctx, cephsite.Config{Now: smallMtime})
		env = &op.Env{
			Zone: store, Users: store, Buckets: store, Objects: store, Usage: store,
			Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{},
			Conf: cephconf.NewOptions(cephconf.MapGetter{"rgw_ignore_get_invalid_range": "false", "rgw_crypt_require_ssl": "true"}),
		}
		a := store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, OpMask: op.OpTypeAll})
		alice = op.Identity{User: &a.Info, Owner: meta.UserOwner(a.Info.UserID), OpMask: op.OpTypeAll}
		rec, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "plain", Owner: alice.Owner, Placement: meta.PlacementRule{Name: "default-placement"}})
		Expect(err).NotTo(HaveOccurred())
		_, err = store.PutObject(ctx, rec, meta.ObjKey{Name: "small"}, bytes.NewReader(payload(1024)),
			op.PutParams{Size: 1024, Attrs: map[string][]byte{meta.AttrContentType: []byte("text/plain")}})
		Expect(err).NotTo(HaveOccurred())
		_, err = store.PutObject(ctx, rec, meta.ObjKey{Name: "empty"}, bytes.NewReader(nil), op.PutParams{Size: 0})
		Expect(err).NotTo(HaveOccurred())
		sink = &captureSink{}
	})
	req := func(key string) *op.Request {
		return &op.Request{Method: http.MethodGet, Bucket: "plain", Object: meta.ObjKey{Name: key}, Identity: alice, Env: env, Header: http.Header{}, Query: url.Values{}}
	}
	get := func(key string, mut func(o *op.GetObject)) (*op.GetObject, *op.Request, error) {
		sink = &captureSink{}
		o := &op.GetObject{GetData: true, Sink: sink}
		if mut != nil {
			mut(o)
		}
		r := req(key)
		return o, r, op.Run(context.Background(), o, r)
	}

	It("takes Versioned from the request's version instance and asks for that action's ACL permission", func() {
		authz := &opfakes.FakeAuthorizer{}
		env.Authz = authz
		o := &op.GetObject{GetData: true, Sink: sink}
		r := req("small")
		r.Object.Instance = "v1"
		Expect(op.Run(context.Background(), o, r)).To(MatchError(op.ErrNoSuchKey), "the key has no version v1")
		_, _, a, perm := authz.VerifyObjectArgsForCall(0)
		Expect(a).To(Equal(policy.S3GetObjectVersion))
		Expect(perm).To(Equal(acl.PermFor(policy.S3GetObjectVersion)))
		Expect(o.VersionID).To(Equal("v1"))
	})

	It("serves a whole object: 200, the full length, the body, the state, prefetch used", func() {
		rec, err := store.GetBucket(context.Background(), "", "plain")
		Expect(err).NotTo(HaveOccurred())
		reads := store.Site.Record(cephtap.Reads, store.Site.At(store.Head(rec, meta.ObjKey{Name: "small"})))
		o, r, err := get("small", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.Status).To(Equal(http.StatusOK))
		Expect(o.Partial).To(BeFalse())
		Expect(o.Offset).To(BeZero())
		Expect(o.Length).To(BeEquivalentTo(1024))
		Expect(o.ObjSize).To(BeEquivalentTo(1024))
		Expect(o.PartsCount).To(BeNil())
		Expect(o.VersionID).To(BeEmpty())
		Expect(sink.body.Bytes()).To(Equal(payload(1024)))
		Expect(sink.flushed).To(BeTrue())
		Expect(r.ObjState).To(BeIdenticalTo(o.State))
		Expect(o.CondState).To(BeIdenticalTo(o.State))
		Expect(reads.Ops()).To(HaveLen(1), "a GET without Range prefetches")
		Expect(store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("HEAD stats without a prefetch, writes the header and no body", func() {
		o, _, err := get("small", func(o *op.GetObject) { o.GetData = false })
		Expect(err).NotTo(HaveOccurred())
		Expect(o.State.Head).To(BeNil())
		Expect(sink.status).To(Equal(http.StatusOK))
		Expect(sink.body.Len()).To(BeZero())
		Expect(o.Length).To(BeEquivalentTo(1024))
	})
	It("serves an empty object with its header and nothing to read", func() {
		o, _, err := get("empty", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.Length).To(BeZero())
		Expect(sink.status).To(Equal(http.StatusOK))
		Expect(sink.headers).To(Equal(1))
		Expect(sink.body.Len()).To(BeZero())
	})
	Describe("the prefetched head", func() {
		var lent *lender
		BeforeEach(func() {
			lent = &lender{ObjectStore: store}
			env.Objects = lent
		})
		It("is held while the store reads and given back, dropped, when the GET is over", func() {
			o, _, err := get("small", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(sink.body.Bytes()).To(Equal(payload(1024)))
			Expect(lent.reads.Load()).To(BeEquivalentTo(1))
			Expect(lent.releasedAtRead.Load()).To(BeZero(), "ReadObject served the head, so it was still held")
			Expect(lent.lent()).To(Equal(1))
			Expect(lent.released.Load()).To(BeEquivalentTo(1))
			Expect(lent.forgotten.Load()).To(BeZero(), "released, so not forgotten")
			Expect(o.State.Head).To(BeNil(), "nothing reads the head once its buffer is the store's again")
		})
		It("is forgotten, not released, when the op panics, and the panic goes on", func() {
			Expect(func() {
				_, _, err := get("small", func(o *op.GetObject) { o.Sink = &panicSink{} })
				Expect(err).NotTo(HaveOccurred())
			}).To(PanicWith(sinkBug))
			Expect(lent.lent()).To(Equal(1))
			Expect([]int32{lent.released.Load(), lent.forgotten.Load()}).To(Equal([]int32{0, 1}),
				"a goroutine the op started may still read the head, so it is not reused, but it is no longer counted lent")
			Expect(lent.prefetched[0].Head).NotTo(BeNil(), "and its readers keep what they read")
		})
		DescribeTable("is given back however the GET ends",
			func(setup func(), mut func(o *op.GetObject), key string, want error) {
				setup()
				_, _, err := get(key, mut)
				Expect(err).To(MatchError(want))
				Expect(lent.lent()).To(Equal(1), "the head was prefetched")
				Expect(lent.released.Load()).To(BeEquivalentTo(1))
			},
			Entry("the object is missing", func() {}, nil, "nope", op.ErrNoSuchKey),
			Entry("the requester is refused", func() {
				authz := &opfakes.FakeAuthorizer{}
				authz.VerifyObjectReturns(op.ErrAccessDenied)
				env.Authz = authz
			}, nil, "small", op.ErrAccessDenied),
			Entry("a precondition fails", func() {}, func(o *op.GetObject) { o.IfMatch = "not-the-etag" }, "small", op.ErrPreconditionFailed),
			Entry("the client's connection fails mid-body", func() {}, func(o *op.GetObject) { o.Sink = &failingSink{} }, "small", errClientGone),
		)
		It("gives back nothing for a HEAD, which prefetches nothing", func() {
			_, _, err := get("small", func(o *op.GetObject) { o.GetData = false })
			Expect(err).NotTo(HaveOccurred())
			Expect(lent.lent()).To(BeZero())
		})
	})
	It("answers NoSuchKey for a missing key and NoSuchBucket for a missing bucket", func() {
		_, _, err := get("nope", nil)
		Expect(err).To(MatchError(op.ErrNoSuchKey))
		o := &op.GetObject{GetData: true, Sink: sink}
		r := req("small")
		r.Bucket = "nobucket"
		Expect(op.Run(context.Background(), o, r)).To(MatchError(op.ErrNoSuchBucket))
	})

	It("shows a checksum the store reads, and serves an object whose checksum attr it cannot read whole without one", func(ctx SpecContext) {
		rec, err := store.GetBucket(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		_, err = store.PutObject(ctx, rec, meta.ObjKey{Name: "ck"}, bytes.NewReader(payload(1024)),
			op.PutParams{Size: 1024, Checksum: &op.ChecksumRequest{Type: cksum.SHA1}})
		Expect(err).NotTo(HaveOccurred())
		enabled := func(o *op.GetObject) { o.ChecksumMode = "enabled" }
		o, _, err := get("ck", enabled)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.Checksum).To(HaveField("Type", cksum.SHA1), "Squid shows what it stores")
		record := o.State.Attrs[meta.AttrCksum]
		for name, attr := range map[string][]byte{
			"a byte past the record, on which radosgw's full-buffer decode aborts": append(bytes.Clone(record), 0x99),
			"a record that does not decode":                                        record[:len(record)-1],
		} {
			Expect(store.SetObjectAttrs(ctx, o.State, map[string][]byte{meta.AttrCksum: attr}, nil)).To(Succeed())
			o, _, err = get("ck", enabled)
			Expect(err).NotTo(HaveOccurred(), name)
			Expect(o.Checksum).To(BeNil(), name)
			Expect(sink.body.Bytes()).To(Equal(payload(1024)), name)
		}
	})

	Describe("Range", func() {
		It("serves a closed range as 206 without a prefetch", func() {
			o, _, err := get("small", func(o *op.GetObject) { o.Range = "bytes=10-19" })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.State.Head).To(BeNil(), "a ranged GET does not prefetch")
			Expect(o.Status).To(Equal(http.StatusPartialContent))
			Expect(o.Partial).To(BeTrue())
			Expect(o.Offset).To(BeEquivalentTo(10))
			Expect(o.Length).To(BeEquivalentTo(10))
			Expect(sink.body.Bytes()).To(Equal(payload(1024)[10:20]))
		})
		It("serves a suffix range and clamps an end past the object", func() {
			o, _, err := get("small", func(o *op.GetObject) { o.Range = "bytes=-7" })
			Expect(err).NotTo(HaveOccurred())
			Expect([]uint64{o.Offset, o.Length}).To(Equal([]uint64{1017, 7}))
			o, _, err = get("small", func(o *op.GetObject) { o.Range = "bytes=1000-5000" })
			Expect(err).NotTo(HaveOccurred())
			Expect([]uint64{o.Offset, o.Length}).To(Equal([]uint64{1000, 24}))
		})
		It("serves a Range in another unit whole with 200, still without a prefetch", func() {
			o, _, err := get("small", func(o *op.GetObject) { o.Range = "items=0-1" })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Status).To(Equal(http.StatusOK))
			Expect(o.Length).To(BeEquivalentTo(1024))
			Expect(o.State.Head).To(BeNil())
		})
		It("answers InvalidRange past the end, for an inverted range and on an empty object", func() {
			_, _, err := get("small", func(o *op.GetObject) { o.Range = "bytes=2000-3000" })
			Expect(err).To(MatchError(op.ErrInvalidRange))
			_, _, err = get("small", func(o *op.GetObject) { o.Range = "bytes=10-5" })
			Expect(err).To(MatchError(op.ErrInvalidRange))
			_, _, err = get("empty", func(o *op.GetObject) { o.Range = "bytes=0-1" })
			Expect(err).To(MatchError(op.ErrInvalidRange))
			_, _, err = get("empty", func(o *op.GetObject) { o.Range = "items=0-1" })
			Expect(err).To(MatchError(op.ErrInvalidRange), "any Range header on an empty object")
		})
		It("serves the whole object for an invalid range when rgw_ignore_get_invalid_range is set", func() {
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_ignore_get_invalid_range": "true", "rgw_crypt_require_ssl": "true"})
			o, _, err := get("small", func(o *op.GetObject) { o.Range = "bytes=10-5" })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Status).To(Equal(http.StatusOK))
			Expect(o.Partial).To(BeFalse())
			Expect(o.Length).To(BeEquivalentTo(1024))
		})
		It("still refuses a range past the end when rgw_ignore_get_invalid_range is set", func() {
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_ignore_get_invalid_range": "true", "rgw_crypt_require_ssl": "true"})
			_, _, err := get("small", func(o *op.GetObject) { o.Range = "bytes=2000-3000" })
			Expect(err).To(MatchError(op.ErrInvalidRange))
		})
		It("HEAD with a Range is 206 with the range's length and no body", func() {
			o, _, err := get("small", func(o *op.GetObject) { o.GetData, o.Range = false, "bytes=0-9" })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Status).To(Equal(http.StatusPartialContent))
			Expect(sink.status).To(Equal(http.StatusPartialContent))
			Expect(o.Length).To(BeEquivalentTo(10))
			Expect(sink.body.Len()).To(BeZero())
		})
	})

	Describe("conditionals", func() {
		const (
			atMtime = "Sun, 27 Sep 2026 01:02:03 GMT" // the object's mtime at second precision
			before  = "Sun, 27 Sep 2026 01:02:02 GMT"
			after   = "Sun, 27 Sep 2026 01:02:04 GMT"
		)
		DescribeTable("evaluate as Read::prepare does",
			func(im, inm, ims, ius string, want error) {
				_, _, err := get("small", func(o *op.GetObject) {
					o.IfMatch, o.IfNoneMatch, o.IfModifiedSince, o.IfUnmodifiedSince = im, inm, ims, ius
				})
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
				} else {
					Expect(err).To(MatchError(want))
				}
			},
			Entry("If-Match equal, quoted", `"`+md5Hex(payload(1024))+`"`, "", "", "", nil),
			Entry("If-Match equal, unquoted", md5Hex(payload(1024)), "", "", "", nil),
			Entry("If-Match with the etag as a prefix matches", `"`+md5Hex(payload(1024))+`-extra"`, "", "", "", nil),
			Entry("If-Match shorter than the etag", `"`+md5Hex(payload(1024))[:10]+`"`, "", "", "", op.ErrPreconditionFailed),
			Entry("If-Match different", `"ABCORZ"`, "", "", "", op.ErrPreconditionFailed),
			Entry("If-Match star", "*", "", "", "", nil),
			Entry("If-Match star, quoted", `"*"`, "", "", "", nil),
			Entry("If-Match with a star at its start is literal", "*x", "", "", "", op.ErrPreconditionFailed),
			Entry("If-Match with a weak star is literal", `W/"*"`, "", "", "", op.ErrPreconditionFailed),
			Entry("If-Match with a star in a list is literal", `"ABCORZ", "*"`, "", "", "", op.ErrPreconditionFailed),
			Entry("If-Match with a star first in a list is literal", `*, "ABCORZ"`, "", "", "", op.ErrPreconditionFailed),
			Entry("If-Match star turns If-Unmodified-Since off", "*", "", "", before, nil),
			Entry("If-None-Match equal", "", `"`+md5Hex(payload(1024))+`"`, "", "", op.ErrNotModified),
			Entry("If-None-Match different", "", `"ABCORZ"`, "", "", nil),
			Entry("If-None-Match star", "", "*", "", "", op.ErrNotModified),
			Entry("If-None-Match star, quoted", "", `"*"`, "", "", op.ErrNotModified),
			Entry("If-None-Match with a star at its start is literal", "", "**", "", "", nil),
			Entry("If-None-Match with a weak star is literal", "", `W/"*"`, "", "", nil),
			Entry("If-None-Match with a star in a list is literal", "", `"ABCORZ", "*"`, "", "", nil),
			Entry("If-None-Match with a star first in a list is literal", "", `*, "ABCORZ"`, "", "", nil),
			Entry("If-Match star and If-None-Match star", "*", "*", "", "", op.ErrNotModified),
			Entry("If-Match different and If-None-Match star", `"ABCORZ"`, "*", "", "", op.ErrPreconditionFailed),
			Entry("If-Match star and If-None-Match different", "*", `"ABCORZ"`, "", "", nil),
			Entry("If-Modified-Since before the mtime", "", "", before, "", nil),
			Entry("If-Modified-Since equal to the mtime's second", "", "", atMtime, "", op.ErrNotModified),
			Entry("If-Modified-Since after", "", "", after, "", op.ErrNotModified),
			Entry("If-Modified-Since ignored when If-None-Match is present", "", `"ABCORZ"`, after, "", nil),
			Entry("If-Unmodified-Since after the mtime", "", "", "", after, nil),
			Entry("If-Unmodified-Since equal", "", "", "", atMtime, nil),
			Entry("If-Unmodified-Since before", "", "", "", before, op.ErrPreconditionFailed),
			Entry("If-Unmodified-Since ignored when If-Match is present", `"`+md5Hex(payload(1024))+`"`, "", "", before, nil),
			Entry("If-Modified-Since is evaluated before If-Match", `"`+md5Hex(payload(1024))+`"`, "", after, "", op.ErrNotModified),
			Entry("If-Unmodified-Since is evaluated before If-None-Match", "", `"`+md5Hex(payload(1024))+`"`, "", before, op.ErrPreconditionFailed),
			Entry("an unparsable date is InvalidArgument", "", "", "yesterday", "", op.ErrInvalidArgument),
			Entry("a date before 1970 wraps past the mtime", "", "", "Thu, 01 Jan 1960 00:00:00 GMT", "", op.ErrNotModified),
		)
		It("parses the dates before it looks at the object", func() {
			_, _, err := get("nope", func(o *op.GetObject) { o.IfUnmodifiedSince = "yesterday" })
			Expect(err).To(MatchError(op.ErrInvalidArgument))
		})
		It("parses the Range before the dates", func() {
			_, _, err := get("small", func(o *op.GetObject) { o.Range, o.IfModifiedSince = "bytes=5", "yesterday" })
			Expect(err).To(MatchError(op.ErrInvalidRange))
		})
	})
})
