//go:build integration

package driver_test

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The class on the OSDs decides here what the emulator's is written to
// decide: an unlink whose OLH entry moved is refused whole, and one whose
// entry did not is carried out.
var _ = Describe("the lifecycle removal of a noncurrent version on a cluster", Label("integration"), func() {
	DescribeTable("compares the key's OLH entry in its unlink",
		func(ctx SpecContext, name string, change bool, wantLeft []string, wantTries int) {
			conf := cephtest.Conf()
			var site struct{ Realm, ZoneGroup, Zone string }
			cephtest.ReadManifest(conf, &site)
			c, err := goceph.Connect(ctx, goceph.Config{ConfigFile: conf, Args: []string{
				"--rgw-realm=" + site.Realm, "--rgw-zonegroup=" + site.ZoneGroup, "--rgw-zone=" + site.Zone,
			}})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(c.Close()).To(Succeed()) })
			s, err := driver.Open(ctx, c, cephconf.NewOptions(c), driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })

			user := &op.UserRecord{Info: meta.NewUserInfo()}
			user.Info.UserID, user.Info.DisplayName = meta.UserID{ID: "rgw-go-lc-order"}, "lc"
			Expect(s.PutUser(ctx, user, op.PutUserOptions{})).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				u, uerr := s.GetUser(ctx, user.Info.UserID)
				Expect(uerr).NotTo(HaveOccurred())
				Expect(s.RemoveUser(ctx, u)).To(Succeed())
			})
			owner := meta.UserOwner(user.Info.UserID)
			zg := s.ZoneGroup()
			rec, err := s.CreateBucket(ctx, op.CreateBucketParams{
				Name: name, Owner: owner, Zonegroup: zg.ID, Placement: zg.DefaultPlacement,
				Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(owner, "lc"))}, Exclusive: true,
			})
			Expect(err).NotTo(HaveOccurred())
			versions := func(ctx context.Context) []op.ObjectEntry {
				GinkgoHelper()
				settle(s)
				res, lerr := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 100, ListVersions: true})
				Expect(lerr).NotTo(HaveOccurred())
				return res.Entries
			}
			del := func(ctx context.Context, key meta.ObjKey) {
				GinkgoHelper()
				_, derr := s.DeleteObject(ctx, rec, key, op.DeleteParams{})
				Expect(derr).NotTo(HaveOccurred())
			}
			DeferCleanup(func(ctx SpecContext) {
				for _, e := range versions(ctx) {
					del(ctx, e.Key)
				}
				settle(s)
				Expect(s.DeleteBucket(ctx, rec)).To(Succeed())
			})
			rec.Info.Flags |= meta.BucketVersioned
			Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
			rec, err = s.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			rule := lifecycle.Rule{ID: "noncurrent", Status: "Enabled", NoncurExpiration: lifecycle.Expiration{Days: "1"}}
			Expect(s.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
			rec, err = s.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.SetEntry(ctx, rec)).To(Succeed(), "the pass gives up a bucket whose entry is gone")
			for _, v := range []string{"v1", "v2"} {
				_, perr := s.PutObject(ctx, rec, meta.ObjKey{Name: "k", Instance: v}, strings.NewReader("v"),
					op.PutParams{Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(owner, "lc"))}, Size: 1})
				Expect(perr).NotTo(HaveOccurred())
				settle(s)
			}

			h := s.LCHarnessForTest(func() time.Time { return time.Now().Add(72 * time.Hour) })
			tries := 0
			h.SetHook(func(ctx context.Context, at driver.LCStep, _ meta.ObjKey) {
				defer GinkgoRecover()
				switch at { //nolint:exhaustive // the other steps are not this spec's
				case driver.LCStepDecided:
					tries++
				case driver.LCStepRechecked:
					if change && tries == 1 {
						del(ctx, meta.ObjKey{Name: "k", Instance: "v2"})
					}
				}
			})
			Expect(h.RunForTest(ctx, ":"+name+":"+rec.Info.Bucket.Marker)).To(Succeed())
			left := []string{}
			for _, e := range versions(ctx) {
				left = append(left, e.Key.Instance)
			}
			Expect(left).To(Equal(wantLeft))
			Expect(tries).To(Equal(wantTries))
			st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: "k"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue())
		},
		Entry("refused once a delete made the version current", "rgw-go-lc-order-moved", true, []string{"v1"}, 2),
		Entry("carried out on an unchanged key", "rgw-go-lc-order-still", false, []string{"v2"}, 1),
	)
})
