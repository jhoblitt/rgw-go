//go:build integration

package clusterconf_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
	"github.com/jhoblitt/rgw-go/hack/internal/harness/harnesstest"
	"github.com/jhoblitt/rgw-go/hack/s3tests/internal/clusterconf"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/otptest"
)

// configurer reaches the run's cluster, on which it may change a site of the
// spec's own alone: neither Apply nor EnsureClasses, whose subject is the
// radosgw that every run shares.
func configurer() *clusterconf.Configurer {
	GinkgoHelper()
	return &clusterconf.Configurer{
		Cluster: harnesstest.Cluster(), Now: time.Now, Sleep: harness.Sleep, SiteWait: time.Minute, SitePoll: time.Second, Out: GinkgoWriter,
	}
}

var _ = Describe("the cluster's radosgw and object store", cephtest.CheckCluster, func() {
	It("give the entity whose options the radosgw reads, and whether one changed since it started", func(ctx SpecContext) {
		c := configurer()
		entity, lc, stale, reconciled, err := c.Radosgw(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(entity).To(Equal(radosgwEntity))
		Expect(lc).To(BeElementOf("true", "false"))
		Expect(stale).To(BeFalse(), "Rook sets the option before it starts the radosgw")
		Expect(reconciled).To(BeTrue())

		_, _, stale, _, err = c.Radosgw(ctx, "2020-01-01T00:00:00.000000+0000")
		Expect(err).NotTo(HaveOccurred())
		Expect(stale).To(BeTrue(), "the mons' log holds the change")
	})
})

var _ = Describe("the wait for the radosgw to reload a period", cephtest.CheckCluster, func() {
	// Nothing reloads the radosgw that every run shares: the wait is told of the
	// gid it had before.
	var (
		c   *clusterconf.Configurer
		now harness.Radosgw
	)

	BeforeEach(func(ctx SpecContext) {
		c = configurer()
		var err error
		now, err = c.Cluster.OneRadosgw(ctx, harness.Poll{Now: c.Now, Sleep: c.Sleep, Wait: c.SiteWait, Every: c.SitePoll})
		Expect(err).NotTo(HaveOccurred())
		c.SiteWait = 3 * time.Second
	})

	It("ends at once on a new gid, and has the radosgw's entry of now", func(ctx SpecContext) {
		c.Sleep = func(context.Context, time.Duration) error { return errors.New("it waited") }
		Expect(c.WaitReload(ctx, now.GID-1)).To(Equal(now.GID))
	})

	It("gives up on a radosgw that keeps its gid, naming the restart", func(ctx SpecContext) {
		_, err := c.WaitReload(ctx, now.GID)
		Expect(err).To(MatchError("the radosgw did not finish reloading the committed period in 3s; restart it with 'ROOKET_NAME=" +
			c.Cluster.Name() + " " + c.Cluster.Rooket + " kubectl -n rook-ceph delete pod -l app=rook-ceph-rgw' and rerun once the service map lists it alone"))
	})

	It("says that the service map could not be read, not that the reload hung, when it could not", func(ctx SpecContext) {
		GinkgoT().Setenv("RGW_GO_CLUSTER", "no-such-cluster")
		_, err := c.WaitReload(ctx, now.GID)
		Expect(err).To(MatchError(HavePrefix("the radosgw's reload of the committed period could not be seen in 3s: " +
			"ceph service dump failed, so the service map could not be read: ")))
	})
})

var _ = Describe("a user's MFA device", cephtest.CheckCluster, func() {
	const user = "s3tests-main"
	var (
		c     *clusterconf.Configurer
		store *cephsite.Store
		site  clusterconf.Site
	)

	admin := func(ctx context.Context, args ...string) []byte {
		GinkgoHelper()
		out, err := c.Cluster.Toolbox(ctx, slices.Concat([]string{"radosgw-admin"}, args, site.Args)...)
		Expect(err).NotTo(HaveOccurred())
		return out
	}
	// has is the ids of the user's record and the devices of its otp object.
	has := func(ctx context.Context) (ids []string, devices []clusterconf.MFADevice) {
		GinkgoHelper()
		var info struct {
			IDs []string `json:"mfa_ids"`
		}
		Expect(json.Unmarshal(admin(ctx, "user", "info", "--uid="+user), &info)).To(Succeed())
		var list struct {
			Entries []clusterconf.MFADevice `json:"entries"`
		}
		Expect(json.Unmarshal(admin(ctx, "mfa", "list", "--uid="+user), &list)).To(Succeed())
		return info.IDs, list.Entries
	}
	expectTheConfs := func(ctx context.Context) {
		GinkgoHelper()
		ids, devices := has(ctx)
		Expect(ids).To(Equal([]string{clusterconf.MFASerial}))
		Expect(devices).To(Equal([]clusterconf.MFADevice{{ID: clusterconf.MFASerial, Seed: clusterconf.MFASeed, SeedType: "hex"}}))
	}

	BeforeEach(func(ctx SpecContext) {
		c, store = configurer(), cephsite.New(ctx, cephsite.Config{})
		site = clusterconf.Site{Args: store.Args(), ZoneGroup: "default", Zone: "default"}
		info := meta.NewUserInfo()
		info.UserID, info.DisplayName = meta.UserID{ID: user}, "main"
		store.AddUser(info)
	})

	It("is created with the conf's seed, and created again so that a code the last run used is good again", func(ctx SpecContext) {
		Expect(c.GiveMFA(ctx, site, user)).To(Succeed())
		expectTheConfs(ctx)

		// A device's step is 30 s and its window two steps, so the next step's code
		// is good for long enough. Ceph can take the current one's again once the
		// next step has begun ("cls_otp computes the replay index from an unsigned
		// window distance" in docs/ceph-upstream-bugs.md).
		secret, err := hex.DecodeString(clusterconf.MFASeed)
		Expect(err).NotTo(HaveOccurred())
		pin := otptest.HOTP(secret, uint64(time.Now().Unix()/30+1), 6) //nolint:gosec // the time is past 1970
		check := func() error {
			_, err := c.Cluster.Toolbox(ctx, slices.Concat([]string{
				"radosgw-admin", "mfa", "check", "--uid=" + user,
				"--totp-serial=" + clusterconf.MFASerial, "--totp-pin=" + pin,
			}, site.Args)...)
			return err
		}
		Expect(check()).To(Succeed())
		Expect(check()).NotTo(Succeed(), "Ceph takes a code once")
		Expect(c.GiveMFA(ctx, site, user)).To(Succeed())
		expectTheConfs(ctx)
		Expect(check()).To(Succeed())
	})

	It("replaces one with another seed that a user removed before left behind", func(ctx SpecContext) {
		admin(ctx, "mfa", "create", "--uid="+user, "--totp-serial="+clusterconf.MFASerial, "--totp-seed=deadbeef", "--totp-seed-type=hex")
		admin(ctx, "user", "rm", "--uid="+user)
		admin(ctx, "user", "create", "--uid="+user, "--display-name=main")
		ids, devices := has(ctx)
		Expect(ids).To(BeEmpty())
		Expect(devices).To(HaveLen(1), "radosgw leaves the device of a user it removes")

		Expect(c.GiveMFA(ctx, site, user)).To(Succeed())
		expectTheConfs(ctx)
	})

	It("is not given to a user the site does not have, with radosgw-admin's own message", func(ctx SpecContext) {
		Expect(c.GiveMFA(ctx, site, "nobody")).To(MatchError(And(
			ContainSubstring("radosgw-admin mfa create --uid nobody"), ContainSubstring("exit status"))))
	})
})

var _ = Describe("the storage classes the conf names", cephtest.CheckCluster, func() {
	var (
		c    *clusterconf.Configurer
		site clusterconf.Site
		pool string
	)

	period := func(ctx context.Context) string {
		GinkgoHelper()
		out, err := c.Cluster.Toolbox(ctx, slices.Concat([]string{"radosgw-admin", "period", "get"}, site.Args)...)
		Expect(err).NotTo(HaveOccurred())
		return string(out)
	}
	// change edits the site as the tool does. Squid's own radosgw-admin, in the
	// toolbox, would store the zone without its restore pool, and the operator's
	// would then make one that all the run's sites share.
	change := func(ctx context.Context, args ...string) {
		GinkgoHelper()
		Expect(c.OperatorAdmin(ctx, site, args...)).To(Succeed())
	}

	BeforeEach(func(ctx SpecContext) {
		c = configurer()
		store := cephsite.New(ctx, cephsite.Config{Realm: meta.Realm{ID: "realm-id", Name: "realm"}, Period: meta.Period{ID: "period-id", Epoch: 1}})
		site = clusterconf.Site{Args: append(store.Args(), "--rgw-realm=realm"), ZoneGroup: "default", Zone: "default"}
		pool = store.ZoneParams().PlacementPools["default-placement"].StorageClasses[meta.StorageClassStandard].DataPool.String()
	})

	It("are added to the zonegroup, the zone and the period, once", func(ctx SpecContext) {
		st, err := c.AddClasses(ctx, site)
		Expect(err).NotTo(HaveOccurred())
		Expect(st).To(Equal(clusterconf.ClassState{Placement: "default-placement", DataPool: pool, Added: true}))
		committed := period(ctx)
		Expect(committed).To(And(ContainSubstring(`"LUKEWARM"`), ContainSubstring(`"FROZEN"`)))

		st, err = c.AddClasses(ctx, site)
		Expect(err).NotTo(HaveOccurred())
		Expect(st).To(Equal(clusterconf.ClassState{Placement: "default-placement", DataPool: pool}))
		Expect(period(ctx)).To(Equal(committed), "no second commit")
	})

	It("are committed when a run stopped before its commit", func(ctx SpecContext) {
		for _, class := range clusterconf.Classes {
			change(ctx, "zonegroup", "placement", "add", "--placement-id=default-placement", "--storage-class="+class)
			change(ctx, "zone", "placement", "add", "--placement-id=default-placement", "--storage-class="+class, "--data-pool="+pool)
		}
		Expect(period(ctx)).NotTo(ContainSubstring("LUKEWARM"))
		Expect(c.AddClasses(ctx, site)).To(HaveField("Added", true))
	})

	It("are refused where the zone keeps one compressed, or on another pool", func(ctx SpecContext) {
		_, err := c.AddClasses(ctx, site)
		Expect(err).NotTo(HaveOccurred())
		change(ctx, "zone", "placement", "modify", "--placement-id=default-placement", "--storage-class=FROZEN", "--data-pool="+pool+"-cold")
		_, err = c.AddClasses(ctx, site)
		Expect(err).To(MatchError(ContainSubstring("zone default does not keep the storage class FROZEN uncompressed on " + pool)))

		change(ctx, "zone", "placement", "modify", "--placement-id=default-placement", "--storage-class=LUKEWARM", "--compression=zlib")
		_, err = c.AddClasses(ctx, site)
		Expect(err).To(MatchError(ContainSubstring("zone default does not keep the storage class LUKEWARM uncompressed on " + pool)))
	})

	It("are missed in a period that does not have them, though the zonegroup and the zone do", func(ctx SpecContext) {
		for _, class := range clusterconf.Classes {
			change(ctx, "zonegroup", "placement", "add", "--placement-id=default-placement", "--storage-class="+class)
			change(ctx, "zone", "placement", "add", "--placement-id=default-placement", "--storage-class="+class, "--data-pool="+pool)
		}
		Expect(c.CheckClasses(ctx, site, "default-placement", pool)).To(MatchError(
			"the current period's zonegroup default does not list the storage classes " + clusterconf.ConfValue()))
		change(ctx, "period", "update", "--commit")
		Expect(c.CheckClasses(ctx, site, "default-placement", pool)).To(Succeed())
	})

	It("are refused in a zone with no STANDARD data pool", func(ctx SpecContext) {
		change(ctx, "zone", "placement", "rm", "--placement-id=default-placement")
		_, err := c.AddClasses(ctx, site)
		Expect(err).To(MatchError("zone default has no STANDARD data pool in placement default-placement"))
	})
})
