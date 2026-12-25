package op_test

import (
	"math"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
)

var _ = Describe("DeleteObject", func() {
	var f *writeFixture
	BeforeEach(func() { f = newFakeFixture() })

	It("passes the parsed conditions to the store, an absent one as unset", func(ctx SpecContext) {
		stub := &opfakes.FakeObjectStore{}
		stub.StatObjectReturns(&op.ObjectState{Exists: true}, nil)
		f.env.Objects = stub
		Expect(op.Run(ctx, &op.DeleteObject{}, f.req(http.MethodDelete, "plain", "small"))).To(Succeed())
		_, _, _, p := stub.DeleteObjectArgsForCall(0)
		Expect(p).To(Equal(op.DeleteParams{MarkerOwner: f.alice.Owner, MarkerOwnerDisplayName: "Alice"}))

		o := &op.DeleteObject{
			IfMatch: new("*"), IfMatchSize: new("-1"),
			UnmodifiedSince: new("2026-09-27T01:02:03Z"), IfMatchLastModified: new("Sun, 27 Sep 2026 01:02:03 GMT"),
		}
		Expect(op.Run(ctx, o, f.req(http.MethodDelete, "plain", "small"))).To(Succeed())
		_, _, _, p = stub.DeleteObjectArgsForCall(1)
		Expect(p.IfMatch).To(Equal("*"))
		Expect(p.IfMatchSize).To(Equal(new(uint64(math.MaxUint64))))
		Expect(p.UnmodifiedSince).To(Equal(time.Date(2026, 9, 27, 1, 2, 3, 0, time.UTC)))
		Expect(p.IfMatchLastModified).To(Equal(time.Date(2026, 9, 27, 1, 2, 3, 0, time.UTC)))
	})
	DescribeTable("reads x-amz-delete-if-unmodified-since as utime_t::parse_date does",
		func(ctx SpecContext, value string, want time.Time) {
			stub := &opfakes.FakeObjectStore{}
			stub.StatObjectReturns(&op.ObjectState{Exists: true}, nil)
			f.env.Objects = stub
			Expect(op.Run(ctx, &op.DeleteObject{UnmodifiedSince: new(value)}, f.req(http.MethodDelete, "plain", "small"))).To(Succeed())
			_, _, _, p := stub.DeleteObjectArgsForCall(0)
			Expect(p.UnmodifiedSince).To(Equal(want), "%q", value)
		},
		Entry("a date alone", "2026-09-27", time.Date(2026, 9, 27, 0, 0, 0, 0, time.UTC)),
		Entry("bytes after the date other than a space or T, ignored", "2026-09-27x01:02:03", time.Date(2026, 9, 27, 0, 0, 0, 0, time.UTC)),
		Entry("a fraction of up to nine digits", "2026-09-27T01:02:03.123456789123", time.Date(2026, 9, 27, 1, 2, 3, 123456789, time.UTC)),
		Entry("a short fraction padded with zeros", "2026-09-27 01:02:03.5", time.Date(2026, 9, 27, 1, 2, 3, 500000000, time.UTC)),
		Entry("an offset with a colon", "2026-09-27T01:02:03.5-01:30", time.Date(2026, 9, 27, 2, 32, 3, 500000000, time.UTC)),
		Entry("a time whose sixth byte ends the format", "2026-09-27T1:2:3", time.Date(2026, 9, 27, 1, 2, 0, 0, time.UTC)),
		Entry("numbers in the time skipping white space", "2026-09-27T 1: 2: 3", time.Date(2026, 9, 27, 1, 2, 3, 0, time.UTC)),
		Entry("a day past the month's end runs on", "2026-02-31", time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)),
		Entry("a NUL ends the value", "2026-09-27T01:02:03\x00+0100", time.Date(2026, 9, 27, 1, 2, 3, 0, time.UTC)),
		Entry("seconds and microseconds after white space and signs", " +1790470923. -5", time.Unix(1790470927, 294962296).UTC()),
		Entry("negative seconds, through utime_t's 32 bits", "-1.0", time.Unix(math.MaxUint32, 0).UTC()),
		Entry("seconds past a long, saturated then cut to an int", "99999999999999999999.0", time.Unix(math.MaxUint32, 0).UTC()),
	)
	DescribeTable("reads x-amz-if-match-size as strict_strtoll does",
		func(ctx SpecContext, value string, want uint64) {
			stub := &opfakes.FakeObjectStore{}
			stub.StatObjectReturns(&op.ObjectState{Exists: true}, nil)
			f.env.Objects = stub
			Expect(op.Run(ctx, &op.DeleteObject{IfMatchSize: new(value)}, f.req(http.MethodDelete, "plain", "small"))).To(Succeed())
			_, _, _, p := stub.DeleteObjectArgsForCall(0)
			Expect(p.IfMatchSize).To(Equal(new(want)), "%q", value)
		},
		Entry("LLONG_MAX", "9223372036854775807", uint64(math.MaxInt64)),
		Entry("LLONG_MIN, cast to uint64_t", "-9223372036854775808", uint64(1)<<63),
		Entry("white space and a sign", "\t-0", uint64(0)),
		Entry("bytes after a NUL", "12\x00x", uint64(12)),
	)
	DescribeTable("maps the store's outcome as RGWDeleteObj::execute does",
		func(ctx SpecContext, storeErr, want error) {
			stub := &opfakes.FakeObjectStore{}
			stub.DeleteObjectReturns(nil, storeErr)
			f.env.Objects = stub
			err := op.Run(ctx, &op.DeleteObject{}, f.req(http.MethodDelete, "plain", "small"))
			if want == nil {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(want))
		},
		Entry("a lost race is success", op.ErrConcurrentModification, nil),
		Entry("a missing key is success", op.ErrNoSuchKey, nil),
		Entry("a failed condition is 412", op.ErrPreconditionFailed, op.ErrPreconditionFailed),
		Entry("any other failure passes", op.ErrServiceUnavailable, op.ErrServiceUnavailable),
	)
	Describe("on a versioned bucket", func() {
		var stub *opfakes.FakeObjectStore
		BeforeEach(func() {
			stub = &opfakes.FakeObjectStore{}
			stub.DeleteObjectReturns(&op.DeleteObjectResult{}, nil)
			f.env.Objects = stub
		})
		DescribeTable("hands the store the key, the requester as a delete marker's owner and no expected state, with the key's own update",
			func(ctx SpecContext, flags uint32, instance string) {
				f.rec.Info.Flags = flags
				r := f.req(http.MethodDelete, "plain", "small")
				r.Object.Instance = instance
				Expect(op.Run(ctx, &op.DeleteObject{}, r)).To(Succeed())
				Expect(stub.DeleteObjectCallCount()).To(Equal(1))
				_, rec, key, p := stub.DeleteObjectArgsForCall(0)
				Expect(rec.Info.Flags).To(Equal(flags))
				Expect(key).To(Equal(meta.ObjKey{Name: "small", Instance: instance}))
				Expect(p.MarkerOwner).To(Equal(f.alice.Owner))
				Expect(p.MarkerOwnerDisplayName).To(Equal("Alice"))
				Expect(p.SkipOLHUpdate).To(BeFalse())
				Expect(p.Expect).To(BeNil())
			},
			Entry("enabled, a delete marker", uint32(meta.BucketVersioned), ""),
			Entry("enabled, a version", uint32(meta.BucketVersioned), "v1"),
			Entry("suspended, the null delete marker", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), ""),
			Entry("suspended, the null version", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), "null"),
		)
		DescribeTable("answers the version and the delete marker the store reports, and none for a delete that answers success without one",
			func(ctx SpecContext, res *op.DeleteObjectResult, storeErr error, wantVersion string, wantMarker bool) {
				f.rec.Info.Flags = meta.BucketVersioned
				stub.DeleteObjectReturns(res, storeErr)
				o := &op.DeleteObject{}
				Expect(op.Run(ctx, o, f.req(http.MethodDelete, "plain", "small"))).To(Succeed())
				Expect(o.VersionID).To(Equal(wantVersion))
				Expect(o.DeleteMarker).To(Equal(wantMarker))
			},
			Entry("a delete marker written", &op.DeleteObjectResult{VersionID: "m1", DeleteMarker: true}, nil, "m1", true),
			Entry("a version removed", &op.DeleteObjectResult{VersionID: "v1"}, nil, "v1", false),
			Entry("an unversioned delete", &op.DeleteObjectResult{}, nil, "", false),
			Entry("a missing version, radosgw's 204 with neither header", nil, op.ErrNoSuchKey, "", false),
			Entry("a lost race, radosgw's 204 with neither header", nil, op.ErrConcurrentModification, "", false),
		)
	})
})
