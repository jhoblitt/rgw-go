//go:build integration

package op_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A bucket's record can be older than a lock of a version: a request holds the
// one it loaded, and a gateway that missed a notify the one in its cache.
var _ = Describe("a delete whose bucket's record is older than the lock", cephtest.CheckCluster, func() {
	const enabled, suspended = meta.BucketVersioned, meta.BucketVersioned | meta.BucketVersionsSuspended
	var f *writeFixture
	BeforeEach(func(ctx SpecContext) {
		f = newWriteSite(ctx)
		f.env.Now = smallMtime
	})
	small := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "small", Instance: instance} }
	attrsOf := func(lock string) map[string][]byte {
		if lock == "ON" {
			return map[string][]byte{meta.AttrObjectLegalHold: legalHoldBytes("ON")}
		}
		return map[string][]byte{meta.AttrObjectRetention: retentionBytes(lock, day(3))}
	}
	setFlags := func(ctx context.Context, flags uint32) {
		GinkgoHelper()
		f.rec = editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = flags })
	}
	// lockAs gives small's version instance the lock, as a request on the
	// bucket's current record does.
	lockAs := func(ctx context.Context, instance, lock string) {
		GinkgoHelper()
		st, err := f.store.StatObject(ctx, f.rec, small(instance))
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue())
		Expect(f.store.SetObjectAttrs(ctx, st, attrsOf(lock), nil)).To(Succeed())
	}

	// A shape is a delete of small naming named under a record of the flags was,
	// which removes the version removed. now are the bucket's flags since.
	type shape struct {
		name           string
		was, now       uint32
		seed           func(ctx context.Context)
		named, removed string
		cond, marker   bool // it names the version's ETag; under now it writes a marker instead
	}
	v1 := func(ctx context.Context) { f.putVersion(ctx, "small", "v1", "one") } //nolint:ginkgolinter // the specs are generated from it
	shapes := []shape{                                                          //nolint:ginkgolinter // the specs are generated from it
		{name: "a version by its id", was: enabled, now: enabled, seed: v1, named: "v1", removed: "v1"},
		{name: "a version by its id and ETag", was: enabled, now: enabled, seed: v1, named: "v1", removed: "v1", cond: true},
		{name: "a version by its id on a suspended bucket", was: suspended, now: suspended, seed: v1, named: "v1", removed: "v1"},
		{name: "a null version by its id", was: enabled, now: enabled, named: meta.NullInstance, removed: meta.NullInstance},
		{name: "a null version by its id and ETag", was: enabled, now: enabled, named: meta.NullInstance, removed: meta.NullInstance, cond: true},
		{name: "a null version by its id below another", was: enabled, now: enabled, seed: v1, named: meta.NullInstance, removed: meta.NullInstance},
		{name: "the null version of a suspended bucket", was: suspended, now: suspended, removed: meta.NullInstance},
		{name: "the null version of a suspended bucket by its ETag", was: suspended, now: suspended, removed: meta.NullInstance, cond: true},
		{name: "the null version of a bucket enabled again since", was: suspended, now: enabled, removed: meta.NullInstance, marker: true},
		{name: "a plain object of a bucket never versioned", removed: meta.NullInstance},
		{name: "a plain object by the null id, of a bucket never versioned", named: meta.NullInstance, removed: meta.NullInstance},
		{name: "a plain object of a bucket versioned since", now: enabled, removed: meta.NullInstance, marker: true},
		{name: "a plain object by the null id, of a bucket versioned since", now: enabled, named: meta.NullInstance, removed: meta.NullInstance},
		{name: "a null version under an OLH on a bucket never versioned", removed: meta.NullInstance, seed: func(ctx context.Context) {
			setFlags(ctx, enabled)
			v1(ctx)
			setFlags(ctx, 0)
		}},
	}
	// run is the shape's delete through g, as DeleteObjects makes it for multi.
	run := func(ctx context.Context, g op.ObjectStore, buckets op.BucketStore, sh shape, multi, bypass bool) (op.DeleteResult, error) {
		GinkgoHelper()
		env := *f.env
		env.Objects, env.Buckets = g, buckets
		var etag *string
		if sh.cond {
			st, err := f.store.StatObject(ctx, f.rec, small(sh.removed))
			Expect(err).NotTo(HaveOccurred())
			etag = new(st.ETag)
		}
		if !multi {
			r := f.req(http.MethodDelete, "plain", "small")
			r.Object, r.Env = small(sh.named), &env
			o := &op.DeleteObject{IfMatch: etag, BypassHeader: bypass}
			err := op.Run(ctx, o, r)
			if err != nil {
				Expect(op.AsError(err).Message).To(Equal(msgForbiddenByLock))
			}
			return op.DeleteResult{DeleteMarker: o.DeleteMarker, MarkerVersionID: o.VersionID}, err
		}
		m := &multiDelete{}
		o := m.op([]op.DeleteObjectsEntry{{Key: small(sh.named), IfMatch: etag}}, nil)
		o.BypassHeader = bypass
		r := f.multiReq("x")
		r.Env = &env
		Expect(op.Run(ctx, o, r)).To(Succeed())
		Expect(m.results).To(HaveLen(1))
		return m.results[0], m.results[0].Err
	}
	expectKept := func(ctx context.Context, sh shape, lock string) {
		GinkgoHelper()
		st, err := f.store.StatObject(ctx, f.rec, small(sh.removed))
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue(), "the version is stored")
		for name, v := range attrsOf(lock) {
			Expect(st.Attrs).To(HaveKeyWithValue(name, v))
		}
		f.site().Settle(f.rec)
		want := small(sh.removed)
		if want.Instance == meta.NullInstance {
			want.Instance = ""
		}
		Expect(versionsIn(ctx, f.site(), "plain")).To(ContainElement(want))
	}
	prepare := func(ctx context.Context, sh shape) {
		GinkgoHelper()
		setFlags(ctx, sh.was)
		if sh.seed != nil {
			sh.seed(ctx)
			f.rec = editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Flags = sh.was })
		}
	}
	// firstUnlinked has another request replay the key's log ahead of the delete
	// that logged a removal there.
	firstUnlinked := func() *cephtap.Arm {
		return f.site().Site.On(cephtap.Writes, func(o cephtap.Op) bool {
			return cephtap.Calls("bucket_unlink_instance")(o) || cephtap.Calls("bucket_link_olh")(o)
		}).MayTakeNone().After(func(ctx context.Context, _ cephtap.Op) {
			defer GinkgoRecover()
			Expect(f.store.StatObject(ctx, f.rec, small(""))).Error().NotTo(HaveOccurred())
		}).Send()
	}
	answers := func(ctx context.Context, sh shape, lock string, res op.DeleteResult, err error) {
		GinkgoHelper()
		if sh.marker {
			Expect(err).NotTo(HaveOccurred())
			Expect(res.DeleteMarker).To(BeTrue())
			Expect(res.MarkerVersionID).NotTo(Equal("null"))
		} else {
			Expect(err).To(MatchError(op.ErrAccessDenied))
		}
		expectKept(ctx, sh, lock)
	}

	for _, multi := range []bool{false, true} {
		via := "DeleteObject"
		if multi {
			via = "DeleteObjects"
		}
		for _, sh := range shapes {
			for _, lock := range []string{"ON", "COMPLIANCE", "GOVERNANCE"} {
				for _, others := range []bool{false, true} {
					if others && (sh.was == 0 || lock == "GOVERNANCE") {
						continue // no log to replay, or one the replay itself carries out
					}
					name := fmt.Sprintf("%s, %s, %s", via, sh.name, lock)
					if others {
						name += ", another request's replay first"
					}
					It("keeps what was locked while the request was under way: "+name, func(ctx SpecContext) {
						prepare(ctx, sh)
						w := &deleteWatch{ObjectStore: f.store, beforeRemoval: onCall(0, func(ctx context.Context) {
							setFlags(ctx, sh.now|meta.BucketObjLockEnabled)
							lockAs(ctx, sh.removed, lock)
						})}
						var logged *cephtap.Arm
						if others {
							logged = firstUnlinked()
						}
						res, err := run(ctx, w, f.store, sh, multi, false)
						answers(ctx, sh, lock, res, err)
						if others && !sh.marker {
							Expect(logged.Hits()).To(BeZero(), "it is refused before it logs a removal")
						} else if others {
							Expect(logged.Hits()).To(Equal(1), "the marker's link")
						}
					})
				}
			}
			It(fmt.Sprintf("keeps what was locked behind a lost notify: %s, %s", via, sh.name), func(ctx SpecContext) {
				prepare(ctx, sh)
				g := staleGateway(ctx, f.site(), "plain", func(rec *op.BucketRecord) { rec.Info.Flags = sh.now | meta.BucketObjLockEnabled })
				var err error
				f.rec, err = f.store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				lockAs(ctx, sh.removed, "ON")
				res, err := run(ctx, g, g, sh, multi, false)
				answers(ctx, sh, "ON", res, err)
				now, err := g.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(now.Info.ObjLockEnabled()).To(BeTrue(), "the gateway's next request has the current record")
			})
			// The permission reads the version for its tags, and the first round
			// takes that read for its own, though it checks no lock of it.
			It(fmt.Sprintf("keeps what was locked behind a lost notify under a policy on the object's tags: %s, %s", via, sh.name), func(ctx SpecContext) {
				prepare(ctx, sh)
				f.env.Authz = authz.New(authz.DefaultConfig(f.store.Release()))
				f.setBucketAttrs(ctx, map[string][]byte{op.AttrIAMPolicy: []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*",` +
					`"Action":["s3:DeleteObject","s3:DeleteObjectVersion"],"Resource":"arn:aws:s3:::plain/*","Condition":{"StringEquals":{"s3:ExistingObjectTag/team":"b"}}}]}`)})
				g := staleGateway(ctx, f.site(), "plain", func(rec *op.BucketRecord) { rec.Info.Flags = sh.now | meta.BucketObjLockEnabled })
				var err error
				f.rec, err = f.store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				lockAs(ctx, sh.removed, "ON")
				res, err := run(ctx, g, g, sh, multi, false)
				answers(ctx, sh, "ON", res, err)
			})
			if sh.marker {
				continue
			}
			for _, bypass := range []string{"allowed", "refused"} {
				It(fmt.Sprintf("judges the governance bypass, %s, of a lock set while the request was under way: %s, %s", bypass, via, sh.name), func(ctx SpecContext) {
					prepare(ctx, sh)
					f.env.Authz = &opfakes.FakeAuthorizer{VerifyBucketOwnerOrPolicyStub: func(context.Context, *op.Request, policy.Action, acl.Permission) error {
						if bypass == "refused" {
							return op.ErrAccessDenied
						}
						return nil
					}}
					w := &deleteWatch{ObjectStore: f.store, beforeRemoval: onCall(0, func(ctx context.Context) {
						setFlags(ctx, sh.now|meta.BucketObjLockEnabled)
						lockAs(ctx, sh.removed, "GOVERNANCE")
					})}
					_, err := run(ctx, w, f.store, sh, multi, true)
					if bypass == "refused" {
						Expect(err).To(MatchError(op.ErrAccessDenied))
						expectKept(ctx, sh, "GOVERNANCE")
						return
					}
					Expect(err).NotTo(HaveOccurred())
					st, serr := f.store.StatObject(ctx, f.rec, small(sh.removed))
					Expect(serr).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeFalse())
				})
			}
			It(fmt.Sprintf("removes what a lock sits on that no check of the bucket protects: %s, %s", via, sh.name), func(ctx SpecContext) {
				prepare(ctx, sh)
				lockAs(ctx, sh.removed, "COMPLIANCE")
				w := &deleteWatch{ObjectStore: f.store}
				_, err := run(ctx, w, f.store, sh, multi, false)
				Expect(err).NotTo(HaveOccurred())
				Expect(w.removed()).To(HaveLen(2), "the store refuses the first, and the record read since has no object lock")
				st, serr := f.store.StatObject(ctx, f.rec, small(sh.removed))
				Expect(serr).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeFalse())
			})
		}
	}

	// The lock lands between what the store reads of the version and what it
	// writes to remove it.
	for _, sh := range shapes {
		if sh.cond || sh.marker {
			continue
		}
		inits := func(o cephtap.Op) bool { return cephtap.Calls("obj_remove")(o) || headInit(o) }
		indexed := func(o cephtap.Op) bool {
			return cephtap.Calls("bucket_unlink_instance")(o) || cephtap.Calls("bucket_link_olh")(o)
		}
		for _, at := range []struct {
			name  string
			match cephtap.Match
			after bool
		}{
			{"the first write of a head", inits, false},
			{"the write of the index", indexed, false},
			{"the write of the index has landed", indexed, true},
		} {
			if sh.was == 0 && at.name != "the first write of a head" {
				continue
			}
			for _, lock := range []string{"ON", "GOVERNANCE"} {
				It(fmt.Sprintf("keeps a version locked at %s: %s, %s", at.name, sh.name, lock), func(ctx SpecContext) {
					prepare(ctx, sh)
					hook := func(ctx context.Context, _ cephtap.Op) {
						defer GinkgoRecover()
						setFlags(ctx, sh.now|meta.BucketObjLockEnabled)
						lockAs(ctx, sh.removed, lock)
					}
					pick := f.site().Site.On(cephtap.Writes, at.match)
					if at.after {
						pick.After(hook).Send()
					} else {
						pick.Before(hook).Send()
					}
					res, err := run(ctx, f.store, f.store, sh, false, false)
					answers(ctx, sh, lock, res, err)
				})
			}
		}
	}

	// A conditional delete marker carries out what is pending on the key before it
	// evaluates its condition, and goes on with the head that it reads after.
	for _, at := range []struct {
		name  string
		match cephtap.Match
	}{{"reads the log", cephtap.Calls("bucket_read_olh_log")}, {"trims the log", cephtap.Calls("bucket_trim_olh_log")}} {
		for _, lock := range []string{"ON", "GOVERNANCE"} {
			It(fmt.Sprintf("keeps the null version locked while a conditional delete of the key %s of another's removal: %s", at.name, lock), func(ctx SpecContext) {
				sh := shape{was: suspended, now: suspended, seed: v1, removed: meta.NullInstance, cond: true}
				prepare(ctx, sh)
				var held *cephtap.Arm
				w := &deleteWatch{ObjectStore: f.store, beforeRemoval: onCall(0, func(ctx context.Context) {
					Expect(f.store.DeleteObject(ctx, f.rec, small("v1"), op.DeleteParams{SkipOLHUpdate: true, LockDecided: true})).Error().NotTo(HaveOccurred())
					held = f.site().Site.On(at.match).After(func(ctx context.Context, _ cephtap.Op) {
						defer GinkgoRecover()
						setFlags(ctx, sh.now|meta.BucketObjLockEnabled)
						lockAs(ctx, sh.removed, lock)
					}).Send()
				})}
				res, err := run(ctx, w, f.store, sh, false, false)
				Expect(held.Hits()).To(Equal(1))
				answers(ctx, sh, lock, res, err)
			})
		}
	}

	It("keeps a plain object without a write tag that is locked before its removal", func(ctx SpecContext) {
		p := f.headOf(small(""))
		f.site().Site.Edit(p.pool, p.ns, p.oid, func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrIDTag) })
		f.site().Site.On(cephtap.Writes, cephtap.Calls("obj_remove")).Before(func(ctx context.Context, _ cephtap.Op) {
			defer GinkgoRecover()
			setFlags(ctx, meta.BucketObjLockEnabled)
			lockAs(ctx, "null", "GOVERNANCE")
		}).Send()
		sh := shapes[9]
		res, err := run(ctx, f.store, f.store, sh, false, false)
		answers(ctx, sh, "GOVERNANCE", res, err)
	})

	Describe("on a bucket that never had object lock", func() {
		type cost struct{ record, reads, writes int }
		// costOf counts what a delete of sh asks of Ceph once it has loaded the
		// bucket's record: the reads of that record, and of anything, and the
		// writes.
		costOf := func(ctx context.Context, sh shape) cost {
			GinkgoHelper()
			prepare(ctx, sh)
			f.site().Settle(f.rec)
			record := f.site().Site.Record(cephtap.Reads, f.at(f.instanceOf()))
			reads, writes := f.site().Site.Record(cephtap.Reads), f.site().Site.Record(cephtap.Writes)
			w := &deleteWatch{ObjectStore: f.store, beforeRemoval: onCall(0, func(context.Context) {
				record.Clear()
				reads.Clear()
				writes.Clear()
			})}
			_, err := run(ctx, w, f.store, sh, false, false)
			Expect(err).NotTo(HaveOccurred())
			f.site().Settle(f.rec)
			c := cost{len(record.Ops()), len(reads.Ops()), len(writes.Ops())}
			AddReportEntry("cost of "+sh.name, fmt.Sprintf("%+v", c), ReportEntryVisibilityAlways)
			return c
		}
		for _, sh := range shapes[:12] {
			if sh.marker {
				continue
			}
			It("reads the bucket's record no second time: "+sh.name, func(ctx SpecContext) {
				Expect(costOf(ctx, sh).record).To(BeZero())
			})
		}
		It("reads the head of a plain object once", func(ctx SpecContext) {
			Expect(costOf(ctx, shapes[9]).reads).To(Equal(1))
		})
	})

	// What a stale record hides of MFA delete, the version removed does not
	// tell (docs/differences.md, "A delete under a record older than MFA delete
	// asks for no code").
	for _, sh := range []shape{shapes[0], shapes[11]} {
		It("asks for no MFA code under a record from before MFA delete: "+sh.name, func(ctx SpecContext) {
			prepare(ctx, sh)
			w := &deleteWatch{ObjectStore: f.store, beforeRemoval: onCall(0, func(ctx context.Context) {
				setFlags(ctx, enabled|meta.BucketMFAEnabled)
			})}
			_, err := run(ctx, w, f.store, sh, false, false)
			Expect(err).NotTo(HaveOccurred())
			st, serr := f.store.StatObject(ctx, f.rec, small(sh.removed))
			Expect(serr).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeFalse())
		})
	}
})

// headInit matches the init of a modification of a key's OLH, the first write
// that a versioned delete makes to the key's head.
var headInit = cephtap.Step(func(st *radosclient.SetXattrStep) bool {
	return strings.HasPrefix(st.Name, meta.AttrOLHPendingPrefix)
})
