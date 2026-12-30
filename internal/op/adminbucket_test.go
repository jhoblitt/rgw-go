//go:build integration

package op_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("admin bucket ops", cephtest.CheckCluster, func() {
	const acct = "RGW00000000000000001"
	var (
		store *cephsite.Store
		env   *op.Env
	)
	encodeACL := func(owner meta.Owner, name string) []byte {
		e := denc.NewEncoder()
		acl.DefaultPolicy(owner, name).Encode(e, denc.Squid)
		return e.Bytes()
	}
	decodeACL := func(b []byte) acl.Policy {
		GinkgoHelper()
		d := denc.NewDecoder(b)
		p := acl.DecodePolicy(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		return p
	}
	uid := func(id string) meta.UserID { return meta.UserID{ID: id} }
	createBucket := func(ctx context.Context, name, owner string) *op.BucketRecord {
		GinkgoHelper()
		o := meta.UserOwner(uid(owner))
		rec, err := store.CreateBucket(ctx, op.CreateBucketParams{
			Name: name, Owner: o, Zonegroup: store.ZoneGroup().ID,
			Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs:     map[string][]byte{meta.AttrACL: encodeACL(o, "This is "+owner)},
			Quota:     meta.Quota{MaxSize: -1, MaxObjects: -1},
		})
		Expect(err).NotTo(HaveOccurred())
		return rec
	}
	putObject := func(ctx context.Context, bucket, key string) {
		GinkgoHelper()
		rec, err := store.GetBucket(ctx, "", bucket)
		Expect(err).NotTo(HaveOccurred())
		store.AddObject(rec, meta.ObjKey{Name: key}, "hello", op.PutParams{})
	}
	// headOf matches the head of key in rec's bucket.
	headOf := func(rec *op.BucketRecord, key meta.ObjKey) cephtap.Match { return store.Site.At(store.Head(rec, key)) }
	// ofIndex matches what is sent to a bucket's index.
	ofIndex := func(o cephtap.Op) bool { return strings.HasPrefix(o.OID, ".dir.") }
	// ofObjects matches what is sent to rec's objects.
	ofObjects := func(rec *op.BucketRecord) cephtap.Match {
		pool, ns, _ := store.Head(rec, meta.ObjKey{Name: "k"})
		return cephtap.In(store.Site.Place(pool, ns))
	}
	// lead makes the entry point of tenant/name lead to the bucket to, there or
	// not, with attrs.
	lead := func(tenant, name string, to meta.BucketID, attrs map[string][]byte) {
		e := denc.NewEncoder()
		meta.BucketEntryPoint{Bucket: to, Owner: meta.UserOwner(uid("admin")), Linked: true}.Encode(e, store.Release())
		pool, ns, oid := store.EntryPoint(meta.BucketID{Tenant: tenant, Name: name})
		store.Site.Store(pool, ns, oid, &cephstate.Object{Data: e.Bytes(), Xattrs: attrs})
	}
	BeforeEach(func(ctx SpecContext) {
		store = cephsite.New(ctx, cephsite.Config{})
		for _, u := range []struct{ id, caps, account string }{
			{"admin", "buckets=*;users=*", ""},
			{"test-user1", "", ""},
			{"test-user2", "", ""},
			{"acctuser", "", acct},
		} {
			info := meta.NewUserInfo()
			info.UserID = uid(u.id)
			info.DisplayName = "This is " + u.id
			info.AccountID = u.account
			if u.caps != "" {
				Expect(info.Caps.AddString(u.caps)).To(Succeed())
			}
			store.AddUser(info)
		}
		store.AddAccount(meta.AccountInfo{ID: acct, Name: "acme"})
		env = &op.Env{
			Zone: store, Users: store, Accounts: store, Buckets: store, Objects: store, Multipart: store,
			Stats: store, BucketAdmin: store, Metadata: store, Usage: store, Metrics: op.NopMetrics{},
		}
		createBucket(ctx, "test", "admin")
	})
	runAs := func(ctx context.Context, o op.Op, caps meta.Caps) error {
		u := meta.NewUserInfo()
		u.UserID = uid("admin")
		u.Caps = caps
		return op.Run(ctx, o, &op.Request{Env: env, Identity: op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps}})
	}
	run := func(ctx context.Context, o op.Op) error {
		return runAs(ctx, o, meta.Caps{"buckets": meta.CapAll})
	}
	runBody := func(ctx context.Context, o op.Op, body string) error {
		caps := meta.Caps{"buckets": meta.CapAll}
		u := meta.NewUserInfo()
		u.UserID = uid("admin")
		r := &op.Request{
			Env: env, Identity: op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps},
			Body: strings.NewReader(body), ContentLength: int64(len(body)),
		}
		return op.Run(ctx, o, r)
	}

	Describe("info", func() {
		It("returns a single bucket's stats, NoSuchBucket when absent", func(ctx SpecContext) {
			putObject(ctx, "test", "k1")
			o := op.NewBucketInfo()
			o.Bucket = "test"
			o.Stats = true
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.Single).NotTo(BeNil())
			Expect(o.Single.Rec.Info.Bucket.Name).To(Equal("test"))
			Expect(o.Single.HasIndex).To(BeTrue())
			Expect(o.Single.Index.Categories).To(HaveKeyWithValue("rgw.main", op.CategoryStats{Size: 5, SizeRounded: 4096, SizeUtilized: 5, NumObjects: 1}))
			Expect(o.Single.Tags).To(BeNil())
			o = op.NewBucketInfo()
			o.Bucket = "foo"
			Expect(run(ctx, o)).To(MatchError(op.ErrNoSuchBucket))
		})
		It("answers a failed listing with its error", func(ctx SpecContext) {
			store.Site.On(cephtap.Is(cephtap.KindList)).Refuse(cephtap.EIO)
			err := run(ctx, op.NewBucketInfo())
			Expect(err).To(MatchError(ContainSubstring("list objects: input/output error")))
			Expect(op.AsError(err)).To(Equal(op.ErrUnknown))
		})
		It("reads no index stats for another zonegroup's bucket", func(ctx SpecContext) {
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			rec.Info.Zonegroup = "elsewhere"
			Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
			index := store.Site.Record(ofIndex)
			o := op.NewBucketInfo()
			o.Bucket = "test"
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.Single.HasIndex).To(BeFalse())
			Expect(index.Ops()).To(BeEmpty())
		})
		It("decodes the bucket's tags", func(ctx SpecContext) {
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			var set tags.Set
			Expect(set.Add("k", "v", tags.MaxBucketTags)).To(Succeed())
			e := denc.NewEncoder()
			set.Encode(e, denc.Squid)
			Expect(store.PutBucketAttrs(ctx, rec, map[string][]byte{tags.Attr: e.Bytes()}, nil)).To(Succeed())
			o := op.NewBucketInfo()
			o.Bucket = "test"
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.Single.Tags).To(Equal(&set))
		})
		It("finds a tenanted bucket named tenant/name", func(ctx SpecContext) {
			_, err := store.CreateBucket(ctx, op.CreateBucketParams{Tenant: "t1", Name: "tb", Owner: meta.UserOwner(uid("admin")), Zonegroup: store.ZoneGroup().ID})
			Expect(err).NotTo(HaveOccurred())
			o := op.NewBucketInfo()
			o.Bucket = "t1/tb"
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.Single.Rec.Info.Bucket.Tenant).To(Equal("t1"))
		})
		It("lists every bucket, and a user's with or without stats, paged", func(ctx SpecContext) {
			createBucket(ctx, "b2", "test-user1")
			o := listInfo()
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.names).To(ConsistOf("test", "b2"))
			Expect(o.Single).To(BeNil())
			Expect(o.stats).To(BeNil())

			o = listInfo()
			o.UID = uid("test-user1")
			o.UIDGiven = true
			o.Stats = true
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.stats).To(HaveLen(1))
			Expect(o.stats[0].Rec.Info.Owner).To(Equal(meta.UserOwner(uid("test-user1"))))
			Expect(o.Paged).To(BeFalse())

			createBucket(ctx, "b3", "test-user1")
			o = listInfo()
			o.UID = uid("test-user1")
			o.UIDGiven = true
			o.MaxEntries = 1
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.Paged).To(BeTrue())
			Expect(o.names).To(Equal([]string{"b2"}))
			Expect(o.Count).To(Equal(uint64(1)))
			Expect(o.Truncated).To(BeTrue())
			Expect(o.NextMarker).To(Equal("b2"))

			next := listInfo()
			next.UID, next.UIDGiven, next.MaxEntries, next.Marker = o.UID, true, 1, o.NextMarker
			o = next
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.names).To(Equal([]string{"b3"}))
			Expect(o.Truncated).To(BeFalse())

			o = listInfo()
			o.UID = uid("nosuch")
			o.UIDGiven = true
			Expect(run(ctx, o)).To(MatchError(op.ErrNoSuchKey))
		})
		DescribeTable("pages a user's buckets by the chunk and by what max-entries leaves",
			func(ctx SpecContext, maxEntries uint32, listed int, truncated bool, pages []int) {
				names := []string{"b1", "b2", "b3", "b4", "b5"}
				for _, n := range names {
					createBucket(ctx, n, "test-user1")
				}
				env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "2"})
				lists := &bucketPages{UserStore: store}
				env.Users = lists
				o := listInfo()
				o.UID, o.UIDGiven, o.MaxEntries = uid("test-user1"), true, maxEntries
				Expect(run(ctx, o)).To(Succeed())
				Expect(o.names).To(Equal(names[:listed]))
				Expect(o.Count).To(BeEquivalentTo(listed))
				Expect(o.Truncated).To(Equal(truncated))
				if truncated {
					Expect(o.NextMarker).To(Equal(names[listed-1]))
				} else {
					Expect(o.NextMarker).To(BeEmpty())
				}
				Expect(lists.asked).To(Equal(pages))
			},
			Entry("without max-entries", uint32(0), 5, false, []int{2, 2, 2}),
			Entry("fewer than a chunk", uint32(1), 1, true, []int{1}),
			Entry("a chunk", uint32(2), 2, true, []int{2}),
			Entry("a chunk and one", uint32(3), 3, true, []int{2, 1}),
			Entry("two chunks", uint32(4), 4, true, []int{2, 2}),
			Entry("exactly as many as there are", uint32(5), 5, false, []int{2, 2, 1}),
			Entry("more than there are", uint32(6), 5, false, []int{2, 2, 2}),
		)
		It("ends the listing of a user's buckets when the request's context does", func(ctx SpecContext) {
			createBucket(ctx, "b1", "test-user1")
			createBucket(ctx, "b2", "test-user1")
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "1"})
			c, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			lists := &bucketPages{UserStore: store, after: cancel}
			env.Users = lists
			o := listInfo()
			o.UID, o.UIDGiven = uid("test-user1"), true
			Expect(run(c, o)).To(MatchError(context.Canceled))
			Expect(lists.asked).To(HaveLen(2), "the second is refused")
			Expect(o.pages).To(Equal(1))
		})
		It("lists every bucket with stats, the tenanted ones split at the slash", func(ctx SpecContext) {
			_, err := store.CreateBucket(ctx, op.CreateBucketParams{Tenant: "t1", Name: "tb", Owner: meta.UserOwner(uid("admin")), Zonegroup: store.ZoneGroup().ID})
			Expect(err).NotTo(HaveOccurred())
			o := listInfo()
			o.Stats = true
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.stats).To(HaveLen(2))
			names := []string{o.stats[0].Rec.Info.Bucket.Tenant + "/" + o.stats[0].Rec.Info.Bucket.Name, o.stats[1].Rec.Info.Bucket.Tenant + "/" + o.stats[1].Rec.Info.Bucket.Name}
			Expect(names).To(ConsistOf("/test", "t1/tb"))
		})
		It("lists an account user's buckets as the account's", func(ctx SpecContext) {
			_, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "ab", Owner: meta.AccountOwner(acct), Zonegroup: store.ZoneGroup().ID})
			Expect(err).NotTo(HaveOccurred())
			o := listInfo()
			o.UID = uid("acctuser")
			o.UIDGiven = true
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.names).To(Equal([]string{"ab"}))
		})
		DescribeTable("hands over each page of a listing before it reads the next, and ends at the one that fails",
			func(ctx SpecContext, ofUser bool, what cephtap.Match) {
				names := []string{"b1", "b2", "b3", "b4"}
				for _, n := range names {
					createBucket(ctx, n, "test-user1")
				}
				env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "2"})
				op.SetBucketMetadataPage(2)
				DeferCleanup(op.SetBucketMetadataPage, 1000)
				list := func() *listing {
					o := listInfo()
					if o.UIDGiven = ofUser; ofUser {
						o.UID = uid("test-user1")
					}
					return o
				}
				o, held := list(), []int{}
				o.Page = func(stats []op.BucketStatsData, page []string) error {
					held = append(held, len(page))
					return o.keep(stats, page)
				}
				reads := store.Site.Record(what)
				last, first := 0, 0
				o.after = func() {
					Expect(len(reads.Ops())).To(BeNumerically(">", last), "page %d is read once the one before it is out", o.pages)
					last = len(reads.Ops())
					if first == 0 {
						first = last
					}
				}
				Expect(run(ctx, o)).To(Succeed())
				Expect(o.pages).To(BeNumerically(">", 1))
				Expect(held).To(HaveEach(BeNumerically("<=", 2)))
				Expect(o.names).To(ContainElements(names))

				o = list()
				o.after = sync.OnceFunc(func() { store.Site.On(what).Refuse(cephtap.ETIMEDOUT) })
				Expect(run(ctx, o)).To(MatchError(op.ErrRequestTimedOut))
				Expect(o.pages).To(Equal(1))

				broken := errors.New("the client has gone")
				o = list()
				o.Page = func([]op.BucketStatsData, []string) error { return broken }
				reads = store.Site.Record(what)
				Expect(run(ctx, o)).To(MatchError(broken))
				Expect(reads.Ops()).To(HaveLen(first), "the reads of one page")
			},
			Entry("of a user's buckets", true, cephtap.Calls("list_buckets")),
			Entry("of every bucket", false, cephtap.Is(cephtap.KindList)),
		)
	})

	Describe("link and unlink", func() {
		It("links a bucket to another user, checks the id, renames, and unlinks", func(ctx SpecContext) {
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			l := op.NewLinkBucket()
			l.UID = uid("test-user2")
			l.Bucket = "test"
			l.BucketID = rec.Info.Bucket.ID
			Expect(run(ctx, l)).To(Succeed())
			got, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.Owner).To(Equal(meta.UserOwner(l.UID)))
			Expect(decodeACL(got.Attrs[meta.AttrACL]).Owner).To(Equal(acl.Owner{ID: meta.ParseOwner("test-user2"), DisplayName: "This is test-user2"}))

			l.BucketID = "wrong"
			Expect(run(ctx, l)).To(MatchError(op.ErrNoSuchKey), "a bucket id loads that instance, rgw_bucket.cc:196-197 and rgw_sal_rados.cc:616-629")

			l = op.NewLinkBucket()
			l.UID = uid("test-user2")
			l.Bucket = "test"
			l.NewBucketName = "renamed"
			Expect(run(ctx, l)).To(Succeed())
			_, err = store.GetBucket(ctx, "", "test")
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
			got, err = store.GetBucket(ctx, "", "renamed")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.Bucket.ID).To(Equal(rec.Info.Bucket.ID))

			u := op.NewUnlinkBucket()
			u.UID = uid("test-user2")
			u.Bucket = "renamed"
			Expect(run(ctx, u)).To(Succeed())
			got, err = store.GetBucket(ctx, "", "renamed")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.EntryPoint.Linked).To(BeFalse())

			Expect(run(ctx, &op.LinkBucket{Bucket: "renamed"})).To(MatchError(op.ErrInvalidArgument), "needs uid or account-id")
			Expect(run(ctx, &op.UnlinkBucket{Bucket: "renamed"})).To(MatchError(op.ErrInvalidArgument), "needs uid or account-id")
			l = op.NewLinkBucket()
			l.UID = uid("acctuser")
			l.Bucket = "renamed"
			Expect(run(ctx, l)).To(MatchError(op.ErrInvalidArgument), "account users cannot own buckets")
			l = op.NewLinkBucket()
			l.UID = uid("test-user2")
			l.Bucket = "nosuch"
			Expect(run(ctx, l)).To(MatchError(op.ErrNoSuchKey))
			l = op.NewLinkBucket()
			l.UID = uid("nosuch")
			l.Bucket = "renamed"
			Expect(run(ctx, l)).To(MatchError(op.ErrNoSuchKey), "load_user's ENOENT")
		})
		It("refuses a rename onto a name another bucket holds, changing nothing", func(ctx SpecContext) {
			other := createBucket(ctx, "taken", "test-user1")
			l := op.NewLinkBucket()
			l.UID = uid("test-user2")
			l.Bucket = "test"
			l.NewBucketName = "taken"
			Expect(run(ctx, l)).To(MatchError(op.ErrBucketAlreadyExists))
			got, err := store.GetBucket(ctx, "", "taken")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.Bucket.ID).To(Equal(other.Info.Bucket.ID))
			got, err = store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.Owner).To(Equal(meta.UserOwner(uid("admin"))), "nothing written")
		})
		It("moves a tenanted bucket into the user's tenant, as the uid's tenant names the key", func(ctx SpecContext) {
			_, err := store.CreateBucket(ctx, op.CreateBucketParams{
				Tenant: "t1", Name: "tb", Owner: meta.UserOwner(uid("admin")), Zonegroup: store.ZoneGroup().ID,
				Attrs: map[string][]byte{meta.AttrACL: encodeACL(meta.UserOwner(uid("admin")), "A")},
			})
			Expect(err).NotTo(HaveOccurred())
			l := op.NewLinkBucket()
			l.UID = uid("test-user1")
			l.Bucket = "t1/tb"
			Expect(run(ctx, l)).To(Succeed())
			_, err = store.GetBucket(ctx, "t1", "tb")
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
			got, err := store.GetBucket(ctx, "", "tb")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.Owner).To(Equal(meta.UserOwner(uid("test-user1"))))
		})
		It("links to an account with the account's name as display name", func(ctx SpecContext) {
			l := op.NewLinkBucket()
			l.AccountID = acct
			l.Bucket = "test"
			Expect(run(ctx, l)).To(Succeed())
			got, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.Owner).To(Equal(meta.AccountOwner(acct)))
			Expect(decodeACL(got.Attrs[meta.AttrACL]).Owner.DisplayName).To(Equal("acme"))
			l.AccountID = "RGW00000000000000009"
			Expect(run(ctx, l)).To(MatchError(op.ErrNoSuchKey), "load_account_by_id's ENOENT")
		})
	})

	Describe("link by bucket id", func() {
		byID := func(ctx context.Context) error {
			GinkgoHelper()
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			l := op.NewLinkBucket()
			l.UID, l.Bucket, l.BucketID = uid("test-user2"), "test", rec.Info.Bucket.ID
			return run(ctx, l)
		}
		owner := func(ctx context.Context) meta.Owner {
			GinkgoHelper()
			got, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			return got.Info.Owner
		}
		It("links when no other name loads the bucket's id", func(ctx SpecContext) {
			createBucket(ctx, "other", "test-user1")
			Expect(byID(ctx)).To(Succeed())
			Expect(owner(ctx)).To(Equal(meta.UserOwner(uid("test-user2"))))
		})
		It("refuses when another name loads the bucket's id", func(ctx SpecContext) {
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			lead("", "other", rec.Info.Bucket, nil)
			Expect(byID(ctx)).To(MatchError(op.ErrBucketAlreadyExists))
			Expect(owner(ctx)).To(Equal(meta.UserOwner(uid("admin"))))
		})
		// alone checks that err is want without the store's own error, which names
		// what it failed on.
		alone := func(err, want error) {
			GinkgoHelper()
			Expect(err).To(MatchError(want))
			Expect(err.Error()).To(Equal(want.Error()))
			raw, kept := errors.AsType[*radosclient.Error](err)
			Expect(kept).To(BeFalse(), "the store's own error: %v", raw)
		}
		DescribeTable("refuses rather than link blind",
			func(ctx context.Context, want error) {
				store.Site.On(cephtap.Is(cephtap.KindList)).Refuse(cephtap.EIO)
				alone(byID(ctx), want)
				Expect(owner(ctx)).To(Equal(meta.UserOwner(uid("admin"))))
			},
			Entry("a listing that fails", op.ErrUnknown),
		)
		It("refuses when a listed name loads nothing", func(ctx SpecContext) {
			lead("", "ghost", meta.BucketID{Name: "ghost", ID: "gone.1", Marker: "gone.1"}, nil)
			Expect(byID(ctx)).To(MatchError(op.ErrConcurrentModification))
		})
		It("refuses when a listed bucket cannot be read", func(ctx SpecContext) {
			other := createBucket(ctx, "other", "test-user1")
			store.Site.On(cephtap.Reads, store.Site.At(store.EntryPoint(other.Info.Bucket))).Refuse(cephtap.EIO)
			alone(byID(ctx), op.ErrUnknown)
			Expect(owner(ctx)).To(Equal(meta.UserOwner(uid("admin"))))
		})
		It("refuses when the bucket's own name under another tenant loads its id", func(ctx SpecContext) {
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			lead("t1", "test", rec.Info.Bucket, nil)
			Expect(byID(ctx)).To(MatchError(op.ErrBucketAlreadyExists))
		})
		It("reads every page of the listing", func(ctx SpecContext) {
			// A thousand names a page, and one of the second page's loads test.
			pad := createBucket(ctx, "pad", "test-user1").Info.Bucket
			names := make([]string, 1100)
			for i := range names {
				names[i] = fmt.Sprintf("pad-%04d", i)
			}
			atOnce(names, func(n string) { lead("", n, pad, nil) })
			page, next, more, err := store.List(ctx, "bucket", "", 1000)
			Expect(err).NotTo(HaveOccurred())
			Expect(page).To(HaveLen(1000))
			Expect(more).To(BeTrue())
			page, _, _, err = store.List(ctx, "bucket", next, 1000)
			Expect(err).NotTo(HaveOccurred())
			last := page[slices.IndexFunc(page, func(n string) bool { return strings.HasPrefix(n, "pad-") })]
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			lead("", last, rec.Info.Bucket, nil)
			lists := store.Site.Record(cephtap.Is(cephtap.KindList))
			Expect(byID(ctx)).To(MatchError(op.ErrBucketAlreadyExists))
			Expect(len(lists.Ops())).To(BeNumerically(">=", 2))
		})
	})

	Describe("admin removal of a name that loads no bucket", func() {
		It("frees a dangling entry point through the store", func(ctx SpecContext) {
			ghost := meta.BucketID{Name: "ghost", ID: "gone.1", Marker: "gone.1"}
			lead("", "ghost", ghost, nil)
			d := op.NewRemoveBucketAdmin()
			d.Bucket = "ghost"
			Expect(run(ctx, d)).To(Succeed())
			Expect(store.Site.Object(store.EntryPoint(ghost))).To(BeNil())
			_, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred(), "and nothing else")

			// An unfinished rename of src reserved the name.
			i := op.RenameIntent{SrcName: "src", DstName: "ghost", Owner: "admin"}
			src := createBucket(ctx, "src", "admin")
			Expect(store.PutBucketAttrs(ctx, src, map[string][]byte{op.RenameIntentAttr: i.Encode()}, nil)).To(Succeed())
			ghost = src.Info.Bucket
			ghost.Name = "ghost"
			lead("", "ghost", ghost, map[string][]byte{op.RenameIntentAttr: i.Encode()})
			Expect(run(ctx, d)).To(MatchError(op.ErrConcurrentModification))
			Expect(store.Site.Object(store.EntryPoint(ghost))).NotTo(BeNil())
		})
		It("answers NoSuchBucket for a name without an entry point", func(ctx SpecContext) {
			d := op.NewRemoveBucketAdmin()
			d.Bucket = "ghost"
			Expect(run(ctx, d)).To(MatchError(op.ErrNoSuchBucket))
		})
	})

	Describe("link to a tenanted account", func() {
		It("keeps the bucket in the account's tenant", func(ctx SpecContext) {
			const tacct = "RGW00000000000000002"
			store.AddAccount(meta.AccountInfo{ID: tacct, Tenant: "t1", Name: "tacme"})
			o := meta.UserOwner(uid("admin"))
			_, err := store.CreateBucket(ctx, op.CreateBucketParams{
				Tenant: "t1", Name: "ab", Owner: o, Zonegroup: store.ZoneGroup().ID,
				Attrs: map[string][]byte{meta.AttrACL: encodeACL(o, "A")},
			})
			Expect(err).NotTo(HaveOccurred())
			l := op.NewLinkBucket()
			l.AccountID = tacct
			l.Bucket = "t1/ab"
			Expect(run(ctx, l)).To(Succeed())
			got, err := store.GetBucket(ctx, "t1", "ab")
			Expect(err).NotTo(HaveOccurred(), "radosgw would move it to the empty tenant")
			Expect(got.Info.Owner).To(Equal(meta.AccountOwner(tacct)))
			_, err = store.GetBucket(ctx, "", "ab")
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
		})
	})

	Describe("an unfinished rename", func() {
		mark := func(ctx context.Context, name string, i op.RenameIntent) {
			GinkgoHelper()
			rec := createBucket(ctx, name, "admin")
			Expect(store.PutBucketAttrs(ctx, rec, map[string][]byte{op.RenameIntentAttr: i.Encode()}, nil)).To(Succeed())
		}
		It("is completed by a retry naming the old name once only the new one loads", func(ctx SpecContext) {
			mark(ctx, "dst", op.RenameIntent{SrcName: "src", DstName: "dst", Owner: "test-user2"})
			l := op.NewLinkBucket()
			l.UID, l.Bucket, l.NewBucketName = uid("test-user2"), "src", "dst"
			Expect(run(ctx, l)).To(Succeed())
			got, err := store.GetBucket(ctx, "", "dst")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.Owner).To(Equal(meta.UserOwner(uid("test-user2"))))
		})
		DescribeTable("refuses every removal of the bucket while the rename is live, by either name",
			func(ctx context.Context, name string, remove func(*op.RemoveBucketAdmin)) {
				mark(ctx, name, op.RenameIntent{SrcName: "src", DstName: "dst", Owner: "test-user2"})
				putObject(ctx, name, "k1")
				d := op.NewRemoveBucketAdmin()
				d.Bucket = name
				remove(d)
				Expect(run(ctx, d)).To(MatchError(op.ErrConcurrentModification))
				rec, err := store.GetBucket(ctx, "", name)
				Expect(err).NotTo(HaveOccurred())
				res, err := store.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Entries).To(HaveLen(1), "nothing purged")
			},
			Entry("the old name, purging", "src", func(d *op.RemoveBucketAdmin) { d.PurgeObjects = true }),
			Entry("the old name, bypassing the GC", "src", func(d *op.RemoveBucketAdmin) { d.BypassGC = true }),
			Entry("the new name, purging", "dst", func(d *op.RemoveBucketAdmin) { d.PurgeObjects = true }),
			Entry("the new name, bypassing the GC", "dst", func(d *op.RemoveBucketAdmin) { d.BypassGC = true }),
		)
		It("refuses a removal without purge while the rename is live", func(ctx SpecContext) {
			mark(ctx, "src", op.RenameIntent{SrcName: "src", DstName: "dst", Owner: "test-user2"})
			d := op.NewRemoveBucketAdmin()
			d.Bucket = "src"
			Expect(run(ctx, d)).To(MatchError(op.ErrConcurrentModification))
			_, err := store.GetBucket(ctx, "", "src")
			Expect(err).NotTo(HaveOccurred())
		})
		It("refuses an S3 DeleteBucket while the rename is live, and allows it once the record is void", func(ctx SpecContext) {
			mark(ctx, "src", op.RenameIntent{SrcName: "src", DstName: "dst", Owner: "test-user2"})
			rec, err := store.GetBucket(ctx, "", "src")
			Expect(err).NotTo(HaveOccurred())
			u := meta.NewUserInfo()
			u.UserID = uid("admin")
			r := &op.Request{Env: env, BucketRec: rec, Identity: op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll}}
			Expect((&op.DeleteBucket{}).Execute(ctx, r)).To(MatchError(op.ErrConcurrentModification), "not taken as the store's lost race")
			_, err = store.GetBucket(ctx, "", "src")
			Expect(err).NotTo(HaveOccurred())
			createBucket(ctx, "dst", "test-user1")
			Expect((&op.DeleteBucket{}).Execute(ctx, r)).To(Succeed(), "another bucket holds the new name: the record is void")
			_, err = store.GetBucket(ctx, "", "src")
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
		})
		It("lets a removal go on once the record is void", func(ctx SpecContext) {
			mark(ctx, "src", op.RenameIntent{SrcName: "src", DstName: "dst", Owner: "test-user2"})
			createBucket(ctx, "dst", "test-user1")
			d := op.NewRemoveBucketAdmin()
			d.Bucket, d.PurgeObjects = "src", true
			Expect(run(ctx, d)).To(Succeed())
		})
		DescribeTable("is not taken up by a request it does not record",
			func(ctx context.Context, i op.RenameIntent, bucket, newName string) {
				mark(ctx, "dst", i)
				l := op.NewLinkBucket()
				l.UID, l.Bucket, l.NewBucketName = uid("test-user2"), bucket, newName
				Expect(run(ctx, l)).To(MatchError(op.ErrNoSuchKey))
				got, err := store.GetBucket(ctx, "", "dst")
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Info.Owner).To(Equal(meta.UserOwner(uid("admin"))))
			},
			Entry("another old name", op.RenameIntent{SrcName: "other", DstName: "dst"}, "src", "dst"),
			Entry("another new name", op.RenameIntent{SrcName: "src", DstName: "elsewhere"}, "src", "dst"),
			Entry("no new name", op.RenameIntent{SrcName: "src", DstName: "dst"}, "src", ""),
		)
	})

	// refusedDelete is what the S3 DeleteBucket of "test" by its owner answers,
	// the bucket still there after it.
	refusedDelete := func(ctx context.Context) error {
		GinkgoHelper()
		rec, err := store.GetBucket(ctx, "", "test")
		Expect(err).NotTo(HaveOccurred())
		u := meta.NewUserInfo()
		u.UserID = uid("admin")
		env.Authz = op.OwnerOnly{} // asked again once the bucket has changed
		r := &op.Request{Env: env, BucketRec: rec, Identity: op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll}}
		err = (&op.DeleteBucket{}).Execute(ctx, r)
		_, gerr := store.GetBucketInstanceUncached(ctx, rec.Info.Bucket)
		Expect(gerr).NotTo(HaveOccurred(), "the bucket stays")
		return err
	}
	testBucket := func(ctx context.Context) meta.BucketID {
		GinkgoHelper()
		rec, err := store.GetBucket(ctx, "", "test")
		Expect(err).NotTo(HaveOccurred())
		return rec.Info.Bucket
	}
	It("answers an S3 DeleteBucket that lost its entry point after claiming the bucket with 409", func(ctx SpecContext) {
		store.Site.On(cephtap.Writes, store.Site.At(store.EntryPoint(testBucket(ctx)))).Times(1).Before(func(ctx context.Context, _ cephtap.Op) {
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			Expect(store.UnlinkBucketOwner(ctx, rec, meta.UserOwner(uid("admin")))).To(Succeed())
		}).Send()
		err := refusedDelete(ctx)
		Expect(err).To(MatchError(op.ErrConcurrentModification), "the bucket stays, so not success")
		Expect(err).To(MatchError(op.ErrRemovalRaced))
	})
	It("answers an S3 DeleteBucket the store refuses for an unfinished rename with 409", func(ctx SpecContext) {
		store.Site.On(cephtap.Writes, store.Site.At(store.Instance(testBucket(ctx)))).Times(1).Before(func(ctx context.Context, _ cephtap.Op) {
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			i := op.RenameIntent{SrcName: "test", DstName: "dst", Owner: "test-user2"}
			Expect(store.PutBucketAttrs(ctx, rec, map[string][]byte{op.RenameIntentAttr: i.Encode()}, nil)).To(Succeed())
		}).Send()
		err := refusedDelete(ctx)
		Expect(err).To(MatchError(op.ErrConcurrentModification), "not the lost race taken as success")
		Expect(err).To(MatchError(op.ErrRenamePending))
	})
	It("answers an S3 DeleteBucket of a bucket another name loads with 409", func(ctx SpecContext) {
		// As radosgw's rename to other leaves it, stopped before it removed the
		// old name: gone from its owner's list, with an instance at each name.
		b := testBucket(ctx)
		Expect(store.UnlinkRemovedBucket(ctx, meta.UserOwner(uid("admin")), b)).To(Succeed())
		other := meta.BucketID{Name: "other", ID: b.ID, Marker: b.Marker}
		pool, ns, oid := store.Instance(other)
		store.Site.Store(pool, ns, oid, store.Site.Object(store.Instance(b)).Clone())
		lead("", "other", other, nil)
		err := refusedDelete(ctx)
		Expect(err).To(MatchError(op.ErrConcurrentModification), "not the lost race taken as success")
		Expect(err).To(MatchError(op.ErrNamedElsewhere))
	})

	Describe("remove", func() {
		It("removes a bucket, purging objects only when asked", func(ctx SpecContext) {
			putObject(ctx, "test", "k1")
			d := op.NewRemoveBucketAdmin()
			d.Bucket = "test"
			Expect(run(ctx, d)).To(MatchError(op.ErrBucketNotEmpty))
			d.PurgeObjects = true
			Expect(run(ctx, d)).To(Succeed())
			Expect(run(ctx, d)).To(MatchError(op.ErrNoSuchBucket))
		})
		It("purges with bypass-gc whatever purge-objects says", func(ctx SpecContext) {
			putObject(ctx, "test", "k1")
			d := op.NewRemoveBucketAdmin()
			d.Bucket = "test"
			d.BypassGC = true
			Expect(run(ctx, d)).To(Succeed(), "remove_bucket takes remove_bypass_gc without consulting delete_children, rgw_bucket.cc:1303-1304")
			_, err := store.GetBucket(ctx, "", "test")
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
			Expect(run(ctx, d)).To(MatchError(op.ErrNoSuchBucket))
		})
		It("leaves the bucket when the bypass-gc data pass fails", func(ctx SpecContext) {
			putObject(ctx, "test", "k1")
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			store.Site.On(cephtap.Calls("bucket_list")).Refuse(cephtap.EIO)
			d := op.NewRemoveBucketAdmin()
			d.Bucket = "test"
			d.BypassGC = true
			Expect(run(ctx, d)).To(MatchError(op.ErrUnknown))
			_, err = store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred(), "remove_bypass_gc returns before remove, rgw_sal_rados.cc:483-590")
			st, err := store.StatObject(ctx, rec, meta.ObjKey{Name: "k1"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue())
			store.Site.Remove(store.Shard(rec, "k1"))
			Expect(run(ctx, d)).To(MatchError(op.ErrNoSuchBucket), "the op answers every -ENOENT as NoSuchBucket, rgw_rest_bucket.cc:245-247")
		})
		It("refuses another zonegroup's bucket with PermanentRedirect", func(ctx SpecContext) {
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			rec.Info.Zonegroup = "elsewhere"
			Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
			d := op.NewRemoveBucketAdmin()
			d.Bucket = "test"
			d.PurgeObjects = true
			Expect(run(ctx, d)).To(MatchError(op.ErrPermanentRedirect))
			_, err = store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
		})
		It("refuses another zonegroup's bucket in the bypass-gc purge before its data pass", func(ctx SpecContext) {
			putObject(ctx, "test", "k1")
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			rec.Info.Zonegroup = "elsewhere"
			Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
			sent := store.Site.Record(ofObjects(rec))
			d := op.NewRemoveBucketAdmin()
			d.Bucket, d.BypassGC = "test", true
			Expect(run(ctx, d)).To(MatchError(op.ErrPermanentRedirect))
			Expect(sent.Ops()).To(BeEmpty(), "the data pass deletes the tails")
			st, err := store.StatObject(ctx, rec, meta.ObjKey{Name: "k1"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue(), "k1 was deleted")
		})
		It("refuses a bucket with an empty zonegroup id, which remove_bucket compares as a raw id where S3 serves it", func(ctx SpecContext) {
			Expect(store.ZoneGroup().IsMaster).To(BeTrue(), "RGWZoneGroup::equals places an empty id in a master zonegroup")
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			rec.Info.Zonegroup = ""
			Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
			d := op.NewRemoveBucketAdmin()
			d.Bucket = "test"
			Expect(run(ctx, d)).To(MatchError(op.ErrPermanentRedirect), "rgw_bucket.cc:1296 at v19.2.6, :1458 at v20.2.4")
			_, err = store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
		})
		It("completes a purge that failed partway when retried", func(ctx SpecContext) {
			putObject(ctx, "test", "k1")
			putObject(ctx, "test", "k2")
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			first, second := headOf(rec, meta.ObjKey{Name: "k1"}), headOf(rec, meta.ObjKey{Name: "k2"})
			store.Site.On(cephtap.Calls("obj_remove"), func(o cephtap.Op) bool { return first(o) || second(o) }).Skip(1).Refuse(cephtap.EIO)
			d := op.NewRemoveBucketAdmin()
			d.Bucket = "test"
			d.PurgeObjects = true
			Expect(run(ctx, d)).To(MatchError(op.ErrUnknown))
			res, err := store.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Entries).To(HaveLen(1), "one of the two is left")
			Expect(run(ctx, d)).To(Succeed())
			_, err = store.GetBucket(ctx, "", "test")
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
		})
		Describe("of a bucket whose versioning is or was enabled, or that has object lock", func() {
			fill := func(ctx context.Context, flags uint32) *op.BucketRecord {
				return fillVersions(ctx, store, "test", flags)
			}
			left := func(ctx context.Context) []meta.ObjKey { return versionsIn(ctx, store, "test") }
			remove := func(bypass bool) *op.RemoveBucketAdmin {
				d := op.NewRemoveBucketAdmin()
				d.Bucket = "test"
				d.PurgeObjects, d.BypassGC = !bypass, bypass
				return d
			}
			DescribeTable("removes every version by its own instance and then the bucket, reading no retention or legal hold",
				func(ctx context.Context, flags uint32, bypass bool) {
					rec := fill(ctx, flags)
					Expect(left(ctx)).To(HaveLen(map[bool]int{true: 4, false: 2}[rec.Info.Versioned()]))
					var claimed []bool
					stop := store.Site.Before(func(ctx context.Context, _ cephtap.Op) {
						now, err := store.GetBucketUncached(ctx, "", "test")
						claimed = append(claimed, err == nil && now.Attrs[op.RemovingAttr] != nil)
					}, cephtap.Calls("obj_remove"), headOf(rec, meta.ObjKey{Name: "pre"}))
					Expect(run(ctx, remove(bypass))).To(Succeed())
					stop()
					Expect(claimed).To(Equal([]bool{true}), "the bucket is claimed before its objects go")
					_, err := store.GetBucket(ctx, "", "test")
					Expect(err).To(MatchError(op.ErrNoSuchBucket))
					pool, ns, _ := store.Head(rec, meta.ObjKey{Name: "k"})
					objects := slices.Collect(maps.Keys(store.Site.Objects(pool, ns)))
					if bypass {
						Expect(objects).To(BeEmpty(), "the bypass-gc data pass takes the tail itself")
						return
					}
					Expect(objects).To(HaveExactElements(ContainSubstring("_shadow_")), "pre's tail is the garbage collector's")
				},
				Entry("purge-objects, versioning enabled", uint32(meta.BucketVersioned), false),
				Entry("purge-objects, versioning suspended", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), false),
				Entry("purge-objects, object lock", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled), false),
				Entry("purge-objects, object lock without versioning, which radosgw never writes and purges as unversioned",
					uint32(meta.BucketObjLockEnabled), false),
				Entry("bypass-gc, versioning enabled", uint32(meta.BucketVersioned), true),
				Entry("bypass-gc, versioning suspended", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), true),
				Entry("bypass-gc, object lock", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled), true),
			)
			DescribeTable("lists again the versions the store recorded as unlisted before it lists the bucket, going on when that fails",
				func(ctx context.Context, refused bool) {
					rec := fill(ctx, meta.BucketVersioned)
					records := cephtap.Object("rgw-go.unlisted." + rec.Info.Bucket.ID)
					if refused {
						store.Site.On(cephtap.Reads, records).Refuse(cephtap.EIO)
					}
					asked, before := store.Site.Record(cephtap.Reads, records), -1
					store.Site.On(cephtap.Calls("bucket_list")).Before(func(context.Context, cephtap.Op) { before = len(asked.Ops()) }).Send()
					Expect(run(ctx, remove(false))).To(Succeed())
					Expect(before).To(Equal(1), "before the purge's first listing")
					_, err := store.GetBucket(ctx, "", "test")
					Expect(err).To(MatchError(op.ErrNoSuchBucket))
				},
				Entry("a relist that succeeds", false),
				Entry("a relist that fails, which leaves its versions to DeleteBucketPurged", true),
			)
			DescribeTable("answers a removal that fails part way with its failure, removing nothing after it and keeping the bucket",
				func(ctx context.Context, bypass bool) {
					rec := fill(ctx, meta.BucketVersioned)
					all := left(ctx)
					Expect(all).To(HaveLen(4))
					Expect(all[1]).To(Equal(meta.ObjKey{Name: "k", Instance: "v2"}))
					// The data pass sends its deletes side by side. One at a time, and
					// pre read only once v2 is refused, pre's tail waits for the
					// refusal and its head is not sent.
					one, err := store.Site.Open(ctx, map[string]string{"rgw_gc_max_concurrent_io": "1"}, driver.Options{})
					Expect(err).NotTo(HaveOccurred())
					env.Buckets, env.BucketAdmin = one, one
					refused := store.Site.On(cephtap.Calls("obj_remove"), headOf(rec, all[1])).Refuse(cephtap.EIO)
					if bypass {
						store.Site.Before(func(context.Context, cephtap.Op) {
							Eventually(refused.Hits).WithTimeout(10 * time.Second).Should(Equal(1))
						}, cephtap.Reads, headOf(rec, meta.ObjKey{Name: "pre"}))
					}
					Expect(run(ctx, remove(bypass))).To(MatchError(op.ErrUnknown))
					if bypass {
						Expect(left(ctx)).To(Equal(all), "its data pass comes first, and passes the delete marker over: the version's failure is the first removal")
					} else {
						Expect(left(ctx)).To(And(Not(ContainElement(all[0])), ContainElements(all[2], all[3])), "the first removed, the second failed, none after")
					}
					now, err := store.GetBucketUncached(ctx, "", "test")
					Expect(err).NotTo(HaveOccurred())
					Expect(now.Attrs).NotTo(HaveKey(op.RemovingAttr), "the claim is given back")
				},
				Entry("purge-objects", false),
				Entry("bypass-gc", true),
			)
			It("deletes nothing once another removal has taken the bucket over, and leaves that one its claim", func(ctx SpecContext) {
				rec := fill(ctx, meta.BucketVersioned)
				all := left(ctx)
				var theirs *op.BucketRecord
				// The purge has its claim before it reads these records, and has listed nothing.
				store.Site.On(cephtap.Reads, cephtap.Object("rgw-go.unlisted."+rec.Info.Bucket.ID)).Before(func(ctx context.Context, _ cephtap.Op) {
					now, err := store.GetBucketUncached(ctx, "", "test")
					Expect(err).NotTo(HaveOccurred())
					Expect(now.Attrs).To(HaveKey(op.RemovingAttr))
					theirs, err = store.ClaimRemoval(ctx, now)
					Expect(err).NotTo(HaveOccurred())
				}).Send()
				Expect(run(ctx, remove(false))).To(MatchError(op.ErrRemovalRaced))
				Expect(left(ctx)).To(Equal(all))
				now, err := store.GetBucketUncached(ctx, "", "test")
				Expect(err).NotTo(HaveOccurred())
				Expect(now.Attrs[op.RemovingAttr]).To(Equal(theirs.Attrs[op.RemovingAttr]))
			})
			It("removes a bucket without purge-objects through the store's checked delete", func(ctx SpecContext) {
				rec := fill(ctx, meta.BucketVersioned)
				d := op.NewRemoveBucketAdmin()
				d.Bucket = "test"
				for _, key := range left(ctx) {
					Expect(run(ctx, d)).To(MatchError(op.ErrBucketNotEmpty))
					if key.Instance == "" {
						key.Instance = meta.NullInstance
					}
					_, err := store.DeleteObject(ctx, rec, key, op.DeleteParams{LockDecided: true})
					Expect(err).NotTo(HaveOccurred())
				}
				store.Settle(rec)
				Expect(run(ctx, d)).To(Succeed())
				_, err := store.GetBucket(ctx, "", "test")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
			})
		})
	})

	Describe("quota", func() {
		setQuota := func(params op.QuotaParams) *op.SetBucketQuota {
			q := op.NewSetBucketQuota()
			q.UID, q.UIDGiven = uid("admin"), true
			q.Bucket, q.BucketGiven = "test", true
			q.Params = params
			return q
		}
		storedQuota := func(ctx context.Context) meta.Quota {
			GinkgoHelper()
			got, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			return got.Info.Quota
		}
		It("sets the bucket quota from arguments over the current one", func(ctx SpecContext) {
			Expect(run(ctx, setQuota(op.QuotaParams{MaxSizeKB: new(int64(1000000)), Enabled: new(true)}))).To(Succeed())
			Expect(storedQuota(ctx)).To(Equal(meta.Quota{MaxSize: 1000000 * 1024, MaxObjects: -1, Enabled: true}))
			Expect(run(ctx, setQuota(op.QuotaParams{MaxObjects: new(int64(7))}))).To(Succeed())
			Expect(storedQuota(ctx)).To(Equal(meta.Quota{MaxSize: 1000000 * 1024, MaxObjects: 7, Enabled: true}), "absent arguments keep the current values")
		})
		It("sets the bucket quota from a JSON body", func(ctx SpecContext) {
			Expect(runBody(ctx, setQuota(op.QuotaParams{}), `{"enabled":true,"max_size":4096,"max_objects":3}`)).To(Succeed())
			Expect(storedQuota(ctx)).To(Equal(meta.Quota{MaxSize: 4096, MaxObjects: 3, Enabled: true}))
		})
		DescribeTable("refuses a size that would lift the limit, storing nothing",
			func(ctx context.Context, params op.QuotaParams, body string) {
				before := storedQuota(ctx)
				Expect(runBody(ctx, setQuota(params), body)).To(MatchError(op.ErrInvalidArgument))
				Expect(storedQuota(ctx)).To(Equal(before))
			},
			Entry("max-size-kb=-1", op.QuotaParams{MaxSizeKB: new(int64(-1))}, ""),
			Entry("max-size-kb overflowing kb*1024", op.QuotaParams{MaxSizeKB: new(int64(1) << 54)}, ""),
			Entry("max-size below -1", op.QuotaParams{MaxSize: new(int64(-2))}, ""),
		)
		It("requires the uid and bucket arguments to exist, empty or not", func(ctx SpecContext) {
			q := setQuota(op.QuotaParams{})
			q.UIDGiven = false
			Expect(run(ctx, q)).To(MatchError(op.ErrInvalidArgument))
			q = setQuota(op.QuotaParams{MaxObjects: new(int64(1))})
			q.UID = meta.UserID{}
			Expect(run(ctx, q)).To(Succeed(), "an empty uid exists")
			q = setQuota(op.QuotaParams{})
			q.BucketGiven = false
			Expect(run(ctx, q)).To(MatchError(op.ErrInvalidArgument))
			q = setQuota(op.QuotaParams{})
			q.Bucket = "foo"
			Expect(run(ctx, q)).To(MatchError(op.ErrNoSuchKey))
			q = setQuota(op.QuotaParams{})
			q.UID = uid("nosuch")
			Expect(run(ctx, q)).To(MatchError(op.ErrNoSuchKey))
		})
	})

	Describe("policy and object removal", func() {
		It("reads the bucket's and an object's policy", func(ctx SpecContext) {
			p := op.NewGetBucketPolicyAdmin()
			p.Bucket = "test"
			Expect(run(ctx, p)).To(Succeed())
			Expect(p.Result.Owner.ID.String()).To(Equal("admin"))
			p.Bucket = "foo"
			Expect(run(ctx, p)).To(MatchError(op.ErrNoSuchKey))
			p = op.NewGetBucketPolicyAdmin()
			p.Bucket = "test"
			p.Object = "missing"
			Expect(run(ctx, p)).To(MatchError(op.ErrNoSuchKey))

			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			_, err = store.PutObject(ctx, rec, meta.ObjKey{Name: "withacl"}, strings.NewReader("x"), op.PutParams{
				Size: 1, Attrs: map[string][]byte{meta.AttrACL: encodeACL(meta.UserOwner(uid("test-user1")), "U1")},
			})
			Expect(err).NotTo(HaveOccurred())
			p.Object = "withacl"
			Expect(run(ctx, p)).To(Succeed())
			Expect(p.Result.Owner).To(Equal(acl.Owner{ID: meta.ParseOwner("test-user1"), DisplayName: "U1"}))

			_, err = store.PutObject(ctx, rec, meta.ObjKey{Name: "noacl"}, strings.NewReader("x"), op.PutParams{Size: 1})
			Expect(err).NotTo(HaveOccurred())
			p.Object = "noacl"
			Expect(run(ctx, p)).To(MatchError(op.ErrUnknown), "get_attr's ENODATA, which no S3 error names")
		})
		It("answers UnknownError for a bucket ACL that does not decode", func(ctx SpecContext) {
			rec, err := store.GetBucket(ctx, "", "test")
			Expect(err).NotTo(HaveOccurred())
			Expect(store.PutBucketAttrs(ctx, rec, map[string][]byte{meta.AttrACL: []byte("junk")}, nil)).To(Succeed())
			p := op.NewGetBucketPolicyAdmin()
			p.Bucket = "test"
			Expect(run(ctx, p)).To(MatchError(op.ErrUnknown), "decode_bl's EIO")
		})
		It("removes an object through the admin route", func(ctx SpecContext) {
			putObject(ctx, "test", "k1")
			r := op.NewRemoveObjectAdmin()
			r.Bucket = "test"
			r.Object = "k1"
			Expect(run(ctx, r)).To(Succeed())
			Expect(run(ctx, r)).To(MatchError(op.ErrNoSuchKey))
			r.Bucket = "foo"
			Expect(run(ctx, r)).To(MatchError(op.ErrNoSuchKey))
		})
		DescribeTable("answers NoSuchKey for a name no object can carry, without asking the store",
			func(ctx context.Context, name string) {
				rec, err := store.GetBucket(ctx, "", "test")
				Expect(err).NotTo(HaveOccurred())
				objects := ofObjects(rec)
				sent := store.Site.Record(func(o cephtap.Op) bool { return objects(o) || ofIndex(o) })
				r := op.NewRemoveObjectAdmin()
				r.Bucket = "test"
				r.Object = name
				Expect(run(ctx, r)).To(MatchError(op.ErrNoSuchKey))
				p := op.NewGetBucketPolicyAdmin()
				p.Bucket = "test"
				p.Object = name
				if name != "" {
					Expect(run(ctx, p)).To(MatchError(op.ErrNoSuchKey))
				}
				Expect(sent.Ops()).To(BeEmpty())
			},
			Entry("empty", ""),
			Entry("over 1024 bytes", strings.Repeat("a", 1025)),
			Entry("not UTF-8", "a\xffb"),
		)
		// radosgw keys the object with no instance and passes the bucket's
		// versioning to the delete, so on a versioned bucket the store writes
		// a delete marker, and it checks no retention or legal hold
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L274-L289 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L275-L290 at v20.2.4;
		// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L2928-L2949 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L3766-L3787 at v20.2.4).
		DescribeTable("deletes the plain key under the bucket's versioning, reading no retention or legal hold",
			func(ctx context.Context, flags uint32) {
				rec, err := store.GetBucket(ctx, "", "test")
				Expect(err).NotTo(HaveOccurred())
				versioned := flags&meta.BucketVersioned != 0
				kept := meta.ObjKey{Name: "k1"}
				if versioned {
					kept.Instance = "v1"
					rec.Info.Flags |= meta.BucketVersioned
					Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
				}
				store.AddObject(rec, kept, "x", op.PutParams{Attrs: map[string][]byte{
					meta.AttrObjectRetention: retentionBytes("COMPLIANCE", time.Now().Add(time.Hour)),
					meta.AttrObjectLegalHold: legalHoldBytes("ON"),
				}})
				rec.Info.Flags |= flags
				Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
				list := func() []op.ObjectEntry {
					store.Settle(rec)
					res, err := store.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10})
					Expect(err).NotTo(HaveOccurred())
					return res.Entries
				}
				r := op.NewRemoveObjectAdmin()
				r.Bucket = "test"
				for _, name := range []string{"", strings.Repeat("a", 1025)} {
					r.Object = name
					Expect(run(ctx, r)).To(MatchError(op.ErrNoSuchKey), "object %q, under which radosgw writes a delete marker", name)
				}
				Expect(list()).To(HaveLen(1))
				r.Object = "k1"
				Expect(run(ctx, r)).To(Succeed())
				if !versioned {
					Expect(list()).To(BeEmpty(), "an unversioned delete")
					return
				}
				after := list()
				Expect(after).To(HaveLen(2))
				Expect(after[0]).To(And(HaveField("DeleteMarker", BeTrue()), HaveField("Key.Instance", Not(Equal("v1")))))
				Expect(after[1].Key).To(Equal(kept), "the version under the lock stays")
				if flags&meta.BucketVersionsSuspended != 0 {
					Expect(after[0].Key.Instance).To(BeEmpty(), "the null marker")
				}
			},
			Entry("with versioning enabled", uint32(meta.BucketVersioned)),
			Entry("with versioning suspended", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended)),
			Entry("with object lock", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled)),
			Entry("BUCKET_VERSIONS_SUSPENDED without BUCKET_VERSIONED, which radosgw never writes", uint32(meta.BucketVersionsSuspended)),
			Entry("BUCKET_OBJ_LOCK_ENABLED without BUCKET_VERSIONED, which radosgw never writes", uint32(meta.BucketObjLockEnabled)),
		)
	})

	Describe("security", func() {
		It("drops a user store's error text before it can reach a log", func(ctx SpecContext) {
			store.Site.On(cephtap.Reads, store.Site.At(store.User(uid("test-user1")))).Refuse(cephtap.EIO)
			l := op.NewLinkBucket()
			l.UID, l.Bucket = uid("test-user1"), "test"
			err := run(ctx, l)
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(err.Error()).NotTo(Or(ContainSubstring("test-user1"), ContainSubstring("rados")))
		})
		It("checks the caps before any lookup, so a refused caller learns nothing", func(ctx SpecContext) {
			asked := store.Site.Record()
			info := op.NewBucketInfo()
			info.Bucket = "test"
			list := op.NewBucketInfo()
			link := op.NewLinkBucket()
			link.UID, link.Bucket = uid("test-user1"), "test"
			acctLink := op.NewLinkBucket()
			acctLink.AccountID, acctLink.Bucket = acct, "test"
			unlink := op.NewUnlinkBucket()
			unlink.UID, unlink.Bucket = uid("admin"), "test"
			rm := op.NewRemoveBucketAdmin()
			rm.Bucket, rm.PurgeObjects = "test", true
			q := op.NewSetBucketQuota()
			q.UID, q.UIDGiven, q.Bucket, q.BucketGiven = uid("admin"), true, "test", true
			q.Params.MaxObjects = new(int64(1))
			pol := op.NewGetBucketPolicyAdmin()
			pol.Bucket, pol.Object = "test", "k"
			obj := op.NewRemoveObjectAdmin()
			obj.Bucket, obj.Object = "test", "k"
			for _, o := range []op.Op{info, list, link, acctLink, unlink, rm, q, pol, obj} {
				Expect(runAs(ctx, o, meta.Caps{"users": meta.CapAll, "metadata": meta.CapAll})).To(MatchError(op.ErrAccessDenied), o.Name())
				need := meta.CapWrite
				if o.Name() == "get_bucket_info" || o.Name() == "get_policy" {
					need = meta.CapRead
				}
				Expect(runAs(ctx, o, meta.Caps{"buckets": meta.CapAll &^ need})).To(MatchError(op.ErrAccessDenied), o.Name()+" with the other buckets bit")
			}
			Expect(asked.Ops()).To(BeEmpty())
		})
	})
})
