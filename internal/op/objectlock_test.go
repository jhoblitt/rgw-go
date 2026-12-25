//go:build integration

package op_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The retain-until dates the delete matrix tries, by how their whole second
// relates to lockNow's, which falls on a whole second.
var deleteUntilByRel = map[string]time.Time{
	"a second in the past": lockNow.Add(-time.Second),
	"now's own second":     lockNow.Add(400 * time.Millisecond),
	"the next second":      lockNow.Add(time.Second),
}

// deleteLockMatrix is L1's VerifyDelete matrix as both deletes meet it:
// every stored mode, retain-until second, bypass header, bypass permission
// and legal hold, for DeleteObject and for a DeleteObjects key, with whether
// the version is kept.
func deleteLockMatrix() []TableEntry {
	var entries []TableEntry
	holds := []string{"", "OFF", "ON"}
	for _, multi := range []bool{false, true} {
		via := "DeleteObject"
		if multi {
			via = "DeleteObjects"
		}
		for _, mode := range []string{"GOVERNANCE", "COMPLIANCE"} {
			for rel, until := range deleteUntilByRel {
				for _, header := range []bool{false, true} {
					for _, allowed := range []bool{false, true} {
						for _, hold := range holds {
							bypassed := mode == "GOVERNANCE" && header && allowed
							locked := rel == "the next second" && !bypassed || hold == "ON"
							name := fmt.Sprintf("%s, mode %s until %s, header %t, permission %t, legal hold %q", via, mode, rel, header, allowed, hold)
							entries = append(entries, Entry(name, multi, mode, until, header, allowed, hold, locked))
						}
					}
				}
			}
		}
		for _, hold := range holds {
			for _, header := range []bool{false, true} {
				entries = append(entries, Entry(fmt.Sprintf("%s, no retention, header %t, legal hold %q", via, header, hold),
					multi, "", time.Time{}, header, true, hold, hold == "ON"))
			}
		}
	}
	return entries
}

var _ = Describe("the object-lock check of DeleteObject and DeleteObjects", cephtest.CheckCluster, func() {
	var (
		f *writeFixture
		m *multiDelete
	)
	BeforeEach(func(ctx SpecContext) {
		f = newWriteSite(ctx)
		f.env.Now = func() time.Time { return lockNow }
		m = &multiDelete{}
	})
	small := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "small", Instance: instance} }

	// lock gives key's object in plain a retention of mode until, when mode
	// is set, and a legal hold of hold, when it is set.
	lock := func(ctx context.Context, key, mode string, until time.Time, hold string) {
		GinkgoHelper()
		set := map[string][]byte{}
		if mode != "" {
			set[meta.AttrObjectRetention] = retentionBytes(mode, until)
		}
		if hold != "" {
			set[meta.AttrObjectLegalHold] = legalHoldBytes(hold)
		}
		Expect(f.store.SetObjectAttrs(ctx, f.stat(ctx, key), set, nil)).To(Succeed())
	}
	// del is DeleteObject of key as id, with the bypass header when header is
	// set.
	del := func(ctx context.Context, id op.Identity, key meta.ObjKey, header bool) (*op.DeleteObject, error) {
		r := f.req(http.MethodDelete, "plain", key.Name)
		r.Object, r.Identity = key, id
		o := &op.DeleteObject{BypassHeader: header}
		return o, op.Run(ctx, o, r)
	}
	// multi is DeleteObjects of keys as id, with the bypass header when
	// header is set, and each key's error by its name.
	multi := func(ctx context.Context, id op.Identity, header bool, keys ...meta.ObjKey) map[string]error {
		GinkgoHelper()
		m = &multiDelete{}
		es := make([]op.DeleteObjectsEntry, len(keys))
		for i, k := range keys {
			es[i] = op.DeleteObjectsEntry{Key: k}
		}
		o := m.op(es, nil)
		o.BypassHeader = header
		r := f.multiReq("x")
		r.Identity = id
		Expect(op.Run(ctx, o, r)).To(Succeed())
		Expect(m.results).To(HaveLen(len(keys)))
		return errByKey(m.results)
	}
	expectForbidden := func(err error) {
		GinkgoHelper()
		Expect(err).To(MatchError(op.ErrAccessDenied))
		Expect(op.AsError(err).Status).To(Equal(http.StatusForbidden))
		Expect(op.AsError(err).Message).To(Equal(msgForbiddenByLock))
	}
	// bypassFake is an authorizer that allows everything but the bypass, which
	// it allows when allowed says so, counting its calls.
	bypassFake := func(allowed func(r *op.Request) bool) *opfakes.FakeAuthorizer {
		fake := &opfakes.FakeAuthorizer{}
		fake.VerifyBucketOwnerOrPolicyStub = func(_ context.Context, r *op.Request, a policy.Action, _ acl.Permission) error {
			if a != policy.S3BypassGovernanceRetention || !allowed(r) {
				return op.ErrAccessDenied
			}
			return nil
		}
		return fake
	}

	Describe("on a bucket whose flags carry object lock without BUCKET_VERSIONED", func() {
		BeforeEach(func(ctx SpecContext) { f.setBucketFlags(ctx, meta.BucketObjLockEnabled) })

		DescribeTable("keeps a version verify_object_lock refuses and removes any other, checking versionId=null",
			func(ctx SpecContext, viaMulti bool, mode string, until time.Time, header, allowed bool, hold string, locked bool) {
				fake := bypassFake(func(*op.Request) bool { return allowed })
				f.env.Authz = fake
				lock(ctx, "small", mode, until, hold)
				var err error
				if viaMulti {
					err = multi(ctx, f.alice, header, small(meta.NullInstance))["small"]
				} else {
					_, err = del(ctx, f.alice, small(meta.NullInstance), header)
				}
				if locked {
					Expect(err).To(MatchError(op.ErrAccessDenied))
					if !viaMulti {
						expectForbidden(err)
					}
					Expect(f.stat(ctx, "small").Exists).To(BeTrue(), "the version is kept")
				} else {
					Expect(err).NotTo(HaveOccurred())
					Expect(f.stat(ctx, "small").Exists).To(BeFalse(), "the version is removed")
				}
				want := 0
				if header {
					want = 1
				}
				Expect(fake.VerifyBucketOwnerOrPolicyCallCount()).To(Equal(want), "the bypass is evaluated only with the header")
			},
			deleteLockMatrix(),
		)
		DescribeTable("checks a delete naming no version, which removes the object outright",
			func(ctx SpecContext, viaMulti bool) {
				lock(ctx, "small", "COMPLIANCE", day(3), "")
				f.put(ctx, "open", []byte("x"))
				if viaMulti {
					errs := multi(ctx, f.alice, true, small(""), meta.ObjKey{Name: "open"})
					Expect(errs["small"]).To(MatchError(op.ErrAccessDenied))
					Expect(errs["open"]).NotTo(HaveOccurred())
				} else {
					_, err := del(ctx, f.alice, small(""), true)
					expectForbidden(err)
					_, err = del(ctx, f.alice, meta.ObjKey{Name: "open"}, true)
					Expect(err).NotTo(HaveOccurred())
				}
				Expect(f.stat(ctx, "small").Exists).To(BeTrue())
				Expect(f.stat(ctx, "open").Exists).To(BeFalse())
			},
			Entry("DeleteObject", false),
			Entry("DeleteObjects", true),
		)
		It("holds the removal to the RADOS version the check read, and no Expect, which this path refuses", func(ctx SpecContext) {
			removals := f.site().Site.Record(cephtap.Calls("obj_remove"), f.at(f.headOf(small(""))))
			for _, key := range []meta.ObjKey{small(""), small(meta.NullInstance)} {
				f.put(ctx, "small", []byte("x"))
				st := f.stat(ctx, "small")
				removals.Clear()
				_, err := del(ctx, f.alice, key, false)
				Expect(err).NotTo(HaveOccurred())
				ops := removals.Ops()
				Expect(ops).To(HaveLen(1))
				Expect(ops[0].Write.Steps()).To(ContainElement(&radosclient.AssertVersionStep{Version: st.Epoch}))
			}
		})
		It("reads the null version, not the version current, for a delete naming none", func(ctx SpecContext) {
			lock(ctx, "small", "", time.Time{}, "ON")
			f.setBucketFlags(ctx, meta.BucketVersioned)
			f.putVersion(ctx, "small", "v2", "current")
			editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = meta.BucketObjLockEnabled })
			Expect(f.stat(ctx, "small").Key.Instance).To(Equal("v2"), "the version current")
			sent := f.written()
			_, err := del(ctx, f.alice, small(""), false)
			expectForbidden(err)
			Expect(multi(ctx, f.alice, false, small(""))["small"]).To(MatchError(op.ErrAccessDenied))
			Expect(sent.Ops()).To(BeEmpty())
		})
		It("re-checks a removal its RADOS version refused, against a retention written since", func(ctx SpecContext) {
			// The check's read finds no lock, and the removal's own, the next, a
			// head of a later version.
			f.site().Site.On(cephtap.Reads, f.at(f.headOf(small("")))).Skip(1).Before(func(ctx context.Context, _ cephtap.Op) {
				lock(ctx, "small", "COMPLIANCE", day(3), "")
			}).Send()
			_, err := del(ctx, f.alice, small(meta.NullInstance), false)
			expectForbidden(err)
			Expect(f.stat(ctx, "small").Exists).To(BeTrue())
		})
		DescribeTable("re-checks a removal that found an object where the check read none, against the lock it came with",
			func(ctx SpecContext, viaMulti bool) {
				// The check's read finds none, and the removal's own, the next, the object.
				f.site().Site.On(cephtap.Reads, f.at(f.headOf(meta.ObjKey{Name: "late"}))).Skip(1).Before(func(ctx context.Context, _ cephtap.Op) {
					f.put(ctx, "late", []byte("x"))
					lock(ctx, "late", "", time.Time{}, "ON")
				}).Send()
				if viaMulti {
					Expect(multi(ctx, f.alice, false, meta.ObjKey{Name: "late"})["late"]).To(MatchError(op.ErrAccessDenied))
				} else {
					_, err := del(ctx, f.alice, meta.ObjKey{Name: "late"}, false)
					expectForbidden(err)
				}
				Expect(f.stat(ctx, "late").Exists).To(BeTrue())
			},
			Entry("DeleteObject", false),
			Entry("DeleteObjects", true),
		)
		It("passes a version that does not exist unchecked, radosgw's 204", func(ctx SpecContext) {
			_, err := del(ctx, f.alice, small("v1"), false)
			Expect(err).NotTo(HaveOccurred())
		})
		It("answers a retention that does not decode 500 UnknownError, radosgw's -EIO, and keeps the version", func(ctx SpecContext) {
			Expect(f.store.SetObjectAttrs(ctx, f.stat(ctx, "small"), map[string][]byte{meta.AttrObjectRetention: {2, 1, 30, 0, 0, 0, 10}}, nil)).To(Succeed())
			_, err := del(ctx, f.alice, small(meta.NullInstance), false)
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(op.AsError(err).Status).To(Equal(http.StatusInternalServerError))
			Expect(multi(ctx, f.alice, false, small(meta.NullInstance))["small"]).To(MatchError(op.ErrUnknown))
			Expect(f.stat(ctx, "small").Exists).To(BeTrue())
		})

		// small holds a GOVERNANCE retention to 2030-01-03 and the tag team=a.
		Describe("through the policy evaluator", func() {
			BeforeEach(func(ctx SpecContext) {
				f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
				lock(ctx, "small", "GOVERNANCE", day(3), "")
				var set tags.Set
				Expect(set.Add("team", "a", tags.MaxObjectTags)).To(Succeed())
				Expect(f.store.SetObjectAttrs(ctx, f.stat(ctx, "small"), map[string][]byte{tags.Attr: encodeTags(set)}, nil)).To(Succeed())
			})
			statement := func(effect, principal, action, resource, cond string) string {
				c := ""
				if cond != "" {
					c = `,"Condition":` + cond
				}
				return fmt.Sprintf(`{"Effect":%q,"Principal":{"AWS":[%q]},"Action":%q,"Resource":%q%s}`, effect, principal, action, resource, c)
			}
			setPolicy := func(ctx context.Context, statements ...string) {
				GinkgoHelper()
				f.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: []byte(`{"Version":"2012-10-17","Statement":[` +
					strings.Join(statements, ",") + `]}`)})
			}
			// deleteBoth deletes small's null version as id with the header
			// through DeleteObject, then through DeleteObjects, and returns
			// both answers.
			deleteBoth := func(ctx context.Context, id op.Identity) (single, perKey error) {
				_, single = del(ctx, id, small(meta.NullInstance), true)
				return single, multi(ctx, id, true, small(meta.NullInstance))["small"]
			}
			const (
				alice = "arn:aws:iam:::user/alice"
				bob   = "arn:aws:iam:::user/bob"
			)

			It("lets the owner bypass GOVERNANCE with the header and no policy", func(ctx SpecContext) {
				_, err := del(ctx, f.alice, small(meta.NullInstance), true)
				Expect(err).NotTo(HaveOccurred())
				Expect(f.stat(ctx, "small").Exists).To(BeFalse())
			})
			It("lets the owner's DeleteObjects key bypass GOVERNANCE with the header and no policy", func(ctx SpecContext) {
				Expect(multi(ctx, f.alice, true, small(meta.NullInstance))["small"]).NotTo(HaveOccurred())
				Expect(f.stat(ctx, "small").Exists).To(BeFalse())
			})
			DescribeTable("refuses the bypass a Deny on the bucket's objects binds, for a DeleteObjects key as for DeleteObject",
				func(ctx SpecContext, statements ...string) {
					setPolicy(ctx, statements...)
					single, perKey := deleteBoth(ctx, f.alice)
					expectForbidden(single)
					Expect(perKey).To(MatchError(op.ErrAccessDenied))
					Expect(f.stat(ctx, "small").Exists).To(BeTrue())
				},
				Entry("a Deny on arn:aws:s3:::plain/*, where radosgw's DeleteObjects evaluates the bucket's ARN",
					statement("Deny", alice, "s3:BypassGovernanceRetention", "arn:aws:s3:::plain/*", "")),
				Entry("a Deny on the object's own ARN", statement("Deny", alice, "s3:BypassGovernanceRetention", "arn:aws:s3:::plain/small", "")),
				Entry("a Deny conditioned on a tag the version carries, read from the state the check read",
					statement("Deny", alice, "s3:BypassGovernanceRetention", "arn:aws:s3:::plain/*", `{"StringEquals":{"s3:ExistingObjectTag/team":"a"}}`)),
			)
			It("evaluates the bypass on the key's ARN, not the bucket's, so a Deny on the bucket's ARN alone binds neither delete", func(ctx SpecContext) {
				setPolicy(ctx, statement("Deny", alice, "s3:BypassGovernanceRetention", "arn:aws:s3:::plain", ""))
				Expect(multi(ctx, f.alice, true, small(meta.NullInstance))["small"]).NotTo(HaveOccurred())
				Expect(f.stat(ctx, "small").Exists).To(BeFalse())
			})
			Describe("a grantee of the bucket ACL's WRITE", func() {
				BeforeEach(func(ctx SpecContext) {
					p := acl.DefaultPolicy(f.alice.Owner, "Alice")
					p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: "bob", Name: "Bob", Permission: acl.PermWrite})
					f.setBucketAttrs(ctx, map[string][]byte{meta.AttrACL: encodedPolicy(p)})
				})
				It("deletes a version under no lock, as the grant authorizes s3:DeleteObjectVersion", func(ctx SpecContext) {
					f.put(ctx, "open", []byte("x"))
					_, err := del(ctx, f.bob, meta.ObjKey{Name: "open", Instance: meta.NullInstance}, true)
					Expect(err).NotTo(HaveOccurred())
					Expect(f.stat(ctx, "open").Exists).To(BeFalse())
				})
				It("gets no governance bypass from the grant, where radosgw's falls back to the bucket ACL's WRITE", func(ctx SpecContext) {
					single, perKey := deleteBoth(ctx, f.bob)
					expectForbidden(single)
					Expect(perKey).To(MatchError(op.ErrAccessDenied))
					Expect(f.stat(ctx, "small").Exists).To(BeTrue())
				})
				It("bypasses once a policy allows him s3:BypassGovernanceRetention on the object", func(ctx SpecContext) {
					setPolicy(ctx, statement("Allow", bob, "s3:BypassGovernanceRetention", "arn:aws:s3:::plain/*", ""))
					_, err := del(ctx, f.bob, small(meta.NullInstance), true)
					Expect(err).NotTo(HaveOccurred())
					Expect(f.stat(ctx, "small").Exists).To(BeFalse())
				})
			})
			It("gives a grantee of the object ACL's WRITE no bypass", func(ctx SpecContext) {
				p := acl.DefaultPolicy(f.alice.Owner, "Alice")
				p.ACL.AddGrant(bobWriteGrant)
				Expect(f.store.SetObjectAttrs(ctx, f.stat(ctx, "small"), map[string][]byte{meta.AttrACL: encodedPolicy(p)}, nil)).To(Succeed())
				setPolicy(ctx, statement("Allow", bob, "s3:DeleteObjectVersion", "arn:aws:s3:::plain/*", ""))
				single, perKey := deleteBoth(ctx, f.bob)
				expectForbidden(single)
				Expect(perKey).To(MatchError(op.ErrAccessDenied))
				Expect(f.stat(ctx, "small").Exists).To(BeTrue())
			})
		})
	})
})
