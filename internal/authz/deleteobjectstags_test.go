package authz_test

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// A DeleteObjects key and a DeleteObject of it get one answer from one
// policy (docs/differences.md, "DeleteObjects judges each key with the key's
// tags").
var _ = Describe("a DeleteObjects key judged with its tags", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			const objects = "arn:aws:s3:::priv/*"
			var (
				f     *fixture
				store *opfakes.FakeObjectStore
				// refused and allowed are the answers expectBoth takes.
				refused, allowed types.GomegaMatcher
			)
			// The store holds, in priv: prot, tagged protected=true and
			// status=draft; ok, tagged status=approved; bare, untagged; ver,
			// whose current version v2 is untagged and whose v1 and null
			// versions are protected; kept, whose current version v2 is protected
			// and whose v1 is untagged; gone, whose current version is a delete
			// marker, as its version m1 is; bad, whose tag set does not
			// decode; unread, whose stat fails; and vanished, whose stat fails
			// with NoSuchKey. The state of a key it does not hold, a marker's
			// included, carries a protected tag, which no check may read.
			BeforeEach(func() {
				f = newLoadedFixture(rel)
				refused, allowed = MatchError(op.ErrAccessDenied), Succeed()
				states := map[meta.ObjKey][]byte{
					{Name: "prot"}:                encodeTags("protected", "true", "status", "draft"),
					{Name: "ok"}:                  encodeTags("status", "approved"),
					{Name: "bare"}:                nil,
					{Name: "ver"}:                 nil,
					{Name: "ver", Instance: "v2"}: nil,
					{Name: "ver", Instance: "v1"}: encodeTags("protected", "true"),
					{Name: "ver", Instance: meta.NullInstance}: encodeTags("protected", "true"),
					{Name: "kept"}:                 encodeTags("protected", "true"),
					{Name: "kept", Instance: "v2"}: encodeTags("protected", "true"),
					{Name: "kept", Instance: "v1"}: nil,
					{Name: "bad"}:                  {0xff, '&'},
				}
				store = &opfakes.FakeObjectStore{}
				store.StatObjectStub = func(_ context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
					switch key.Name {
					case "unread":
						return nil, errors.New("rados: input/output error")
					case "vanished":
						return nil, fmt.Errorf("head: %w", op.ErrNoSuchKey)
					}
					st := &op.ObjectState{Bucket: rec, Key: key}
					tagBytes, ok := states[key]
					if !ok {
						st.DeleteMarker = key.Name == "gone"
						st.Attrs = map[string][]byte{tags.Attr: encodeTags("protected", "true")}
						return st, nil
					}
					st.Exists, st.Attrs = true, map[string][]byte{}
					if tagBytes != nil {
						st.Attrs[tags.Attr] = tagBytes
					}
					return st, nil
				}
				f.env.Objects = store
			})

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
					expectBoth(alice(), "vanished", allowed)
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
					expectBoth(alice(), key, MatchError(op.ErrInternalError))
					expectBoth(adminOf(alice()), key, MatchError(op.ErrInternalError))
				},
				Entry("a stat that fails, under a Deny", "unread", "Deny", isProtected),
				Entry("a stat that fails, under an Allow a key without the tag meets", "unread", "Allow", notApproved),
				Entry("a tag set that does not decode, under a Deny", "bad", "Deny", isProtected),
				Entry("a tag set that does not decode, under an Allow a key without the tag meets", "bad", "Allow", notApproved),
			)
			DescribeTable("warns of tags it cannot read once the request's deadline has passed, and not once its client has gone",
				func(newCtx func(context.Context) (context.Context, context.CancelFunc), warned types.GomegaMatcher) {
					logs := gbytes.NewBuffer()
					old := slog.Default()
					slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
					DeferCleanup(slog.SetDefault, old)
					f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, isProtected)))
					r := f.req(alice(), "priv", "")
					ctx, cancel := newCtx(f.ctx)
					defer cancel()
					Expect(f.eval.VerifyBucketIn(ctx, r, policy.S3DeleteObject, acl.PermWrite, r.BucketRec, meta.ObjKey{Name: "unread"})).
						To(MatchError(op.ErrInternalError))
					Expect(string(logs.Contents())).To(warned)
				},
				Entry("a deadline", func(ctx context.Context) (context.Context, context.CancelFunc) {
					return context.WithDeadline(ctx, time.Unix(0, 0))
				}, ContainSubstring(`"level":"WARN"`)),
				Entry("a client gone", func(ctx context.Context) (context.Context, context.CancelFunc) {
					ctx, cancel := context.WithCancel(ctx)
					cancel()
					return ctx, cancel
				}, BeEmpty()),
			)
			It("logs a cut cause for a key whose tags cannot be read, however long its name", func() {
				logs := gbytes.NewBuffer()
				old := slog.Default()
				slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
				DeferCleanup(slog.SetDefault, old)
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, isProtected)))
				name := strings.Repeat("k", 1<<20)
				store.StatObjectReturns(nil, fmt.Errorf("reading the head of %s: too long", name))
				Expect(perKey(alice(), meta.ObjKey{Name: name})).To(MatchError(op.ErrInternalError))
				Expect(string(logs.Contents())).To(And(ContainSubstring("reading the tags of kkk"), ContainSubstring("reading the head of")))
				Expect(len(logs.Contents())).To(BeNumerically("<", 2048))
			})
			It("reads the key once under a policy that names a tag, and not at all under one that names none", func() {
				key := meta.ObjKey{Name: "prot"}
				Expect(perKey(alice(), key)).To(Succeed(), "no policy")
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, `{"StringEquals": {"aws:UserAgent": "x"}}`)))
				Expect(perKey(alice(), key)).To(Succeed(), "a policy naming no tag")
				Expect(perKey(alice(), meta.ObjKey{Name: "unread"})).To(Succeed(), "a key that cannot be read")
				Expect(store.StatObjectCallCount()).To(BeZero())
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, isProtected)))
				Expect(perKey(alice(), key)).To(MatchError(op.ErrAccessDenied))
				Expect(store.StatObjectCallCount()).To(Equal(1))
				Expect(store.PrefetchObjectCallCount()).To(BeZero())
			})
			It("judges a key with the state StatForTags reads, asked once and only under a policy that names a tag", func() {
				reads := 0
				r := f.req(alice(), "priv", "")
				var st *op.ObjectState
				var fails error
				r.StatForTags = func(context.Context) (*op.ObjectState, error) {
					reads++
					return st, fails
				}
				check := func() error {
					key := meta.ObjKey{Name: "bare"}
					one := *r
					one.Object, one.ObjState = key, &op.ObjectState{Bucket: r.BucketRec, Key: key, Exists: true}
					single := f.eval.VerifyBucket(f.ctx, &one, policy.S3DeleteObject, acl.PermWrite)
					err := f.eval.VerifyBucketIn(f.ctx, r, policy.S3DeleteObject, acl.PermWrite, r.BucketRec, key)
					Expect(op.ErrorCode(single)).To(Equal(op.ErrorCode(err)), "a DeleteObject's check")
					return err
				}
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, `{"StringEquals": {"aws:UserAgent": "x"}}`)))
				Expect(check()).To(Succeed())
				Expect(reads).To(BeZero(), "a policy naming no tag")
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", objects, isProtected), stmt("Deny", `"*"`, "s3:DeleteObject", objects, `{"StringEquals": {"s3:ResourceTag/protected": "true"}}`)))
				r.BucketRec = f.req(alice(), "priv", "").BucketRec
				st = &op.ObjectState{Bucket: r.BucketRec, Exists: true, Attrs: map[string][]byte{tags.Attr: encodeTags("protected", "true")}}
				Expect(check()).To(MatchError(op.ErrAccessDenied))
				Expect(reads).To(Equal(2), "one a check")
				st = &op.ObjectState{Bucket: r.BucketRec}
				Expect(check()).To(Succeed(), "a state that does not exist holds no tag")
				fails = errors.New("rados: input/output error")
				Expect(check()).To(MatchError(op.ErrInternalError))
				Expect(store.StatObjectCallCount()).To(BeZero(), "in place of the evaluator's own read")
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
	}
})

// deleteAction is the action a delete of key checks.
func deleteAction(key meta.ObjKey) policy.Action {
	if key.Instance != "" {
		return policy.S3DeleteObjectVersion
	}
	return policy.S3DeleteObject
}
