//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The OLH head fixture: the PUT fixture's bucket, its key k, whose head is
// putBucketID_k in the data pool, an OLH tag and the head's mtime.
const olhTag = "olhtagolhtagolhtagolhtagolhtag00"

var _ = Describe("the OLH head operations", cephtest.CheckCluster, func() {
	var (
		c     *site
		s     *driver.Store
		rec   *op.BucketRecord
		now   time.Time
		mtime time.Time
	)
	const oid = putBucketID + "_k"
	open := func(ctx context.Context, kv map[string]string) {
		s = openPutStore(ctx, c, cephlink.Release(), kv, now)
		driver.SetClock(s, func() time.Time { return now })
	}
	BeforeEach(func(ctx SpecContext) {
		mtime = time.Date(2026, 10, 1, 9, 0, 0, 500, time.UTC)
		now = time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
		c = newPutSite(ctx)
		open(ctx, nil)
		rec = testBucket(putBucketID, 11)
	})

	head := func() *cephstate.Object {
		o := c.Object(testDataPool, "", oid)
		if o != nil {
			o.Mtime = o.Mtime.UTC()
		}
		return o
	}
	writes := func() []cephstate.Sent { return c.WritesTo(testDataPool, "", oid) }
	nWrites := func() int { return c.Writes(testDataPool, "", oid) }
	// seed stores the head with attrs and data at mtime.
	seed := func(attrs map[string][]byte, data []byte) {
		c.Store(testDataPool, "", oid, &cephstate.Object{Data: data, Xattrs: attrs, Mtime: mtime})
	}
	// setAttr is another gateway's change of the head's xattr name.
	setAttr := func(name string, value []byte) {
		GinkgoHelper()
		c.Edit(testDataPool, "", oid, func(o *cephstate.Object) { o.Xattrs[name] = value })
	}
	// state is the head as get_obj_state reads it without following the OLH:
	// its user.rgw. attrs, size and mtime.
	state := func() *op.ObjectState {
		st := &op.ObjectState{Bucket: rec, Key: meta.ObjKey{Name: "k"}}
		o := head()
		if o == nil {
			return st
		}
		st.Exists, st.Mtime, st.Size = true, o.Mtime, uint64(len(o.Data))
		st.Attrs = map[string][]byte{}
		for name, v := range o.Xattrs {
			if strings.HasPrefix(name, meta.AttrPrefix) {
				st.Attrs[name] = slices.Clone(v)
			}
		}
		st.WriteTag = string(st.Attrs[meta.AttrIDTag])
		return st
	}
	// errnoOf is the error number of the RADOS failure err wraps, 0 for none.
	errnoOf := func(err error) syscall.Errno {
		re, ok := errors.AsType[*radosclient.Error](err)
		if !ok {
			return 0
		}
		return syscall.Errno(re.Errno)
	}
	info := func(instance string, removed bool) []byte {
		return encode(meta.OLHInfo{Target: meta.Obj{Bucket: rec.Info.Bucket, Key: meta.ObjKey{Name: "k", Instance: instance}}, Removed: removed})
	}
	pendingAt := func(t time.Time) []byte { return encode(meta.OLHPendingInfo{Time: t}) }
	// pending names a pending attr stamped at t, as olh_init_modification
	// names them, with suffix as its random part.
	pending := func(t time.Time, suffix string) string {
		return meta.AttrOLHPendingPrefix + fmt.Sprintf("%016x", t.Unix()) + suffix
	}
	// olhHead seeds an OLH head at olh.ver ver whose olh.info is inf, absent
	// when nil, with extra on top.
	olhHead := func(ver string, inf []byte, extra map[string][]byte) {
		attrs := map[string][]byte{
			meta.AttrIDTag:    []byte("headtagheadtagheadtagheadtaghead"),
			meta.AttrOLHIDTag: []byte(olhTag),
			meta.AttrOLHVer:   []byte(ver),
		}
		if inf != nil {
			attrs[meta.AttrOLHInfo] = inf
		}
		maps.Copy(attrs, extra)
		seed(attrs, nil)
	}
	tagGuard := func() radosclient.Step {
		return &radosclient.CmpXattrStep{Name: meta.AttrOLHIDTag, Op: radosclient.CmpEQ, Value: []byte(olhTag)}
	}
	// nullWrite stages a null write landing on the head: a new write tag
	// and a later mtime, the OLH tag kept.
	nullWrite := func() time.Time {
		later := mtime.Add(time.Hour)
		c.Edit(testDataPool, "", oid, func(o *cephstate.Object) {
			o.Xattrs[meta.AttrIDTag] = []byte("nullnullnullnullnullnullnullnull")
			o.Mtime = later
		})
		return later
	}
	// keepsMtime checks that w sent the zero mtime, which the OSD takes for
	// keeping the object's own.
	keepsMtime := func(w cephstate.Sent) {
		GinkgoHelper()
		got, ok := w.Mtime()
		Expect(ok).To(BeTrue(), "the write sends an mtime")
		Expect(got.IsZero()).To(BeTrue(), "the zero mtime, not %v", got)
	}
	const lowerAlnum = `^[0-9a-z]{32}$`

	Describe("olhInitModification", func() {
		It("creates a missing head exclusively, with fresh tags, an empty olh.ver and its pending attr", func(ctx SpecContext) {
			st := state()
			opTag, ver, err := s.OLHInitModificationForTest(ctx, st, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(ver).To(BeNil(), "no olh.ver on the head it was built on")
			Expect(opTag).To(HavePrefix(fmt.Sprintf("%016x", now.Unix())), "the op tag starts with the second of its pending time")
			Expect(opTag).To(MatchRegexp(`^[0-9a-f]{16}[0-9a-z]{48}$`), "meta.NewOLHOpTagFor's")

			ws := writes()
			Expect(ws).To(HaveLen(1))
			steps := ws[0].Steps()
			Expect(steps).To(HaveLen(5))
			Expect(steps[0]).To(Equal(&radosclient.CreateStep{Exclusive: true}))
			Expect(names(steps[1:])).To(Equal([]string{meta.AttrIDTag, meta.AttrOLHIDTag, meta.AttrOLHVer, meta.AttrOLHPendingPrefix + opTag}))
			_, hasMtime := ws[0].Mtime()
			Expect(hasMtime).To(BeFalse(), "a missing head is created without mtime2")

			h := head()
			Expect(string(h.Xattrs[meta.AttrIDTag])).To(MatchRegexp(lowerAlnum))
			Expect(string(h.Xattrs[meta.AttrOLHIDTag])).To(MatchRegexp(lowerAlnum))
			Expect(h.Xattrs[meta.AttrIDTag]).NotTo(Equal(h.Xattrs[meta.AttrOLHIDTag]), "two tags, drawn apart")
			Expect(h.Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, BeEmpty()))
			Expect(h.Xattrs).To(HaveKeyWithValue(meta.AttrOLHPendingPrefix+opTag, pendingAt(now)))
			Expect(h.Xattrs).NotTo(HaveKey(meta.AttrOLHInfo))

			Expect(st.Exists).To(BeTrue(), "the state now shows the head")
			Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrOLHIDTag, h.Xattrs[meta.AttrOLHIDTag]))
			Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrIDTag, h.Xattrs[meta.AttrIDTag]))
			Expect(st.WriteTag).To(Equal(string(h.Xattrs[meta.AttrIDTag])))
			Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrOLHPendingPrefix+opTag, pendingAt(now)))
			Expect(st.Attrs).NotTo(HaveKey(meta.AttrOLHVer), "as radosgw's state, which init does not give olh.ver")
		})

		It("guards an existing OLH head on its tag and keeps its mtime", func(ctx SpecContext) {
			olhHead("5", info("v1", false), nil)
			st := state()
			opTag, ver, err := s.OLHInitModificationForTest(ctx, st, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(ver).To(Equal([]byte("5")))
			w := writes()[0]
			Expect(w.Steps()).To(Equal([]radosclient.Step{
				&radosclient.AssertExistsStep{},
				tagGuard(),
				&radosclient.SetXattrStep{Name: meta.AttrOLHPendingPrefix + opTag, Value: pendingAt(now)},
			}))
			keepsMtime(w)
			Expect(head().Mtime).To(Equal(mtime))
			Expect(head().Xattrs[meta.AttrOLHIDTag]).To(Equal([]byte(olhTag)), "the tags are kept")
		})

		DescribeTable("keeps the mtime of a write landing between its read and the init",
			func(ctx SpecContext, stage func()) {
				stage()
				st := state()
				later := nullWrite()
				_, _, err := s.OLHInitModificationForTest(ctx, st, nil)
				Expect(err).NotTo(HaveOccurred(), "the write keeps the OLH tag, or its absence, which is all init guards")
				Expect(head().Mtime).To(Equal(later), "the write's mtime, not the one init read")
			},
			Entry("on an OLH head, a null write", func() { olhHead("5", info("", false), nil) }),
			Entry("on a plain object, a write of it", func() {
				seed(map[string][]byte{meta.AttrIDTag: []byte("_plain\x00")}, []byte("hello"))
			}),
		)

		It("is ECANCELED and writes nothing when the OLH tag changed since the head was read", func(ctx SpecContext) {
			olhHead("5", info("v1", false), nil)
			st := state()
			setAttr(meta.AttrOLHIDTag, []byte("another"))
			_, _, err := s.OLHInitModificationForTest(ctx, st, nil)
			Expect(err).To(MatchError(radosclient.ErrCanceled))
			Expect(head().Xattrs).NotTo(HaveKey(HavePrefix(meta.AttrOLHPendingPrefix)))
		})

		It("is ECANCELED when another writer created the head first", func(ctx SpecContext) {
			st := state()
			olhHead("", nil, nil)
			_, _, err := s.OLHInitModificationForTest(ctx, st, nil)
			Expect(err).To(MatchError(radosclient.ErrCanceled), "EEXIST becomes ECANCELED")
			Expect(errors.Is(err, radosclient.ErrExists)).To(BeFalse(), "only ECANCELED reaches the caller, as olh_init_modification returns")
			Expect(head().Xattrs).NotTo(HaveKey(HavePrefix(meta.AttrOLHPendingPrefix)))
		})

		It("answers ENOENT when an existing head is gone, as assert_exists does", func(ctx SpecContext) {
			olhHead("5", info("v1", false), nil)
			st := state()
			c.Remove(testDataPool, "", oid)
			_, _, err := s.OLHInitModificationForTest(ctx, st, nil)
			Expect(err).To(MatchError(radosclient.ErrNotFound))
			Expect(head()).To(BeNil())
		})

		It("turns a plain object into an OLH pointing at itself", func(ctx SpecContext) {
			seed(map[string][]byte{meta.AttrIDTag: []byte("_plain\x00"), meta.AttrETag: []byte("e")}, []byte("hello"))
			st := state()
			opTag, ver, err := s.OLHInitModificationForTest(ctx, st, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(ver).To(BeNil())
			steps := writes()[0].Steps()
			Expect(steps).To(HaveLen(7))
			Expect(steps[:4]).To(Equal([]radosclient.Step{
				&radosclient.AssertExistsStep{},
				&radosclient.CmpXattrStep{Name: meta.AttrOLHIDTag, Op: radosclient.CmpEQ},
				&radosclient.SetXattrStep{Name: meta.AttrOLHInfo, Value: info("", false)},
				&radosclient.SetXattrStep{Name: meta.AttrIDTag, Value: head().Xattrs[meta.AttrIDTag]},
			}))
			Expect(names(steps[4:])).To(Equal([]string{meta.AttrOLHIDTag, meta.AttrOLHVer, meta.AttrOLHPendingPrefix + opTag}))
			h := head()
			Expect(h.Data).To(Equal([]byte("hello")), "the null version's data stays on the head")
			Expect(string(h.Xattrs[meta.AttrIDTag])).To(MatchRegexp(lowerAlnum), "a fresh write tag")
			Expect(h.Mtime).To(Equal(mtime))
			Expect(st.Attrs).NotTo(HaveKey(meta.AttrOLHInfo), "radosgw's state does not take the olh.info init wrote")
		})

		It("is ECANCELED when a plain object gained an OLH tag since it was read", func(ctx SpecContext) {
			seed(map[string][]byte{meta.AttrIDTag: []byte("_plain\x00")}, []byte("hello"))
			st := state()
			setAttr(meta.AttrOLHIDTag, []byte(olhTag))
			_, _, err := s.OLHInitModificationForTest(ctx, st, nil)
			Expect(err).To(MatchError(radosclient.ErrCanceled))
			Expect(head().Xattrs).NotTo(HaveKey(meta.AttrOLHInfo))
		})

		Describe("with a condition's guard", func() {
			var other string
			BeforeEach(func() {
				other = pending(time.Date(2026, 10, 15, 11, 59, 0, 0, time.UTC), "otherotherother0")
			})

			It("guards on the olh.info it read and on no pending attr, ahead of every set", func(ctx SpecContext) {
				olhHead("5", info("v1", false), nil)
				st := state()
				opTag, _, err := s.OLHInitModificationForTest(ctx, st, &driver.OLHCondGuard{Info: info("v1", false), NoPending: true})
				Expect(err).NotTo(HaveOccurred(), "the op's own pending attr does not fail its check")
				w := writes()[0]
				steps := w.Steps()
				Expect(steps).To(HaveLen(5))
				Expect(steps[:2]).To(Equal([]radosclient.Step{
					&radosclient.AssertExistsStep{},
					&radosclient.CmpXattrStep{Name: meta.AttrOLHInfo, Op: radosclient.CmpEQ, Value: info("v1", false)},
				}))
				chk := execIn(w, 2, "obj_check_attrs_prefix", rgwcls.DecodeCheckAttrsPrefixOp)
				Expect(chk).To(Equal(rgwcls.CheckAttrsPrefixOp{CheckPrefix: meta.AttrOLHPendingPrefix, FailIfExist: true}))
				Expect(steps[3:]).To(Equal([]radosclient.Step{
					tagGuard(),
					&radosclient.SetXattrStep{Name: meta.AttrOLHPendingPrefix + opTag, Value: pendingAt(now)},
				}))
				Expect(head().Xattrs).To(HaveKey(meta.AttrOLHPendingPrefix + opTag))
			})

			It("is ECANCELED when olh.info changed since the condition read it", func(ctx SpecContext) {
				olhHead("5", info("v1", false), nil)
				st := state()
				setAttr(meta.AttrOLHInfo, info("v2", false))
				_, _, err := s.OLHInitModificationForTest(ctx, st, &driver.OLHCondGuard{Info: info("v1", false), NoPending: true})
				Expect(err).To(MatchError(radosclient.ErrCanceled))
				Expect(head().Xattrs).NotTo(HaveKey(HavePrefix(meta.AttrOLHPendingPrefix)))
			})

			It("is ECANCELED while another writer's pending attr remains", func(ctx SpecContext) {
				olhHead("5", info("v1", false), map[string][]byte{other: pendingAt(now)})
				st := state()
				_, _, err := s.OLHInitModificationForTest(ctx, st, &driver.OLHCondGuard{Info: info("v1", false), NoPending: true})
				Expect(err).To(MatchError(radosclient.ErrCanceled))
				Expect(head().Xattrs).To(HaveLen(5), "only the other writer's pending attr")
			})

			It("keeps the olh.info half and drops the pending check past the bound", func(ctx SpecContext) {
				olhHead("5", info("v1", false), map[string][]byte{other: pendingAt(now)})
				st := state()
				opTag, _, err := s.OLHInitModificationForTest(ctx, st, &driver.OLHCondGuard{Info: info("v1", false)})
				Expect(err).NotTo(HaveOccurred())
				Expect(writes()[0].Steps()[1]).To(Equal(&radosclient.CmpXattrStep{Name: meta.AttrOLHInfo, Op: radosclient.CmpEQ, Value: info("v1", false)}))
				Expect(writes()[0].Steps()).To(HaveLen(4), "no obj_check_attrs_prefix")
				Expect(head().Xattrs).To(HaveKey(meta.AttrOLHPendingPrefix + opTag))

				st = state()
				setAttr(meta.AttrOLHInfo, info("v2", false))
				_, _, err = s.OLHInitModificationForTest(ctx, st, &driver.OLHCondGuard{Info: info("v1", false)})
				Expect(err).To(MatchError(radosclient.ErrCanceled), "the olh.info half still holds")
			})

			It("with olh.ver as well, is ECANCELED when a replay moved olh.ver and left olh.info as it was", func(ctx SpecContext) {
				olhHead("5", info("v1", false), nil)
				st := state()
				g := &driver.OLHCondGuard{Info: info("v1", false), NoPending: true, Ver: []byte("5"), CheckVer: true}
				setAttr(meta.AttrOLHVer, []byte("6"))
				_, _, err := s.OLHInitModificationForTest(ctx, st, g)
				Expect(err).To(MatchError(radosclient.ErrCanceled))
				Expect(writes()[0].Steps()[3]).To(Equal(&radosclient.CmpXattrStep{Name: meta.AttrOLHVer, Op: radosclient.CmpEQ, Value: []byte("5")}))

				setAttr(meta.AttrOLHVer, []byte("5"))
				_, _, err = s.OLHInitModificationForTest(ctx, state(), g)
				Expect(err).NotTo(HaveOccurred(), "the olh.ver it read")
			})

			It("guards a plain object on its absent olh.info", func(ctx SpecContext) {
				seed(map[string][]byte{meta.AttrIDTag: []byte("_plain\x00")}, []byte("hello"))
				st := state()
				_, _, err := s.OLHInitModificationForTest(ctx, st, &driver.OLHCondGuard{NoPending: true})
				Expect(err).NotTo(HaveOccurred())
				steps := writes()[0].Steps()
				Expect(steps[1]).To(Equal(&radosclient.CmpXattrStep{Name: meta.AttrOLHInfo, Op: radosclient.CmpEQ}))
				Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("", false)))
			})

			It("leaves a missing head to its exclusive create", func(ctx SpecContext) {
				st := state()
				_, _, err := s.OLHInitModificationForTest(ctx, st, &driver.OLHCondGuard{NoPending: true})
				Expect(err).NotTo(HaveOccurred(), "a cmpxattr on a missing object would fail ENOENT")
				Expect(writes()[0].Steps()).To(HaveLen(5))
				Expect(writes()[0].Steps()[0]).To(Equal(&radosclient.CreateStep{Exclusive: true}))

				c.Remove(testDataPool, "", oid)
				st = state()
				olhHead("", nil, nil)
				_, _, err = s.OLHInitModificationForTest(ctx, st, &driver.OLHCondGuard{NoPending: true})
				Expect(err).To(MatchError(radosclient.ErrCanceled), "a head another writer created first")
			})
		})
	})

	Describe("olhCancelModification", func() {
		var mine, other, opTag string
		BeforeEach(func() {
			mine = pending(time.Date(2026, 10, 15, 11, 0, 0, 0, time.UTC), "minemineminemine")
			other = pending(time.Date(2026, 10, 15, 11, 30, 0, 0, time.UTC), "otherotherother0")
			opTag = strings.TrimPrefix(mine, meta.AttrOLHPendingPrefix)
		})

		It("removes its pending attr under the tag guard, keeping the head's mtime, and keeps a head that has olh.info", func(ctx SpecContext) {
			olhHead("5", info("v1", false), map[string][]byte{mine: pendingAt(now), other: pendingAt(now)})
			s.OLHCancelModificationForTest(ctx, state(), opTag)
			Expect(writes()).To(HaveLen(1))
			Expect(writes()[0].Steps()).To(Equal([]radosclient.Step{tagGuard(), &radosclient.RmXattrStep{Name: mine}}))
			keepsMtime(writes()[0])
			Expect(head().Mtime).To(Equal(mtime), "the null version's Last-Modified, which the OSD would stamp with the write's time")
			Expect(head().Xattrs).NotTo(HaveKey(mine))
			Expect(head().Xattrs).To(HaveKey(other))
		})

		It("keeps the mtime of a null write landing between its read and the removal", func(ctx SpecContext) {
			olhHead("5", info("", false), map[string][]byte{mine: pendingAt(now)})
			st := state()
			later := nullWrite()
			s.OLHCancelModificationForTest(ctx, st, opTag)
			Expect(writes()).To(HaveLen(1), "one removal, the null write keeping the OLH tag")
			Expect(head().Mtime).To(Equal(later), "the null write's mtime, not the one the cancel read")
			Expect(head().Xattrs).NotTo(HaveKey(mine))
		})

		It("then removes a head without olh.info once no pending attr remains", func(ctx SpecContext) {
			olhHead("", nil, map[string][]byte{mine: pendingAt(now)})
			s.OLHCancelModificationForTest(ctx, state(), opTag)
			Expect(writes()).To(HaveLen(2))
			w := writes()[1]
			steps := w.Steps()
			Expect(steps).To(HaveLen(4))
			Expect(steps[:2]).To(Equal([]radosclient.Step{tagGuard(), &radosclient.CmpXattrStep{Name: meta.AttrOLHInfo, Op: radosclient.CmpEQ}}))
			Expect(execIn(w, 2, "obj_check_attrs_prefix", rgwcls.DecodeCheckAttrsPrefixOp)).To(Equal(rgwcls.CheckAttrsPrefixOp{CheckPrefix: meta.AttrOLHPendingPrefix, FailIfExist: true}))
			Expect(steps[3]).To(Equal(&radosclient.RemoveStep{}))
			Expect(head()).To(BeNil())
		})

		It("keeps a head without olh.info while another writer's pending attr remains", func(ctx SpecContext) {
			olhHead("", nil, map[string][]byte{mine: pendingAt(now), other: pendingAt(now)})
			s.OLHCancelModificationForTest(ctx, state(), opTag)
			Expect(writes()).To(HaveLen(2), "the removal is tried")
			Expect(head()).NotTo(BeNil())
			Expect(head().Xattrs).To(HaveKey(other))
			Expect(head().Xattrs).NotTo(HaveKey(mine))
		})

		It("keeps a converted plain object, whose olh.info the state never took", func(ctx SpecContext) {
			seed(map[string][]byte{meta.AttrIDTag: []byte("_plain\x00")}, []byte("hello"))
			st := state()
			tag, _, err := s.OLHInitModificationForTest(ctx, st, nil)
			Expect(err).NotTo(HaveOccurred())
			s.OLHCancelModificationForTest(ctx, st, tag)
			Expect(writes()).To(HaveLen(3), "init, the pending removal and the refused head removal")
			Expect(head().Data).To(Equal([]byte("hello")))
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("", false)))
		})

		It("removes nothing when the OLH tag changed", func(ctx SpecContext) {
			olhHead("", nil, map[string][]byte{mine: pendingAt(now)})
			st := state()
			setAttr(meta.AttrOLHIDTag, []byte("another"))
			s.OLHCancelModificationForTest(ctx, st, opTag)
			Expect(writes()).To(HaveLen(1), "no removal after the refused one")
			Expect(head().Xattrs).To(HaveKey(mine))
		})
	})

	Describe("the pending attrs' expiry", func() {
		at := func(d time.Duration) time.Time { return now.Add(-d) }

		It("expires attrs older than rgw_olh_pending_timeout_sec, an hour, stopping at the first that has not expired", func(ctx SpecContext) {
			a, b := pending(at(2*time.Hour), "aaaaaaaaaaaaaaaa"), pending(at(time.Hour), "bbbbbbbbbbbbbbbb")
			cc, d := pending(at(30*time.Minute), "cccccccccccccccc"), pending(at(20*time.Minute), "dddddddddddddddd")
			olhHead("5", info("v1", false), map[string][]byte{
				a: pendingAt(at(2 * time.Hour)), b: pendingAt(at(time.Hour)),
				cc: pendingAt(at(30 * time.Minute)), d: pendingAt(at(3 * time.Hour)),
			})
			expired, left := s.CheckPendingOLHEntriesForTest(ctx, state())
			Expect(expired).To(Equal([]string{a, b}), "an attr exactly the timeout old is expired")
			Expect(left).To(Equal([]string{cc, d}), "names sort as their times, so the walk stops at the first unexpired one")
		})

		It("skips an attr that does not decode and leaves it pending", func(ctx SpecContext) {
			bad, ok := pending(at(3*time.Hour), "0000000000000000"), pending(at(2*time.Hour), "1111111111111111")
			olhHead("5", nil, map[string][]byte{bad: []byte("x"), ok: pendingAt(at(2 * time.Hour))})
			expired, left := s.CheckPendingOLHEntriesForTest(ctx, state())
			Expect(expired).To(Equal([]string{ok}))
			Expect(left).To(Equal([]string{bad}))
		})

		It("keeps an attr stamped after the gateway's clock", func(ctx SpecContext) {
			future := pending(now.Add(time.Hour), "ffffffffffffffff")
			olhHead("5", nil, map[string][]byte{future: pendingAt(now.Add(time.Hour))})
			expired, left := s.CheckPendingOLHEntriesForTest(ctx, state())
			Expect(expired).To(BeEmpty())
			Expect(left).To(Equal([]string{future}))
		})

		It("reads the timeout from the configuration on each call", func(ctx SpecContext) {
			open(ctx, map[string]string{"rgw_olh_pending_timeout_sec": "60"})
			old := pending(at(2*time.Minute), "aaaaaaaaaaaaaaaa")
			olhHead("5", nil, map[string][]byte{old: pendingAt(at(2 * time.Minute))})
			expired, _ := s.CheckPendingOLHEntriesForTest(ctx, state())
			Expect(expired).To(Equal([]string{old}))
		})

		It("removes them in batches of 1000 under the tag guard, keeping the head's mtime", func(ctx SpecContext) {
			olhHead("5", nil, nil)
			var all []string
			for i := range 2500 {
				all = append(all, pending(at(2*time.Hour), fmt.Sprintf("%016d", i)))
			}
			Expect(s.RemoveOLHPendingEntriesForTest(ctx, state(), all)).To(Succeed())
			ws := writes()
			Expect(ws).To(HaveLen(3))
			for i, n := range []int{1000, 1000, 500} {
				steps := ws[i].Steps()
				Expect(steps).To(HaveLen(n+1), "batch %d", i)
				Expect(steps[0]).To(Equal(tagGuard()), "batch %d", i)
				Expect(steps[1]).To(Equal(&radosclient.RmXattrStep{Name: all[1000*i]}), "batch %d", i)
				keepsMtime(ws[i])
			}
			Expect(head().Mtime).To(Equal(mtime))
		})

		It("keeps the mtime of a null write landing between the read and the removal", func(ctx SpecContext) {
			a := pending(at(2*time.Hour), "aaaaaaaaaaaaaaaa")
			olhHead("5", info("", false), map[string][]byte{a: pendingAt(at(2 * time.Hour))})
			st := state()
			later := nullWrite()
			Expect(s.RemoveOLHPendingEntriesForTest(ctx, st, []string{a})).To(Succeed())
			Expect(writes()).To(HaveLen(1))
			Expect(head().Mtime).To(Equal(later), "the null write's mtime, not the one the removal read")
			Expect(head().Xattrs).NotTo(HaveKey(a))
		})

		DescribeTable("takes ENOENT and ECANCELED for success and stops",
			func(ctx SpecContext, stage func()) {
				olhHead("5", nil, nil)
				st := state()
				stage()
				names := make([]string, 1500)
				for i := range names {
					names[i] = pending(at(2*time.Hour), fmt.Sprintf("%016d", i))
				}
				Expect(s.RemoveOLHPendingEntriesForTest(ctx, st, names)).To(Succeed())
				Expect(nWrites()).To(Equal(1), "the second batch is not sent")
			},
			Entry("a changed tag", func() { setAttr(meta.AttrOLHIDTag, []byte("another")) }),
			Entry("a removed head", func() { c.Remove(testDataPool, "", oid) }),
		)

		It("returns any other failure", func(ctx SpecContext) {
			olhHead("5", nil, nil)
			c.FailNextWrite(testDataPool, "", oid, syscall.EIO)
			err := s.RemoveOLHPendingEntriesForTest(ctx, state(), []string{pending(at(2*time.Hour), "aaaaaaaaaaaaaaaa")})
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, radosclient.ErrCanceled)).To(BeFalse())
		})
	})

	Describe("followOLH", func() {
		noUpdate := func(context.Context, *op.ObjectState) error {
			Fail("update ran")
			return nil
		}

		It("answers the current version's key", func(ctx SpecContext) {
			olhHead("3", info("v1", false), nil)
			target, dm, err := s.FollowOLHForTest(ctx, state(), noUpdate)
			Expect(err).NotTo(HaveOccurred())
			Expect(dm).To(BeFalse())
			Expect(target).To(Equal(meta.ObjKey{Name: "k", Instance: "v1"}))
			Expect(nWrites()).To(BeZero())
		})

		It("is EINVAL without olh.ver", func(ctx SpecContext) {
			olhHead("3", info("v1", false), nil)
			c.Edit(testDataPool, "", oid, func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrOLHVer) })
			_, dm, err := s.FollowOLHForTest(ctx, state(), noUpdate)
			Expect(err).To(MatchError(radosclient.ErrInvalid))
			Expect(dm).To(BeFalse())
		})

		It("is ENOENT without olh.info", func(ctx SpecContext) {
			olhHead("3", nil, nil)
			_, dm, err := s.FollowOLHForTest(ctx, state(), noUpdate)
			Expect(err).To(MatchError(radosclient.ErrNotFound))
			Expect(dm).To(BeFalse())
		})

		It("is ENOENT with the delete-marker flag when the current version is a delete marker", func(ctx SpecContext) {
			olhHead("3", info("dm1", true), nil)
			target, dm, err := s.FollowOLHForTest(ctx, state(), noUpdate)
			Expect(err).To(MatchError(radosclient.ErrNotFound))
			Expect(dm).To(BeTrue(), "v20.2.4's is_dm, set on both releases")
			Expect(target).To(BeZero())
		})

		It("fails as EIO when olh.info does not decode", func(ctx SpecContext) {
			olhHead("3", []byte{1}, nil)
			_, _, err := s.FollowOLHForTest(ctx, state(), noUpdate)
			Expect(err).To(MatchError(op.ErrUnknown))
		})

		It("expires old pending attrs under the tag guard, keeping the head's mtime, and runs no update when none remains", func(ctx SpecContext) {
			old := pending(now.Add(-2*time.Hour), "aaaaaaaaaaaaaaaa")
			olhHead("3", info("v1", false), map[string][]byte{old: pendingAt(now.Add(-2 * time.Hour))})
			target, _, err := s.FollowOLHForTest(ctx, state(), noUpdate)
			Expect(err).NotTo(HaveOccurred())
			Expect(target.Instance).To(Equal("v1"))
			Expect(writes()).To(HaveLen(1))
			Expect(writes()[0].Steps()).To(Equal([]radosclient.Step{tagGuard(), &radosclient.RmXattrStep{Name: old}}))
			keepsMtime(writes()[0])
			Expect(head().Xattrs).NotTo(HaveKey(old))
		})

		It("runs the update for a pending attr left, then answers from the head as it was read", func(ctx SpecContext) {
			old := pending(now.Add(-2*time.Hour), "aaaaaaaaaaaaaaaa")
			fresh := pending(now.Add(-time.Minute), "bbbbbbbbbbbbbbbb")
			olhHead("3", info("v1", false), map[string][]byte{old: pendingAt(now.Add(-2 * time.Hour)), fresh: pendingAt(now.Add(-time.Minute))})
			st := state()
			var updated *op.ObjectState
			target, _, err := s.FollowOLHForTest(ctx, st, func(_ context.Context, h *op.ObjectState) error {
				updated = h
				Expect(nWrites()).To(Equal(1), "the expired attr is removed before the update")
				setAttr(meta.AttrOLHInfo, info("v2", false))
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(updated).To(BeIdenticalTo(st))
			Expect(target.Instance).To(Equal("v1"), "follow_olh reads the state it was given after update_olh, which leaves it as read")
		})

		It("takes the update's ECANCELED for ENOENT", func(ctx SpecContext) {
			fresh := pending(now.Add(-time.Minute), "bbbbbbbbbbbbbbbb")
			olhHead("3", info("v1", false), map[string][]byte{fresh: pendingAt(now.Add(-time.Minute))})
			_, dm, err := s.FollowOLHForTest(ctx, state(), func(context.Context, *op.ObjectState) error {
				return &radosclient.Error{Errno: int32(syscall.ECANCELED)}
			})
			Expect(err).To(MatchError(radosclient.ErrNotFound))
			Expect(errors.Is(err, radosclient.ErrCanceled)).To(BeFalse())
			Expect(dm).To(BeFalse())
		})

		It("returns the update's other failures", func(ctx SpecContext) {
			fresh := pending(now.Add(-time.Minute), "bbbbbbbbbbbbbbbb")
			olhHead("3", info("v1", false), map[string][]byte{fresh: pendingAt(now.Add(-time.Minute))})
			boom := errors.New("boom")
			_, _, err := s.FollowOLHForTest(ctx, state(), func(context.Context, *op.ObjectState) error { return boom })
			Expect(err).To(MatchError(boom))
		})

		It("returns a failed expiry before anything else", func(ctx SpecContext) {
			old := pending(now.Add(-2*time.Hour), "aaaaaaaaaaaaaaaa")
			olhHead("3", info("v1", false), map[string][]byte{old: pendingAt(now.Add(-2 * time.Hour))})
			c.FailNextWrite(testDataPool, "", oid, syscall.EIO)
			_, _, err := s.FollowOLHForTest(ctx, state(), noUpdate)
			Expect(err).To(HaveOccurred())
		})

		It("expires by the gateway's clock as it moves", func(ctx SpecContext) {
			p := pending(now.Add(-10*time.Minute), "aaaaaaaaaaaaaaaa")
			olhHead("3", info("v1", false), map[string][]byte{p: pendingAt(now.Add(-10 * time.Minute))})
			updates := 0
			update := func(context.Context, *op.ObjectState) error { updates++; return nil }
			_, _, err := s.FollowOLHForTest(ctx, state(), update)
			Expect(err).NotTo(HaveOccurred())
			Expect(updates).To(Equal(1), "not yet expired")
			now = now.Add(50 * time.Minute)
			_, _, err = s.FollowOLHForTest(ctx, state(), update)
			Expect(err).NotTo(HaveOccurred())
			Expect(updates).To(Equal(1), "expired an hour after it was stamped")
			Expect(head().Xattrs).NotTo(HaveKey(p))
		})
	})

	Describe("applyOLHLog", func() {
		var idx *olhLog
		BeforeEach(func() { idx = newOLHLog(c, s, rec, "k") })
		// replay applies the log that the index holds, as it reads for st.
		replay := func(ctx context.Context, st *op.ObjectState, opTag string, expectTag []byte) (uint64, error) {
			GinkgoHelper()
			log := idx.read(ctx, s, st)
			return s.ApplyOLHLogForTest(ctx, idx.index(s), st, log, opTag, expectTag)
		}
		const tagP, tagQ = "0000000068ef9b50pppppppppppppppp", "0000000068ef9b50qqqqqqqqqqqqqqqq"
		link := func(instance, tag string) rgwcls.OLHLogEntry {
			return rgwcls.OLHLogEntry{Op: rgwcls.OLHOpLinkOLH, OpTag: tag, Key: rgwcls.ObjKey{Name: "k", Instance: instance}}
		}
		marker := func(instance, tag string) rgwcls.OLHLogEntry {
			e := link(instance, tag)
			e.DeleteMarker = true
			return e
		}
		unlink := func(tag string) rgwcls.OLHLogEntry {
			return rgwcls.OLHLogEntry{Op: rgwcls.OLHOpUnlinkOLH, OpTag: tag, Key: rgwcls.ObjKey{Name: "k"}}
		}
		removal := func(instance, tag string) rgwcls.OLHLogEntry {
			return rgwcls.OLHLogEntry{Op: rgwcls.OLHOpRemoveInstance, OpTag: tag, Key: rgwcls.ObjKey{Name: "k", Instance: instance}}
		}
		withPending := func(tags ...string) map[string][]byte {
			m := map[string][]byte{}
			for _, t := range tags {
				m[meta.AttrOLHPendingPrefix+t] = pendingAt(now)
			}
			return m
		}
		// v1 is what most logs follow: v1 linked and applied, at the epoch of
		// the OLH head's olh.ver, 2.
		v1 := func() olhStep { return links("v1", "").at(2) }
		// stopped is another replay of the log, which carries out its removals
		// and stops at its head op.
		stopped := func(ctx context.Context, st *op.ObjectState, log map[uint64][]rgwcls.OLHLogEntry) {
			GinkgoHelper()
			c.On(cephtap.Writes, cephtap.Object(oid), cephtap.Step(func(x *radosclient.SetXattrStep) bool { return x.Name == meta.AttrOLHVer })).Refuse(cephtap.EIO)
			_, err := s.ApplyOLHLogForTest(ctx, idx.index(s), st, log, "", nil)
			Expect(errnoOf(err)).To(Equal(syscall.EIO), "%v", err)
		}
		// headOp is the apply's head op: the last write before the trim or
		// the clear.
		headOp := func() cephstate.Sent {
			GinkgoHelper()
			ws := writes()
			Expect(ws).NotTo(BeEmpty())
			return ws[len(ws)-1]
		}

		It("does nothing for an empty log", func(ctx SpecContext) {
			olhHead("2", info("v1", false), nil)
			idx.past(ctx, v1())
			last, err := replay(ctx, state(), "", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(last).To(BeZero())
			Expect(nWrites()).To(BeZero())
			Expect(idx.asked()).To(BeEmpty())
		})

		It("writes one head op guarded on the tag and the olh.ver bytes read, then trims the log", func(ctx SpecContext) {
			olhHead("2", info("v1", false), withPending(tagP))
			st := state()
			idx.past(ctx, v1())
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagP)}}, links("v2", tagP))
			last, err := replay(ctx, st, tagP, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(last).To(BeEquivalentTo(3))
			Expect(writes()).To(HaveLen(1))
			w := writes()[0]
			Expect(w.Steps()).To(Equal([]radosclient.Step{
				tagGuard(),
				&radosclient.CmpXattrStep{Name: meta.AttrOLHVer, Op: radosclient.CmpEQ, Value: []byte("2")},
				&radosclient.SetXattrStep{Name: meta.AttrOLHVer, Value: []byte("3")},
				&radosclient.RmXattrStep{Name: meta.AttrOLHPendingPrefix + tagP},
				&radosclient.SetXattrStep{Name: meta.AttrOLHInfo, Value: info("v2", false)},
			}))
			keepsMtime(w)
			Expect(idx.methods()).To(Equal([]string{"trimLog"}))
			Expect(idx.asked()[0].Ver).To(BeEquivalentTo(3))
			Expect(idx.asked()[0].Key).To(Equal(st.Key))
			Expect(idx.asked()[0].Tag).To(Equal(olhTag), "under the tag of the head read")
			Expect(idx.log()).To(BeEmpty(), "the trim to the last epoch")
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("3")))
			Expect(head().Mtime).To(Equal(mtime))
		})

		It("keeps the mtime of a null write landing between its read and the head op", func(ctx SpecContext) {
			olhHead("2", info("", false), withPending(tagP))
			idx.past(ctx, links("", "").at(2))
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagP)}}, links("v2", tagP))
			st := state()
			later := nullWrite()
			_, err := replay(ctx, st, tagP, nil)
			Expect(err).NotTo(HaveOccurred(), "the null write keeps the OLH tag and olh.ver, which are all the head op guards")
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("3")))
			Expect(head().Mtime).To(Equal(later), "the null write's mtime, not the one the replay read")
		})

		It("lands a log reaching 10 over an olh.ver of 9, which a string GTE would refuse", func(ctx SpecContext) {
			olhHead("9", info("v1", false), nil)
			idx.past(ctx, links("v1", "").at(9))
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{10: {link("v2", tagP)}}, links("v2", tagP))
			_, err := replay(ctx, state(), "", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("10")))
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("v2", false)))
		})

		It("is ECANCELED and writes nothing when a newer apply moved olh.ver since the head was read", func(ctx SpecContext) {
			olhHead("2", info("v1", false), withPending(tagP, tagQ))
			idx.past(ctx, v1())
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagP)}}, links("v2", tagP))
			st := state()
			log := idx.read(ctx, s, st)
			idx.meanwhile(func() { idx.run(ctx, links("v3", tagQ)) })
			setAttr(meta.AttrOLHVer, []byte("4"))
			setAttr(meta.AttrOLHInfo, info("v3", false))
			before := maps.Clone(head().Xattrs)
			_, err := s.ApplyOLHLogForTest(ctx, idx.index(s), st, log, tagP, nil)
			Expect(err).To(MatchError(radosclient.ErrCanceled))
			Expect(head().Xattrs).To(Equal(before))
			Expect(idx.asked()).To(BeEmpty(), "no trim after a refused head op")
		})

		It("is ECANCELED when the OLH tag changed", func(ctx SpecContext) {
			olhHead("2", info("v1", false), nil)
			idx.past(ctx, v1())
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagP)}}, links("v2", tagP))
			st := state()
			log := idx.read(ctx, s, st)
			setAttr(meta.AttrOLHIDTag, []byte("another"))
			_, err := s.ApplyOLHLogForTest(ctx, idx.index(s), st, log, "", nil)
			Expect(err).To(MatchError(radosclient.ErrCanceled))
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("2")))
		})

		// Another replay applied the log, taking the writer's pending attr,
		// and cleared the OLH, removing its head: the head op's compares
		// meet no object.
		It("is ECANCELED, creating nothing, when another replay removed the head since it was read", func(ctx SpecContext) {
			olhHead("2", info("v1", false), withPending(tagP))
			idx.past(ctx, v1())
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP), removal("v1", tagP)}}, unlinks("v1", tagP))
			st := state()
			log := idx.read(ctx, s, st)
			c.Remove(testDataPool, "", oid)
			_, err := s.ApplyOLHLogForTest(ctx, idx.index(s), st, log, tagP, nil)
			Expect(err).To(MatchError(radosclient.ErrCanceled))
			Expect(head()).To(BeNil())
			Expect(idx.methods()).To(Equal([]string{"removeInstance"}), "no clear or trim after the head op")
		})

		It("returns a data pool that does not open as its own ENOENT, not as a removed head", func(ctx SpecContext) {
			olhHead("2", info("v1", false), withPending(tagP))
			st := state()
			c.EditZone("zone-ceph-objectstore", func(p *meta.ZoneParams) {
				p.PlacementPools["default-placement"].StorageClasses[meta.StorageClassStandard] = meta.ZoneStorageClass{DataPool: &cephsite.NoPool}
			})
			open(ctx, nil)
			idx.past(ctx, v1())
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagP)}}, links("v2", tagP))
			_, err := replay(ctx, st, tagP, nil)
			Expect(err).To(MatchError(radosclient.ErrNotFound))
			Expect(err).NotTo(MatchError(radosclient.ErrCanceled))
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("2")))
		})

		DescribeTable("replays LINK_OLH by epoch, then by instance at the head's own epoch",
			func(ctx SpecContext, cur string, epoch uint64, instance, want string) {
				olhHead("5", info(cur, false), nil)
				idx.past(ctx, links(cur, "").at(5))
				idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{epoch: {link(instance, tagP)}}, links(instance, tagP).at(epoch))
				_, err := replay(ctx, state(), "", nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info(want, false)))
				Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte(strconv.FormatUint(epoch, 10))))
			},
			Entry("an epoch above the head's applies", "m", uint64(6), "z", "z"),
			// No writer in rgw-go's scope leaves this log, only a radosgw's sync or
			// a system request (olhStep.at), and so of the next two.
			Entry("the head's epoch and an instance sorting before the current applies", "m", uint64(5), "a", "a"),
			Entry("the head's epoch and an instance sorting after the current does not", "m", uint64(5), "z", "m"),
			Entry("the head's epoch over a target without an instance applies", "", uint64(5), "z", "z"),
		)

		It("compares the log's epoch, not the entry's own", func(ctx SpecContext) {
			olhHead("4", info("m", false), nil)
			e := link("z", tagP)
			e.Epoch = 3
			idx.past(ctx, links("m", "").at(4))
			idx.run(ctx, links("z", tagP))
			// No writer leaves this log, since the class files an entry at its
			// own epoch: written directly.
			idx.damage(map[uint64][]rgwcls.OLHLogEntry{5: {e}})
			_, err := replay(ctx, state(), "", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("z", false)))
		})

		// Main compares each link with the epoch of the link it last took
		// (https://github.com/ceph/ceph/blob/v22.0.0/src/rgw/driver/rados/rgw_rados.cc#L10063-L10078),
		// where both floors compare every link with the head's olh.ver
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8482-L8496 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9228-L9242 at v20.2.4).
		DescribeTable("compares each link with the epoch of the last link it took",
			func(ctx SpecContext, ver string, past, steps []olhStep, log map[uint64][]rgwcls.OLHLogEntry, want string) {
				olhHead(ver, info("v5", false), nil)
				idx.past(ctx, past...)
				idx.logs(ctx, log, steps...)
				_, err := replay(ctx, state(), "", nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(head()).NotTo(BeNil(), "the replay ends on a link, keeping the OLH")
				Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info(want, false)))
			},
			Entry("a log another replay applied and has not trimmed, applied again, ends on its newest link",
				"6", []olhStep{links("v3", "").at(4)}, []olhStep{links("v4", tagP), links("v5", tagQ)},
				map[uint64][]rgwcls.OLHLogEntry{5: {link("v4", tagP)}, 6: {link("v5", tagQ)}}, "v5"),
			// No writer in rgw-go's scope leaves this log, only a radosgw's sync or
			// a system request (olhStep.at), and so of the next.
			Entry("two links at one epoch above the head's end on the one whose instance sorts first, as the class makes current",
				"5", []olhStep{links("v5", "").at(5)}, []olhStep{links("a", tagP), links("b", tagQ).at(6)},
				map[uint64][]rgwcls.OLHLogEntry{6: {link("a", tagP), link("b", tagQ)}}, "a"),
			Entry("a link after an unlink at the epoch of the link last taken takes the current version",
				"5", []olhStep{links("v5", "").at(5)},
				[]olhStep{links("a", tagP), unlinks("v5", "s").at(6), unlinks("a", tagQ).at(6), links("b", "r").at(6)},
				map[uint64][]rgwcls.OLHLogEntry{6: {link("a", tagP), removal("v5", "s"), unlink(tagQ), removal("a", tagQ), link("b", "r")}}, "b"),
		)

		It("links a delete marker as removed", func(ctx SpecContext) {
			olhHead("2", info("v1", false), nil)
			idx.past(ctx, v1())
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {marker("dm", tagP)}}, marks("dm", tagP))
			_, err := replay(ctx, state(), "", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("dm", true)))
		})

		It("takes a link after an unlink, and trims", func(ctx SpecContext) {
			olhHead("2", info("dm", true), withPending(tagP, tagQ))
			idx.past(ctx, marks("dm", "").at(2))
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP)}, 4: {link("v2", tagQ)}}, unlinks("dm", tagP), links("v2", tagQ))
			_, err := replay(ctx, state(), "", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(head()).NotTo(BeNil(), "the later link keeps the OLH")
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("v2", false)))
			Expect(idx.methods()).To(Equal([]string{"trimLog"}))
			Expect(idx.asked()[0].Ver).To(BeEquivalentTo(4))
		})

		It("marks the removal after a link's unlink and clears the head instead of trimming", func(ctx SpecContext) {
			olhHead("2", info("dm1", true), withPending(tagP, tagQ))
			idx.past(ctx, marks("dm1", "").at(2))
			// The unlink of dm1, a delete marker and not the current version,
			// takes epoch 4 and logs nothing.
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {marker("dm2", tagP)}, 5: {unlink(tagQ)}},
				marks("dm2", tagP), unlinks("dm1", "r"), unlinks("dm2", tagQ))
			st := state()
			_, err := replay(ctx, st, "", nil)
			Expect(err).NotTo(HaveOccurred())
			ws := writes()
			Expect(ws).To(HaveLen(2), "the head op, then clear_olh's removal")
			Expect(names(ws[0].Steps())).To(Equal([]string{meta.AttrOLHVer}), "no olh.info: the unlink came last")
			Expect(head()).To(BeNil())
			Expect(idx.methods()).To(Equal([]string{"clear"}))
			Expect(idx.asked()[0].Key).To(Equal(st.Key))
			Expect(idx.asked()[0].Tag).To(Equal(olhTag), "under the tag of the head read")
			_, there := idx.entry()
			Expect(there).To(BeFalse(), "the index's OLH entry")
		})

		It("removes every entry's pending attr, in log order", func(ctx SpecContext) {
			olhHead("2", info("v1", false), withPending(tagQ, "r"))
			idx.past(ctx, v1(), links("v2", "").at(1), links("v9", "").at(1))
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{
				3: {link("v2", tagQ), removal("v1", tagQ)},
				4: {removal("v9", "r")},
			}, unlinks("v1", tagQ), unlinks("v9", "r"))
			_, err := replay(ctx, state(), "", nil)
			Expect(err).NotTo(HaveOccurred())
			var rm []string
			for _, st := range headOp().Steps() {
				if x, ok := st.(*radosclient.RmXattrStep); ok {
					rm = append(rm, x.Name)
				}
			}
			Expect(rm).To(Equal([]string{meta.AttrOLHPendingPrefix + tagQ, meta.AttrOLHPendingPrefix + tagQ, meta.AttrOLHPendingPrefix + "r"}))
			Expect(head().Xattrs).NotTo(HaveKey(HavePrefix(meta.AttrOLHPendingPrefix)))
		})

		It("removes the instances the log names before the head op, with the writer's own tag guard on its own", func(ctx SpecContext) {
			olhHead("2", info("v1", false), nil)
			own := []byte("tx-own\x00")
			idx.past(ctx, v1(), links("v2", "").at(1), links("v9", "").at(1))
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{
				3: {link("v2", tagP), removal("v1", tagP)},
				4: {removal("v9", tagQ)},
			}, unlinks("v1", tagP), unlinks("v9", tagQ))
			idx.change("v1", meta.AttrIDTag, own)
			_, err := replay(ctx, state(), tagP, own)
			Expect(err).NotTo(HaveOccurred())
			Expect(idx.methods()).To(Equal([]string{"removeInstance", "removeInstance", "trimLog"}))
			asked := idx.asked()
			Expect(asked[0].Key).To(Equal(meta.ObjKey{Name: "k", Instance: "v1"}))
			Expect(asked[0].Guard).To(Equal(own), "an entry carrying the replaying writer's op tag")
			Expect(asked[1].Key).To(Equal(meta.ObjKey{Name: "k", Instance: "v9"}))
			Expect(asked[1].Guard).To(BeEquivalentTo(versionWriteTag(asked[1].Key)), "another writer's entry, held to the tag its version has")
			Expect(asked[0].Writes).To(BeZero(), "before the head op")
			Expect(asked[1].Writes).To(BeZero())
			Expect(asked[2].Writes).To(Equal(1))
			Expect(idx.stored("v1") || idx.stored("v9")).To(BeFalse(), "both versions are gone")
		})

		DescribeTable("has the index keep a version whose lock holds on every removal but the replaying writer's own",
			func(ctx SpecContext, opTag string, keep []bool) {
				olhHead("2", info("v1", false), nil)
				idx.past(ctx, v1(), links("v2", "").at(1), links("v9", "").at(1))
				idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{
					3: {link("v2", tagP), removal("v1", tagP)},
					4: {removal("v9", tagQ)},
				}, unlinks("v1", tagP), unlinks("v9", tagQ))
				idx.lock("v1")
				idx.lock("v9")
				_, err := replay(ctx, state(), opTag, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(idx.removals()).To(Equal([]string{"v1", "v9"}))
				got := []bool{idx.stored("v1"), idx.stored("v9")}
				Expect(got).To(Equal(keep), "v1's removal under tagP, then v9's under tagQ")
			},
			Entry("a writer's replay keeps none of its own", tagP, []bool{false, true}),
			Entry("a reader's replay keeps any", "", []bool{true, true}),
		)

		// The writer whose entry it is checked the lock against the write tag
		// it holds the removal to, and removes the version once its own replay
		// finds the entry gone (checkRemoval), so the replay that kept it
		// reports nothing.
		DescribeTable("passes over another writer's removal of a version whose lock holds, reporting nothing",
			func(ctx SpecContext, instance string, others []olhStep, log map[uint64][]rgwcls.OLHLogEntry, after []string, cleared bool) {
				olhHead("2", info(instance, false), withPending(tagQ))
				idx.past(ctx, append(others, links(instance, "").at(2))...)
				idx.logs(ctx, log, unlinks(instance, tagQ))
				idx.lock(instance)
				last, err := replay(ctx, state(), "", nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(last).To(BeEquivalentTo(3), "the replay landed")
				Expect(idx.methods()).To(Equal(after))
				Expect(idx.stored(instance)).To(BeTrue(), "the version")
				if cleared {
					Expect(head()).To(BeNil())
					return
				}
				Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("3")))
				Expect(head().Xattrs).NotTo(HaveKey(meta.AttrOLHPendingPrefix + tagQ))
			},
			Entry("a named version, then the trim", "v1", []olhStep{links("v2", "").at(1)},
				map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagQ), removal("v1", tagQ)}},
				[]string{"removeInstance", "recordUnlisted", "trimLog", "pruneUnlisted"}, false),
			Entry("a named version whose unlink left no version, then the clear", "v1", nil,
				map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagQ), removal("v1", tagQ)}},
				[]string{"removeInstance", "recordUnlisted", "clear", "pruneUnlisted"}, true),
			Entry("the null version whose unlink left no version, then the trim in the clear's place, the OLH head holding its data", "", nil,
				map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagQ), removal("", tagQ)}},
				[]string{"removeInstance", "recordUnlisted", "trimLog", "pruneUnlisted"}, false),
		)

		// A link of the version landed after the replay read the log, so the
		// index kept the version: the replay lands as it does for a removal a
		// later link in the log drops, whosever removal it was. The linker's
		// pending attr is no longer on the head, as once it has expired: with
		// it there the clear would be refused.
		DescribeTable("passes over a removal of a version a link listed again, reporting nothing",
			func(ctx SpecContext, instance string, others []olhStep, log map[uint64][]rgwcls.OLHLogEntry, opTag string, expect []byte, after []string, cleared bool) {
				olhHead("2", info(instance, false), withPending(tagQ))
				idx.past(ctx, append(others, links(instance, "").at(2))...)
				if expect != nil {
					idx.change(instance, meta.AttrIDTag, expect)
				}
				idx.logs(ctx, log, unlinks(instance, tagQ))
				st := state()
				read := idx.read(ctx, s, st)
				idx.meanwhile(func() { idx.run(ctx, links(instance, tagP)) })
				last, err := s.ApplyOLHLogForTest(ctx, idx.index(s), st, read, opTag, expect)
				Expect(err).NotTo(HaveOccurred())
				Expect(last).To(BeEquivalentTo(3), "the replay landed")
				Expect(idx.methods()).To(Equal(after))
				Expect(idx.stored(instance)).To(BeTrue(), "the version")
				if cleared {
					Expect(head()).To(BeNil())
					return
				}
				Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("3")))
				Expect(head().Xattrs).NotTo(HaveKey(meta.AttrOLHPendingPrefix + tagQ))
			},
			Entry("another writer's named version, then the trim", "v1", []olhStep{links("v2", "").at(1)},
				map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagQ), removal("v1", tagQ)}}, "", nil,
				[]string{"removeInstance", "trimLog"}, false),
			Entry("the writer's own guarded removal, then the trim", "v1", []olhStep{links("v2", "").at(1)},
				map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagQ), removal("v1", tagQ)}}, tagQ, []byte("tx-own\x00"),
				[]string{"removeInstance", "trimLog"}, false),
			Entry("a named version whose unlink left no version, then the clear", "v1", nil,
				map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagQ), removal("v1", tagQ)}}, "", nil,
				[]string{"removeInstance", "clear"}, true),
			Entry("the null version whose unlink left no version, then the trim in the clear's place, the OLH head holding its data", "", nil,
				map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagQ), removal("", tagQ)}}, "", nil,
				[]string{"removeInstance", "trimLog"}, false),
		)

		// The trim takes the removal of a version the replay refused or kept
		// from the OLH log, which then names it nowhere: the replay records it
		// first, before its head op, under the OLH tag it read the log under.
		Describe("a version it refuses or keeps", func() {
			DescribeTable("is recorded before the head op, with why",
				func(ctx SpecContext, opTag string, expect []byte, stage func(ctx context.Context), refusal bool, want, removals []string) {
					olhHead("2", info("v1", false), withPending(tagP, tagQ))
					idx.past(ctx, v1(), links("v2", "").at(1), links("v9", "").at(1))
					idx.change("v1", meta.AttrIDTag, []byte("tx-v1\x00"))
					idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagP), removal("v1", tagP)}, 4: {removal("v9", tagQ)}},
						unlinks("v1", tagP), unlinks("v9", tagQ))
					st := state()
					read := idx.read(ctx, s, st)
					idx.meanwhile(func() { stage(ctx) })
					// The caller's end, once the replay has landed.
					caller, end := context.WithCancel(ctx)
					defer end()
					c.On(cephtap.Writes, cephtap.Calls("bucket_trim_olh_log")).After(func(context.Context, cephtap.Op) { end() }).Send()
					last, err := s.ApplyOLHLogForTest(caller, idx.index(s), st, read, opTag, expect)
					Expect(err != nil).To(Equal(refusal), "only the writer's own refusal comes back")
					Expect(errors.Is(err, driver.ErrRemovalRefused)).To(Equal(refusal))
					Expect(last).To(BeEquivalentTo(4), "the replay landed")
					var got, why []string
					for _, instance := range []string{"v1", "v9"} {
						key := meta.ObjKey{Name: "k", Instance: instance}
						states, ok := s.UnlistedRemovalsForTest(ctx, rec, key)
						if !ok {
							continue
						}
						got = append(got, instance)
						for _, tag := range slices.Sorted(maps.Keys(states)) {
							why = append(why, tag+"="+states[tag])
						}
						tag, _ := s.UnlistedOLHTagForTest(ctx, rec, key)
						Expect(tag).To(Equal([]byte(olhTag)), "under the OLH tag the log was read under")
					}
					Expect(got).To(Equal(want), "the records, which the prune leaves")
					Expect(why).To(Equal(removals), "refused, its writer's own removal; pending, another writer's; each under its writer's op tag")
					asked := idx.asked()
					for _, call := range asked {
						if call.Method == "recordUnlisted" {
							Expect(call.Writes).To(BeZero(), "before the head op")
						}
					}
					ms := idx.methods()
					if want == nil {
						Expect(ms).NotTo(ContainElement("pruneUnlisted"), "nothing recorded, nothing pruned")
						return
					}
					Expect(ms[len(ms)-2:]).To(Equal([]string{"trimLog", "pruneUnlisted"}), "after the head op and the trim")
					Expect(asked[len(asked)-1].Page).To(BeEquivalentTo(2*len(want)), "the prune takes the versions recorded, two records for each")
					o := c.Object(rookIndexPool, "", driver.UnlistedOIDForTest(&rec.Info))
					Expect(o.Xattrs).To(HaveKeyWithValue("rgw-go.prune-cursor", []byte(driver.UnlistedKeyForTest(meta.ObjKey{Name: "k", Instance: want[len(want)-1]}))),
						"to its end, on a context no cancellation reaches")
				},
				Entry("the writer's own removal its expected tag refused", tagP, []byte("tx-own\x00"),
					func(context.Context) {}, true, []string{"v1"}, []string{tagP + "=" + driver.RemovalRefused}),
				Entry("another writer's removal kept for its lock", tagP, []byte("tx-v1\x00"),
					func(context.Context) { idx.lock("v9") }, false, []string{"v9"}, []string{tagQ + "=" + driver.RemovalPending}),
				Entry("one of each, in one record", tagP, []byte("tx-own\x00"),
					func(context.Context) { idx.lock("v9") }, true, []string{"v1", "v9"}, []string{tagP + "=" + driver.RemovalRefused, tagQ + "=" + driver.RemovalPending}),
				Entry("none for a removal a link listed again", "", nil,
					func(ctx context.Context) { idx.run(ctx, links("v1", "s")) }, false, []string(nil), []string(nil)),
				Entry("none for removals that land", "", nil, func(context.Context) {}, false, []string(nil), []string(nil)),
			)

			It("stops the replay before its head op when the record fails, leaving the log", func(ctx SpecContext) {
				olhHead("2", info("v1", false), withPending(tagQ))
				idx.past(ctx, v1(), links("v9", "").at(1))
				log := map[uint64][]rgwcls.OLHLogEntry{3: {removal("v9", tagQ)}}
				idx.logs(ctx, log, unlinks("v9", tagQ))
				idx.lock("v9")
				c.On(cephtap.Writes, cephtap.Object(driver.UnlistedOIDForTest(&rec.Info))).Refuse(cephtap.EIO)
				last, err := replay(ctx, state(), "", nil)
				Expect(errnoOf(err)).To(Equal(syscall.EIO), "%v", err)
				Expect(last).To(BeZero())
				Expect(nWrites()).To(BeZero(), "no head op")
				Expect(idx.methods()).To(Equal([]string{"removeInstance", "recordUnlisted"}), "no trim")
				Expect(idx.log()).To(Equal(log))
				Expect(head().Xattrs).To(HaveKey(meta.AttrOLHPendingPrefix+tagQ), "the entry's pending attr stays for the next replay")
			})
		})

		DescribeTable("drops a removal of the null version that a later link of null data follows",
			func(ctx SpecContext, current string, past, steps []olhStep, log map[uint64][]rgwcls.OLHLogEntry, removed []string, kept bool) {
				olhHead("2", info(current, false), nil)
				idx.past(ctx, past...)
				idx.logs(ctx, log, steps...)
				_, err := replay(ctx, state(), "", nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(idx.removals()).To(Equal(removed))
				Expect(idx.stored("")).To(Equal(kept), "the null version's data")
			},
			Entry("a null write's link at a later epoch drops it", "",
				[]olhStep{links("", "").at(2)}, []olhStep{marks("", tagP), puts("", tagQ)},
				map[uint64][]rgwcls.OLHLogEntry{3: {marker("", tagP), removal("", tagP)}, 4: {link("", tagQ)}}, []string(nil), true),
			// No writer in rgw-go's scope leaves this log, only a radosgw's sync or
			// a system request (olhStep.at).
			Entry("a null write's link later in the same epoch drops it", "v1",
				[]olhStep{links("", "").at(1), v1()}, []olhStep{unlinks("", tagP), puts("", tagQ).at(3)},
				map[uint64][]rgwcls.OLHLogEntry{3: {removal("", tagP), link("", tagQ)}}, []string(nil), true),
			Entry("a null write's link before it keeps it", "v1",
				[]olhStep{v1()}, []olhStep{puts("", tagQ), marks("", tagP)},
				map[uint64][]rgwcls.OLHLogEntry{3: {link("", tagQ)}, 4: {marker("", tagP), removal("", tagP)}}, []string{""}, false),
			Entry("a null delete marker's link after it keeps it", "v1",
				[]olhStep{links("", "").at(1), v1()}, []olhStep{unlinks("", tagP), marks("", tagQ)},
				map[uint64][]rgwcls.OLHLogEntry{3: {removal("", tagP)}, 4: {marker("", tagQ), removal("", tagQ)}}, []string{"", ""}, false),
			Entry("a named version's link after it keeps it", "v1",
				[]olhStep{links("", "").at(1), v1()}, []olhStep{unlinks("", tagP), links("v2", tagQ)},
				map[uint64][]rgwcls.OLHLogEntry{3: {removal("", tagP)}, 4: {link("v2", tagQ)}}, []string{""}, false),
			Entry("a named version's removal before a null write's link stays", "v1",
				[]olhStep{links("v0", "").at(1), v1()}, []olhStep{unlinks("v0", tagP), puts("", tagQ)},
				map[uint64][]rgwcls.OLHLogEntry{3: {removal("v0", tagP)}, 4: {link("", tagQ)}}, []string{"v0"}, true),
		)

		// The head holds null data that none of the replay's removals takes:
		// data an earlier delete's refused removal kept, its entry gone from
		// the log with that delete's trim, as the unlink of the null delete
		// marker that delete left meets it. The clear would remove the data
		// with the head and leave its record counted in the index.
		Describe("an unlink that leaves no version while the OLH head holds null data", func() {
			// kept is the delete whose replay kept the null data and trimmed
			// the removal, with the null delete marker it left.
			kept := func(ctx context.Context) {
				GinkgoHelper()
				olhHead("2", info("", true), nil)
				idx.past(ctx, links("", "").at(1), marks("", ""))
			}

			DescribeTable("keeps the head, trimming in place of the clear, while the index holds the data's record",
				func(ctx SpecContext, stage func(ctx context.Context), last uint64, log map[uint64][]rgwcls.OLHLogEntry, step olhStep, opTag string, removed []string) {
					stage(ctx)
					body := head().Data
					Expect(body).NotTo(BeEmpty())
					idx.logs(ctx, log, step)
					got, err := replay(ctx, state(), opTag, nil)
					Expect(err).NotTo(HaveOccurred())
					Expect(got).To(Equal(last))
					asked := idx.asked()
					Expect(idx.methods()).To(Equal(append(removed, "nullDataStored", "trimLog")))
					Expect(asked[len(asked)-1].Ver).To(Equal(last), "the trim to the last epoch")
					Expect(head()).NotTo(BeNil(), "the OLH head")
					Expect(head().Data).To(Equal(body), "the null data")
					Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte(strconv.FormatUint(last, 10))))
				},
				Entry("the writer's unlink of the null delete marker", kept, uint64(3),
					map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP)}}, unlinks("", tagP), tagP, []string{}),
				Entry("a reader's replay of another writer's unlink of the null delete marker", kept, uint64(3),
					map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagQ)}}, unlinks("", tagQ), "", []string{}),
				Entry("the unlink of a named version, the key's only one listed, whose removal it takes",
					// The refused delete unlinked the null version itself, v1 being
					// current.
					func(ctx context.Context) {
						olhHead("3", info("v1", false), nil)
						idx.past(ctx, links("", "").at(1), links("v1", ""), unlinks("", ""))
					}, uint64(4),
					map[uint64][]rgwcls.OLHLogEntry{4: {unlink(tagP), removal("v1", tagP)}}, unlinks("v1", tagP), tagP, []string{"removeInstance"}),
			)

			// A null write that fails before its index completion leaves the
			// data with no record.
			It("clears the OLH once the index no longer holds the data's record", func(ctx SpecContext) {
				olhHead("2", info("", true), nil)
				idx.past(ctx, marks("", "").at(2))
				idx.data("")
				idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP)}}, unlinks("", tagP))
				_, err := replay(ctx, state(), tagP, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(idx.methods()).To(Equal([]string{"nullDataStored", "clear"}))
				Expect(head()).To(BeNil())
			})

			// The clear keeps such data all the same while a lock holds it.
			It("trims in place of the clear when a lock holds the data that has no record", func(ctx SpecContext) {
				olhHead("2", info("", true), nil)
				idx.past(ctx, marks("", "").at(2))
				idx.data("")
				idx.lock("")
				body := head().Data
				idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP)}}, unlinks("", tagP))
				_, err := replay(ctx, state(), tagP, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(idx.methods()).To(Equal([]string{"nullDataStored", "trimLog"}))
				Expect(head()).NotTo(BeNil(), "the OLH head")
				Expect(head().Data).To(Equal(body), "the null data")
			})

			DescribeTable("clears the OLH, reading no record, once one of the replay's removals took the null version",
				func(ctx SpecContext, meanwhile func(ctx context.Context, other func())) {
					olhHead("2", info("", false), withPending(tagP))
					idx.past(ctx, links("", "").at(2))
					idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP), removal("", tagP)}}, unlinks("", tagP))
					st := state()
					read := idx.read(ctx, s, st)
					other := func() {
						stopped(ctx, st, read)
						Expect(idx.stored("")).To(BeFalse(), "the other replay took the data")
					}
					idx.meanwhile(func() { meanwhile(ctx, other) })
					_, err := s.ApplyOLHLogForTest(ctx, idx.index(s), st, read, tagP, nil)
					Expect(err).NotTo(HaveOccurred())
					Expect(idx.methods()).To(Equal([]string{"removeInstance", "clear"}))
					Expect(head()).To(BeNil())
				},
				Entry("its removal landing", func(context.Context, func()) {}),
				Entry("its removal finding its record gone", func(_ context.Context, other func()) {
					other()
					// A null write that stops before its index completion.
					idx.data("")
				}),
				Entry("its removal finding its head gone", func(_ context.Context, other func()) { other() }),
			)

			// The record outlives the data where a removal's index completion
			// was lost.
			It("clears the OLH, reading no record, when the head holds no null data", func(ctx SpecContext) {
				kept(ctx)
				c.Edit(testDataPool, "", oid, func(o *cephstate.Object) {
					o.Data = nil
					delete(o.Xattrs, meta.AttrETag)
				})
				idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP)}}, unlinks("", tagP))
				_, err := replay(ctx, state(), tagP, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(idx.methods()).To(Equal([]string{"clear"}))
				Expect(head()).To(BeNil())
			})

			It("names the clear as the step left when the read of the record fails, and keeps the head once a run again finds it", func(ctx SpecContext) {
				kept(ctx)
				body := head().Data
				idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP)}}, unlinks("", tagP))
				st := state()
				read := idx.read(ctx, s, st)
				c.On(cephtap.Reads, cephtap.Object(idx.shard), cephtap.Calls("bi_get")).Refuse(cephtap.EIO)
				last, err := s.ApplyOLHLogForTest(ctx, idx.index(s), st, read, tagP, nil)
				Expect(errnoOf(err)).To(Equal(syscall.EIO), "%v", err)
				Expect(last).To(BeEquivalentTo(3), "the head op landed")
				tail, ok := driver.UnfinishedOLHTail(err)
				Expect(ok).To(BeTrue(), "the error names the tail left")
				Expect(tail).To(Equal(driver.OLHTail{Last: 3, Clear: true, HeldNull: true, OpTag: tagP}))
				Expect(head()).NotTo(BeNil(), "nothing cleared")
				idx.reset()
				Expect(s.FinishOLHLogForTest(ctx, idx.index(s), st, tail)).To(Succeed())
				Expect(idx.methods()).To(Equal([]string{"nullDataStored", "trimLog"}))
				Expect(head().Data).To(Equal(body), "the null data")
			})
		})

		// radosgw removes every version its log names for removal, a link of
		// the same version later in the log or not
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8479-L8481 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9225-L9227 at v20.2.4).
		DescribeTable("drops a removal of a named version that a later link of that version follows, and links it",
			func(ctx SpecContext, past, steps []olhStep, log map[uint64][]rgwcls.OLHLogEntry, removed []string, current string) {
				olhHead("5", info("v1", false), nil)
				idx.past(ctx, past...)
				idx.logs(ctx, log, steps...)
				_, err := replay(ctx, state(), "", nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(idx.removals()).To(Equal(removed))
				Expect(head()).NotTo(BeNil(), "the replay ends on a link, keeping the OLH")
				Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info(current, false)))
				Expect(idx.stored(current)).To(BeTrue(), "the version it makes current")
				for _, instance := range removed {
					Expect(idx.stored(instance)).To(BeFalse(), "version %q", instance)
				}
			},
			Entry("its link at a later epoch, another version staying current between, drops it",
				[]olhStep{links("v0", "").at(4), links("v1", "").at(5)}, []olhStep{unlinks("v0", tagP), links("v0", tagQ)},
				map[uint64][]rgwcls.OLHLogEntry{6: {removal("v0", tagP)}, 7: {link("v0", tagQ)}}, []string(nil), "v0"),
			// No writer in rgw-go's scope leaves this log, only a radosgw's sync or
			// a system request (olhStep.at).
			Entry("its link later in the same epoch drops it",
				[]olhStep{links("v0", "").at(4), links("v1", "").at(5)}, []olhStep{unlinks("v0", tagP), links("v0", tagQ).at(6)},
				map[uint64][]rgwcls.OLHLogEntry{6: {removal("v0", tagP), link("v0", tagQ)}}, []string(nil), "v0"),
			Entry("its link after the unlink that left no version drops it",
				[]olhStep{links("v1", "").at(5)}, []olhStep{unlinks("v1", tagP), links("v1", tagQ)},
				map[uint64][]rgwcls.OLHLogEntry{6: {unlink(tagP), removal("v1", tagP)}, 7: {link("v1", tagQ)}}, []string(nil), "v1"),
			Entry("its link after the unlink that promoted another drops it",
				[]olhStep{links("v0", "").at(4), links("v1", "").at(5)}, []olhStep{unlinks("v1", tagP), links("v1", tagQ)},
				map[uint64][]rgwcls.OLHLogEntry{6: {link("v0", tagP), removal("v1", tagP)}, 7: {link("v1", tagQ)}}, []string(nil), "v1"),
			// No writer in rgw-go's scope leaves this log, only a radosgw's sync or
			// a system request (olhStep.at), whose link of v1 has v2's epoch.
			Entry("its link at an epoch the replay does not take, an apply of it not yet trimmed, drops it",
				[]olhStep{links("v2", "").at(2), links("v3", "").at(3)}, []olhStep{unlinks("v2", tagP), links("v2", tagQ), links("v1", "r").at(5)},
				map[uint64][]rgwcls.OLHLogEntry{4: {removal("v2", tagP)}, 5: {link("v2", tagQ), link("v1", "r")}}, []string(nil), "v1"),
			Entry("its link before it keeps it",
				[]olhStep{links("v1", "").at(5)}, []olhStep{links("v0", tagQ), unlinks("v0", tagP)},
				map[uint64][]rgwcls.OLHLogEntry{6: {link("v0", tagQ)}, 7: {link("v1", tagP), removal("v0", tagP)}}, []string{"v0"}, "v1"),
			Entry("a second removal after its link stays",
				[]olhStep{links("v0", "").at(4), links("v1", "").at(5)}, []olhStep{unlinks("v0", tagP), links("v0", tagQ), unlinks("v0", "r")},
				map[uint64][]rgwcls.OLHLogEntry{6: {removal("v0", tagP)}, 7: {link("v0", tagQ)}, 8: {link("v1", "r"), removal("v0", "r")}}, []string{"v0"}, "v1"),
			Entry("another version's link keeps it",
				[]olhStep{links("v0", "").at(4), links("v1", "").at(5)}, []olhStep{unlinks("v0", tagP), links("v2", tagQ)},
				map[uint64][]rgwcls.OLHLogEntry{6: {removal("v0", tagP)}, 7: {link("v2", tagQ)}}, []string{"v0"}, "v2"),
			Entry("the null version's link keeps it",
				[]olhStep{links("v0", "").at(4), links("v1", "").at(5)}, []olhStep{unlinks("v0", tagP), puts("", tagQ)},
				map[uint64][]rgwcls.OLHLogEntry{6: {removal("v0", tagP)}, 7: {link("", tagQ)}}, []string{"v0"}, ""),
		)

		It("keeps a removal of a named version that a later delete marker's link of the same instance follows", func(ctx SpecContext) {
			olhHead("5", info("v1", false), nil)
			// No writer leaves this log, since each delete marker gets an
			// instance of its own: the spec links one under v0's, over whose data
			// the class logs one more removal.
			idx.past(ctx, links("v0", "").at(4), links("v1", "").at(5))
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{6: {removal("v0", tagP)}, 7: {marker("v0", tagQ), removal("v0", tagQ)}}, unlinks("v0", tagP), marks("v0", tagQ))
			_, err := replay(ctx, state(), "", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(idx.methods()).To(Equal([]string{"removeInstance", "removeInstance", "trimLog"}))
			Expect(idx.removals()).To(Equal([]string{"v0", "v0"}))
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("v0", true)))
		})

		It("drops the writer's own guarded removal of a named version that a later link of it follows", func(ctx SpecContext) {
			olhHead("5", info("v1", false), nil)
			idx.past(ctx, links("v0", "").at(4), links("v1", "").at(5))
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{6: {removal("v0", tagP)}, 7: {link("v0", tagQ)}}, unlinks("v0", tagP), links("v0", tagQ))
			last, err := replay(ctx, state(), tagP, []byte("tx-own\x00"))
			Expect(err).NotTo(HaveOccurred())
			Expect(last).To(BeEquivalentTo(7))
			Expect(idx.methods()).To(Equal([]string{"trimLog"}))
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("v0", false)))
		})

		It("passes no tag guard without the writer's expected tag", func(ctx SpecContext) {
			olhHead("2", info("v2", false), nil)
			idx.past(ctx, links("v1", "").at(1), links("v2", "").at(2))
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {removal("v1", tagP)}}, unlinks("v1", tagP))
			idx.change("v1", meta.AttrIDTag, []byte("another write's"))
			_, err := replay(ctx, state(), tagP, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(idx.asked()[0].Guard).To(BeEquivalentTo("another write's"), "the tag the version has, whichever that is")
			Expect(idx.stored("v1")).To(BeFalse(), "the version")
		})

		It("goes on past an instance already gone", func(ctx SpecContext) {
			olhHead("2", info("v2", false), nil)
			idx.past(ctx, links("v1", "").at(1), links("v2", "").at(2))
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {removal("v1", tagP)}}, unlinks("v1", tagP))
			st := state()
			log := idx.read(ctx, s, st)
			idx.meanwhile(func() { stopped(ctx, st, log) })
			Expect(idx.stored("v1")).To(BeFalse(), "the version")
			n := nWrites()
			_, err := s.ApplyOLHLogForTest(ctx, idx.index(s), st, log, "", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(nWrites()).To(Equal(n + 1))
			Expect(idx.methods()).To(Equal([]string{"removeInstance", "trimLog"}))
		})

		It("stops at a removal that fails otherwise, before the head op", func(ctx SpecContext) {
			olhHead("2", info("v2", false), nil)
			idx.past(ctx, links("v1", "").at(1), links("v2", "").at(2), links("v9", "").at(1))
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {removal("v1", tagP)}, 4: {removal("v9", tagQ)}}, unlinks("v1", tagP), unlinks("v9", tagQ))
			c.On(cephtap.Reads, cephtap.Object(idx.oid("v1"))).Refuse(cephtap.EIO)
			_, err := replay(ctx, state(), "", nil)
			Expect(errnoOf(err)).To(Equal(syscall.EIO), "%v", err)
			Expect(nWrites()).To(BeZero())
			Expect(idx.methods()).To(Equal([]string{"removeInstance"}))
			Expect(idx.stored("v9")).To(BeTrue(), "the version whose removal follows")
		})

		// clearing is the log of the unlink of v1, the key's only version,
		// under tagP.
		clearing := func() map[uint64][]rgwcls.OLHLogEntry {
			return map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP), removal("v1", tagP)}}
		}
		// joins has another writer's init land while the replay looks at v1 to
		// remove it, so its pending attr refuses the clear after the head op.
		joins := func(more func()) {
			c.On(cephtap.Reads, cephtap.Object(idx.oid("v1"))).Before(func(context.Context, cephtap.Op) {
				setAttr(meta.AttrOLHPendingPrefix+tagQ, pendingAt(now))
				idx.meanwhile(more)
			}).Send()
		}
		// another is a writer that finds the key without a head: its init makes
		// one under a new OLH tag, and with link its link of v9 lands.
		another := func(ctx context.Context, link bool) {
			GinkgoHelper()
			Expect(head()).To(BeNil())
			st := state()
			opTag, _, err := s.OLHInitModificationForTest(ctx, st, nil)
			Expect(err).NotTo(HaveOccurred())
			if link {
				idx.tag = string(st.Attrs[meta.AttrOLHIDTag])
				idx.run(ctx, links("v9", opTag))
			}
		}
		// overtaken has another replay carry out the clear between this one's
		// head op and its own clear, and then another writer make the key a
		// head.
		overtaken := func(link bool) {
			c.On(cephtap.Writes, cephtap.Object(oid), cephtap.Calls("obj_check_attrs_prefix")).Before(func(ctx context.Context, _ cephtap.Op) {
				idx.meanwhile(func() {
					Expect(s.ClearOLHHeadForTest(ctx, idx.index(s), state(), 3)).To(Succeed())
					another(ctx, link)
				})
			}).Send()
		}
		trims := func() cephtap.Pick { return c.On(cephtap.Writes, cephtap.Calls("bucket_trim_olh_log")) }
		clears := func() cephtap.Pick { return c.On(cephtap.Writes, cephtap.Calls("bucket_clear_olh")) }

		Describe("a removal its expected write tag refuses", func() {
			// The write tag of v1 is not the one its writer expects, or stops
			// being so before the removal.
			const ownTag = "tx-own\x00"
			own := func() []byte { return []byte(ownTag) }

			DescribeTable("is passed over: the replay lands, then reports the refusal",
				func(ctx SpecContext, others, steps []olhStep, log map[uint64][]rgwcls.OLHLogEntry, last uint64, after []string, gone bool) {
					olhHead("2", info("v1", false), withPending(tagP))
					idx.past(ctx, append(others, v1())...)
					idx.logs(ctx, log, steps...)
					// Another write changes v1 once the replay has read its head, so
					// that the tag the writer expects goes out and is refused.
					idx.change("v1", meta.AttrIDTag, own())
					c.On(cephtap.Writes, cephtap.Object(idx.oid("v1"))).Before(func(context.Context, cephtap.Op) {
						idx.change("v1", meta.AttrIDTag, []byte("another"))
					}).Send()
					got, err := replay(ctx, state(), tagP, own())
					Expect(err).To(MatchError(driver.ErrRemovalRefused))
					Expect(got).To(Equal(last), "the replay completed")
					Expect(idx.methods()).To(Equal(after), "the removals after the refused one still run")
					Expect(idx.asked()[0].Guard).To(Equal(own()))
					Expect(idx.stored("v1")).To(BeTrue(), "the version")
					if gone {
						Expect(head()).To(BeNil())
						return
					}
					Expect(idx.stored("v9")).To(BeFalse(), "the version whose removal follows")
					Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte(strconv.FormatUint(last, 10))))
					Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("v2", false)))
					Expect(head().Xattrs).NotTo(HaveKey(meta.AttrOLHPendingPrefix+tagP), "its pending attr goes, so no later replay meets the entry")
				},
				Entry("then trims the log",
					[]olhStep{links("v2", "").at(1), links("v9", "").at(1)}, []olhStep{unlinks("v1", tagP), unlinks("v9", tagQ)},
					map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagP), removal("v1", tagP)}, 4: {removal("v9", tagQ)}}, uint64(4),
					[]string{"removeInstance", "removeInstance", "recordUnlisted", "trimLog", "pruneUnlisted"}, false),
				Entry("then clears a versionless OLH",
					nil, []olhStep{unlinks("v1", tagP)}, clearing(), uint64(3),
					[]string{"removeInstance", "recordUnlisted", "clear", "pruneUnlisted"}, true),
			)

			It("reports a head op that fails instead, leaving the entry for the retry, and names the version it refused", func(ctx SpecContext) {
				olhHead("2", info("v2", false), withPending(tagP))
				idx.past(ctx, links("v1", "").at(1), links("v2", "").at(2))
				log := map[uint64][]rgwcls.OLHLogEntry{3: {removal("v1", tagP)}}
				idx.logs(ctx, log, unlinks("v1", tagP))
				st := state()
				read := idx.read(ctx, s, st)
				setAttr(meta.AttrOLHVer, []byte("4"))
				_, refused, err := s.ApplyOLHLogRefusedForTest(ctx, idx.index(s), st, read, tagP, own())
				Expect(err).To(MatchError(radosclient.ErrCanceled))
				Expect(errors.Is(err, driver.ErrRemovalRefused)).To(BeFalse(), "the replay did not land, so its retry meets the entry again")
				Expect(head().Xattrs).To(HaveKey(meta.AttrOLHPendingPrefix + tagP))
				Expect(idx.log()).To(Equal(log))
				Expect(refused).To(HaveLen(1))
				Expect(refused[0].Instance).To(Equal("v1"), "the refusal its writer answers whatever its later passes read")
			})

			DescribeTable("reports a failed trim or index clear together with the refusal, which is then not final",
				func(ctx SpecContext, past []olhStep, log map[uint64][]rgwcls.OLHLogEntry, fails func() cephtap.Pick) {
					olhHead("2", info("v1", false), nil)
					idx.past(ctx, past...)
					idx.logs(ctx, log, unlinks("v1", tagP))
					fails().Refuse(cephtap.EIO)
					last, err := replay(ctx, state(), tagP, own())
					Expect(errnoOf(err)).To(Equal(syscall.EIO), "%v", err)
					Expect(err).To(MatchError(driver.ErrRemovalRefused))
					Expect(last).To(BeEquivalentTo(3), "the head op landed")
				},
				Entry("the trim", []olhStep{links("v1", "").at(1), links("v2", "").at(2)},
					map[uint64][]rgwcls.OLHLogEntry{3: {removal("v1", tagP)}}, func() cephtap.Pick { return trims() }),
				Entry("the index clear", []olhStep{v1()}, clearing(), func() cephtap.Pick { return clears() }),
			)

			Describe("when another writer's init refuses the clear", func() {
				BeforeEach(func(ctx SpecContext) {
					olhHead("2", info("v1", false), withPending(tagP))
					idx.past(ctx, v1())
					idx.logs(ctx, clearing(), unlinks("v1", tagP))
				})

				It("trims the log to the last epoch, which the head op holds", func(ctx SpecContext) {
					joins(func() {})
					last, err := replay(ctx, state(), tagP, own())
					Expect(err).To(MatchError(driver.ErrRemovalRefused))
					Expect(errors.Is(err, radosclient.ErrCanceled)).To(BeFalse(), "the clear another writer refused is not the caller's")
					Expect(last).To(BeEquivalentTo(3))
					Expect(idx.methods()).To(Equal([]string{"removeInstance", "recordUnlisted", "trimLog", "pruneUnlisted"}), "the clear's head removal was refused, so the index clear never ran")
					Expect(idx.asked()[2].Ver).To(BeEquivalentTo(3))
					Expect(idx.log()).To(BeEmpty())
					Expect(head()).NotTo(BeNil(), "the other writer's pending attr kept the head")
					Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("3")))
					Expect(head().Xattrs).NotTo(HaveKey(meta.AttrOLHPendingPrefix + tagP))
					Expect(head().Xattrs).To(HaveKey(meta.AttrOLHPendingPrefix + tagQ))
				})

				It("leaves the refused version to the other writer's replay that follows", func(ctx SpecContext) {
					joins(func() { idx.run(ctx, links("v2", tagQ)) })
					_, err := replay(ctx, state(), tagP, own())
					Expect(err).To(MatchError(driver.ErrRemovalRefused))
					last, err := replay(ctx, state(), tagQ, nil)
					Expect(err).NotTo(HaveOccurred())
					Expect(last).To(BeEquivalentTo(4))
					Expect(idx.methods()).To(Equal([]string{"trimLog"}), "the refused removal left the log with the trim, so nothing removes the version")
					Expect(idx.stored("v1")).To(BeTrue(), "the version")
					Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("v2", false)))
					Expect(head().Xattrs).NotTo(HaveKey(HavePrefix(meta.AttrOLHPendingPrefix)))
				})
			})

			DescribeTable("takes a trim the class refuses for another OLH tag as final only once the writer's entries are gone",
				func(ctx SpecContext, stage func(), final bool) {
					olhHead("2", info("v1", false), withPending(tagP))
					idx.past(ctx, v1())
					idx.logs(ctx, clearing(), unlinks("v1", tagP))
					stage()
					last, err := replay(ctx, state(), tagP, own())
					Expect(last).To(BeEquivalentTo(3))
					Expect(err).To(MatchError(driver.ErrRemovalRefused))
					Expect(errors.Is(err, radosclient.ErrCanceled)).To(BeFalse())
					_, retry := driver.UnfinishedOLHTail(err)
					Expect(retry).To(BeFalse(), "running the tail again cannot restore the writer's tag")
					Expect(errors.Is(err, driver.ErrRefusalUnsettled)).To(Equal(!final))
					ms := idx.methods()
					Expect(ms[len(ms)-3:]).To(Equal([]string{"trimLog", "getOLH", "pruneUnlisted"}))
					Expect(head().Xattrs).NotTo(HaveKeyWithValue(meta.AttrOLHIDTag, []byte(olhTag)), "the head the replay read is gone")
				},
				Entry("the OLH entry gone: final", func() { overtaken(false) }, true),
				Entry("the entry re-tagged, its pending log without the writer's entries: final", func() { overtaken(true) }, true),
				Entry("the writer's head removal landed, another writer re-linked under fresh tags keeping the log, "+
					"and the clear and trim answered ECANCELED: not final, not retried",
					func() {
						clears().Before(func(ctx context.Context, _ cephtap.Op) {
							idx.meanwhile(func() { another(ctx, true) })
						}).Send()
					}, false),
			)

			It("stops the replay when the removal carried no expected tag", func(ctx SpecContext) {
				olhHead("2", info("v2", false), nil)
				idx.past(ctx, links("v1", "").at(1), links("v2", "").at(2))
				idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {removal("v1", tagQ)}}, unlinks("v1", tagQ))
				c.On(cephtap.Writes, cephtap.Object(idx.oid("v1"))).Before(func(context.Context, cephtap.Op) {
					idx.change("v1", meta.AttrIDTag, []byte("another"))
				}).Send()
				_, err := replay(ctx, state(), tagP, own())
				Expect(err).To(MatchError(radosclient.ErrCanceled))
				Expect(err).NotTo(MatchError(driver.ErrRemovalRefused))
				Expect(nWrites()).To(BeZero(), "only a removal guarded on the expected tag can be refused and passed over")
				Expect(idx.stored("v1")).To(BeTrue(), "the version")
			})
		})

		Describe("the tail after the head op", func() {
			// The expected write tag, which v1's is not.
			const ownTag = "tx-own\x00"
			marker := func() olhStep { return marks("dm", "").at(2) }

			DescribeTable("returns the last epoch the landed head op wrote, and names the step left, when the tail fails",
				func(ctx SpecContext, current, step olhStep, log map[uint64][]rgwcls.OLHLogEntry, set func(), want driver.OLHTail) {
					olhHead("2", info(current.instance, current.marker), withPending(tagP))
					idx.past(ctx, current)
					idx.logs(ctx, log, step)
					set()
					var expect []byte
					if want.Keep {
						expect = []byte(ownTag)
					}
					last, err := replay(ctx, state(), tagP, expect)
					Expect(errnoOf(err)).To(Equal(syscall.EIO), "%v", err)
					Expect(last).To(BeEquivalentTo(3))
					tail, ok := driver.UnfinishedOLHTail(err)
					Expect(ok).To(BeTrue(), "the error names the tail left")
					Expect(tail).To(Equal(want))
					Expect(errors.Is(err, driver.ErrRemovalRefused)).To(Equal(want.Keep), "a pending refusal comes with it, not final")
				},
				Entry("a trim that fails", v1(), links("v2", tagP),
					map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagP)}},
					func() { trims().Refuse(cephtap.EIO) }, driver.OLHTail{Last: 3, OpTag: tagP}),
				Entry("an index clear that fails", marker(), unlinks("dm", tagP),
					map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP)}},
					func() { clears().Refuse(cephtap.EIO) }, driver.OLHTail{Last: 3, Clear: true, OpTag: tagP}),
				Entry("an index clear that fails with a refusal pending", v1(), unlinks("v1", tagP), clearing(),
					func() { clears().Refuse(cephtap.EIO) }, driver.OLHTail{Last: 3, Clear: true, Keep: true, OpTag: tagP}),
				Entry("the trim after a clear another writer refused, which fails", v1(), unlinks("v1", tagP), clearing(),
					func() {
						joins(func() {})
						trims().Refuse(cephtap.EIO)
					}, driver.OLHTail{Last: 3, Keep: true, OpTag: tagP}),
				Entry("the check of the OLH entry after the class refused that trim, which fails", v1(), unlinks("v1", tagP), clearing(),
					func() {
						overtaken(true)
						trims().After(func(context.Context, cephtap.Op) {
							c.On(cephtap.Reads, cephtap.Object(idx.shard), cephtap.Calls("bi_get")).Refuse(cephtap.EIO)
						}).Send()
					}, driver.OLHTail{Last: 3, Keep: true, OpTag: tagP}),
			)

			DescribeTable("finishes when the step the error names runs again",
				func(ctx SpecContext, current, step olhStep, log map[uint64][]rgwcls.OLHLogEntry, fails func() cephtap.Pick, after string, trims bool) {
					olhHead("2", info(current.instance, current.marker), withPending(tagP))
					idx.past(ctx, current)
					idx.logs(ctx, log, step)
					fails().Refuse(cephtap.EIO)
					st := state()
					_, err := replay(ctx, st, tagP, nil)
					tail, ok := driver.UnfinishedOLHTail(err)
					Expect(ok).To(BeTrue())
					idx.reset()
					Expect(s.FinishOLHLogForTest(ctx, idx.index(s), st, tail)).To(Succeed())
					Expect(idx.methods()).To(Equal([]string{after}))
					if trims {
						Expect(idx.log()).To(BeEmpty(), "the trim reached the last epoch")
						return
					}
					_, there := idx.entry()
					Expect(there).To(BeFalse(), "the index's OLH entry")
				},
				Entry("a trim", v1(), links("v2", tagP), map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagP)}},
					func() cephtap.Pick { return trims() }, "trimLog", true),
				Entry("an index clear", marker(), unlinks("dm", tagP), map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP)}},
					func() cephtap.Pick { return clears() }, "clear", false),
			)

			DescribeTable("runs the trim after a clear another writer refused only while a refusal is pending",
				func(ctx SpecContext, keep bool, after []string) {
					olhHead("3", info("v1", false), withPending(tagQ))
					idx.past(ctx, v1())
					idx.logs(ctx, clearing(), unlinks("v1", tagP))
					idx.reset()
					Expect(s.FinishOLHLogForTest(ctx, idx.index(s), state(), driver.OLHTail{Last: 3, Clear: true, Keep: keep, OpTag: tagP})).To(Succeed())
					Expect(idx.methods()).To(Equal(after))
					Expect(head()).NotTo(BeNil(), "the other writer's pending attr kept the head")
				},
				Entry("with a refusal pending, the trim", true, []string{"trimLog"}),
				Entry("without one, nothing, as radosgw's replay", false, []string{}),
			)
		})

		It("replays onto the head init made for a fresh key, keeping init's mtime", func(ctx SpecContext) {
			st := state()
			opTag, ver, err := s.OLHInitModificationForTest(ctx, st, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(ver).To(BeNil())
			created := head().Mtime
			Expect(created).To(BeTemporally("~", time.Now(), time.Minute), "the create took the OSD's clock")
			Expect(st.Attrs).NotTo(HaveKey(meta.AttrOLHVer), "the state holds no olh.ver, where the head stores an empty one")

			idx.tag = string(st.Attrs[meta.AttrOLHIDTag])
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{2: {link("v1", opTag)}}, links("v1", opTag))
			last, err := replay(ctx, st, opTag, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(last).To(BeEquivalentTo(2))
			w := writes()[1]
			Expect(w.Steps()[:2]).To(Equal([]radosclient.Step{
				&radosclient.CmpXattrStep{Name: meta.AttrOLHIDTag, Op: radosclient.CmpEQ, Value: st.Attrs[meta.AttrOLHIDTag]},
				&radosclient.CmpXattrStep{Name: meta.AttrOLHVer, Op: radosclient.CmpEQ},
			}), "an absent olh.ver compares equal to the stored empty one")
			mt, ok := w.Mtime()
			Expect([]any{mt.IsZero(), ok}).To(Equal([]any{true, true}), "the zero mtime the state read")
			h := head()
			Expect(h.Mtime).To(Equal(created), "a zero mtime keeps the stored one")
			Expect(h.Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("2")))
			Expect(h.Xattrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("v1", false)))
			Expect(h.Xattrs).NotTo(HaveKey(HavePrefix(meta.AttrOLHPendingPrefix)))
			Expect(idx.methods()).To(Equal([]string{"trimLog"}))
		})

		It("fails as EIO on an op it does not know, before anything is written", func(ctx SpecContext) {
			olhHead("2", info("v1", false), nil)
			bad := rgwcls.OLHLogEntry{Op: rgwcls.OLHOpUnknown, OpTag: tagP}
			idx.past(ctx, v1())
			// No writer leaves this log: written directly.
			idx.damage(map[uint64][]rgwcls.OLHLogEntry{3: {removal("v1", tagP), bad}})
			_, err := replay(ctx, state(), "", nil)
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(nWrites()).To(BeZero())
			Expect(idx.asked()).To(BeEmpty())
		})

		It("fails as EIO when olh.info does not decode", func(ctx SpecContext) {
			// No writer leaves this olh.info: written directly.
			olhHead("2", []byte{1}, nil)
			idx.past(ctx, v1())
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", tagP)}}, links("v2", tagP))
			_, err := replay(ctx, state(), "", nil)
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(nWrites()).To(BeZero())
		})

		It("unescapes the index name of the version it links", func(ctx SpecContext) {
			key := meta.ObjKey{Name: "_u"}
			idx = newOLHLog(c, s, rec, key.Name)
			st := &op.ObjectState{Bucket: rec, Key: key}
			opTag, _, err := s.OLHInitModificationForTest(ctx, st, nil)
			Expect(err).NotTo(HaveOccurred())
			idx.tag = string(st.Attrs[meta.AttrOLHIDTag])
			e := link("v2", opTag)
			e.Key.Name = "__u"
			idx.logs(ctx, map[uint64][]rgwcls.OLHLogEntry{2: {e}}, links("v2", opTag))
			_, err = replay(ctx, st, opTag, nil)
			Expect(err).NotTo(HaveOccurred())
			got := meta.DecodeOLHInfo(denc.NewDecoder(c.Object(testDataPool, "", olhHeadOID(key)).Xattrs[meta.AttrOLHInfo]))
			Expect(got.Target.Key).To(Equal(meta.ObjKey{Name: "_u", Instance: "v2"}))
		})

		It("leaves the log to the next replay when another writer's pending attr refuses the clear, as radosgw's replay does", func(ctx SpecContext) {
			olhHead("2", info("dm", true), withPending(tagP, tagQ))
			idx.past(ctx, marks("dm", "").at(2))
			log := map[uint64][]rgwcls.OLHLogEntry{3: {unlink(tagP)}}
			idx.logs(ctx, log, unlinks("dm", tagP))
			last, err := replay(ctx, state(), tagP, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(last).To(BeEquivalentTo(3))
			Expect(idx.asked()).To(BeEmpty(), "neither the index clear nor a trim")
			Expect(idx.log()).To(Equal(log))
			Expect(head()).NotTo(BeNil())
			Expect(head().Xattrs).To(HaveKey(meta.AttrOLHPendingPrefix + tagQ))
		})

		DescribeTable("tolerates ECANCELED from the trim and the clear",
			func(ctx SpecContext, current, step olhStep, log map[uint64][]rgwcls.OLHLogEntry, tail func() cephtap.Pick, meanwhile func(ctx context.Context), then ...olhStep) {
				olhHead("2", info(current.instance, current.marker), nil)
				idx.past(ctx, current)
				idx.logs(ctx, log, step)
				// Another writer gives the key a new OLH just before the tail.
				answered := tail().Before(func(ctx context.Context, _ cephtap.Op) { meanwhile(ctx) }).Send()
				_, err := replay(ctx, state(), "", nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(answered.Ops()[0].Err).To(MatchError(radosclient.ErrCanceled))
				// The new OLH's replay ends in the same tail, which fails.
				idx.run(ctx, then...)
				tail().Refuse(cephtap.EIO)
				_, err = replay(ctx, state(), "", nil)
				Expect(errnoOf(err)).To(Equal(syscall.EIO), "%v", err)
			},
			Entry("trim", v1(), links("v2", "t"), map[uint64][]rgwcls.OLHLogEntry{3: {link("v2", "t")}}, func() cephtap.Pick { return trims() },
				func(ctx context.Context) {
					idx.run(ctx, unlinks("v2", "r"), unlinks("v1", "s"))
					_, err := replay(ctx, state(), "", nil)
					Expect(err).NotTo(HaveOccurred())
					another(ctx, true)
				}),
			Entry("clear", marks("dm", "").at(2), unlinks("dm", "t"), map[uint64][]rgwcls.OLHLogEntry{3: {unlink("t")}}, func() cephtap.Pick { return clears() },
				func(ctx context.Context) { another(ctx, true) }, unlinks("v9", "u")),
		)
	})

	Describe("clearOLHHead", func() {
		var (
			idx *olhLog
			old string
		)
		// clearing is the clear of the head st at olh.ver 10, the epoch of the
		// unlink that left the key no version.
		clearing := func(ctx context.Context, st *op.ObjectState) error {
			return s.ClearOLHHeadForTest(ctx, idx.index(s), st, 10)
		}
		// left checks that nothing was asked of the index, whose OLH entry stays.
		left := func() {
			GinkgoHelper()
			Expect(idx.asked()).To(BeEmpty())
			_, there := idx.entry()
			Expect(there).To(BeTrue(), "the index's OLH entry")
		}
		BeforeEach(func(ctx SpecContext) {
			idx = newOLHLog(c, s, rec, "k")
			idx.past(ctx, marks("dm", "").at(9))
			idx.run(ctx, unlinks("dm", "t"))
			idx.reset()
			old = pending(time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC), "aaaaaaaaaaaaaaaa")
		})

		It("expires pending attrs, removes the head under its guards, then clears the index", func(ctx SpecContext) {
			olhHead("10", info("v1", false), map[string][]byte{old: pendingAt(now.Add(-3 * time.Hour))})
			st := state()
			Expect(clearing(ctx, st)).To(Succeed())
			ws := writes()
			Expect(ws).To(HaveLen(2))
			Expect(ws[0].Steps()).To(Equal([]radosclient.Step{tagGuard(), &radosclient.RmXattrStep{Name: old}}))
			rm := ws[1]
			steps := rm.Steps()
			Expect(steps).To(HaveLen(5))
			Expect(steps[:2]).To(Equal([]radosclient.Step{
				tagGuard(),
				&radosclient.CmpXattrStep{Name: meta.AttrOLHVer, Op: radosclient.CmpEQ, Value: []byte("10")},
			}))
			Expect(execIn(rm, 2, "obj_check_attrs_prefix", rgwcls.DecodeCheckAttrsPrefixOp)).To(Equal(rgwcls.CheckAttrsPrefixOp{CheckPrefix: meta.AttrOLHPendingPrefix, FailIfExist: true}))
			Expect(steps[3]).To(Equal(&radosclient.CmpXattrStep{Name: meta.AttrIDTag, Op: radosclient.CmpEQ, Value: st.Attrs[meta.AttrIDTag]}))
			Expect(steps[4]).To(Equal(&radosclient.RemoveStep{}))
			Expect(head()).To(BeNil())
			Expect(idx.methods()).To(Equal([]string{"clear"}))
			Expect(idx.asked()[0].Key).To(Equal(st.Key))
			Expect(idx.asked()[0].Tag).To(Equal(olhTag), "under the tag of the head read")
			Expect(idx.asked()[0].Writes).To(Equal(2), "after the head's removal")
			_, there := idx.entry()
			Expect(there).To(BeFalse(), "the index's OLH entry")
		})

		DescribeTable("is ECANCELED, keeping the head and the index, when",
			func(ctx SpecContext, stage func()) {
				olhHead("10", info("v1", false), nil)
				st := state()
				stage()
				Expect(clearing(ctx, st)).To(MatchError(radosclient.ErrCanceled))
				Expect(head()).NotTo(BeNil())
				left()
			},
			Entry("a pending attr remains", func() { setAttr(meta.AttrOLHPendingPrefix+"x", pendingAt(now)) }),
			Entry("olh.ver moved", func() { setAttr(meta.AttrOLHVer, []byte("11")) }),
			Entry("the OLH tag changed", func() { setAttr(meta.AttrOLHIDTag, []byte("another")) }),
			Entry("the write tag changed", func() { setAttr(meta.AttrIDTag, []byte("another")) }),
		)

		It("clears the index of a head already gone", func(ctx SpecContext) {
			olhHead("10", info("v1", false), nil)
			st := state()
			c.Remove(testDataPool, "", oid)
			Expect(clearing(ctx, st)).To(Succeed())
			Expect(idx.methods()).To(Equal([]string{"clear"}))
			_, there := idx.entry()
			Expect(there).To(BeFalse(), "the index's OLH entry")
		})

		DescribeTable("is ECANCELED, leaving the index, after a removal that failed or may have landed",
			func(ctx SpecContext, errno syscall.Errno) {
				olhHead("10", info("v1", false), nil)
				st := state()
				c.FailNextWrite(testDataPool, "", oid, errno)
				err := clearing(ctx, st)
				Expect(err).To(MatchError(radosclient.ErrCanceled))
				var re *radosclient.Error
				Expect(errors.As(err, &re)).To(BeTrue(), "the removal's own failure")
				Expect(re.Errno).To(BeEquivalentTo(errno))
				left()
			},
			Entry("an I/O error", syscall.EIO),
			Entry("an op past its deadline", syscall.ETIMEDOUT),
		)

		It("returns the index clear's failure", func(ctx SpecContext) {
			olhHead("10", info("v1", false), nil)
			c.On(cephtap.Writes, cephtap.Calls("bucket_clear_olh")).Refuse(cephtap.EIO)
			err := clearing(ctx, state())
			Expect(errnoOf(err)).To(Equal(syscall.EIO), "%v", err)
		})

		It("returns a failed expiry before the removal", func(ctx SpecContext) {
			olhHead("10", info("v1", false), map[string][]byte{old: pendingAt(now.Add(-3 * time.Hour))})
			c.FailNextWrite(testDataPool, "", oid, syscall.EIO)
			Expect(clearing(ctx, state())).NotTo(Succeed())
			Expect(nWrites()).To(Equal(1))
			left()
		})
	})

	Describe("repairOLH", func() {
		// The index's OLH entry has another tag than the head, which a key has
		// that lost its head: its next write makes one under a new tag
		// (docs/ceph-upstream-bugs.md, on the link of radosgw's that "removes an
		// OLH head the index still names").
		const indexTag = "indextag"
		var idx *olhLog
		BeforeEach(func() {
			idx = newOLHLog(c, s, rec, "k")
			idx.tag = indexTag
		})
		repair := func(ctx context.Context, st *op.ObjectState) error {
			idx.reset()
			return s.RepairOLHForTest(ctx, idx.index(s), st)
		}

		It("rewrites olh.idtag and olh.info from the index's OLH entry under the old tag's guard", func(ctx SpecContext) {
			olhHead("5", info("v1", false), nil)
			st := state()
			idx.run(ctx, links("v1", "").at(5), marks("v2", ""))
			Expect(repair(ctx, st)).To(Succeed())
			Expect(idx.methods()).To(Equal([]string{"getOLH"}))
			Expect(idx.asked()[0].Key).To(Equal(st.Key), "all that the read takes of a head")
			Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrOLHIDTag, []byte(indexTag)), "the head given carries both")
			Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrOLHInfo, info("v2", true)))
			w := writes()[0]
			Expect(w.Steps()).To(Equal([]radosclient.Step{
				tagGuard(),
				&radosclient.SetXattrStep{Name: meta.AttrOLHIDTag, Value: []byte(indexTag)},
				&radosclient.SetXattrStep{Name: meta.AttrOLHInfo, Value: info("v2", true)},
			}))
			keepsMtime(w)
			Expect(head().Mtime).To(Equal(mtime))
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("5")), "olh.ver is not touched")
		})

		It("keeps the mtime of a null write landing between its read and the rewrite", func(ctx SpecContext) {
			olhHead("5", info("", false), nil)
			idx.run(ctx, links("", "").at(6))
			st := state()
			later := nullWrite()
			Expect(repair(ctx, st)).To(Succeed(), "the null write keeps the OLH tag, which is all the rewrite guards")
			Expect(head().Mtime).To(Equal(later), "the null write's mtime, not the one the repair read")
		})

		It("writes nothing when the tags already agree", func(ctx SpecContext) {
			olhHead("5", info("v1", false), nil)
			idx.tag = olhTag
			idx.run(ctx, links("v1", "").at(5))
			Expect(repair(ctx, state())).To(Succeed())
			Expect(nWrites()).To(BeZero())
		})

		It("returns the index read's failure", func(ctx SpecContext) {
			olhHead("5", info("v1", false), nil)
			// The key has no OLH entry.
			Expect(repair(ctx, state())).To(MatchError(radosclient.ErrNotFound))
			Expect(nWrites()).To(BeZero())
		})

		It("is ECANCELED when the head's tag changed since it was read", func(ctx SpecContext) {
			olhHead("5", info("v1", false), nil)
			st := state()
			setAttr(meta.AttrOLHIDTag, []byte("another"))
			idx.run(ctx, links("v1", "").at(5))
			Expect(repair(ctx, st)).To(MatchError(radosclient.ErrCanceled))
			Expect(head().Xattrs).To(HaveKeyWithValue(meta.AttrOLHIDTag, []byte("another")))
		})
	})
})
