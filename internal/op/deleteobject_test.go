//go:build integration

package op_test

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("DeleteObject", cephtest.CheckCluster, func() {
	var f *writeFixture
	BeforeEach(func(ctx SpecContext) { f = newWriteSite(ctx) })

	DescribeTable("is radosgw's delete_obj, a delete of the action the instance selects",
		func(ctx SpecContext, instance string, want policy.Action, wantErr error) {
			authz := &opfakes.FakeAuthorizer{}
			f.env.Authz = authz
			o := &op.DeleteObject{}
			r := f.req(http.MethodDelete, "plain", "small")
			r.Object.Instance = instance
			err := op.Run(ctx, o, r)
			if wantErr == nil {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(wantErr))
			}
			Expect(o.Name()).To(Equal("delete_obj"))
			Expect(o.OpMask()).To(Equal(op.OpTypeDelete))
			Expect(o.Action()).To(Equal(want))
			Expect(authz.VerifyBucketCallCount()).To(Equal(1))
			_, _, a, perm := authz.VerifyBucketArgsForCall(0)
			Expect(a).To(Equal(want))
			Expect(perm).To(Equal(acl.PermFor(want)))
		},
		Entry("no instance", "", policy.S3DeleteObject, nil),
		Entry("the null instance, the plain object on a bucket whose versioning was never enabled", "null", policy.S3DeleteObjectVersion, nil),
		Entry("a version, which a bucket never versioned does not hold: radosgw's 204", "v1", policy.S3DeleteObjectVersion, nil),
	)
	It("deletes the object, answering nil for radosgw's 204, and logs no usage", func(ctx SpecContext) {
		o := &op.DeleteObject{}
		Expect(op.Run(ctx, o, f.req(http.MethodDelete, "plain", "small"))).To(Succeed())
		Expect(f.stat(ctx, "small").Exists).To(BeFalse())
		Expect(o.DeleteMarker).To(BeFalse())
		Expect(o.VersionID).To(BeEmpty())
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("answers a missing key with nil, radosgw's 204", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.DeleteObject{}, f.req(http.MethodDelete, "plain", "missing"))).To(Succeed())
	})
	It("refuses a bucket that does not exist", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.DeleteObject{}, f.req(http.MethodDelete, "plain-not", "small"))).To(MatchError(op.ErrNoSuchBucket))
	})
	It("refuses a requester the authorizer refuses and keeps the object", func(ctx SpecContext) {
		r := f.req(http.MethodDelete, "plain", "small")
		r.Identity = f.bob
		Expect(op.Run(ctx, &op.DeleteObject{}, r)).To(MatchError(op.ErrAccessDenied))
		Expect(f.stat(ctx, "small").Exists).To(BeTrue())
	})
	Describe("x-amz-delete-if-unmodified-since", func() {
		It("refuses a value parse_date does not take as InvalidArgument, before permissions", func(ctx SpecContext) {
			authz := &opfakes.FakeAuthorizer{}
			f.env.Authz = authz
			o := &op.DeleteObject{UnmodifiedSince: new("Sun, 27 Sep 2026 01:02:03 GMT")}
			Expect(op.Run(ctx, o, f.req(http.MethodDelete, "plain", "small"))).To(MatchError(op.ErrInvalidArgument))
			Expect(authz.Invocations()).To(BeEmpty(), "get_params runs in init_processing")
			Expect(f.stat(ctx, "small").Exists).To(BeTrue())
		})
		DescribeTable("deletes when the object is no newer, in whole seconds, and otherwise answers 412",
			func(ctx SpecContext, value string, want error) {
				err := op.Run(ctx, &op.DeleteObject{UnmodifiedSince: new(value)}, f.req(http.MethodDelete, "plain", "small"))
				if want != nil {
					Expect(err).To(MatchError(want))
					Expect(f.stat(ctx, "small").Exists).To(BeTrue())
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(f.stat(ctx, "small").Exists).To(BeFalse())
			},
			Entry("a second before the mtime", "2026-09-27T01:02:02Z", op.ErrPreconditionFailed),
			Entry("the mtime's second", "2026-09-27T01:02:03Z", nil),
			Entry("a fraction within the mtime's second", "2026-09-27 01:02:03.000000001", nil),
			Entry("a later date alone", "2026-09-28", nil),
			Entry("an earlier date alone, its midnight", "2026-09-27", op.ErrPreconditionFailed),
			Entry("epoch seconds and a fraction", "1790470923.0", nil),
			Entry("an offset east of UTC, applied", "2026-09-27T02:02:03+0100", nil),
			Entry("an offset west of UTC, applied", "2026-09-27T00:02:03-0100", nil),
			Entry("an offset that puts the date a second before the mtime", "2026-09-27T02:02:02+01:00", op.ErrPreconditionFailed),
			Entry("epoch seconds a second before the mtime", "1790470922.999999", op.ErrPreconditionFailed),
			Entry("trailing bytes past the parsed time, which strptime leaves", "2026-09-27T01:02:03Zjunk", nil),
		)
	})
	DescribeTable("checks Tentacle's three match conditions on both releases",
		func(ctx SpecContext, o *op.DeleteObject, want error) {
			err := op.Run(ctx, o, f.req(http.MethodDelete, "plain", "small"))
			if want != nil {
				Expect(err).To(MatchError(want))
				Expect(f.stat(ctx, "small").Exists).To(BeTrue())
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(f.stat(ctx, "small").Exists).To(BeFalse())
		},
		Entry("If-Match naming another ETag on Squid", cephtest.On(denc.Squid), &op.DeleteObject{IfMatch: new(md5Hex([]byte("other")))}, op.ErrPreconditionFailed),
		Entry("If-Match naming another ETag on Tentacle", cephtest.On(denc.Tentacle), &op.DeleteObject{IfMatch: new(md5Hex([]byte("other")))}, op.ErrPreconditionFailed),
		Entry("If-Match naming the ETag", &op.DeleteObject{IfMatch: new(md5Hex(payload(1024)))}, nil),
		Entry("x-amz-if-match-size of another size on Squid", cephtest.On(denc.Squid), &op.DeleteObject{IfMatchSize: new("1023")}, op.ErrPreconditionFailed),
		Entry("x-amz-if-match-size of the size", &op.DeleteObject{IfMatchSize: new("1024")}, nil),
		Entry("x-amz-if-match-size after whitespace and a plus, as strtoll reads it", &op.DeleteObject{IfMatchSize: new(" +1024")}, nil),
		Entry("x-amz-if-match-size negative, wrapped as radosgw casts it", &op.DeleteObject{IfMatchSize: new("-1")}, op.ErrPreconditionFailed),
		Entry("x-amz-if-match-last-modified-time of another second on Squid", cephtest.On(denc.Squid),
			&op.DeleteObject{IfMatchLastModified: new("Sun, 27 Sep 2026 01:02:04 GMT")}, op.ErrPreconditionFailed),
		Entry("x-amz-if-match-last-modified-time of the mtime's second",
			&op.DeleteObject{IfMatchLastModified: new("Sun, 27 Sep 2026 01:02:03 GMT")}, nil),
	)
	DescribeTable("refuses a match condition that does not parse as InvalidArgument, before permissions",
		func(ctx SpecContext, o *op.DeleteObject) {
			authz := &opfakes.FakeAuthorizer{}
			f.env.Authz = authz
			Expect(op.Run(ctx, o, f.req(http.MethodDelete, "plain", "small"))).To(MatchError(op.ErrInvalidArgument))
			Expect(authz.Invocations()).To(BeEmpty())
		},
		Entry("a size that is no number", &op.DeleteObject{IfMatchSize: new("abc")}),
		Entry("a size with bytes after its digits", &op.DeleteObject{IfMatchSize: new("1024x")}),
		Entry("a size past int64", &op.DeleteObject{IfMatchSize: new("9223372036854775808")}),
		Entry("a last-modified time that is no date", &op.DeleteObject{IfMatchLastModified: new("yesterday")}),
	)
	DescribeTable("refuses x-amz-delete-if-unmodified-since that parse_date refuses",
		func(ctx SpecContext, value string) {
			err := op.Run(ctx, &op.DeleteObject{UnmodifiedSince: new(value)}, f.req(http.MethodDelete, "plain", "small"))
			Expect(err).To(MatchError(op.ErrInvalidArgument), "%q", value)
		},
		Entry("seconds alone", "1790470923"),
		Entry("seconds and a dot", "1790470923."),
		Entry("seconds, a dot and a sign", "1790470923.-"),
		Entry("a dot and microseconds", ".5"),
		Entry("an hour alone", "2026-09-27T01"),
		Entry("a time whose separators are not colons", "2026-09-27T01-02-03"),
		Entry("a conversion after the seconds", "2026-09-27T01:02:03%d"),
	)
	DescribeTable("refuses x-amz-if-match-size that strict_strtoll refuses",
		func(ctx SpecContext, value string) {
			err := op.Run(ctx, &op.DeleteObject{IfMatchSize: new(value)}, f.req(http.MethodDelete, "plain", "small"))
			Expect(err).To(MatchError(op.ErrInvalidArgument), "%q", value)
		},
		Entry("below LLONG_MIN", "-9223372036854775809"),
		Entry("a sign alone", "+"),
		Entry("white space alone", " "),
		Entry("trailing white space", "1 "),
	)
	Describe("on a bucket with MFA delete", func() {
		// small has the null version, written before versioning, and v1 over it.
		var sent *cephtap.Log
		BeforeEach(func(ctx SpecContext) {
			f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketMFAEnabled)
			f.putVersion(ctx, "small", "v1", "one")
			sent = f.written()
		})
		// versions are small's, a delete marker as "marker".
		versions := func(ctx context.Context) []string {
			GinkgoHelper()
			f.site().Settle(f.rec)
			res, err := f.store.ListObjects(ctx, f.rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10})
			Expect(err).NotTo(HaveOccurred())
			var got []string
			for _, e := range res.Entries {
				switch {
				case e.DeleteMarker:
					got = append(got, "marker")
				case e.Key.Instance == "":
					got = append(got, meta.NullInstance)
				default:
					got = append(got, e.Key.Instance)
				}
			}
			return got
		}
		// run deletes small at instance as id, whose x-amz-mfa verified a
		// device of id's user when verified.
		run := func(ctx context.Context, id op.Identity, instance string, verified bool) error {
			r := f.req(http.MethodDelete, "plain", "small")
			r.Identity, r.Object.Instance, r.MFAVerified = id, instance, verified
			return op.Run(ctx, &op.DeleteObject{}, r)
		}
		// expectRefused checks err is ERR_MFA_REQUIRED, which shares
		// AccessDenied and 403 with EACCES and differs in its errno.
		expectRefused := func(err error) {
			GinkgoHelper()
			Expect(err).To(MatchError(op.ErrMFARequired))
			Expect(op.AsError(err).Errno).To(Equal(op.ErrMFARequired.Errno), "ERR_MFA_REQUIRED, not the permission's EACCES")
			Expect(sent.Ops()).To(BeEmpty(), "nothing reaches Ceph")
		}

		DescribeTable("deletes a version only under the owner's verified x-amz-mfa, and writes a delete marker without one",
			func(ctx SpecContext, instance string, verified, refused bool) {
				err := run(ctx, f.alice, instance, verified)
				if refused {
					expectRefused(err)
					return
				}
				Expect(err).NotTo(HaveOccurred())
				if instance == "" {
					Expect(versions(ctx)).To(HaveExactElements("marker", "v1", "null"))
				} else {
					Expect(versions(ctx)).To(And(HaveLen(1), Not(ContainElement(instance))))
				}
			},
			Entry("a version, unverified", "v1", false, true),
			Entry("the null version, unverified, a version as radosgw counts it", "null", false, true),
			Entry("a version, verified", "v1", true, false),
			Entry("the null version, verified", "null", true, false),
			Entry("no version, unverified: the delete marker removes nothing", "", false, false),
		)
		It("counts no requester's code but the owner's, even one the permission lets delete", func(ctx SpecContext) {
			f.env.Authz = &opfakes.FakeAuthorizer{}
			expectRefused(run(ctx, f.bob, "v1", true))
		})
		DescribeTable("checks an admin whom the permission refuses, where radosgw's admin override skips the MFA check",
			func(ctx SpecContext, verified bool) {
				admin := f.bob
				admin.Admin = true
				expectRefused(run(ctx, admin, "v1", verified))
			},
			Entry("unverified", false),
			Entry("with the admin's own code verified, which is not the owner's", true),
		)
		It("lets an admin the permission refuses delete a version under the owner's verified code", func(ctx SpecContext) {
			admin := f.alice
			admin.Admin = true
			fake := &opfakes.FakeAuthorizer{}
			fake.VerifyBucketReturns(op.ErrAccessDenied)
			f.env.Authz = fake
			Expect(run(ctx, admin, "v1", true)).To(Succeed())
			Expect(versions(ctx)).To(Equal([]string{meta.NullInstance}))
		})
		It("returns the permission's own refusal once the owner's code verified", func(ctx SpecContext) {
			fake := &opfakes.FakeAuthorizer{}
			fake.VerifyBucketReturns(op.ErrAccessDenied)
			f.env.Authz = fake
			err := run(ctx, f.alice, "v1", true)
			Expect(err).To(MatchError(op.ErrAccessDenied))
			Expect(op.AsError(err).Errno).To(Equal(op.ErrAccessDenied.Errno), "the permission's EACCES, not ERR_MFA_REQUIRED")
			Expect(sent.Ops()).To(BeEmpty())
		})
		DescribeTable("returns a refusal op.Run never overrides as it is, ahead of the MFA check",
			func(ctx SpecContext, refusal, want error) {
				fake := &opfakes.FakeAuthorizer{}
				fake.VerifyBucketReturns(refusal)
				f.env.Authz = fake
				admin := f.alice
				admin.Admin = true
				Expect(run(ctx, admin, "v1", false)).To(MatchError(want))
				Expect(sent.Ops()).To(BeEmpty())
			},
			Entry("one the authorizer marks first", op.BeforeVerify(op.ErrUserSuspended), op.ErrUserSuspended),
			Entry("one that is no access denial, a tag read's failure", op.ErrInternalError, op.ErrInternalError),
		)
	})
	Describe("on a versioned bucket", func() {
		// listed are small's versions, the latest first.
		listed := func(ctx context.Context) []op.ObjectEntry {
			GinkgoHelper()
			f.site().Settle(f.rec)
			res, err := f.store.ListObjects(ctx, f.rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10})
			Expect(err).NotTo(HaveOccurred())
			return res.Entries
		}
		It("names an account's user's delete marker for the account, under the account's name, as s->owner does", func(ctx SpecContext) {
			f.setBucketFlags(ctx, meta.BucketVersioned)
			f.env.Authz = &opfakes.FakeAuthorizer{}
			const acct = "RGW12345678901234567"
			u := meta.UserInfo{UserID: meta.UserID{ID: "carol"}, DisplayName: "Carol", AccountID: acct}
			r := f.req(http.MethodDelete, "plain", "small")
			r.Identity = op.Identity{User: &u, Owner: meta.AccountOwner(acct), Account: &meta.AccountInfo{ID: acct, Name: "acme"}, OpMask: op.OpTypeAll}
			Expect(op.Run(ctx, &op.DeleteObject{}, r)).To(Succeed())
			marker := listed(ctx)[0]
			Expect(marker.DeleteMarker).To(BeTrue())
			Expect(marker.Owner).To(Equal(meta.AccountOwner(acct)))
			Expect(marker.OwnerDisplayName).To(Equal("acme"))
		})
		DescribeTable("serves a bucket with object lock, a delete marker's included",
			func(ctx SpecContext, instance string) {
				f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketObjLockEnabled)
				f.putVersion(ctx, "small", "v1", "one")
				r := f.req(http.MethodDelete, "plain", "small")
				r.Object.Instance = instance
				Expect(op.Run(ctx, &op.DeleteObject{}, r)).To(Succeed())
				if instance == "" {
					Expect(listed(ctx)).To(And(HaveLen(3), ContainElement(HaveField("DeleteMarker", BeTrue()))))
				} else {
					Expect(listed(ctx)).To(HaveExactElements(And(HaveField("DeleteMarker", BeFalse()), HaveField("Key.Instance", Not(Equal(instance))))))
				}
			},
			Entry("no version", ""),
			Entry("a version", "v1"),
			Entry("the null version", "null"),
		)
	})
	DescribeTable("takes a condition header present with an empty value as radosgw does, and keeps the object",
		func(ctx SpecContext, o *op.DeleteObject, want error) {
			Expect(op.Run(ctx, o, f.req(http.MethodDelete, "plain", "small"))).To(MatchError(want))
			Expect(f.stat(ctx, "small").Exists).To(BeTrue())
		},
		Entry("If-Match, which no ETag is a prefix of", &op.DeleteObject{IfMatch: new("")}, op.ErrPreconditionFailed),
		Entry("x-amz-delete-if-unmodified-since, which parse_date refuses", &op.DeleteObject{UnmodifiedSince: new("")}, op.ErrInvalidArgument),
		Entry("x-amz-if-match-size, which strict_strtoll refuses", &op.DeleteObject{IfMatchSize: new("")}, op.ErrInvalidArgument),
		Entry("x-amz-if-match-last-modified-time, which parse_time refuses", &op.DeleteObject{IfMatchLastModified: new("")}, op.ErrInvalidArgument),
	)
})
