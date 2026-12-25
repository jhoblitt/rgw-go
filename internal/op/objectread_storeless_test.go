package op_test

import (
	"bytes"
	"context"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

func encodedTags(s tags.Set) []byte {
	e := denc.NewEncoder()
	s.Encode(e, denc.Squid)
	return e.Bytes()
}

func encodedPolicy(p acl.Policy) []byte {
	e := denc.NewEncoder()
	p.Encode(e, denc.Squid)
	return e.Bytes()
}

// objectReadFixture is the store the object read specs run on: alice's bucket
// "plain", whose ACL names her "Alice", holding "small", 1024 bytes under the
// same ACL. Over generated fakes it holds no object, and store is nil.
type objectReadFixture struct {
	store fixtureStore
	env   *op.Env
	alice op.Identity
	rec   *op.BucketRecord
}

// newFakeObjectRead is an objectReadFixture over generated fakes.
func newFakeObjectRead() *objectReadFixture {
	w := newFakeFixture()
	w.env.Conf = objectReadConf()
	return &objectReadFixture{env: w.env, alice: w.alice, rec: w.rec}
}

func objectReadConf() *cephconf.Options {
	return cephconf.NewOptions(cephconf.MapGetter{"rgw_ignore_get_invalid_range": "false", "rgw_crypt_require_ssl": "true"})
}

func (f *objectReadFixture) req(key string) *op.Request {
	return &op.Request{Method: http.MethodGet, Bucket: "plain", Object: meta.ObjKey{Name: key}, Identity: f.alice, Env: f.env, Header: http.Header{}, Query: url.Values{}}
}

var _ = Describe("GetObjectTagging", func() {
	It("is radosgw's get_obj_tags, a read", storeless.Spec, func() {
		o := &op.GetObjectTagging{}
		Expect(o.Name()).To(Equal("get_obj_tags"))
		Expect(o.OpMask()).To(Equal(op.OpTypeRead))
	})
})

var _ = Describe("GetObjectACL", func() {
	It("is radosgw's get_acls, a read", storeless.Spec, func() {
		o := &op.GetObjectACL{}
		Expect(o.Name()).To(Equal("get_acls"))
		Expect(o.OpMask()).To(Equal(op.OpTypeRead))
	})
})

// captureLogs sends slog's default logger to a buffer until the spec ends.
// slog.SetDefault also points the log package's output at the new handler,
// and restoring the old default logger leaves it there, so the cleanup puts
// log's writer and flags back too.
func captureLogs() *bytes.Buffer {
	var buf bytes.Buffer
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	DeferCleanup(func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	return &buf
}

const noObjectACL = "couldn't find acl header for object, generating default"

var _ = Describe("ObjectACLFor", func() {
	var (
		bucket *op.BucketRecord
		st     *op.ObjectState
		alice  meta.Owner
	)

	BeforeEach(func() {
		alice = meta.UserOwner(meta.UserID{ID: "alice"})
		bucket = &op.BucketRecord{Info: meta.NewBucketInfo(), Attrs: map[string][]byte{
			meta.AttrACL: encodedPolicy(acl.DefaultPolicy(alice, "Alice")),
		}}
		bucket.Info.Bucket.Name = "b"
		bucket.Info.Owner = meta.UserOwner(meta.UserID{ID: "carol"})
		st = &op.ObjectState{Key: meta.ObjKey{Name: "o"}, Exists: true, Attrs: map[string][]byte{}}
	})

	It("is the head's stored ACL, leaving the bucket's unread", func(ctx SpecContext) {
		stored := acl.DefaultPolicy(meta.UserOwner(meta.UserID{ID: "dave"}), "Dave")
		st.Attrs[meta.AttrACL] = encodedPolicy(stored)
		bucket.Attrs[meta.AttrACL] = []byte{0xff}
		Expect(op.ObjectACLFor(ctx, st, bucket)).To(Equal(stored))
	})

	It("is FULL_CONTROL to the owner the bucket's ACL names, under its display name, for a head without one", func(ctx SpecContext) {
		Expect(op.ObjectACLFor(ctx, st, bucket)).To(Equal(acl.DefaultPolicy(alice, "Alice")))
	})

	It("answers UnknownError for an ACL that does not decode, and NoSuchKey for a missing object", func(ctx SpecContext) {
		st.Attrs[meta.AttrACL] = []byte{0xff}
		_, err := op.ObjectACLFor(ctx, st, bucket)
		Expect(err).To(MatchError(op.ErrUnknown))
		_, err = op.ObjectACLFor(ctx, nil, bucket)
		Expect(err).To(MatchError(op.ErrNoSuchKey), "nil state")
		st.Exists = false
		_, err = op.ObjectACLFor(ctx, st, bucket)
		Expect(err).To(MatchError(op.ErrNoSuchKey), "not existing")
	})

	It("warns about a head without an ACL once per state", func(ctx SpecContext) {
		logs := captureLogs()
		for range 2 {
			_, err := op.ObjectACLFor(ctx, st, bucket)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(strings.Count(logs.String(), noObjectACL)).To(Equal(1), logs.String())
		other := &op.ObjectState{Key: meta.ObjKey{Name: "o"}, Exists: true}
		_, err := op.ObjectACLFor(ctx, other, bucket)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Count(logs.String(), noObjectACL)).To(Equal(2), "another request's state")
	})
})

var _ = Describe("BucketACLFor", func() {
	owner := func() meta.Owner { return meta.UserOwner(meta.UserID{Tenant: "t", ID: "carol"}) }
	rec := func(attrs map[string][]byte) *op.BucketRecord {
		r := &op.BucketRecord{Info: meta.NewBucketInfo(), Attrs: attrs}
		r.Info.Owner = owner()
		r.Info.Bucket.Name = "b"
		return r
	}
	It("is the bucket's stored ACL", func(ctx SpecContext) {
		stored := acl.DefaultPolicy(meta.UserOwner(meta.UserID{ID: "dave"}), "Dave")
		p, err := op.BucketACLFor(ctx, rec(map[string][]byte{meta.AttrACL: encodedPolicy(stored)}))
		Expect(err).NotTo(HaveOccurred())
		Expect(p).To(Equal(stored))
	})
	It("is FULL_CONTROL to the bucket's owner, with no display name, when the bucket has no ACL", func(ctx SpecContext) {
		p, err := op.BucketACLFor(ctx, rec(nil))
		Expect(err).NotTo(HaveOccurred())
		Expect(p).To(Equal(acl.DefaultPolicy(owner(), "")))
	})
	It("answers UnknownError, radosgw's -EIO, for an ACL that does not decode", func(ctx SpecContext) {
		_, err := op.BucketACLFor(ctx, rec(map[string][]byte{meta.AttrACL: {}}))
		Expect(err).To(MatchError(op.ErrUnknown))
	})
})

var _ = Describe("GetObjectAttributes", func() {
	var f *objectReadFixture
	BeforeEach(func() { f = newFakeObjectRead() })

	It("is radosgw's get_obj_attrs, a read, first authorizing GetObject for the instance asked for", storeless.Spec, func() {
		o := &op.GetObjectAttributes{}
		Expect(o.Name()).To(Equal("get_obj_attrs"))
		Expect(o.OpMask()).To(Equal(op.OpTypeRead))
		Expect(o.Action()).To(Equal(policy.S3GetObject))
		o.Versioned = true
		Expect(o.Action()).To(Equal(policy.S3GetObjectVersion))
	})
	DescribeTable("ParseObjectAttrs is recognize_attrs", storeless.Spec,
		func(h string, want op.ObjectAttrs) { Expect(op.ParseObjectAttrs(h)).To(Equal(want)) },
		Entry("all five, in any case", "ETag,Checksum,objectparts,STORAGECLASS,ObjectSize",
			op.AttrETag|op.AttrChecksum|op.AttrObjectParts|op.AttrStorageClass|op.AttrObjectSize),
		Entry("an unknown name is ignored", "ETag,Bogus", op.AttrETag),
		Entry("empty items are skipped", ",,ObjectSize,,", op.AttrObjectSize),
		Entry("whitespace around a name is not trimmed", "ETag, ObjectSize", op.AttrETag),
		Entry("only ASCII letters fold, as in the C locale", "objectſize", op.ObjectAttrs(0)),
		Entry("empty", "", op.ObjectAttrs(0)),
	)

	Describe("on a fake store", func() {
		const prefix = "multipart.bin.2~vXcCS0UgSATwQOecOwRkZrWyEyux7jO"
		var objects *opfakes.FakeObjectStore
		BeforeEach(func() {
			objects = &opfakes.FakeObjectStore{}
			f.env.Objects = objects
		})
		mpHead := func() *op.ObjectState {
			m := decodeGoldenManifest("squid-multipart")
			return &op.ObjectState{Exists: true, Size: m.ObjSize, Manifest: &m, ETag: "mp-3", Key: meta.ObjKey{Name: "k"}, Attrs: map[string][]byte{meta.AttrETag: []byte("mp-3")}}
		}
		// partHead is a part head as radosgw writes it: no manifest of its
		// own, and its first stripe's worth of data.
		partHead := func() *op.ObjectState {
			return &op.ObjectState{Exists: true, Size: 4 << 20, Attrs: map[string][]byte{}}
		}
		// serve answers the head with head and each later stat with the next
		// of parts, then runs o on "k".
		serve := func(ctx context.Context, o *op.GetObjectAttributes, head *op.ObjectState, parts ...*op.ObjectState) error {
			objects.StatObjectReturnsOnCall(0, head, nil)
			for i, p := range parts {
				objects.StatObjectReturnsOnCall(i+1, p, nil)
			}
			return op.Run(ctx, o, f.req("k"))
		}
		statKeys := func() []string {
			var keys []string
			for i := 1; i < objects.StatObjectCallCount(); i++ {
				_, _, key := objects.StatObjectArgsForCall(i)
				keys = append(keys, key.NS+"/"+key.Name)
			}
			return keys
		}

		It("lists a multipart object's parts, stating each part head and sizing it from the manifest", func(ctx SpecContext) {
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			Expect(serve(ctx, o, mpHead(), partHead(), partHead(), partHead())).To(Succeed())
			Expect(*o.PartsCount).To(Equal(3), "counted on Squid too")
			Expect(o.Parts).To(Equal([]op.ObjectPart{{Number: 1, Size: 8 << 20}, {Number: 2, Size: 8 << 20}, {Number: 3, Size: 4 << 20}}))
			Expect(o.PartsTruncated).To(BeFalse())
			Expect(o.NextPartMarker).To(Equal(3))
			Expect(objects.PrefetchObjectCallCount()).To(BeZero())
			Expect(objects.ReadObjectCallCount()).To(BeZero(), "no data is read")
			Expect(statKeys()).To(Equal([]string{"multipart/" + prefix + ".1", "multipart/" + prefix + ".2", "multipart/" + prefix + ".3"}))
			_, rec, _ := objects.StatObjectArgsForCall(1)
			Expect(rec.Info.Bucket.ID).To(Equal("e7bceed5-d2a6-4b0b-b484-cac20e0beb53.4156.1"), "a copy's parts live in its source bucket")
			Expect(rec.Info.PlacementRule).To(Equal(f.rec.Info.PlacementRule), "under the request bucket's placement")
		})
		It("gives each part its own head's checksum, and none to a part whose head has none", func(ctx SpecContext) {
			var parts []*op.ObjectState
			for _, c := range []*cksum.Cksum{
				{Type: cksum.CRC32C, Digest: []byte{1, 2, 3, 4}, Flags: cksum.FlagFullObject},
				nil,
				{Type: cksum.CRC32C, Digest: []byte{5, 6, 7, 8}, Flags: cksum.FlagFullObject},
			} {
				p := partHead()
				p.Checksum = c
				parts = append(parts, p)
			}
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			Expect(serve(ctx, o, mpHead(), parts...)).To(Succeed())
			Expect(o.Parts).To(HaveExactElements(
				HaveField("Checksum", Equal(parts[0].Checksum)),
				HaveField("Checksum", BeNil()),
				HaveField("Checksum", Equal(parts[2].Checksum)),
			), "never the part's before it")
		})
		It("shows no part checksum of type none, as radosgw's ObjectParts skips one", func(ctx SpecContext) {
			none := partHead()
			none.Checksum = &cksum.Cksum{Flags: cksum.FlagV2}
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			Expect(serve(ctx, o, mpHead(), none, partHead(), partHead())).To(Succeed())
			Expect(o.Parts).To(HaveLen(3))
			Expect(o.Parts[0].Checksum).To(BeNil())
		})
		DescribeTable("reports the object's checksum, when Checksum is asked for, by the GET's whole-object rules, never reading x-amz-checksum-mode",
			func(ctx SpecContext, requested op.ObjectAttrs, multipart bool, c *cksum.Cksum, want *op.ReadChecksum) {
				head := &op.ObjectState{Exists: true, Size: 10, Key: meta.ObjKey{Name: "k"}, Attrs: map[string][]byte{}}
				if multipart {
					head = mpHead()
				}
				head.Checksum = c
				o := &op.GetObjectAttributes{Requested: requested}
				o.ChecksumMode = "enabled"
				Expect(serve(ctx, o, head)).To(Succeed())
				Expect(o.Checksum).To(Equal(want))
			},
			Entry("a multipart object's composite, with its parts count, on Squid too", op.AttrChecksum, true,
				&cksum.Cksum{Type: cksum.SHA1, Digest: make([]byte, 20), Flags: cksum.FlagV2 | cksum.FlagCombined | cksum.FlagComposite},
				&op.ReadChecksum{Type: cksum.SHA1, Value: "AAAAAAAAAAAAAAAAAAAAAAAAAAA=-3", ChecksumType: cksum.CompositeType}),
			Entry("a multipart object's combined CRC, bare", op.AttrChecksum, true,
				&cksum.Cksum{Type: cksum.CRC32, Digest: []byte{1, 2, 3, 4}, Flags: cksum.FlagV2 | cksum.FlagCombined | cksum.FlagFullObject},
				&op.ReadChecksum{Type: cksum.CRC32, Value: "AQIDBA==", ChecksumType: cksum.FullObjectType}),
			Entry("a PutObject's record", op.AttrChecksum, false,
				&cksum.Cksum{Type: cksum.CRC32, Digest: []byte{1, 2, 3, 4}},
				&op.ReadChecksum{Type: cksum.CRC32, Value: "AQIDBA==", ChecksumType: cksum.FullObjectType}),
			Entry("a composite on an object without parts, which shows nothing", op.AttrChecksum, false,
				&cksum.Cksum{Type: cksum.SHA1, Digest: make([]byte, 20), Flags: cksum.FlagV2 | cksum.FlagCombined | cksum.FlagComposite},
				(*op.ReadChecksum)(nil)),
			Entry("Checksum not asked for", op.AttrETag|op.AttrObjectSize, true,
				&cksum.Cksum{Type: cksum.CRC32, Digest: []byte{1, 2, 3, 4}, Flags: cksum.FlagV2 | cksum.FlagCombined | cksum.FlagFullObject},
				(*op.ReadChecksum)(nil)),
		)
		It("lists nothing, and reads no part head, unless ObjectParts is asked for", func(ctx SpecContext) {
			o := &op.GetObjectAttributes{Requested: op.AttrETag | op.AttrObjectSize}
			Expect(serve(ctx, o, mpHead())).To(Succeed())
			Expect(*o.PartsCount).To(Equal(3))
			Expect(o.Parts).To(BeEmpty())
			Expect(objects.StatObjectCallCount()).To(Equal(1))
		})
		DescribeTable("pages as list_parts does",
			func(ctx SpecContext, maxParts, marker *int, want []int, truncated bool, next int) {
				o := &op.GetObjectAttributes{Requested: op.AttrObjectParts, MaxParts: maxParts, PartMarker: marker}
				Expect(serve(ctx, o, mpHead(), partHead(), partHead(), partHead())).To(Succeed())
				got := make([]int, 0, len(o.Parts))
				for _, p := range o.Parts {
					got = append(got, p.Number)
				}
				Expect(got).To(Equal(want))
				Expect(o.PartsTruncated).To(Equal(truncated))
				Expect(o.NextPartMarker).To(Equal(next))
				Expect(objects.StatObjectCallCount()).To(Equal(1+len(want)), "a part head is read only for a part listed")
			},
			Entry("max-parts 2", new(2), nil, []int{1, 2}, true, 2),
			Entry("after part 1", nil, new(1), []int{2, 3}, false, 3),
			Entry("one part after part 2, which is the last: not truncated", new(1), new(2), []int{3}, false, 3),
			Entry("a marker at the count lists nothing", nil, new(3), []int{}, false, 3),
			Entry("a negative marker names no part", nil, new(-1), []int{}, false, -1),
			Entry("max-parts 0 truncates at the first part, resuming at the marker", new(0), new(1), []int{}, true, 1),
		)
		It("counts and pages an object whose part numbers skip one as list_parts does", func(ctx SpecContext) {
			gapped := func() *op.ObjectState {
				m := meta.NewManifest()
				m.Obj = meta.Obj{Bucket: f.rec.Info.Bucket, Key: meta.ObjKey{Name: "k"}}
				m.ObjSize, m.Prefix = 16<<20, "p"
				m.Rules = map[uint64]meta.ManifestRule{
					0:       {StartPartNum: 1, PartSize: 8 << 20, StripeMaxSize: 4 << 20},
					8 << 20: {StartPartNum: 3, StartOfs: 8 << 20, PartSize: 8 << 20, StripeMaxSize: 4 << 20},
				}
				return &op.ObjectState{Exists: true, Size: m.ObjSize, Manifest: &m, Attrs: map[string][]byte{}}
			}
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			Expect(serve(ctx, o, gapped(), partHead(), partHead())).To(Succeed())
			Expect(*o.PartsCount).To(Equal(3), "the count is the last part's number")
			Expect(o.Parts).To(Equal([]op.ObjectPart{{Number: 1, Size: 8 << 20}, {Number: 3, Size: 8 << 20}}))
			Expect(o.NextPartMarker).To(Equal(2), "two parts listed after marker 0")

			objects = &opfakes.FakeObjectStore{}
			f.env.Objects = objects
			o = &op.GetObjectAttributes{Requested: op.AttrObjectParts, PartMarker: new(1)}
			Expect(serve(ctx, o, gapped())).To(Succeed())
			Expect(o.Parts).To(BeEmpty(), "there is no part 2 to resume at")
			Expect(o.PartsTruncated).To(BeFalse())
		})
		It("lists the one part of a single-part upload, whose rule has no part size", func(ctx SpecContext) {
			m := meta.NewManifest()
			m.Obj = meta.Obj{Bucket: f.rec.Info.Bucket, Key: meta.ObjKey{Name: "k"}}
			m.ObjSize, m.Prefix = 10<<20, "p"
			m.Rules = map[uint64]meta.ManifestRule{0: {StartPartNum: 1, StripeMaxSize: 4 << 20}}
			head := &op.ObjectState{Exists: true, Size: m.ObjSize, Manifest: &m, Attrs: map[string][]byte{}}
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			Expect(serve(ctx, o, head, partHead())).To(Succeed())
			Expect(*o.PartsCount).To(Equal(1))
			Expect(o.Parts).To(Equal([]op.ObjectPart{{Number: 1, Size: 10 << 20}}))
			Expect(statKeys()).To(Equal([]string{"multipart/p.1"}))
		})
		It("sizes a compressed object's parts from their heads' compression info", func(ctx SpecContext) {
			head := mpHead()
			head.Compression = &meta.CompressionInfo{Type: "zlib", OrigSize: 60 << 20, Blocks: []meta.CompressionBlock{{Len: 1}}}
			var parts []*op.ObjectState
			for i, typ := range []string{"zlib", "zlib", "none"} {
				p := partHead()
				p.Compression = &meta.CompressionInfo{Type: typ, OrigSize: uint64(i+1) * 10 << 20, Blocks: []meta.CompressionBlock{{Len: 1}}}
				parts = append(parts, p)
			}
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts | op.AttrObjectSize}
			Expect(serve(ctx, o, head, parts...)).To(Succeed())
			Expect(o.ObjSize).To(BeEquivalentTo(60 << 20))
			Expect(o.Parts).To(Equal([]op.ObjectPart{{Number: 1, Size: 10 << 20}, {Number: 2, Size: 20 << 20}, {Number: 3, Size: 30 << 20}}),
				"accounted_size is orig_size whatever the compression type")
		})
		It("sizes a part whose head has a manifest of its own by that manifest", func(ctx SpecContext) {
			own := partHead()
			pm := meta.NewManifest()
			pm.ObjSize = 7 << 20
			own.Manifest, own.Size = &pm, 7<<20
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			Expect(serve(ctx, o, mpHead(), partHead(), own, partHead())).To(Succeed())
			Expect(o.Parts[1]).To(Equal(op.ObjectPart{Number: 2, Size: 7 << 20}))
		})
		It("lists a part whose head is missing at its manifest size, as get_obj_state's ENOENT is no failure", func(ctx SpecContext) {
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			Expect(serve(ctx, o, mpHead(), partHead(), &op.ObjectState{}, partHead())).To(Succeed())
			Expect(o.Parts).To(Equal([]op.ObjectPart{{Number: 1, Size: 8 << 20}, {Number: 2, Size: 8 << 20}, {Number: 3, Size: 4 << 20}}))
		})
		It("stops at a part head it cannot read, keeping the parts listed so far", func(ctx SpecContext) {
			objects.StatObjectReturnsOnCall(0, mpHead(), nil)
			objects.StatObjectReturnsOnCall(1, partHead(), nil)
			objects.StatObjectReturnsOnCall(2, nil, op.ErrServiceUnavailable)
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
			Expect(o.Parts).To(Equal([]op.ObjectPart{{Number: 1, Size: 8 << 20}}))
			Expect(o.PartsTruncated).To(BeFalse())
			Expect(o.NextPartMarker).To(Equal(1))
			Expect(objects.StatObjectCallCount()).To(Equal(3), "part 3's head is not read")
		})
		It("fails where the manifest walk does not move forward, where radosgw's never ends", func(ctx SpecContext) {
			m := meta.NewManifest()
			m.Obj = meta.Obj{Bucket: f.rec.Info.Bucket, Key: meta.ObjKey{Name: "k"}}
			m.ObjSize, m.Prefix = 16<<20, "p"
			m.Rules = map[uint64]meta.ManifestRule{0: {StartPartNum: 1, PartSize: 8 << 20}}
			head := &op.ObjectState{Exists: true, Size: m.ObjSize, Manifest: &m, Attrs: map[string][]byte{}}
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			err := serve(ctx, o, head, partHead())
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(errors.Is(err, denc.ErrMalformed)).To(BeTrue(), "%v", err)
			Expect(objects.StatObjectCallCount()).To(Equal(2), "the count is taken, part 1's head read, and the walk past part 1 fails")
		})
		It("refuses a manifest whose tail needs more stripes than the walk's bound before it reads a part head", func(ctx SpecContext) {
			size := uint64(meta.MaxWalkStripes) + 1
			m := meta.NewManifest()
			m.Obj = meta.Obj{Bucket: f.rec.Info.Bucket, Key: meta.ObjKey{Name: "k"}}
			m.ObjSize, m.Prefix = size, "p"
			m.Rules = map[uint64]meta.ManifestRule{0: {StartPartNum: 1, PartSize: size, StripeMaxSize: 1}}
			head := &op.ObjectState{Exists: true, Size: m.ObjSize, Manifest: &m, Attrs: map[string][]byte{}}
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			err := serve(ctx, o, head, partHead())
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(err).To(MatchError(meta.ErrTooManyStripes))
			Expect(objects.StatObjectCallCount()).To(Equal(1), "the object's head alone")
		})
		It("returns a canceled request's error rather than ending the list as a failed part head does", func(ctx SpecContext) {
			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			objects.StatObjectCalls(func(c context.Context, _ *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
				if key.NS == "" {
					return mpHead(), nil
				}
				cancel()
				return nil, c.Err()
			})
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			Expect(op.Run(cctx, o, f.req("k"))).To(MatchError(context.Canceled))
			Expect(o.Parts).To(BeEmpty())
		})
		DescribeTable("refuses as GetObject does",
			func(ctx SpecContext, mut func(st *op.ObjectState), want error) {
				st := &op.ObjectState{Exists: true, Size: 3, Key: meta.ObjKey{Name: "k"}, Attrs: map[string][]byte{}}
				mut(st)
				o := &op.GetObjectAttributes{}
				o.Secure = true
				Expect(serve(ctx, o, st)).To(MatchError(want))
			},
			Entry("SSE-KMS without a key server", func(st *op.ObjectState) {
				st.Attrs[meta.AttrCryptMode], st.Attrs[meta.AttrCryptKeyID] = []byte("SSE-KMS"), []byte("kid")
			}, op.ErrInvalidArgument),
			Entry("SSE-C without the customer key", func(st *op.ObjectState) {
				st.Attrs[meta.AttrCryptMode] = []byte("SSE-C-AES256")
			}, op.ErrInvalidArgument),
			Entry("a crypt mode rgw-go does not know, whose attributes radosgw answers", func(st *op.ObjectState) {
				st.Attrs[meta.AttrCryptMode] = []byte("AES256-GCM")
			}, op.ErrNotImplemented),
			Entry("compression info without blocks", func(st *op.ObjectState) {
				st.Compression = &meta.CompressionInfo{Type: "zlib", OrigSize: 9}
			}, op.ErrUnknown),
			Entry("a Swift large object", func(st *op.ObjectState) {
				st.Attrs[meta.AttrSLOManifest] = []byte("x")
			}, op.ErrNotImplemented),
		)
		// rgw_s3_prepare_decrypt reads the algorithm header as beast files it
		// on both releases: v19.2.7 answers ?attributes as a GET, v20.2.4's
		// get_decrypt_filter makes the same checks without a decryption.
		DescribeTable("reads an SSE-C object's algorithm header as sent, on both releases",
			func(ctx SpecContext, algorithm *string, want error) {
				zone := &opfakes.FakeZoneInfo{}
				zone.ReleaseReturns(denc.Tentacle)
				for rel, z := range map[denc.Release]op.ZoneInfo{denc.Squid: f.env.Zone, denc.Tentacle: zone} {
					f.env.Zone = z
					objects = &opfakes.FakeObjectStore{}
					f.env.Objects = objects
					st := &op.ObjectState{Exists: true, Size: 3, Key: meta.ObjKey{Name: "k"}, Attrs: map[string][]byte{meta.AttrCryptMode: []byte("SSE-C-AES256")}}
					o := &op.GetObjectAttributes{}
					o.Secure, o.SSECAlgorithm = true, algorithm
					Expect(serve(ctx, o, st)).To(MatchError(want), "release %d", rel)
				}
			},
			Entry("absent: radosgw's EINVAL", nil, op.ErrInvalidArgument),
			Entry("sent empty, which beast files and strcmp refuses", new(""), op.ErrInvalidEncryptionAlgorithm),
			Entry("AES128", new("AES128"), op.ErrInvalidEncryptionAlgorithm),
			Entry("AES256 without a key", new("AES256"), op.ErrInvalidArgument),
		)
		It("makes no cloud-tier check on Tentacle, as a HEAD does not", func(ctx SpecContext) {
			zone := &opfakes.FakeZoneInfo{}
			zone.ReleaseReturns(denc.Tentacle)
			f.env.Zone = zone
			m := meta.NewManifest()
			m.TierType = meta.TierTypeCloudS3
			st := &op.ObjectState{Exists: true, Size: 3, Manifest: &m, Key: meta.ObjKey{Name: "k"}, Attrs: map[string][]byte{meta.AttrStorageClass: []byte("CLOUDTIER")}}
			Expect(serve(ctx, &op.GetObjectAttributes{}, st)).To(Succeed())
		})
	})
})
