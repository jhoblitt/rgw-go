//go:build integration

package op_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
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

// msgForbiddenByLock is the s->err.message DeleteObject sets when object lock
// refuses it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5213-L5219 at v19.2.7).
const msgForbiddenByLock = "forbidden by object lock"

// lockedDeleteAttempts is the delete under object lock's first attempt and
// its three re-checks.
const lockedDeleteAttempts = 4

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
					p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("bob"), Name: "Bob", Permission: acl.PermWrite})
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

	compliance := func() map[string][]byte {
		return map[string][]byte{meta.AttrObjectRetention: retentionBytes("COMPLIANCE", day(3))}
	}
	governance := func() map[string][]byte {
		return map[string][]byte{meta.AttrObjectRetention: retentionBytes("GOVERNANCE", day(3))}
	}
	held := func() map[string][]byte {
		return map[string][]byte{meta.AttrObjectLegalHold: legalHoldBytes("ON")}
	}
	// watch has f's requests delete through a deleteWatch.
	watch := func() *deleteWatch {
		w := &deleteWatch{ObjectStore: f.store}
		f.env.Objects = w
		return w
	}
	// setAttrs lays attrs over those of small's version instance, as another
	// request does.
	setAttrs := func(ctx context.Context, instance string, attrs map[string][]byte) {
		GinkgoHelper()
		st, err := f.store.StatObject(ctx, f.rec, small(instance))
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue())
		Expect(f.store.SetObjectAttrs(ctx, st, attrs, nil)).To(Succeed())
	}
	// touch changes an attribute of small's version instance that no check
	// reads, to value.
	touch := func(ctx context.Context, instance, value string) {
		GinkgoHelper()
		setAttrs(ctx, instance, map[string][]byte{meta.AttrPrefix + "x-amz-meta-a": []byte(value)})
	}
	// exists reports whether plain holds the version key names.
	exists := func(ctx context.Context, key meta.ObjKey) bool {
		GinkgoHelper()
		st, err := f.store.StatObject(ctx, f.rec, key)
		Expect(err).NotTo(HaveOccurred())
		return st.Exists
	}

	Describe("of a delete the store answers ErrVersioningSet", func() {
		var w *deleteWatch
		// race makes the store's first delete find flags set on the bucket
		// since the request loaded it, over a null version holding attrs, which
		// v1 is over on a bucket whose flags say nothing of it.
		race := func(ctx context.Context, flags uint32, attrs map[string][]byte) {
			GinkgoHelper()
			f.setBucketFlags(ctx, meta.BucketVersioned)
			f.putVersion(ctx, "small", "v1", "one")
			f.rec = editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = 0 })
			if attrs != nil {
				setAttrs(ctx, meta.NullInstance, attrs)
			}
			w = watch()
			w.beforeRemoval = onCall(0, func(ctx context.Context) {
				editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = flags })
			})
		}
		expectFirst := func(want error, n int) {
			GinkgoHelper()
			Expect(w.removed()).To(HaveLen(n))
			Expect(w.removed()[0].err).To(MatchError(want))
		}
		// expectSet checks that the store answered the first of n deletes
		// ErrVersioningSet, and expectUnchecked ErrLockUnchecked, which it
		// answers before it reads the bucket's record.
		expectSet := func(n int) { GinkgoHelper(); expectFirst(op.ErrVersioningSet, n) }
		expectUnchecked := func(n int) { GinkgoHelper(); expectFirst(op.ErrLockUnchecked, n) }
		// expectMarker checks that small's current version is the delete marker
		// version.
		expectMarker := func(ctx context.Context, version string) {
			GinkgoHelper()
			Expect(f.stat(ctx, "small").DeleteMarker).To(BeTrue())
			f.site().Settle(f.rec)
			Expect(versionsIn(ctx, f.site(), "plain")[0]).To(Equal(small(version)))
		}

		DescribeTable("deletes again under the bucket's stored record",
			func(ctx SpecContext, viaMulti bool) {
				race(ctx, meta.BucketVersioned, nil)
				if viaMulti {
					Expect(multi(ctx, f.alice, false, small(""))["small"]).NotTo(HaveOccurred())
					expectMarker(ctx, m.results[0].MarkerVersionID)
				} else {
					o, err := del(ctx, f.alice, small(""), false)
					Expect(err).NotTo(HaveOccurred())
					expectMarker(ctx, o.VersionID)
					Expect(o.DeleteMarker).To(BeTrue())
				}
				expectSet(2)
				Expect(w.removed()[1].rec.Info.VersioningEnabled()).To(BeTrue())
				Expect(exists(ctx, small(meta.NullInstance))).To(BeTrue(), "the marker is over it")
			},
			Entry("DeleteObject", false),
			Entry("DeleteObjects", true),
		)

		It("reads that record past the cache, and leaves the request the one it loaded", func(ctx SpecContext) {
			f.setBucketFlags(ctx, meta.BucketVersioned)
			f.putVersion(ctx, "small", "v1", "one")
			f.rec = editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = 0 })
			g := staleGateway(ctx, f.site(), "plain", func(rec *op.BucketRecord) { rec.Info.Flags = meta.BucketVersioned })
			w = &deleteWatch{ObjectStore: g}
			f.env.Buckets, f.env.Objects = g, w
			r := f.req(http.MethodDelete, "plain", "small")
			r.Object, r.Identity = small(""), f.alice
			o := &op.DeleteObject{}
			Expect(op.Run(ctx, o, r)).To(Succeed())
			Expect(o.DeleteMarker).To(BeTrue())
			expectSet(2)
			Expect(r.BucketRec.Info.Versioned()).To(BeFalse(), "another key of a DeleteObjects may be reading it")
		})

		DescribeTable("checks the lock the bucket has since, for a delete naming null",
			func(ctx SpecContext, viaMulti, locked bool) {
				var attrs map[string][]byte
				if locked {
					attrs = held()
				}
				race(ctx, meta.BucketVersioned|meta.BucketObjLockEnabled, attrs)
				var err error
				if viaMulti {
					err = multi(ctx, f.alice, false, small(meta.NullInstance))["small"]
				} else {
					_, err = del(ctx, f.alice, small(meta.NullInstance), false)
				}
				if locked {
					expectForbidden(err)
					expectUnchecked(1)
					Expect(exists(ctx, small(meta.NullInstance))).To(BeTrue(), "the version is kept")
					return
				}
				Expect(err).NotTo(HaveOccurred())
				expectSet(2)
				Expect(w.states()).To(HaveLen(1))
				Expect(w.removed()[1].p.Expect).To(BeIdenticalTo(w.states()[0]), "the removal is held to the state checked")
				Expect(exists(ctx, small(meta.NullInstance))).To(BeFalse())
			},
			Entry("DeleteObject, locked", false, true),
			Entry("DeleteObject, not locked", false, false),
			Entry("DeleteObjects, locked", true, true),
			Entry("DeleteObjects, not locked", true, false),
		)

		DescribeTable("asks for the governance bypass under the lock the bucket has since",
			func(ctx SpecContext, viaMulti, header bool) {
				race(ctx, meta.BucketVersioned|meta.BucketObjLockEnabled, governance())
				f.env.Authz = bypassFake(func(*op.Request) bool { return true })
				var err error
				if viaMulti {
					err = multi(ctx, f.alice, header, small(meta.NullInstance))["small"]
				} else {
					_, err = del(ctx, f.alice, small(meta.NullInstance), header)
				}
				if header {
					Expect(err).NotTo(HaveOccurred())
					expectUnchecked(2)
				} else {
					expectForbidden(err)
					expectUnchecked(1)
				}
				Expect(exists(ctx, small(meta.NullInstance))).To(Equal(!header))
			},
			Entry("DeleteObject without the header", false, false),
			Entry("DeleteObject with it", false, true),
			Entry("DeleteObjects without the header", true, false),
			Entry("DeleteObjects with it", true, true),
		)

		DescribeTable("asks for the owner's MFA under the MFA delete the bucket has since",
			func(ctx SpecContext, instance string, verified, refused bool) {
				race(ctx, meta.BucketVersioned|meta.BucketMFAEnabled, nil)
				r := f.req(http.MethodDelete, "plain", "small")
				r.Object, r.Identity, r.MFAVerified = small(instance), f.alice, verified
				err := op.Run(ctx, &op.DeleteObject{}, r)
				if refused {
					Expect(err).To(MatchError(op.ErrMFARequired))
					Expect(op.AsError(err).Errno).To(Equal(op.ErrMFARequired.Errno))
					expectSet(1)
					Expect(exists(ctx, small(meta.NullInstance))).To(BeTrue())
					return
				}
				Expect(err).NotTo(HaveOccurred())
				expectSet(2)
			},
			Entry("refusing a delete naming null without it", meta.NullInstance, false, true),
			Entry("making a delete naming null with it", meta.NullInstance, true, false),
			Entry("making a delete naming no version without it", "", false, false),
		)
	})

	// small has a null version, and v1 over it.
	Describe("on a versioned bucket with object lock", func() {
		var w *deleteWatch
		BeforeEach(func(ctx SpecContext) {
			f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketObjLockEnabled)
			f.putVersion(ctx, "small", "v1", "one")
			w = watch()
		})
		// expectNoDelete checks that nothing was asked of the store's delete,
		// and that small's version instance is there.
		expectNoDelete := func(ctx context.Context, instance string) {
			GinkgoHelper()
			Expect(w.removed()).To(BeEmpty(), "the version is kept")
			Expect(exists(ctx, small(instance))).To(BeTrue(), "the version is kept")
		}

		DescribeTable("reads the version a delete names as its removal resolves it and holds its removal to the state read",
			func(ctx SpecContext, viaMulti bool, instance string) {
				if viaMulti {
					Expect(multi(ctx, f.alice, false, small(instance))["small"]).NotTo(HaveOccurred())
				} else {
					_, err := del(ctx, f.alice, small(instance), false)
					Expect(err).NotTo(HaveOccurred())
				}
				Expect(w.asked()).To(HaveLen(1))
				read := w.asked()[0]
				Expect(read.forRemoval).To(BeTrue())
				Expect(read.rec.Info.Bucket.Name).To(Equal("plain"))
				Expect(read.key).To(Equal(small(instance)))
				Expect(read.st.Exists).To(BeTrue())
				Expect(w.removed()).To(HaveLen(1))
				Expect(w.removed()[0].key).To(Equal(small(instance)))
				Expect(w.removed()[0].p.Expect).To(BeIdenticalTo(read.st))
				Expect(w.removed()[0].p.AssertEpoch).To(BeZero())
				Expect(exists(ctx, small(instance))).To(BeFalse())
			},
			Entry("DeleteObject of a version", false, "v1"),
			Entry("DeleteObject of the null version", false, meta.NullInstance),
			Entry("a DeleteObjects key naming a version", true, "v1"),
			Entry("a DeleteObjects key naming the null version", true, meta.NullInstance),
		)
		DescribeTable("refuses a locked version, never reaching the store's delete",
			func(ctx SpecContext, viaMulti bool, attrs map[string][]byte) {
				setAttrs(ctx, "v1", attrs)
				if viaMulti {
					Expect(multi(ctx, f.alice, false, small("v1"))["small"]).To(MatchError(op.ErrAccessDenied))
				} else {
					_, err := del(ctx, f.alice, small("v1"), false)
					expectForbidden(err)
				}
				expectNoDelete(ctx, "v1")
			},
			Entry("COMPLIANCE, DeleteObject", false, compliance()),
			Entry("GOVERNANCE without the bypass, DeleteObject", false, governance()),
			Entry("a legal hold, DeleteObjects", true, held()),
			Entry("COMPLIANCE, DeleteObjects", true, compliance()),
		)
		DescribeTable("keeps an unlocked version that a DeleteObjects entry's condition does not match",
			func(ctx SpecContext, e op.DeleteObjectsEntry) {
				e.Key = small("v1")
				m = &multiDelete{}
				Expect(op.Run(ctx, m.op([]op.DeleteObjectsEntry{e}, nil), f.multiReq("x"))).To(Succeed())
				Expect(errByKey(m.results)).To(HaveKeyWithValue("small", MatchError(op.ErrPreconditionFailed)))
				Expect(exists(ctx, small("v1"))).To(BeTrue(), "the version is kept")
			},
			Entry("another ETag", op.DeleteObjectsEntry{IfMatch: new(md5Hex([]byte("other")))}),
			Entry("another size", op.DeleteObjectsEntry{IfMatchSize: new(uint64(1))}),
		)
		It("removes a delete marker's own version unchecked, holding the removal to the marker's state", func(ctx SpecContext) {
			made, err := f.store.DeleteObject(ctx, f.rec, small(""), op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			fake := bypassFake(func(*op.Request) bool { return true })
			f.env.Authz = fake
			o, err := del(ctx, f.alice, small(made.VersionID), true)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.DeleteMarker).To(BeTrue())
			Expect(w.states()).To(HaveLen(1))
			Expect(w.states()[0].DeleteMarker).To(BeTrue())
			Expect(w.removed()[0].p.Expect).To(BeIdenticalTo(w.states()[0]))
			Expect(fake.VerifyBucketOwnerOrPolicyCallCount()).To(BeZero(), "a marker holds no lock to bypass")
			Expect(f.stat(ctx, "small").Key.Instance).To(Equal("v1"), "the version below is current again")
		})
		// A null delete marker the read answers above null data the key's OLH
		// head holds carries that data's state, whose lock the check judges as
		// the marker's: the data is what a request naming null reads.
		DescribeTable("checks the lock of the null data below a null delete marker, holding the removal to the marker",
			func(ctx SpecContext, viaMulti bool, attrs map[string][]byte, header, locked bool) {
				// A suspended bucket's delete replaces the null version by a
				// marker, and a null write after it fails once its data is
				// stored, which the index then has no record of.
				rec := *f.rec
				rec.Info.Flags |= meta.BucketVersionsSuspended
				_, err := f.store.DeleteObject(ctx, &rec, small(""), op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				f.site().Settle(&rec)
				failed := f.site().Site.On(cephtap.Writes, cephtap.Calls("bucket_complete_op")).Refuse(cephtap.EIO)
				_, err = f.store.PutObject(ctx, &rec, small(""), strings.NewReader("again"), op.PutParams{Size: 5, Attrs: attrs})
				Expect(err).To(HaveOccurred())
				Expect(failed.Hits()).To(Equal(1))

				f.env.Authz = bypassFake(func(*op.Request) bool { return true })
				if viaMulti {
					err = multi(ctx, f.alice, header, small(meta.NullInstance))["small"]
				} else {
					_, err = del(ctx, f.alice, small(meta.NullInstance), header)
				}
				Expect(w.states()).To(HaveLen(1))
				marker := w.states()[0]
				Expect(marker.DeleteMarker).To(BeTrue())
				Expect(marker.NullData).NotTo(BeNil())
				if locked {
					Expect(err).To(MatchError(op.ErrAccessDenied))
					if !viaMulti {
						expectForbidden(err)
					}
					Expect(w.removed()).To(BeEmpty(), "the version is kept")
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(w.removed()).To(HaveLen(1))
				Expect(w.removed()[0].p.Expect).To(BeIdenticalTo(marker), "the removal held to the marker")
			},
			Entry("COMPLIANCE, DeleteObject", false, compliance(), false, true),
			Entry("a legal hold, DeleteObjects", true, held(), false, true),
			Entry("GOVERNANCE without the bypass, DeleteObject", false, governance(), false, true),
			Entry("GOVERNANCE bypassed, DeleteObject", false, governance(), true, false),
			Entry("no lock, DeleteObjects", true, nil, false, false),
		)
		It("holds the removal of a version that does not exist to the state that found none, which the store answers NoSuchKey, radosgw's 204", func(ctx SpecContext) {
			_, err := del(ctx, f.alice, small("v9"), false)
			Expect(err).NotTo(HaveOccurred())
			Expect(w.states()).To(HaveLen(1))
			Expect(w.states()[0].Exists).To(BeFalse())
			Expect(w.removed()).To(HaveLen(1))
			Expect(w.removed()[0].p.Expect).To(BeIdenticalTo(w.states()[0]))
			Expect(w.removed()[0].err).To(MatchError(op.ErrNoSuchKey))
		})
		DescribeTable("reads nothing for a delete naming no version on an enabled bucket, whose delete marker goes over a locked version",
			func(ctx SpecContext, viaMulti bool) {
				setAttrs(ctx, "v1", compliance())
				if viaMulti {
					Expect(multi(ctx, f.alice, true, small(""))["small"]).NotTo(HaveOccurred())
				} else {
					_, err := del(ctx, f.alice, small(""), true)
					Expect(err).NotTo(HaveOccurred())
				}
				Expect(w.asked()).To(BeEmpty())
				Expect(w.removed()).To(HaveLen(1))
				Expect(w.removed()[0].key).To(Equal(small("")))
				Expect(w.removed()[0].p.Expect).To(BeNil())
				Expect(exists(ctx, small("v1"))).To(BeTrue(), "below the marker")
			},
			Entry("DeleteObject", false),
			Entry("DeleteObjects", true),
		)
		Describe("on a suspended bucket", func() {
			BeforeEach(func(ctx SpecContext) { f.setBucketFlags(ctx, meta.BucketVersionsSuspended) })
			It("checks the null version a delete naming no version replaces with the null delete marker, read as StatObject reads it", func(ctx SpecContext) {
				setAttrs(ctx, meta.NullInstance, compliance())
				_, err := del(ctx, f.alice, small(""), false)
				expectForbidden(err)
				expectNoDelete(ctx, meta.NullInstance)
				Expect(w.asked()).To(HaveLen(1))
				Expect(w.asked()[0].forRemoval).To(BeFalse(), "the marker replaces the null version's entry and removes its data, whose lock it checks")
				Expect(w.asked()[0].key).To(Equal(small(meta.NullInstance)))
			})
			It("holds the null delete marker to the null version it replaces", func(ctx SpecContext) {
				Expect(multi(ctx, f.alice, false, small(""))["small"]).NotTo(HaveOccurred())
				Expect(w.states()).To(HaveLen(1))
				Expect(w.states()[0].Exists).To(BeTrue())
				Expect(w.removed()).To(HaveLen(1))
				Expect(w.removed()[0].key).To(Equal(small("")), "the delete still names no version")
				Expect(w.removed()[0].p.Expect).To(BeIdenticalTo(w.states()[0]))
				Expect(exists(ctx, small(meta.NullInstance))).To(BeFalse())
			})
			It("holds the null delete marker to the read that found no null version", func(ctx SpecContext) {
				_, err := f.store.DeleteObject(ctx, f.rec, small(meta.NullInstance), op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				_, err = del(ctx, f.alice, small(""), false)
				Expect(err).NotTo(HaveOccurred())
				Expect(w.states()).To(HaveLen(1))
				Expect(w.states()[0].Exists).To(BeFalse())
				Expect(w.removed()).To(HaveLen(1))
				Expect(w.removed()[0].p.Expect).To(BeIdenticalTo(w.states()[0]))
			})
		})
		It("answers a failed read as the delete's error, for DeleteObject and a DeleteObjects key", func(ctx SpecContext) {
			failing := f.site().Site.On(cephtap.Reads, f.at(f.headOf(small("v1")))).Every().Refuse(cephtap.EIO)
			_, err := del(ctx, f.alice, small("v1"), false)
			perKey := multi(ctx, f.alice, false, small("v1"))["small"]
			failing.Disarm()
			Expect(w.asked()).To(HaveLen(2))
			for i, got := range []error{err, perKey} {
				Expect(got).To(MatchError(ContainSubstring("input/output error")))
				Expect(got).To(BeIdenticalTo(w.asked()[i].err))
			}
			expectNoDelete(ctx, "v1")
		})

		Describe("after a refused removal", func() {
			// expectRefused checks that the store refused the first n of the
			// removals so far as those of another state.
			expectRefused := func(n int) {
				GinkgoHelper()
				Expect(len(w.removed())).To(BeNumerically(">=", n))
				for _, r := range w.removed()[:n] {
					Expect(r.err).To(MatchError(op.ErrConcurrentModification))
				}
			}
			It("reads the version again and refuses it when it is locked now", func(ctx SpecContext) {
				w.beforeRemoval = onCall(0, func(ctx context.Context) { setAttrs(ctx, "v1", compliance()) })
				_, err := del(ctx, f.alice, small("v1"), false)
				expectForbidden(err)
				Expect(w.removed()).To(HaveLen(1))
				expectRefused(1)
				Expect(w.asked()).To(HaveLen(2))
				for _, read := range w.asked() {
					Expect(read.forRemoval).To(BeTrue())
				}
				Expect(exists(ctx, small("v1"))).To(BeTrue(), "the version is kept")
			})
			DescribeTable("retries the delete held to the state read again",
				func(ctx SpecContext, viaMulti bool) {
					w.beforeRemoval = onCall(0, func(ctx context.Context) { touch(ctx, "v1", "b") })
					if viaMulti {
						Expect(multi(ctx, f.alice, false, small("v1"))["small"]).NotTo(HaveOccurred())
					} else {
						o, err := del(ctx, f.alice, small("v1"), false)
						Expect(err).NotTo(HaveOccurred())
						Expect(o.VersionID).To(Equal("v1"), "the retry's removal answers")
					}
					Expect(w.removed()).To(HaveLen(2))
					expectRefused(1)
					Expect(w.states()).To(HaveLen(2))
					Expect(w.removed()[0].p.Expect).To(BeIdenticalTo(w.states()[0]))
					Expect(w.removed()[1].p.Expect).To(BeIdenticalTo(w.states()[1]))
					Expect(exists(ctx, small("v1"))).To(BeFalse())
				},
				Entry("DeleteObject", false),
				Entry("DeleteObjects", true),
			)
			It("gives up past the bound with SlowDown, and never as if it had removed the version", func(ctx SpecContext) {
				w.beforeRemoval = func(ctx context.Context, n int) { touch(ctx, "v1", strconv.Itoa(n)) }
				o, err := del(ctx, f.alice, small("v1"), false)
				Expect(err).To(MatchError(op.ErrSlowDown))
				Expect(err).NotTo(MatchError(op.ErrConcurrentModification), "which DeleteObject answers as a success")
				Expect(o.VersionID).To(BeEmpty())
				Expect(w.removed()).To(HaveLen(lockedDeleteAttempts))
				expectRefused(lockedDeleteAttempts)
				Expect(exists(ctx, small("v1"))).To(BeTrue())
			})
			It("gives up past the bound, answering a DeleteObjects key SlowDown", func(ctx SpecContext) {
				w.beforeRemoval = func(ctx context.Context, n int) { touch(ctx, "v1", strconv.Itoa(n)) }
				Expect(multi(ctx, f.alice, false, small("v1"))["small"]).To(MatchError(op.ErrSlowDown))
				Expect(w.removed()).To(HaveLen(lockedDeleteAttempts))
				expectRefused(lockedDeleteAttempts)
				Expect(exists(ctx, small("v1"))).To(BeTrue())
			})
			It("evaluates the bypass again on the state read again", func(ctx SpecContext) {
				setAttrs(ctx, "v1", governance())
				w.beforeRemoval = onCall(0, func(ctx context.Context) { touch(ctx, "v1", "b") })
				fake := bypassFake(func(*op.Request) bool { return true })
				f.env.Authz = fake
				_, err := del(ctx, f.alice, small("v1"), true)
				Expect(err).NotTo(HaveOccurred())
				expectRefused(1)
				Expect(fake.VerifyBucketOwnerOrPolicyCallCount()).To(Equal(2))
				Expect(w.states()).To(HaveLen(2))
				for i, want := range w.states() {
					_, r, _, _ := fake.VerifyBucketOwnerOrPolicyArgsForCall(i)
					Expect(r.ObjState).To(BeIdenticalTo(want))
				}
			})
			DescribeTable("reads again a version the first read found none of, and refuses it when a lock came with it",
				func(ctx SpecContext, viaMulti bool) {
					w.beforeRemoval = onCall(0, func(ctx context.Context) {
						f.putObject(ctx, small("v9"), []byte("nine"), compliance())
					})
					if viaMulti {
						Expect(multi(ctx, f.alice, false, small("v9"))["small"]).To(MatchError(op.ErrAccessDenied))
					} else {
						_, err := del(ctx, f.alice, small("v9"), false)
						expectForbidden(err)
					}
					Expect(w.states()).To(HaveLen(2))
					Expect(w.states()[0].Exists).To(BeFalse())
					Expect(w.asked()[1].forRemoval).To(BeTrue())
					Expect(w.removed()).To(HaveLen(1))
					Expect(w.removed()[0].p.Expect).To(BeIdenticalTo(w.states()[0]))
					expectRefused(1)
					Expect(exists(ctx, small("v9"))).To(BeTrue(), "the version is kept")
				},
				Entry("DeleteObject", false),
				Entry("DeleteObjects", true),
			)
		})

		Describe("the bypass permission", func() {
			BeforeEach(func(ctx SpecContext) { setAttrs(ctx, "v1", governance()) })
			It("is not evaluated without the header, for either delete", func(ctx SpecContext) {
				fake := bypassFake(func(*op.Request) bool { return true })
				f.env.Authz = fake
				_, err := del(ctx, f.alice, small("v1"), false)
				expectForbidden(err)
				Expect(multi(ctx, f.alice, false, small("v1"))["small"]).To(MatchError(op.ErrAccessDenied))
				Expect(fake.VerifyBucketOwnerOrPolicyCallCount()).To(BeZero())
				Expect(fake.VerifyBucketCallCount()).To(Equal(2), "the delete's own permission and DeleteObjects' request check")
				Expect(fake.VerifyBucketInCallCount()).To(Equal(1), "the key's permission")
				expectNoDelete(ctx, "v1")
			})
			It("is s3:BypassGovernanceRetention on the version's object, WRITE its ACL permission, with the state the check read", func(ctx SpecContext) {
				fake := bypassFake(func(*op.Request) bool { return true })
				f.env.Authz = fake
				r := f.req(http.MethodDelete, "plain", "small")
				r.Object = small("v1")
				Expect(op.Run(ctx, &op.DeleteObject{BypassHeader: true}, r)).To(Succeed())
				Expect(fake.VerifyBucketOwnerOrPolicyCallCount()).To(Equal(1))
				_, br, a, perm := fake.VerifyBucketOwnerOrPolicyArgsForCall(0)
				Expect(a).To(Equal(policy.S3BypassGovernanceRetention))
				Expect(perm).To(Equal(acl.PermWrite), "rgw_iam_policy.h op_to_perm")
				Expect(br.Object).To(Equal(small("v1")))
				Expect(w.states()).To(HaveLen(1))
				Expect(br.ObjState).To(BeIdenticalTo(w.states()[0]))
				Expect(br.Identity).To(Equal(r.Identity))
				Expect(br.BucketRec).To(BeIdenticalTo(r.BucketRec))
				Expect(br).NotTo(BeIdenticalTo(r))
				Expect(r.ObjState).To(BeNil(), "the request itself is left as it was")
				Expect(w.removed()).To(HaveLen(1))
				Expect(exists(ctx, small("v1"))).To(BeFalse())
			})
			It("is evaluated for each DeleteObjects key on its own ARN", func(ctx SpecContext) {
				a, b := meta.ObjKey{Name: "a", Instance: "v1"}, meta.ObjKey{Name: "b", Instance: "v1"}
				f.putObject(ctx, a, []byte("a"), governance())
				f.putObject(ctx, b, []byte("b"), governance())
				fake := bypassFake(func(r *op.Request) bool { return r.Object.Name != "a" })
				f.env.Authz = fake
				errs := multi(ctx, f.alice, true, a, b)
				Expect(errs["a"]).To(MatchError(op.ErrAccessDenied))
				Expect(errs["b"]).NotTo(HaveOccurred())
				Expect(fake.VerifyBucketOwnerOrPolicyCallCount()).To(Equal(2))
				var names []string
				for i := range 2 {
					_, r, _, _ := fake.VerifyBucketOwnerOrPolicyArgsForCall(i)
					names = append(names, r.Object.Name)
				}
				Expect(names).To(ConsistOf("a", "b"))
				Expect(w.removed()).To(HaveLen(1))
				Expect(w.removed()[0].key.Name).To(Equal("b"))
				Expect(exists(ctx, a)).To(BeTrue())
				Expect(exists(ctx, b)).To(BeFalse())
			})
			DescribeTable("takes a refusal of any kind for no bypass and fails nothing on its account",
				func(ctx SpecContext, refusal error) {
					fake := &opfakes.FakeAuthorizer{}
					fake.VerifyBucketOwnerOrPolicyReturns(refusal)
					f.env.Authz = fake
					_, err := del(ctx, f.alice, small("v1"), true)
					expectForbidden(err)
					expectNoDelete(ctx, "v1")
				},
				Entry("an access denial", op.ErrAccessDenied),
				Entry("a fault, tags it could not read", fmt.Errorf("%w: tags unreadable", op.ErrInternalError)),
				Entry("a refusal marked before verify_permission", op.BeforeVerify(op.ErrUserSuspended)),
			)
			It("is not evaluated for a requester the delete's permission refused and op.Run lets through, stricter than radosgw, whose bypass_perm stays true for it", func(ctx SpecContext) {
				fake := bypassFake(func(*op.Request) bool { return true })
				fake.VerifyBucketReturns(op.ErrAccessDenied)
				f.env.Authz = fake
				admin := f.alice
				admin.Admin = true
				_, err := del(ctx, admin, small("v1"), true)
				expectForbidden(err)
				Expect(fake.VerifyBucketOwnerOrPolicyCallCount()).To(BeZero())
				expectNoDelete(ctx, "v1")
			})
		})
	})

	// Under COMPLIANCE a check made where none belongs would refuse the delete.
	// The store refuses the first delete of each such version, for the record to
	// be read again, and the second is held to the version read before it.
	DescribeTable("checks nothing on a bucket without object lock, and reads only what carries a lock",
		func(ctx SpecContext, flags uint32, locked int) {
			attrs := map[string][]byte{}
			if locked > 0 {
				attrs = compliance()
			}
			// Each key names the version its object has, or the one written last.
			single := []meta.ObjKey{{Name: "d"}, {Name: "e", Instance: meta.NullInstance}, {Name: "g", Instance: "v1"}}
			keys := []meta.ObjKey{{Name: "a"}, {Name: "b", Instance: meta.NullInstance}, {Name: "c", Instance: "v1"}}
			for _, key := range slices.Concat(single, keys) {
				f.putObject(ctx, meta.ObjKey{Name: key.Name}, []byte("x"), attrs)
			}
			f.setBucketFlags(ctx, flags)
			if flags != 0 {
				f.putObject(ctx, single[2], []byte("one"), attrs)
				f.putObject(ctx, keys[2], []byte("one"), attrs)
			}
			w := watch()
			fake := bypassFake(func(*op.Request) bool { return true })
			f.env.Authz = fake
			for _, key := range single {
				_, err := del(ctx, f.alice, key, true)
				Expect(err).NotTo(HaveOccurred(), "DeleteObject of %q", key.Instance)
			}
			Expect(multi(ctx, f.alice, true, keys...)).To(Equal(map[string]error{"a": nil, "b": nil, "c": nil}))
			Expect(w.asked()).To(HaveLen(locked))
			Expect(fake.VerifyBucketOwnerOrPolicyCallCount()).To(BeZero())
			Expect(w.removed()).To(HaveLen(6 + locked))
			refused := 0
			for _, r := range w.removed() {
				if r.p.LockDecided {
					Expect(r.p.Expect != nil || r.p.AssertEpoch != 0).To(BeTrue(), "held to the version read")
					continue
				}
				Expect(r.p.Expect).To(BeNil())
				Expect(r.p.AssertEpoch).To(BeZero())
				switch {
				case errors.Is(r.err, op.ErrLockUnchecked):
					refused++
				case r.key.Instance == "v1" && flags == 0:
					Expect(r.err).To(MatchError(op.ErrNoSuchKey))
				default:
					Expect(r.err).NotTo(HaveOccurred())
				}
			}
			Expect(refused).To(Equal(locked))
			for _, key := range slices.Concat(single, keys) {
				Expect(exists(ctx, key)).To(BeFalse(), "%v", key)
			}
		},
		Entry("a versioned bucket", uint32(meta.BucketVersioned), 0),
		Entry("a bucket whose versioning was never enabled", uint32(0), 0),
		Entry("a versioned bucket, the four versions its deletes remove under COMPLIANCE", uint32(meta.BucketVersioned), 4),
		Entry("a bucket whose versioning was never enabled, the four objects its deletes remove under COMPLIANCE", uint32(0), 4),
	)
})
