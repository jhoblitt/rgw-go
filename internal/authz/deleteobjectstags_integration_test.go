//go:build integration

package authz_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"github.com/onsi/gomega/types"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A DeleteObjects key and a DeleteObject of it get one answer from one
// policy (docs/differences.md, "DeleteObjects judges each key with the key's
// tags").
var _ = Describe("a DeleteObjects key judged with its tags", cephtest.CheckCluster, func() {
	const objects = "arn:aws:s3:::priv/*"
	var (
		f *fixture
		// marker is the version of the delete marker that m1 names here.
		marker string
		// refused and allowed are the answers expectBoth takes.
		refused, allowed types.GomegaMatcher
	)
	// The store holds, in priv: prot, tagged protected=true and
	// status=draft; ok, tagged status=approved; bare and unread, untagged;
	// ver, whose current version v2 is untagged and whose v1 and null
	// versions are protected; kept, whose current version v2 is protected
	// and whose v1 is untagged; gone, whose current version is a delete
	// marker, as its version m1 is, over a protected one; and bad, whose tag
	// set does not decode.
	BeforeEach(func(ctx SpecContext) {
		f = newSiteFixture(ctx, cephlink.Release())
		refused, allowed = MatchError(op.ErrAccessDenied), Succeed()
		protected, private := encodeTags("protected", "true"), aclAttr(ownerACL(userOwner("", "alice")))
		add := func(key string, tagBytes []byte) func() {
			return func() { f.object("priv", key, private, tagBytes) }
		}
		f.atOnce(
			add("prot", encodeTags("protected", "true", "status", "draft")), add("ok", encodeTags("status", "approved")),
			add("bare", nil), add("unread", nil), add("bad", []byte{0xff, '&'}), add("ver", protected),
		)
		f.update("", "priv", func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
		rec := f.record("", "priv")
		version := func(name, id string, tagBytes []byte) {
			attrs := map[string][]byte{meta.AttrACL: private}
			if tagBytes != nil {
				attrs[tags.Attr] = tagBytes
			}
			f.site().AddObject(rec, meta.ObjKey{Name: name, Instance: id}, "x", op.PutParams{Attrs: attrs})
		}
		f.atOnce(
			func() { version("ver", "v1", protected); version("ver", "v2", nil) },
			func() { version("kept", "v1", nil); version("kept", "v2", protected) },
			func() {
				version("gone", "v1", protected)
				res, err := f.store.DeleteObject(ctx, rec, meta.ObjKey{Name: "gone"}, op.DeleteParams{MarkerOwner: userOwner("", "alice")})
				Expect(err).NotTo(HaveOccurred())
				marker = res.VersionID
			},
		)
	})
	// head matches what is sent to the head of key in priv.
	head := func(key string) cephtap.Match {
		GinkgoHelper()
		store := f.site()
		return store.Site.At(store.Head(f.record("", "priv"), meta.ObjKey{Name: key}))
	}

	// perKey is DeleteObjects' check of key, and single DeleteObject's.
	perKey := func(id op.Identity, key meta.ObjKey) error {
		r := f.req(id, "priv", "")
		r.Method, r.Query = http.MethodPost, url.Values{"delete": {""}}
		a := deleteAction(key)
		return f.eval.VerifyBucketIn(f.ctx, r, a, acl.PermFor(a), r.BucketRec, key)
	}
	single := func(id op.Identity, key meta.ObjKey) error {
		r := f.req(id, "priv", "")
		r.Method, r.Object = http.MethodDelete, key
		if key.Instance != "" {
			r.Query = url.Values{"versionId": {key.Instance}}
		}
		a := deleteAction(key)
		return f.eval.VerifyBucket(f.ctx, r, a, acl.PermFor(a))
	}
	// expectBoth checks that both deletes of key, "name" or
	// "name@version", by id answer as want says.
	expectBoth := func(id op.Identity, key string, want types.GomegaMatcher) {
		GinkgoHelper()
		var k meta.ObjKey
		k.Name, k.Instance, _ = strings.Cut(key, "@")
		if k.Instance == "m1" {
			k.Instance = marker
		}
		Expect(single(id, k)).To(want, "DeleteObject of %s", key)
		Expect(perKey(id, k)).To(want, "DeleteObjects of %s", key)
	}
	const (
		isProtected = `{"StringEquals": {"s3:ExistingObjectTag/protected": "true"}}`
		notApproved = `{"StringNotEquals": {"s3:ExistingObjectTag/status": "approved"}}`
	)

	DescribeTable("holds a Deny under a positive operator for the keys that carry the tag",
		func(cond string) {
			f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject*", objects, cond)))
			expectBoth(alice(), "prot", refused)
			expectBoth(alice(), "ok", allowed)
			expectBoth(alice(), "bare", allowed)
			expectBoth(alice(), "missing", allowed)
		},
		Entry("on s3:ExistingObjectTag", isProtected),
		Entry("on s3:ResourceTag, the object's as a DeleteObject reads it", `{"StringEquals": {"s3:ResourceTag/protected": "true"}}`),
	)
	DescribeTable("does not hold a Deny under a positive operator for a version of a bucket removed since the request loaded it",
		func(cond string) {
			verify := f.removedUnder(meta.ObjKey{Name: "vanished", Instance: "v1"}, doc(stmt("Deny", `"*"`, "s3:DeleteObject*", "arn:aws:s3:::removed/*", cond)))
			Expect(verify()).To(Succeed())
		},
		Entry("on s3:ExistingObjectTag", isProtected),
		Entry("on s3:ResourceTag, the object's as a DeleteObject reads it", `{"StringEquals": {"s3:ResourceTag/protected": "true"}}`),
	)
	It("holds a Deny under a negated operator for the keys whose tag fails it, or that carry none", func() {
		f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, notApproved)))
		expectBoth(alice(), "ok", allowed)
		expectBoth(alice(), "prot", refused)
		expectBoth(alice(), "bare", refused)
		expectBoth(alice(), "missing", refused)
	})
	It("grants by an Allow so conditioned, the only grant, the keys that carry the tag", func() {
		f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:DeleteObject*", objects, isProtected)))
		expectBoth(bob(), "prot", allowed)
		for _, key := range []string{"ok", "bare", "missing", "gone", "gone@m1", "ver"} {
			expectBoth(bob(), key, refused)
		}
	})
	It("reads the version a key names, and the current one for a key that names none", func() {
		f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject*", objects, isProtected)))
		expectBoth(alice(), "ver", allowed)
		expectBoth(alice(), "ver@v2", allowed)
		expectBoth(alice(), "ver@v1", refused)
		expectBoth(alice(), "ver@null", refused)
		expectBoth(alice(), "gone", allowed)
		expectBoth(alice(), "gone@m1", allowed)
	})
	DescribeTable("judges a named version by its own tags",
		func(key string, want func() types.GomegaMatcher) {
			f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject*", objects, isProtected)))
			expectBoth(alice(), key, want())
		},
		Entry("tagged as the current one is, so that s3:DeleteObjectVersion reads tags", "kept@v2", func() types.GomegaMatcher { return refused }),
		Entry("untagged under a protected current one, whose tags are not its own", "kept@v1", func() types.GomegaMatcher { return allowed }),
	)
	It("never takes the bucket's tags for the key's under s3:ResourceTag", func() {
		f.setAttr("", "priv", tags.Attr, encodeTags("protected", "true"))
		f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, `{"StringEquals": {"s3:ResourceTag/protected": "true"}}`)))
		expectBoth(alice(), "bare", allowed)
		expectBoth(alice(), "prot", refused)
	})
	It("judges by an identity's policy as by the bucket's", func() {
		denied := withUserPolicy(alice(), doc(stmt("Deny", "", "s3:DeleteObject*", objects, isProtected)))
		expectBoth(denied, "prot", refused)
		expectBoth(denied, "bare", allowed)
		expectBoth(denied, "ver@v1", refused)
		granted := withUserPolicy(bob(), doc(stmt("Allow", "", "s3:DeleteObject*", objects, isProtected)))
		expectBoth(granted, "prot", allowed)
		expectBoth(granted, "bare", refused)
	})

	DescribeTable("refuses a key whose tags a policy needs and that cannot be read, an admin's too",
		func(key, effect, cond string) {
			f.setPolicy("priv", doc(stmt(effect, `"*"`, "s3:DeleteObject", objects, cond)))
			if key == "unread" {
				f.site().Site.On(cephtap.Reads, head(key)).Every().Refuse(cephtap.EIO)
			}
			expectBoth(alice(), key, MatchError(op.ErrInternalError))
			expectBoth(adminOf(alice()), key, MatchError(op.ErrInternalError))
		},
		Entry("a stat that fails, under a Deny", "unread", "Deny", isProtected),
		Entry("a stat that fails, under an Allow a key without the tag meets", "unread", "Allow", notApproved),
		Entry("a tag set that does not decode, under a Deny", "bad", "Deny", isProtected),
		Entry("a tag set that does not decode, under an Allow a key without the tag meets", "bad", "Allow", notApproved),
	)
	DescribeTable("warns of tags it cannot read once the request's deadline has passed, and not once its client has gone",
		func(newCtx func(context.Context) (context.Context, context.CancelFunc), read int, warned types.GomegaMatcher) {
			logs := gbytes.NewBuffer()
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
			DeferCleanup(slog.SetDefault, old)
			f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, isProtected)))
			r := f.req(alice(), "priv", "")
			ctx, cancel := newCtx(f.ctx)
			defer cancel()
			// The client goes away as its read is refused. A deadline that has
			// passed ends the read before it is sent.
			reads := f.site().Site.On(cephtap.Reads, head("unread")).MayTakeNone().Before(func(context.Context, cephtap.Op) { cancel() }).Refuse(cephtap.EIO)
			Expect(f.eval.VerifyBucketIn(ctx, r, policy.S3DeleteObject, acl.PermWrite, r.BucketRec, meta.ObjKey{Name: "unread"})).
				To(MatchError(op.ErrInternalError))
			Expect(reads.Hits()).To(Equal(read))
			Expect(string(logs.Contents())).To(warned)
		},
		Entry("a deadline", func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithDeadline(ctx, time.Unix(0, 0))
		}, 0, ContainSubstring(`"level":"WARN"`)),
		Entry("a client gone", context.WithCancel, 1, BeEmpty()),
	)
	It("logs a cut cause for a key whose tags cannot be read, however long its name", func() {
		logs := gbytes.NewBuffer()
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
		DeferCleanup(slog.SetDefault, old)
		f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, isProtected)))
		name := strings.Repeat("k", 1<<20)
		Expect(perKey(alice(), meta.ObjKey{Name: name})).To(MatchError(op.ErrInternalError))
		Expect(string(logs.Contents())).To(And(ContainSubstring("reading the tags of kkk"), ContainSubstring("stat: UnknownError: rados: read")))
		Expect(len(logs.Contents())).To(BeNumerically("<", 2048))
	})
	It("reads the key once under a policy that names a tag, and not at all under one that names none", func() {
		key := meta.ObjKey{Name: "prot"}
		reads := f.site().Site.Record(cephtap.Reads, f.inData())
		Expect(perKey(alice(), key)).To(Succeed(), "no policy")
		f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, `{"StringEquals": {"aws:UserAgent": "x"}}`)))
		Expect(perKey(alice(), key)).To(Succeed(), "a policy naming no tag")
		Expect(perKey(alice(), meta.ObjKey{Name: "unread"})).To(Succeed(), "another key")
		Expect(reads.Ops()).To(BeEmpty())
		f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, isProtected)))
		Expect(perKey(alice(), key)).To(MatchError(op.ErrAccessDenied))
		Expect(reads.Ops()).To(HaveExactElements(Not(Satisfy(cephtap.Has[*radosclient.ReadStep]))), "the object's state, and none of its data")
	})
	It("judges keys checked at once, of one request, each with its own tags alone", func() {
		f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, isProtected)))
		r := f.req(alice(), "priv", "")
		r.Method = http.MethodPost
		var wg sync.WaitGroup
		errs := make([]error, 200)
		for i := range errs {
			wg.Go(func() {
				key := meta.ObjKey{Name: []string{"prot", "bare"}[i%2]}
				errs[i] = f.eval.VerifyBucketIn(f.ctx, r, policy.S3DeleteObject, acl.PermWrite, r.BucketRec, key)
			})
		}
		wg.Wait()
		for i, err := range errs {
			if i%2 == 0 {
				Expect(err).To(MatchError(op.ErrAccessDenied), "check %d, of prot", i)
			} else {
				Expect(err).NotTo(HaveOccurred(), "check %d, of bare", i)
			}
		}
	})
})

// deleteAction is the action a delete of key checks.
func deleteAction(key meta.ObjKey) policy.Action {
	if key.Instance != "" {
		return policy.S3DeleteObjectVersion
	}
	return policy.S3DeleteObject
}
