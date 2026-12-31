//go:build integration

package op_test

import (
	"bytes"
	"context"
	"slices"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	authzpkg "github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// newObjectReadSite is an objectReadFixture on a site of the spec's own.
func newObjectReadSite(ctx context.Context) *objectReadFixture {
	GinkgoHelper()
	return newObjectReadSiteOf(ctx, cephsite.Config{}, nil)
}

// newObjectReadSiteOf is newObjectReadSite with cfg's zone and zonegroup, and
// with what edit, unless it is nil, makes of the zone's default placement.
func newObjectReadSiteOf(ctx context.Context, cfg cephsite.Config, edit func(classes map[string]meta.ZoneStorageClass)) *objectReadFixture {
	GinkgoHelper()
	cfg.Now, cfg.Options = smallMtime, map[string]string{
		"rgw_multipart_min_part_size": "1", "rgw_obj_stripe_size": strconv.Itoa(partStripe),
	}
	site := cephsite.Stage(ctx, cfg)
	if edit != nil {
		site.EditZone("", func(p *meta.ZoneParams) { edit(p.PlacementPools["default-placement"].StorageClasses) })
	}
	store, err := site.Open(ctx, nil, driver.Options{})
	Expect(err).NotTo(HaveOccurred())
	f := &objectReadFixture{store: store}
	f.env = &op.Env{
		Zone: store, Users: store, Buckets: store, Objects: store, Usage: store,
		Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}, Conf: objectReadConf(),
	}
	a := store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll})
	f.alice = op.Identity{User: &a.Info, Owner: meta.UserOwner(a.Info.UserID), OpMask: op.OpTypeAll}
	f.rec, err = store.CreateBucket(ctx, op.CreateBucketParams{
		Name: "plain", Owner: f.alice.Owner, Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: f.aliceACL(),
	})
	Expect(err).NotTo(HaveOccurred())
	store.AddObject(f.rec, meta.ObjKey{Name: "small"}, string(payload(1024)), op.PutParams{Attrs: f.aliceACL()})
	return f
}

// aliceACL is the attr of alice's default ACL.
func (f *objectReadFixture) aliceACL() map[string][]byte {
	return map[string][]byte{meta.AttrACL: encodedPolicy(acl.DefaultPolicy(f.alice.Owner, "Alice"))}
}

// setAttrs sets and removes attrs on key's head.
func (f *objectReadFixture) setAttrs(ctx context.Context, key string, set map[string][]byte, rm ...string) {
	GinkgoHelper()
	st, err := f.store.StatObject(ctx, f.rec, meta.ObjKey{Name: key})
	Expect(err).NotTo(HaveOccurred())
	Expect(f.store.SetObjectAttrs(ctx, st, set, rm)).To(Succeed())
}

func encodedTags(s tags.Set) []byte {
	e := denc.NewEncoder()
	s.Encode(e, denc.Squid)
	return e.Bytes()
}

var _ = Describe("GetObjectTagging", cephtest.CheckCluster, func() {
	var f *objectReadFixture
	BeforeEach(func(ctx SpecContext) { f = newObjectReadSite(ctx) })

	DescribeTable("authorizes the tagging action of the instance asked for, with that action's ACL permission",
		func(ctx SpecContext, instance string, want policy.Action) {
			authz := &opfakes.FakeAuthorizer{}
			f.env.Authz = authz
			o := &op.GetObjectTagging{}
			r := f.req("small")
			r.Object.Instance = instance
			Expect(op.Run(ctx, o, r)).To(Succeed())
			Expect(o.Action()).To(Equal(want))
			_, _, a, perm := authz.VerifyObjectArgsForCall(0)
			Expect(a).To(Equal(want))
			Expect(perm).To(Equal(acl.PermFor(want)))
		},
		Entry("no instance", "", policy.S3GetObjectTagging),
		Entry("the null instance", "null", policy.S3GetObjectVersionTagging),
	)
	It("returns no tags for an object without the attr and the decoded set with it, logging no usage", func(ctx SpecContext) {
		o := &op.GetObjectTagging{}
		Expect(op.Run(ctx, o, f.req("small"))).To(Succeed())
		Expect(o.HasTags).To(BeFalse())
		Expect(o.Tags.Tags).To(BeEmpty())

		set := tags.Set{}
		Expect(set.Add("k", "v", tags.MaxObjectTags)).To(Succeed())
		Expect(set.Add("a", "b", tags.MaxObjectTags)).To(Succeed())
		f.setAttrs(ctx, "small", map[string][]byte{tags.Attr: encodedTags(set)})
		o = &op.GetObjectTagging{}
		Expect(op.Run(ctx, o, f.req("small"))).To(Succeed())
		Expect(o.HasTags).To(BeTrue())
		Expect(o.Tags.Tags).To(Equal([]tags.Tag{{Key: "a", Value: "b"}, {Key: "k", Value: "v"}}))
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("reads the URL-encoded text some older objects store", func(ctx SpecContext) {
		f.setAttrs(ctx, "small", map[string][]byte{tags.Attr: []byte("k=v&a=b")})
		o := &op.GetObjectTagging{}
		Expect(op.Run(ctx, o, f.req("small"))).To(Succeed())
		Expect(o.Tags.Tags).To(Equal([]tags.Tag{{Key: "a", Value: "b"}, {Key: "k", Value: "v"}}))
	})
	It("answers UnknownError, radosgw's -EIO, for tags that decode neither way", func(ctx SpecContext) {
		f.setAttrs(ctx, "small", map[string][]byte{tags.Attr: {0}})
		o := &op.GetObjectTagging{}
		err := op.Run(ctx, o, f.req("small"))
		Expect(err).To(MatchError(op.ErrUnknown))
		Expect(err).To(MatchError(denc.ErrShortBuffer), "the binary decoder's error is kept")
	})
	It("is NoSuchKey for a missing object and NoSuchBucket for a missing bucket", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.GetObjectTagging{}, f.req("nope"))).To(MatchError(op.ErrNoSuchKey))
		r := f.req("small")
		r.Bucket = "nobucket"
		Expect(op.Run(ctx, &op.GetObjectTagging{}, r)).To(MatchError(op.ErrNoSuchBucket))
	})
	It("stats the head without a prefetch and leaves it in the request for the authorizer", func(ctx SpecContext) {
		s, ok := f.store.(*cephsite.Store)
		Expect(ok).To(BeTrue())
		head := s.Site.At(s.Head(f.rec, meta.ObjKey{Name: "small"}))
		stats, data := s.Site.Record(cephtap.Reads, head), s.Site.Record(cephtap.Reads, head, cephtap.Has[*radosclient.ReadStep])
		r := f.req("small")
		Expect(op.Run(ctx, &op.GetObjectTagging{}, r)).To(Succeed())
		Expect(stats.Ops()).To(HaveLen(1))
		Expect(data.Ops()).To(BeEmpty())
		Expect(r.ObjState).To(And(HaveField("Exists", BeTrue()), HaveField("Head", BeNil())))
	})
})

var _ = Describe("GetObjectACL", cephtest.CheckCluster, func() {
	var f *objectReadFixture
	BeforeEach(func(ctx SpecContext) { f = newObjectReadSite(ctx) })

	DescribeTable("authorizes the ACL action of the instance asked for, with that action's ACL permission",
		func(ctx SpecContext, instance string, want policy.Action) {
			authz := &opfakes.FakeAuthorizer{}
			f.env.Authz = authz
			o := &op.GetObjectACL{}
			r := f.req("small")
			r.Object.Instance = instance
			Expect(op.Run(ctx, o, r)).To(Succeed())
			Expect(o.Action()).To(Equal(want))
			_, _, a, perm := authz.VerifyObjectArgsForCall(0)
			Expect(a).To(Equal(want))
			Expect(perm).To(Equal(acl.PermReadACP))
		},
		Entry("no instance", "", policy.S3GetObjectAcl),
		Entry("the null instance", "null", policy.S3GetObjectVersionAcl),
	)
	It("returns the stored policy, logging no usage", func(ctx SpecContext) {
		o := &op.GetObjectACL{}
		Expect(op.Run(ctx, o, f.req("small"))).To(Succeed())
		Expect(o.Policy).To(Equal(acl.DefaultPolicy(f.alice.Owner, "Alice")))
		Expect(string(o.Policy.MarshalS3XML())).To(ContainSubstring("<Permission>FULL_CONTROL</Permission>"))
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("generates the bucket owner's default policy when the head has no acl attr", func(ctx SpecContext) {
		f.setAttrs(ctx, "small", nil, meta.AttrACL)
		o := &op.GetObjectACL{}
		Expect(op.Run(ctx, o, f.req("small"))).To(Succeed())
		Expect(o.Policy).To(Equal(acl.DefaultPolicy(f.alice.Owner, "Alice")))
	})
	It("takes that owner from the bucket's ACL, not from the bucket's info", func(ctx SpecContext) {
		bob := meta.UserOwner(meta.UserID{ID: "bob"})
		Expect(f.store.PutBucketAttrs(ctx, f.rec, map[string][]byte{meta.AttrACL: encodedPolicy(acl.DefaultPolicy(bob, "Bob"))}, nil)).To(Succeed())
		f.setAttrs(ctx, "small", nil, meta.AttrACL)
		o := &op.GetObjectACL{}
		Expect(op.Run(ctx, o, f.req("small"))).To(Succeed())
		Expect(o.Policy).To(Equal(acl.DefaultPolicy(bob, "Bob")), "s->bucket_owner is the bucket ACL's owner")
	})
	It("names the bucket owner with no display name when the bucket has no ACL either", func(ctx SpecContext) {
		Expect(f.store.PutBucketAttrs(ctx, f.rec, nil, []string{meta.AttrACL})).To(Succeed())
		f.setAttrs(ctx, "small", nil, meta.AttrACL)
		o := &op.GetObjectACL{}
		Expect(op.Run(ctx, o, f.req("small"))).To(Succeed())
		Expect(o.Policy).To(Equal(acl.DefaultPolicy(f.alice.Owner, "")))
	})
	It("is NoSuchKey for a missing object", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.GetObjectACL{}, f.req("nope"))).To(MatchError(op.ErrNoSuchKey))
	})
	It("answers UnknownError, radosgw's -EIO, for an object ACL that does not decode", func(ctx SpecContext) {
		f.setAttrs(ctx, "small", map[string][]byte{meta.AttrACL: {0xff}})
		Expect(op.Run(ctx, &op.GetObjectACL{}, f.req("small"))).To(MatchError(op.ErrUnknown))
	})
	It("answers UnknownError for a bucket ACL that does not decode when it builds the default", func(ctx SpecContext) {
		Expect(f.store.PutBucketAttrs(ctx, f.rec, map[string][]byte{meta.AttrACL: {0xff}}, nil)).To(Succeed())
		Expect(op.Run(ctx, &op.GetObjectACL{}, f.req("small"))).To(Succeed(),
			"the op itself decodes the bucket ACL only to build a default; OwnerOnly reads no ACL")
		f.setAttrs(ctx, "small", nil, meta.AttrACL)
		Expect(op.Run(ctx, &op.GetObjectACL{}, f.req("small"))).To(MatchError(op.ErrUnknown))
	})
})

var _ = Describe("ObjectACLFor", cephtest.CheckCluster, func() {
	It("warns once for a GetObjectAcl whose authorizer reads the ACL too", func(ctx SpecContext) {
		f := newObjectReadSite(ctx)
		f.setAttrs(ctx, "small", nil, meta.AttrACL)
		authz := &opfakes.FakeAuthorizer{}
		authz.VerifyObjectStub = func(ctx context.Context, r *op.Request, _ policy.Action, _ acl.Permission) error {
			_, err := op.ObjectACLFor(ctx, r.ObjState, r.BucketRec)
			return err
		}
		f.env.Authz = authz
		logs := captureLogs()
		Expect(op.Run(ctx, &op.GetObjectACL{}, f.req("small"))).To(Succeed())
		Expect(authz.VerifyObjectCallCount()).To(Equal(1))
		Expect(strings.Count(logs.String(), noObjectACL)).To(Equal(1), logs.String())
	})
})

var _ = Describe("GetObjectAttributes", cephtest.CheckCluster, func() {
	var f *objectReadFixture
	BeforeEach(func(ctx SpecContext) { f = newObjectReadSite(ctx) })

	It("stats without a prefetch and reports a single-part object's size and no parts, logging no usage", func(ctx SpecContext) {
		o := &op.GetObjectAttributes{Requested: op.AttrETag | op.AttrObjectSize | op.AttrObjectParts | op.AttrStorageClass}
		Expect(op.Run(ctx, o, f.req("small"))).To(Succeed())
		Expect(o.State.Head).To(BeNil())
		Expect(o.State.ETag).To(Equal(md5Hex(payload(1024))))
		Expect(o.ObjSize).To(BeEquivalentTo(1024))
		Expect(o.PartsCount).To(BeNil())
		Expect(o.Parts).To(BeEmpty())
		Expect(o.PartsTruncated).To(BeFalse())
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("ignores the GetObject inputs radosgw's get_params for it never reads", func(ctx SpecContext) {
		five := 5
		o := &op.GetObjectAttributes{}
		o.GetData, o.Range, o.IfMatch, o.IfNoneMatch = true, "bytes=0-1", `"nope"`, `"`+md5Hex(payload(1024))+`"`
		o.IfModifiedSince, o.IfUnmodifiedSince = "yesterday", "yesterday"
		o.PartNumber, o.Torrent, o.ResponseOverrides = &five, true, map[string]string{"Content-Type": "a\r\nb"}
		Expect(op.Run(ctx, o, f.req("small"))).To(Succeed())
		Expect(o.State.Head).To(BeNil(), "no data, so no prefetch")
		Expect(o.Partial).To(BeFalse())
		Expect([]uint64{o.Offset, o.Length}).To(Equal([]uint64{0, 1024}))
	})
	It("answers NoSuchKey for a missing object and NoSuchBucket for a missing bucket", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.GetObjectAttributes{}, f.req("nope"))).To(MatchError(op.ErrNoSuchKey))
		r := f.req("small")
		r.Bucket = "nobucket"
		Expect(op.Run(ctx, &op.GetObjectAttributes{}, r)).To(MatchError(op.ErrNoSuchBucket))
	})

	Describe("authorization", func() {
		var authz *opfakes.FakeAuthorizer
		// deny refuses the actions named and allows every other.
		deny := func(actions ...policy.Action) {
			authz.VerifyObjectCalls(func(_ context.Context, _ *op.Request, a policy.Action, _ acl.Permission) error {
				if slices.Contains(actions, a) {
					return op.ErrAccessDenied
				}
				return nil
			})
		}
		actions := func() []policy.Action {
			var got []policy.Action
			for i := range authz.VerifyObjectCallCount() {
				_, _, a, perm := authz.VerifyObjectArgsForCall(i)
				Expect(perm).To(Equal(acl.PermRead), "%v asks READ", a)
				got = append(got, a)
			}
			return got
		}
		Context("on Tentacle", cephtest.On(denc.Tentacle), func() {
			BeforeEach(func() {
				authz = &opfakes.FakeAuthorizer{}
				f.env.Authz = authz
			})
			It("allows a request both s3:GetObject and s3:GetObjectAttributes allow, asking for them in that order", func(ctx SpecContext) {
				Expect(op.Run(ctx, &op.GetObjectAttributes{}, f.req("small"))).To(Succeed())
				Expect(actions()).To(Equal([]policy.Action{policy.S3GetObject, policy.S3GetObjectAttributes}))
			})
			It("refuses a request s3:GetObject refuses without asking for s3:GetObjectAttributes, which would allow it", func(ctx SpecContext) {
				deny(policy.S3GetObject)
				err := op.Run(ctx, &op.GetObjectAttributes{}, f.req("small"))
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.AsError(err).Message).To(BeEmpty(), "unlike GetObject, it names no missing permission")
				Expect(actions()).To(Equal([]policy.Action{policy.S3GetObject}))
			})
			It("refuses a request s3:GetObjectAttributes refuses though s3:GetObject allows it", func(ctx SpecContext) {
				deny(policy.S3GetObjectAttributes)
				err := op.Run(ctx, &op.GetObjectAttributes{}, f.req("small"))
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.IsBeforeVerify(err)).To(BeFalse())
				Expect(op.AsError(err).Message).To(BeEmpty())
				Expect(actions()).To(Equal([]policy.Action{policy.S3GetObject, policy.S3GetObjectAttributes}))
			})
			// versionCase is the actions the authorizer refuses, whether the
			// request is refused, and the actions it is asked for, in order.
			type versionCase struct {
				denied  []policy.Action
				refused bool
				asked   []policy.Action
			}
			DescribeTable("asks for both version actions for a version, and refuses when either refuses",
				func(ctx SpecContext, c versionCase) {
					deny(c.denied...)
					r := f.req("small")
					r.Object.Instance = "null"
					err := op.Run(ctx, &op.GetObjectAttributes{}, r)
					if c.refused {
						Expect(err).To(MatchError(op.ErrAccessDenied))
					} else {
						Expect(err).NotTo(HaveOccurred())
					}
					Expect(actions()).To(Equal(c.asked))
				},
				Entry("both allowed", versionCase{asked: []policy.Action{policy.S3GetObjectVersion, policy.S3GetObjectVersionAttributes}}),
				Entry("s3:GetObjectVersion refused", versionCase{
					denied: []policy.Action{policy.S3GetObjectVersion}, refused: true, asked: []policy.Action{policy.S3GetObjectVersion},
				}),
				Entry("s3:GetObjectVersionAttributes refused", versionCase{
					denied: []policy.Action{policy.S3GetObjectVersionAttributes}, refused: true,
					asked: []policy.Action{policy.S3GetObjectVersion, policy.S3GetObjectVersionAttributes},
				}),
				Entry("the current object's actions, which a version does not ask for, refused", versionCase{
					denied: []policy.Action{policy.S3GetObject, policy.S3GetObjectAttributes},
					asked:  []policy.Action{policy.S3GetObjectVersion, policy.S3GetObjectVersionAttributes},
				}),
			)
			It("returns an error of the second action that is no access denial", func(ctx SpecContext) {
				authz.VerifyObjectReturnsOnCall(1, op.ErrUnknown)
				Expect(op.Run(ctx, &op.GetObjectAttributes{}, f.req("small"))).To(MatchError(op.ErrUnknown))
				Expect(actions()).To(Equal([]policy.Action{policy.S3GetObject, policy.S3GetObjectAttributes}))
			})
			It("lets an admin through a refusal of the second action, as Run lets one through any access denial", func(ctx SpecContext) {
				deny(policy.S3GetObjectAttributes)
				r := f.req("small")
				r.Identity.Admin = true
				Expect(op.Run(ctx, &op.GetObjectAttributes{}, r)).To(Succeed())
			})
			It("returns a refusal made before verify_permission, such as a missing object's, from the first action alone", func(ctx SpecContext) {
				authz.VerifyObjectReturns(op.BeforeVerify(op.ErrAccessDenied))
				err := op.Run(ctx, &op.GetObjectAttributes{}, f.req("nope"))
				Expect(op.IsBeforeVerify(err)).To(BeTrue())
				Expect(actions()).To(Equal([]policy.Action{policy.S3GetObject}))
			})
			It("returns an error that is no access denial from the first action alone", func(ctx SpecContext) {
				authz.VerifyObjectReturns(op.ErrUnknown)
				Expect(op.Run(ctx, &op.GetObjectAttributes{}, f.req("small"))).To(MatchError(op.ErrUnknown))
				Expect(actions()).To(Equal([]policy.Action{policy.S3GetObject}))
			})
		})
		Context("on Squid", cephtest.On(denc.Squid), func() {
			BeforeEach(func() {
				authz = &opfakes.FakeAuthorizer{}
				f.env.Authz = authz
			})
			It("lets the read action alone decide, for the current object and a version, never asking for the actions Squid lacks", func(ctx SpecContext) {
				deny(policy.S3GetObject)
				Expect(op.Run(ctx, &op.GetObjectAttributes{}, f.req("small"))).To(MatchError(op.ErrAccessDenied))
				Expect(actions()).To(Equal([]policy.Action{policy.S3GetObject}))
				authz.VerifyObjectCalls(nil)
				authz.VerifyObjectReturns(nil)
				r := f.req("small")
				r.Object.Instance = "null"
				Expect(op.Run(ctx, &op.GetObjectAttributes{}, r)).To(Succeed())
				Expect(actions()).To(Equal([]policy.Action{policy.S3GetObject, policy.S3GetObjectVersion}))
			})
		})

		// These run the evaluator, so each action is decided as any other
		// object permission is: the identity's and the bucket's policies, then
		// the object's ACL, where op_to_perm maps both actions to READ
		// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.h#L247-L265).
		Describe("by the policies and ACL grants that decide", func() {
			var bob op.Identity
			// objectKey is the object a spec reads: plain's small, or the
			// version v1 of v when versioned.
			objectKey := func(versioned bool) meta.ObjKey {
				if versioned {
					return meta.ObjKey{Name: "v", Instance: "v1"}
				}
				return meta.ObjKey{Name: "small"}
			}
			BeforeEach(func(ctx SpecContext) {
				f.env.Authz = authzpkg.New(authzpkg.DefaultConfig(f.store.Release()))
				b := f.store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "bob"}, DisplayName: "Bob", OpMask: op.OpTypeAll})
				bob = op.Identity{User: &b.Info, Owner: meta.UserOwner(b.Info.UserID), OpMask: op.OpTypeAll}
				_, err := f.store.PutObject(ctx, f.rec, objectKey(true), bytes.NewReader(payload(16)), op.PutParams{
					Size: 16, Attrs: map[string][]byte{meta.AttrACL: encodedPolicy(acl.DefaultPolicy(f.alice.Owner, "Alice"))},
				})
				Expect(err).NotTo(HaveOccurred())
			})
			// bobMay sets plain's bucket policy to statements naming bob, each
			// an effect and an action on every object of plain.
			bobMay := func(ctx context.Context, stmts ...[2]string) {
				GinkgoHelper()
				parts := make([]string, 0, len(stmts))
				for _, st := range stmts {
					parts = append(parts, `{"Effect":"`+st[0]+`","Principal":{"AWS":["arn:aws:iam:::user/bob"]},"Action":"`+st[1]+`","Resource":"arn:aws:s3:::plain/*"}`)
				}
				doc := `{"Version":"2012-10-17","Statement":[` + strings.Join(parts, ",") + `]}`
				Expect(f.store.PutBucketAttrs(ctx, f.rec, map[string][]byte{op.AttrIAMPolicy: []byte(doc)}, nil)).To(Succeed())
			}
			// grantBobRead gives bob READ in key's ACL.
			grantBobRead := func(ctx context.Context, key meta.ObjKey) {
				GinkgoHelper()
				p := acl.DefaultPolicy(f.alice.Owner, "Alice")
				p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("bob"), Name: "Bob", Permission: acl.PermRead})
				st, err := f.store.StatObject(ctx, f.rec, key)
				Expect(err).NotTo(HaveOccurred())
				Expect(f.store.SetObjectAttrs(ctx, st, map[string][]byte{meta.AttrACL: encodedPolicy(p)}, nil)).To(Succeed())
			}
			bobReads := func(ctx context.Context, key meta.ObjKey) error {
				r := f.req(key.Name)
				r.Object, r.Identity = key, bob
				return op.Run(ctx, &op.GetObjectAttributes{Requested: op.AttrETag | op.AttrObjectSize}, r)
			}
			// access is one spec's case: what bob holds on the object it reads,
			// and whether GetObjectAttributes serves him.
			type access struct {
				// versioned reads the version v1 of v, not plain's small.
				versioned bool
				// aclRead grants bob READ in the object's ACL.
				aclRead bool
				// policy is plain's bucket policy for bob; none when empty.
				policy [][2]string
				served bool
			}
			decide := func(ctx context.Context, c access) {
				GinkgoHelper()
				key := objectKey(c.versioned)
				if len(c.policy) > 0 {
					bobMay(ctx, c.policy...)
				}
				if c.aclRead {
					grantBobRead(ctx, key)
				}
				err := bobReads(ctx, key)
				if c.served {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(op.IsBeforeVerify(err)).To(BeFalse())
			}
			allows := func(a string) [2]string { return [2]string{"Allow", a} }
			denies := func(a string) [2]string { return [2]string{"Deny", a} }
			// actionPair is the two actions a request needs, and the pair the
			// other kind of request needs.
			type actionPair struct {
				name                  string
				versioned             bool
				read, attrs           string
				otherRead, otherAttrs string
			}

			// v20.2.4 serves every request here that either action allows.
			Context("on Tentacle, needing both actions as Amazon S3 does", cephtest.On(denc.Tentacle), func() {
				for _, p := range []actionPair{
					{"for the current object", false, "s3:GetObject", "s3:GetObjectAttributes", "s3:GetObjectVersion", "s3:GetObjectVersionAttributes"},
					{"for a named version", true, "s3:GetObjectVersion", "s3:GetObjectVersionAttributes", "s3:GetObject", "s3:GetObjectAttributes"},
				} {
					DescribeTable(p.name+", "+p.read+" and "+p.attrs,
						func(ctx SpecContext, c access) {
							c.versioned = p.versioned
							decide(ctx, c)
						},
						Entry("a policy allowing "+p.read+" alone is refused", access{policy: [][2]string{allows(p.read)}}),
						Entry("a policy allowing "+p.attrs+" alone is refused", access{policy: [][2]string{allows(p.attrs)}}),
						Entry("a policy allowing both is served", access{policy: [][2]string{allows(p.read), allows(p.attrs)}, served: true}),
						Entry("a policy allowing "+p.otherRead+" and "+p.otherAttrs+" is refused",
							access{policy: [][2]string{allows(p.otherRead), allows(p.otherAttrs)}}),
						Entry("a Deny of "+p.read+" refuses what both are allowed",
							access{policy: [][2]string{allows(p.read), allows(p.attrs), denies(p.read)}}),
						Entry("a Deny of "+p.attrs+" refuses what both are allowed",
							access{policy: [][2]string{allows(p.read), allows(p.attrs), denies(p.attrs)}}),
						Entry("an ACL READ grant with no policy satisfies both", access{aclRead: true, served: true}),
						Entry("a Deny of "+p.read+" refuses an ACL READ grantee", access{aclRead: true, policy: [][2]string{denies(p.read)}}),
						Entry("a Deny of "+p.attrs+" refuses an ACL READ grantee", access{aclRead: true, policy: [][2]string{denies(p.attrs)}}),
						Entry("neither a grant nor a policy is refused", access{}),
					)
				}
			})
			Context("on Squid, needing the read action alone, as it has no s3:GetObjectAttributes", cephtest.On(denc.Squid), func() {
				DescribeTable("for the current object and for a named version",
					func(ctx SpecContext, c access) { decide(ctx, c) },
					Entry("a policy allowing s3:GetObject alone is served", access{policy: [][2]string{allows("s3:GetObject")}, served: true}),
					Entry("a Deny of s3:GetObject refuses an ACL READ grantee", access{aclRead: true, policy: [][2]string{denies("s3:GetObject")}}),
					Entry("an ACL READ grant with no policy is served", access{aclRead: true, served: true}),
					Entry("a policy allowing s3:GetObjectVersion alone is served for a version",
						access{versioned: true, policy: [][2]string{allows("s3:GetObjectVersion")}, served: true}),
					Entry("a Deny of s3:GetObjectVersion refuses an ACL READ grantee of a version",
						access{versioned: true, aclRead: true, policy: [][2]string{denies("s3:GetObjectVersion")}}),
					Entry("an ACL READ grant with no policy is served for a version", access{versioned: true, aclRead: true, served: true}),
				)
			})
		})
	})
})
