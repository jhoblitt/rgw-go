//go:build integration

package admin_test

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cli"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

var _ = Describe("a read of the admin API that fails", cephtest.CheckCluster, func() {
	var (
		fx     *siteFixture
		bucket *op.BucketRecord
	)
	BeforeEach(func(ctx SpecContext) {
		alice := meta.UserOwner(meta.UserID{ID: "alice"})
		fx = newSiteFixture(ctx, admin.Config{})
		fx.env.UsageReader = fx.store
		info := meta.NewUserInfo()
		info.UserID = *alice.User
		fx.store.AddUser(info)
		info = meta.NewUserInfo()
		info.UserID = meta.UserID{ID: "usage"}
		Expect(info.Caps.AddString("usage=*")).To(Succeed())
		fx.store.AddUser(info)
		bucket = fx.store.AddBucket("b1", alice, nil)
		fx.store.AddBucket("b2", alice, nil)
		fx.store.AddUsage(op.UsageRecord{User: "alice", Owner: "alice", Bucket: "b1", Epoch: 1790000000})
	})

	type read struct {
		as, method, path string
		// failing matches the reads the route sends, skip of which are let by.
		failing func() cephtap.Match
		skip    int
	}
	list := func() cephtap.Match { return cephtap.Is(cephtap.KindList) }
	usage := func() cephtap.Match { return fx.store.Site.At(fx.store.UsageShard("alice")) }
	owners := func() cephtap.Match { return cephtap.Calls("list_buckets") }
	DescribeTable("is answered with the code of its error", func(r read) {
		for _, c := range []struct {
			why    cephtap.Refusal
			status int
			code   string
		}{
			{cephtap.EIO, http.StatusInternalServerError, "UnknownError"},
			{cephtap.ETIMEDOUT, http.StatusRequestTimeout, "RequestTimeout"},
			{cephtap.EPERM, http.StatusForbidden, "AccessDenied"},
		} {
			fx.store.Site.On(r.failing()).Skip(r.skip).Refuse(c.why)
			res := fx.request(r.method, r.path, r.as)
			Expect(res.StatusCode).To(Equal(c.status), c.why.String())
			Expect(errCode(res)).To(Equal(c.code), c.why.String())
		}
	},
		Entry("the keys of a metadata section", read{"admin", http.MethodGet, "/admin/metadata/user", list, 0}),
		Entry("every bucket", read{"admin", http.MethodGet, "/admin/bucket", list, 0}),
		Entry("every user", read{"admin", http.MethodGet, "/admin/user?list", list, 0}),
		Entry("the usage", read{"usage", http.MethodGet, "/admin/usage?uid=alice", usage, 0}),
		Entry("the first read of a usage trim", read{"usage", http.MethodDelete, "/admin/usage?uid=alice", usage, 0}),
		Entry("a user's buckets", read{"admin", http.MethodGet, "/admin/bucket?uid=alice", owners, 0}),
		Entry("a bucket's stats", read{"admin", http.MethodGet, "/admin/bucket?bucket=b1", func() cephtap.Match {
			return fx.store.Site.At(fx.store.Shard(bucket, "o"))
		}, 0}),
		Entry("the buckets of a user whose stats are synced", read{"admin", http.MethodGet, "/admin/user?uid=alice&stats=true&sync=true", owners, 0}),
		Entry("the index of a bucket whose owner's stats are synced", read{"admin", http.MethodGet, "/admin/user?uid=alice&stats=true&sync=true", func() cephtap.Match {
			return fx.store.Site.At(fx.store.Shard(bucket, "o"))
		}, 0}),
	)

	It("answers a usage trim whose removal fails, or the read after it, with the code of its error", func() {
		for name, failing := range map[string]struct {
			what cephtap.Match
			skip int
		}{
			"the removal": {cephtap.Writes, 0}, "the read after it": {cephtap.Reads, 1},
		} {
			fx.store.AddUsage(op.UsageRecord{User: "alice", Owner: "alice", Bucket: "b1", Epoch: 1790000000})
			fx.store.Site.On(failing.what, usage()).Skip(failing.skip).Refuse(cephtap.ETIMEDOUT)
			res := fx.request(http.MethodDelete, "/admin/usage?uid=alice", "usage")
			Expect(res.StatusCode).To(Equal(http.StatusRequestTimeout), name)
			Expect(errCode(res)).To(Equal("RequestTimeout"), name)
		}
	})

	It("holds no records where there is no usage object, and is a 500 where there is no usage pool", func(ctx SpecContext) {
		res := fx.get("/admin/usage?uid=bob&show-summary=false", "usage")
		Expect(res.StatusCode).To(Equal(http.StatusOK))
		Expect(body(res)).To(Equal(`{"entries":[]}`))

		fx.store.Site.EditZone("", func(z *meta.ZoneParams) { z.UsageLogPool = cephsite.NoPool })
		gone, err := fx.store.Site.Open(ctx, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		fx.env.Usage, fx.env.UsageReader = gone, gone
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			res := fx.request(method, "/admin/usage?uid=alice", "usage")
			Expect(res.StatusCode).To(Equal(http.StatusInternalServerError), method)
			Expect(errCode(res)).To(Equal("InternalError"), method)
		}
	})

	It("keeps the answers of a missing index shard and of a marker from elsewhere", func() {
		fx.store.Site.Remove(fx.store.Shard(bucket, "o"))
		res := fx.get("/admin/bucket?bucket=b1", "admin")
		Expect(res.StatusCode).To(Equal(http.StatusInternalServerError))
		Expect(errCode(res)).To(Equal("InternalError"))
		res = fx.get("/admin/bucket?uid=alice&stats=true", "admin")
		Expect(res.StatusCode).To(Equal(http.StatusOK))
		b := body(res)
		Expect(b).To(ContainSubstring(`"bucket":"b2"`))
		Expect(b).NotTo(ContainSubstring(`"bucket":"b1"`))
		res = fx.get("/admin/metadata/user?max-entries=1&marker=ZWxzZXdoZXJl", "admin")
		Expect(res.StatusCode).To(Equal(http.StatusBadRequest))
		Expect(errCode(res)).To(Equal("InvalidArgument"))
	})

	It("ends the listing of a user's buckets under its 200 once a page has gone out", func() {
		fx.env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "1"})
		Expect(body(fx.get("/admin/bucket?uid=alice", "admin"))).To(Equal(`["b1","b2"]`))
		for _, why := range []cephtap.Refusal{cephtap.EIO, cephtap.ETIMEDOUT} {
			fx.store.Site.On(owners()).Skip(1).Refuse(why)
			res := fx.get("/admin/bucket?uid=alice", "admin")
			Expect(res.StatusCode).To(Equal(http.StatusOK), why.String())
			Expect(body(res)).To(Equal(`["b1"`), why.String())
		}
	})

	It("ends the listing of every bucket under its 200 once a page has gone out", func() {
		pool, ns, _ := fx.store.EntryPoint(meta.BucketID{})
		const n = 1001
		names := make([]string, n)
		var steps []func()
		for w := range 16 {
			steps = append(steps, func() {
				for i := w; i < n; i += 16 {
					names[i] = fmt.Sprintf("many%04d", i)
					fx.store.Site.Put(pool, ns, names[i], []byte{0})
				}
			})
		}
		atOnce(steps...)
		all := body(fx.get("/admin/bucket", "admin"))
		Expect(all).To(HaveSuffix(`"]`))
		for _, name := range names {
			Expect(all).To(ContainSubstring(`"` + name + `"`))
		}
		for _, why := range []cephtap.Refusal{cephtap.EIO, cephtap.ETIMEDOUT} {
			// The last read of the listing is of its second page.
			reads := fx.store.Site.Record(list())
			fx.get("/admin/bucket", "admin")
			fx.store.Site.On(list()).Skip(len(reads.Ops()) - 1).Refuse(why)
			res := fx.get("/admin/bucket", "admin")
			Expect(res.StatusCode).To(Equal(http.StatusOK), why.String())
			b := body(res)
			Expect(strings.HasPrefix(all, b)).To(BeTrue(), why.String())
			Expect(b).NotTo(HaveSuffix("]"), why.String())
			Expect(strings.Count(b, `","`)).To(BeNumerically(">", 100), why.String())
		}
	})
})

// The registry's and docs/differences.md's words on a failed read rest on this
// one: a usage record that does not decode, for which the class answers EINVAL.
var _ = Describe("a usage record that does not decode, beside a radosgw on the same site", cephtest.CheckCluster, func() {
	It("fails a trim with 400 InvalidArgument through both gateways", func(ctx SpecContext) {
		store := cephsite.New(ctx, cephsite.Config{})
		info := meta.NewUserInfo()
		info.UserID, info.DisplayName = meta.UserID{ID: "admin"}, "admin"
		info.AccessKeys = map[string]meta.AccessKey{"admin": {Secret: "secret", Active: true}}
		Expect(info.Caps.AddString("usage=*")).To(Succeed())
		store.AddUser(info)
		gw, err := cli.NewGateway(cephconf.NewOptions(cephlink.Cluster()), store.Store, 4107, op.NopMetrics{})
		Expect(err).NotTo(HaveOccurred())
		srv := httptest.NewServer(gw.AdminHandler("admin"))
		DeferCleanup(srv.Close)
		gateways := []tagKeyGateway{{"rgw-go", srv.URL}, {"radosgw", rgwpause.Start(ctx, store).URL}}

		store.AddUsage(op.UsageRecord{User: "alice", Owner: "alice", Bucket: "b", Epoch: 1790000000})
		_, _, err = store.ReadUsage(ctx, "alice", "", 0, math.MaxUint64, 10, &op.UsageIter{})
		Expect(err).NotTo(HaveOccurred())
		pool, ns, oid := store.UsageShard("alice")
		spoilOmap(store, pool, ns, oid)
		for _, g := range gateways {
			status, answer := g.send(ctx, "admin", http.MethodDelete, "/admin/usage?uid=alice", "")
			Expect(status).To(Equal(http.StatusBadRequest), g.name)
			Expect(answer).To(ContainSubstring("InvalidArgument"), g.name)
		}
		status, answer := gateways[0].send(ctx, "admin", http.MethodGet, "/admin/usage?uid=alice", "")
		Expect(status).To(Equal(http.StatusBadRequest), "rgw-go")
		Expect(answer).To(ContainSubstring("InvalidArgument"))
		status, answer = gateways[1].send(ctx, "admin", http.MethodGet, "/admin/usage?uid=alice", "")
		Expect(status).To(Equal(http.StatusOK), "radosgw")
		Expect(answer).To(Equal(`{"entries":[`))
	})
})

// spoilOmap writes a byte that decodes as nothing over every omap value of the
// object.
func spoilOmap(store *cephsite.Store, pool, ns, oid string) {
	GinkgoHelper()
	store.Site.Edit(pool, ns, oid, func(o *cephstate.Object) {
		for k := range o.Omap {
			o.Omap[k] = []byte{0xff}
		}
	})
}
