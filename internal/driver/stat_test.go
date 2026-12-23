package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/radosclientfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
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

// panicOnMessage is a log handler that panics with msg on the record that
// carries it, which injects a panic into the code that logs it, and passes
// any other record on to the handler it wraps.
type panicOnMessage struct {
	slog.Handler
	msg string
}

func (h panicOnMessage) Enabled(ctx context.Context, level slog.Level) bool {
	return level == slog.LevelDebug || h.Handler.Enabled(ctx, level)
}

func (h panicOnMessage) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == h.msg {
		panic(h.msg)
	}
	if !h.Handler.Enabled(ctx, r.Level) {
		return nil
	}
	return h.Handler.Handle(ctx, r)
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

var _ = Describe("StatObject and PrefetchObject", func() {
	const (
		store  = "ceph-objectstore"
		marker = "m1"
	)
	var (
		c     *fakerados.Cluster
		ids   rookZone
		s     *driver.Store
		plain *op.BucketRecord
		mtime time.Time
	)
	// head stores a head object in the data pool, attrs among its xattrs.
	head := func(oid string, data []byte, attrs map[string][]byte) {
		GinkgoHelper()
		c.Put(testDataPool, "", oid, data)
		maps.Copy(c.Object(testDataPool, "", oid).Xattrs, attrs)
	}
	open := func(ctx context.Context) *driver.Store {
		GinkgoHelper()
		opened, err := driver.Open(ctx, c, conf(map[string]string{"rgw_zone": store}), driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(opened.Close)
		return opened
	}
	BeforeEach(func(ctx SpecContext) {
		mtime = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
		c = driver.NewCluster()
		c.SetClock(func() time.Time { return mtime })
		c.RegisterClass("version", fakerados.VersionClass(), fakerados.VersionWriteMethods...)
		ids = seedRookZone(c, store, true)
		editRoot(c, meta.ZoneInfoOID(ids.zoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
			pi := z.PlacementPools["default-placement"]
			pi.StorageClasses["COLD"] = meta.ZoneStorageClass{DataPool: new(meta.ParsePool("cold.data"))}
			pi.StorageClasses["NO_POOL"] = meta.ZoneStorageClass{}
			z.PlacementPools["default-placement"] = pi
		})
		s = open(ctx)
		plain = &op.BucketRecord{Info: meta.BucketInfo{
			Bucket:        meta.BucketID{Name: "plain", Marker: marker, ID: marker},
			PlacementRule: meta.ParsePlacementRule("default-placement"),
		}}
	})

	It("answers Exists false and no error for a missing key, stat or prefetch", func(ctx SpecContext) {
		want := &op.ObjectState{Bucket: plain, Key: meta.ObjKey{Name: "nope"}}
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "nope"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st).To(Equal(want))
		st, err = s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "nope"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st).To(Equal(want))
	})

	It("decodes a head-only object: size, mtime, epoch, version, attrs, etag, write tag, class and content type, without data", func(ctx SpecContext) {
		head(marker+"_small.bin", bytes.Repeat([]byte{7}, 1024), map[string][]byte{
			meta.AttrETag:         []byte("0123456789abcdef0123456789abcdef\x00"),
			meta.AttrIDTag:        []byte("tx000...\x00"),
			meta.AttrContentType:  []byte("text/plain\x00\x00"),
			meta.AttrStorageClass: []byte("COLD"),
			meta.AttrACL:          {1, 2, 3},
			version.XattrName:     encode(meta.ObjVersion{Ver: 3, Tag: "vtag"}),
		})
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "small.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st).To(Equal(&op.ObjectState{
			Bucket: plain,
			Key:    meta.ObjKey{Name: "small.bin"},
			Exists: true,
			Size:   1024,
			Mtime:  mtime,
			Epoch:  1,
			Attrs: map[string][]byte{
				meta.AttrETag:         []byte("0123456789abcdef0123456789abcdef"),
				meta.AttrIDTag:        []byte("tx000...\x00"),
				meta.AttrContentType:  []byte("text/plain\x00\x00"),
				meta.AttrStorageClass: []byte("COLD"),
				meta.AttrACL:          {1, 2, 3},
			},
			ETag:         "0123456789abcdef0123456789abcdef",
			WriteTag:     "tx000...\x00",
			StorageClass: "COLD",
			ContentType:  "text/plain",
			Version:      meta.ObjVersion{Ver: 3, Tag: "vtag"},
		}), "rgw_filter_attrset keeps user.rgw. only; the etag loses its NUL in the attrs too; the idtag keeps its NUL")
	})

	DescribeTable("drops one trailing NUL from the etag, as get_obj_state_impl does",
		func(ctx SpecContext, stored, want string) {
			head(marker+"_e.bin", nil, map[string][]byte{meta.AttrETag: []byte(stored)})
			st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "e.bin"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.ETag).To(Equal(want))
			Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrETag, []byte(want)))
		},
		Entry("an etag written without one", "abc", "abc"),
		Entry("an etag written with one", "abc\x00", "abc"),
		Entry("an etag ending in two keeps the first", "abc\x00\x00", "abc\x00"),
		Entry("an empty etag", "", ""),
	)

	It("fails with radosgw's UnknownError when the head's version does not decode", func(ctx SpecContext) {
		head(marker+"_v.bin", nil, map[string][]byte{version.XattrName: {9}})
		_, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "v.bin"})
		Expect(err).To(MatchError(op.ErrUnknown), "read_version answers EIO (cls_version.cc:70-76), which rgw_http_s3_errors lacks")
	})

	It("prefetches the whole head when it is shorter than the chunk, and exactly the chunk otherwise", func(ctx SpecContext) {
		small := bytes.Repeat([]byte{1}, 1024)
		head(marker+"_small.bin", small, map[string][]byte{meta.AttrETag: []byte("e")})
		st, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "small.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Head).To(Equal(small))
		Expect(st.Size).To(BeEquivalentTo(1024), "the rest of the state is StatObject's")
		Expect(st.Version).To(BeZero(), "a head without a version reads as version zero")

		big := bytes.Repeat([]byte("0123456789abcdef"), (5<<20)/16)
		head(marker+"_big.bin", big, map[string][]byte{meta.AttrETag: []byte("e")})
		st, err = s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "big.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Head).To(Equal(big[:4<<20]))
	})

	It("hands out a prefetched head that later prefetches leave alone", func(ctx SpecContext) {
		head(marker+"_a.bin", []byte("aaaa"), nil)
		head(marker+"_b.bin", []byte("bb"), nil)
		head(marker+"_empty.bin", nil, nil)
		a, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "a.bin"})
		Expect(err).NotTo(HaveOccurred())
		for range 3 {
			_, err = s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "b.bin"})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(a.Head).To(Equal([]byte("aaaa")))
		empty, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "empty.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(empty.Head).To(BeEmpty())
		Expect(empty.Head).NotTo(BeNil(), "a prefetch of an empty head read it, which a stat's nil does not say")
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

	It("decodes a manifest, patches its head and takes the size from it; a manifest without an idtag keeps an empty write tag", func(ctx SpecContext) {
		m := meta.NewManifest()
		m.Obj = meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "large.bin"}}
		m.ObjSize, m.MaxHeadSize = 10<<20, 4<<20
		m.Prefix = ".abc_"
		m.Rules = map[uint64]meta.ManifestRule{0: {StartOfs: 4 << 20, StripeMaxSize: 4 << 20}}
		m.TailPlacement = meta.BucketPlacement{Bucket: plain.Info.Bucket, PlacementRule: plain.Info.PlacementRule}
		// stored with a stale head placement and size, as a manifest "broken
		// due to old bugs" would be
		m.HeadSize = 1
		m.HeadPlacementRule = meta.ParsePlacementRule("stale")
		head(marker+"_large.bin", make([]byte, 4<<20), map[string][]byte{meta.AttrETag: []byte("e"), meta.AttrManifest: encode(m)})
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Size).To(BeEquivalentTo(10<<20), "the manifest's obj_size, not the head's stat size")
		Expect(st.Manifest).NotTo(BeNil())
		Expect(st.Manifest.HeadSize).To(BeEquivalentTo(4<<20), "set_head patches head_size to the stat size")
		Expect(st.Manifest.HeadPlacementRule).To(Equal(plain.Info.PlacementRule), "and the head placement to the bucket's")
		Expect(st.Manifest.Obj).To(Equal(meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "large.bin"}}))
		Expect(st.Manifest.Prefix).To(Equal(".abc_"))
		Expect(st.WriteTag).To(BeEmpty())
	})

	It("points an explicit manifest's first piece at the head it read", func(ctx SpecContext) {
		obj := meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "old.bin"}}
		shadow := meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "old.bin.1", NS: meta.NSShadow}}
		m := meta.NewManifest()
		m.ExplicitObjs = true
		m.Obj, m.ObjSize, m.HeadSize = obj, 300, 1
		m.Objs = map[uint64]meta.ManifestPart{0: {Loc: shadow, Size: 1}, 100: {Loc: shadow, Size: 200}}
		head(marker+"_old.bin", make([]byte, 100), map[string][]byte{meta.AttrManifest: encode(m)})
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "old.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Manifest.Objs).To(Equal(map[uint64]meta.ManifestPart{0: {Loc: obj, Size: 100}, 100: {Loc: shadow, Size: 200}}))
		Expect(st.Size).To(BeEquivalentTo(300))
	})

	It("decodes compression info and refuses a corrupt one with UnknownError, radosgw's -EIO", func(ctx SpecContext) {
		ci := meta.NewCompressionInfo()
		ci.Type, ci.OrigSize = "zlib", 1<<20
		ci.Blocks = []meta.CompressionBlock{{OldOfs: 0, NewOfs: 0, Len: 100}}
		head(marker+"_c.bin", make([]byte, 100), map[string][]byte{meta.AttrETag: []byte("e"), meta.AttrCompression: encode(ci)})
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "c.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Compression).To(Equal(&ci))
		Expect(st.Size).To(BeEquivalentTo(100), "Size stays the stored size; the op reports orig_size")

		head(marker+"_bad.bin", make([]byte, 100), map[string][]byte{meta.AttrETag: []byte("e"), meta.AttrCompression: {0xff, 0xff}})
		_, err = s.StatObject(ctx, plain, meta.ObjKey{Name: "bad.bin"})
		Expect(err).To(MatchError(op.ErrUnknown))
		Expect(err).To(MatchError(ContainSubstring("plain/bad.bin")))
	})

	DescribeTable("decodes user.rgw.cksum into Checksum, and one it cannot read as none, failing neither the stat nor the prefetch",
		func(ctx SpecContext, attr []byte, want *cksum.Cksum) {
			head(marker+"_ck.bin", []byte("x"), map[string][]byte{meta.AttrETag: []byte("e"), meta.AttrCksum: attr})
			st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "ck.bin"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Checksum).To(Equal(want), "the stat")
			Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrCksum, attr), "the attr stays among the attrs")
			st, err = s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "ck.bin"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Checksum).To(Equal(want), "the prefetch")
		},
		Entry("a version 2 record", cksumRecord(cksum.CRC32, be32(0xcbf43926), cksum.FlagFullObject),
			&cksum.Cksum{Type: cksum.CRC32, Digest: be32(0xcbf43926), Flags: cksum.FlagFullObject}),
		Entry("a version 1 record, which has no flags and decodes with 0, as Cksum::decode reads it",
			slices.Concat([]byte{1, 1, 8, 0, 0, 0, 1, 0, 4, 0}, be32(0xcbf43926)),
			&cksum.Cksum{Type: cksum.CRC32, Digest: be32(0xcbf43926)}),
		Entry("a record with a byte past it, which radosgw's checksum-mode GET asserts on and its other readers leave unread",
			slices.Concat(cksumRecord(cksum.SHA1, make([]byte, 20), 0), []byte{0x99}), nil),
		Entry("a type-9 record, which a v20.2.4 radosgw would look up past its table", cksumRecord(9, make([]byte, 16), 0), nil),
		Entry("a truncated record", cksumRecord(cksum.CRC32, be32(0xcbf43926), 0)[:12], nil),
	)

	It("logs at debug level a user.rgw.cksum it reads as none, naming the object and the decode error", func(ctx SpecContext) {
		var logs bytes.Buffer
		DeferCleanup(driver.CaptureDebugLog(&logs))
		head(marker+"_ck.bin", []byte("x"), map[string][]byte{meta.AttrETag: []byte("e"), meta.AttrCksum: cksumRecord(9, make([]byte, 16), 0)})
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "ck.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Checksum).To(BeNil())
		Expect(logs.String()).To(MatchRegexp(`"level":"DEBUG","msg":"[^"]*checksum[^"]*","bucket":"plain","key":"ck.bin","error":"[^"]*type 9 has no id[^"]*"`))
	})

	It("refuses a corrupt manifest with UnknownError, radosgw's -EIO", func(ctx SpecContext) {
		head(marker+"_bad.bin", nil, map[string][]byte{meta.AttrManifest: {0x01}})
		_, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "bad.bin"})
		Expect(err).To(MatchError(op.ErrUnknown))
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

		Describe("served from the buffer", func() {
			// stored puts a head of n bytes at key k and returns them.
			stored := func(k string, n int) []byte {
				GinkgoHelper()
				data := mibPattern((n + 1<<20 - 1) >> 20)[:n]
				head(marker+"_"+k, data, map[string][]byte{meta.AttrETag: []byte("e")})
				return data
			}
			prefetch := func(ctx context.Context, k string) *op.ObjectState {
				GinkgoHelper()
				st, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: k})
				Expect(err).NotTo(HaveOccurred())
				return st
			}
			held := func() int64 { return s.MemoryBudgetStats().PrefetchHeld }

			DescribeTable("serves a head above half the read request size from its buffer, the state owning it, and copies a shorter one",
				func(ctx SpecContext, n int, served bool) {
					data := stored("k", n)
					st := prefetch(ctx, "k")
					Expect(st.Head).To(Equal(data[:min(n, 4<<20)]))
					if served {
						Expect(s.LentBufBytesForTest()).To(BeEquivalentTo(4<<20), "the state holds the buffer")
						Expect(s.IdleBufsForTest(4 << 20)).To(BeZero())
					} else {
						Expect(s.LentBufBytesForTest()).To(BeZero(), "a copied head holds no buffer")
						Expect(s.IdleBufsForTest(4<<20)).To(Equal(1), "it went back as the prefetch returned")
					}
				},
				Entry("a head of 4 KiB is copied", 4<<10, false),
				Entry("a head of exactly half the request size is copied", 2<<20, false),
				Entry("a head of one byte more is served from the buffer", 2<<20+1, true),
				Entry("a head of a whole chunk and more is served from the buffer", 5<<20, true),
			)

			It("gives the buffer back, once, when the state is released, and drops the head with it", func(ctx SpecContext) {
				stored("k", 5<<20)
				st := prefetch(ctx, "k")
				served := &st.Head[0]
				Expect(held()).To(BeEquivalentTo(4 << 20))

				st.ReleaseHead()
				Expect(st.Head).To(BeNil())
				Expect(s.LentBufBytesForTest()).To(BeZero())
				Expect(s.IdleBufsForTest(4 << 20)).To(Equal(1))
				Expect(held()).To(BeZero(), "the budget's share went with it")

				st.ReleaseHead()
				st.HeadRelease()
				Expect(s.IdleBufsForTest(4<<20)).To(Equal(1), "a second release puts nothing back")
				a, b := s.GetBufForTest(4<<20), s.GetBufForTest(4<<20)
				Expect(&(*a)[0]).To(BeIdenticalTo(served), "the buffer the head was served from, with no copy of it made")
				Expect(b).NotTo(BeIdenticalTo(a), "and it is on the list once")
			})

			It("keeps the buffer past the end of the request's context, which a copy that outlives its client still reads", func(ctx SpecContext) {
				data := stored("k", 5<<20)
				reqCtx, end := context.WithCancel(ctx)
				st := prefetch(reqCtx, "k")
				end()
				Eventually(held).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeZero(), "the budget's share goes back with the context")
				Consistently(s.LentBufBytesForTest).WithTimeout(100*time.Millisecond).WithPolling(10*time.Millisecond).Should(BeEquivalentTo(4<<20),
					"the buffer does not")
				Expect(s.IdleBufsForTest(4 << 20)).To(BeZero())
				Expect(st.Head).To(Equal(data[:4<<20]))
				st.ReleaseHead()
				Expect(s.LentBufBytesForTest()).To(BeZero())
				Expect(held()).To(BeZero(), "the share was given back once")
			})

			It("holds the buffer's whole share for a head shorter than the buffer, and a copied head's length alone", func(ctx SpecContext) {
				stored("long", 3<<20)
				stored("short", 4<<10)
				long := prefetch(ctx, "long")
				Expect(held()).To(BeEquivalentTo(4<<20), "the buffer is held whole")
				short := prefetch(ctx, "short")
				Expect(held()).To(BeEquivalentTo(4<<20 + 4<<10))
				long.ReleaseHead()
				Expect(held()).To(BeEquivalentTo(4 << 10))
				short.ReleaseHead()
				Expect(held()).To(BeZero())
			})

			It("leaves nothing of a released state to see through the buffer when the free list lends it again", func(ctx SpecContext) {
				stored("a", 5<<20)
				other := bytes.Repeat([]byte("other request"), (3<<20)/13)
				head(marker+"_b", other, nil)
				a := prefetch(ctx, "a")
				stale := a.Head
				a.ReleaseHead()
				for i := range stale {
					stale[i] = 0xFF
				}
				b := prefetch(ctx, "b")
				Expect(&b.Head[0]).To(BeIdenticalTo(&stale[0]), "the second request was lent the first's buffer")
				Expect(b.Head).To(Equal(other))
				Expect(a.Head).To(BeNil(), "the first state has no view of it")
			})

			It("lends the buffers of two live states apart", func(ctx SpecContext) {
				first, second := stored("a", 5<<20), stored("b", 6<<20)
				a, b := prefetch(ctx, "a"), prefetch(ctx, "b")
				Expect(&a.Head[0]).NotTo(BeIdenticalTo(&b.Head[0]))
				a.ReleaseHead()
				again := prefetch(ctx, "a")
				Expect(b.Head).To(Equal(second[:4<<20]), "a release and a draw leave the other state's head alone")
				Expect(again.Head).To(Equal(first[:4<<20]))
			})

			It("gives the buffer back when the state is discarded before anyone has seen it", func(ctx SpecContext) {
				head(marker+"_bad", mibPattern(5), map[string][]byte{meta.AttrCompression: {1}})
				_, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "bad"})
				Expect(err).To(MatchError(op.ErrUnknown))
				Expect(s.LentBufBytesForTest()).To(BeZero())
				Expect(s.IdleBufsForTest(4 << 20)).To(Equal(1))
				Expect(held()).To(BeZero())
			})

			It("takes the buffer out of the lent bytes without reusing it on ForgetHead, and a later release puts nothing back", func(ctx SpecContext) {
				data := stored("k", 5<<20)
				st := prefetch(ctx, "k")
				st.ForgetHead()
				Expect(s.LentBufBytesForTest()).To(BeZero())
				Expect(s.IdleBufsForTest(4<<20)).To(BeZero(), "forgotten, not put back")
				Expect(st.Head).To(Equal(data[:4<<20]), "ForgetHead leaves Head to a goroutine that may still read it")
				st.ReleaseHead()
				Expect(s.LentBufBytesForTest()).To(BeZero(), "the buffer left the lent bytes once")
				Expect(s.IdleBufsForTest(4<<20)).To(BeZero(), "and was never put back")
			})

			It("forgets nothing once the state is released", func(ctx SpecContext) {
				stored("k", 5<<20)
				st := prefetch(ctx, "k")
				st.ReleaseHead()
				st.ForgetHead()
				Expect(s.LentBufBytesForTest()).To(BeZero(), "the buffer left the lent bytes once")
				Expect(s.IdleBufsForTest(4<<20)).To(Equal(1), "and is on the list once")
			})

			It("forgets the buffer of a state that never left statHead when decoding it panics", func(ctx SpecContext) {
				const msg = "the stored checksum does not decode; the object shows none"
				head(marker+"_k", mibPattern(5), map[string][]byte{meta.AttrCksum: {0xff}})
				old := slog.Default()
				slog.SetDefault(slog.New(panicOnMessage{Handler: old.Handler(), msg: msg}))
				DeferCleanup(slog.SetDefault, old)
				Expect(func() {
					_, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "k"})
					Expect(err).NotTo(HaveOccurred())
				}).To(PanicWith(msg))
				Expect(s.LentBufBytesForTest()).To(BeZero(), "no one holds the state, so the buffer is no longer counted lent")
				Expect(s.IdleBufsForTest(4<<20)).To(BeZero(), "and is not put back, for the panic may have left it half read")
			})
		})
	})

	Describe("dataPool", func() {
		DescribeTable("resolves the head pool with radosgw's fallbacks",
			func(rule, explicit, want string) {
				b := plain.Info.Bucket
				b.ExplicitPlacement.DataPool = meta.ParsePool(explicit)
				pool, ok := s.DataPoolForTest(meta.ParsePlacementRule(rule), b)
				Expect(ok).To(BeTrue(), "rule %q", rule)
				Expect(pool).To(Equal(meta.ParsePool(want)), "rule %q", rule)
			},
			Entry("the STANDARD class of the rule", "default-placement", "", testDataPool),
			Entry("an explicit placement wins", "default-placement", "legacy.pool", "legacy.pool"),
			Entry("a class with its own pool", "default-placement/COLD", "", "cold.data"),
			Entry("a class the zone no longer has falls back to STANDARD's pool", "default-placement/GONE", "", testDataPool),
			Entry("a class without a pool takes STANDARD's (docs/differences.md)", "default-placement/NO_POOL", "", testDataPool),
			Entry("an empty rule falls back to the zonegroup default placement", "", "", testDataPool),
			Entry("a rule naming no placement of the zone falls back to the default", "nope/COLD", "", testDataPool),
		)

		It("takes the default placement's class, not the rule's, on a fallback", func(ctx SpecContext) {
			editRoot(c, meta.PeriodOID(ids.periodID, 1), meta.DecodePeriod, func(p *meta.Period) {
				zg := p.PeriodMap.ZoneGroups[ids.zgID]
				zg.DefaultPlacement.StorageClass = "COLD"
				p.PeriodMap.ZoneGroups[ids.zgID] = zg
			})
			pool, ok := open(ctx).DataPoolForTest(meta.ParsePlacementRule("nope"), plain.Info.Bucket)
			Expect([]any{pool, ok}).To(Equal([]any{meta.ParsePool("cold.data"), true}))
		})

		It("fails the stat with UnknownError, the head-object helpers' -EIO, when even the default placement is unknown to the zone", func(ctx SpecContext) {
			editRoot(c, meta.PeriodOID(ids.periodID, 1), meta.DecodePeriod, func(p *meta.Period) {
				zg := p.PeriodMap.ZoneGroups[ids.zgID]
				zg.DefaultPlacement = meta.PlacementRule{Name: "gone"}
				p.PeriodMap.ZoneGroups[ids.zgID] = zg
			})
			s2 := open(ctx)
			pool, ok := s2.DataPoolForTest(meta.ParsePlacementRule("nope"), plain.Info.Bucket)
			Expect([]any{pool, ok}).To(Equal([]any{meta.Pool{}, false}))
			lost := &op.BucketRecord{Info: meta.BucketInfo{Bucket: plain.Info.Bucket, PlacementRule: meta.ParsePlacementRule("nope")}}
			_, err := s2.StatObject(ctx, lost, meta.ObjKey{Name: "k"})
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(err).To(MatchError(ContainSubstring(`no data pool for placement "nope"`)))
		})

		It("fails the stat with InvalidArgument when the placement's STANDARD class has no pool, as librados refuses an empty pool name", func(ctx SpecContext) {
			editRoot(c, meta.ZoneInfoOID(ids.zoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
				pi := z.PlacementPools["default-placement"]
				pi.StorageClasses[meta.StorageClassStandard] = meta.ZoneStorageClass{}
				z.PlacementPools["default-placement"] = pi
			})
			s2 := open(ctx)
			pool, ok := s2.DataPoolForTest(plain.Info.PlacementRule, plain.Info.Bucket)
			Expect([]any{pool, ok}).To(Equal([]any{meta.Pool{}, true}))
			_, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "k"})
			Expect(err).To(MatchError(op.ErrInvalidArgument))
			Expect(err).To(MatchError(ContainSubstring(`placement "default-placement" of bucket plain has no name`)))
		})

		It("stats an object in a data pool that does not exist as absent, as radosgw's stat after it creates the pool", func(ctx SpecContext) {
			c.FailPool(testDataPool)
			want := &op.ObjectState{Bucket: plain, Key: meta.ObjKey{Name: "k"}}
			st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "k"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st).To(Equal(want))
			st, err = s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "k"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st).To(Equal(want))
		})
	})
})

var _ = Describe("the read options", func() {
	var c *fakerados.Cluster
	BeforeEach(func() {
		c = driver.NewCluster()
		seedRookZone(c, "ceph-objectstore", true)
	})

	DescribeTable("refuse to open on a zero chunk or request size or a window below one request, naming the values",
		func(ctx SpecContext, option, value, wantInMsg string) {
			_, err := driver.Open(ctx, c, conf(map[string]string{"rgw_zone": "ceph-objectstore", option: value}), driver.Options{})
			Expect(err).To(MatchError(ContainSubstring(wantInMsg)))
		},
		Entry("a zero chunk", "rgw_max_chunk_size", "0", "rgw_max_chunk_size 0,"),
		Entry("a zero request size", "rgw_get_obj_max_req_size", "0", "rgw_get_obj_max_req_size 0,"),
		Entry("a window below one request", "rgw_get_obj_window_size", "1048576", "rgw_get_obj_window_size 1048576:"),
	)

	It("fails to open naming a read option that does not parse", func(ctx SpecContext) {
		_, err := driver.Open(ctx, c, conf(map[string]string{"rgw_zone": "ceph-objectstore", "rgw_get_obj_window_size": "lots"}), driver.Options{})
		Expect(err).To(MatchError(ContainSubstring("rgw_get_obj_window_size")))
	})
})
