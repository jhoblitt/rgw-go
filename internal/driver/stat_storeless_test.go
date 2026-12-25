package driver_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/radosclientfakes"
)

// testDataPool is the STANDARD data pool of testZone's default-placement,
// and of seedRookZone's for the store "ceph-objectstore".
const testDataPool = "ceph-objectstore.rgw.buckets.data"

// testZone is a zone whose zonegroup's default placement, default-placement,
// keeps its STANDARD data in testDataPool.
func testZone() driver.ZoneForTest {
	return driver.ZoneForTest{
		Params: meta.ZoneParams{PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": {
			StorageClasses: meta.ZoneStorageClasses{meta.StorageClassStandard: {DataPool: new(meta.ParsePool(testDataPool))}},
		}}},
		ZoneGroup: meta.ZoneGroup{DefaultPlacement: meta.PlacementRule{Name: "default-placement"}},
	}
}

// testReadConfig is the read options at rgw.yaml.in's defaults.
func testReadConfig() driver.ReadConfigForTest {
	return driver.ReadConfigForTest{Chunk: 4 << 20, MaxReq: 4 << 20, Window: 16 << 20}
}

// fakeClusterWith is a counterfeiter cluster that opens every pool as pool.
func fakeClusterWith(pool radosclient.Pool) *radosclientfakes.FakeCluster {
	c := &radosclientfakes.FakeCluster{}
	c.PoolReturns(pool, nil)
	return c
}

// stepTypes names the type of each step, in order.
func stepTypes(steps []radosclient.Step) []string {
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		out = append(out, fmt.Sprintf("%T", s))
	}
	return out
}

// These specs stand on a generated pool: they look into the op itself, or
// answer it as no cluster would on request.
var _ = Describe("StatObject and PrefetchObject", func() {
	const marker = "m1"
	var plain *op.BucketRecord
	BeforeEach(func() {
		plain = &op.BucketRecord{Info: meta.BucketInfo{
			Bucket:        meta.BucketID{Name: "plain", Marker: marker, ID: marker},
			PlacementRule: meta.ParsePlacementRule("default-placement"),
		}}
	})

	It("names and locates an underscore key as get_obj_bucket_and_oid_loc does", func(ctx SpecContext) {
		pool := &radosclientfakes.FakePool{}
		located := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(located)
		located.ReadReturns(0, &radosclient.Error{Errno: 2, Op: "read"})
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "_underscore.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeFalse())
		Expect(pool.WithLocatorArgsForCall(0)).To(Equal(marker + "__underscore.bin"))
		_, oid, _, _ := located.ReadArgsForCall(0)
		Expect(oid).To(Equal(marker + "___underscore.bin"))
		Expect(pool.ReadCallCount()).To(BeZero(), "the read went through the located handle")
	})

	It("issues one op: the version read, getxattrs, stat and, for a prefetch, one read of rgw_max_chunk_size at 0", func(ctx SpecContext) {
		pool := &radosclientfakes.FakePool{}
		pool.ReadStub = func(_ context.Context, _ string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
			for _, step := range rop.Steps() {
				switch st := step.(type) {
				case *radosclient.ExecStep:
					st.Result.Set(encode(version.ReadRet{Objv: version.ObjVersion{Ver: 5, Tag: "t"}}), 0)
				case *radosclient.GetXattrsStep:
					st.Result.Xattrs = map[string][]byte{meta.AttrETag: []byte("e")}
				case *radosclient.StatStep:
					st.Result.Size, st.Result.ModTime = 3, time.Unix(1700000000, 0)
				case *radosclient.ReadStep:
					st.Result.N = copy(st.Buf, "abc")
					st.Result.Data = st.Buf[:st.Result.N]
				}
			}
			return 42, nil
		}
		cluster := fakeClusterWith(pool)
		cfg := testReadConfig()
		cfg.Chunk = 1 << 20
		s2 := driver.NewStoreForTest(cluster, testZone(), cfg)

		st, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		_, name, ns := cluster.PoolArgsForCall(0)
		Expect([]string{name, ns}).To(Equal([]string{testDataPool, ""}))
		Expect(pool.ReadCallCount()).To(Equal(1))
		_, oid, rop, flags := pool.ReadArgsForCall(0)
		Expect(oid).To(Equal(marker + "_k"))
		Expect(flags).To(Equal(radosclient.OpFlagNone))
		Expect(stepTypes(rop.Steps())).To(Equal([]string{"*radosclient.ExecStep", "*radosclient.GetXattrsStep", "*radosclient.StatStep"}),
			"cls_version_read first (prepare_op_for_read), then getxattrs and stat2: raw_obj_stat, rgw_rados.cc:8843-8851")
		Expect(rop.Steps()[0]).To(And(HaveField("Class", "version"), HaveField("Method", "read")))
		Expect(st.Epoch).To(BeEquivalentTo(42))
		Expect(st.Version).To(Equal(meta.ObjVersion{Ver: 5, Tag: "t"}))
		Expect(st.Head).To(BeNil())

		st, err = s2.PrefetchObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(pool.ReadCallCount()).To(Equal(2))
		_, _, rop, _ = pool.ReadArgsForCall(1)
		steps := rop.Steps()
		Expect(stepTypes(steps)).To(Equal([]string{"*radosclient.ExecStep", "*radosclient.GetXattrsStep", "*radosclient.StatStep", "*radosclient.ReadStep"}))
		Expect(steps[3]).To(And(HaveField("Offset", BeZero()), HaveField("Length", BeEquivalentTo(1<<20)), HaveField("Buf", HaveLen(1<<20))),
			"rgw_max_chunk_size from the store's options, not its default")
		Expect(st.Head).To(Equal([]byte("abc")))
	})

	It("keeps version zero when the version reply does not decode, as cls_version_read's completion does", func(ctx SpecContext) {
		pool := &radosclientfakes.FakePool{}
		pool.ReadStub = func(_ context.Context, _ string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
			for _, step := range rop.Steps() {
				if st, ok := step.(*radosclient.ExecStep); ok {
					st.Result.Set([]byte{0xff}, 0)
				}
			}
			return 7, nil
		}
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect([]any{st.Exists, st.Epoch, st.Version}).To(Equal([]any{true, uint64(7), meta.ObjVersion{}}))
	})

	It("maps a failed head read through radosgw's error table", func(ctx SpecContext) {
		pool := &radosclientfakes.FakePool{}
		pool.ReadReturns(0, &radosclient.Error{Errno: 13, Op: "read"})
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		_, err := s2.PrefetchObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).To(MatchError(op.ErrAccessDenied))
	})

	Describe("the prefetch's head buffer", func() {
		It("does not go back to the free list when its read is abandoned to the context, and no later get is lent it", func(ctx SpecContext) {
			var head []byte
			pool := &radosclientfakes.FakePool{}
			pool.WithLocatorReturns(pool)
			pool.ReadStub = func(ctx context.Context, _ string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
				for _, step := range rop.Steps() {
					if rd, ok := step.(*radosclient.ReadStep); ok {
						head = rd.Buf
					}
				}
				<-ctx.Done()
				return 0, ctx.Err()
			}
			s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
			rctx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() {
				_, err := s2.PrefetchObject(rctx, plain, meta.ObjKey{Name: "k"})
				done <- err
			}()
			Eventually(pool.ReadCallCount).Should(Equal(1), "the prefetch's read is in flight")
			cancel()
			Eventually(done).Should(Receive(HaveOccurred()))
			Expect(head).To(HaveLen(4<<20), "the read went into a head buffer of rgw_max_chunk_size")
			Expect(s2.IdleBufsForTest(4<<20)).To(BeZero(), "the abandoned op may still fill the buffer, so it did not go back")
			Expect(s2.LentBufBytesForTest()).To(BeZero(), "and it is not counted as lent")
			next := s2.GetBufForTest(4 << 20)
			Expect(&(*next)[0]).NotTo(BeIdenticalTo(&head[0]), "a later get of 4 MiB is not lent the abandoned op's buffer")
		})

		It("is not counted as lent after its read panics, which the request's recovery survives", func(ctx SpecContext) {
			pool := &radosclientfakes.FakePool{}
			pool.WithLocatorReturns(pool)
			pool.ReadStub = func(context.Context, string, *radosclient.ReadOp, radosclient.OpFlags) (uint64, error) {
				panic("read")
			}
			s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
			Expect(func() {
				_, err := s2.PrefetchObject(ctx, plain, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
			}).To(PanicWith("read"))
			Expect(s2.LentBufBytesForTest()).To(BeZero())
			Expect(s2.IdleBufsForTest(4<<20)).To(BeZero(), "a buffer the panicking read may still fill does not go back")
		})
	})
})
