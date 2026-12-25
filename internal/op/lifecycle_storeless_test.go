package op_test

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var errLockBusy = fmt.Errorf("locking lifecycle shard lc.17: %w", &radosclient.Error{Errno: -int32(syscall.EBUSY), Op: "lock"})

var _ = Describe("bucket lifecycle ops", func() {
	DescribeTable("is radosgw's op, authorized as its action under its op mask", storeless.Spec,
		func(o op.Op, name string, a policy.Action, mask uint32) {
			Expect(o.Name()).To(Equal(name))
			Expect(o.Action()).To(Equal(a))
			Expect(o.OpMask()).To(Equal(mask))
		},
		Entry("GetBucketLifecycle, rgw_op.h:1635-1650 at v19.2.7", &op.GetBucketLifecycle{}, "get_lifecycle",
			policy.S3GetLifecycleConfiguration, op.OpTypeRead),
		Entry("PutBucketLifecycle, rgw_op.h:1652-1682 at v19.2.7", &op.PutBucketLifecycle{}, "put_lifecycle",
			policy.S3PutLifecycleConfiguration, op.OpTypeWrite),
		Entry("DeleteBucketLifecycle, a write authorized as s3:PutLifecycleConfiguration, rgw_op.h:1684-1695 and rgw_op.cc:5790-5802 at v19.2.7",
			&op.DeleteBucketLifecycle{}, "delete_lifecycle", policy.S3PutLifecycleConfiguration, op.OpTypeWrite),
	)

	// The entry's shard stays locked: a gateway tries 500 times, 100 ms apart,
	// before it gives up
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2608-L2619),
	// which takes 50 s on a cluster, so these keep a lifecycle store that is
	// not one.
	var (
		f  *writeFixture
		lc *opfakes.FakeLifecycleStore
	)
	BeforeEach(func() {
		f = newFakeFixture()
		lc = &opfakes.FakeLifecycleStore{}
		f.env.Lifecycle = lc
	})
	request := func(seen *[]string) *op.Request {
		r := f.bodyReq(http.MethodPut, "", lcExpireDoc)
		r.Body = &stepReader{r: strings.NewReader(lcExpireDoc), seen: seen}
		return r
	}
	Describe("error order", func() {
		DescribeTable("stops at the first step that fails, in radosgw's order",
			func(ctx SpecContext, o op.Op, stored bool, steps []string) {
				if stored {
					f.rec.Attrs[op.AttrLC] = lcAttr(lcExpireConfig())
				}
				var seen []string
				step := func(name string) { seen = append(seen, name) }
				buckets, authzr := &opfakes.FakeBucketStore{}, &opfakes.FakeAuthorizer{}
				buckets.GetBucketStub = func(context.Context, string, string) (*op.BucketRecord, error) {
					step("load")
					return f.rec, nil
				}
				buckets.PutBucketAttrsStub = func(context.Context, *op.BucketRecord, map[string][]byte, []string) error {
					step("write")
					return nil
				}
				authzr.VerifyBucketStub = func(context.Context, *op.Request, policy.Action, acl.Permission) error {
					step("verify")
					return nil
				}
				locked := func(context.Context, *op.BucketRecord) error {
					step("entry")
					return errLockBusy
				}
				lc.SetEntryStub, lc.RemoveEntryStub = locked, locked
				f.env.Buckets, f.env.Authz = buckets, authzr
				Expect(op.Run(ctx, o, request(&seen))).To(MatchError(op.ErrServiceUnavailable))
				Expect(seen).To(Equal(steps))
			},
			Entry("PutBucketLifecycle whose entry's shard stays locked, 503 for EBUSY after the attr is written, rgw_lc.cc:2642-2663 at v19.2.7",
				&op.PutBucketLifecycle{}, false, []string{"load", "verify", "read", "write", "entry"}),
			Entry("DeleteBucketLifecycle whose entry's shard stays locked, after the attr is erased",
				&op.DeleteBucketLifecycle{}, true, []string{"load", "verify", "write", "entry"}),
			Entry("DeleteBucketLifecycle on a bucket without the attr, which writes nothing and removes the entry, rgw_lc.cc:2686-2690 at v19.2.7",
				&op.DeleteBucketLifecycle{}, false, []string{"load", "verify", "entry"}),
		)
		It("answers an EEXIST from the lock, this gateway's own hold, as radosgw's EEXIST row, 409 BucketAlreadyExists", func(ctx SpecContext) {
			lc.SetEntryReturns(&radosclient.Error{Errno: -int32(syscall.EEXIST)})
			err := op.Run(ctx, &op.PutBucketLifecycle{}, request(new([]string)))
			Expect(err).To(MatchError(op.ErrBucketAlreadyExists), "rgw_common.cc:113 at v19.2.7")
			Expect(op.AsError(err).Status).To(Equal(http.StatusConflict))
		})
	})
	Describe("PutBucketLifecycle", func() {
		It("keeps the attr when the entry's shard stays locked, as radosgw does, and fails with the lock's 503", func(ctx SpecContext) {
			lc.SetEntryReturns(errLockBusy)
			buckets := &opfakes.FakeBucketStore{}
			buckets.GetBucketReturns(f.rec, nil)
			f.env.Buckets = buckets
			err := op.Run(ctx, &op.PutBucketLifecycle{}, request(new([]string)))
			Expect(err).To(MatchError(op.ErrServiceUnavailable), "-EBUSY, rgw_common.cc:134 at v19.2.7")
			Expect(err).To(MatchError(ContainSubstring("lc.17")), "the lock's error is kept for the log")
			Expect(op.AsError(err).Status).To(Equal(http.StatusServiceUnavailable))
			Expect(buckets.PutBucketAttrsCallCount()).To(Equal(1), "the attr is not taken back")
			_, _, set, _ := buckets.PutBucketAttrsArgsForCall(0)
			Expect(set).To(HaveKeyWithValue(op.AttrLC, lcAttr(lcExpireConfig())), "rgw_lc.cc:2642-2654, then :2659-2663, at v19.2.7")
		})
	})
})

// lcExpireDoc is the body boto3 writes for the first rule of s3-tests'
// test_lifecycle_set alone.
var lcExpireDoc = lcBody(lcExpireRule("rule1", "test1/", 1))

// lcExpireConfig is lcExpireDoc's configuration.
func lcExpireConfig() lifecycle.Configuration {
	return lifecycle.Configuration{Rules: []lifecycle.Rule{{
		ID: "rule1", Prefix: "test1/", Status: "Enabled", Expiration: lifecycle.Expiration{Days: "1"},
	}}}
}

// lcAttr is c as radosgw stores it under user.rgw.lc.
func lcAttr(c lifecycle.Configuration) []byte {
	e := denc.NewEncoder()
	c.Encode(e, denc.Squid)
	return e.Bytes()
}

// lcBody is a PutBucketLifecycleConfiguration body holding rules.
func lcBody(rules ...string) string {
	return `<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` + strings.Join(rules, "") + `</LifecycleConfiguration>`
}

// lcExpireRule is a rule ID that expires objects under prefix after days,
// its members in the order botocore 1.43.90 writes them.
func lcExpireRule(id, prefix string, days int) string {
	return `<Rule><Expiration><Days>` + strconv.Itoa(days) + `</Days></Expiration><ID>` + id + `</ID><Prefix>` + prefix +
		`</Prefix><Status>Enabled</Status></Rule>`
}
