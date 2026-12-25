//go:build integration

package driver_test

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// readerFunc is an io.Reader made of a function.
type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// A gateway tries a locked shard 501 times, 100 ms apart
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2608-L2619),
// which is 50 s. The specs are the driver's, and not op's, as only here can
// the waits pass at once. The lock is real, and so is each try.
var _ = Describe("bucket lifecycle ops", cephtest.CheckCluster, func() {
	const (
		shard = "lc.0"
		other = "lc_thrd: 0" // another gateway's lifecycle thread
		doc   = `<LifecycleConfiguration><Rule><ID>rule1</ID><Prefix>test1/</Prefix><Status>Enabled</Status>` +
			`<Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`
	)
	var (
		store *cephsite.Store
		rec   *op.BucketRecord
		env   *op.Env
		authz *opfakes.FakeAuthorizer
		alice op.Identity
		pool  meta.Pool
		seen  []string // the steps of the request, the tries of the lock as one
		tries int
		want  []byte // the attr that doc is stored as
	)
	step := func(name string) { seen = append(seen, name) }
	BeforeEach(func(ctx SpecContext) {
		store = cephsite.New(ctx, cephsite.Config{Options: map[string]string{"rgw_lc_max_objs": "1", "rgw_cache_enabled": "false"}})
		driver.SetLCSleepForTest(store.Store, func(ctx context.Context, _ time.Duration) error { return ctx.Err() })
		info := meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll}
		store.AddUser(info)
		alice = op.Identity{User: &info, Owner: meta.UserOwner(info.UserID), OpMask: op.OpTypeAll}
		rec = store.AddBucket("plain", alice.Owner, nil)
		want = lcAttr(lifecycle.Rule{ID: "rule1", Prefix: "test1/", Status: "Enabled", Expiration: lifecycle.Expiration{Days: "1"}})
		pool = store.ZoneParams().LCPool

		seen, tries = nil, 0
		authz = &opfakes.FakeAuthorizer{}
		authz.VerifyBucketStub = func(context.Context, *op.Request, policy.Action, acl.Permission) error {
			step("verify")
			return nil
		}
		env = &op.Env{Zone: store, Users: store, Buckets: store, Lifecycle: store, Authz: authz, Metrics: op.NopMetrics{}}
	})
	instance := func() *cephstate.Object { return store.Site.Object(store.Instance(rec.Info.Bucket)) }
	entries := func() map[string][]byte {
		GinkgoHelper()
		o := store.Site.Object(pool.Name, pool.NS, shard)
		Expect(o).NotTo(BeNil())
		return o.Omap
	}
	locked := func() []string {
		GinkgoHelper()
		var by []string
		for _, l := range store.Site.Locks(pool.Name, pool.NS, shard, "lc_process") {
			by = append(by, l.Cookie)
		}
		return by
	}
	// hold locks the shard as another gateway's lifecycle thread does.
	hold := func(ctx context.Context) {
		GinkgoHelper()
		p, err := store.Site.Pool(ctx, pool.Name, pool.NS)
		Expect(err).NotTo(HaveOccurred())
		Expect(p.LockExclusive(ctx, shard, "lc_process", other, "", time.Hour, 0)).To(Succeed())
	}
	// run runs o as alice's request with doc, and notes its steps in seen.
	run := func(ctx context.Context, o op.Op) error {
		GinkgoHelper()
		at := store.Site.At(store.Instance(rec.Info.Bucket))
		for _, stop := range []func(){
			store.Site.Before(func(context.Context, cephtap.Op) { step("load") }, cephtap.Reads, at),
			store.Site.Before(func(context.Context, cephtap.Op) { step("write") }, cephtap.Writes, at),
			store.Site.Before(func(context.Context, cephtap.Op) { step("entry"); tries++ }, cephtap.Is(cephtap.KindLockExclusive)),
		} {
			defer stop()
		}
		body := strings.NewReader(doc)
		r := &op.Request{
			ID: "tx000001", Method: http.MethodPut, Bucket: "plain", Identity: alice, Env: env,
			Header: http.Header{"Content-Length": {strconv.Itoa(len(doc))}}, Query: url.Values{}, ContentLength: int64(len(doc)),
			Body: readerFunc(func(p []byte) (int, error) {
				step("read")
				return body.Read(p)
			}),
		}
		err := op.Run(ctx, o, r)
		seen = slices.Compact(seen)
		return err
	}

	Describe("error order", func() {
		DescribeTable("stops at the first step that fails, in radosgw's order",
			func(ctx SpecContext, o op.Op, stored bool, steps []string) {
				if stored {
					Expect(store.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: want}, nil)).To(Succeed())
				}
				hold(ctx)
				Expect(run(ctx, o)).To(MatchError(op.ErrServiceUnavailable))
				Expect(seen).To(Equal(steps))
				Expect(tries).To(Equal(501))
				Expect(entries()).To(BeEmpty())
				Expect(locked()).To(Equal([]string{other}))
			},
			Entry("PutBucketLifecycle whose entry's shard stays locked, 503 for EBUSY after the attr is written, rgw_lc.cc:2642-2663 at v19.2.7",
				&op.PutBucketLifecycle{}, false, []string{"load", "verify", "read", "write", "entry"}),
			Entry("DeleteBucketLifecycle whose entry's shard stays locked, after the attr is erased",
				&op.DeleteBucketLifecycle{}, true, []string{"load", "verify", "write", "entry"}),
			Entry("DeleteBucketLifecycle on a bucket without the attr, which writes nothing and removes the entry, rgw_lc.cc:2686-2690 at v19.2.7",
				&op.DeleteBucketLifecycle{}, false, []string{"load", "verify", "entry"}),
		)
		It("answers an EEXIST from the lock, this gateway's own hold, as radosgw's EEXIST row, 409 BucketAlreadyExists", func(ctx SpecContext) {
			store.Site.On(cephtap.Is(cephtap.KindUnlock)).Refuse(cephtap.EIO)
			Expect(run(ctx, &op.PutBucketLifecycle{})).To(Succeed(), "it leaves its lock behind")
			own := locked()
			Expect(own).To(HaveLen(1))
			tries = 0
			err := run(ctx, &op.PutBucketLifecycle{})
			Expect(err).To(MatchError(op.ErrBucketAlreadyExists), "rgw_common.cc:113 at v19.2.7")
			Expect(op.AsError(err).Status).To(Equal(http.StatusConflict))
			Expect(tries).To(Equal(501))
			Expect(locked()).To(Equal(own))
		})
	})
	Describe("PutBucketLifecycle", func() {
		It("keeps the attr when the entry's shard stays locked, as radosgw does, and fails with the lock's 503", func(ctx SpecContext) {
			hold(ctx)
			writes := store.Site.Record(cephtap.Writes, store.Site.At(store.Instance(rec.Info.Bucket)))
			err := run(ctx, &op.PutBucketLifecycle{})
			Expect(err).To(MatchError(op.ErrServiceUnavailable), "-EBUSY, rgw_common.cc:134 at v19.2.7")
			Expect(err).To(MatchError(ContainSubstring(shard)), "the lock's error is kept for the log")
			Expect(op.AsError(err).Status).To(Equal(http.StatusServiceUnavailable))
			Expect(writes.Ops()).To(HaveLen(1), "the attr is not taken back")
			Expect(instance().Xattrs).To(HaveKeyWithValue(op.AttrLC, want), "rgw_lc.cc:2642-2654, then :2659-2663, at v19.2.7")
		})
	})
})
