//go:build integration

package op_test

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// blockPublicACLs has plain block public ACLs, through s.
func blockPublicACLs(ctx context.Context, s op.BucketStore) {
	GinkgoHelper()
	editBucket(ctx, s, func(rec *op.BucketRecord) {
		rec.Attrs[op.AttrPublicAccess] = publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})
	})
}

var _ = Describe("PutObjectACL", cephtest.CheckCluster, func() {
	var f *writeFixture
	BeforeEach(func(ctx SpecContext) { f = newWriteSite(ctx) })

	DescribeTable("is radosgw's put_acls at object scope, a write of the action the instance selects",
		func(ctx SpecContext, instance string, want policy.Action, wantErr error) {
			fake := &opfakes.FakeAuthorizer{}
			f.env.Authz = fake
			o := &op.PutObjectACL{Build: func(p acl.Policy) (acl.Policy, error) { return p, nil }}
			r := f.req(http.MethodPut, "plain", "small")
			r.Object.Instance = instance
			if instance == "v1" {
				f.setBucketFlags(ctx, meta.BucketVersioned)
				f.putVersion(ctx, "small", instance, "one")
			}
			err := op.Run(ctx, o, r)
			if wantErr == nil {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(wantErr))
			}
			Expect(o.Name()).To(Equal("put_acls"))
			Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
			Expect(o.Action()).To(Equal(want))
			_, _, a, perm := fake.VerifyObjectArgsForCall(0)
			Expect(a).To(Equal(want))
			Expect(perm).To(Equal(acl.PermFor(want)))
		},
		Entry("no instance", "", policy.S3PutObjectAcl, nil),
		Entry("the null instance, the plain object on a bucket whose versioning was never enabled", "null", policy.S3PutObjectVersionAcl, nil),
		Entry("a version", "v1", policy.S3PutObjectVersionAcl, nil),
	)
	// Every attr write gives the head a new tag, as RGWRados::set_attrs does
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6852-L6861 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7466-L7475 at v20.2.4).
	It("builds the new policy from the stored one and stores it, keeping every other attr", func(ctx SpecContext) {
		before := f.stat(ctx, "small")
		var existing acl.Policy
		newP := publicReadOf(f.alice.Owner)
		o := &op.PutObjectACL{Build: func(p acl.Policy) (acl.Policy, error) {
			existing = p
			return newP, nil
		}}
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "small"))).To(Succeed())
		Expect(encodedPolicy(existing)).To(Equal(f.aliceACL))
		after := f.stat(ctx, "small")
		Expect(after.Attrs).To(HaveKeyWithValue(meta.AttrACL, encodedPolicy(newP)))
		for k, v := range before.Attrs {
			if k != meta.AttrACL && k != meta.AttrIDTag {
				Expect(after.Attrs).To(HaveKeyWithValue(k, v))
			}
		}
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("passes the object's whole attr set with the ACL replaced to the store", func(ctx SpecContext) {
		f.setHeadAttrs(ctx, f.store, "small", map[string][]byte{tags.Attr: encodedTags(tags.Set{})})
		newP := publicReadOf(f.alice.Owner)
		r := f.req(http.MethodPut, "plain", "small")
		f.site().Site.ResetCounters()
		Expect(op.Run(ctx, &op.PutObjectACL{Build: func(acl.Policy) (acl.Policy, error) { return newP, nil }}, r)).To(Succeed())
		w, st := f.writeOfHead(r.Object), r.ObjState
		Expect(w.guard).To(Equal(st.Attrs[meta.AttrIDTag]), "over the head Init read")
		want := maps.Clone(st.Attrs)
		want[meta.AttrACL], want[meta.AttrIDTag] = encodedPolicy(newP), w.set[meta.AttrIDTag]
		Expect(w.set).To(Equal(want))
		Expect(w.set).To(And(HaveKey(tags.Attr), HaveKey(meta.AttrETag)))
		Expect(w.rm).To(BeEmpty())
		Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrACL, f.aliceACL), "the state's own attrs are not changed")
	})
	It("gives Build the default policy of the bucket's owner for an object without an ACL", func(ctx SpecContext) {
		_, err := f.store.PutObject(ctx, f.rec, meta.ObjKey{Name: "bare"}, http.NoBody, op.PutParams{Size: 0})
		Expect(err).NotTo(HaveOccurred())
		var existing acl.Policy
		o := &op.PutObjectACL{Build: func(p acl.Policy) (acl.Policy, error) {
			existing = p
			return p, nil
		}}
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "bare"))).To(Succeed())
		Expect(encodedPolicy(existing)).To(Equal(f.aliceACL))
	})
	It("returns Build's error and stores nothing", func(ctx SpecContext) {
		o := &op.PutObjectACL{Build: func(acl.Policy) (acl.Policy, error) {
			return acl.Policy{}, op.ErrAccessDenied.WithMessage("Cannot modify ACL Owner")
		}}
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "small"))).To(MatchError(op.ErrAccessDenied))
		Expect(f.stat(ctx, "small").Attrs).To(HaveKeyWithValue(meta.AttrACL, f.aliceACL))
	})
	It("refuses a public policy under a block of public ACLs", func(ctx SpecContext) {
		f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})})
		o := &op.PutObjectACL{Build: func(acl.Policy) (acl.Policy, error) { return publicReadOf(f.alice.Owner), nil }}
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "small"))).To(MatchError(op.ErrAccessDenied))
		Expect(f.stat(ctx, "small").Attrs).To(HaveKeyWithValue(meta.AttrACL, f.aliceACL))
	})
	It("stores a private policy under a block of public ACLs", func(ctx SpecContext) {
		f.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: publicAccessAttr(acl.PublicAccessBlock{BlockPublicACLs: true})})
		o := &op.PutObjectACL{Build: func(p acl.Policy) (acl.Policy, error) { return p, nil }}
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "small"))).To(Succeed())
	})
	Describe("a write that loses a race", func() {
		var (
			other *cephsite.Gateway
			small meta.ObjKey
		)
		BeforeEach(func(ctx SpecContext) { other, small = f.rival(ctx), meta.ObjKey{Name: "small"} })
		// loseTo has another gateway's write of the object's attrs win against
		// each of the request's next n.
		loseTo := func(n int, attrs map[string][]byte) {
			GinkgoHelper()
			f.loseRaces(n, f.headOf(small), func(ctx context.Context) { f.setHeadAttrs(ctx, other, "small", attrs) })
		}
		keep := func(p acl.Policy) (acl.Policy, error) { return p, nil }
		// publicRead asks for an ACL other than the one every read finds, so
		// that no retry finds it already in place.
		publicRead := func(acl.Policy) (acl.Policy, error) { return publicReadOf(f.alice.Owner), nil }
		It("is retried after the head is read again, and answers ConcurrentModification after the last try, where radosgw answers success", func(ctx SpecContext) {
			loseTo(16, map[string][]byte{meta.AttrACL: f.aliceACL})
			head := f.headOf(small)
			reads := f.watch(cephtap.Reads, f.site().Site.At(head.pool, head.ns, head.oid))
			Expect(op.Run(ctx, &op.PutObjectACL{Build: publicRead}, f.req(http.MethodPut, "plain", "small"))).To(MatchError(op.ErrConcurrentModification),
				"rgw_op.cc:5925-5927 at v19.2.6 answers 0")
			Expect(f.answers(head)).To(And(HaveLen(16), HaveEach(lost)), "the first try and retry_raced_bucket_write's fifteen")
			Expect(reads.Hits()).To(Equal(16), "Init's read and one before each retry")
		})
		It("stores the ACL over the head the winning retry read", func(ctx SpecContext) {
			loseTo(1, map[string][]byte{meta.AttrETag: []byte("new")})
			r := f.req(http.MethodPut, "plain", "small")
			Expect(op.Run(ctx, &op.PutObjectACL{Build: publicRead}, r)).To(Succeed())
			head := f.headOf(small)
			Expect(f.answers(head)).To(HaveExactElements(lost, landed))
			w := headWriteOf(f.site().Site.LastWrite(head.pool, head.ns, head.oid))
			Expect(w.guard).To(Equal(r.ObjState.Attrs[meta.AttrIDTag]))
			Expect(w.set).To(HaveKeyWithValue(meta.AttrETag, []byte("new")), "the retry writes back the attrs it read")
			Expect(f.stat(ctx, "small").Attrs).To(And(HaveKeyWithValue(meta.AttrETag, []byte("new")),
				HaveKeyWithValue(meta.AttrACL, encodedPolicy(publicReadOf(f.alice.Owner)))))
		})
		It("refuses a retry once another write gave the object another owner", func(ctx SpecContext) {
			loseTo(1, map[string][]byte{meta.AttrACL: encodedPolicy(acl.DefaultPolicy(f.bob.Owner, "Bob"))})
			err := op.Run(ctx, &op.PutObjectACL{Build: keep}, f.req(http.MethodPut, "plain", "small"))
			Expect(err).To(MatchError(op.ErrAccessDenied))
			Expect(op.AsError(err).Message).To(Equal("Cannot modify ACL Owner"))
			Expect(f.answers(f.headOf(small))).To(HaveExactElements(lost))
		})
		It("refuses a public policy on a retry once the bucket blocks public ACLs", func(ctx SpecContext) {
			f.loseRaces(1, f.headOf(small), func(ctx context.Context) {
				blockPublicACLs(ctx, other)
				f.setHeadAttrs(ctx, other, "small", map[string][]byte{meta.AttrACL: f.aliceACL})
			})
			o := &op.PutObjectACL{Build: func(acl.Policy) (acl.Policy, error) { return publicReadOf(f.alice.Owner), nil }}
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "small"))).To(MatchError(op.ErrAccessDenied))
			Expect(f.answers(f.headOf(small))).To(HaveExactElements(lost))
		})
		Describe("re-authorized on every retry against the head it read", func() {
			// bobCanWriteACP is alice's policy with WRITE_ACP granted to bob.
			bobCanWriteACP := func() acl.Policy {
				p := acl.DefaultPolicy(f.alice.Owner, "Alice")
				p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("bob"), Name: "Bob", Permission: acl.PermWriteACP})
				return p
			}
			// race makes the first write lose to a concurrent write of the
			// object's ACL as concurrent, then lets the retries through.
			race := func(ctx context.Context, concurrent acl.Policy) {
				GinkgoHelper()
				f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
				f.setHeadAttrs(ctx, f.store, "small", map[string][]byte{meta.AttrACL: encodedPolicy(bobCanWriteACP())})
				loseTo(1, map[string][]byte{meta.AttrACL: encodedPolicy(concurrent)})
			}
			bobsRequest := func() *op.Request {
				r := f.req(http.MethodPut, "plain", "small")
				r.Identity = f.bob
				return r
			}
			wanted := func() acl.Policy {
				p := bobCanWriteACP()
				p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("bob"), Name: "Bob", Permission: acl.PermRead})
				return p
			}
			It("refuses the retry once the write it lost to revoked the requester's WRITE_ACP, leaving the revoking ACL", func(ctx SpecContext) {
				revoking := acl.DefaultPolicy(f.alice.Owner, "Alice")
				race(ctx, revoking)
				o := &op.PutObjectACL{Build: func(acl.Policy) (acl.Policy, error) { return wanted(), nil }}
				Expect(op.Run(ctx, o, bobsRequest())).To(MatchError(op.ErrAccessDenied))
				Expect(f.answers(f.headOf(small))).To(HaveExactElements(lost), "the retry writes nothing")
				Expect(f.stat(ctx, "small").Attrs).To(HaveKeyWithValue(meta.AttrACL, encodedPolicy(revoking)))
			})
			It("lets an admin through a retry's refusal, as Run lets one through the first check", func(ctx SpecContext) {
				race(ctx, acl.DefaultPolicy(f.alice.Owner, "Alice"))
				r := bobsRequest()
				r.Identity.Admin = true
				o := &op.PutObjectACL{Build: func(acl.Policy) (acl.Policy, error) { return wanted(), nil }}
				Expect(op.Run(ctx, o, r)).To(Succeed())
				Expect(f.answers(f.headOf(small))).To(HaveExactElements(lost, landed))
			})
			DescribeTable("lets an admin through no retry refusal Run would not override, and a non-admin through none",
				func(ctx SpecContext, admin bool, refusal error) {
					fake := &opfakes.FakeAuthorizer{}
					fake.VerifyObjectReturnsOnCall(1, refusal)
					f.env.Authz = fake
					loseTo(1, map[string][]byte{meta.AttrACL: f.aliceACL})
					r := f.req(http.MethodPut, "plain", "small")
					r.Identity.Admin = admin
					o := &op.PutObjectACL{Build: func(p acl.Policy) (acl.Policy, error) { return p, nil }}
					Expect(op.Run(ctx, o, r)).To(MatchError(refusal))
					Expect(fake.VerifyObjectCallCount()).To(Equal(2), "Run's check and the retry's")
					Expect(f.answers(f.headOf(small))).To(HaveExactElements(lost), "the retry writes nothing")
				},
				Entry("a non-admin under an unmarked access denial", false, op.ErrAccessDenied),
				Entry("an admin under a refusal marked BeforeVerify", true, op.BeforeVerify(op.ErrAccessDenied)),
				Entry("an admin under a refusal that is no access denial, MFA's", true, op.ErrMFARequired),
				Entry("an admin under an error that is no refusal", true, op.ErrInternalError),
			)
			It("stores the ACL on a retry whose requester still holds WRITE_ACP", func(ctx SpecContext) {
				race(ctx, bobCanWriteACP())
				o := &op.PutObjectACL{Build: func(acl.Policy) (acl.Policy, error) { return wanted(), nil }}
				Expect(op.Run(ctx, o, bobsRequest())).To(Succeed())
				Expect(f.answers(f.headOf(small))).To(HaveExactElements(lost, landed))
				Expect(f.stat(ctx, "small").Attrs).To(HaveKeyWithValue(meta.AttrACL, encodedPolicy(wanted())))
			})

			Describe("once the write it lost to stored an ACL", func() {
				putOf := func(p acl.Policy) op.Op {
					return &op.PutObjectACL{Build: func(acl.Policy) (acl.Policy, error) { return p, nil }}
				}
				// bothGroupsRead is bob's WRITE_ACP with READ granted to
				// AllUsers, then to AuthenticatedUsers, or in the other order,
				// which the encoding keeps: both grants sit under the empty key.
				bothGroupsRead := func(allUsersFirst bool) acl.Policy {
					p := bobCanWriteACP()
					groups := []uint32{acl.GroupAllUsers, acl.GroupAuthenticatedUsers}
					if !allUsersFirst {
						groups = []uint32{acl.GroupAuthenticatedUsers, acl.GroupAllUsers}
					}
					for _, g := range groups {
						p.ACL.AddGrant(acl.Grant{Type: acl.GranteeGroup, Group: g, Permission: acl.PermRead})
					}
					return p
				}

				It("answers success without writing when that ACL is the requested one", func(ctx SpecContext) {
					race(ctx, wanted())
					Expect(op.Run(ctx, putOf(wanted()), bobsRequest())).To(Succeed(), "radosgw answers 200 to a lost race, rgw_op.cc:5925-5927 at v19.2.6")
					Expect(f.answers(f.headOf(small))).To(HaveExactElements(lost), "the retry finds the client's ACL in place and writes nothing")
					Expect(f.stat(ctx, "small").Attrs).To(HaveKeyWithValue(meta.AttrACL, encodedPolicy(wanted())))
				})
				It("compares the decoded policies, so the same grants stored in another order are the requested ACL", func(ctx SpecContext) {
					Expect(encodedPolicy(bothGroupsRead(false))).NotTo(Equal(encodedPolicy(bothGroupsRead(true))), "the two encodings differ")
					race(ctx, bothGroupsRead(false))
					Expect(op.Run(ctx, putOf(bothGroupsRead(true)), bobsRequest())).To(Succeed())
					Expect(f.answers(f.headOf(small))).To(HaveExactElements(lost))
					Expect(f.stat(ctx, "small").Attrs).To(HaveKeyWithValue(meta.AttrACL, encodedPolicy(bothGroupsRead(false))))
				})
				DescribeTable("retries, and stores the requested ACL, when that ACL differs",
					func(ctx SpecContext, stored func() acl.Policy) {
						race(ctx, stored())
						Expect(op.Run(ctx, putOf(wanted()), bobsRequest())).To(Succeed())
						Expect(f.answers(f.headOf(small))).To(HaveExactElements(lost, landed), "the first try lost, the retry wrote")
						Expect(f.stat(ctx, "small").Attrs).To(HaveKeyWithValue(meta.AttrACL, encodedPolicy(wanted())))
					},
					Entry("by a grant more", func() acl.Policy {
						p := wanted()
						p.ACL.AddGrant(acl.Grant{Type: acl.GranteeGroup, Group: acl.GroupAllUsers, Permission: acl.PermRead})
						return p
					}),
					Entry("by a grant fewer", func() acl.Policy { return bobCanWriteACP() }),
					Entry("by a grant's permission", func() acl.Policy {
						p := bobCanWriteACP()
						p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("bob"), Name: "Bob", Permission: acl.PermReadACP})
						return p
					}),
					Entry("by a grant's display name", func() acl.Policy {
						p := acl.DefaultPolicy(f.alice.Owner, "Alice")
						p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("bob"), Name: "Robert", Permission: acl.PermWriteACP})
						p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("bob"), Name: "Robert", Permission: acl.PermRead})
						return p
					}),
					Entry("by the owner's display name", func() acl.Policy {
						p := wanted()
						p.Owner.DisplayName = "Alice Liddell"
						return p
					}),
					Entry("by an empty owner, which the owner check lets through", func() acl.Policy {
						p := wanted()
						p.Owner.ID = meta.Owner{}
						return p
					}),
				)
				It("refuses with 403 a requester whose WRITE_ACP that ACL revoked, though it is the requested one", func(ctx SpecContext) {
					revoking := publicReadOf(f.alice.Owner)
					race(ctx, revoking)
					Expect(op.Run(ctx, putOf(revoking), bobsRequest())).To(MatchError(op.ErrAccessDenied))
					Expect(f.answers(f.headOf(small))).To(HaveExactElements(lost), "the retry writes nothing")
					Expect(f.stat(ctx, "small").Attrs).To(HaveKeyWithValue(meta.AttrACL, encodedPolicy(revoking)))
				})
				It("refuses with 403 the requested public ACL once the bucket blocks public ACLs", func(ctx SpecContext) {
					public := bothGroupsRead(true)
					f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
					f.setHeadAttrs(ctx, f.store, "small", map[string][]byte{meta.AttrACL: encodedPolicy(bobCanWriteACP())})
					f.loseRaces(1, f.headOf(small), func(ctx context.Context) {
						blockPublicACLs(ctx, other)
						f.setHeadAttrs(ctx, other, "small", map[string][]byte{meta.AttrACL: encodedPolicy(public)})
					})
					Expect(op.Run(ctx, putOf(public), bobsRequest())).To(MatchError(op.ErrAccessDenied))
					Expect(f.answers(f.headOf(small))).To(HaveExactElements(lost), "the retry writes nothing")
				})
				It("still writes an ACL the object already holds when its first try loses no race", func(ctx SpecContext) {
					f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
					held := bobCanWriteACP()
					f.setHeadAttrs(ctx, f.store, "small", map[string][]byte{meta.AttrACL: encodedPolicy(held)})
					f.site().Site.ResetCounters()
					Expect(op.Run(ctx, putOf(held), bobsRequest())).To(Succeed())
					Expect(f.answers(f.headOf(small))).To(HaveExactElements(landed), "radosgw writes it, rgw_op.cc:5916-5919 at v19.2.6")
				})
			})
		})
		It("answers NoSuchKey when the object is gone by the retry", func(ctx SpecContext) {
			// Gone before the write, the head would answer it with ENOENT, and
			// there would be no retry.
			s, head := f.site().Site, f.headOf(small)
			try := s.On(cephtap.Writes, s.At(head.pool, head.ns, head.oid)).
				Before(func(ctx context.Context, _ cephtap.Op) {
					f.setHeadAttrs(ctx, other, "small", map[string][]byte{meta.AttrACL: f.aliceACL})
				}).
				After(func(ctx context.Context, _ cephtap.Op) {
					_, err := other.DeleteObject(ctx, f.rec, small, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				}).Send()
			again := f.watch(cephtap.Writes, s.At(head.pool, head.ns, head.oid))
			Expect(op.Run(ctx, &op.PutObjectACL{Build: keep}, f.req(http.MethodPut, "plain", "small"))).To(MatchError(op.ErrNoSuchKey))
			Expect(try.Ops()).To(HaveExactElements(HaveField("Err", lost)))
			Expect(again.Hits()).To(BeZero(), "the retry finds no object to write")
		})
	})
	It("answers a missing object with NoSuchKey without building a policy", func(ctx SpecContext) {
		built := false
		o := &op.PutObjectACL{Build: func(p acl.Policy) (acl.Policy, error) {
			built = true
			return p, nil
		}}
		Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "missing"))).To(MatchError(op.ErrNoSuchKey))
		Expect(built).To(BeFalse())
	})
})

var _ = Describe("PutObjectTagging", cephtest.CheckCluster, func() {
	var f *writeFixture
	BeforeEach(func(ctx SpecContext) { f = newWriteSite(ctx) })

	DescribeTable("is radosgw's put_obj_tags, a write of the action the instance selects",
		func(ctx SpecContext, instance string, want policy.Action, wantErr error) {
			fake := &opfakes.FakeAuthorizer{}
			f.env.Authz = fake
			o := &op.PutObjectTagging{}
			r := f.req(http.MethodPut, "plain", "small")
			r.Object.Instance = instance
			if instance == "v1" {
				f.setBucketFlags(ctx, meta.BucketVersioned)
				f.putVersion(ctx, "small", instance, "one")
			}
			err := op.Run(ctx, o, r)
			if wantErr == nil {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(wantErr))
			}
			Expect(o.Name()).To(Equal("put_obj_tags"))
			Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
			Expect(o.Action()).To(Equal(want))
			_, _, a, perm := fake.VerifyObjectArgsForCall(0)
			Expect(a).To(Equal(want))
			Expect(perm).To(Equal(acl.PermFor(want)))
		},
		Entry("no instance", "", policy.S3PutObjectTagging, nil),
		Entry("the null instance, the plain object on a bucket whose versioning was never enabled", "null", policy.S3PutObjectVersionTagging, nil),
		Entry("a version", "v1", policy.S3PutObjectVersionTagging, nil),
	)
	It("stores the tag set and keeps every other attr", func(ctx SpecContext) {
		before := f.stat(ctx, "small")
		set := tags.Set{}
		Expect(set.Add("k", "v", tags.MaxObjectTags)).To(Succeed())
		Expect(op.Run(ctx, &op.PutObjectTagging{Set: set}, f.req(http.MethodPut, "plain", "small"))).To(Succeed())
		after := f.stat(ctx, "small")
		Expect(after.Attrs).To(HaveKeyWithValue(tags.Attr, encodedTags(set)))
		for k, v := range before.Attrs {
			if k != meta.AttrIDTag {
				Expect(after.Attrs).To(HaveKeyWithValue(k, v))
			}
		}
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("stores an empty tag set, which get_params encodes whole", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.PutObjectTagging{}, f.req(http.MethodPut, "plain", "small"))).To(Succeed())
		Expect(f.stat(ctx, "small").Attrs).To(HaveKeyWithValue(tags.Attr, encodedTags(tags.Set{})))
	})
	It("passes the object's whole attr set with the tags replaced to the store", func(ctx SpecContext) {
		old := tags.Set{}
		Expect(old.Add("old", "o", tags.MaxObjectTags)).To(Succeed())
		f.setHeadAttrs(ctx, f.store, "small", map[string][]byte{tags.Attr: encodedTags(old)})
		r := f.req(http.MethodPut, "plain", "small")
		f.site().Site.ResetCounters()
		Expect(op.Run(ctx, &op.PutObjectTagging{}, r)).To(Succeed())
		w, st := f.writeOfHead(r.Object), r.ObjState
		Expect(w.guard).To(Equal(st.Attrs[meta.AttrIDTag]), "over the head Init read")
		want := maps.Clone(st.Attrs)
		want[tags.Attr], want[meta.AttrIDTag] = encodedTags(tags.Set{}), w.set[meta.AttrIDTag]
		Expect(w.set).To(Equal(want))
		Expect(w.set).To(HaveKeyWithValue(meta.AttrACL, f.aliceACL))
		Expect(w.rm).To(BeEmpty())
	})
	It("answers a lost race with 409 OperationAborted", func(ctx SpecContext) {
		other, head := f.rival(ctx), f.headOf(meta.ObjKey{Name: "small"})
		f.loseRaces(1, head, func(ctx context.Context) {
			f.setHeadAttrs(ctx, other, "small", map[string][]byte{meta.AttrACL: f.aliceACL})
		})
		Expect(op.Run(ctx, &op.PutObjectTagging{}, f.req(http.MethodPut, "plain", "small"))).To(MatchError(op.ErrTagConflict))
		Expect(f.answers(head)).To(HaveExactElements(lost))
	})
	It("answers a missing object with NoSuchKey", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.PutObjectTagging{}, f.req(http.MethodPut, "plain", "missing"))).To(MatchError(op.ErrNoSuchKey))
	})
	Describe("Params", func() {
		set := func() tags.Set {
			s := tags.Set{}
			Expect(s.Add("p", "q", tags.MaxObjectTags)).To(Succeed())
			return s
		}
		It("runs once the requester is authorized and stores the set it parsed", func(ctx SpecContext) {
			fake := &opfakes.FakeAuthorizer{}
			f.env.Authz = fake
			o := &op.PutObjectTagging{Params: func(_ context.Context, o *op.PutObjectTagging) error {
				Expect(fake.VerifyObjectCallCount()).To(Equal(1), "verify_permission runs before execute's get_params")
				o.Set = set()
				return nil
			}}
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "small"))).To(Succeed())
			Expect(f.stat(ctx, "small").Attrs).To(HaveKeyWithValue(tags.Attr, encodedTags(set())))
		})
		It("is not reached for a refused requester, a missing object or a missing version", func(ctx SpecContext) {
			called := false
			params := func(context.Context, *op.PutObjectTagging) error { called = true; return nil }
			refused := f.req(http.MethodPut, "plain", "small")
			refused.Identity = f.bob
			Expect(op.Run(ctx, &op.PutObjectTagging{Params: params}, refused)).To(MatchError(op.ErrAccessDenied))
			Expect(op.Run(ctx, &op.PutObjectTagging{Params: params}, f.req(http.MethodPut, "plain", "missing"))).To(MatchError(op.ErrNoSuchKey))
			versioned := f.req(http.MethodPut, "plain", "small")
			versioned.Object.Instance = "v1"
			Expect(op.Run(ctx, &op.PutObjectTagging{Params: params}, versioned)).To(MatchError(op.ErrNoSuchKey))
			Expect(called).To(BeFalse())
		})
		It("returns its error and stores nothing", func(ctx SpecContext) {
			parseErr := errors.New("bad body")
			o := &op.PutObjectTagging{Params: func(context.Context, *op.PutObjectTagging) error { return parseErr }}
			Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", "small"))).To(MatchError(parseErr))
			Expect(f.stat(ctx, "small").Attrs).NotTo(HaveKey(tags.Attr))
		})
	})
})

var _ = Describe("DeleteObjectTagging", cephtest.CheckCluster, func() {
	var f *writeFixture
	BeforeEach(func(ctx SpecContext) { f = newWriteSite(ctx) })

	DescribeTable("is radosgw's delete_obj_tags, a delete of the action the instance selects",
		func(ctx SpecContext, instance string, want policy.Action, wantErr error) {
			fake := &opfakes.FakeAuthorizer{}
			f.env.Authz = fake
			o := &op.DeleteObjectTagging{}
			r := f.req(http.MethodDelete, "plain", "small")
			r.Object.Instance = instance
			if instance == "v1" {
				f.setBucketFlags(ctx, meta.BucketVersioned)
				f.putVersion(ctx, "small", instance, "one")
			}
			err := op.Run(ctx, o, r)
			if wantErr == nil {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(wantErr))
			}
			Expect(o.Name()).To(Equal("delete_obj_tags"))
			Expect(o.OpMask()).To(Equal(op.OpTypeDelete))
			Expect(o.Action()).To(Equal(want))
			_, _, a, perm := fake.VerifyObjectArgsForCall(0)
			Expect(a).To(Equal(want))
			Expect(perm).To(Equal(acl.PermFor(want)))
		},
		Entry("no instance", "", policy.S3DeleteObjectTagging, nil),
		Entry("the null instance, the plain object on a bucket whose versioning was never enabled", "null", policy.S3DeleteObjectVersionTagging, nil),
		Entry("a version", "v1", policy.S3DeleteObjectVersionTagging, nil),
	)
	It("removes the tag attr and logs no usage", func(ctx SpecContext) {
		set := tags.Set{}
		Expect(set.Add("k", "v", tags.MaxObjectTags)).To(Succeed())
		st := f.stat(ctx, "small")
		Expect(f.store.SetObjectAttrs(ctx, st, map[string][]byte{tags.Attr: encodedTags(set)}, nil)).To(Succeed())
		Expect(op.Run(ctx, &op.DeleteObjectTagging{}, f.req(http.MethodDelete, "plain", "small"))).To(Succeed())
		Expect(f.stat(ctx, "small").Attrs).NotTo(HaveKey(tags.Attr))
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	DescribeTable("removes the tags from the state Init read, whose mtime the store advances, on both releases",
		func(ctx SpecContext, release denc.Release) {
			Expect(f.store.Release()).To(Equal(release))
			f.setHeadAttrs(ctx, f.store, "small", map[string][]byte{tags.Attr: encodedTags(tags.Set{})})
			r := f.req(http.MethodDelete, "plain", "small")
			f.site().Site.ResetCounters()
			Expect(op.Run(ctx, &op.DeleteObjectTagging{}, r)).To(Succeed())
			w, st := f.writeOfHead(r.Object), r.ObjState
			Expect(w.guard).To(Equal(st.Attrs[meta.AttrIDTag]), "over the head Init read")
			Expect(st.Mtime).To(BeTemporally("~", smallMtime(), time.Millisecond))
			Expect(w.mtime).To(Equal(st.Mtime.Add(time.Nanosecond)), "not Squid's zero mtime")
			Expect(w.set).To(And(HaveLen(1), HaveKey(meta.AttrIDTag)))
			Expect(w.rm).To(Equal([]string{tags.Attr}))
		},
		Entry("Squid", cephtest.On(denc.Squid), denc.Squid),
		Entry("Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
	)
	It("passes a lost race on as 409 ConcurrentModification", func(ctx SpecContext) {
		other, head := f.rival(ctx), f.headOf(meta.ObjKey{Name: "small"})
		f.loseRaces(1, head, func(ctx context.Context) {
			f.setHeadAttrs(ctx, other, "small", map[string][]byte{meta.AttrACL: f.aliceACL})
		})
		Expect(op.Run(ctx, &op.DeleteObjectTagging{}, f.req(http.MethodDelete, "plain", "small"))).To(MatchError(op.ErrConcurrentModification))
		Expect(f.answers(head)).To(HaveExactElements(lost))
	})
	It("answers a missing object with NoSuchKey", func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.DeleteObjectTagging{}, f.req(http.MethodDelete, "plain", "missing"))).To(MatchError(op.ErrNoSuchKey))
	})
})

var _ = Describe("the object ACL and tagging writes on a bucket whose versioning is or was enabled", cephtest.CheckCluster, func() {
	var f *writeFixture
	BeforeEach(func(ctx SpecContext) { f = newWriteSite(ctx) })

	DescribeTable("write the state Init read, on any bucket and for any version",
		func(ctx SpecContext, flags uint32, instance string) {
			if instance != "" && instance != "null" {
				f.setBucketFlags(ctx, meta.BucketVersioned)
				f.putVersion(ctx, "small", instance, "one")
			}
			editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = flags })
			for name, c := range attrWriteOps {
				o, r := c(f, instance)
				f.site().Site.ResetCounters()
				Expect(op.Run(ctx, o, r)).To(Succeed(), name)
				Expect(r.ObjState.Key.Instance).To(Equal(instance), name)
				Expect(f.writeOfHead(r.Object).guard).To(Equal(r.ObjState.Attrs[meta.AttrIDTag]), name)
			}
		},
		Entry("an enabled bucket", uint32(meta.BucketVersioned), ""),
		Entry("an enabled bucket, naming a version", uint32(meta.BucketVersioned), "v1"),
		Entry("a suspended bucket, naming the null version", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), "null"),
		Entry("a bucket with object lock, which never writes a version's retention through these", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled), "v1"),
		Entry("a bucket never versioned, naming a version", uint32(0), "v1"),
	)
	DescribeTable("change the version they name, the current one when they name none, and no other",
		func(ctx SpecContext, write func(ctx context.Context, instance string) error, attr string) {
			f.setBucketFlags(ctx, meta.BucketVersioned)
			f.putVersion(ctx, "small", "v1", "one")
			f.putVersion(ctx, "small", "v2", "two")
			stat := func(instance string) *op.ObjectState {
				GinkgoHelper()
				st, err := f.store.StatObject(ctx, f.rec, meta.ObjKey{Name: "small", Instance: instance})
				Expect(err).NotTo(HaveOccurred())
				return st
			}
			for _, v := range []string{"v1", "v2"} {
				Expect(f.store.SetObjectAttrs(ctx, stat(v), map[string][]byte{tags.Attr: encodedTags(tags.Set{})}, nil)).To(Succeed())
			}
			for _, c := range []struct{ named, written, other string }{{"v1", "v1", "v2"}, {"", "v2", "v1"}} {
				before, untouched := stat(c.written).Attrs[attr], stat(c.other).Attrs[attr]
				Expect(write(ctx, c.named)).To(Succeed(), "naming %q", c.named)
				Expect(stat(c.written).Attrs[attr]).NotTo(Equal(before), "naming %q writes %s", c.named, c.written)
				Expect(stat(c.other).Attrs[attr]).To(Equal(untouched), "naming %q leaves %s alone", c.named, c.other)
			}
		},
		Entry("PutObjectACL", func(ctx context.Context, instance string) error {
			r := f.req(http.MethodPut, "plain", "small")
			r.Object.Instance = instance
			return op.Run(ctx, &op.PutObjectACL{Build: func(acl.Policy) (acl.Policy, error) { return publicReadOf(f.alice.Owner), nil }}, r)
		}, meta.AttrACL),
		Entry("PutObjectTagging", func(ctx context.Context, instance string) error {
			set := tags.Set{}
			Expect(set.Add("k", instance, tags.MaxObjectTags)).To(Succeed())
			r := f.req(http.MethodPut, "plain", "small")
			r.Object.Instance = instance
			return op.Run(ctx, &op.PutObjectTagging{Set: set}, r)
		}, tags.Attr),
		Entry("DeleteObjectTagging", func(ctx context.Context, instance string) error {
			r := f.req(http.MethodDelete, "plain", "small")
			r.Object.Instance = instance
			return op.Run(ctx, &op.DeleteObjectTagging{}, r)
		}, tags.Attr),
	)
})
