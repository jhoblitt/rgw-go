package op_test

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// instanceForm is gen_rand_obj_instance_name's: 31 characters of
// gen_rand_alphanumeric_no_underscore's table.
const instanceForm = `^[A-Za-z0-9.-]{31}$`

const (
	flagsEnabled   = uint32(meta.BucketVersioned)
	flagsSuspended = uint32(meta.BucketVersioned | meta.BucketVersionsSuspended)
	flagsLocked    = uint32(meta.BucketVersioned | meta.BucketObjLockEnabled)
)

var _ = Describe("VersionForWrite", storeless.Spec, func() {
	var f *writeFixture
	BeforeEach(func() { f = newWriteUsers() })

	// loaded is alice's request for k in plain, its flags set, naming
	// instance, with the bucket as Init loads it.
	loaded := func(flags uint32, instance string) *op.Request {
		r := f.req(http.MethodPut, "plain", "k")
		r.Object.Instance = instance
		r.BucketRec = &op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "plain"}, Flags: flags}}
		return r
	}

	DescribeTable("is empty on a bucket whose versioning is not enabled, whatever versionId the request names",
		func(flags uint32, instance string) {
			Expect(op.VersionForWrite(loaded(flags, instance))).To(BeEmpty())
		},
		Entry("never versioned", uint32(0), ""),
		Entry("never versioned, naming the null version", uint32(0), "null"),
		Entry("never versioned, naming a version", uint32(0), "v1"),
		Entry("suspended", flagsSuspended, ""),
		Entry("suspended, naming the null version", flagsSuspended, "null"),
		Entry("suspended, naming a version", flagsSuspended, "v1"),
		Entry("the suspended flag alone, which radosgw never writes", uint32(meta.BucketVersionsSuspended), ""),
	)
	DescribeTable("is a new instance on each call on a bucket whose versioning is enabled, whatever versionId the request names",
		func(instance string) {
			r := loaded(flagsEnabled, instance)
			first, second := op.VersionForWrite(r), op.VersionForWrite(r)
			Expect(first).To(MatchRegexp(instanceForm))
			Expect(second).To(MatchRegexp(instanceForm))
			Expect(second).NotTo(Equal(first))
		},
		Entry("naming none", ""),
		Entry("naming the null version", "null"),
		Entry("naming a version", "v1"),
	)
})

var _ = Describe("ResponseVersionID", func() {
	DescribeTable("names a version by its instance and the null version null, on a bucket whose versioning was ever enabled",
		func(flags uint32, instance, want string) {
			rec := &op.BucketRecord{Info: meta.BucketInfo{Flags: flags}}
			Expect(op.ResponseVersionID(rec, instance)).To(Equal(want))
		},
		Entry("an instance on an enabled bucket", flagsEnabled, "v1", "v1"),
		Entry("an instance on a suspended bucket", flagsSuspended, "v1", "v1"),
		Entry("the empty instance on an enabled bucket", flagsEnabled, "", "null"),
		Entry("the empty instance on a suspended bucket", flagsSuspended, "", "null"),
		Entry("the null instance on a suspended bucket", flagsSuspended, "null", "null"),
		Entry("the empty instance on a bucket never versioned", uint32(0), "", ""),
		Entry("the null instance on a bucket never versioned", uint32(0), "null", ""),
		Entry("the empty instance under the suspended flag alone, which radosgw never writes", uint32(meta.BucketVersionsSuspended), "", ""),
	)
})

var _ = Describe("the writes that create a head on a versioned bucket", func() {
	var (
		f  *writeFixture
		mp *opfakes.FakeMultipartStore
	)
	BeforeEach(func() {
		f = newFakeFixture()
		mp = &opfakes.FakeMultipartStore{}
		f.env.Multipart = mp
	})
	// complete is the version id that a completion of an upload of k reports.
	complete := func(ctx context.Context) string {
		GinkgoHelper()
		o := &op.CompleteMultipart{UploadID: "2~u"}
		Expect(op.Run(ctx, o, f.bodyReq(http.MethodPost, "k", completeDoc(xmlPart("1", `"x"`))))).To(Succeed())
		return o.VersionID
	}

	It("report the version a completion's store answers with, which for a completion it finishes is the version that completion wrote", func(ctx SpecContext) {
		f.rec.Info.Flags |= flagsEnabled
		mp.CompleteReturns(&op.PutResult{ETag: "e-1", Version: "recorded"}, nil)
		Expect(complete(ctx)).To(Equal("recorded"))
		mp.CompleteReturns(&op.PutResult{ETag: "e-1"}, nil)
		Expect(complete(ctx)).To(Equal("null"), "a recorded null version")
	})
})
