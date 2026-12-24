//go:build integration

package driver_test

import (
	"context"
	"crypto/rand"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a store's clock, on a cluster", Label("integration"), func() {
	// stamps opens a store with o and returns the times it leaves on what it
	// stores: a user's, a bucket's, an object's written after between has run,
	// and the hour of the usage entry it flushes, one of a request at used
	// (now for the zero time), once flush has let the flush worker tick.
	stamps := func(ctx context.Context, o driver.Options, used time.Time, between, flush func()) (user, bucket, object, hour time.Time) {
		GinkgoHelper()
		conf := cephtest.Conf()
		var site struct{ Realm, ZoneGroup, Zone string }
		cephtest.ReadManifest(conf, &site)
		c, err := goceph.Connect(ctx, goceph.Config{ConfigFile: conf, Args: []string{
			"--rgw-realm=" + site.Realm, "--rgw-zonegroup=" + site.ZoneGroup, "--rgw-zone=" + site.Zone,
			"--rgw-enable-usage-log=true", "--rgw-usage-log-tick-interval=1",
		}})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(c.Close()).To(Succeed()) })
		s, err := driver.Open(ctx, c, cephconf.NewOptions(c), o)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })

		name := "rgw-go-clock-" + strings.ToLower(rand.Text())
		u := &op.UserRecord{Info: meta.NewUserInfo()}
		u.Info.UserID, u.Info.DisplayName = meta.UserID{ID: name}, "clock"
		Expect(s.PutUser(ctx, u, op.PutUserOptions{})).To(Succeed())
		u, err = s.GetUser(ctx, u.Info.UserID)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { Expect(s.RemoveUser(ctx, u)).To(Succeed()) })
		owner, zg := meta.UserOwner(u.Info.UserID), s.ZoneGroup()
		attrs := map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(owner, "clock"))}
		rec, err := s.CreateBucket(ctx, op.CreateBucketParams{
			Name: name, Owner: owner, Zonegroup: zg.ID, Placement: zg.DefaultPlacement, Attrs: attrs, Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { Expect(s.DeleteBucket(ctx, rec)).To(Succeed()) })
		between()
		key := meta.ObjKey{Name: "k"}
		Expect(s.PutObject(ctx, rec, key, strings.NewReader("body"), op.PutParams{Attrs: attrs, Size: 4})).Error().NotTo(HaveOccurred())
		settle(s)
		DeferCleanup(func(ctx SpecContext) {
			Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{})).Error().NotTo(HaveOccurred())
			settle(s)
		})
		st, err := s.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())

		if used.IsZero() {
			used = time.Now()
		}
		s.Log(ctx, op.UsageEntry{Owner: owner, Bucket: name, Time: used, Category: "put_obj", Ops: 1})
		DeferCleanup(func(ctx SpecContext) { Expect(s.TrimUsage(ctx, name, "", 0, 1<<62)).To(Succeed()) })
		runCtx, stop := context.WithCancel(ctx)
		var flushing sync.WaitGroup
		// It flushes once more when it stops.
		DeferCleanup(func() { stop(); flushing.Wait() })
		flushing.Go(func() {
			defer GinkgoRecover()
			Expect(s.RunUsageFlushForTest(runCtx)).To(Succeed())
		})
		flush()
		var usage []op.UsageRecord
		Eventually(func() ([]op.UsageRecord, error) {
			var rerr error
			usage, _, rerr = s.ReadUsage(ctx, name, "", 0, 1<<62, 10, &op.UsageIter{})
			return usage, rerr
		}).WithTimeout(10 * time.Second).WithPolling(50 * time.Millisecond).Should(HaveLen(1))
		return u.Mtime, rec.Info.CreationTime.Time, st.Mtime, time.Unix(int64(usage[0].Epoch), 0) //nolint:gosec // an hour of this century
	}
	hourOf := func(t time.Time) time.Time {
		t = t.In(time.Local)
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, time.Local)
	}

	It("is Options.Now, and its workers' tickers are Options.NewTicker's", func(ctx SpecContext) {
		at := time.Date(2026, 1, 2, 3, 4, 5, 678, time.UTC)
		clock := newFakeClock(at)
		user, bucket, object, hour := stamps(ctx, driver.Options{Now: clock.Now, NewTicker: clock.NewTicker}, at,
			func() { clock.Advance(time.Hour) },
			func() {
				Eventually(clock.Periods).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Equal([]time.Duration{time.Second}))
				clock.Advance(time.Second)
			})
		Expect(user).To(BeTemporally("==", at))
		Expect(bucket).To(BeTemporally("==", at))
		Expect(object).To(BeTemporally("==", at.Add(time.Hour)))
		Expect(hour).To(BeTemporally("==", hourOf(at)), "the hour the store opened in")
	})

	It("is the host's when neither is set", func(ctx SpecContext) {
		from := time.Now()
		user, bucket, object, hour := stamps(ctx, driver.Options{}, time.Time{}, func() {}, func() {})
		to := time.Now()
		for name, t := range map[string]time.Time{"user": user, "bucket": bucket, "object": object} {
			Expect(t).To(And(BeTemporally(">=", from), BeTemporally("<=", to)), name)
		}
		Expect(hour).To(Or(BeTemporally("==", hourOf(from)), BeTemporally("==", hourOf(to))))
	})
})
