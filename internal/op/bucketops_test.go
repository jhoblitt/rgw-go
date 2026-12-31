//go:build integration

package op_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// policyStatement is an identity policy statement of effect on action and
// resource.
func policyStatement(effect, action, resource string) string {
	return `{"Effect":"` + effect + `","Action":"` + action + `","Resource":"` + resource + `"}`
}

// userPolicyAttr is a user.rgw.user-policy attr holding one policy of stmts.
func userPolicyAttr(stmts ...string) []byte {
	doc := `{"Version":"2012-10-17","Statement":[` + strings.Join(stmts, ",") + `]}`
	e := denc.NewEncoder()
	denc.EncodeMap(e, map[string]string{"p": doc}, (*denc.Encoder).String, (*denc.Encoder).String)
	return e.Bytes()
}

// messageOf is the message an op error carries.
func messageOf(err error) string {
	e, ok := errors.AsType[*op.Error](err)
	if !ok {
		return ""
	}
	return e.Message
}

var _ = Describe("bucket ops", cephtest.CheckCluster, func() {
	const (
		zgID    = "zg-1"
		apiName = "ceph-objectstore"
	)
	var (
		store *cephsite.Store
		env   *op.Env
		alice *op.UserRecord
		bob   *op.UserRecord
	)
	zonegroup := func() meta.ZoneGroup {
		return meta.ZoneGroup{
			ID: zgID, Name: apiName, APIName: apiName, IsMaster: true,
			DefaultPlacement: meta.PlacementRule{Name: "default-placement"},
			PlacementTargets: map[string]meta.ZoneGroupPlacementTarget{
				"default-placement": {Name: "default-placement", StorageClasses: []string{meta.StorageClassStandard}},
				"fast":              {Name: "fast", StorageClasses: []string{meta.StorageClassStandard}},
				"tagged":            {Name: "tagged", Tags: []string{"gold"}, StorageClasses: []string{meta.StorageClassStandard}},
				"nowhere":           {Name: "nowhere", StorageClasses: []string{meta.StorageClassStandard}},
			},
		}
	}
	newStore := func(ctx context.Context, withPeriod bool, others ...meta.ZoneGroup) {
		GinkgoHelper()
		zg := zonegroup()
		// The current period counts on Tentacle only where one of its zonegroups
		// has the zone.
		cfg := cephsite.Config{}
		cfg.Params.ID, cfg.Params.Name = "z-1", "z-1"
		zone := meta.NewZone()
		zone.ID, zone.Name = "z-1", "z-1"
		zg.MasterZone, zg.Zones = zone.ID, map[string]meta.Zone{zone.ID: zone}
		cfg.ZoneGroup = zg
		pools := func(name string) meta.ZonePlacementInfo {
			pi := meta.NewZonePlacementInfo()
			pi.IndexPool = meta.Pool{Name: name + ".index"}
			pi.StorageClasses = meta.ZoneStorageClasses{meta.StorageClassStandard: {DataPool: &meta.Pool{Name: name + ".data"}}}
			return pi
		}
		cfg.Params.PlacementPools = map[string]meta.ZonePlacementInfo{
			"default-placement": pools("default"), "fast": pools("fast"), "tagged": pools("tagged"),
		}
		if withPeriod {
			p := meta.NewPeriod()
			p.ID = "period-1"
			p.PeriodMap.ZoneGroups = map[string]meta.ZoneGroup{zgID: zg}
			for _, o := range others {
				p.PeriodMap.ZoneGroups[o.ID] = o
			}
			cfg.Realm, cfg.Period = meta.Realm{ID: "realm-1", Name: "realm-1"}, p
		}
		store = cephsite.New(ctx, cfg)
		env = &op.Env{
			Zone: store, Users: store, Accounts: store, Buckets: store, Objects: store, Stats: store,
			Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{},
		}
		alice = store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll, MaxBuckets: 1})
		bob = store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "bob"}, DisplayName: "Bob", OpMask: op.OpTypeAll, MaxBuckets: 1000})
	}
	BeforeEach(func(ctx SpecContext) { newStore(ctx, true) })
	identity := func(rec *op.UserRecord) op.Identity {
		return op.Identity{User: &rec.Info, Owner: meta.UserOwner(rec.Info.UserID), OpMask: rec.Info.OpMask}
	}
	request := func(who *op.UserRecord, bucket string) *op.Request {
		return &op.Request{Env: env, Bucket: bucket, Identity: identity(who)}
	}
	policyOf := func(who *op.UserRecord) acl.Policy {
		return acl.DefaultPolicy(meta.UserOwner(who.Info.UserID), who.Info.DisplayName)
	}
	create := func(ctx context.Context, who *op.UserRecord, bucket string, edit ...func(*op.CreateBucket)) (*op.CreateBucket, *op.Request, error) {
		o := &op.CreateBucket{ACL: policyOf(who)}
		for _, e := range edit {
			e(o)
		}
		r := request(who, bucket)
		return o, r, op.Run(ctx, o, r)
	}

	// secondRead runs change before the second read a request makes of the
	// name's entry point: the op reads the bucket, and then the store does.
	secondRead := func(name string, change func(ctx context.Context)) {
		GinkgoHelper()
		reads := store.Site.On(cephtap.Reads, store.Site.At(store.EntryPoint(meta.BucketID{Name: name})))
		reads.Skip(1).Before(func(ctx context.Context, _ cephtap.Op) { change(ctx) }).Send()
	}
	// removedMeanwhile has another request delete the bucket before that read.
	removedMeanwhile := func(name string) {
		GinkgoHelper()
		secondRead(name, func(ctx context.Context) {
			rec, err := store.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			Expect(store.DeleteBucket(ctx, rec)).To(Succeed())
		})
	}

	Describe("CreateBucket", func() {
		It("creates the bucket for the ACL's owner with its ACL, in this zonegroup and its default placement", func(ctx SpecContext) {
			o, r, err := create(ctx, bob, "plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Existed).To(BeFalse())
			rec, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.Owner).To(Equal(meta.UserOwner(bob.Info.UserID)))
			Expect(rec.Info.Zonegroup).To(Equal(zgID))
			Expect(rec.Info.PlacementRule).To(Equal(meta.PlacementRule{Name: "default-placement"}))
			got, err := op.BucketACLFor(ctx, rec)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(policyOf(bob)))
			Expect(o.Result.Info.Bucket).To(Equal(rec.Info.Bucket))
			Expect(r.BucketRec.Info.Owner).To(Equal(meta.UserOwner(bob.Info.UserID)), "the usage owner, s->bucket_owner (rgw_op.cc:3581)")
		})
		It("runs Params first in Execute, after the permission check", func(ctx SpecContext) {
			failing := func(o *op.CreateBucket) {
				o.Params = func(context.Context, *op.CreateBucket) error { return op.ErrInvalidBucketName }
			}
			_, _, err := create(ctx, bob, "plain", failing)
			Expect(err).To(MatchError(op.ErrInvalidBucketName))
			o := &op.CreateBucket{ACL: policyOf(bob)}
			failing(o)
			r := request(bob, "plain")
			r.Identity = op.Anonymous()
			Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied), "get_params runs in execute, rgw_op.cc:3460")
		})
		It("refuses an anonymous request", func(ctx SpecContext) {
			r := request(bob, "plain")
			r.Identity = op.Anonymous()
			r.Identity.OpMask = op.OpTypeAll
			Expect(op.Run(ctx, &op.CreateBucket{}, r)).To(MatchError(op.ErrAccessDenied), "rgw_op.cc:3220-3222")
		})
		It("refuses a bucket in another tenant", func(ctx SpecContext) {
			o := &op.CreateBucket{ACL: policyOf(bob)}
			r := request(bob, "plain")
			r.Tenant = "other"
			Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied), "rgw_op.cc:3232-3241")
		})
		Describe("the location constraint", func() {
			It("must name a zonegroup of the period by its api name", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain", func(o *op.CreateBucket) { o.LocationConstraint = "other" })
				Expect(err).To(MatchError(op.ErrInvalidLocationConstraint))
				Expect(messageOf(err)).To(Equal("The other location constraint is not valid."), "rgw_op.cc:3473-3481")
			})
			It("must be this zonegroup's api name without a period", func(ctx SpecContext) {
				newStore(ctx, false)
				_, _, err := create(ctx, bob, "plain", func(o *op.CreateBucket) { o.LocationConstraint = "other" })
				Expect(err).To(MatchError(op.ErrIllegalLocationConstraint))
				Expect(messageOf(err)).To(Equal("The other location constraint is incompatible for the region specific endpoint this request was sent to."),
					"rgw_op.cc:3483-3491")
				_, _, err = create(ctx, bob, "plain", func(o *op.CreateBucket) { o.LocationConstraint = apiName })
				Expect(err).NotTo(HaveOccurred())
			})
			It("must land a user's bucket in this zonegroup", func(ctx SpecContext) {
				newStore(ctx, true, meta.ZoneGroup{ID: "zg-2", Name: "west", APIName: "west"})
				_, _, err := create(ctx, bob, "plain", func(o *op.CreateBucket) { o.LocationConstraint = "west" })
				Expect(err).To(MatchError(op.ErrIllegalLocationConstraint))
				Expect(messageOf(err)).To(Equal("The west location constraint is incompatible for the region specific endpoint this request was sent to."),
					"rgw_op.cc:3507-3519")
			})
			It("is not checked under rgw_relaxed_region_enforcement", func(ctx SpecContext) {
				env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_relaxed_region_enforcement": "true"})
				_, _, err := create(ctx, bob, "plain", func(o *op.CreateBucket) { o.LocationConstraint = "other" })
				Expect(err).NotTo(HaveOccurred(), "rgw_op.cc:3471")
			})
		})
		Describe("the placement", func() {
			DescribeTable("is the requested rule, else the user's default, else the zonegroup's",
				func(ctx SpecContext, requested, userDefault, want meta.PlacementRule) {
					bob.Info.DefaultPlacement = userDefault
					_, _, err := create(ctx, bob, "plain", func(o *op.CreateBucket) { o.Placement = requested })
					Expect(err).NotTo(HaveOccurred())
					rec, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					Expect(rec.Info.PlacementRule).To(Equal(want))
				},
				Entry("requested", meta.PlacementRule{Name: "fast"}, meta.PlacementRule{Name: "default-placement"}, meta.PlacementRule{Name: "fast"}),
				Entry("the user's default", meta.PlacementRule{}, meta.PlacementRule{Name: "fast"}, meta.PlacementRule{Name: "fast"}),
				Entry("a requested class takes the user default's name", meta.PlacementRule{StorageClass: "STANDARD"}, meta.PlacementRule{Name: "fast", StorageClass: "COLD"},
					meta.PlacementRule{Name: "fast"}),
				Entry("the zonegroup's", meta.PlacementRule{}, meta.PlacementRule{}, meta.PlacementRule{Name: "default-placement"}),
			)
			It("is ZonegroupDefaultPlacementMisconfiguration when no default names one", func(ctx SpecContext) {
				newStore(ctx, false)
				store.Site.Edit(meta.RootPool, "", meta.ZoneGroupInfoOID(zgID), func(o *cephstate.Object) {
					GinkgoHelper()
					d := denc.NewDecoder(o.Data)
					zg := meta.DecodeZoneGroup(d)
					Expect(d.Err()).NotTo(HaveOccurred())
					zg.DefaultPlacement = meta.PlacementRule{}
					e := denc.NewEncoder()
					zg.Encode(e, store.Release())
					o.Data = e.Bytes()
				})
				bare, err := store.Site.Open(ctx, nil, driver.Options{})
				Expect(err).NotTo(HaveOccurred())
				env.Zone = bare
				_, _, err = create(ctx, bob, "plain")
				Expect(err).To(MatchError(op.ErrZonegroupPlacementMisconfig), "rgw_op.cc:3430-3434")
			})
			It("must be a placement target of the zonegroup", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain", func(o *op.CreateBucket) { o.Placement = meta.PlacementRule{Name: "absent"} })
				Expect(err).To(MatchError(op.ErrInvalidLocationConstraint), "rgw_op.cc:3439-3444")
			})
			It("must carry a tag of the user's when the target has tags", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain", func(o *op.CreateBucket) { o.Placement = meta.PlacementRule{Name: "tagged"} })
				Expect(err).To(MatchError(op.ErrAccessDenied), "user_permitted, rgw_op.cc:3446-3451")
				bob.Info.PlacementTags = []string{"silver", "gold"}
				_, _, err = create(ctx, bob, "plain", func(o *op.CreateBucket) { o.Placement = meta.PlacementRule{Name: "tagged"} })
				Expect(err).NotTo(HaveOccurred())
			})
			It("must be a placement of the zone", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain", func(o *op.CreateBucket) { o.Placement = meta.PlacementRule{Name: "nowhere"} })
				Expect(err).To(MatchError(op.ErrInvalidLocationConstraint), "find_zone_placement, rgw_op.cc:3531-3539")
			})
		})
		Describe("the owner's bucket limit", func() {
			It("refuses a bucket past max_buckets", func(ctx SpecContext) {
				_, _, err := create(ctx, alice, "first")
				Expect(err).NotTo(HaveOccurred())
				_, _, err = create(ctx, alice, "second")
				Expect(err).To(MatchError(op.ErrTooManyBuckets), "rgw_op.cc:3206-3209")
			})
			It("reads the owner's buckets at least the limit at a time, whatever rgw_list_buckets_max_chunk", func(ctx SpecContext) {
				env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "1"})
				bob.Info.MaxBuckets = 3
				for _, name := range []string{"first", "second"} {
					_, _, err := create(ctx, bob, name)
					Expect(err).NotTo(HaveOccurred(), name)
				}
				list := store.Site.Record(cephtap.Calls("list_buckets"))
				_, _, err := create(ctx, bob, "third")
				Expect(err).NotTo(HaveOccurred())
				Expect(list.Ops()).To(HaveLen(1), "max(chunk, remaining), rgw_op.cc:3198")
				_, _, err = create(ctx, bob, "fourth")
				Expect(err).To(MatchError(op.ErrTooManyBuckets), "a page of the chunk alone would count one bucket of three")
			})
			It("refuses every bucket at a negative max_buckets", func(ctx SpecContext) {
				alice.Info.MaxBuckets = -1
				_, _, err := create(ctx, alice, "first")
				Expect(err).To(MatchError(op.ErrAccessDenied), "-EPERM, rgw_op.cc:3186-3188")
			})
			It("does not count at a zero max_buckets", func(ctx SpecContext) {
				alice.Info.MaxBuckets = 0
				for _, name := range []string{"first", "second"} {
					_, _, err := create(ctx, alice, name)
					Expect(err).NotTo(HaveOccurred(), name)
				}
			})
			It("reads the limit of an account owner from the account", func(ctx SpecContext) {
				acct := meta.AccountInfo{ID: "RGW00000000000000001", Name: "acme", MaxBuckets: 1}
				store.AddAccount(acct)
				owner := meta.AccountOwner(acct.ID)
				_, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "theirs", Owner: owner})
				Expect(err).NotTo(HaveOccurred())
				o := &op.CreateBucket{ACL: acl.DefaultPolicy(owner, "acme")}
				r := request(bob, "plain")
				r.Identity.Owner, r.Identity.Account = owner, &acct
				Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrTooManyBuckets), "get_account_max_buckets, rgw_op.cc:3176-3182")
			})
		})
		Describe("an existing bucket", func() {
			It("answers its owner's re-create as having existed", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred())
				o, r, err := create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred(), "-ERR_BUCKET_EXISTS is sent as 200, rgw_rest_s3.cc:2546-2547")
				Expect(o.Existed).To(BeTrue())
				Expect(r.BucketRec.Info.Owner).To(Equal(meta.UserOwner(bob.Info.UserID)))
			})
			It("refuses another owner", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred())
				alice.Info.MaxBuckets = 0
				_, r, err := create(ctx, alice, "plain")
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(messageOf(err)).To(HavePrefix("The requested bucket name is not available."))
				Expect(r.BucketRec.Info.Owner.String()).To(BeEmpty(), "refused before s->bucket_owner is set")
			})
			It("refuses a changed placement", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred())
				_, _, err = create(ctx, bob, "plain", func(o *op.CreateBucket) { o.Placement = meta.PlacementRule{Name: "fast"} })
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(messageOf(err)).To(Equal("Cannot modify existing bucket's placement rule"), "rgw_op.cc:3562-3567")
				_, _, err = create(ctx, bob, "plain", func(o *op.CreateBucket) {
					o.Placement = meta.PlacementRule{Name: "default-placement", StorageClass: meta.StorageClassStandard}
				})
				Expect(err).NotTo(HaveOccurred(), "an empty class is STANDARD, rgw_placement_types.h:71-74")
			})
			It("refuses a changed zonegroup", func(ctx SpecContext) {
				rec, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "plain", Owner: meta.UserOwner(bob.Info.UserID), Zonegroup: "zg-2"})
				Expect(err).NotTo(HaveOccurred())
				Expect(rec).NotTo(BeNil())
				_, _, err = create(ctx, bob, "plain")
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(messageOf(err)).To(Equal("Cannot modify existing bucket's zonegroup"), "rgw_op.cc:3552-3556")
			})
			It("logs a payer-only usage entry when a requester-pays bucket refuses the create", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred())
				rec, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				rec.Info.RequesterPays = true
				Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
				alice.Info.MaxBuckets = 0
				_, r, err := create(ctx, alice, "plain")
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
				env.Usage = store
				r.Status = 409
				op.LogUsage(ctx, r, "create_bucket")
				logged := store.Usage()
				Expect(logged).To(HaveLen(1))
				e := logged[0]
				Expect(e.Owner.String()).To(BeEmpty(), "rgw_log.cc:207-208")
				Expect(e.Payer).To(Equal(meta.UserOwner(alice.Info.UserID)), "rgw_log.cc:215-219")
			})
			It("answers 409 when another owner's create lands first, which radosgw answers 200", func(ctx SpecContext) {
				theirs := meta.UserOwner(alice.Info.UserID)
				store.Site.On(cephtap.Writes, store.Site.At(store.EntryPoint(meta.BucketID{Name: "plain"}))).Before(func(ctx context.Context, _ cephtap.Op) {
					_, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "plain", Owner: theirs, Zonegroup: zgID})
					Expect(err).NotTo(HaveOccurred())
				}).Send()
				o, r, err := create(ctx, bob, "plain")
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(o.Existed).To(BeFalse())
				Expect(r.BucketRec.Info.Owner).To(Equal(meta.UserOwner(bob.Info.UserID)), "the usage owner is still the creator")
				rec, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Info.Owner).To(Equal(theirs))
			})
		})
		Describe("a request that asks an existing bucket to be another", func() {
			const (
				zonegroup   = "Cannot modify existing bucket's zonegroup"
				placement   = "Cannot modify existing bucket's placement rule"
				bucketIndex = "Cannot modify existing bucket's index type or shard count"
				objectLock  = "Cannot modify existing bucket's object lock"
				acp         = "Cannot modify existing access control policy"
				unavailable = "The requested bucket name is not available. The bucket namespace is shared by all users of the system. Specify a different name and try again."
			)
			type edits = []func(*op.CreateBucket)
			lock := func(v string) func(*op.CreateBucket) {
				return func(o *op.CreateBucket) { o.ObjectLock, o.HasObjectLock = v, true }
			}
			index := func(t meta.IndexType, shards uint32) func(*op.CreateBucket) {
				return func(o *op.CreateBucket) { o.BucketIndex = &op.RequestedIndex{Type: t, Shards: shards} }
			}
			fast := func(o *op.CreateBucket) { o.Placement = meta.PlacementRule{Name: "fast"} }
			public := func(o *op.CreateBucket) {
				p, err := acl.Canned(o.ACL.Owner, acl.Owner{}, "public-read")
				Expect(err).NotTo(HaveOccurred())
				o.ACL, o.CannedACL, o.NonPrivateACL = p, "public-read", true
			}
			aclAttr := func(p acl.Policy) []byte {
				e := denc.NewEncoder()
				p.Encode(e, store.Release())
				return e.Bytes()
			}
			// elsewhere moves the stored bucket to another zonegroup.
			elsewhere := func(rec *op.BucketRecord) { rec.Info.Zonegroup = "zg-2" }
			stored := func(ctx context.Context) *op.BucketRecord {
				GinkgoHelper()
				rec, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				return rec
			}
			// listed is the ids bob's bucket list holds.
			listed := func(ctx context.Context) []string {
				GinkgoHelper()
				ents, _, _, err := store.ListUserBuckets(ctx, meta.UserOwner(bob.Info.UserID), "", 10)
				Expect(err).NotTo(HaveOccurred())
				ids := []string{}
				for _, e := range ents {
					ids = append(ids, e.Bucket.ID)
				}
				return ids
			}
			// objects counts what the site stores of buckets, by pool.
			objects := func() map[string]int {
				p := store.ZoneParams()
				out := map[string]int{"metadata": len(store.Site.Objects(p.DomainRoot.Name, p.DomainRoot.NS))}
				for name, pi := range p.PlacementPools {
					out["index of "+name] = len(store.Site.Objects(pi.IndexPool.Name, pi.IndexPool.NS))
				}
				return out
			}

			DescribeTable("is refused with the first difference in v21's order, writing nothing",
				func(ctx SpecContext, first edits, change func(*op.BucketRecord), again edits, message string) {
					_, _, err := create(ctx, bob, "plain", first...)
					Expect(err).NotTo(HaveOccurred())
					if change != nil {
						rec := stored(ctx)
						change(rec)
						Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
					}
					before, count := stored(ctx), objects()
					writes := store.Site.Record(cephtap.Writes)
					o, r, err := create(ctx, bob, "plain", again...)
					Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
					Expect(messageOf(err)).To(Equal(message))
					Expect(o.Existed).To(BeFalse())
					Expect(o.Result).To(BeNil())
					Expect(r.BucketRec.Info.Owner.String()).To(BeEmpty(), "refused before s->bucket_owner is set")
					Expect(writes.Ops()).To(BeEmpty())
					Expect(objects()).To(Equal(count))
					Expect(stored(ctx)).To(Equal(before))
				},
				Entry("another zonegroup", nil, elsewhere, nil, zonegroup),
				Entry("another placement", nil, nil, edits{fast}, placement),
				Entry("an indexless index", nil, nil, edits{index(meta.IndexIndexless, 0)}, bucketIndex),
				Entry("another shard count", nil, nil, edits{index(meta.IndexNormal, 12)}, bucketIndex),
				Entry("the shard count from before a reshard", nil, func(rec *op.BucketRecord) {
					rec.Info.Layout.Current.Gen++
					rec.Info.Layout.Current.Layout.Normal.NumShards = 23
				}, edits{index(meta.IndexNormal, 11)}, bucketIndex),
				Entry("object lock on a bucket without it", nil, nil, edits{lock("true")}, objectLock),
				Entry("object lock in another case", nil, nil, edits{lock("TrUe")}, objectLock),
				Entry("no object lock on a bucket with it, the header left out", edits{lock("true")}, nil, nil, objectLock),
				Entry("no object lock on a bucket with it, the header false", edits{lock("true")}, nil, edits{lock("false")}, objectLock),
				Entry("no object lock on a bucket that got it since", nil, func(rec *op.BucketRecord) {
					rec.Info.Flags |= meta.BucketVersioned | meta.BucketObjLockEnabled
				}, nil, objectLock),
				Entry("another ACL", nil, nil, edits{public}, acp),
				Entry("another zonegroup and placement", nil, elsewhere, edits{fast}, zonegroup),
				Entry("another placement and index", nil, nil, edits{fast, index(meta.IndexIndexless, 0)}, placement),
				Entry("another index and object lock", nil, nil, edits{index(meta.IndexNormal, 12), lock("true")}, bucketIndex),
				Entry("another object lock and ACL", nil, nil, edits{lock("true"), public}, objectLock),
			)
			DescribeTable("that differs in nothing is answered as having existed, writing nothing",
				func(ctx SpecContext, first edits, change func(*op.BucketRecord), again edits) {
					_, _, err := create(ctx, bob, "plain", first...)
					Expect(err).NotTo(HaveOccurred())
					if change != nil {
						rec := stored(ctx)
						change(rec)
						Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
					}
					before, count := stored(ctx), objects()
					writes := store.Site.Record(cephtap.Writes)
					o, r, err := create(ctx, bob, "plain", again...)
					Expect(err).NotTo(HaveOccurred())
					Expect(o.Existed).To(BeTrue())
					Expect(o.Result).To(Equal(before))
					Expect(r.BucketRec.Info.Owner).To(Equal(meta.UserOwner(bob.Info.UserID)))
					Expect(writes.Ops()).To(BeEmpty())
					Expect(objects()).To(Equal(count))
					Expect(stored(ctx)).To(Equal(before))
				},
				Entry("without object lock", nil, nil, nil),
				Entry("without object lock, the header false", nil, nil, edits{lock("False")}),
				Entry("with object lock", edits{lock("true")}, nil, edits{lock("TRUE")}),
				Entry("with an ACL of its own", edits{public}, nil, edits{public}),
				Entry("naming the index type alone", nil, nil, edits{index(meta.IndexNormal, 0)}),
				Entry("naming the present shard count", nil, nil, edits{index(meta.IndexNormal, 11)}),
				Entry("naming the shard count of a reshard", nil, func(rec *op.BucketRecord) {
					rec.Info.Layout.Current.Gen++
					rec.Info.Layout.Current.Layout.Normal.NumShards = 23
				}, edits{index(meta.IndexNormal, 23)}),
			)
			It("holds a system request to every check but the zonegroup's", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred())
				rec := stored(ctx)
				elsewhere(rec)
				Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
				system := func(edit ...func(*op.CreateBucket)) error {
					o := &op.CreateBucket{ACL: policyOf(bob)}
					for _, e := range edit {
						e(o)
					}
					r := request(bob, "plain")
					r.Identity.System = true
					return op.Run(ctx, o, r)
				}
				Expect(system()).To(Succeed())
				err = system(lock("true"))
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(messageOf(err)).To(Equal(objectLock))
			})
			It("holds two users of an account to the bucket the account owns", func(ctx SpecContext) {
				acct := meta.AccountInfo{ID: "RGW00000000000000001", Name: "acme", MaxBuckets: 1000}
				store.AddAccount(acct)
				owner := meta.AccountOwner(acct.ID)
				by := func(who *op.UserRecord, edit ...func(*op.CreateBucket)) (*op.CreateBucket, error) {
					o := &op.CreateBucket{ACL: acl.DefaultPolicy(owner, "acme")}
					for _, e := range edit {
						e(o)
					}
					r := request(who, "plain")
					r.Identity.Owner, r.Identity.Account = owner, &acct
					return o, op.Run(ctx, o, r)
				}
				_, err := by(bob, lock("true"))
				Expect(err).NotTo(HaveOccurred())
				_, err = by(alice)
				Expect(messageOf(err)).To(Equal(objectLock))
				o, err := by(alice, lock("true"))
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Existed).To(BeTrue())
			})
			DescribeTable("refuses another owner's bucket alike, whatever the request asks of it",
				func(ctx SpecContext, first edits, change func(*op.BucketRecord)) {
					alice.Info.MaxBuckets = 0
					_, _, err := create(ctx, alice, "plain", first...)
					Expect(err).NotTo(HaveOccurred())
					rec := stored(ctx)
					change(rec)
					Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
					writes := store.Site.Record(cephtap.Writes)
					for name, again := range map[string]edits{
						"nothing": nil, "object lock": {lock("true")}, "no object lock": {lock("false")}, "a placement": {fast},
						"an indexless index": {index(meta.IndexIndexless, 0)}, "11 shards": {index(meta.IndexNormal, 11)},
						"12 shards": {index(meta.IndexNormal, 12)}, "an ACL": {public},
						"the owner's own ACL": {func(o *op.CreateBucket) { o.ACL.ACL = policyOf(alice).ACL }},
					} {
						for _, system := range []bool{false, true} {
							o := &op.CreateBucket{ACL: policyOf(bob)}
							for _, e := range again {
								e(o)
							}
							r := request(bob, "plain")
							r.Identity.System = system
							err := op.Run(ctx, o, r)
							Expect(err).To(MatchError(op.ErrBucketAlreadyExists), name)
							Expect(messageOf(err)).To(Equal(unavailable), name)
							Expect(o.Existed).To(BeFalse(), name)
							Expect(r.BucketRec.Info.Owner.String()).To(BeEmpty(), "refused before s->bucket_owner is set")
						}
					}
					Expect(writes.Ops()).To(BeEmpty())
					Expect(listed(ctx)).To(BeEmpty())
				},
				Entry("plain", nil, func(*op.BucketRecord) {}),
				Entry("with object lock", edits{lock("true")}, func(*op.BucketRecord) {}),
				Entry("in another zonegroup", nil, elsewhere),
				Entry("in another placement", edits{fast}, func(*op.BucketRecord) {}),
				Entry("with an ACL that does not decode", nil, func(rec *op.BucketRecord) { rec.Attrs[meta.AttrACL] = []byte{0xff} }),
				Entry("given away with the requester's ACL", nil, func(rec *op.BucketRecord) { rec.Attrs[meta.AttrACL] = aclAttr(policyOf(bob)) }),
			)
			It("does not compare a bucket of the name in another tenant", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain", lock("true"))
				Expect(err).NotTo(HaveOccurred())
				other := store.AddUser(meta.UserInfo{UserID: meta.UserID{Tenant: "elsewhere", ID: "bob"}, OpMask: op.OpTypeAll, MaxBuckets: 1000})
				o, r := &op.CreateBucket{ACL: policyOf(other)}, request(other, "plain")
				r.Tenant, r.Identity.Tenant = "elsewhere", "elsewhere"
				Expect(op.Run(ctx, o, r)).To(Succeed())
				Expect(o.Existed).To(BeFalse())
				rec, err := store.GetBucket(ctx, "elsewhere", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Info.ObjLockEnabled()).To(BeFalse())
				Expect(stored(ctx).Info.ObjLockEnabled()).To(BeTrue())
			})
			It("does not take another owner's bucket whose ACL does not decode", func(ctx SpecContext) {
				store.AddBucket("plain", meta.UserOwner(alice.Info.UserID), func(rec *op.BucketRecord) {
					rec.Attrs[meta.AttrACL] = []byte{0xff}
				})
				o, _, err := create(ctx, bob, "plain")
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists), "v21 compares no owner beside the ACL, and answers 200")
				Expect(o.Existed).To(BeFalse())
				Expect(listed(ctx)).To(BeEmpty())
			})

			It("does not take a bucket whose ACL names another user of its owner's string form", func(ctx SpecContext) {
				b := store.AddUser(meta.UserInfo{UserID: meta.UserID{Tenant: "a", ID: "b"}, DisplayName: "B", OpMask: op.OpTypeAll, MaxBuckets: 1000})
				again := func() error {
					r := request(b, "plain")
					r.Tenant, r.Identity.Tenant = "a", "a"
					return op.Run(ctx, &op.CreateBucket{ACL: policyOf(b)}, r)
				}
				Expect(again()).To(Succeed())
				Expect(again()).To(Succeed(), "its own bucket")
				// An account's id is written as it stands, so this stores the
				// string that decodes to the default tenant's user a$b.
				other := policyOf(b)
				other.Owner.ID = meta.AccountOwner("$$a$b")
				e := denc.NewEncoder()
				other.Encode(e, store.Release())
				rec, err := store.GetBucket(ctx, "a", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(store.PutBucketAttrs(ctx, rec, map[string][]byte{meta.AttrACL: e.Bytes()}, nil)).To(Succeed())
				stored, err := op.BucketACLFor(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(stored.Owner.ID).To(Equal(meta.UserOwner(meta.UserID{ID: "a$b"})))
				Expect(again()).To(MatchError(op.ErrBucketAlreadyExists))
			})

			DescribeTable("puts a bucket its owner's list lacks back on it only when it differs in nothing",
				func(ctx SpecContext, again edits, message string) {
					_, _, err := create(ctx, bob, "plain")
					Expect(err).NotTo(HaveOccurred())
					id := stored(ctx).Info.Bucket.ID
					pool, ns, oid := store.OwnerBuckets(meta.UserOwner(bob.Info.UserID))
					store.Site.RemoveEntry(pool, ns, oid, "plain")
					Expect(listed(ctx)).To(BeEmpty())
					count := objects()
					created := store.Site.Record(cephtap.Writes, func(o cephtap.Op) bool { return o.OID != oid })
					o, _, err := create(ctx, bob, "plain", again...)
					Expect(created.Ops()).To(BeEmpty(), "neither an index nor an instance")
					Expect(objects()).To(Equal(count))
					if message != "" {
						Expect(messageOf(err)).To(Equal(message))
						Expect(listed(ctx)).To(BeEmpty())
						return
					}
					Expect(err).NotTo(HaveOccurred())
					Expect(o.Existed).To(BeTrue())
					Expect(listed(ctx)).To(Equal([]string{id}))
				},
				Entry("the same request", nil, ""),
				Entry("one that asks for object lock", edits{lock("true")}, objectLock),
			)

			// Another request creates the bucket once this one has found the
			// name free.
			DescribeTable("compares a bucket another request creates meanwhile",
				func(ctx SpecContext, theirs func(*op.CreateBucketParams), edit edits, message string) {
					p := op.CreateBucketParams{
						Name: "plain", Owner: meta.UserOwner(bob.Info.UserID), Zonegroup: zgID,
						Placement: meta.PlacementRule{Name: "default-placement"}, Exclusive: true,
						Attrs: map[string][]byte{meta.AttrACL: aclAttr(policyOf(bob))},
					}
					theirs(&p)
					store.Site.On(cephtap.Writes, store.Site.At(store.EntryPoint(meta.BucketID{Name: "plain"}))).Before(func(ctx context.Context, _ cephtap.Op) {
						_, err := store.CreateBucket(ctx, p)
						Expect(err).NotTo(HaveOccurred())
					}).Send()
					o, _, err := create(ctx, bob, "plain", edit...)
					Expect(objects()).To(Equal(map[string]int{
						"metadata": 2, "index of default-placement": 11, "index of fast": 0, "index of tagged": 0,
					}), "the loser's index and instance are gone")
					Expect(stored(ctx).Info.ObjLockEnabled()).To(Equal(p.ObjectLock))
					if message == "" {
						Expect(err).NotTo(HaveOccurred())
						Expect(o.Existed).To(BeTrue())
						return
					}
					Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
					Expect(messageOf(err)).To(Equal(message))
					Expect(o.Existed).To(BeFalse())
				},
				Entry("alike", func(*op.CreateBucketParams) {}, nil, ""),
				Entry("alike, with object lock", func(p *op.CreateBucketParams) { p.ObjectLock = true }, edits{lock("true")}, ""),
				Entry("with object lock", func(p *op.CreateBucketParams) { p.ObjectLock = true }, nil, objectLock),
				Entry("without the object lock asked for", func(*op.CreateBucketParams) {}, edits{lock("true")}, objectLock),
				Entry("with another ACL", func(p *op.CreateBucketParams) {
					p.Attrs[meta.AttrACL] = aclAttr(policyOf(alice))
				}, nil, acp),
				Entry("for another owner, with object lock", func(p *op.CreateBucketParams) {
					p.Owner, p.ObjectLock = meta.UserOwner(alice.Info.UserID), true
				}, nil, unavailable),
			)
			It("lets one of two creations at once that differ in object lock through, and refuses the other", func(ctx SpecContext) {
				gate := store.Site.On(cephtap.Writes, store.Site.At(store.EntryPoint(meta.BucketID{Name: "plain"}))).Times(2).Hold()
				type answer struct {
					locks bool
					err   error
				}
				answers := make(chan answer, 2)
				for _, locks := range []bool{true, false} {
					go func() {
						defer GinkgoRecover()
						_, _, err := create(ctx, bob, "plain", lock(strconv.FormatBool(locks)))
						answers <- answer{locks: locks, err: err}
					}()
				}
				Eventually(gate.Held).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(5 * time.Millisecond).Should(HaveLen(2))
				gate.Open()
				var made, refused answer
				for range 2 {
					var a answer
					Eventually(ctx, answers).WithTimeout(30 * time.Second).Should(Receive(&a))
					if a.err == nil {
						made = a
					} else {
						refused = a
					}
				}
				Expect(refused.err).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(messageOf(refused.err)).To(Equal(objectLock))
				Expect(made.locks).NotTo(Equal(refused.locks))
				Expect(stored(ctx).Info.ObjLockEnabled()).To(Equal(made.locks))
				Expect(objects()).To(HaveKeyWithValue("metadata", 2))
				Expect(objects()).To(HaveKeyWithValue("index of default-placement", 11))
			})
			It("creates the bucket when the one it read goes before the answer, with what it asks for", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain", lock("true"))
				Expect(err).NotTo(HaveOccurred())
				old := stored(ctx).Info.Bucket.ID
				removedMeanwhile("plain")
				o, _, err := create(ctx, bob, "plain", lock("true"))
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Existed).To(BeFalse())
				rec := stored(ctx)
				Expect(rec.Info.Bucket.ID).NotTo(Equal(old))
				Expect(rec.Info.ObjLockEnabled()).To(BeTrue())
			})
			It("compares the bucket that takes the place of the one it read", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain", lock("true"))
				Expect(err).NotTo(HaveOccurred())
				secondRead("plain", func(ctx context.Context) {
					Expect(store.DeleteBucket(ctx, stored(ctx))).To(Succeed())
					store.AddBucket("plain", meta.UserOwner(bob.Info.UserID), func(rec *op.BucketRecord) {
						rec.Attrs[meta.AttrACL] = aclAttr(policyOf(bob))
					})
				})
				o, _, err := create(ctx, bob, "plain", lock("true"))
				Expect(messageOf(err)).To(Equal(objectLock))
				Expect(o.Existed).To(BeFalse())
			})
		})
		Describe("x-amz-bucket-object-lock-enabled", func() {
			lock := func(v string) func(*op.CreateBucket) {
				return func(o *op.CreateBucket) { o.ObjectLock, o.HasObjectLock = v, true }
			}
			DescribeTable("creates the bucket versioned with object lock enabled and RGWObjectLock(), for true in any case",
				func(ctx SpecContext, v string) {
					o, _, err := create(ctx, bob, "plain", lock(v))
					Expect(err).NotTo(HaveOccurred())
					Expect(o.Existed).To(BeFalse())
					rec, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					Expect(rec.Info.Flags).To(Equal(uint32(meta.BucketVersioned|meta.BucketObjLockEnabled)),
						"rgw_rest_s3.cc:2542-2548 and rgw_rados.cc:2404-2406 at v19.2.7")
					Expect(rec.Info.VersioningEnabled()).To(BeTrue())
					Expect(rec.Info.ObjectLock()).To(Equal(meta.ObjectLock{Enabled: true}), "enabled with no rule, rgw_object_lock.h:102 at v19.2.7")
					Expect(o.Result.Info.Flags).To(Equal(rec.Info.Flags))
				},
				Entry("true", "true"),
				Entry("TRUE", "TRUE"),
				Entry("True", "True"),
			)
			It("hands the store obj_lock_enabled for true and not otherwise", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "locked", lock("true"))
				Expect(err).NotTo(HaveOccurred())
				_, _, err = create(ctx, bob, "unlocked", lock("false"))
				Expect(err).NotTo(HaveOccurred())
				_, _, err = create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred())
				for name, want := range map[string]bool{"locked": true, "unlocked": false, "plain": false} {
					rec, err := store.GetBucket(ctx, "", name)
					Expect(err).NotTo(HaveOccurred(), name)
					Expect(rec.Info.ObjLockEnabled()).To(Equal(want), name)
				}
			})
			DescribeTable("refuses a value other than true or false",
				func(ctx SpecContext, v string) {
					_, _, err := create(ctx, bob, "plain", lock(v))
					Expect(err).To(MatchError(op.ErrInvalidArgument), "rgw_rest_s3.cc:2542-2548 at v19.2.7")
					_, err = store.GetBucket(ctx, "", "plain")
					Expect(err).To(MatchError(op.ErrNoSuchBucket))
				},
				Entry("another word", "maybe"),
				Entry("an empty value", ""),
				Entry("false with a long s, U+017F, which only Unicode folds to s", "fal\u017fe"),
				Entry("false and a NUL, which iequals compares", "false\x00"),
			)
			DescribeTable("creates a bucket with neither flag for a header of false in any case, or none",
				func(ctx SpecContext, edit []func(*op.CreateBucket)) {
					_, _, err := create(ctx, bob, "plain", edit...)
					Expect(err).NotTo(HaveOccurred())
					rec, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					Expect(rec.Info.Flags).To(BeZero())
				},
				Entry("False", []func(*op.CreateBucket){lock("False")}),
				Entry("FALSE", []func(*op.CreateBucket){lock("FALSE")}),
				Entry("no header", []func(*op.CreateBucket){}),
			)
			It("refuses another owner's bucket of the name as BucketAlreadyExists", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred())
				alice.Info.MaxBuckets = 0
				_, _, err = create(ctx, alice, "plain", lock("true"))
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
			})
			It("is checked after the permission check", func(ctx SpecContext) {
				o := &op.CreateBucket{}
				lock("maybe")(o)
				r := request(bob, "plain")
				r.Identity = op.Anonymous()
				Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied))
			})

			// Amazon S3's CreateBucket reference, retrieved 2026-10-21: "if you
			// set x-amz-bucket-object-lock-enabled to true, the
			// s3:PutBucketObjectLockConfiguration and s3:PutBucketVersioning
			// permissions are required".
			Describe("authorized for the actions Amazon S3 requires beside s3:CreateBucket", func() {
				BeforeEach(func() { env.Authz = authz.New(authz.DefaultConfig(store.Release())) })
				// createUnder is bob's CreateBucket of plain, edited by edit, under
				// a user policy of stmts.
				createUnder := func(ctx context.Context, admin bool, edit func(*op.CreateBucket), stmts ...string) error {
					o := &op.CreateBucket{ACL: policyOf(bob)}
					if edit != nil {
						edit(o)
					}
					r := request(bob, "plain")
					r.Identity.Admin = admin
					if len(stmts) > 0 {
						r.Identity.Attrs = map[string][]byte{"user.rgw.user-policy": userPolicyAttr(stmts...)}
					}
					return op.Run(ctx, o, r)
				}
				absent := func(ctx context.Context) {
					GinkgoHelper()
					_, err := store.GetBucket(ctx, "", "plain")
					Expect(err).To(MatchError(op.ErrNoSuchBucket), "nothing created")
				}
				locked := func(ctx context.Context) {
					GinkgoHelper()
					rec, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					Expect(rec.Info.ObjLockEnabled()).To(BeTrue())
				}

				DescribeTable("refuses a bucket with object lock with 403 AccessDenied, creating nothing, when the policy denies either on the bucket",
					func(ctx SpecContext, action string) {
						err := createUnder(ctx, false, lock("true"), policyStatement("Deny", action, "arn:aws:s3:::plain"))
						Expect(err).To(MatchError(op.ErrAccessDenied))
						absent(ctx)
					},
					Entry("s3:PutBucketObjectLockConfiguration", "s3:PutBucketObjectLockConfiguration"),
					Entry("s3:PutBucketVersioning", "s3:PutBucketVersioning"),
				)
				It("creates it when the policy allows both", func(ctx SpecContext) {
					Expect(createUnder(ctx, false, lock("true"),
						policyStatement("Allow", "s3:CreateBucket", "arn:aws:s3:::plain"),
						policyStatement("Allow", "s3:PutBucketObjectLockConfiguration", "arn:aws:s3:::plain"),
						policyStatement("Allow", "s3:PutBucketVersioning", "arn:aws:s3:::plain"))).To(Succeed())
					locked(ctx)
				})
				It("evaluates both on the new bucket's ARN, so a Deny of another bucket does not refuse it", func(ctx SpecContext) {
					Expect(createUnder(ctx, false, lock("true"),
						policyStatement("Deny", "s3:PutBucketObjectLockConfiguration", "arn:aws:s3:::other"),
						policyStatement("Deny", "s3:PutBucketVersioning", "arn:aws:s3:::other"))).To(Succeed())
					locked(ctx)
				})
				DescribeTable("asks for neither without object lock",
					func(ctx SpecContext, edit func(*op.CreateBucket)) {
						Expect(createUnder(ctx, false, edit,
							policyStatement("Deny", "s3:PutBucketObjectLockConfiguration", "*"),
							policyStatement("Deny", "s3:PutBucketVersioning", "*"))).To(Succeed())
						rec, err := store.GetBucket(ctx, "", "plain")
						Expect(err).NotTo(HaveOccurred())
						Expect(rec.Info.Flags).To(BeZero())
					},
					Entry("a header of false", lock("false")),
					Entry("no header", nil),
				)
				It("checks the header's value first, answering a value other than true or false 400", func(ctx SpecContext) {
					err := createUnder(ctx, false, lock("maybe"), policyStatement("Deny", "s3:PutBucketVersioning", "*"))
					Expect(err).To(MatchError(op.ErrInvalidArgument))
					absent(ctx)
				})
				It("lets an admin through either denial, as Run lets one through the permission check", func(ctx SpecContext) {
					Expect(createUnder(ctx, true, lock("true"),
						policyStatement("Deny", "s3:PutBucketObjectLockConfiguration", "*"),
						policyStatement("Deny", "s3:PutBucketVersioning", "*"))).To(Succeed())
					locked(ctx)
				})
				It("refuses the owner's re-create of a bucket it already owns, before finding that the bucket exists", func(ctx SpecContext) {
					Expect(createUnder(ctx, false, nil)).To(Succeed())
					before, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					err = createUnder(ctx, false, lock("true"), policyStatement("Deny", "s3:PutBucketVersioning", "arn:aws:s3:::plain"))
					Expect(err).To(MatchError(op.ErrAccessDenied), "radosgw answers it 200, rgw_rest_s3.cc:2554-2555 at v19.2.7")
					after, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					Expect(after).To(Equal(before), "the record unchanged")
				})
			})
		})
		// Amazon S3's CreateBucket reference, retrieved 2026-10-21: "if you
		// specify an access control list (ACL) and set it to public-read,
		// public-read-write, authenticated-read, or if you explicitly specify
		// any other custom ACLs, both s3:CreateBucket and s3:PutBucketAcl
		// permissions are required".
		Describe("an ACL other than private", func() {
			BeforeEach(func() { env.Authz = authz.New(authz.DefaultConfig(store.Release())) })
			nonPrivate := func(o *op.CreateBucket) { o.NonPrivateACL = true }
			createUnder := func(ctx context.Context, admin bool, edit func(*op.CreateBucket), stmts ...string) error {
				o := &op.CreateBucket{ACL: policyOf(bob)}
				if edit != nil {
					edit(o)
				}
				r := request(bob, "plain")
				r.Identity.Admin = admin
				r.Identity.Attrs = map[string][]byte{"user.rgw.user-policy": userPolicyAttr(stmts...)}
				return op.Run(ctx, o, r)
			}
			const denyACL = `{"Effect":"Deny","Action":"s3:PutBucketAcl","Resource":"arn:aws:s3:::plain"}`
			exists := func(ctx context.Context) bool {
				_, err := store.GetBucket(ctx, "", "plain")
				return err == nil
			}

			It("is refused with 403 AccessDenied, creating nothing, when the policy denies s3:PutBucketAcl on the bucket", func(ctx SpecContext) {
				Expect(createUnder(ctx, false, nonPrivate, denyACL)).To(MatchError(op.ErrAccessDenied))
				Expect(exists(ctx)).To(BeFalse(), "nothing created")
			})
			It("is created when the policy allows s3:PutBucketAcl", func(ctx SpecContext) {
				Expect(createUnder(ctx, false, nonPrivate,
					policyStatement("Allow", "s3:CreateBucket", "arn:aws:s3:::plain"),
					policyStatement("Allow", "s3:PutBucketAcl", "arn:aws:s3:::plain"))).To(Succeed())
				Expect(exists(ctx)).To(BeTrue())
			})
			It("asks for no s3:PutBucketAcl for a private ACL or none", func(ctx SpecContext) {
				Expect(createUnder(ctx, false, nil, denyACL)).To(Succeed())
				Expect(exists(ctx)).To(BeTrue())
			})
			It("is refused when s3:PutBucketAcl is allowed and an object lock action is not", func(ctx SpecContext) {
				err := createUnder(ctx, false, func(o *op.CreateBucket) {
					nonPrivate(o)
					o.ObjectLock, o.HasObjectLock = "true", true
				}, policyStatement("Deny", "s3:PutBucketVersioning", "*"))
				Expect(err).To(MatchError(op.ErrAccessDenied))
				Expect(exists(ctx)).To(BeFalse(), "nothing created")
			})
			It("lets an admin through the denial", func(ctx SpecContext) {
				Expect(createUnder(ctx, true, nonPrivate, denyACL)).To(Succeed())
				Expect(exists(ctx)).To(BeTrue())
			})
			It("refuses the owner's re-create of a bucket it already owns with that ACL, before finding that the bucket exists", func(ctx SpecContext) {
				Expect(createUnder(ctx, false, nonPrivate,
					policyStatement("Allow", "s3:CreateBucket", "arn:aws:s3:::plain"),
					policyStatement("Allow", "s3:PutBucketAcl", "arn:aws:s3:::plain"))).To(Succeed())
				before, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(createUnder(ctx, false, nonPrivate, denyACL)).To(MatchError(op.ErrAccessDenied), "radosgw answers it 200, rgw_rest_s3.cc:2554-2555 at v19.2.7")
				after, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(after).To(Equal(before), "the record unchanged")
			})
		})
		Describe("x-amz-object-ownership", func() {
			owning := func(own acl.Ownership) func(*op.CreateBucket) {
				return func(o *op.CreateBucket) { o.ObjectOwnership = &own }
			}
			// publicRead is bob's ACL with a grant to AllUsers, as the headers
			// x-amz-acl: public-read build it.
			publicRead := func(o *op.CreateBucket) {
				o.ACL.ACL.AddGrant(acl.Grant{Type: acl.GranteeGroup, Group: acl.GroupAllUsers, Permission: acl.PermRead})
				o.NonPrivateACL = true
			}
			attrs := func(ctx context.Context) map[string][]byte {
				GinkgoHelper()
				rec, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				return rec.Attrs
			}
			absent := func(ctx context.Context) {
				GinkgoHelper()
				_, err := store.GetBucket(ctx, "", "plain")
				Expect(err).To(MatchError(op.ErrNoSuchBucket), "nothing created")
			}

			DescribeTable("stores the setting in the new bucket's attrs as v21.1.2 encodes it, beside its ACL",
				func(ctx SpecContext, own acl.Ownership) {
					_, _, err := create(ctx, bob, "plain", owning(own))
					Expect(err).NotTo(HaveOccurred())
					Expect(attrs(ctx)).To(HaveKeyWithValue(acl.AttrOwnershipControls, ownershipAttr(own)),
						"rgw_op.cc:4233-4237 at v21.1.2")
					Expect(attrs(ctx)).To(HaveKeyWithValue(meta.AttrACL, encodedPolicy(policyOf(bob))))
				},
				Entry("BucketOwnerEnforced", acl.BucketOwnerEnforced),
				Entry("BucketOwnerPreferred", acl.BucketOwnerPreferred),
				Entry("ObjectWriter", acl.ObjectWriter),
			)
			It("stores no setting for a request without the header, as no release has a default", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(attrs(ctx)).NotTo(HaveKey(acl.AttrOwnershipControls), "rgw_op.cc:4233-4237 at v21.1.2")
			})
			It("answers the owner's re-create with another setting as having existed, changing nothing", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain", owning(acl.ObjectWriter))
				Expect(err).NotTo(HaveOccurred())
				before, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				o, _, err := create(ctx, bob, "plain", owning(acl.BucketOwnerEnforced))
				Expect(err).NotTo(HaveOccurred(), "the existing-bucket checks compare no setting, rgw_op.cc:4150-4214 at v21.1.2")
				Expect(o.Existed).To(BeTrue())
				after, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(after).To(Equal(before))
			})

			// Amazon S3's CreateBucket reference: "To set an ACL on a bucket as
			// part of a CreateBucket request, you must explicitly set S3 Object
			// Ownership for the bucket to a different value than the default,
			// BucketOwnerEnforced."
			Describe("BucketOwnerEnforced with an ACL other than the default private one", func() {
				It("is refused with 400 InvalidBucketAclWithObjectOwnership, creating nothing, where v21.1.2 creates it", func(ctx SpecContext) {
					_, _, err := create(ctx, bob, "plain", owning(acl.BucketOwnerEnforced), publicRead)
					Expect(err).To(MatchError(op.ErrInvalidBucketACL))
					Expect(op.AsError(err).Status).To(Equal(400))
					Expect(messageOf(err)).To(Equal(privateMessage))
					absent(ctx)
				})
				It("is the ACL PutBucketOwnershipControls compares, so a grant header to another user is refused too", func(ctx SpecContext) {
					_, _, err := create(ctx, bob, "plain", owning(acl.BucketOwnerEnforced), func(o *op.CreateBucket) {
						o.ACL.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner("alice"), Name: "Alice", Permission: acl.PermRead})
						o.NonPrivateACL = true
					})
					Expect(err).To(MatchError(op.ErrInvalidBucketACL))
					absent(ctx)
				})
				// Amazon S3's canned ACL table says of bucket-owner-full-control
				// and bucket-owner-read: "If you specify this canned ACL when
				// creating a bucket, Amazon S3 ignores it."
				DescribeTable("builds a bucket-owner canned ACL as the private one, which radosgw builds with a grant to an empty bucket owner",
					func(ctx SpecContext, canned string) {
						p, err := acl.Canned(acl.Owner{ID: meta.ParseOwner("bob"), DisplayName: "Bob"}, acl.Owner{}, canned)
						Expect(err).NotTo(HaveOccurred())
						_, _, err = create(ctx, bob, "plain", owning(acl.BucketOwnerEnforced), func(o *op.CreateBucket) {
							o.ACL, o.CannedACL, o.NonPrivateACL = p, canned, true
						})
						Expect(err).NotTo(HaveOccurred())
						Expect(attrs(ctx)).To(HaveKeyWithValue(meta.AttrACL, encodedPolicy(policyOf(bob))))
						Expect(attrs(ctx)).To(HaveKeyWithValue(acl.AttrOwnershipControls, ownershipAttr(acl.BucketOwnerEnforced)))
					},
					Entry("bucket-owner-full-control", "bucket-owner-full-control"),
					Entry("bucket-owner-read", "bucket-owner-read"),
				)
				It("keeps a bucket-owner canned ACL as built under another setting", func(ctx SpecContext) {
					p, err := acl.Canned(acl.Owner{ID: meta.ParseOwner("bob"), DisplayName: "Bob"}, acl.Owner{}, "bucket-owner-full-control")
					Expect(err).NotTo(HaveOccurred())
					_, _, err = create(ctx, bob, "plain", owning(acl.BucketOwnerPreferred), func(o *op.CreateBucket) {
						o.ACL, o.CannedACL, o.NonPrivateACL = p, "bucket-owner-full-control", true
					})
					Expect(err).NotTo(HaveOccurred())
					Expect(attrs(ctx)).To(HaveKeyWithValue(meta.AttrACL, encodedPolicy(p)))
				})
				// The request stores the private ACL, so that is what is
				// compared; v21.1.2 compares the ACL it builds, and stores
				// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_op.cc#L4194-L4210 at v21.1.2).
				Describe("ignored for a bucket-owner canned ACL", func() {
					enforced := func(canned string) func(*op.CreateBucket) {
						return func(o *op.CreateBucket) {
							p, err := acl.Canned(acl.Owner{ID: meta.ParseOwner("bob"), DisplayName: "Bob"}, acl.Owner{}, canned)
							Expect(err).NotTo(HaveOccurred())
							owning(acl.BucketOwnerEnforced)(o)
							o.ACL, o.CannedACL, o.NonPrivateACL = p, canned, true
						}
					}
					plain := func(*op.CreateBucket) {}
					DescribeTable("compares the private ACL such a request stores, whichever request comes first",
						func(ctx SpecContext, first, second func(*op.CreateBucket)) {
							_, _, err := create(ctx, bob, "plain", first)
							Expect(err).NotTo(HaveOccurred())
							before, err := store.GetBucket(ctx, "", "plain")
							Expect(err).NotTo(HaveOccurred())
							o, _, err := create(ctx, bob, "plain", second)
							Expect(err).NotTo(HaveOccurred())
							Expect(o.Existed).To(BeTrue())
							after, err := store.GetBucket(ctx, "", "plain")
							Expect(err).NotTo(HaveOccurred())
							Expect(after).To(Equal(before), "the record unchanged")
						},
						Entry("itself, bucket-owner-full-control", enforced("bucket-owner-full-control"), enforced("bucket-owner-full-control")),
						Entry("itself, bucket-owner-read", enforced("bucket-owner-read"), enforced("bucket-owner-read")),
						Entry("the private ACL first", plain, enforced("bucket-owner-full-control")),
						Entry("the private ACL second", enforced("bucket-owner-full-control"), plain),
						Entry("the other canned ACL second", enforced("bucket-owner-full-control"), enforced("bucket-owner-read")),
					)
					DescribeTable("refuses another ACL, whichever request comes first",
						func(ctx SpecContext, first, second func(*op.CreateBucket)) {
							_, _, err := create(ctx, bob, "plain", first)
							Expect(err).NotTo(HaveOccurred())
							_, _, err = create(ctx, bob, "plain", second)
							Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
							Expect(messageOf(err)).To(Equal("Cannot modify existing access control policy"))
						},
						Entry("public-read first", publicRead, enforced("bucket-owner-full-control")),
						Entry("public-read second", enforced("bucket-owner-full-control"), publicRead),
						Entry("the canned ACL without the setting second", enforced("bucket-owner-full-control"), func(o *op.CreateBucket) {
							enforced("bucket-owner-full-control")(o)
							o.ObjectOwnership = nil
						}),
					)
					It("lets both of two such creations at once through", func(ctx SpecContext) {
						gate := store.Site.On(cephtap.Writes, store.Site.At(store.EntryPoint(meta.BucketID{Name: "plain"}))).Times(2).Hold()
						errs := make(chan error, 2)
						for range 2 {
							go func() {
								defer GinkgoRecover()
								_, _, err := create(ctx, bob, "plain", enforced("bucket-owner-full-control"))
								errs <- err
							}()
						}
						Eventually(gate.Held).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(5 * time.Millisecond).Should(HaveLen(2))
						gate.Open()
						for range 2 {
							Eventually(ctx, errs).WithTimeout(30 * time.Second).Should(Receive(BeNil()))
						}
					})
				})
				It("answers the owner's re-create of a bucket holding radosgw's bucket-owner ACL as having existed, as radosgw does", func(ctx SpecContext) {
					p, err := acl.Canned(acl.Owner{ID: meta.ParseOwner("bob"), DisplayName: "Bob"}, acl.Owner{}, "bucket-owner-full-control")
					Expect(err).NotTo(HaveOccurred())
					withCanned := func(o *op.CreateBucket) {
						o.ACL, o.CannedACL, o.NonPrivateACL = p, "bucket-owner-full-control", true
					}
					_, _, err = create(ctx, bob, "plain", withCanned)
					Expect(err).NotTo(HaveOccurred())
					before, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					o, _, err := create(ctx, bob, "plain", owning(acl.BucketOwnerEnforced), withCanned)
					Expect(err).NotTo(HaveOccurred(), "-ERR_BUCKET_EXISTS, rgw_op.cc:4205-4210 at v21.1.2")
					Expect(o.Existed).To(BeTrue())
					after, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					Expect(after).To(Equal(before), "neither the ACL nor a setting written")
				})
				It("refuses the owner's re-create of its own bucket with that ACL, before finding that the bucket exists", func(ctx SpecContext) {
					_, _, err := create(ctx, bob, "plain", publicRead)
					Expect(err).NotTo(HaveOccurred())
					before, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					_, _, err = create(ctx, bob, "plain", owning(acl.BucketOwnerEnforced), publicRead)
					Expect(err).To(MatchError(op.ErrInvalidBucketACL),
						"v21.1.2 answers it 200, the stored ACL being the request's, rgw_op.cc:4194-4210 at v21.1.2")
					after, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					Expect(after).To(Equal(before), "the record unchanged")
				})
				DescribeTable("is not refused for another setting or the default private ACL",
					func(ctx SpecContext, edit ...func(*op.CreateBucket)) {
						_, _, err := create(ctx, bob, "plain", edit...)
						Expect(err).NotTo(HaveOccurred())
						_, err = store.GetBucket(ctx, "", "plain")
						Expect(err).NotTo(HaveOccurred())
					},
					Entry("BucketOwnerEnforced with x-amz-acl: private", owning(acl.BucketOwnerEnforced)),
					Entry("BucketOwnerPreferred with public-read", owning(acl.BucketOwnerPreferred), publicRead),
					Entry("ObjectWriter with public-read", owning(acl.ObjectWriter), publicRead),
				)
			})

			// Amazon S3's CreateBucket reference, retrieved 2026-10-21: "If
			// your CreateBucket request includes the x-amz-object-ownership
			// header, then the s3:PutBucketOwnershipControls permission is
			// required."
			Describe("authorized for s3:PutBucketOwnershipControls beside s3:CreateBucket", func() {
				BeforeEach(func() { env.Authz = authz.New(authz.DefaultConfig(store.Release())) })
				createUnder := func(ctx context.Context, admin bool, edit func(*op.CreateBucket), stmts ...string) error {
					o := &op.CreateBucket{ACL: policyOf(bob)}
					if edit != nil {
						edit(o)
					}
					r := request(bob, "plain")
					r.Identity.Admin = admin
					r.Identity.Attrs = map[string][]byte{"user.rgw.user-policy": userPolicyAttr(stmts...)}
					return op.Run(ctx, o, r)
				}
				const denyOwnership = `{"Effect":"Deny","Action":"s3:PutBucketOwnershipControls","Resource":"arn:aws:s3:::plain"}`

				DescribeTable("refuses the header, whatever its value, with 403 AccessDenied, creating nothing, when the policy denies it on the bucket",
					func(ctx SpecContext, own acl.Ownership) {
						Expect(createUnder(ctx, false, owning(own), denyOwnership)).To(MatchError(op.ErrAccessDenied),
							"v21.1.2's check runs before get_params sets the value, rgw_op.cc:3754-3759 and :4067")
						absent(ctx)
					},
					Entry("BucketOwnerEnforced", acl.BucketOwnerEnforced),
					Entry("ObjectWriter, the setting a bucket without one acts under", acl.ObjectWriter),
				)
				It("creates the bucket when the policy allows it", func(ctx SpecContext) {
					Expect(createUnder(ctx, false, owning(acl.BucketOwnerPreferred),
						policyStatement("Allow", "s3:CreateBucket", "arn:aws:s3:::plain"),
						policyStatement("Allow", "s3:PutBucketOwnershipControls", "arn:aws:s3:::plain"))).To(Succeed())
					Expect(attrs(ctx)).To(HaveKeyWithValue(acl.AttrOwnershipControls, ownershipAttr(acl.BucketOwnerPreferred)))
				})
				It("evaluates it on the new bucket's ARN, so a Deny of another bucket does not refuse it", func(ctx SpecContext) {
					Expect(createUnder(ctx, false, owning(acl.BucketOwnerPreferred),
						policyStatement("Deny", "s3:PutBucketOwnershipControls", "arn:aws:s3:::other"))).To(Succeed())
				})
				It("asks for none without the header", func(ctx SpecContext) {
					Expect(createUnder(ctx, false, nil, policyStatement("Deny", "s3:PutBucketOwnershipControls", "*"))).To(Succeed())
				})
				It("lets an admin through the denial, as Run lets one through the permission check", func(ctx SpecContext) {
					Expect(createUnder(ctx, true, owning(acl.BucketOwnerEnforced), denyOwnership)).To(Succeed())
					Expect(attrs(ctx)).To(HaveKeyWithValue(acl.AttrOwnershipControls, ownershipAttr(acl.BucketOwnerEnforced)))
				})
				It("refuses the owner's re-create of a bucket it already owns, before finding that the bucket exists", func(ctx SpecContext) {
					Expect(createUnder(ctx, false, nil)).To(Succeed())
					before, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					Expect(createUnder(ctx, false, owning(acl.ObjectWriter), denyOwnership)).To(MatchError(op.ErrAccessDenied))
					after, err := store.GetBucket(ctx, "", "plain")
					Expect(err).NotTo(HaveOccurred())
					Expect(after).To(Equal(before), "the record unchanged")
				})
				It("refuses a denied requester with 403 before it judges BucketOwnerEnforced over a public ACL", func(ctx SpecContext) {
					Expect(createUnder(ctx, false, func(o *op.CreateBucket) {
						owning(acl.BucketOwnerEnforced)(o)
						publicRead(o)
					}, policyStatement("Allow", "s3:PutBucketAcl", "*"), denyOwnership)).To(MatchError(op.ErrAccessDenied))
					absent(ctx)
				})
			})
		})
		Describe("a requested bucket index", func() {
			index := func(o *op.CreateBucket) { o.BucketIndex = &op.RequestedIndex{Type: meta.IndexNormal} }
			It("answers NotImplemented and creates nothing", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain", index)
				Expect(err).To(MatchError(op.ErrNotImplemented))
				_, err = store.GetBucket(ctx, "", "plain")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
			})
			It("comes after the object-lock header's check", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain", index, func(o *op.CreateBucket) { o.ObjectLock, o.HasObjectLock = "maybe", true })
				Expect(err).To(MatchError(op.ErrInvalidArgument), "get_params checks the header after the body, rgw_rest_s3.cc:2695-2701 at v20.2.4")
			})
			It("comes after the location constraint's and placement's checks", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain", index, func(o *op.CreateBucket) { o.LocationConstraint = "other" })
				Expect(err).To(MatchError(op.ErrInvalidLocationConstraint))
				_, _, err = create(ctx, bob, "plain", index, func(o *op.CreateBucket) { o.Placement = meta.PlacementRule{Name: "absent"} })
				Expect(err).To(MatchError(op.ErrInvalidLocationConstraint))
			})
			It("leaves another owner's existing bucket to the existing-bucket checks", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred())
				alice.Info.MaxBuckets = 0
				_, _, err = create(ctx, alice, "plain", index)
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists), "radosgw's 409, rgw_op.cc:3797-3806 at v20.2.4")
			})
			It("creates nothing when the bucket goes while the request is answered", func(ctx SpecContext) {
				_, _, err := create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred())
				removedMeanwhile("plain")
				_, _, err = create(ctx, bob, "plain", index)
				Expect(err).To(MatchError(op.ErrNotImplemented))
				_, err = store.GetBucket(ctx, "", "plain")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
			})
		})
	})

	Describe("DeleteBucket", func() {
		BeforeEach(func(ctx SpecContext) {
			_, _, err := create(ctx, bob, "plain")
			Expect(err).NotTo(HaveOccurred())
		})
		It("is radosgw's delete_bucket, a delete authorized as s3:DeleteBucket", func() {
			o := &op.DeleteBucket{}
			Expect(o.Name()).To(Equal("delete_bucket"))
			Expect(o.Action()).To(Equal(policy.S3DeleteBucket))
			Expect(o.OpMask()).To(Equal(op.OpTypeDelete))
		})
		It("deletes the bucket", func(ctx SpecContext) {
			Expect(op.Run(ctx, &op.DeleteBucket{}, request(bob, "plain"))).To(Succeed())
			_, err := store.GetBucket(ctx, "", "plain")
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
		})
		It("answers NoSuchBucket for a missing bucket", func(ctx SpecContext) {
			Expect(op.Run(ctx, &op.DeleteBucket{}, request(bob, "missing"))).To(MatchError(op.ErrNoSuchBucket))
		})
		It("answers BucketNotEmpty for a bucket with objects", func(ctx SpecContext) {
			rec, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			store.AddObject(rec, meta.ObjKey{Name: "k"}, "v", op.PutParams{})
			Expect(op.Run(ctx, &op.DeleteBucket{}, request(bob, "plain"))).To(MatchError(op.ErrBucketNotEmpty))
		})
		It("refuses a requester the authorizer refuses", func(ctx SpecContext) {
			Expect(op.Run(ctx, &op.DeleteBucket{}, request(alice, "plain"))).To(MatchError(op.ErrAccessDenied))
		})
		for name, admin := range map[string]bool{"refuses a requester": false, "lets an admin through": true} {
			It(name+" whom the bucket, changed since it was loaded, no longer lets delete it", func(ctx SpecContext) {
				rec, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				// The first read of the instance is the load, the second the delete's.
				store.Site.On(cephtap.Reads, store.Site.At(store.Instance(rec.Info.Bucket))).Skip(1).Before(func(ctx context.Context, _ cephtap.Op) {
					editBucket(ctx, store, func(now *op.BucketRecord) { now.Info.Owner = meta.UserOwner(alice.Info.UserID) })
				}).Send()
				r := request(bob, "plain")
				r.Identity.Admin = admin
				err = op.Run(ctx, &op.DeleteBucket{}, r)
				_, gone := store.GetBucket(ctx, "", "plain")
				if admin {
					Expect(err).NotTo(HaveOccurred())
					Expect(gone).To(MatchError(op.ErrNoSuchBucket))
				} else {
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(gone).NotTo(HaveOccurred())
				}
			})
		}
	})

	Describe("StatBucket", func() {
		BeforeEach(func(ctx SpecContext) {
			_, _, err := create(ctx, bob, "plain")
			Expect(err).NotTo(HaveOccurred())
			rec, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			store.AddObject(rec, meta.ObjKey{Name: "k"}, "abc", op.PutParams{})
			store.Settle(rec, meta.ObjKey{Name: "k"})
		})
		It("is radosgw's stat_bucket, a read authorized as s3:ListBucket", func() {
			o := &op.StatBucket{}
			Expect(o.Name()).To(Equal("stat_bucket"))
			Expect(o.Action()).To(Equal(policy.S3ListBucket), "rgw_op.cc:2989-2991")
			Expect(o.OpMask()).To(Equal(op.OpTypeRead))
		})
		It("reads the bucket's stats when asked", func(ctx SpecContext) {
			o := &op.StatBucket{ReadStats: true}
			Expect(op.Run(ctx, o, request(bob, "plain"))).To(Succeed())
			Expect(o.Stats.NumObjects).To(BeEquivalentTo(1))
			Expect(o.Stats.Size).To(BeEquivalentTo(3))
		})
		It("reads no stats otherwise", func(ctx SpecContext) {
			rec, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			pool, ns, _ := store.Shard(rec, "k")
			index := store.Site.Record(cephtap.In(store.Site.Place(pool, ns)))
			Expect(op.Run(ctx, &op.StatBucket{}, request(bob, "plain"))).To(Succeed())
			Expect(index.Ops()).To(BeEmpty(), "v20.2.4 rgw_op.cc:3262-3264")
		})
		It("redirects a request for another zonegroup's bucket, its owner's too", func(ctx SpecContext) {
			rec, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			rec.Info.Zonegroup = "elsewhere"
			Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
			// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L558-L574,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L588-L604
			Expect(op.Run(ctx, &op.StatBucket{}, request(bob, "plain"))).To(MatchError(op.ErrPermanentRedirect))
		})
		It("answers NoSuchBucket for a missing bucket", func(ctx SpecContext) {
			Expect(op.Run(ctx, &op.StatBucket{}, request(bob, "missing"))).To(MatchError(op.ErrNoSuchBucket))
		})
	})

	Describe("GetBucketLocation", func() {
		DescribeTable("names the bucket's zonegroup by its api name, as get_zonegroup finds it",
			func(ctx SpecContext, withPeriod bool, bucketZG, want string) {
				newStore(ctx, withPeriod, meta.ZoneGroup{ID: "zg-2", Name: "west", APIName: "west"})
				_, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "plain", Owner: meta.UserOwner(bob.Info.UserID), Zonegroup: bucketZG})
				Expect(err).NotTo(HaveOccurred())
				o := &op.GetBucketLocation{}
				Expect(op.Run(ctx, o, request(bob, "plain"))).To(Succeed())
				Expect(o.APIName).To(Equal(want))
			},
			Entry("this zonegroup", true, zgID, apiName),
			Entry("another zonegroup of the period", true, "zg-2", "west"),
			Entry("a zonegroup the period lacks: its id, rgw_rest_s3.cc:2141-2145", true, "zg-9", "zg-9"),
			Entry("a zonegroup the period lacks named default: nothing", true, "default", ""),
			Entry("another zonegroup without a period: get_zonegroup's empty zonegroup, svc_zone.cc:634-643", false, "zg-9", ""),
		)
		It("answers NoSuchBucket for a missing bucket", func(ctx SpecContext) {
			Expect(op.Run(ctx, &op.GetBucketLocation{}, request(bob, "missing"))).To(MatchError(op.ErrNoSuchBucket))
		})
	})
})
