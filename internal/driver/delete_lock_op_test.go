package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/lifecycle/lifecyclefakes"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// indexFailures are the errors the specs fail an index completion with: no
// space, and a timeout, whose op may yet land.
var indexFailures = []struct {
	name string
	err  error
}{{"ENOSPC", radosclient.ErrNoSpace}, {"a timeout", radosclient.ErrTimedOut}}

// statHook is an object store whose StatObject and StatForRemoval run fn
// once, after the first read either answers: a write landing between a
// delete's object-lock check and its removal.
type statHook struct {
	op.ObjectStore
	once sync.Once
	fn   func()
}

func (h *statHook) StatObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	st, err := h.ObjectStore.StatObject(ctx, rec, key)
	h.once.Do(h.fn)
	return st, err
}

func (h *statHook) StatForRemoval(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	st, err := h.ObjectStore.StatForRemoval(ctx, rec, key)
	h.once.Do(h.fn)
	return st, err
}

// RGWDeleteObj and RGWDeleteMultiObj check a named version's retention and
// legal hold through verify_object_lock before they remove it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5186-L5221 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5576-L5611 at v20.2.4).
var _ = Describe("DeleteObject and DeleteObjects over the RADOS store on a bucket with object lock", func() {
	const zgID = "zg-ceph-objectstore"
	var (
		c     *fakerados.Cluster
		ac    *aroundCluster
		hooks *writeHooks
		s     *driver.Store
		env   *op.Env
		rec   *op.BucketRecord
		alice op.Identity
		clock atomic.Int64
	)
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	version := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
	BeforeEach(func(ctx SpecContext) {
		clock.Store(time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC).UnixNano())
		c = newPutCluster()
		c.SetClock(now)
		hooks = &writeHooks{}
		ac = &aroundCluster{Cluster: c}
		ac.set(hooks.around)
		r := denc.Squid
		var err error
		s, err = driver.Open(ctx, ac, conf(map[string]string{"rgw_cache_enabled": "false"}), driver.Options{Release: &r})
		Expect(err).NotTo(HaveOccurred())
		driver.SetClock(s, now)
		s.SetReshardWaitForTest(0)
		driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
		DeferCleanup(s.Close)
		DeferCleanup(func() {
			ac.set(nil)
			settle(s)
		})
		env = s.Env()
		env.Authz = op.OwnerOnly{}
		env.Now = now
		u := meta.NewUserInfo()
		u.UserID, u.DisplayName = meta.UserID{ID: "alice"}, "Alice"
		alice = op.Identity{User: &u, Owner: initiator, OpMask: op.OpTypeAll}

		rec, err = s.CreateBucket(ctx, op.CreateBucketParams{
			Name: "locked", Owner: initiator, Zonegroup: zgID,
			Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs:     attrsWithACL(initiator), Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		rec.Info.Flags |= meta.BucketVersioned | meta.BucketObjLockEnabled
		Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
		rec, err = s.GetBucket(ctx, "", "locked")
		Expect(err).NotTo(HaveOccurred())
		for _, v := range []string{"v1", "v2"} {
			body := []byte("data-" + v)
			_, err := s.PutObject(ctx, rec, version(v), bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
			Expect(err).NotTo(HaveOccurred(), "the put of %s", v)
		}
		settle(s)
	})

	retention := func(mode string) []byte {
		e := denc.NewEncoder()
		meta.ObjectRetention{Mode: mode, RetainUntil: time.Date(2030, 1, 3, 0, 0, 0, 0, time.UTC)}.Encode(e, denc.Squid)
		return e.Bytes()
	}
	// setAttrs writes attrs to key's version, as PutObjectRetention and
	// PutObjectAcl do, which gives its head a fresh write tag.
	setAttrs := func(ctx context.Context, key meta.ObjKey, attrs map[string][]byte) {
		GinkgoHelper()
		st, err := s.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue(), "version %v", key)
		Expect(s.SetObjectAttrs(ctx, st, attrs, nil)).To(Succeed())
		settle(s)
	}
	lockKey := func(ctx context.Context, key meta.ObjKey, mode string) {
		GinkgoHelper()
		setAttrs(ctx, key, map[string][]byte{meta.AttrObjectRetention: retention(mode)})
	}
	lockVersion := func(ctx context.Context, instance, mode string) {
		GinkgoHelper()
		lockKey(ctx, version(instance), mode)
	}
	aclWrite := func(ctx context.Context, instance string) {
		GinkgoHelper()
		setAttrs(ctx, version(instance), map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(initiator, "Alice "+instance))})
	}
	legalHold := func(ctx context.Context, key meta.ObjKey) {
		GinkgoHelper()
		setAttrs(ctx, key, map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})})
	}
	compliance := func(ctx context.Context, key meta.ObjKey) {
		GinkgoHelper()
		lockKey(ctx, key, "COMPLIANCE")
	}
	// getFirst is a GET of name, whose follow of its OLH replays a delete's
	// pending entries, and trims them or clears the OLH, before that delete's
	// own replay, with nothing of the write tag the delete's check read. Only
	// a replay takes the entries off the key's OLH entry, or the entry itself.
	getFirst := func(ctx context.Context, name string) {
		GinkgoHelper()
		_, err := s.StatObject(ctx, rec, meta.ObjKey{Name: name})
		Expect(err).NotTo(HaveOccurred())
		e, ok := c.OLHEntry(rookIndexPool, "", indexShardOID(rec, name), name)
		if ok {
			Expect(e.PendingLog).To(BeEmpty(), "the GET's replay applied the delete's entries")
		}
	}

	// run is a DeleteObject of key, its completions left pending.
	run := func(ctx context.Context, key meta.ObjKey, header bool) (*op.DeleteObject, error) {
		r := &op.Request{Method: http.MethodDelete, Bucket: "locked", Object: key, Identity: alice, Env: env, Header: http.Header{}, Query: url.Values{}}
		o := &op.DeleteObject{BypassHeader: header}
		err := op.Run(ctx, o, r)
		return o, err
	}
	del := func(ctx context.Context, key meta.ObjKey, header bool) (*op.DeleteObject, error) {
		o, err := run(ctx, key, header)
		settle(s)
		return o, err
	}
	multi := func(ctx context.Context, header bool, keys ...meta.ObjKey) []op.DeleteResult {
		GinkgoHelper()
		var (
			mu      sync.Mutex
			results []op.DeleteResult
		)
		es := make([]op.DeleteObjectsEntry, len(keys))
		for i, k := range keys {
			es[i] = op.DeleteObjectsEntry{Key: k}
		}
		o := &op.DeleteObjects{
			Parse:  func([]byte) ([]op.DeleteObjectsEntry, error) { return es, nil },
			Status: func(err error) { Fail("the request was refused: " + err.Error()) },
			Begin:  func() error { return nil },
			Result: func(res op.DeleteResult) {
				mu.Lock()
				defer mu.Unlock()
				results = append(results, res)
			},
			BypassHeader: header,
		}
		r := &op.Request{
			Method: http.MethodPost, Bucket: "locked", Identity: alice, Env: env,
			Header: http.Header{"Content-Length": {"1"}}, Query: url.Values{}, Body: strings.NewReader("x"), ContentLength: 1,
		}
		Expect(op.Run(ctx, o, r)).To(Succeed())
		settle(s)
		Expect(results).To(HaveLen(len(keys)))
		return results
	}
	// deleteVia deletes key through DeleteObject, or through DeleteObjects
	// when viaMulti is set, and returns its answer.
	deleteVia := func(ctx context.Context, viaMulti bool, key meta.ObjKey, header bool) error {
		if viaMulti {
			return multi(ctx, header, key)[0].Err
		}
		_, err := del(ctx, key, header)
		return err
	}
	expectForbidden := func(viaMulti bool, err error) {
		GinkgoHelper()
		Expect(err).To(MatchError(op.ErrAccessDenied))
		if !viaMulti {
			Expect(op.AsError(err).Message).To(Equal("forbidden by object lock"))
		}
	}

	shard := func() string { return indexShardOID(rec, "k") }
	list := func() []rgwcls.DirEntry { return c.ListEntries(rookIndexPool, "", shard(), "k") }
	// listedKey is the list entries of key name, a delete marker's by what
	// it is and a version's by its instance.
	listedKey := func(name string) []string {
		var out []string
		for _, en := range c.ListEntries(rookIndexPool, "", indexShardOID(rec, name), name) {
			if en.Flags&rgwcls.FlagDeleteMarker != 0 {
				out = append(out, "a delete marker")
				continue
			}
			out = append(out, en.Key.Instance)
		}
		return out
	}
	listed := func() []string { return listedKey("k") }
	instanceEntry := func(instance string) bool {
		_, ok := c.InstanceEntry(rookIndexPool, "", shard(), rgwcls.ObjKey{Name: "k", Instance: instance})
		return ok
	}
	currents := func() []string {
		var out []string
		for _, en := range list() {
			if en.Flags&rgwcls.FlagCurrent != 0 {
				out = append(out, en.Key.Instance)
			}
		}
		return out
	}
	head := func(instance string) *fakerados.Object {
		return c.Object(testDataPool, "", rec.Info.Bucket.Marker+"_"+version(instance).OID())
	}
	versions := func(ctx context.Context) []string {
		GinkgoHelper()
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 100, ListVersions: true})
		Expect(err).NotTo(HaveOccurred())
		return versionIDs(res.Entries)
	}
	unlinks := func() int {
		n := 0
		for _, w := range c.WritesTo(rookIndexPool, "", shard()) {
			if callsMethod(w.Steps(), "bucket_unlink_instance") {
				n++
			}
		}
		return n
	}
	// atUnlink arms fn to run once the n-th later unlink of a version has
	// landed, before the replay that removes it.
	atUnlink := func(n int, fn func()) {
		hooks.add(&writeHook{match: func(w *radosclient.WriteOp) bool { return callsMethod(w.Steps(), "bucket_unlink_instance") }, n: n, fn: fn})
	}
	// expectKept checks version instance is as it was: its head, its instance
	// entry and its list entry, listed by ListObjectVersions, and current
	// again when it was current.
	expectKept := func(ctx context.Context, instance string, wasCurrent bool) {
		GinkgoHelper()
		Expect(head(instance)).NotTo(BeNil(), "the version's head")
		Expect(instanceEntry(instance)).To(BeTrue(), "its instance entry")
		Expect(listed()).To(ConsistOf("v1", "v2"), "its list entry, and the other version's")
		Expect(versions(ctx)).To(ContainElement("k@"+instance), "ListObjectVersions lists it")
		want := []string{"v2"}
		if wasCurrent {
			want = []string{instance}
		}
		Expect(currents()).To(Equal(want), "one version current, as before the delete")
	}

	DescribeTable("refuses a locked version and keeps it",
		func(ctx SpecContext, viaMulti bool, instance, mode string, header bool) {
			lockVersion(ctx, instance, mode)
			expectForbidden(viaMulti, deleteVia(ctx, viaMulti, version(instance), header))
			expectKept(ctx, instance, instance == "v2")
		},
		Entry("COMPLIANCE on a noncurrent version, DeleteObject with the header", false, "v1", "COMPLIANCE", true),
		Entry("GOVERNANCE on the current version, DeleteObject without the header", false, "v2", "GOVERNANCE", false),
		Entry("COMPLIANCE on a noncurrent version, DeleteObjects with the header", true, "v1", "COMPLIANCE", true),
		Entry("GOVERNANCE on the current version, DeleteObjects without the header", true, "v2", "GOVERNANCE", false),
	)
	DescribeTable("removes a GOVERNANCE version with the header and the owner's bypass",
		func(ctx SpecContext, viaMulti bool) {
			lockVersion(ctx, "v1", "GOVERNANCE")
			Expect(deleteVia(ctx, viaMulti, version("v1"), true)).To(Succeed())
			Expect(head("v1")).To(BeNil())
			Expect(listed()).To(Equal([]string{"v2"}))
		},
		Entry("DeleteObject", false),
		Entry("DeleteObjects", true),
	)
	It("writes a delete marker over a locked current version, which it keeps", func(ctx SpecContext) {
		lockVersion(ctx, "v2", "COMPLIANCE")
		o, err := del(ctx, version(""), false)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.DeleteMarker).To(BeTrue())
		Expect(listed()).To(Equal([]string{"a delete marker", "v2", "v1"}))
		Expect(head("v2")).NotTo(BeNil())
	})
	It("removes a delete marker by its version, whose state holds no lock, the version below it current again", func(ctx SpecContext) {
		lockVersion(ctx, "v2", "COMPLIANCE")
		m, err := del(ctx, version(""), false)
		Expect(err).NotTo(HaveOccurred())
		o, err := del(ctx, version(m.VersionID), false)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.VersionID).To(Equal(m.VersionID))
		Expect(o.DeleteMarker).To(BeTrue())
		Expect(listed()).To(Equal([]string{"v2", "v1"}))
		Expect(currents()).To(Equal([]string{"v2"}))
	})

	// An unlink at an epoch below the OLH entry's, which a multisite radosgw
	// makes, takes a delete marker's list entry and leaves its instance entry
	// (docs/ceph-upstream-bugs.md, "cls_rgw's bucket_unlink_instance at an
	// older epoch leaves a delete marker's instance entry"). Read by its
	// version the marker is then no version, and that read is the removal's
	// Expect.
	Describe("with a delete marker whose list entry an older-epoch unlink took", func() {
		var marker string
		BeforeEach(func(ctx SpecContext) {
			m, err := del(ctx, version(""), false)
			Expect(err).NotTo(HaveOccurred())
			marker = m.VersionID
			body := []byte("data-v3")
			_, err = s.PutObject(ctx, rec, version("v3"), bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			Expect(s.UnlinkObjInstanceForTest(ctx, rec, version(marker), driver.OLHUnlink{Epoch: 3})).To(Succeed())
			settle(s)
			Expect(instanceEntry(marker)).To(BeTrue(), "the marker's instance entry stays")
			Expect(listed()).To(ConsistOf("v3", "v2", "v1"), "its list entry is gone")
			st, err := s.StatObject(ctx, rec, version(marker))
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeFalse())
			Expect(st.DeleteMarker).To(BeFalse(), "read by its version it is no version")
		})
		It("removes its instance entry by DeleteObject of its version, 204, as radosgw's unlink does", func(ctx SpecContext) {
			o, err := del(ctx, version(marker), false)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.VersionID).To(Equal(marker))
			Expect(o.DeleteMarker).To(BeTrue())
			Expect(instanceEntry(marker)).To(BeFalse(), "the orphan instance entry is removed")
			Expect(listed()).To(ConsistOf("v3", "v2", "v1"))
			Expect(currents()).To(Equal([]string{"v3"}))
		})
		It("removes its instance entry by a DeleteObjects key of its version", func(ctx SpecContext) {
			Expect(multi(ctx, false, version(marker))[0].Err).NotTo(HaveOccurred())
			Expect(instanceEntry(marker)).To(BeFalse(), "the orphan instance entry is removed")
			Expect(listed()).To(ConsistOf("v3", "v2", "v1"))
			Expect(currents()).To(Equal([]string{"v3"}))
		})
	})

	Describe("after a removal its expected state refused", func() {
		// window arms fn to run in a delete's window: between its check's read
		// and its unlink, or between the unlink and the removal.
		window := func(afterUnlink bool, fn func()) {
			if afterUnlink {
				atUnlink(1, fn)
				return
			}
			env.Objects = &statHook{ObjectStore: s, fn: fn}
		}

		DescribeTable("answers 403 forbidden by object lock for a retention written in the window, the version listed as before",
			func(ctx SpecContext, viaMulti, afterUnlink bool, instance string) {
				window(afterUnlink, func() { lockVersion(ctx, instance, "COMPLIANCE") })
				expectForbidden(viaMulti, deleteVia(ctx, viaMulti, version(instance), false))
				expectKept(ctx, instance, instance == "v2")
			},
			Entry("between the check and the unlink, a noncurrent version", false, false, "v1"),
			Entry("between the check and the unlink, the current version", false, false, "v2"),
			Entry("between the unlink and the removal, a noncurrent version", false, true, "v1"),
			Entry("between the unlink and the removal, the current version", false, true, "v2"),
			Entry("between the unlink and the removal, the current version, DeleteObjects", true, true, "v2"),
			Entry("between the check and the unlink, a noncurrent version, DeleteObjects", true, false, "v1"),
		)
		DescribeTable("removes the version on the retry after an ACL written in the window, answering once",
			func(ctx SpecContext, afterUnlink bool, instance string) {
				window(afterUnlink, func() { aclWrite(ctx, instance) })
				o, err := del(ctx, version(instance), false)
				Expect(err).NotTo(HaveOccurred())
				Expect(o.VersionID).To(Equal(instance), "the retry's removal answers")
				Expect(head(instance)).To(BeNil())
				Expect(versions(ctx)).NotTo(ContainElement("k@" + instance))
			},
			Entry("between the check and the unlink", false, "v1"),
			Entry("between the unlink and the removal, the current version", true, "v2"),
		)
		DescribeTable("gives up once a writer has changed the version on every try, the version still listed",
			func(ctx SpecContext, viaMulti bool, instance string) {
				for n := range 4 {
					atUnlink(n+1, func() { aclWrite(ctx, instance) })
				}
				c.ResetCounters()
				err := deleteVia(ctx, viaMulti, version(instance), false)
				if viaMulti {
					Expect(err).To(MatchError(op.ErrConcurrentModification), "a key's lost race is its error")
				} else {
					Expect(err).NotTo(HaveOccurred(), "radosgw's lost race, 204")
				}
				Expect(unlinks()).To(Equal(4), "the first try and its three re-checks")
				expectKept(ctx, instance, instance == "v2")
			},
			Entry("DeleteObject, a noncurrent version", false, "v1"),
			Entry("DeleteObjects, the current version", true, "v2"),
		)
	})

	Describe("when another request's replay applies the delete's removal first", func() {
		DescribeTable("keeps a version locked since the check, with its lock, answering 403 forbidden by object lock",
			func(ctx SpecContext, viaMulti bool, instance string, lock func(context.Context, meta.ObjKey), attr string) {
				atUnlink(1, func() {
					lock(ctx, version(instance))
					getFirst(ctx, "k")
				})
				expectForbidden(viaMulti, deleteVia(ctx, viaMulti, version(instance), false))
				expectKept(ctx, instance, instance == "v2")
				Expect(head(instance).Xattrs).To(HaveKey(attr), "the lock written after the check")
			},
			Entry("a legal hold on a noncurrent version", false, "v1", legalHold, meta.AttrObjectLegalHold),
			Entry("a legal hold on the current version", false, "v2", legalHold, meta.AttrObjectLegalHold),
			Entry("a COMPLIANCE retention on the current version, DeleteObjects", true, "v2", compliance, meta.AttrObjectRetention),
		)
		DescribeTable("removes a version whose lock the delete passed, whichever replay applies the removal",
			func(ctx SpecContext, viaMulti bool, instance, mode string, header, first bool) {
				if mode != "" {
					lockVersion(ctx, instance, mode)
				}
				if first {
					atUnlink(1, func() { getFirst(ctx, "k") })
				}
				Expect(deleteVia(ctx, viaMulti, version(instance), header)).To(Succeed())
				Expect(head(instance)).To(BeNil(), "the version's head")
				Expect(instanceEntry(instance)).To(BeFalse(), "its instance entry")
				Expect(listed()).NotTo(ContainElement(instance))
			},
			Entry("no lock on a noncurrent version, the GET's replay first", false, "v1", "", false, true),
			Entry("no lock on the current version, the GET's replay first", false, "v2", "", false, true),
			Entry("no lock on a noncurrent version, its own replay", false, "v1", "", false, false),
			Entry("a GOVERNANCE retention bypassed, the GET's replay first", false, "v1", "GOVERNANCE", true, true),
			Entry("a GOVERNANCE retention bypassed on the current version, the GET's replay first, DeleteObjects", true, "v2", "GOVERNANCE", true, true),
		)
		// The admin removals pass the store no expected state, as they check no
		// lock (docs/differences.md, "Admin removals ignore object lock").
		It("removes a locked version for a delete with no expected state, the GET's replay first", func(ctx SpecContext) {
			lockVersion(ctx, "v1", "COMPLIANCE")
			atUnlink(1, func() { getFirst(ctx, "k") })
			Expect(s.DeleteObject(ctx, rec, version("v1"), op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v1"}))
			settle(s)
			Expect(head("v1")).To(BeNil(), "the version's head")
			Expect(instanceEntry("v1")).To(BeFalse(), "its instance entry")
			Expect(listed()).To(Equal([]string{"v2"}))
		})
		// The delete's check after the GET's replay kept the version removes
		// it, but another writer changes its instance entry before each of the
		// removal's compared prepares. At their bound the removal is deferred.
		// No removal is left in the log for a later replay, so the delete
		// answers SlowDown, and its retry removes the version.
		It("answers SlowDown for a delete whose removal after another replay kept the version another writer keeps refusing", func(ctx SpecContext) {
			lockVersion(ctx, "v1", "COMPLIANCE")
			var changers []*driver.IndexOp
			atUnlink(1, func() {
				getFirst(ctx, "k")
				ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
					compared := false
					for _, st := range w.Steps() {
						if _, ok := st.(*radosclient.OmapCmpStep); ok {
							compared = true
						}
					}
					if compared && callsMethod(w.Steps(), "bucket_prepare_op") {
						x := s.NewIndexOpForTest(rec, version("v1"), fmt.Sprintf("changer-%d", len(changers)))
						changers = append(changers, x)
						Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
					}
					return hooks.around(w, send)
				})
			})
			_, err := s.DeleteObject(ctx, rec, version("v1"), op.DeleteParams{})
			ac.set(hooks.around)
			Expect(err).To(MatchError(op.ErrSlowDown))
			Expect(op.AsError(err).Status).To(Equal(http.StatusServiceUnavailable))
			Expect(changers).To(HaveLen(driver.OLHAttempts), "one refused prepare a round, up to the bound")
			for _, x := range changers {
				x.Cancel()
			}
			settle(s)
			Expect(head("v1")).NotTo(BeNil(), "the version's head, not removed")
			Expect(listed()).To(Equal([]string{"v2"}), "unlisted")
			Expect(s.DeleteObject(ctx, rec, version("v1"), op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{VersionID: "v1"}), "the client's retry")
			settle(s)
			Expect(head("v1")).To(BeNil(), "removed by the retry")
			Expect(instanceEntry("v1")).To(BeFalse())
			Expect(listed()).To(Equal([]string{"v2"}))
		})
		// The delete's own replay, the GET's replay having kept v1 for its
		// lock, meets v2's removal, which another writer refuses for 20 rounds
		// of a second each; the delete's check then removes v1, which another
		// writer refuses on every round. The check shares the deadline the
		// replay's first lost round started, 32 s on, so it is deferred 14
		// rounds in, after 33 backoffs in all, and the delete answers
		// SlowDown. With a deadline of its own the check would back off for
		// 32 s more.
		It("answers SlowDown once the backoff deadline its replay started passes in its check", func(ctx SpecContext) {
			body := []byte("data-v3")
			_, err := s.PutObject(ctx, rec, version("v3"), bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			lockVersion(ctx, "v1", "COMPLIANCE")
			var sleeps atomic.Int32
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
				sleeps.Add(1)
				clock.Add(int64(time.Second))
				return nil
			})
			refused := map[string]int{}
			var changers []*driver.IndexOp
			atUnlink(1, func() {
				getFirst(ctx, "k")
				Expect(s.DeleteObject(ctx, rec, version("v2"), op.DeleteParams{SkipOLHUpdate: true})).Error().To(Succeed(), "v2's removal logged, its replay left")
				ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if x, ok := removalPrepareKey(w); ok && (x == "v1" || x == "v2" && refused["v2"] < 20) {
						refused[x]++
						ch := s.NewIndexOpForTest(rec, version(x), fmt.Sprintf("changer-%d", len(changers)))
						changers = append(changers, ch)
						Expect(ch.Prepare(ctx, rgwcls.OpAdd)).To(Succeed(), "another writer's prepare, which changes %s's instance entry", x)
					}
					return hooks.around(w, send)
				})
			})
			_, err = s.DeleteObject(ctx, rec, version("v1"), op.DeleteParams{})
			ac.set(hooks.around)
			Expect(err).To(MatchError(op.ErrSlowDown))
			Expect(refused).To(Equal(map[string]int{"v2": 20, "v1": 14}), "the check's last refused round, past the deadline, defers it")
			Expect(sleeps.Load()).To(BeEquivalentTo(33), "a backoff after every lost round but the deferred one")
			for _, x := range changers {
				x.Cancel()
			}
			settle(s)
			Expect(head("v2")).To(BeNil(), "v2, removed on its 21st round")
			Expect(head("v1")).NotTo(BeNil(), "v1, its removal deferred")
			Expect(listed()).To(Equal([]string{"v3"}), "v1 unlisted")
		})
		// A GOVERNANCE retention is one a delete with the bypass passes, so a
		// replay cannot tell a removal that bypassed it from one that raced it,
		// and removes the version as radosgw's does (docs/differences.md, "A
		// replay keeps another writer's version whose object lock holds").
		It("removes a version a GOVERNANCE retention locked since the check, the GET's replay first", func(ctx SpecContext) {
			atUnlink(1, func() {
				lockVersion(ctx, "v1", "GOVERNANCE")
				getFirst(ctx, "k")
			})
			_, err := del(ctx, version("v1"), false)
			Expect(err).NotTo(HaveOccurred())
			Expect(head("v1")).To(BeNil(), "the version's head")
			Expect(listed()).To(Equal([]string{"v2"}))
		})
		It("keeps, listed again, a key's only version held since the check, the GET's replay first clearing its OLH", func(ctx SpecContext) {
			only := meta.ObjKey{Name: "only", Instance: "o1"}
			body := []byte("data-o1")
			_, err := s.PutObject(ctx, rec, only, bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			atUnlink(1, func() {
				legalHold(ctx, only)
				getFirst(ctx, "only")
				_, ok := c.OLHEntry(rookIndexPool, "", indexShardOID(rec, "only"), "only")
				Expect(ok).To(BeFalse(), "the GET's replay cleared the key's OLH")
			})
			_, err = del(ctx, only, false)
			expectForbidden(false, err)
			Expect(c.Object(testDataPool, "", rec.Info.Bucket.Marker+"_"+only.OID())).NotTo(BeNil(), "the version's head")
			Expect(listedKey("only")).To(Equal([]string{"o1"}), "listed again")
		})
		// An admin removal unlinked the version, another replay kept it for its
		// hold, and a writer linked it again before the removal's check. The
		// check cannot tell that link from a relist's, so the delete answers
		// what a removal its lock kept answers: ConcurrentModification, the
		// version left as the link listed it.
		It("answers ConcurrentModification, leaving a version linked again since another replay kept it, for a delete with no expected state", func(ctx SpecContext) {
			legalHold(ctx, version("v1"))
			atUnlink(1, func() {
				getFirst(ctx, "k")
				Expect(s.SetOLHForTest(ctx, rec, version("v1"), driver.OLHLink{})).To(Succeed(), "a writer links the version again")
			})
			_, err := s.DeleteObject(ctx, rec, version("v1"), op.DeleteParams{})
			Expect(err).To(MatchError(op.ErrConcurrentModification))
			Expect(err).To(MatchError(driver.ErrKeptStored), "the check's answer for a removal a replay kept")
			settle(s)
			Expect(head("v1")).NotTo(BeNil(), "the version's head")
			Expect(instanceEntry("v1")).To(BeTrue(), "its instance entry")
			Expect(listed()).To(ContainElement("v1"), "listed by the later link")
		})
	})

	// The request's context ends once the delete's unlink has landed, as
	// net/http ends it when the client goes; the delete's replay and its
	// check after it still run.
	Describe("when the delete's client goes after its unlink", func() {
		It("removes a GOVERNANCE version the delete bypassed, a GET's replay after", func(ctx SpecContext) {
			lockVersion(ctx, "v1", "GOVERNANCE")
			dctx, cancel := context.WithCancel(ctx)
			atUnlink(1, cancel)
			_, err := run(dctx, version("v1"), true)
			Expect(err).To(Or(Not(HaveOccurred()), MatchError(context.Canceled)), "the client is gone, so either answer reaches no one")
			settle(s)
			getFirst(ctx, "k")
			settle(s)
			Expect(head("v1")).To(BeNil(), "the version's head")
			Expect(instanceEntry("v1")).To(BeFalse(), "its instance entry")
			Expect(listed()).To(Equal([]string{"v2"}))
		})
		It("keeps, listed, a version held since the check, a GET's replay after", func(ctx SpecContext) {
			dctx, cancel := context.WithCancel(ctx)
			atUnlink(1, func() {
				legalHold(ctx, version("v1"))
				cancel()
			})
			_, err := run(dctx, version("v1"), false)
			Expect(err).To(HaveOccurred())
			settle(s)
			getFirst(ctx, "k")
			settle(s)
			expectKept(ctx, "v1", false)
			Expect(head("v1").Xattrs).To(HaveKey(meta.AttrObjectLegalHold))
		})
	})

	// An attr write after the check, which is no lock, and every pass of the
	// delete's replay losing its head op to another writer's apply: the
	// delete's removal stays in the log, for the next replay.
	It("leaves to the next replay a removal its own replay could not apply", func(ctx SpecContext) {
		appliesLog := func(w *radosclient.WriteOp) bool {
			cmp, set := false, false
			for _, st := range w.Steps() {
				switch x := st.(type) {
				case *radosclient.CmpXattrStep:
					cmp = cmp || x.Name == meta.AttrOLHVer
				case *radosclient.SetXattrStep:
					set = set || (x.Name == meta.AttrOLHVer && len(x.Value) > 0)
				}
			}
			return cmp && set
		}
		var canceled atomic.Int32
		var armed atomic.Bool
		ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
			if armed.Load() && appliesLog(w) && canceled.Load() < 11 {
				canceled.Add(1)
				return 0, fmt.Errorf("another writer's apply came first: %w", radosclient.ErrCanceled)
			}
			return hooks.around(w, send)
		})
		atUnlink(1, func() {
			aclWrite(ctx, "v2")
			armed.Store(true)
		})
		_, err := run(ctx, version("v2"), false)
		armed.Store(false)
		Expect(err).NotTo(HaveOccurred(), "the unlink landed and its removal is left to the next replay")
		Expect(canceled.Load()).To(BeEquivalentTo(11), "every pass of the delete's replay lost its head op")
		settle(s)
		st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		Expect(st.Key.Instance).To(Equal("v1"), "the key resolves to the version the unlink promoted")
		Expect(head("v2")).To(BeNil(), "the GET's replay removed the version, which no lock holds")
		Expect(listed()).To(Equal([]string{"v1"}))
	})

	// The bucket's versioning suspended, which a bucket.instance metadata put
	// and radosgw's PutBucketVersioning race reach on a lock bucket; k holds
	// v1 and v2 and no null version.
	Describe("on a suspended bucket", func() {
		BeforeEach(func(ctx SpecContext) {
			rec.Info.Flags |= meta.BucketVersionsSuspended
			Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
			var err error
			rec, err = s.GetBucket(ctx, "", "locked")
			Expect(err).NotTo(HaveOccurred())
		})
		// lockedNullWrite is a null write landing in a delete's window, given
		// a COMPLIANCE retention once it has landed.
		lockedNullWrite := func(ctx context.Context) {
			body := []byte("null-data")
			_, err := s.PutObject(ctx, rec, version(""), bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			lockVersion(ctx, meta.NullInstance, "COMPLIANCE")
		}

		It("writes the null delete marker for a delete naming no version where no null version exists", func(ctx SpecContext) {
			o, err := del(ctx, version(""), false)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.DeleteMarker).To(BeTrue())
			Expect(o.VersionID).To(Equal(meta.NullInstance))
			Expect(listed()).To(ConsistOf("a delete marker", "v2", "v1"))
		})
		It("writes the null delete marker over the null delete marker, for a delete naming no version", func(ctx SpecContext) {
			_, err := del(ctx, version(""), false)
			Expect(err).NotTo(HaveOccurred())
			o, err := del(ctx, version(""), false)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.DeleteMarker).To(BeTrue(), "the second marker was written")
			Expect(listed()).To(ConsistOf("a delete marker", "v2", "v1"))
		})
		DescribeTable("keeps a null version locked between the check's read, which found none, and the removal",
			func(ctx SpecContext, key meta.ObjKey) {
				env.Objects = &statHook{ObjectStore: s, fn: func() { lockedNullWrite(ctx) }}
				_, err := del(ctx, key, false)
				expectForbidden(false, err)
				st, err := s.StatObject(ctx, rec, version(meta.NullInstance))
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeTrue(), "the COMPLIANCE null version is kept")
				Expect(st.Attrs).To(HaveKey(meta.AttrObjectRetention))
			},
			Entry("a delete naming no version, whose null delete marker would replace it", version("")),
			Entry("a delete naming versionId=null", version(meta.NullInstance)),
		)

		// fresh has no OLH head, so a null write on it lands as a plain
		// object, which nullMarkerExpect's read finds without olh.ver.
		fresh := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "fresh", Instance: instance} }
		lockedPlainNullWrite := func(ctx context.Context) {
			body := []byte("null-data")
			_, err := s.PutObject(ctx, rec, fresh(""), bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			lockKey(ctx, fresh(meta.NullInstance), "COMPLIANCE")
		}
		DescribeTable("keeps a plain null object locked between the check's read, which found no head, and the removal",
			func(ctx SpecContext, key meta.ObjKey) {
				env.Objects = &statHook{ObjectStore: s, fn: func() { lockedPlainNullWrite(ctx) }}
				_, err := del(ctx, key, false)
				expectForbidden(false, err)
				st, err := s.StatObject(ctx, rec, fresh(meta.NullInstance))
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeTrue(), "the COMPLIANCE null object is kept")
				Expect(st.Attrs).To(HaveKey(meta.AttrObjectRetention))
			},
			Entry("a delete naming no version, whose null delete marker would replace it", fresh("")),
			Entry("a delete naming versionId=null", fresh(meta.NullInstance)),
		)
		// The null version's data is the OLH head's: a null delete marker's
		// link logs its removal, and so does the unlink of versionId=null.
		DescribeTable("keeps a null version held since the check, with its hold, the GET's replay first",
			func(ctx SpecContext, key meta.ObjKey, method string) {
				body := []byte("null-data")
				_, err := s.PutObject(ctx, rec, version(""), bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				hooks.add(&writeHook{match: func(w *radosclient.WriteOp) bool { return callsMethod(w.Steps(), method) }, n: 1, fn: func() {
					legalHold(ctx, version(meta.NullInstance))
					getFirst(ctx, "k")
				}})
				_, err = del(ctx, key, false)
				expectForbidden(false, err)
				st, err := s.StatObject(ctx, rec, version(meta.NullInstance))
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeTrue(), "the null version is kept")
				Expect(st.Attrs).To(HaveKey(meta.AttrObjectLegalHold))
				Expect(listed()).To(ContainElement(""), "listed again")
			},
			Entry("a delete naming no version, whose null delete marker would replace it", version(""), "bucket_link_olh"),
			Entry("a delete naming versionId=null", version(meta.NullInstance), "bucket_unlink_instance"),
		)
		// The GET's replay trims where it would clear the OLH, whose head
		// object holds the null data it keeps.
		It("keeps a key's only version, a null version held since the check, with its hold, the GET's replay first", func(ctx SpecContext) {
			body := []byte("null-data")
			_, err := s.PutObject(ctx, rec, fresh(""), bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			atUnlink(1, func() {
				legalHold(ctx, fresh(meta.NullInstance))
				getFirst(ctx, "fresh")
			})
			_, err = del(ctx, fresh(meta.NullInstance), false)
			expectForbidden(false, err)
			st, err := s.StatObject(ctx, rec, fresh(meta.NullInstance))
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue(), "the null version is kept")
			Expect(st.Attrs).To(HaveKey(meta.AttrObjectLegalHold))
			Expect(listedKey("fresh")).To(Equal([]string{""}), "listed again")
		})
		It("removes a key's only version, a locked null version, for a delete with no expected state, the GET's replay first, and clears its OLH", func(ctx SpecContext) {
			lockedPlainNullWrite(ctx)
			atUnlink(1, func() { getFirst(ctx, "fresh") })
			Expect(s.DeleteObject(ctx, rec, fresh(meta.NullInstance), op.DeleteParams{})).Error().NotTo(HaveOccurred())
			settle(s)
			Expect(c.Object(testDataPool, "", rec.Info.Bucket.Marker+"_"+fresh("").OID())).To(BeNil(), "the head, its data and its OLH")
			_, ok := c.OLHEntry(rookIndexPool, "", indexShardOID(rec, "fresh"), "fresh")
			Expect(ok).To(BeFalse(), "no OLH entry")
			Expect(listedKey("fresh")).To(BeEmpty())
		})
		It("writes the null delete marker for a key that never existed", func(ctx SpecContext) {
			o, err := del(ctx, fresh(""), false)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.DeleteMarker).To(BeTrue())
			Expect(listedKey("fresh")).To(ConsistOf("a delete marker"))
		})
		DescribeTable("writes the marker of every one of concurrent deletes naming no version, none losing its race",
			func(ctx SpecContext, key meta.ObjKey) {
				const n = 8
				var wg sync.WaitGroup
				outs := make([]*op.DeleteObject, n)
				errs := make([]error, n)
				for i := range n {
					wg.Go(func() {
						defer GinkgoRecover()
						outs[i], errs[i] = run(ctx, key, false)
					})
				}
				wg.Wait()
				settle(s)
				for i := range n {
					Expect(errs[i]).NotTo(HaveOccurred())
					Expect(outs[i].DeleteMarker).To(BeTrue(), "delete %d wrote its marker", i)
				}
			},
			Entry("on a key that never existed", fresh("")),
			Entry("on a key with versions and no null version", version("")),
		)
		It("answers versionId=null 204 where no null version exists, removing nothing", func(ctx SpecContext) {
			o, err := del(ctx, version(meta.NullInstance), false)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.VersionID).To(BeEmpty())
			Expect(listed()).To(ConsistOf("v2", "v1"))
		})
	})
})

// The state a refused null delete leaves: on a suspended bucket, a null
// delete whose removal of the null data an attr write refused after the
// marker's link, its relist ended, leaves its null delete marker current over
// that data, which has tails, over v1 when older. The bucket's versioning,
// then object lock, are enabled since, as PutObjectLockConfiguration sets the
// flag on a versioning-enabled bucket (internal/op/bucketobjectlock.go:155-159).
// A delete naming null reads the version as its removal resolves it, the
// marker first, which holds no lock: it takes the marker and leaves the data,
// whose record the index marks as existing, and whose lock then holds.
// radosgw never reaches the state, its marker's replay removing the data.
var _ = Describe("a delete naming null over the null data a refused null delete kept below its marker", func() {
	const chunk = 4096
	var (
		c     *fakerados.Cluster
		ac    *aroundCluster
		hooks *writeHooks
		s     *driver.Store
		env   *op.Env
		rec   *op.BucketRecord
		alice op.Identity
		clock atomic.Int64
		shard string
		// body is the null data, with tails; retainUntil, an hour after the
		// specs' start, is its COMPLIANCE retention's date; null names it.
		body        string
		retainUntil time.Time
		null        meta.ObjKey
	)
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	version := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }

	// setFlags stores the bucket's flags with set added and clear taken away,
	// as a bucket metadata write does, and reads its record again.
	setFlags := func(ctx context.Context, set, clear uint32) {
		GinkgoHelper()
		rec.Info.Flags = rec.Info.Flags&^clear | set
		Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
		var err error
		rec, err = s.GetBucket(ctx, "", "locked")
		Expect(err).NotTo(HaveOccurred())
	}
	// open opens the store at r over a fresh cluster, with chunks small enough
	// that the null data has tails and the bucket pass specs' lifecycle day,
	// and creates the bucket, its versioning never enabled.
	open := func(ctx context.Context, r denc.Release) {
		GinkgoHelper()
		start := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
		clock.Store(start.UnixNano())
		body, retainUntil, null = strings.Repeat("n", 3*chunk), start.Add(time.Hour), version(meta.NullInstance)
		c = newPutCluster()
		c.SetClock(now)
		hooks = &writeHooks{}
		ac = &aroundCluster{Cluster: c}
		ac.set(hooks.around)
		var err error
		s, err = driver.Open(ctx, ac, conf(map[string]string{
			"rgw_cache_enabled": "false", "rgw_max_chunk_size": "4096", "rgw_obj_stripe_size": "4096",
			"rgw_lc_debug_interval": "10", "rgw_lc_max_objs": "1",
		}), driver.Options{Release: &r})
		Expect(err).NotTo(HaveOccurred())
		driver.SetClock(s, now)
		s.SetReshardWaitForTest(0)
		driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
		DeferCleanup(s.Close)
		DeferCleanup(func() {
			ac.set(nil)
			settle(s)
		})
		env = s.Env()
		env.Authz = op.OwnerOnly{}
		env.Now = now
		u := meta.NewUserInfo()
		u.UserID, u.DisplayName = meta.UserID{ID: "alice"}, "Alice"
		alice = op.Identity{User: &u, Owner: initiator, OpMask: op.OpTypeAll}
		rec, err = s.CreateBucket(ctx, op.CreateBucketParams{
			Name: "locked", Owner: initiator, Zonegroup: "zg-ceph-objectstore",
			Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs:     attrsWithACL(initiator), Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		shard = indexShardOID(rec, "k")
	}
	put := func(ctx context.Context, key meta.ObjKey, data string) {
		GinkgoHelper()
		_, err := s.PutObject(ctx, rec, key, strings.NewReader(data), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(data))})
		Expect(err).NotTo(HaveOccurred(), "the put of %v", key)
		settle(s)
	}

	headOf := func(key meta.ObjKey) *fakerados.Object {
		return c.Object(testDataPool, "", rec.Info.Bucket.Marker+"_"+key.OID())
	}
	olhHead := func() *fakerados.Object { return headOf(version("")) }
	nullStored := func() bool { return olhHead() != nil && len(olhHead().Data) > 0 }
	nullRecord := func() bool {
		_, ok := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
		return ok
	}
	// recordMarked reports whether the index holds the null data's record
	// marked as existing: what StatForRemoval reads before it judges the
	// data's lock, and what the replay's clear reads again before it keeps
	// the head.
	recordMarked := func() bool {
		en, ok := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
		return ok && en.Exists
	}
	// headHoldsNull reports whether the OLH head holds the null version's
	// data as the replay's clear reads it, by its bytes or its manifest
	// (heldNull): a multipart null version's head holds the manifest alone.
	headHoldsNull := func() bool {
		h := olhHead()
		if h == nil {
			return false
		}
		_, manifest := h.Xattrs[meta.AttrManifest]
		return len(h.Data) > 0 || manifest
	}
	// nullMarker reports whether k holds the null delete marker's instance or
	// list entry.
	nullMarker := func() bool {
		if _, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, true)); ok {
			return true
		}
		for _, en := range c.ListEntries(rookIndexPool, "", shard, "k") {
			if en.Key.Instance == "" && en.Flags&rgwcls.FlagDeleteMarker != 0 {
				return true
			}
		}
		return false
	}
	held := func() bool {
		_, hold := olhHead().Xattrs[meta.AttrObjectLegalHold]
		_, retention := olhHead().Xattrs[meta.AttrObjectRetention]
		return hold || retention
	}
	versions := func(ctx context.Context) []string {
		GinkgoHelper()
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 100, ListVersions: true})
		Expect(err).NotTo(HaveOccurred())
		return versionIDs(res.Entries)
	}
	tails := func(ctx context.Context) []string {
		var out []string
		for _, oid := range poolObjects(ctx, c, testDataPool, "") {
			if strings.Contains(oid, "__shadow_") {
				out = append(out, oid)
			}
		}
		return out
	}
	queued := func() map[string]bool {
		out := map[string]bool{}
		for i := range 32 {
			for _, e := range c.GCEntries(gcPoolName, gcNS, fmt.Sprintf("gc.%d", i)) {
				for _, o := range e.Chain {
					out[o.Key.Name] = true
				}
			}
		}
		return out
	}
	// check checks, after step, that the index header's count and BucketStats
	// are the versions stored, the null data's record is in the index exactly
	// while its head holds the data, and each tail is the stored null data's
	// or, once that is gone, queued for the garbage collector.
	check := func(ctx context.Context, step string) {
		GinkgoHelper()
		settle(s)
		want := 0
		if nullStored() {
			want++
		}
		for _, v := range []string{"v1", "v2"} {
			if headOf(version(v)) != nil {
				want++
			}
		}
		Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(want), "%s: the index header's count of the versions stored", step)
		stats, err := s.BucketStats(ctx, rec)
		Expect(err).NotTo(HaveOccurred())
		Expect(stats.NumObjects).To(BeEquivalentTo(want), "%s: BucketStats", step)
		Expect(nullRecord()).To(Equal(nullStored()), "%s: the null data's record is in the index exactly while its head holds the data", step)
		q := queued()
		var unnamed []string
		for _, t := range tails(ctx) {
			if nullStored() == q[t] {
				unnamed = append(unnamed, t)
			}
		}
		Expect(unnamed).To(BeEmpty(), "%s: tails neither the stored null data's nor, once it is gone, queued for the garbage collector", step)
	}

	// refusedNull leaves the precondition on the bucket, versioning enabled
	// for v1 when older, then suspended: null data with tails, and a null
	// delete whose removal of it an attr write refused after the marker's
	// link, its relist ended before it linked, as its gateway stopping after
	// the refused replay's trim leaves it: here its backstop passes at once.
	refusedNull := func(ctx context.Context, older bool) {
		GinkgoHelper()
		setFlags(ctx, meta.BucketVersioned, 0)
		if older {
			put(ctx, version("v1"), "data-v1")
		}
		setFlags(ctx, meta.BucketVersionsSuspended, 0)
		put(ctx, version(""), body)
		Expect(tails(ctx)).To(HaveLen(2), "the null data's tails")
		expect, err := s.ReadOLHHeadForTest(ctx, rec, version(""))
		Expect(err).NotTo(HaveOccurred())
		hooks.add(&writeHook{match: func(w *radosclient.WriteOp) bool { return callsMethod(w.Steps(), "bucket_link_olh") }, n: 1, fn: func() {
			h, herr := s.ReadOLHHeadForTest(ctx, rec, version(""))
			Expect(herr).NotTo(HaveOccurred())
			carol := encode(acl.DefaultPolicy(meta.UserOwner(meta.UserID{ID: "carol"}), "Carol"))
			Expect(s.SetObjectAttrs(ctx, h, map[string][]byte{meta.AttrACL: carol}, nil)).To(Succeed())
			settle(s)
		}})
		driver.SetRelistBackstopForTest(s, time.Nanosecond)
		_, err = s.DeleteObject(ctx, rec, version(""), op.DeleteParams{Expect: expect})
		Expect(err).To(MatchError(op.ErrConcurrentModification), "the refused null delete")
		driver.SetRelistBackstopForTest(s, 0)
		settle(s)
		Expect(nullMarker()).To(BeTrue(), "the refused delete's marker stays")
		Expect(nullStored()).To(BeTrue(), "the refusal kept the null data in the OLH head")
	}
	// enable enables the bucket's versioning, then object lock when
	// objectLock is set.
	enable := func(ctx context.Context, objectLock bool) {
		GinkgoHelper()
		setFlags(ctx, 0, meta.BucketVersionsSuspended)
		if objectLock {
			setFlags(ctx, meta.BucketObjLockEnabled, 0)
		}
	}
	// setNull writes attrs to the null version through a write naming null,
	// which reads the OLH head's data, as PutObjectLegalHold and
	// PutObjectRetention naming versionId=null do while the marker is
	// current.
	setNull := func(ctx context.Context, attrs map[string][]byte) {
		GinkgoHelper()
		st, err := s.StatObject(ctx, rec, null)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue(), "the null data, which a read naming null returns")
		Expect(s.SetObjectAttrs(ctx, st, attrs, nil)).To(Succeed())
		settle(s)
	}
	// lock puts lock on the null data: a legal hold, or a COMPLIANCE
	// retention to retainUntil.
	lock := func(ctx context.Context, lock string) {
		GinkgoHelper()
		switch lock {
		case "legal hold":
			setNull(ctx, map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})})
		case "COMPLIANCE":
			setNull(ctx, map[string][]byte{meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "COMPLIANCE", RetainUntil: retainUntil})})
		}
	}
	// unlock ends lock: the legal hold turned off, or the clock past the
	// retention's retain-until date.
	unlock := func(ctx context.Context, lock string) {
		GinkgoHelper()
		switch lock {
		case "legal hold":
			setNull(ctx, map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "OFF"})})
		case "COMPLIANCE":
			clock.Store(retainUntil.Add(time.Second).UnixNano())
		}
	}

	// answer is a delete's answer: whether it names a delete marker, the
	// version it names, and its error.
	type answer struct {
		marker  bool
		version string
		err     error
	}
	// deleteKey deletes key through DeleteObject, or a DeleteObjects key when
	// viaMulti is set, its completions settled.
	deleteKey := func(ctx context.Context, viaMulti bool, key meta.ObjKey) answer {
		GinkgoHelper()
		defer settle(s)
		if !viaMulti {
			r := &op.Request{Method: http.MethodDelete, Bucket: "locked", Object: key, Identity: alice, Env: env, Header: http.Header{}, Query: url.Values{}}
			o := &op.DeleteObject{}
			err := op.Run(ctx, o, r)
			return answer{marker: o.DeleteMarker, version: o.VersionID, err: err}
		}
		var results []op.DeleteResult
		o := &op.DeleteObjects{
			Parse:  func([]byte) ([]op.DeleteObjectsEntry, error) { return []op.DeleteObjectsEntry{{Key: key}}, nil },
			Status: func(err error) { Fail("the request was refused: " + err.Error()) },
			Begin:  func() error { return nil },
			Result: func(res op.DeleteResult) { results = append(results, res) },
		}
		r := &op.Request{
			Method: http.MethodPost, Bucket: "locked", Identity: alice, Env: env,
			Header: http.Header{"Content-Length": {"1"}}, Query: url.Values{}, Body: strings.NewReader("x"), ContentLength: 1,
		}
		Expect(op.Run(ctx, o, r)).To(Succeed())
		Expect(results).To(HaveLen(1))
		return answer{marker: results[0].DeleteMarker, version: results[0].MarkerVersionID, err: results[0].Err}
	}
	expectForbidden := func(viaMulti bool, a answer) {
		GinkgoHelper()
		Expect(a.err).To(MatchError(op.ErrAccessDenied))
		if !viaMulti {
			Expect(op.AsError(a.err).Message).To(Equal("forbidden by object lock"))
		}
	}
	// takesMarker checks a delete's answer for the null delete marker it
	// took, and the null data whole below it.
	takesMarker := func(ctx context.Context, a answer, step string) {
		GinkgoHelper()
		Expect(a.err).NotTo(HaveOccurred(), step)
		Expect([]any{a.marker, a.version}).To(Equal([]any{true, meta.NullInstance}), "%s: the delete marker it took", step)
		Expect(nullMarker()).To(BeFalse(), "%s: the marker taken", step)
		Expect(nullStored()).To(BeTrue(), "%s: the null data whole", step)
		check(ctx, step)
	}
	// takesData checks a delete's answer for the null data it took.
	takesData := func(ctx context.Context, viaMulti bool, a answer, older bool, step string) {
		GinkgoHelper()
		Expect(a.err).NotTo(HaveOccurred(), step)
		Expect(a.marker).To(BeFalse(), "%s: no delete marker", step)
		if !viaMulti {
			Expect(a.version).To(Equal(meta.NullInstance), step)
		}
		Expect(nullStored()).To(BeFalse(), "%s: the null data taken", step)
		check(ctx, step)
		q := queued()
		for _, t := range tails(ctx) {
			Expect(q).To(HaveKey(t), "%s: tail %s, queued for the garbage collector", step, t)
		}
		want := []string{}
		if older {
			want = []string{"k@v1"}
		}
		Expect(versions(ctx)).To(Equal(want), "%s: ListObjectVersions", step)
	}

	locks := func(entry func(name, lock string) TableEntry) []TableEntry {
		var out []TableEntry
		for _, l := range []string{"legal hold", "COMPLIANCE", ""} {
			name := "no lock"
			if l != "" {
				name = "a " + l
			}
			out = append(out, entry(name, l))
		}
		return out
	}
	shapes := func(entry func(name string, r denc.Release, older bool) []TableEntry) []TableEntry {
		var out []TableEntry
		for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
			for _, older := range []bool{false, true} {
				name := "the key's only version"
				if older {
					name = "over an older version"
				}
				out = append(out, entry(fmt.Sprintf("%s, on %s", name, r), r, older)...)
			}
		}
		return out
	}

	DescribeTable("takes the marker, which holds no lock, then the data once its lock allows",
		func(ctx SpecContext, r denc.Release, older, viaMulti bool, l string) {
			open(ctx, r)
			refusedNull(ctx, older)
			enable(ctx, true)
			lock(ctx, l)
			check(ctx, "after the refused null delete")

			takesMarker(ctx, deleteKey(ctx, viaMulti, null), "the first delete naming null")
			Expect(held()).To(Equal(l != ""), "the null data's lock")
			if l != "" {
				expectForbidden(viaMulti, deleteKey(ctx, viaMulti, null))
				Expect(nullStored()).To(BeTrue(), "the null data, kept under its lock")
				check(ctx, "after the delete its lock refused")
				unlock(ctx, l)
			}
			takesData(ctx, viaMulti, deleteKey(ctx, viaMulti, null), older, "the delete that takes the data")
		},
		shapes(func(shape string, r denc.Release, older bool) []TableEntry {
			var out []TableEntry
			for _, viaMulti := range []bool{false, true} {
				via := "DeleteObject"
				if viaMulti {
					via = "DeleteObjects"
				}
				out = append(out, locks(func(name, l string) TableEntry {
					return Entry(fmt.Sprintf("%s, %s, %s", shape, via, name), r, older, viaMulti, l)
				})...)
			}
			return out
		}),
	)

	// Another delete naming null takes the marker between the delete's check,
	// which read the marker over held data, and its removal, which then finds
	// the data: the removal held to the marker is refused, and the delete
	// checks the data's lock.
	DescribeTable("checks the data's lock when another delete takes the marker between the check and the removal",
		func(ctx SpecContext, r denc.Release, older bool) {
			open(ctx, r)
			refusedNull(ctx, older)
			enable(ctx, true)
			lock(ctx, "legal hold")
			env.Objects = &statHook{ObjectStore: s, fn: func() {
				res, err := s.DeleteObject(ctx, rec, null, op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.DeleteMarker).To(BeTrue(), "the other delete takes the marker")
				settle(s)
			}}
			expectForbidden(false, deleteKey(ctx, false, null))
			Expect(nullMarker()).To(BeFalse(), "the marker, taken by the other delete")
			Expect(nullStored()).To(BeTrue(), "the null data, kept")
			Expect(held()).To(BeTrue(), "its legal hold")
			check(ctx, "after the delete")
		},
		shapes(func(shape string, r denc.Release, older bool) []TableEntry {
			return []TableEntry{Entry(shape, r, older)}
		}),
	)

	// A legal hold lands on the data between the delete's check, which read
	// the marker, and its removal of the marker: the data's record is marked
	// existing, so the replay's clear keeps the head, and the hold holds the
	// data against the next delete.
	DescribeTable("leaves the data, and its lock, when a hold lands between the check and the removal of the marker",
		func(ctx SpecContext, r denc.Release, older bool) {
			open(ctx, r)
			refusedNull(ctx, older)
			enable(ctx, true)
			env.Objects = &statHook{ObjectStore: s, fn: func() { lock(ctx, "legal hold") }}
			takesMarker(ctx, deleteKey(ctx, false, null), "the delete naming null")
			Expect(held()).To(BeTrue(), "the hold that landed in the window")
			env.Objects = s
			expectForbidden(false, deleteKey(ctx, false, null))
			Expect(nullStored() && held()).To(BeTrue(), "the null data, kept under its hold")
			check(ctx, "after the delete the hold refused")
		},
		shapes(func(shape string, r denc.Release, older bool) []TableEntry {
			return []TableEntry{Entry(shape, r, older)}
		}),
	)

	// A null write lands between the delete's check, which read the marker,
	// and its removal: its link takes the marker's entries, a legal hold is
	// written to the new data, and the removal, held to the marker, finds the
	// data, is refused, and the delete checks the new data's lock.
	DescribeTable("checks the lock of null data written between the check and the removal",
		func(ctx SpecContext, r denc.Release, older bool) {
			open(ctx, r)
			refusedNull(ctx, older)
			enable(ctx, true)
			suspended := *rec
			suspended.Info.Flags |= meta.BucketVersionsSuspended
			env.Objects = &statHook{ObjectStore: s, fn: func() {
				_, err := s.PutObject(ctx, &suspended, version(""), strings.NewReader("newer"), op.PutParams{Attrs: attrsWithACL(initiator), Size: 5})
				Expect(err).NotTo(HaveOccurred(), "the null write in the window")
				settle(s)
				lock(ctx, "legal hold")
			}}
			expectForbidden(false, deleteKey(ctx, false, null))
			Expect(nullMarker()).To(BeFalse(), "the marker, taken by the null write's link")
			Expect(olhHead()).NotTo(BeNil())
			Expect(olhHead().Data).To(Equal([]byte("newer")), "the null write's data, kept")
			Expect(held()).To(BeTrue(), "its legal hold")
		},
		shapes(func(shape string, r denc.Release, older bool) []TableEntry {
			return []TableEntry{Entry(shape, r, older)}
		}),
	)

	// Between the delete's check, which read the marker over unlocked data,
	// and its removal, a legal hold lands on the data and another delete
	// naming null takes the marker: the removal, held to the marker, finds
	// the data and is refused, and the delete checks the data's lock.
	DescribeTable("checks the data's lock when another delete takes the marker and a hold lands between the check and the removal",
		func(ctx SpecContext, r denc.Release, older bool) {
			open(ctx, r)
			refusedNull(ctx, older)
			enable(ctx, true)
			env.Objects = &statHook{ObjectStore: s, fn: func() {
				lock(ctx, "legal hold")
				res, err := s.DeleteObject(ctx, rec, null, op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.DeleteMarker).To(BeTrue(), "the other delete takes the marker")
				settle(s)
			}}
			expectForbidden(false, deleteKey(ctx, false, null))
			Expect(nullMarker()).To(BeFalse(), "the marker, taken by the other delete")
			Expect(nullStored()).To(BeTrue(), "the null data, kept")
			Expect(held()).To(BeTrue(), "its legal hold")
			check(ctx, "after the delete")
		},
		shapes(func(shape string, r denc.Release, older bool) []TableEntry {
			return []TableEntry{Entry(shape, r, older)}
		}),
	)

	// The check reads a null delete marker whose list entry is gone, so as no
	// version, over unlocked data whose head carries no write tag. Between the
	// check and the removal a legal hold lands on the data, the head still
	// carrying no write tag, and another delete naming null takes the marker.
	// The removal, held to no version, finds the data: the empty write tag it
	// holds matches the head's absent one, so only its refusal of data the
	// check did not read keeps the data, and the delete then checks its lock.
	DescribeTable("checks the data's lock when another delete takes an unlisted marker and a hold lands, on a head with no write tag, between the check and the removal",
		func(ctx SpecContext, r denc.Release, older bool) {
			open(ctx, r)
			refusedNull(ctx, older)
			enable(ctx, true)
			delete(olhHead().Xattrs, meta.AttrIDTag)
			marker, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, true))
			Expect(ok).To(BeTrue(), "the null marker's instance entry")
			listKey := rgwcls.ListIndexKey(marker.Key, marker.VersionedEpoch)
			Expect(c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(listKey), "the null marker's list entry")
			delete(c.Object(rookIndexPool, "", shard).Omap, listKey)
			st, err := s.StatForRemoval(ctx, rec, null)
			Expect(err).NotTo(HaveOccurred())
			Expect([]bool{st.Exists, st.DeleteMarker}).To(Equal([]bool{false, false}), "an unlisted marker reads as no version")
			env.Objects = &statHook{ObjectStore: s, fn: func() {
				olhHead().Xattrs[meta.AttrObjectLegalHold] = objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})
				res, derr := s.DeleteObject(ctx, rec, null, op.DeleteParams{})
				Expect(derr).NotTo(HaveOccurred())
				Expect(res.DeleteMarker).To(BeTrue(), "the other delete takes the marker")
				settle(s)
			}}
			a := deleteKey(ctx, false, null)
			Expect(nullStored()).To(BeTrue(), "the null data, kept under its legal hold")
			Expect(held()).To(BeTrue(), "its legal hold")
			expectForbidden(false, a)
		},
		shapes(func(shape string, r denc.Release, older bool) []TableEntry {
			return []TableEntry{Entry(shape, r, older)}
		}),
	)

	// Another gateway's suspended delete links the null delete marker over
	// the null data, which no lock holds, between the delete's check, which
	// read the data, and its removal, which then finds the marker: the
	// removal held to the data is refused, and the delete takes the marker in
	// a later round. The marker's own replay removed the data.
	DescribeTable("takes a null delete marker linked over the data between the check and the removal",
		func(ctx SpecContext, r denc.Release, older bool) {
			open(ctx, r)
			setFlags(ctx, meta.BucketVersioned, 0)
			if older {
				put(ctx, version("v1"), "data-v1")
			}
			setFlags(ctx, meta.BucketVersionsSuspended, 0)
			put(ctx, version(""), body)
			enable(ctx, true)
			suspended := *rec
			suspended.Info.Flags |= meta.BucketVersionsSuspended
			env.Objects = &statHook{ObjectStore: s, fn: func() {
				res, err := s.DeleteObject(ctx, &suspended, version(""), op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.DeleteMarker).To(BeTrue(), "the null delete marker linked over the data")
				settle(s)
			}}
			a := deleteKey(ctx, false, null)
			Expect(a.err).NotTo(HaveOccurred())
			Expect([]any{a.marker, a.version}).To(Equal([]any{true, meta.NullInstance}), "the marker, taken in a later round")
			Expect(nullMarker()).To(BeFalse(), "the marker taken")
			Expect(nullStored()).To(BeFalse(), "the null data, which the marker's replay removed")
			check(ctx, "after the delete")
		},
		shapes(func(shape string, r denc.Release, older bool) []TableEntry {
			return []TableEntry{Entry(shape, r, older)}
		}),
	)

	// The null delete marker expires: in the null-only shape, where the
	// listing shows the marker alone, by ExpiredObjectDeleteMarker, and over
	// an older version, once a newer version is written, by the noncurrent
	// expiration, which takes v1 too. The data's record is marked existing, so
	// the marker goes whatever locks the data. The pass runs within
	// unlistedSettle of the refused delete's record, so it lists nothing again
	// from it.
	DescribeTable("lifecycle removes the marker and leaves the data whole",
		func(ctx SpecContext, r denc.Release, older, objectLock bool, l string) {
			open(ctx, r)
			refusedNull(ctx, older)
			enable(ctx, objectLock)
			lock(ctx, l)
			rule := lifecycle.Rule{ID: "markers", Status: "Enabled", DMExpiration: true}
			if older {
				put(ctx, version("v2"), "data-v2")
				rule = lifecycle.Rule{ID: "noncurrent", Status: "Enabled", NoncurExpiration: lifecycle.Expiration{Days: "1"}}
			}
			Expect(s.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
			var err error
			rec, err = s.GetBucket(ctx, "", "locked")
			Expect(err).NotTo(HaveOccurred())
			Expect(s.SetEntry(ctx, rec)).To(Succeed())
			check(ctx, "before the pass")
			clock.Add(int64(2 * lcDay))
			h := s.LCHarnessForTest(now)
			h.SetNotifier(&lifecyclefakes.FakeNotifier{})
			Expect(h.RunForTest(ctx, ":locked:"+rec.Info.Bucket.Marker)).To(Succeed())
			settle(s)
			Expect(nullMarker()).To(BeFalse(), "the marker removed")
			Expect(nullStored()).To(BeTrue(), "the null data whole")
			Expect(held()).To(Equal(l != ""), "the null data's lock")
			check(ctx, "after the pass")
			want := []string{}
			if older {
				want = []string{"k@v2"}
			}
			Expect(versions(ctx)).To(Equal(want), "ListObjectVersions: the null data unlisted")
		},
		shapes(func(shape string, r denc.Release, older bool) []TableEntry {
			var out []TableEntry
			for _, objectLock := range []bool{true, false} {
				bucket := "with object lock"
				if !objectLock {
					bucket = "without object lock"
				}
				for _, l := range []string{"legal hold", ""} {
					name := "no lock"
					if l != "" {
						name = "a legal hold"
					}
					out = append(out, Entry(fmt.Sprintf("%s, %s, %s", shape, bucket, name), r, older, objectLock, l))
				}
			}
			return out
		}),
	)

	// A delete naming no version on the bucket stored as suspended again
	// writes the null delete marker, which replaces the marker's entry and
	// logs the null data's removal, so it checks the data's lock, read as
	// StatObject reads null, the head first.
	DescribeTable("checks the data's lock for a delete naming no version on the bucket stored as suspended",
		func(ctx SpecContext, r denc.Release, older bool) {
			open(ctx, r)
			refusedNull(ctx, older)
			enable(ctx, true)
			lock(ctx, "legal hold")
			setFlags(ctx, meta.BucketVersionsSuspended, 0)
			expectForbidden(false, deleteKey(ctx, false, version("")))
			Expect(nullMarker()).To(BeTrue(), "the marker kept")
			Expect(nullStored()).To(BeTrue(), "the null data kept")
			check(ctx, "after the delete")
		},
		shapes(func(shape string, r denc.Release, older bool) []TableEntry {
			return []TableEntry{Entry(shape, r, older)}
		}),
	)

	DescribeTable("takes the marker, then the data, whatever lock the data carries, on a bucket without object lock, as before",
		func(ctx SpecContext, r denc.Release, older bool) {
			open(ctx, r)
			refusedNull(ctx, older)
			enable(ctx, false)
			lock(ctx, "legal hold")
			takesMarker(ctx, deleteKey(ctx, false, null), "the first delete naming null")
			takesData(ctx, false, deleteKey(ctx, false, null), older, "the second delete naming null")
		},
		shapes(func(shape string, r denc.Release, older bool) []TableEntry {
			return []TableEntry{Entry(shape, r, older)}
		}),
	)

	DescribeTable("takes the null delete marker of a key whose head holds no null data, as before",
		func(ctx SpecContext, r denc.Release) {
			open(ctx, r)
			setFlags(ctx, meta.BucketVersioned, 0)
			put(ctx, version("v1"), "data-v1")
			setFlags(ctx, meta.BucketVersionsSuspended, 0)
			res, err := s.DeleteObject(ctx, rec, version(""), op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.DeleteMarker).To(BeTrue())
			settle(s)
			Expect(nullStored()).To(BeFalse(), "the OLH head holds no null data")
			enable(ctx, true)
			a := deleteKey(ctx, false, null)
			Expect(a.err).NotTo(HaveOccurred())
			Expect([]any{a.marker, a.version}).To(Equal([]any{true, meta.NullInstance}))
			Expect(nullMarker()).To(BeFalse())
			Expect(versions(ctx)).To(Equal([]string{"k@v1"}))
			check(ctx, "after the delete")
		},
		Entry("on squid", denc.Squid),
		Entry("on tentacle", denc.Tentacle),
	)

	DescribeTable("checks the lock of a plain key's null version and takes it once the lock allows, as before",
		func(ctx SpecContext, r denc.Release) {
			open(ctx, r)
			put(ctx, version(""), body)
			setFlags(ctx, meta.BucketVersioned|meta.BucketObjLockEnabled, 0)
			_, olh := olhHead().Xattrs[meta.AttrOLHVer]
			Expect(olh).To(BeFalse(), "a plain head")
			lock(ctx, "legal hold")
			expectForbidden(false, deleteKey(ctx, false, null))
			Expect(nullStored()).To(BeTrue(), "kept under its hold")
			unlock(ctx, "legal hold")
			a := deleteKey(ctx, false, null)
			Expect(a.err).NotTo(HaveOccurred())
			Expect(a.marker).To(BeFalse())
			Expect(olhHead()).To(BeNil(), "the plain object removed")
			Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeZero())
		},
		Entry("on squid", denc.Squid),
		Entry("on tentacle", denc.Tentacle),
	)

	// StatForRemoval makes StatObject's reads, and index reads beyond them
	// only for null named on an OLH head that holds null data:
	// read_key_entry's, up to three, the plain key, then the null delete
	// marker's and, when it is absent, the null data's, and for a marker the
	// read of its list entry in place of the third and the read of the null
	// data's record.
	DescribeTable("reads as StatObject does but for null on an OLH head holding null data, with up to four index reads more",
		func(ctx SpecContext, r denc.Release) {
			open(ctx, r)
			put(ctx, meta.ObjKey{Name: "plain"}, "plain-data")
			setFlags(ctx, meta.BucketVersioned, 0)
			for _, name := range []string{"marker", "data"} {
				put(ctx, meta.ObjKey{Name: name, Instance: "v1"}, "data-v1")
			}
			setFlags(ctx, meta.BucketVersionsSuspended, 0)
			_, err := s.DeleteObject(ctx, rec, meta.ObjKey{Name: "marker"}, op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			put(ctx, meta.ObjKey{Name: "data"}, "null-data")
			refusedNull(ctx, false)
			enable(ctx, true)

			var reads, indexReads atomic.Int32
			ac.setBeforeRead(func(r *radosclient.ReadOp) {
				reads.Add(1)
				if callsMethod(r.Steps(), "bi_get") {
					indexReads.Add(1)
				}
			})
			DeferCleanup(func() { ac.setBeforeRead(nil) })
			count := func(read func(context.Context, *op.BucketRecord, meta.ObjKey) (*op.ObjectState, error), key meta.ObjKey) (*op.ObjectState, int32, int32) {
				GinkgoHelper()
				reads.Store(0)
				indexReads.Store(0)
				st, rerr := read(ctx, rec, key)
				Expect(rerr).NotTo(HaveOccurred())
				return st, reads.Load(), indexReads.Load()
			}
			for _, k := range []struct {
				key   meta.ObjKey
				more  int32
				state []bool
			}{
				{meta.ObjKey{Name: "plain", Instance: meta.NullInstance}, 0, []bool{true, false}},
				{meta.ObjKey{Name: "marker", Instance: meta.NullInstance}, 0, []bool{false, true}},
				{meta.ObjKey{Name: "marker", Instance: "v1"}, 0, []bool{true, false}},
				{meta.ObjKey{Name: "data", Instance: meta.NullInstance}, 3, []bool{true, false}},
				{null, 4, []bool{false, true}},
			} {
				stat, statReads, statIndex := count(s.StatObject, k.key)
				st, removalReads, removalIndex := count(s.StatForRemoval, k.key)
				Expect(removalIndex-statIndex).To(Equal(k.more), "%v: the index reads beyond StatObject's", k.key)
				Expect(removalReads-statReads).To(Equal(k.more), "%v: every read beyond StatObject's is an index read", k.key)
				Expect([]bool{st.Exists, st.DeleteMarker}).To(Equal(k.state), "%v: what StatForRemoval answers", k.key)
				if k.more == 0 || st.Exists {
					Expect([]any{st.Exists, st.DeleteMarker, st.Epoch, st.ETag, st.VersionedEpoch}).To(Equal([]any{stat.Exists, stat.DeleteMarker, stat.Epoch, stat.ETag, stat.VersionedEpoch}),
						"%v: StatObject's answer", k.key)
				}
			}
			stat, err := s.StatObject(ctx, rec, null)
			Expect(err).NotTo(HaveOccurred())
			Expect(stat.Exists).To(BeTrue(), "StatObject, which GET and HEAD read, still answers null with the head's data")
		},
		Entry("on squid", denc.Squid),
		Entry("on tentacle", denc.Tentacle),
	)

	// noRecord leaves, on the suspended bucket, null data in the OLH head
	// below the null delete marker with no record of it marked as existing:
	// a null write over the marker whose index completion fails with fail
	// answers its error and leaves its data in the head, the index holding no
	// record of it (ENOSPC) or one not marked as existing (a timeout). The
	// marker is the key's only version, or lies over v1 when older.
	noRecord := func(ctx context.Context, older bool, fail error) {
		GinkgoHelper()
		setFlags(ctx, meta.BucketVersioned, 0)
		if older {
			put(ctx, version("v1"), "data-v1")
		}
		setFlags(ctx, meta.BucketVersionsSuspended, 0)
		if !older {
			put(ctx, version(""), "first")
		}
		res, err := s.DeleteObject(ctx, rec, version(""), op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.DeleteMarker).To(BeTrue())
		settle(s)
		Expect(nullStored()).To(BeFalse(), "no null data below the marker")
		var failed atomic.Bool
		ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
			if callsMethod(w.Steps(), "bucket_complete_op") && failed.CompareAndSwap(false, true) {
				return 0, fail
			}
			return send()
		})
		_, err = s.PutObject(ctx, rec, version(""), strings.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
		Expect(err).To(HaveOccurred(), "the null write whose index completion failed")
		settle(s)
		ac.set(hooks.around)
		Expect(failed.Load()).To(BeTrue())
		Expect(nullStored()).To(BeTrue(), "the failed write's data stays in the OLH head")
		Expect(nullMarker()).To(BeTrue(), "the marker stays")
		Expect(recordMarked()).To(BeFalse(), "no record of the null data marked as existing")
	}
	heldStored := func() bool { return olhHead() != nil && nullStored() && held() }
	legalHold := func() map[string][]byte {
		return map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})}
	}
	// lockUncompleted writes attrs, a lock, to versionId=null over noRecord's
	// data, its head write landing and its index completion failing with
	// ENOSPC, so no record of the data is marked as existing still.
	lockUncompleted := func(ctx context.Context, attrs map[string][]byte) {
		GinkgoHelper()
		var failed atomic.Bool
		ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
			if callsMethod(w.Steps(), "bucket_complete_op") && failed.CompareAndSwap(false, true) {
				return 0, radosclient.ErrNoSpace
			}
			return hooks.around(w, send)
		})
		setNull(ctx, attrs)
		ac.set(hooks.around)
		Expect(failed.Load()).To(BeTrue(), "the hold's index completion failed")
		Expect(recordMarked()).To(BeFalse(), "still no record of the null data marked as existing")
	}
	// holdUncompleted is lockUncompleted with a legal hold.
	holdUncompleted := func(ctx context.Context) {
		GinkgoHelper()
		lockUncompleted(ctx, legalHold())
	}

	// A legal hold is written to versionId=null over noRecord's data, its head
	// write landing. Its index completion, which marks a record existing and
	// which SetObjectAttrs awaits but only logs the failure of, "failed" with
	// ENOSPC, the hold answered as written; is "in flight", the attack running
	// after the hold's head write and before its completion; or "landed"
	// before the attack. The attack is a delete naming null or a lifecycle
	// pass with an ExpiredObjectDeleteMarker rule. While no record of the data
	// is marked existing, the marker's removal would clear the data with the
	// head, so the attack judges the data's lock: the delete is refused and
	// the pass keeps the marker. Once the hold's completion has marked the
	// record existing, the attack takes the marker alone. Either way the data
	// stays with its hold.
	DescribeTable("keeps the held null data of a write that never completed, below the null delete marker",
		func(ctx SpecContext, r denc.Release, fail error, completion string, viaLC bool) {
			open(ctx, r)
			noRecord(ctx, false, fail)
			enable(ctx, true)
			if viaLC {
				Expect(s.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(lifecycle.Rule{ID: "markers", Status: "Enabled", DMExpiration: true})}, nil)).To(Succeed())
				var err error
				rec, err = s.GetBucket(ctx, "", "locked")
				Expect(err).NotTo(HaveOccurred())
				Expect(s.SetEntry(ctx, rec)).To(Succeed())
				clock.Add(int64(2 * lcDay))
			}
			// attack waits for no completion: it may run inside the hold's
			// request.
			var answered *answer
			attack := func() {
				if viaLC {
					h := s.LCHarnessForTest(now)
					h.SetNotifier(&lifecyclefakes.FakeNotifier{})
					Expect(h.RunForTest(ctx, ":locked:"+rec.Info.Bucket.Marker)).To(Succeed())
					return
				}
				dr := &op.Request{Method: http.MethodDelete, Bucket: "locked", Object: null, Identity: alice, Env: env, Header: http.Header{}, Query: url.Values{}}
				o := &op.DeleteObject{}
				err := op.Run(ctx, o, dr)
				answered = &answer{marker: o.DeleteMarker, version: o.VersionID, err: err}
			}
			st, err := s.StatObject(ctx, rec, null)
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue(), "a read naming null returns the data")
			var once atomic.Bool
			if completion != "landed" {
				ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if !callsMethod(w.Steps(), "bucket_complete_op") || !once.CompareAndSwap(false, true) {
						return send()
					}
					if completion == "failed" {
						return 0, radosclient.ErrNoSpace
					}
					Expect(olhHead().Xattrs).To(HaveKey(meta.AttrObjectLegalHold), "the hold's head write has landed")
					attack()
					return send()
				})
			}
			Expect(s.SetObjectAttrs(ctx, st, legalHold(), nil)).To(Succeed(), "the legal hold is answered as written")
			settle(s)
			ac.set(hooks.around)
			if completion != "landed" {
				Expect(once.Load()).To(BeTrue(), "the hold's index completion was met")
			}
			if completion != "in flight" {
				Expect(heldStored()).To(BeTrue(), "the legal hold is on the null data")
				attack()
			}
			settle(s)
			recorded := completion == "landed"
			switch {
			case viaLC:
				Expect(nullMarker()).To(Equal(!recorded), "the marker, kept by the data's lock while no record is marked existing")
			case recorded:
				Expect(answered).NotTo(BeNil())
				Expect(answered.err).NotTo(HaveOccurred())
				Expect([]any{answered.marker, answered.version}).To(Equal([]any{true, meta.NullInstance}), "the marker taken")
				Expect(nullMarker()).To(BeFalse(), "the marker taken")
			default:
				Expect(answered).NotTo(BeNil())
				expectForbidden(false, *answered)
				Expect(nullMarker()).To(BeTrue(), "the marker, kept while the data's lock holds")
			}
			Expect(heldStored()).To(BeTrue(), "the null data, kept under its legal hold")
		},
		func() []TableEntry {
			var out []TableEntry
			for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
				for _, f := range indexFailures {
					for _, completion := range []string{"failed", "in flight", "landed"} {
						for _, viaLC := range []bool{false, true} {
							via := "a delete naming null"
							if viaLC {
								via = "lifecycle's ExpiredObjectDeleteMarker"
							}
							out = append(out, Entry(fmt.Sprintf("on %s, the write's completion failing with %s, the hold's completion %s, %s", r, f.name, completion, via), r, f.err, completion, viaLC))
						}
					}
				}
			}
			return out
		}(),
	)

	// noRecord's state over v1 with a legal hold on the data. With no record
	// of the data marked existing the delete naming null is refused and the
	// marker stays current; once the hold's completion has marked the record
	// existing the delete takes the marker and v1 is current. The later
	// delete of v1 takes v1 alone, its replay's clear keeping the head.
	DescribeTable("keeps the held null data of a write that never completed, below the null delete marker and over an older version",
		func(ctx SpecContext, r denc.Release, completion string) {
			open(ctx, r)
			noRecord(ctx, true, radosclient.ErrNoSpace)
			enable(ctx, true)
			st, err := s.StatObject(ctx, rec, null)
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue(), "a read naming null returns the data")
			if completion != "landed" {
				var once atomic.Bool
				ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(w.Steps(), "bucket_complete_op") && once.CompareAndSwap(false, true) {
						return 0, radosclient.ErrNoSpace
					}
					return send()
				})
			}
			Expect(s.SetObjectAttrs(ctx, st, legalHold(), nil)).To(Succeed())
			settle(s)
			ac.set(hooks.around)
			Expect(heldStored()).To(BeTrue(), "the legal hold is on the null data")
			a := deleteKey(ctx, false, null)
			if completion == "landed" {
				Expect(a.err).NotTo(HaveOccurred())
				Expect([]any{a.marker, a.version}).To(Equal([]any{true, meta.NullInstance}), "the marker taken")
			} else {
				expectForbidden(false, a)
			}
			Expect(nullMarker()).To(Equal(completion != "landed"), "the marker, kept while no record is marked existing")
			Expect(heldStored()).To(BeTrue(), "the null data, kept under its legal hold, after the delete naming null")
			a = deleteKey(ctx, false, version("v1"))
			Expect(a.err).NotTo(HaveOccurred(), "the delete of v1")
			Expect(headOf(version("v1"))).To(BeNil(), "v1 taken")
			Expect(heldStored()).To(BeTrue(), "the null data, kept under its legal hold")
		},
		Entry("on squid, the hold's completion failed", denc.Squid, "failed"),
		Entry("on tentacle, the hold's completion failed", denc.Tentacle, "failed"),
		Entry("on squid, the hold's completion landed", denc.Squid, "landed"),
		Entry("on tentacle, the hold's completion landed", denc.Tentacle, "landed"),
	)

	// noRecord's data under a legal hold, below the null delete marker, met
	// by a removal of the marker that judged no lock of the data: a delete
	// that checked nothing, as a request whose bucket record predates object
	// lock sends it; lifecycle on a bucket without object lock; or a delete
	// through the op layer whose check read the data unlocked, the hold
	// landing between its check and its removal. Over v1, the marker's
	// removal makes v1 current, and the clear comes with the later delete of
	// v1. The replay's clear keeps the held data whatever its record says.
	DescribeTable("the replay's clear keeps null data under a lock, though no record of it is marked existing",
		func(ctx SpecContext, r denc.Release, fail error, older bool, via string) {
			open(ctx, r)
			noRecord(ctx, older, fail)
			enable(ctx, via != "lifecycle on a bucket without object lock")
			if via != "the hold landing between the check and the removal" {
				holdUncompleted(ctx)
			}
			switch via {
			case "a delete that checked nothing":
				res, err := s.DeleteObject(ctx, rec, null, op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.DeleteMarker).To(BeTrue(), "the marker taken")
			case "lifecycle on a bucket without object lock":
				Expect(s.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(lifecycle.Rule{ID: "markers", Status: "Enabled", DMExpiration: true})}, nil)).To(Succeed())
				var err error
				rec, err = s.GetBucket(ctx, "", "locked")
				Expect(err).NotTo(HaveOccurred())
				Expect(s.SetEntry(ctx, rec)).To(Succeed())
				clock.Add(int64(2 * lcDay))
				h := s.LCHarnessForTest(now)
				h.SetNotifier(&lifecyclefakes.FakeNotifier{})
				Expect(h.RunForTest(ctx, ":locked:"+rec.Info.Bucket.Marker)).To(Succeed())
			case "the hold landing between the check and the removal":
				env.Objects = &statHook{ObjectStore: s, fn: func() { holdUncompleted(ctx) }}
				takesMarkerOnly := deleteKey(ctx, false, null)
				Expect(takesMarkerOnly.err).NotTo(HaveOccurred())
				Expect([]any{takesMarkerOnly.marker, takesMarkerOnly.version}).To(Equal([]any{true, meta.NullInstance}), "the marker taken")
			}
			settle(s)
			Expect(nullMarker()).To(BeFalse(), "the marker taken")
			Expect(heldStored()).To(BeTrue(), "the null data, kept under its legal hold")
			if older {
				res, err := s.DeleteObject(ctx, rec, version("v1"), op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred(), "the delete of v1, then the key's last listed version")
				Expect(res.VersionID).To(Equal("v1"))
				settle(s)
				Expect(headOf(version("v1"))).To(BeNil(), "v1 taken")
				Expect(heldStored()).To(BeTrue(), "the null data, kept under its legal hold, after the clear v1's delete reached")
			}
		},
		func() []TableEntry {
			var out []TableEntry
			for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
				for _, f := range indexFailures {
					for _, older := range []bool{false, true} {
						shape := "the key's only version"
						if older {
							shape = "over an older version"
						}
						for _, via := range []string{"a delete that checked nothing", "lifecycle on a bucket without object lock", "the hold landing between the check and the removal"} {
							if older && via == "lifecycle on a bucket without object lock" {
								continue
							}
							out = append(out, Entry(fmt.Sprintf("on %s, %s, the write's completion failing with %s, %s", r, shape, f.name, via), r, f.err, older, via))
						}
					}
				}
			}
			return out
		}(),
	)

	// A legal hold lands on noRecord's data, which no lock held when the
	// replay read the head, between that read and the clear's removal of the
	// head: the removal, held to the write tag the replay read, is refused,
	// and the trim takes the clear's place.
	DescribeTable("the replay's clear is held to the write tag it read",
		func(ctx SpecContext, r denc.Release, fail error) {
			open(ctx, r)
			noRecord(ctx, false, fail)
			enable(ctx, true)
			ran := false
			hooks.add(&writeHook{match: func(w *radosclient.WriteOp) bool {
				return slices.ContainsFunc(w.Steps(), func(st radosclient.Step) bool {
					_, ok := st.(*radosclient.RemoveStep)
					return ok
				})
			}, n: 1, before: true, fn: func() {
				ran = true
				Expect(heldStored()).To(BeFalse(), "no lock on the data when the replay read the head")
				setNull(ctx, legalHold())
			}})
			res, err := s.DeleteObject(ctx, rec, null, op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.DeleteMarker).To(BeTrue(), "the marker taken")
			settle(s)
			Expect(ran).To(BeTrue(), "the clear's removal was met")
			Expect(heldStored()).To(BeTrue(), "the null data, kept under its legal hold")
		},
		Entry("on squid, ENOSPC", denc.Squid, radosclient.ErrNoSpace),
		Entry("on tentacle, ENOSPC", denc.Tentacle, radosclient.ErrNoSpace),
		Entry("on squid, a timeout", denc.Squid, radosclient.ErrTimedOut),
		Entry("on tentacle, a timeout", denc.Tentacle, radosclient.ErrTimedOut),
	)

	// With no lock on noRecord's data, the delete naming null takes the
	// marker and the replay's clear takes the head with the data, as
	// radosgw's delete of null unlinks the marker and clears the OLH.
	DescribeTable("takes the marker and clears the head of unlocked null data no record of which is marked existing",
		func(ctx SpecContext, r denc.Release, fail error) {
			open(ctx, r)
			noRecord(ctx, false, fail)
			enable(ctx, true)
			a := deleteKey(ctx, false, null)
			Expect(a.err).NotTo(HaveOccurred())
			Expect([]any{a.marker, a.version}).To(Equal([]any{true, meta.NullInstance}), "the marker taken")
			Expect(olhHead()).To(BeNil(), "the OLH head, with the data, cleared")
		},
		Entry("on squid, ENOSPC", denc.Squid, radosclient.ErrNoSpace),
		Entry("on tentacle, ENOSPC", denc.Tentacle, radosclient.ErrNoSpace),
		Entry("on squid, a timeout", denc.Squid, radosclient.ErrTimedOut),
		Entry("on tentacle, a timeout", denc.Tentacle, radosclient.ErrTimedOut),
	)

	// rgw-go versions no namespaced key (completePlain), so no namespaced
	// head carries OLH attrs; one is made so by hand here, below the name a
	// null delete marker of the default namespace shares. StatForRemoval of
	// its null version reads its own name's entry, its data, and not the
	// marker.
	DescribeTable("reads the index entry of a namespaced key's own name",
		func(ctx SpecContext, r denc.Release) {
			open(ctx, r)
			setFlags(ctx, meta.BucketVersioned, 0)
			setFlags(ctx, meta.BucketVersionsSuspended, 0)
			put(ctx, version(""), "first")
			res, err := s.DeleteObject(ctx, rec, version(""), op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.DeleteMarker).To(BeTrue(), "the null marker of the default namespace's k")
			settle(s)
			ns := meta.ObjKey{Name: "k", NS: "x"}
			put(ctx, ns, "namespaced")
			nsHead := headOf(ns)
			Expect(nsHead).NotTo(BeNil(), "the namespaced head")
			nsHead.Xattrs[meta.AttrOLHVer] = []byte("1")
			ns.Instance = meta.NullInstance
			st, err := s.StatForRemoval(ctx, rec, ns)
			Expect(err).NotTo(HaveOccurred())
			Expect([]bool{st.Exists, st.DeleteMarker}).To(Equal([]bool{true, false}), "the namespaced key's own data, not the other name's marker")
		},
		Entry("on squid", denc.Squid),
		Entry("on tentacle", denc.Tentacle),
	)

	// noRecord's data under a GOVERNANCE retention, below the null delete
	// marker, no record of it marked existing: the marker's removal would
	// clear the data with the head, so a delete naming null is checked as a
	// delete of the data. Without the bypass it is refused; with the bypass,
	// which the bucket's owner is allowed, it takes the marker and the
	// replay's clear takes the data.
	DescribeTable("checks a GOVERNANCE retention on null data no record of which is marked existing against the request's bypass",
		func(ctx SpecContext, r denc.Release, fail error, viaMulti, header bool) {
			open(ctx, r)
			noRecord(ctx, false, fail)
			enable(ctx, true)
			lockUncompleted(ctx, map[string][]byte{meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "GOVERNANCE", RetainUntil: retainUntil})})
			var a answer
			if viaMulti {
				var results []op.DeleteResult
				o := &op.DeleteObjects{
					Parse:        func([]byte) ([]op.DeleteObjectsEntry, error) { return []op.DeleteObjectsEntry{{Key: null}}, nil },
					Status:       func(err error) { Fail("the request was refused: " + err.Error()) },
					Begin:        func() error { return nil },
					Result:       func(res op.DeleteResult) { results = append(results, res) },
					BypassHeader: header,
				}
				mr := &op.Request{
					Method: http.MethodPost, Bucket: "locked", Identity: alice, Env: env,
					Header: http.Header{"Content-Length": {"1"}}, Query: url.Values{}, Body: strings.NewReader("x"), ContentLength: 1,
				}
				Expect(op.Run(ctx, o, mr)).To(Succeed())
				Expect(results).To(HaveLen(1))
				a = answer{marker: results[0].DeleteMarker, version: results[0].MarkerVersionID, err: results[0].Err}
			} else {
				dr := &op.Request{Method: http.MethodDelete, Bucket: "locked", Object: null, Identity: alice, Env: env, Header: http.Header{}, Query: url.Values{}}
				o := &op.DeleteObject{BypassHeader: header}
				err := op.Run(ctx, o, dr)
				a = answer{marker: o.DeleteMarker, version: o.VersionID, err: err}
			}
			settle(s)
			if !header {
				expectForbidden(viaMulti, a)
				Expect(nullMarker()).To(BeTrue(), "the marker kept")
				Expect(heldStored()).To(BeTrue(), "the null data, kept under its retention")
				return
			}
			Expect(a.err).NotTo(HaveOccurred())
			Expect(a.marker).To(BeTrue(), "the marker taken")
			Expect(nullMarker()).To(BeFalse(), "the marker taken")
			Expect(olhHead()).To(BeNil(), "the OLH head, with the data the bypass passed, cleared")
		},
		func() []TableEntry {
			var out []TableEntry
			for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
				for _, f := range indexFailures {
					for _, viaMulti := range []bool{false, true} {
						via := "DeleteObject"
						if viaMulti {
							via = "DeleteObjects"
						}
						for _, header := range []bool{false, true} {
							bypass := "without the bypass"
							if header {
								bypass = "with the bypass"
							}
							out = append(out, Entry(fmt.Sprintf("on %s, the write's completion failing with %s, %s, %s", r, f.name, via, bypass), r, f.err, viaMulti, header))
						}
					}
				}
			}
			return out
		}(),
	)

	// What a delete that takes the marker alone leaves rests on the index
	// record: nothing judges the lock of the data it leaves, and the clear
	// that would meet that data passes a GOVERNANCE retention, which a replay
	// cannot tell from a delete that bypassed one (clearOLHHead, lockHolds).
	// The clear is reached only once no record of the data is marked as
	// existing, so the record staying marked while the head holds the data is
	// what keeps a delete that judged no lock from reaching it. The class
	// unmarks a record in a DEL completion alone, which removes the entry
	// when no other tag is pending and otherwise marks it not existing
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1130-L1165 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1262-L1299 at v20.2.4),
	// and a prepare marks a record not existing only where it writes one for
	// a key the shard does not hold
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L846-L862 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L978-L996 at v20.2.4);
	// the null data's own DEL completion follows the removal of its head
	// (removeHeadFlagged). Each writer that reaches the record of the data a
	// refused null delete kept is run over that state here, and leaves the
	// record marked as existing while the head holds the data, whether the
	// writer's own index completion lands or fails. A writer that broke this
	// would put null data under a GOVERNANCE retention in reach of the clear.
	DescribeTable("keeps the null data's record marked as existing while the head holds the data, whatever writer reaches it",
		func(ctx SpecContext, r denc.Release, keepsData bool, write func(ctx context.Context)) {
			open(ctx, r)
			refusedNull(ctx, false)
			enable(ctx, true)
			Expect(recordMarked() && headHoldsNull()).To(BeTrue(), "the record marked as existing above the data")
			write(ctx)
			settle(s)
			Expect(headHoldsNull()).To(Equal(keepsData), "the null version's data in the OLH head")
			Expect(recordMarked()).To(Equal(headHoldsNull()), "the record marked as existing exactly while the head holds the data")
		},
		func() []TableEntry {
			// suspendedRec is the bucket record as it was stored before
			// versioning was enabled again, which a request in flight across
			// that write holds: a write of k through it writes the null
			// version over the marker, as the class's link does.
			suspendedRec := func() *op.BucketRecord {
				sr := *rec
				sr.Info.Flags |= meta.BucketVersionsSuspended
				return &sr
			}
			// failCompletion fails the first index completion of fn's writes,
			// which leaves a record as it was: the write answers its error, or
			// SetObjectAttrs logs the failure and answers as written.
			failCompletion := func(fn func()) {
				GinkgoHelper()
				var failed atomic.Bool
				ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(w.Steps(), "bucket_complete_op") && failed.CompareAndSwap(false, true) {
						return 0, radosclient.ErrNoSpace
					}
					return hooks.around(w, send)
				})
				fn()
				ac.set(hooks.around)
				Expect(failed.Load()).To(BeTrue(), "an index completion failed")
			}
			nullPut := func(ctx context.Context, data string) error {
				_, err := s.PutObject(ctx, suspendedRec(), version(""), strings.NewReader(data), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(data))})
				return err
			}
			writers := []struct {
				name      string
				keepsData bool
				write     func(ctx context.Context)
			}{
				{"an attr write naming null", true, func(ctx context.Context) {
					setNull(ctx, map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(initiator, "Alice null"))})
				}},
				{"an attr write naming null whose index completion fails", true, func(ctx context.Context) {
					failCompletion(func() {
						setNull(ctx, map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(initiator, "Alice null"))})
					})
				}},
				{"a null write over the marker", true, func(ctx context.Context) {
					Expect(nullPut(ctx, "newer")).To(Succeed())
				}},
				{"a null write over the marker whose index completion fails", true, func(ctx context.Context) {
					failCompletion(func() { Expect(nullPut(ctx, "newer")).NotTo(Succeed()) })
				}},
				{"a multipart completion naming the key", true, func(ctx context.Context) {
					up, err := s.CreateUpload(ctx, suspendedRec(), version(""), op.UploadParams{
						Owner: initiator, OwnerName: "Alice",
						Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
					})
					Expect(err).NotTo(HaveOccurred())
					part := strings.Repeat("m", chunk)
					pr, err := s.PutPart(ctx, up, 1, strings.NewReader(part), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(part))})
					Expect(err).NotTo(HaveOccurred())
					settle(s)
					_, err = s.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: `"` + pr.ETag + `"`}})
					Expect(err).NotTo(HaveOccurred())
				}},
				{"a delete naming null, which takes the marker", true, func(ctx context.Context) {
					takesMarker(ctx, deleteKey(ctx, false, null), "the delete that takes the marker")
				}},
				{"the delete naming null that takes the data, the marker gone", false, func(ctx context.Context) {
					takesMarker(ctx, deleteKey(ctx, false, null), "the delete that takes the marker")
					a := deleteKey(ctx, false, null)
					Expect(a.err).NotTo(HaveOccurred(), "the delete that takes the data")
				}},
				{"a lifecycle pass that removes the marker", true, func(ctx context.Context) {
					rule := lifecycle.Rule{ID: "markers", Status: "Enabled", DMExpiration: true}
					Expect(s.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
					var err error
					rec, err = s.GetBucket(ctx, "", "locked")
					Expect(err).NotTo(HaveOccurred())
					Expect(s.SetEntry(ctx, rec)).To(Succeed())
					clock.Add(int64(2 * lcDay))
					h := s.LCHarnessForTest(now)
					h.SetNotifier(&lifecyclefakes.FakeNotifier{})
					Expect(h.RunForTest(ctx, ":locked:"+rec.Info.Bucket.Marker)).To(Succeed())
					Expect(nullMarker()).To(BeFalse(), "the marker the pass removed")
				}},
				{"a read of the key, whose follow of its OLH replays what the refused delete left", true, func(ctx context.Context) {
					st, err := s.StatObject(ctx, rec, version(""))
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeFalse(), "the key, whose current version is the marker")
				}},
				{"a write of another version and its delete", true, func(ctx context.Context) {
					put(ctx, version("v2"), "data-v2")
					a := deleteKey(ctx, false, version("v2"))
					Expect(a.err).NotTo(HaveOccurred(), "the delete of v2")
					Expect(headOf(version("v2"))).To(BeNil(), "v2 taken")
				}},
			}
			var out []TableEntry
			for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
				for _, w := range writers {
					out = append(out, Entry(fmt.Sprintf("%s, on %s", w.name, r), r, w.keepsData, w.write))
				}
			}
			return out
		}(),
	)
})
