package authz_test

import (
	"context"
	"fmt"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// A DeleteObjects key and a DeleteObject of it get one answer from one
// policy (docs/differences.md, "DeleteObjects judges each key with the key's
// tags").
var _ = Describe("a DeleteObjects key judged with its tags", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			const (
				objects     = "arn:aws:s3:::priv/*"
				isProtected = `{"StringEquals": {"s3:ExistingObjectTag/protected": "true"}}`
			)
			var f *fixture
			BeforeEach(func() { f = newLoadedFixture(rel) })

			It("judges a key with the state StatForTags reads, asked once and only under a policy that names a tag", func() {
				f.env.Objects = struct{ op.ObjectStore }{} // which panics if the evaluator reads the key itself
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
					Expect(single == nil).To(Equal(err == nil), "a DeleteObject's check: %v", single)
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
				st.Exists = false
				Expect(check()).To(Succeed(), "a state that does not exist holds no tag, whatever attrs it carries")
				// The error of a StatObject whose read of the head fails with EIO.
				fails = fmt.Errorf("%w: %w", op.ErrUnknown, &radosclient.Error{Errno: int32(syscall.EIO), Op: `read "_bare"`})
				Expect(check()).To(MatchError(op.ErrInternalError))
			})
		})
	}
})
