//go:build integration

package driver_test

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The class on the OSDs decides here what the emulator's is written to
// decide: an unlink whose OLH entry moved is refused whole, and one whose
// entry did not is carried out.
var _ = Describe("the lifecycle removal of a noncurrent version on a cluster", cephtest.CheckCluster, func() {
	DescribeTable("compares the key's OLH entry in its unlink",
		func(ctx SpecContext, change bool, wantLeft []string, wantTries int) {
			s := cephsite.New(ctx, cephsite.Config{})
			info := meta.NewUserInfo()
			info.UserID, info.DisplayName = meta.UserID{ID: "lc"}, "lc"
			user := s.AddUser(info)
			owner := meta.UserOwner(user.Info.UserID)
			zg := s.ZoneGroup()
			rec, err := s.CreateBucket(ctx, op.CreateBucketParams{
				Name: "ordered", Owner: owner, Zonegroup: zg.ID, Placement: zg.DefaultPlacement,
				Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(owner, "lc"))}, Exclusive: true,
			})
			Expect(err).NotTo(HaveOccurred())
			versions := func(ctx context.Context) []op.ObjectEntry {
				GinkgoHelper()
				settle(s.Store)
				res, lerr := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 100, ListVersions: true})
				Expect(lerr).NotTo(HaveOccurred())
				return res.Entries
			}
			del := func(ctx context.Context, key meta.ObjKey) {
				GinkgoHelper()
				_, derr := s.DeleteObject(ctx, rec, key, op.DeleteParams{Again: permitted})
				Expect(derr).NotTo(HaveOccurred())
			}
			rec.Info.Flags |= meta.BucketVersioned
			Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
			rec, err = s.GetBucket(ctx, "", "ordered")
			Expect(err).NotTo(HaveOccurred())
			rule := lifecycle.Rule{ID: "noncurrent", Status: "Enabled", NoncurExpiration: lifecycle.Expiration{Days: "1"}}
			Expect(s.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
			rec, err = s.GetBucket(ctx, "", "ordered")
			Expect(err).NotTo(HaveOccurred())
			h := s.LCHarnessForTest(func() time.Time { return time.Now().Add(72 * time.Hour) })
			run, err := h.ClaimForTest(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			for _, v := range []string{"v1", "v2"} {
				_, perr := s.PutObject(ctx, rec, meta.ObjKey{Name: "k", Instance: v}, strings.NewReader("v"),
					op.PutParams{Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(owner, "lc"))}, Size: 1})
				Expect(perr).NotTo(HaveOccurred())
				settle(s.Store)
			}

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
			Expect(run(ctx)).To(Succeed())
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
		Entry("refused once a delete made the version current", true, []string{"v1"}, 2),
		Entry("carried out on an unchanged key", false, []string{"v2"}, 1),
	)
})
