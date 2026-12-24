//go:build integration

package cephsite_test

import (
	"context"
	"io"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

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

// What a spec has a store hold is what another gateway on the site finds.
var _ = Describe("a site's store", cephtest.CheckCluster, func() {
	var (
		s, other *cephsite.Store
		owner    meta.Owner
		k        meta.ObjKey
	)
	BeforeEach(func(ctx SpecContext) {
		owner, k = meta.UserOwner(meta.UserID{ID: "alice"}), meta.ObjKey{Name: "k"}
		s = cephsite.New(ctx, cephsite.Config{})
		var err error
		other, err = s.Site.Open(ctx, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
	})
	body := func(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) string {
		GinkgoHelper()
		st, err := other.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())
		if !st.Exists {
			return "-"
		}
		var b strings.Builder
		Expect(other.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, &b)).To(Succeed())
		return b.String()
	}

	It("holds a user, whose record is where User says", func(ctx SpecContext) {
		info := alice()
		info.AccessKeys = map[string]meta.AccessKey{"ALICE": {Secret: "secret", Active: true}}
		rec := s.AddUser(info)
		Expect(rec.Info.AccessKeys["ALICE"].ID).To(Equal("ALICE"))
		Expect(other.GetUserByAccessKey(ctx, "ALICE")).To(HaveField("Info.DisplayName", "Alice"))
		info.DisplayName = "Alice again"
		s.AddUser(info)
		Expect(other.GetUser(ctx, info.UserID)).To(HaveField("Info.DisplayName", "Alice again"))

		Expect(s.Site.Object(s.User(info.UserID))).NotTo(BeNil())
		s.Site.Remove(s.User(info.UserID))
		Expect(other.GetUser(ctx, info.UserID)).Error().To(MatchError(op.ErrNoSuchUser))
	})

	It("holds an account", func(ctx SpecContext) {
		const id = "RGW12345678901234567"
		s.AddAccount(meta.AccountInfo{ID: id, Name: "acme"})
		Expect(other.GetAccount(ctx, id)).To(HaveField("Info.Name", "acme"))
	})

	It("holds a bucket in the state a spec gives it, whose records are where EntryPoint and Instance say", func(ctx SpecContext) {
		rec := s.AddBucket("b", owner, func(rec *op.BucketRecord) {
			rec.Info.Flags |= meta.BucketVersioned
			rec.Attrs["user.rgw.x"] = []byte("attr")
		})
		got, err := other.GetBucketUncached(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Info.Flags & meta.BucketVersioned).NotTo(BeZero())
		Expect(got.Attrs).To(HaveKeyWithValue("user.rgw.x", []byte("attr")))
		Expect(got.Version).To(Equal(rec.Version))
		Expect(s.AddBucket("plain", owner, nil).Info.Owner).To(Equal(owner))
		Expect(other.GetUser(ctx, *owner.User)).Error().NotTo(HaveOccurred(), "the owner")
		const account = "RGW12345678901234567"
		s.AddBucket("shared", meta.AccountOwner(account), nil)
		Expect(other.GetAccount(ctx, account)).Error().NotTo(HaveOccurred())

		Expect(s.Site.Object(s.Instance(rec.Info.Bucket)).Xattrs).To(HaveKeyWithValue("user.rgw.x", []byte("attr")))
		s.Site.Remove(s.EntryPoint(rec.Info.Bucket))
		Expect(other.GetBucketUncached(ctx, "", "b")).Error().To(MatchError(op.ErrNoSuchBucket))
	})

	It("holds an object and its versions, which are where Head and Shard say", func(ctx SpecContext) {
		rec := s.AddBucket("b", owner, func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketVersioned })
		at := time.Date(2026, 12, 23, 1, 2, 3, 0, time.UTC)
		v1 := meta.ObjKey{Name: "k", Instance: "v1"}
		st := s.AddObject(rec, v1, "one", op.PutParams{Mtime: at, Attrs: map[string][]byte{"user.rgw.x": []byte("attr")}})
		Expect(st.Size).To(BeEquivalentTo(3))
		Expect(st.Mtime).To(BeTemporally("==", at))
		s.AddObject(rec, meta.ObjKey{Name: "k", Instance: "v2"}, "two!", op.PutParams{})
		Expect(body(ctx, rec, k)).To(Equal("two!"))
		Expect(body(ctx, rec, v1)).To(Equal("one"))

		Expect(string(s.Site.Object(s.Head(rec, v1)).Data)).To(Equal("one"))
		Expect(s.Site.Object(s.Head(rec, k)).Xattrs).To(HaveKey(meta.AttrOLHInfo))
		pool, ns, shard := s.Shard(rec, "k")
		Expect(s.Site.ListEntries(pool, ns, shard, "k")).To(HaveLen(2))
		s.Site.Edit(pool, ns, shard, func(o *cephstate.Object) { clear(o.Omap) })
		res, err := other.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10, ListVersions: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Entries).To(BeEmpty())
	})

	It("holds an object of a bucket that has no index", func(ctx SpecContext) {
		site := cephsite.Stage(ctx, cephsite.Config{})
		site.EditZone("", func(p *meta.ZoneParams) {
			t := p.PlacementPools["default-placement"]
			t.IndexType = uint8(meta.IndexIndexless)
			p.PlacementPools["default-placement"] = t
		})
		blind, err := site.Open(ctx, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		rec := blind.AddBucket("b", owner, nil)
		Expect(rec.Info.Layout.Current.Layout.Type).To(Equal(meta.IndexIndexless))
		blind.AddObject(rec, k, "data", op.PutParams{})
		blind.Settle(rec)
		Expect(string(site.Object(blind.Head(rec, k)).Data)).To(Equal("data"))
	})

	It("holds an upload with its parts, whose record is where UploadMeta says", func(ctx SpecContext) {
		rec := s.AddBucket("b", owner, nil)
		up := s.AddUpload(rec, k, op.UploadParams{Owner: owner}, "one", "two!")
		got, err := other.GetUpload(ctx, rec, k, up.ID)
		Expect(err).NotTo(HaveOccurred())
		res, err := other.ListParts(ctx, got, 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Parts).To(HaveExactElements(HaveField("Size", BeEquivalentTo(3)), HaveField("Size", BeEquivalentTo(4))))

		pool, ns, oid := s.UploadMeta(up)
		s.Site.Edit(pool, ns, oid, func(o *cephstate.Object) { delete(o.Omap, "part.00000002") })
		res, err = other.ListParts(ctx, got, 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Parts).To(HaveLen(1))
	})

	It("holds the usage a spec adds, and tells what the gateway logged", func(ctx SpecContext) {
		rec := op.UsageRecord{
			User: "alice", Owner: "alice", Bucket: "b", Epoch: 1798000000 / 3600 * 3600,
			Total: op.UsageData{BytesSent: 5, Ops: 1, SuccessfulOps: 1}, Categories: map[string]op.UsageData{"get_obj": {BytesSent: 5, Ops: 1, SuccessfulOps: 1}},
		}
		s.AddUsage(rec)
		got, _, err := other.ReadUsage(ctx, "alice", "", 0, 1<<62, 10, &op.UsageIter{})
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal([]op.UsageRecord{rec}))

		Expect(s.Usage()).To(BeEmpty())
		s.Env().Usage.Log(ctx, op.UsageEntry{Owner: owner, Category: "put_obj", Ops: 1})
		Expect(s.Usage()).To(Equal([]op.UsageEntry{{Owner: owner, Category: "put_obj", Ops: 1}}))
	})

	It("holds a realm and a period", func(ctx SpecContext) {
		s.AddRealm(meta.Realm{ID: "r2", Name: "second", CurrentPeriod: "p2"})
		s.AddPeriod(meta.Period{ID: "p2", Epoch: 3, RealmID: "r2"})
		s.SetDefaultRealm("r2")
		Expect(other.GetRealm(ctx, "", "second")).To(HaveField("ID", "r2"))
		Expect(other.GetPeriod(ctx, "r2", "p2", 0)).To(HaveField("Epoch", BeEquivalentTo(3)))
		id, _, err := other.ListRealms(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(id).To(Equal("r2"))
	})

	It("shares its site with gateways that die, each on a connection of its own", func(ctx SpecContext) {
		rec := s.AddBucket("b", owner, nil)
		s.Site.ResetCounters()
		pool, ns, oid := s.Head(rec, meta.ObjKey{Name: "k4"})
		s.Site.BeforeWrite(pool, ns, oid, func(o *cephstate.Object) { Expect(o).To(BeNil()) })
		var left []string
		for n := 1; ; n++ {
			Expect(n).To(BeNumerically("<", 20), "a sweep that does not end")
			key := meta.ObjKey{Name: "k" + strconv.Itoa(n)}
			g := s.Site.Gateway(ctx, nil, driver.Options{})
			death := g.Tap.On(cephtap.Writes).Skip(n - 1).MayTakeNone().
				Before(func(context.Context, cephtap.Op) { Expect(g.Tap.Direct.Close()).To(Succeed()) }).Send()
			_, err := g.PutObject(ctx, rec, key, io.NopCloser(strings.NewReader("data")), op.PutParams{Size: 4})
			g.Settle(rec, key)
			left = append(left, body(ctx, rec, key))
			if death.Hits() == 0 {
				Expect(err).NotTo(HaveOccurred(), "a gateway that lived")
				break
			}
		}
		Expect(left).To(Equal([]string{"-", "-", "data", "data"}), "dead at its prepare, at the head and at its completion, and one that lived")
		Expect(s.Site.Writes(s.Head(rec, meta.ObjKey{Name: "k4"}))).To(Equal(1), "the site's counters see a gateway's writes, and so do its functions, or the spec fails")
		pool, ns, oid = s.Shard(rec, "k2")
		Expect(s.Site.PendingEntries(pool, ns, oid)).To(ContainElement(HaveField("Key.Name", "k2")), "what the gateway that died at the head left")
	})

	It("settles a gateway that died once the write it died at has failed, and no sooner", func(ctx SpecContext) {
		rec, key := s.AddBucket("b", owner, nil), meta.ObjKey{Name: "k"}
		g := s.Site.Gateway(ctx, nil, driver.Options{})
		dead, goOn := make(chan struct{}), make(chan struct{})
		death := g.Tap.On(cephtap.Writes).Skip(2).Before(func(context.Context, cephtap.Op) {
			Expect(g.Tap.Direct.Close()).To(Succeed())
			close(dead)
			<-goOn
		}).Send()
		Expect(g.PutObject(ctx, rec, key, strings.NewReader("data"), op.PutParams{Size: 4})).Error().NotTo(HaveOccurred())
		Eventually(dead).WithTimeout(5 * time.Second).Should(BeClosed())
		settled := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(settled)
			g.Settle(rec, key)
		}()
		Consistently(settled).WithTimeout(50 * time.Millisecond).ShouldNot(BeClosed())
		close(goOn)
		Eventually(settled).WithTimeout(5 * time.Second).Should(BeClosed())
		Expect(death.Hits()).To(Equal(1))
	})

	It("does not close the connection every spec shares", func(ctx SpecContext) {
		Expect(s.Site.Direct.Close()).To(MatchError(ContainSubstring("a gateway that dies has one of its own")))
		Expect(other.GetUser(ctx, meta.UserID{ID: "nobody"})).Error().To(MatchError(op.ErrNoSuchUser), "the connection lives")
	})
})

var _ = Describe("a site at its spec's end", Ordered, cephtest.CheckCluster, func() {
	var pools []meta.Pool
	stored := func(ctx context.Context) (all []string) {
		GinkgoHelper()
		for _, at := range pools {
			p, err := cephlink.Cluster().Pool(ctx, at.Name, at.NS)
			Expect(err).NotTo(HaveOccurred())
			Expect(p.ListObjects(ctx, func(oid, _ string) error {
				all = append(all, at.NS+" "+oid)
				return nil
			})).To(Succeed())
			Expect(p.Close()).To(Succeed())
		}
		return all
	}
	It("has been in use", func(ctx SpecContext) {
		s := cephsite.New(ctx, cephsite.Config{})
		s.AddUser(alice())
		rec := s.AddBucket("b", meta.UserOwner(meta.UserID{ID: "alice"}), nil)
		s.AddObject(rec, meta.ObjKey{Name: "_under"}, strings.Repeat("x", 5<<20), op.PutParams{})
		s.AddUpload(rec, meta.ObjKey{Name: "k"}, op.UploadParams{}, "one")
		p := s.ZoneParams()
		target := p.PlacementPools["default-placement"]
		pools = []meta.Pool{
			*target.StorageClasses[meta.StorageClassStandard].DataPool, target.IndexPool, target.DataExtraPool,
			p.DomainRoot, p.ControlPool, p.GCPool, p.LCPool, p.LogPool, p.UserUIDPool, p.UserKeysPool, s.Site.Place(meta.RootPool, ""),
			{Name: p.UserKeysPool.Name, NS: p.UserKeysPool.NS + radosclient.KeyHolderNSSuffix},
		}
		Expect(len(stored(ctx))).To(BeNumerically(">", 15))
	})
	It("leaves nothing", func(ctx SpecContext) {
		Expect(pools).NotTo(BeEmpty())
		Expect(stored(ctx)).To(BeEmpty())
	})
})
