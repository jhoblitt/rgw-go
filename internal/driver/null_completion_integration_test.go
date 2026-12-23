//go:build integration

package driver_test

import (
	"context"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// lateDelCluster is a cluster on which, while instead is set, the first DEL
// completion of a null version waits for instead to run.
type lateDelCluster struct {
	radosclient.Cluster
	instead atomic.Pointer[func()]
}

func (c *lateDelCluster) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := c.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return &lateDelPool{Pool: p, c: c}, nil
}

type lateDelPool struct {
	radosclient.Pool
	c *lateDelCluster
}

func (p *lateDelPool) Write(ctx context.Context, oid string, o *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	for _, st := range o.Steps() {
		e, ok := st.(*radosclient.ExecStep)
		if !ok || e.Method != "bucket_complete_op" {
			continue
		}
		if c := rgwcls.DecodeCompleteOp(denc.NewDecoder(e.In)); c.Op == rgwcls.OpDel && c.Key.Instance == "" {
			if fn := p.c.instead.Swap(nil); fn != nil {
				(*fn)()
			}
		}
	}
	return p.Pool.Write(ctx, oid, o, flags)
}

// The class on the OSDs puts the entry's epoch back here, by the cancel of a
// refused second replay, and takes the late DEL that follows
// (docs/ceph-upstream-bugs.md, "cls_rgw complete_op writes a stale epoch back
// when it cancels").
var _ = Describe("a null write between two replays of one removal, on a cluster", Label("integration"), func() {
	DescribeTable("keeps its index entry under rgw-go's late completion, and not under one that compares nothing",
		func(ctx SpecContext, name string, compared bool) {
			conf := cephtest.Conf()
			var site struct{ Realm, ZoneGroup, Zone string }
			cephtest.ReadManifest(conf, &site)
			raw, err := goceph.Connect(ctx, goceph.Config{ConfigFile: conf, Args: []string{
				"--rgw-realm=" + site.Realm, "--rgw-zonegroup=" + site.ZoneGroup, "--rgw-zone=" + site.Zone,
			}})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(raw.Close()).To(Succeed()) })
			c := &lateDelCluster{Cluster: raw}
			s, err := driver.Open(ctx, c, cephconf.NewOptions(raw), driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })

			user := &op.UserRecord{Info: meta.NewUserInfo()}
			user.Info.UserID, user.Info.DisplayName = meta.UserID{ID: name}, "null"
			Expect(s.PutUser(ctx, user, op.PutUserOptions{})).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				u, uerr := s.GetUser(ctx, user.Info.UserID)
				Expect(uerr).NotTo(HaveOccurred())
				Expect(s.RemoveUser(ctx, u)).To(Succeed())
			})
			owner := meta.UserOwner(user.Info.UserID)
			zg := s.ZoneGroup()
			attrs := map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(owner, "null"))}
			rec, err := s.CreateBucket(ctx, op.CreateBucketParams{
				Name: name, Owner: owner, Zonegroup: zg.ID, Placement: zg.DefaultPlacement, Attrs: attrs, Exclusive: true,
			})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func(ctx SpecContext) { Expect(s.DeleteBucket(ctx, rec)).To(Succeed()) })
			setFlags := func(flags uint32) {
				GinkgoHelper()
				rec.Info.Flags |= flags
				Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
				rec, err = s.GetBucket(ctx, "", name)
				Expect(err).NotTo(HaveOccurred())
			}
			key := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
			put := func(instance, body string) error {
				_, perr := s.PutObject(ctx, rec, key(instance), strings.NewReader(body), op.PutParams{Attrs: attrs, Size: int64(len(body))})
				settle(s)
				return perr
			}
			prepared := func() *driver.IndexOp {
				GinkgoHelper()
				x := s.NewIndexOpForTest(rec, key(""), "")
				x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp | rgwcls.BILogNullVersion)
				Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
				return x
			}
			entry := func() (rgwcls.DirEntry, error) { return s.GetInstanceEntryForTest(ctx, rec, key("")) }

			setFlags(meta.BucketVersioned)
			Expect(put("v1", "one")).To(Succeed())
			setFlags(meta.BucketVersionsSuspended)
			Expect(put("", "old")).To(Succeed())
			old, err := entry()
			Expect(err).NotTo(HaveOccurred())
			Expect(s.UnlinkObjInstanceForTest(ctx, rec, key(""), driver.OLHUnlink{NullVersion: true, SkipUpdate: true})).To(Succeed())

			refused := prepared()
			var uncompared *driver.IndexOp
			if !compared {
				uncompared = prepared()
			}
			between := func() {
				defer GinkgoRecover()
				h, herr := s.ReadOLHHeadForTest(ctx, rec, key(""))
				Expect(herr).NotTo(HaveOccurred())
				removedAt := h.Epoch
				Expect(put("", "written")).To(MatchError(op.ErrSlowDown), "the write waits out the removals and gives way")
				refused.Cancel()
				settle(s)
				en, eerr := entry()
				Expect(eerr).NotTo(HaveOccurred())
				Expect(en.Ver).To(Equal(rgwcls.EntryVer{Pool: -1}), "the cancel put the entry's epoch back")
				if uncompared != nil {
					uncompared.CompleteDel(rgwcls.EntryVer{Pool: old.Ver.Pool, Epoch: removedAt}, time.Now())
					settle(s)
				}
			}
			c.instead.Store(&between)
			head, err := s.ReadOLHHeadForTest(ctx, rec, key(""))
			Expect(err).NotTo(HaveOccurred())
			Expect(s.UpdateOLHForTest(ctx, rec, head)).To(Succeed())
			Expect(c.instead.Load()).To(BeNil(), "the replay reached its completion")
			settle(s)

			en, err := entry()
			if !compared {
				if err == nil {
					Expect(en.Exists).To(BeFalse())
				} else {
					Expect(err).To(MatchError(radosclient.ErrNotFound))
				}
			} else {
				Expect(err).NotTo(HaveOccurred(), "the write's entry")
				Expect(en.Exists).To(BeTrue())
				Expect(en.PendingMap).To(BeEmpty(), "both removals are ended")
				driver.SetClock(s, func() time.Time { return time.Now().Add(130*time.Second + driver.UnlistedSettle) })
				_, err = s.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				res, lerr := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 100, ListVersions: true})
				Expect(lerr).NotTo(HaveOccurred())
				Expect(res.Entries).To(HaveLen(2), "the write is listed over v1")
				Expect([]any{res.Entries[0].Key.Instance, res.Entries[0].IsLatest}).To(Equal([]any{"", true}))
				_, err = cephtest.RadosgwAdmin(ctx, conf, "object", "stat", "--bucket="+name, "--object=k")
				Expect(err).NotTo(HaveOccurred(), "radosgw reads it")
			}
			if !compared {
				Expect(put("", "again")).To(Succeed(), "a later write lists the null version again")
			}
			for _, instance := range []string{meta.NullInstance, "v1"} {
				_, err = s.DeleteObject(ctx, rec, key(instance), op.DeleteParams{MarkerOwner: owner})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
			}
		},
		Entry("rgw-go's", "rgw-go-null-replays", true),
		Entry("one that compares nothing", "rgw-go-null-replays-raw", false),
	)
})
