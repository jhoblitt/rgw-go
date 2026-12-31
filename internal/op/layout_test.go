//go:build integration

package op_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("GetObjectLayout", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		env   *op.Env
		// alice owns plain and holds no cap; carol holds admin=read and
		// neither owns plain nor holds a grant on it.
		alice, carol op.Identity
	)
	identityOf := func(rec *op.UserRecord) op.Identity {
		return op.Identity{User: &rec.Info, Owner: meta.UserOwner(rec.Info.UserID), OpMask: rec.Info.OpMask, Caps: rec.Info.Caps}
	}
	withCaps := func(caps meta.Caps) op.Identity {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "dave"}
		u.Caps = caps
		return op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps}
	}
	admin := func() op.Identity {
		id := withCaps(nil)
		id.Admin = true
		return id
	}
	setBucket := func(ctx context.Context, f func(*op.BucketRecord)) {
		GinkgoHelper()
		rec, err := store.GetBucket(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		f(rec)
		Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
	}
	BeforeEach(func(ctx SpecContext) {
		store = cephsite.New(ctx, cephsite.Config{})
		alice = identityOf(store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll}))
		carol = identityOf(store.AddUser(meta.UserInfo{
			UserID: meta.UserID{ID: "carol"}, DisplayName: "Carol", OpMask: op.OpTypeAll, Caps: meta.Caps{"admin": meta.CapRead},
		}))
		env = &op.Env{
			Zone: store, Users: store, Buckets: store, Objects: store, Layout: store,
			Authz: authz.New(authz.DefaultConfig(store.Release())), Metrics: op.NopMetrics{},
		}
		aliceACL := encodedPolicy(acl.DefaultPolicy(alice.Owner, "Alice"))
		rec, err := store.CreateBucket(ctx, op.CreateBucketParams{
			Name: "plain", Owner: alice.Owner, Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs: map[string][]byte{meta.AttrACL: aliceACL},
		})
		Expect(err).NotTo(HaveOccurred())
		for _, key := range []meta.ObjKey{{Name: "k"}, {Name: "v", Instance: "v1"}, {Name: "v", Instance: "v2"}} {
			if key.Instance == "v1" {
				setBucket(ctx, func(b *op.BucketRecord) { b.Info.Flags |= meta.BucketVersioned })
				rec, err = store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
			}
			_, err := store.PutObject(ctx, rec, key, strings.NewReader(key.Instance), op.PutParams{
				Size: int64(len(key.Instance)), Attrs: map[string][]byte{meta.AttrACL: aliceACL},
			})
			Expect(err).NotTo(HaveOccurred())
		}
	})
	request := func(id op.Identity, key meta.ObjKey, hdr ...string) *op.Request {
		r := &op.Request{
			Method: http.MethodGet, Bucket: "plain", Object: key, Identity: id, Env: env,
			Header: http.Header{}, Query: url.Values{"layout": {""}}, ContentLength: -1,
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		return r
	}
	run := func(ctx context.Context, r *op.Request) (*op.GetObjectLayout, error) {
		o := &op.GetObjectLayout{}
		return o, op.Run(ctx, o, r)
	}
	// laidOut is the head object o's document names.
	laidOut := func(o *op.GetObjectLayout) string {
		GinkgoHelper()
		var b bytes.Buffer
		n, err := o.Document.WriteTo(&b)
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(Equal(o.Document.Len()))
		var doc struct {
			Head struct{ OID string }
		}
		Expect(json.Unmarshal(b.Bytes(), &doc)).To(Succeed())
		return doc.Head.OID
	}
	// headOf is the head object of key in plain.
	headOf := func(ctx context.Context, key meta.ObjKey) string {
		GinkgoHelper()
		rec, err := store.GetBucket(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		_, _, oid := store.Head(rec, key)
		return oid
	}

	It("lays out the head Init read for a holder of admin=read who neither owns the bucket nor holds a grant", func(ctx SpecContext) {
		reads := store.Site.Record(cephtap.Reads, cephtap.Object(headOf(ctx, meta.ObjKey{Name: "k"})))
		r := request(carol, meta.ObjKey{Name: "k"})
		o, err := run(ctx, r)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.ObjState.Key).To(Equal(meta.ObjKey{Name: "k"}))
		Expect(r.ObjState.Exists).To(BeTrue())
		Expect(reads.Ops()).To(HaveLen(1), "the read Init made of the head")
		Expect(laidOut(o)).To(Equal(headOf(ctx, meta.ObjKey{Name: "k"})))
	})

	DescribeTable("refuses AccessDenied without admin=read, laying nothing out, as check_cap's -EPERM",
		func(ctx SpecContext, id func() op.Identity) {
			o, err := run(ctx, request(id(), meta.ObjKey{Name: "k"}))
			Expect(err).To(MatchError(op.ErrAccessDenied))
			Expect(op.IsBeforeVerify(err)).To(BeFalse(), "verify_permission's refusal, which an admin's override passes")
			Expect(o.Document).To(BeNil())
		},
		Entry("the bucket's owner", func() op.Identity { return alice }),
		Entry("admin=write alone", func() op.Identity { return withCaps(meta.Caps{"admin": meta.CapWrite}) }),
		Entry("every other cap type at *", func() op.Identity {
			return withCaps(meta.Caps{
				"users": meta.CapAll, "buckets": meta.CapAll, "metadata": meta.CapAll, "usage": meta.CapAll,
				"zone": meta.CapAll, "info": meta.CapAll, "user-info-without-keys": meta.CapAll,
			})
		}),
		Entry("an anonymous requester", op.Anonymous),
	)

	It("lets an admin identity through without the cap, as rgw_process_authenticated overrides verify_permission", func(ctx SpecContext) {
		o, err := run(ctx, request(admin(), meta.ObjKey{Name: "k"}))
		Expect(err).NotTo(HaveOccurred())
		Expect(laidOut(o)).To(Equal(headOf(ctx, meta.ObjKey{Name: "k"})))
	})

	It("refuses an admin without READ in its op mask, which verify_op_mask decides before any override", func(ctx SpecContext) {
		id := admin()
		id.Caps = meta.Caps{"admin": meta.CapRead}
		id.OpMask = op.OpTypeWrite
		o, err := run(ctx, request(id, meta.ObjKey{Name: "k"}))
		Expect(err).To(MatchError(op.ErrAccessDenied))
		Expect(o.Document).To(BeNil())
	})

	DescribeTable("answers a missing object by read_obj_policy's rule, before the cap check",
		func(ctx SpecContext, id func() op.Identity, want error) {
			o, err := run(ctx, request(id(), meta.ObjKey{Name: "nope"}))
			Expect(err).To(MatchError(want))
			Expect(op.IsBeforeVerify(err)).To(BeTrue(), "read_permissions' refusal, which no override passes")
			Expect(o.Document).To(BeNil())
		},
		Entry("NoSuchKey to the bucket's owner, who may list it and holds no cap", func() op.Identity { return alice }, op.ErrNoSuchKey),
		Entry("AccessDenied to a holder of the cap who may not list the bucket", func() op.Identity { return carol }, op.ErrAccessDenied),
		Entry("NoSuchKey to an admin", admin, op.ErrNoSuchKey),
	)

	// Each refusal below radosgw makes before verify_permission, so neither
	// the cap nor an admin's override passes it.
	DescribeTable("makes init_permissions' and read_permissions' refusals before the cap check",
		func(ctx SpecContext, change func(context.Context) op.Identity, want error) {
			id := change(ctx)
			o, err := run(ctx, request(id, meta.ObjKey{Name: "k"}))
			Expect(err).To(MatchError(want))
			Expect(op.IsBeforeVerify(err)).To(BeTrue())
			Expect(o.Document).To(BeNil())
		},
		Entry("a suspended bucket", func(ctx context.Context) op.Identity {
			setBucket(ctx, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketSuspended })
			return carol
		}, op.ErrUserSuspended),
		Entry("a bucket policy that does not parse", func(ctx context.Context) op.Identity {
			setBucket(ctx, func(rec *op.BucketRecord) { rec.Attrs[op.AttrIAMPolicy] = []byte("{") })
			return carol
		}, op.ErrAccessDenied),
		Entry("a public-access block that does not decode", func(ctx context.Context) op.Identity {
			setBucket(ctx, func(rec *op.BucketRecord) { rec.Attrs[op.AttrPublicAccess] = []byte{0xff} })
			return carol
		}, op.ErrAccessDenied),
		Entry("a bucket ACL that does not decode", func(ctx context.Context) op.Identity {
			setBucket(ctx, func(rec *op.BucketRecord) { rec.Attrs[meta.AttrACL] = []byte{0xff} })
			return carol
		}, op.ErrUnknown),
		Entry("an object ACL that does not decode", func(ctx context.Context) op.Identity {
			rec, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			_, err = store.PutObject(ctx, rec, meta.ObjKey{Name: "k"}, strings.NewReader(""), op.PutParams{
				Attrs: map[string][]byte{meta.AttrACL: {0xff}},
			})
			Expect(err).NotTo(HaveOccurred())
			return carol
		}, op.ErrUnknown),
		Entry("an identity policy that does not decode", func(context.Context) op.Identity {
			id := carol
			id.Attrs = map[string][]byte{meta.AttrPrefix + "user-policy": []byte("garbage")}
			return id
		}, op.ErrAccessDenied),
	)

	It("serves a holder of the cap who belongs to an IAM group, and logs no refusal of the group member", func(ctx SpecContext) {
		logs := captureLogs()
		u := *carol.User
		u.GroupIDs = []string{"g1"}
		member := carol
		member.User = &u
		o, err := run(ctx, request(member, meta.ObjKey{Name: "k"}))
		Expect(err).NotTo(HaveOccurred())
		Expect(laidOut(o)).To(Equal(headOf(ctx, meta.ObjKey{Name: "k"})))
		Expect(logs.String()).NotTo(ContainSubstring("refusing an iam group member"))
	})

	// Each refusal below is one verify_object_permission would make of carol
	// with a READ grant on k, which radosgw's check_caps never consults.
	DescribeTable("evaluates no ACL or policy, so a check verify_object_permission makes refuses no holder of the cap",
		func(ctx SpecContext, change func(context.Context), hdr ...string) {
			p := acl.DefaultPolicy(alice.Owner, "Alice")
			p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("carol"), Name: "Carol", Permission: acl.PermRead})
			rec, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			_, err = store.PutObject(ctx, rec, meta.ObjKey{Name: "k"}, strings.NewReader(""), op.PutParams{
				Attrs: map[string][]byte{meta.AttrACL: encodedPolicy(p)},
			})
			Expect(err).NotTo(HaveOccurred())
			change(ctx)
			o, err := run(ctx, request(carol, meta.ObjKey{Name: "k"}, hdr...))
			Expect(err).NotTo(HaveOccurred())
			Expect(laidOut(o)).To(Equal(headOf(ctx, meta.ObjKey{Name: "k"})))
		},
		Entry("a bucket policy denying the holder s3:*", func(ctx context.Context) {
			const deny = `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":{"AWS":["arn:aws:iam:::user/carol"]},` +
				`"Action":"s3:*","Resource":["arn:aws:s3:::plain","arn:aws:s3:::plain/*"]}]}`
			setBucket(ctx, func(rec *op.BucketRecord) { rec.Attrs[op.AttrIAMPolicy] = []byte(deny) })
		}),
		Entry("an x-amz-expected-bucket-owner naming another owner", func(context.Context) {}, "X-Amz-Expected-Bucket-Owner", "someone"),
		Entry("an object ACL with no grant to the holder", func(ctx context.Context) {
			rec, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			_, err = store.PutObject(ctx, rec, meta.ObjKey{Name: "k"}, strings.NewReader(""), op.PutParams{
				Attrs: map[string][]byte{meta.AttrACL: encodedPolicy(acl.DefaultPolicy(alice.Owner, "Alice"))},
			})
			Expect(err).NotTo(HaveOccurred())
		}),
		Entry("a requester-pays bucket and no x-amz-request-payer", func(ctx context.Context) {
			setBucket(ctx, func(rec *op.BucketRecord) { rec.Info.RequesterPays = true })
		}),
	)

	DescribeTable("lays out the version StatObject resolves",
		func(ctx SpecContext, named, want meta.ObjKey) {
			o, err := run(ctx, request(carol, named))
			Expect(err).NotTo(HaveOccurred())
			Expect(laidOut(o)).To(Equal(headOf(ctx, want)))
		},
		Entry("the current one for a key named without a versionId", meta.ObjKey{Name: "v"}, meta.ObjKey{Name: "v", Instance: "v2"}),
		Entry("the one a versionId names", meta.ObjKey{Name: "v", Instance: "v1"}, meta.ObjKey{Name: "v", Instance: "v1"}),
	)

	It("answers the layout's error as the request's, with no document", func(ctx SpecContext) {
		rec, err := store.GetBucket(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		pool, ns, oid := store.Head(rec, meta.ObjKey{Name: "k"})
		store.Site.Edit(pool, ns, oid, func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrManifest) })
		o, err := run(ctx, request(carol, meta.ObjKey{Name: "k"}))
		Expect(err).To(MatchError(op.ErrInternalError))
		Expect(o.Document).To(BeNil())
	})
})
