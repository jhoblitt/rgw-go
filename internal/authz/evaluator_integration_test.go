//go:build integration

package authz_test

import (
	"errors"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// These checks read the store: for the tags of an object whose state the op
// did not load, or for all that a request names.
var _ = Describe("Evaluator", cephtest.CheckCluster, func() {
	var f *fixture

	BeforeEach(func(ctx SpecContext) {
		f = newSiteFixture(ctx, cephlink.Release())
	})

	// headReads records the reads of the head of key in the bucket priv.
	headReads := func(key string) *cephtap.Log {
		GinkgoHelper()
		store := f.site()
		return store.Site.Record(cephtap.Reads, store.Site.At(store.Head(f.record("", "priv"), meta.ObjKey{Name: key})))
	}
	const denyProtected = `{"StringEquals": {"s3:ExistingObjectTag/protected": "true"}}`

	Describe("tag conditions", func() {
		bobOn := func(action, resource, cond string) string {
			return doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), action, resource, cond))
		}

		Describe("DeleteObject", func() {
			BeforeEach(func() {
				f.object("priv", "prot", aclAttr(ownerACL(userOwner("", "alice"))), encodeTags("protected", "true"))
			})

			It("reads no object when no policy names a tag", func() {
				r := f.req(alice(), "priv", "prot")
				r.Method, r.ObjState = http.MethodDelete, nil
				reads := f.site().Site.Record(cephtap.Reads, f.inData())
				Expect(f.eval.VerifyBucket(f.ctx, r, policy.S3DeleteObject, acl.PermWrite)).To(Succeed())
				Expect(reads.Ops()).To(BeEmpty())
			})

			It("reads the tags of the object it deletes", func() {
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", "arn:aws:s3:::priv/*", denyProtected)))
				for _, o := range []struct {
					key, what string
					want      types.GomegaMatcher
				}{
					{"prot", "a protected object", MatchError(op.ErrAccessDenied)},
					{"o", "an untagged one", Succeed()},
				} {
					r := f.req(alice(), "priv", o.key)
					r.Method, r.ObjState = http.MethodDelete, nil
					reads := headReads(o.key)
					Expect(f.eval.VerifyBucket(f.ctx, r, policy.S3DeleteObject, acl.PermWrite)).To(o.want, o.what)
					Expect(reads.Ops()).To(HaveLen(1), o.what)
				}
			})

			It("reuses the state its op loaded for the key when a follow resolved it to a version, but not another name's", func() {
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", "arn:aws:s3:::priv/*", denyProtected)))
				reads := headReads("prot")
				loaded := func(key meta.ObjKey) error {
					r := f.req(alice(), "priv", "prot")
					r.Method = http.MethodDelete
					r.ObjState.Key = key
					reads.Clear()
					return f.eval.VerifyBucket(f.ctx, r, policy.S3DeleteObject, acl.PermWrite)
				}
				Expect(loaded(meta.ObjKey{Name: "prot", Instance: "v1"})).To(MatchError(op.ErrAccessDenied))
				Expect(reads.Ops()).To(BeEmpty(), "StatObject's state of a key named without an instance carries its current version's key")
				Expect(loaded(meta.ObjKey{Name: "other", Instance: "v1"})).To(MatchError(op.ErrAccessDenied))
				Expect(reads.Ops()).To(HaveLen(1), "a state of another name is not the key's")
			})
		})

		It("decide a copy source by the source object's tags", func() {
			f.setPolicy("priv", bobOn("s3:GetObject", "arn:aws:s3:::priv/*", `{"StringEquals": {"s3:ExistingObjectTag/env": "prod"}}`))
			copyKey := func(key string) error {
				r := f.req(bob(), "bobbkt", "c", "X-Amz-Copy-Source", "priv/"+key)
				r.Method = http.MethodPut
				return f.eval.VerifyBucketIn(f.ctx, r, policy.S3GetObject, acl.PermRead, f.record("", "priv"), meta.ObjKey{Name: key})
			}
			Expect(copyKey("tagged")).To(Succeed(), "tagged")
			Expect(copyKey("o")).To(MatchError(op.ErrAccessDenied), "untagged")
			copyPart := func(key string) error {
				src := f.record("", "priv")
				return f.eval.VerifyObjectIn(f.ctx, f.req(bob(), "bobbkt", "c"), policy.S3GetObject, acl.PermRead, src, f.state(src, key))
			}
			Expect(copyPart("tagged")).To(Succeed(), "UploadPartCopy, tagged")
			Expect(copyPart("o")).To(MatchError(op.ErrAccessDenied), "UploadPartCopy, untagged")
		})

		It("decide ListParts by the tags of the object under the upload's key, not by the upload's head it loaded", func() {
			f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:ListMultipartUploadParts", "arn:aws:s3:::priv/*",
				`{"StringEquals": {"s3:ExistingObjectTag/env": "prod"}}`)))
			listParts := func(key string, uploadTags []byte) error {
				r := f.req(alice(), "priv", key)
				r.ObjState = &op.ObjectState{Bucket: r.BucketRec, Key: r.Object, Exists: true, Attrs: map[string][]byte{
					meta.AttrACL: aclAttr(ownerACL(userOwner("", "alice"))), tags.Attr: uploadTags,
				}}
				return f.eval.VerifyObject(f.ctx, r, policy.S3ListMultipartUploadParts, acl.PermRead)
			}
			Expect(listParts("tagged", encodeTags("env", "dev"))).To(MatchError(op.ErrAccessDenied), "a tagged object")
			Expect(listParts("o", encodeTags("env", "prod"))).To(Succeed(), "an untagged one, whatever the upload carries")
		})

		Describe("that cannot be read", func() {
			BeforeEach(func() {
				f.object("priv", "badtags", aclAttr(ownerACL(userOwner("", "alice"))), []byte{0xff, '&'})
				f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:DeleteObject", "arn:aws:s3:::priv/*", denyProtected)))
			})

			deleteOf := func(key string) *op.Request {
				GinkgoHelper()
				r := f.req(alice(), "priv", key)
				r.Method, r.ObjState = http.MethodDelete, nil
				return r
			}
			verify := func(r *op.Request) error {
				return f.eval.VerifyBucket(f.ctx, r, policy.S3DeleteObject, acl.PermWrite)
			}
			del := func(key string) error { return verify(deleteOf(key)) }

			// readsOf picks every read of the head of key in priv.
			readsOf := func(key string) cephtap.Pick {
				GinkgoHelper()
				store := f.site()
				return store.Site.On(cephtap.Reads, store.Site.At(store.Head(f.record("", "priv"), meta.ObjKey{Name: key}))).Every()
			}

			It("refuse the request when a policy names a tag and the read fails", func() {
				r := deleteOf("o")
				readsOf("o").Refuse(cephtap.EIO)
				err := verify(r)
				Expect(err).To(MatchError(op.ErrInternalError))
				Expect(op.IsBeforeVerify(err)).To(BeFalse())
			})

			It("never match the stat's own error", func() {
				r := deleteOf("o")
				readsOf("o").Refuse(cephtap.EPERM)
				_, stat := f.store.StatObject(f.ctx, r.BucketRec, r.Object)
				Expect(stat).To(MatchError(op.ErrAccessDenied), "what the store says of the read")
				err := verify(r)
				Expect(err).To(MatchError(op.ErrInternalError))
				Expect(errors.Is(err, op.ErrAccessDenied)).To(BeFalse(), "got %v", err)
			})

			It("leave the ACL ops alone when no policy names a tag", func() {
				alice := userOwner("", "alice")
				f.bucket("plain", alice, aclAttr(ownerACL(alice)))
				f.setAttr("", "plain", tags.Attr, []byte{0xff, '&'})
				f.object("plain", "badtags", aclAttr(ownerACL(alice)), []byte{0xff, '&'})
				r := f.req(userIdentity("", "alice"), "plain", "badtags")
				r.Method = http.MethodPut
				reads := f.site().Site.Record(cephtap.Reads)
				Expect(f.eval.VerifyObject(f.ctx, r, policy.S3PutObjectAcl, acl.PermWriteACP)).To(Succeed(), "PutObjectAcl")
				Expect(reads.Ops()).To(BeEmpty(), "PutObjectAcl")
				r = f.req(userIdentity("", "alice"), "plain", "")
				r.Method = http.MethodPut
				reads.Clear()
				Expect(f.eval.VerifyBucket(f.ctx, r, policy.S3PutBucketAcl, acl.PermWriteACP)).To(Succeed(), "PutBucketAcl")
				Expect(reads.Ops()).To(BeEmpty(), "PutBucketAcl")
			})

			It("refuse the request when the bucket's tag set does not decode", func() {
				alice := userOwner("", "alice")
				f.bucket("plain", alice, aclAttr(ownerACL(alice)))
				f.setAttr("", "plain", tags.Attr, []byte{0xff, '&'})
				f.setPolicy("plain", bobOn("s3:ListBucket", "arn:aws:s3:::plain", `{"StringEquals": {"s3:ResourceTag/team": "a"}}`))
				r := f.req(bob(), "plain", "")
				reads := f.site().Site.Record(cephtap.Reads)
				Expect(f.eval.VerifyBucket(f.ctx, r, policy.S3ListBucket, acl.PermRead)).To(MatchError(op.ErrInternalError))
				Expect(reads.Ops()).To(BeEmpty())
			})

			It("read nothing when no policy names a tag", func() {
				f.setPolicy("priv", doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::priv/*", "")))
				r := deleteOf("o")
				reads := f.site().Site.On(cephtap.Reads, f.inData()).Every().MayTakeNone().Refuse(cephtap.EIO)
				Expect(verify(r)).To(Succeed())
				Expect(reads.Hits()).To(BeZero())
			})

			It("refuse the request when a policy names a tag and the tag set does not decode", func() {
				Expect(del("badtags")).To(MatchError(op.ErrInternalError), "a delete")
				Expect(f.getObject(alice(), "priv", "badtags")).To(MatchError(op.ErrInternalError),
					"a GET: rgw_check_policy_condition judges the need over every statement")
				f.setPolicy("priv", doc(stmt("Allow", `"*"`, "s3:ListBucket", "arn:aws:s3:::priv", "")))
				Expect(f.getObject(alice(), "priv", "badtags")).To(Succeed(), "no policy names a tag")
			})

			It("add no keys for a missing object, whose stat reports it", func() {
				Expect(del("nope")).To(Succeed())
			})

			It("add no keys for a version of a bucket removed since the request loaded it, whose stat fails with NoSuchKey", func() {
				version := meta.ObjKey{Name: "nope", Instance: "v1"}
				verify := f.removedUnder(version, doc(stmt("Deny", `"*"`, "s3:DeleteObject*", "arn:aws:s3:::removed/*", denyProtected)))
				Expect(verify()).To(Succeed(), "a Deny on a tag")
				verify = f.removedUnder(version, doc(stmt("Deny", `"*"`, "s3:DeleteObject*", "arn:aws:s3:::removed/*",
					`{"Null": {"s3:ExistingObjectTag/protected": "true"}}`)))
				Expect(verify()).To(MatchError(op.ErrAccessDenied), "a Deny on the tag's absence")
			})
		})
	})

	Describe("under op.Run", func() {
		It("lets an admin past an ACL's denial", func() {
			r := f.req(adminOf(bob()), "priv", "x")
			r.Method = http.MethodPut
			executed := false
			Expect(op.Run(f.ctx, &writeOp{mask: op.OpTypeWrite, executed: &executed}, r)).To(Succeed())
			Expect(executed).To(BeTrue())
		})
	})

	Describe("GetObjectAttributes", func() {
		attrs := func(id op.Identity, key string) error {
			return (&op.GetObjectAttributes{}).VerifyPermission(f.ctx, f.req(id, "priv", key))
		}

		Context("on Tentacle", cephtest.On(denc.Tentacle), func() {
			It("refuses under an explicit Deny of s3:GetObject, though s3:GetObjectAttributes is allowed", func() {
				f.setPolicy("priv", doc(
					stmt("Deny", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::priv/*", ""),
					stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObjectAttributes", "arn:aws:s3:::priv/*", "")))
				err := attrs(bob(), "shared")
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.IsBeforeVerify(err)).To(BeFalse(), "unmarked")
			})

			It("serves an ACL READ grantee, whose READ satisfies both actions, until a Deny of s3:GetObjectAttributes", func() {
				Expect(attrs(bob(), "shared")).To(Succeed())
				f.setPolicy("priv", doc(stmt("Deny", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObjectAttributes", "arn:aws:s3:::priv/*", "")))
				Expect(f.getObject(bob(), "priv", "shared")).To(Succeed(), "s3:GetObject is still allowed")
				err := attrs(bob(), "shared")
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.IsBeforeVerify(err)).To(BeFalse(), "unmarked")
			})

			It("refuses under a Deny of s3:* or s3:Get*", func() {
				for _, action := range []string{"s3:*", "s3:Get*"} {
					f.setPolicy("priv", doc(stmt("Deny", `"*"`, action, "arn:aws:s3:::priv/*", "")))
					Expect(attrs(bob(), "shared")).To(MatchError(op.ErrAccessDenied), action)
				}
			})

			It("answers a missing object from the first arm, marked", func() {
				err := attrs(bob(), "nope")
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.IsBeforeVerify(err)).To(BeTrue())
			})

			It("evaluates existing-object-tag conditions on the second action", func() {
				f.setPolicy("priv", doc(
					stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::priv/*", ""),
					stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObjectAttributes",
						"arn:aws:s3:::priv/*", `{"StringEquals": {"s3:ExistingObjectTag/env": "prod"}}`)))
				Expect(attrs(bob(), "tagged")).To(Succeed(), "tagged")
				Expect(attrs(bob(), "o")).To(MatchError(op.ErrAccessDenied), "untagged")
			})
		})

		It("refuses on Squid under a Deny of s3:*, whatever the object ACL grants", cephtest.On(denc.Squid), func() {
			f.setPolicy("priv", doc(stmt("Deny", `"*"`, "s3:*", "arn:aws:s3:::priv/*", "")))
			Expect(attrs(bob(), "shared")).To(MatchError(op.ErrAccessDenied))
		})
	})
})
