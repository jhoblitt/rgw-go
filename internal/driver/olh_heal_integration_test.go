//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"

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

// failedRemovalCluster is a cluster on which, while instead is set, the
// removal of an OLH head answers EIO without being sent, instead run in its
// place.
type failedRemovalCluster struct {
	radosclient.Cluster
	instead atomic.Pointer[func()]
}

func (c *failedRemovalCluster) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := c.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return &failedRemovalPool{Pool: p, c: c}, nil
}

type failedRemovalPool struct {
	radosclient.Pool
	c *failedRemovalCluster
}

func (p *failedRemovalPool) Write(ctx context.Context, oid string, o *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	removes := callsMethod(o.Steps(), "obj_check_attrs_prefix") && slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		_, ok := st.(*radosclient.RemoveStep)
		return ok
	})
	if removes {
		if fn := p.c.instead.Swap(nil); fn != nil {
			(*fn)()
			return 0, &radosclient.Error{Errno: int32(syscall.EIO)}
		}
	}
	return p.Pool.Write(ctx, oid, o, flags)
}

// The class on the OSDs takes the OLH entry here, and takes the repair's
// link. The EIO is this client's own (failedRemovalPool), no OSD's: what the
// OSDs run is the clear radosgw sends after a head removal that failed.
// radosgw-admin, whose stat follows the OLH as radosgw does, reads the
// result, and deletes by version id as radosgw does.
var _ = Describe("the repair of a key whose olh entry a failed clear took, on a cluster", Label("integration"), func() {
	DescribeTable("reads and lists again the version whose write answered success",
		func(ctx SpecContext, name string, marker, atLink bool, end string) {
			conf := cephtest.Conf()
			var site struct{ Realm, ZoneGroup, Zone string }
			cephtest.ReadManifest(conf, &site)
			connect := func() (*failedRemovalCluster, *driver.Store) {
				GinkgoHelper()
				c, err := goceph.Connect(ctx, goceph.Config{ConfigFile: conf, Args: []string{
					"--rgw-realm=" + site.Realm, "--rgw-zonegroup=" + site.ZoneGroup, "--rgw-zone=" + site.Zone,
				}})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(c.Close()).To(Succeed()) })
				f := &failedRemovalCluster{Cluster: c}
				s, err := driver.Open(ctx, f, cephconf.NewOptions(c), driver.Options{})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
				return f, s
			}
			f, s := connect()
			_, other := connect()

			user := &op.UserRecord{Info: meta.NewUserInfo()}
			user.Info.UserID, user.Info.DisplayName = meta.UserID{ID: "rgw-go-olh-lost"}, "olh"
			Expect(s.PutUser(ctx, user, op.PutUserOptions{})).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				u, uerr := s.GetUser(ctx, user.Info.UserID)
				Expect(uerr).NotTo(HaveOccurred())
				Expect(s.RemoveUser(ctx, u)).To(Succeed())
			})
			owner := meta.UserOwner(user.Info.UserID)
			zg := s.ZoneGroup()
			attrs := map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(owner, "olh"))}
			rec, err := s.CreateBucket(ctx, op.CreateBucketParams{
				Name: name, Owner: owner, Zonegroup: zg.ID, Placement: zg.DefaultPlacement, Attrs: attrs, Exclusive: true,
			})
			Expect(err).NotTo(HaveOccurred())
			rec.Info.Flags |= meta.BucketVersioned
			Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
			rec, err = s.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())

			key := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
			put := func(ctx context.Context, st *driver.Store, instance string) {
				GinkgoHelper()
				_, perr := st.PutObject(ctx, rec, key(instance), strings.NewReader("body"), op.PutParams{Attrs: attrs, Size: 4})
				Expect(perr).NotTo(HaveOccurred())
				settle(st)
			}
			del := func(ctx context.Context, st *driver.Store, instance string) {
				GinkgoHelper()
				_, derr := st.DeleteObject(ctx, rec, key(instance), op.DeleteParams{MarkerOwner: owner})
				Expect(derr).NotTo(HaveOccurred())
				settle(st)
			}
			listed := func(ctx context.Context) []op.ObjectEntry {
				GinkgoHelper()
				settle(s)
				settle(other)
				res, lerr := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 100, ListVersions: true})
				Expect(lerr).NotTo(HaveOccurred())
				return res.Entries
			}
			dataPool := func(ctx context.Context) radosclient.Pool {
				GinkgoHelper()
				at, ok := s.DataPoolForTest(rec.Info.PlacementRule, rec.Info.Bucket)
				Expect(ok).To(BeTrue())
				p, perr := f.Pool(ctx, at.Name, at.NS)
				Expect(perr).NotTo(HaveOccurred())
				return p
			}
			// The phase 0 gate, which runs on this cluster next, accounts for
			// every object of the data pool.
			DeferCleanup(func(ctx SpecContext) {
				settle(s)
				settle(other)
				var left []string
				lerr := dataPool(ctx).ListObjects(ctx, func(oid, _ string) error {
					if strings.HasPrefix(oid, rec.Info.Bucket.Marker+"_") {
						left = append(left, oid)
					}
					return nil
				})
				Expect(s.DeleteBucket(ctx, rec)).To(Succeed())
				Expect(lerr).NotTo(HaveOccurred())
				Expect(left).To(BeEmpty(), "the bucket's objects left in the data pool")
			})
			head := func(ctx context.Context) *op.ObjectState {
				GinkgoHelper()
				h, herr := s.ReadOLHHeadForTest(ctx, rec, key(""))
				Expect(herr).NotTo(HaveOccurred())
				return h
			}
			lost := func(ctx context.Context) bool {
				GinkgoHelper()
				_, oerr := s.NewOLHIndexForTest(rec, key("")).GetOLH(ctx, head(ctx))
				if oerr != nil {
					Expect(oerr).To(MatchError(radosclient.ErrNotFound))
				}
				return oerr != nil
			}

			put(ctx, s, "v1")
			write := func() {
				defer GinkgoRecover()
				other.StopAfterOLHLinkForTest(atLink)
				defer other.StopAfterOLHLinkForTest(false)
				if marker {
					del(ctx, other, "")
				} else {
					put(ctx, other, "v2")
				}
				Expect(s.ClearOLHIndexForTest(ctx, rec, key(""))).To(Succeed())
			}
			f.instead.Store(&write)
			del(ctx, s, "v1")
			Expect(f.instead.Load()).To(BeNil(), "the delete reached the removal of the olh head")
			Expect(listed(ctx)).To(HaveLen(1), "the write's version stays listed")
			Expect(lost(ctx)).To(BeTrue(), "the clear took the olh entry")
			read := func(ctx context.Context) bool {
				GinkgoHelper()
				_, aerr := cephtest.RadosgwAdmin(ctx, conf, "object", "stat", "--bucket="+name, "--object=k")
				return aerr == nil
			}
			if atLink {
				Expect(read(ctx)).To(BeFalse(), "radosgw does not read the key")
			}

			out, err := cephtest.RadosgwAdmin(ctx, conf, "bucket", "check", "olh", "--fix", "--bucket="+name)
			Expect(err).NotTo(HaveOccurred())
			AddReportEntry("bucket check olh --fix", string(out))
			Expect(lost(ctx)).To(BeTrue(), "radosgw-admin's fix leaves the key")

			current := func(ctx context.Context) []any {
				GinkgoHelper()
				st, serr := other.StatObject(ctx, rec, key(""))
				Expect(serr).NotTo(HaveOccurred())
				return []any{st.Exists, st.Key.Instance}
			}
			id := listed(ctx)[0].Key.Instance
			switch end {
			case "read":
				Expect(current(ctx)).To(Equal([]any{true, "v2"}), "the read repairs the key it finds nothing behind")
				Expect(read(ctx)).To(BeTrue(), "radosgw reads it too")
			case "put":
				put(ctx, other, "v3")
				list := listed(ctx)
				Expect(list).To(HaveLen(2))
				Expect([]any{list[0].Key.Instance, list[0].IsLatest, list[1].Key.Instance, list[1].IsLatest}).To(Equal([]any{"v3", true, id, false}))
				Expect(read(ctx)).To(BeTrue())
				del(ctx, other, "v3")
			case "a delete with no proof":
				_, _, ierr := s.OLHInitModificationForTest(ctx, head(ctx), nil)
				Expect(ierr).NotTo(HaveOccurred())
				Expect(current(ctx)[0]).To(BeFalse(), "a read repairs no key another op has begun on")
				Expect(lost(ctx)).To(BeTrue())
				del(ctx, other, id)
				Expect(listed(ctx)).To(BeEmpty(), "the version is off the list")
				got, serr := other.StatObject(ctx, rec, key(id))
				Expect(serr).NotTo(HaveOccurred())
				Expect(got.Exists).To(BeFalse())
				put(ctx, other, "v3")
				put(ctx, other, "v4")
				for _, v := range []string{"v4", "v3"} {
					Expect(current(ctx)).To(Equal([]any{true, v}))
					del(ctx, other, v)
				}
				Expect(listed(ctx)).To(BeEmpty())
				Expect(s.DropLeftoversForTest(ctx, rec, key(""))).To(Succeed())
				return
			case "a put with no proof":
				_, _, ierr := s.OLHInitModificationForTest(ctx, head(ctx), nil)
				Expect(ierr).NotTo(HaveOccurred())
				put(ctx, other, "v3")
				Expect(current(ctx)).To(Equal([]any{true, "v3"}))
				Expect(read(ctx)).To(BeTrue(), "radosgw reads it too")
				list := listed(ctx)
				Expect(list).To(HaveLen(2))
				Expect([]any{list[0].Key.Instance, list[0].IsLatest, list[1].Key.Instance}).To(Equal([]any{"v3", true, id}))
				// The op begun keeps the head past the key's last version, and the
				// clear then leaves what one whose head removal failed leaves.
				del(ctx, other, "v3")
				del(ctx, other, id)
				Expect(listed(ctx)).To(BeEmpty())
				Expect(s.ClearOLHIndexForTest(ctx, rec, key(""))).To(Succeed())
				Expect(lost(ctx)).To(BeTrue())
				put(ctx, other, "v9") // after every id the head has named
				Expect(current(ctx)).To(Equal([]any{true, "v9"}))
				Expect(read(ctx)).To(BeTrue())
				del(ctx, other, "")
				Expect(current(ctx)[0]).To(BeFalse())
				Expect(listed(ctx)[0].DeleteMarker).To(BeTrue())
				for _, en := range listed(ctx) {
					del(ctx, other, en.Key.Instance)
				}
				Expect(listed(ctx)).To(BeEmpty())
				Expect(s.DropLeftoversForTest(ctx, rec, key(""))).To(Succeed())
				return
			case "a version without its instance entry":
				inst := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: id}, false)
				Expect(s.EditIndexForTest(ctx, rec, key(""), func(omap map[string][]byte) (map[string][]byte, []string) {
					Expect(omap).To(HaveKey(inst))
					return nil, []string{inst}
				})).To(Succeed())
				put(ctx, other, "v3")
				Expect(current(ctx)).To(Equal([]any{true, "v3"}))
				list := listed(ctx)
				Expect(list).To(HaveLen(2), "the version stored stays listed")
				Expect([]any{list[0].Key.Instance, list[1].Key.Instance}).To(Equal([]any{"v3", id}))
				del(ctx, other, "v3")
				Expect(listed(ctx)).To(HaveLen(1), "the version above it can be deleted")
				Expect(current(ctx)).To(Equal([]any{true, id}))
				Expect(read(ctx)).To(BeTrue(), "radosgw reads it too")
				del(ctx, other, id)
				Expect(listed(ctx)).To(BeEmpty())
				Expect(s.DropLeftoversForTest(ctx, rec, key(""))).To(Succeed())
				return
			case "a null version without its instance entry", "a null write under way":
				// The null version is in the plain entry, which the class converts
				// in the link's op, and its list entry is there already.
				null, at := rgwcls.ObjKey{Name: "k"}, uint64(1)
				if end == "a null write under way" {
					at = 3
				}
				Expect(s.EditIndexForTest(ctx, rec, key(""), func(omap map[string][]byte) (map[string][]byte, []string) {
					en := rgwcls.DecodeDirEntry(denc.NewDecoder(omap[rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: id}, false)]))
					Expect(en.Key.Instance).To(Equal(id))
					en.Key, en.Flags, en.VersionedEpoch, en.Tag = null, 0, 0, "plain"
					set := map[string][]byte{"k": encodeAt(en, denc.Squid)}
					en.Flags, en.VersionedEpoch, en.Tag = rgwcls.FlagVer, at, "listed"
					set[rgwcls.ListIndexKey(null, at)] = encodeAt(en, denc.Squid)
					if at > 1 {
						set[rgwcls.InstanceIndexKey(null, false)] = encodeAt(en, denc.Squid)
					}
					return set, slices.DeleteFunc(slices.Collect(maps.Keys(omap)), func(k string) bool { return set[k] != nil })
				})).To(Succeed())
				// No delete finds the version's head now that the index has lost it.
				rm := radosclient.NewWriteOp()
				rm.Remove()
				_, err = dataPool(ctx).Write(ctx, rec.Info.Bucket.Marker+"__:"+id+"_k", rm, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				put(ctx, other, "v3")
				Expect(current(ctx)).To(Equal([]any{true, "v3"}))
				Expect(listed(ctx)).To(HaveLen(2), "the null version stays listed")
				Expect(s.EditIndexForTest(ctx, rec, key(""), func(omap map[string][]byte) (map[string][]byte, []string) {
					for _, k := range []string{rgwcls.InstanceIndexKey(null, false), rgwcls.ListIndexKey(null, at)} {
						Expect(omap).To(HaveKey(k))
						en := rgwcls.DecodeDirEntry(denc.NewDecoder(omap[k]))
						Expect([]any{en.Tag, en.VersionedEpoch}).To(Equal([]any{"plain", at}), "the plain entry's, at the epoch it was listed at")
					}
					return nil, nil
				})).To(Succeed())
				del(ctx, other, "v3")
				Expect(listed(ctx)).To(HaveLen(1))
				Expect(s.EditIndexForTest(ctx, rec, key(""), func(omap map[string][]byte) (map[string][]byte, []string) {
					return nil, slices.Collect(maps.Keys(omap))
				})).To(Succeed())
				Expect(s.DropLeftoversForTest(ctx, rec, key(""))).To(Succeed())
				return
			case "a null write that cancels":
				suspended := *rec
				suspended.Info.Flags |= meta.BucketVersionsSuspended
				_, perr := other.PutObject(ctx, &suspended, key(""), strings.NewReader("null"), op.PutParams{Attrs: attrs, Size: 4})
				Expect(perr).NotTo(HaveOccurred())
				settle(other)
				Expect(s.ClearOLHIndexForTest(ctx, rec, key(""))).To(Succeed())
				Expect(lost(ctx)).To(BeTrue())
				x := other.NewIndexOpForTest(&suspended, key(""), "canceled")
				Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
				put(ctx, other, "v3")
				Expect(current(ctx)).To(Equal([]any{true, "v3"}))
				x.Cancel()
				settle(other)
				Expect(s.EditIndexForTest(ctx, rec, key(""), func(omap map[string][]byte) (map[string][]byte, []string) {
					entries := 0
					for k, data := range omap {
						if strings.HasPrefix(k, "k\x00v") {
							entries++
							Expect(rgwcls.DecodeDirEntry(denc.NewDecoder(data)).PendingMap).To(BeEmpty(), "ops pending on the list entry %q, which nothing clears", k)
						}
					}
					Expect(entries).To(Equal(3))
					return nil, nil
				})).To(Succeed())
				left := listed(ctx)
				Expect(left).To(HaveLen(3))
				Expect(left[0].Key.Instance).To(Equal("v3"))
				for i, en := range left {
					v := en.Key.Instance
					if v == "" {
						v = meta.NullInstance
					}
					got, serr := other.StatObject(ctx, rec, key(v))
					Expect(serr).NotTo(HaveOccurred())
					Expect(got.Exists).To(BeTrue(), v)
					del(ctx, other, v)
					Expect(listed(ctx)).To(HaveLen(len(left)-i-1), "the delete of %s took it off the list", v)
				}
				Expect(s.DropLeftoversForTest(ctx, rec, key(""))).To(Succeed())
				return
			case "radosgw's delete":
				_, aerr := cephtest.RadosgwAdmin(ctx, conf, "object", "rm", "--bucket="+name, "--object=k", "--object-version="+id)
				Expect(aerr).NotTo(HaveOccurred())
				for range 3 {
					Expect(current(ctx)[0]).To(BeFalse(), "the version radosgw deleted does not come back")
				}
				got, serr := other.StatObject(ctx, rec, key(id))
				Expect(serr).NotTo(HaveOccurred())
				Expect(got.Exists).To(BeFalse())
				AddReportEntry("left by radosgw's delete", fmt.Sprintf("listed %d, olh head %t", len(listed(ctx)), head(ctx).Exists))
				// A write over what it left, the entry gone again, takes the entry
				// with nothing behind it off the list, and can then be deleted.
				Expect(listed(ctx)).To(HaveLen(1), "radosgw's delete leaves the version listed")
				Expect(head(ctx).Exists).To(BeTrue())
				if !lost(ctx) {
					Expect(s.ClearOLHIndexForTest(ctx, rec, key(""))).To(Succeed())
				}
				put(ctx, other, "v3")
				Expect(current(ctx)).To(Equal([]any{true, "v3"}))
				Expect(read(ctx)).To(BeTrue(), "radosgw reads it too")
				list := listed(ctx)
				Expect(list).To(HaveLen(1))
				Expect(list[0].Key.Instance).To(Equal("v3"))
				del(ctx, other, "v3")
				Expect(listed(ctx)).To(BeEmpty())
				got, serr = other.StatObject(ctx, rec, key("v3"))
				Expect(serr).NotTo(HaveOccurred())
				Expect(got.Exists).To(BeFalse())
				Expect(s.DropLeftoversForTest(ctx, rec, key(""))).To(Succeed())
				return
			}
			if end != "delete" {
				Expect(lost(ctx)).To(BeFalse())
				list := listed(ctx)
				Expect(list).To(HaveLen(1))
				Expect([]any{list[0].IsLatest, list[0].DeleteMarker}).To(Equal([]any{true, marker}))
			}
			del(ctx, other, id)
			Expect(listed(ctx)).To(BeEmpty())
			Expect(head(ctx).Exists).To(BeFalse(), "no olh head outlives the key's last version")
		},
		Entry("at a read, its link taken", "rgw-go-olh-lost-link", false, true, "read"),
		Entry("at the next PUT, its link taken", "rgw-go-olh-lost-link-put", false, true, "put"),
		Entry("at the next PUT", "rgw-go-olh-lost-version", false, false, "put"),
		Entry("at the next PUT, another op begun on its head", "rgw-go-olh-lost-link-put-begun", false, true, "a put with no proof"),
		Entry("at the next PUT, a delete marker", "rgw-go-olh-lost-marker", true, false, "put"),
		Entry("at its delete by id, its link taken", "rgw-go-olh-lost-link-delete", false, true, "delete"),
		Entry("at its delete by id, a delete marker", "rgw-go-olh-lost-marker-delete", true, false, "delete"),
		Entry("at its delete by id, another op begun on its head", "rgw-go-olh-lost-link-begun", false, true, "a delete with no proof"),
		Entry("and leaves deleted the one radosgw deletes", "rgw-go-olh-lost-rgw-delete", false, true, "radosgw's delete"),
		Entry("at the next PUT, the version stored without its instance entry", "rgw-go-olh-lost-instance", false, true, "a version without its instance entry"),
		Entry("at the next PUT, a null version listed without its instance entry", "rgw-go-olh-lost-null", false, true, "a null version without its instance entry"),
		Entry("at the next PUT, a null write under way", "rgw-go-olh-lost-null-write", false, true, "a null write under way"),
		Entry("at the next PUT, a null write under way that then cancels", "rgw-go-olh-lost-null-cancel", false, true, "a null write that cancels"),
	)
})
