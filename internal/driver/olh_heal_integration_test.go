//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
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
			DeferCleanup(func(ctx SpecContext) { Expect(s.DeleteBucket(ctx, rec)).To(Succeed()) })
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
		Entry("at the next PUT, a delete marker", "rgw-go-olh-lost-marker", true, false, "put"),
		Entry("at its delete by id, its link taken", "rgw-go-olh-lost-link-delete", false, true, "delete"),
		Entry("at its delete by id, a delete marker", "rgw-go-olh-lost-marker-delete", true, false, "delete"),
		Entry("at its delete by id, another op begun on its head", "rgw-go-olh-lost-link-begun", false, true, "a delete with no proof"),
		Entry("and leaves deleted the one radosgw deletes", "rgw-go-olh-lost-rgw-delete", false, true, "radosgw's delete"),
	)
})
