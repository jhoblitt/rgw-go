package op_test

import (
	"bytes"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

func encodedPolicy(p acl.Policy) []byte {
	e := denc.NewEncoder()
	p.Encode(e, denc.Squid)
	return e.Bytes()
}

// objectReadFixture is the store the object read specs run on: alice's bucket
// "plain", whose ACL names her "Alice", holding "small", 1024 bytes under the
// same ACL.
type objectReadFixture struct {
	store fixtureStore
	env   *op.Env
	alice op.Identity
	rec   *op.BucketRecord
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
})
