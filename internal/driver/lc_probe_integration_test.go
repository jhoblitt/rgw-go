//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The specs of lifecycle.Decide, internal/lifecycle/decide_test.go, take their
// Probe's answers from a generated fake. Each answer that fake gives is given
// here by the Probe a lifecycle pass decides by, of an object on a real
// cluster. An answer added to the one belongs in the other.
var _ = Describe("the lifecycle pass's Probe", cephtest.CheckCluster, func() {
	var (
		c   *site
		s   *driver.Store
		rec *op.BucketRecord
	)
	BeforeEach(func(ctx SpecContext) {
		c = newPutSite(ctx)
		editRoot(c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
			p.PeriodConfig.BucketQuota = meta.Quota{MaxSize: -1, MaxObjects: -1}
		})
		s = openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		rec = testBucket(putBucketID, 1)
		seedShards(c, rec)
	})
	// put stores data as key, under the versioning state rec's flags name.
	put := func(ctx context.Context, key meta.ObjKey, data string) {
		GinkgoHelper()
		_, err := s.PutObject(ctx, rec, key, strings.NewReader(data), op.PutParams{Attrs: attrsWithACL(alice), Size: int64(len(data))})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
	}
	// probe is a new one for each question, since one keeps what it read.
	probe := func() lifecycle.Probe { return s.LCProbeForTest(rec, time.Now()) }

	DescribeTable("answers the size of an object",
		func(ctx SpecContext, size int) {
			put(ctx, meta.ObjKey{Name: "o"}, strings.Repeat("x", size))
			Expect(probe().Size(ctx, meta.ObjKey{Name: "o"})).To(BeEquivalentTo(size))
		},
		Entry("of 1 byte", 1),
		Entry("of 99", 99),
		Entry("of 100", 100),
		Entry("of 101", 101),
	)

	It("answers a noncurrent null version's own size by the instance null, and the current version's without one", func(ctx SpecContext) {
		put(ctx, meta.ObjKey{Name: "k"}, strings.Repeat("x", 10))
		rec.Info.Flags |= meta.BucketVersioned
		put(ctx, meta.ObjKey{Name: "k", Instance: "v2"}, "v2")
		Expect(probe().Size(ctx, meta.ObjKey{Name: "k", Instance: meta.NullInstance})).To(BeEquivalentTo(10))
		Expect(probe().Size(ctx, meta.ObjKey{Name: "k"})).To(BeEquivalentTo(2))
	})

	DescribeTable("answers the error of a read of the head that failed, with nothing read",
		func(ctx SpecContext, ask func(ctx context.Context, p lifecycle.Probe, key meta.ObjKey) (any, error)) {
			put(ctx, meta.ObjKey{Name: "o"}, "x")
			const head = putBucketID + "_o"
			c.Tap.On(cephtap.Reads, c.At(testDataPool, "", head)).Refuse(cephtap.EIO)
			got, err := ask(ctx, probe(), meta.ObjKey{Name: "o"})
			Expect(got).To(BeZero())
			Expect(err).To(Equal(fmt.Errorf("%w: %w", op.ErrUnknown, &radosclient.Error{Errno: int32(syscall.EIO), Op: `read "` + head + `"`})))
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(err).To(MatchError(`UnknownError: rados: read "` + head + `": input/output error`))
		},
		Entry("the size", func(ctx context.Context, p lifecycle.Probe, key meta.ObjKey) (any, error) { return p.Size(ctx, key) }),
		Entry("the tags", func(ctx context.Context, p lifecycle.Probe, key meta.ObjKey) (any, error) { return p.Tags(ctx, key) }),
	)

	Describe("of an object radosgw wrote", func() {
		var (
			client *s3.Client
			bucket *string
		)
		// radosgw starts a radosgw on rec.
		radosgw := func(ctx context.Context) {
			GinkgoHelper()
			_, client = startRadosgw(ctx, c, rec)
			bucket = aws.String(rec.Info.Bucket.Name)
		}

		It("answers the tags of a PutObject in RGWObjTags' encoding, a key named twice too, and nil without any", func(ctx SpecContext) {
			radosgw(ctx)
			set := func(ts ...tags.Tag) []byte { return encode(tags.Set{Tags: ts}) }
			a, k, z := tags.Tag{Key: "a", Value: "b"}, tags.Tag{Key: "k", Value: "v"}, tags.Tag{Key: "z", Value: "1"}
			for header, want := range map[string][]byte{
				"z=1&a=b&k=v": set(a, k, z),
				"k=v":         set(k),
				"k=w&z=1":     set(tags.Tag{Key: "k", Value: "w"}, z),
				"k=v&k=v":     set(k, k),
			} {
				_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String("o"), Body: strings.NewReader("x"), Tagging: &header})
				Expect(err).NotTo(HaveOccurred(), "tagged %q", header)
				Expect(probe().Tags(ctx, meta.ObjKey{Name: "o"})).To(Equal(want), "tagged %q", header)
			}
			_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String("o"), Body: strings.NewReader("x")})
			Expect(err).NotTo(HaveOccurred())
			Expect(probe().Tags(ctx, meta.ObjKey{Name: "o"})).To(BeNil(), "and not empty, which Equal does not tell apart")
		})

		// A radosgw's CopyObject stores the tags header itself, with the NUL
		// that ends its C string, and an empty header as the NUL alone, which
		// decodes to no tag set
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.h#L2227-L2232 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L2398-L2403 at v20.2.4).
		DescribeTable("answers the text a CopyObject under MetadataDirective REPLACE stores of its x-amz-tagging header",
			func(ctx SpecContext, header string, want []byte) {
				radosgw(ctx)
				put(ctx, meta.ObjKey{Name: "src"}, "x")
				_, err := client.CopyObject(ctx, &s3.CopyObjectInput{
					Bucket: bucket, Key: aws.String("o"), CopySource: aws.String(*bucket + "/src"), MetadataDirective: types.MetadataDirectiveReplace,
				}, s3.WithAPIOptions(smithyhttp.SetHeaderValue("X-Amz-Tagging", header)))
				Expect(err).NotTo(HaveOccurred())
				Expect(probe().Tags(ctx, meta.ObjKey{Name: "o"})).To(Equal(want))
			},
			Entry("the URL-encoded text of a tag set", "k=v&z=1", []byte("k=v&z=1\x00")),
			Entry("no text, which does not decode", "", []byte{0}),
		)

		DescribeTable("refuses the removal of a version under a legal hold of ON, and allows one released or never held",
			func(ctx SpecContext, state uint32, instance string, noncurrent bool) {
				names := []string{"held", "released", "free"}
				rec.Info.Flags = meta.BucketObjLockEnabled
				for _, name := range names {
					put(ctx, meta.ObjKey{Name: name}, "null")
				}
				rec.Info.Flags |= state
				if noncurrent {
					for _, name := range names {
						put(ctx, meta.ObjKey{Name: name, Instance: "v2"}, "v2")
					}
				}
				radosgw(ctx)
				var version *string
				if instance != "" {
					version = &instance
				}
				for name, status := range map[string]types.ObjectLockLegalHoldStatus{
					"held": types.ObjectLockLegalHoldStatusOn, "released": types.ObjectLockLegalHoldStatusOff,
				} {
					_, err := client.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{
						Bucket: bucket, Key: &name, VersionId: version, LegalHold: &types.ObjectLockLegalHold{Status: status},
					})
					Expect(err).NotTo(HaveOccurred(), name)
				}

				err := probe().VerifyDelete(ctx, meta.ObjKey{Name: "held", Instance: instance})
				Expect(err).To(Equal(&objectlock.Error{Err: objectlock.ErrLocked, Detail: "legal hold ON"}))
				Expect(err).To(MatchError(objectlock.ErrLocked))
				Expect(probe().VerifyDelete(ctx, meta.ObjKey{Name: "released", Instance: instance})).To(Succeed())
				Expect(probe().VerifyDelete(ctx, meta.ObjKey{Name: "free", Instance: instance})).To(Succeed())
			},
			Entry("the object of a bucket never versioned", uint32(0), "", false),
			Entry("the current null version of a suspended bucket", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), meta.NullInstance, false),
			Entry("a noncurrent null version", uint32(meta.BucketVersioned), meta.NullInstance, true),
		)
	})
})
