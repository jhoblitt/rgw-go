//go:build integration

package s3_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("create_bucket, delete_bucket, stat_bucket and get_bucket_location", cephtest.CheckCluster, func() {
	const locationHead = `<?xml version="1.0" encoding="UTF-8"?><LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`
	var (
		store *cephsite.Store
		env   *op.Env
		alice *op.UserRecord
		bob   *op.UserRecord
		h     *s3.Handler
	)
	setup := func(ctx context.Context, apiName string) {
		zg := meta.ZoneGroup{
			ID: "zg-1", Name: apiName, APIName: apiName, IsMaster: true,
			DefaultPlacement: meta.PlacementRule{Name: "default-placement"},
			PlacementTargets: map[string]meta.ZoneGroupPlacementTarget{
				"default-placement": {Name: "default-placement", StorageClasses: []string{meta.StorageClassStandard, "WARM"}},
			},
		}
		pools := meta.NewZonePlacementInfo()
		pools.StorageClasses = meta.ZoneStorageClasses{meta.StorageClassStandard: {DataPool: &meta.Pool{}}, "WARM": {DataPool: &meta.Pool{}}}
		period := meta.NewPeriod()
		period.ID = "period-1"
		store = newStore(ctx, storeConfig{
			Release: cephlink.Release(), ZoneGroup: zg, Period: period,
			Params: meta.ZoneParams{PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": pools}},
		})
		alice = store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll, MaxBuckets: 1000})
		bob = store.AddUser(meta.UserInfo{
			UserID: meta.UserID{ID: "bob"}, DisplayName: "Bob", OpMask: op.OpTypeAll, MaxBuckets: 1000,
			UserQuota: meta.Quota{MaxSize: 4096, MaxObjects: 7, Enabled: true},
		})
		env = testEnv(store)
		h = s3.NewHandler(env, authAs(bob), testConfig(s3.Config{}))
	}
	BeforeEach(func(ctx SpecContext) { setup(ctx, "ceph-objectstore") })
	as := func(who *op.UserRecord) *s3.Handler { return s3.NewHandler(env, authAs(who), testConfig(s3.Config{})) }
	put := func(target, body string, hdr ...string) *httptest.ResponseRecorder {
		var b io.Reader
		if body != "" {
			b = strings.NewReader(body)
		}
		return serveReq(h, http.MethodPut, target, b, hdr...)
	}
	config := func(inner string) string {
		return "<CreateBucketConfiguration>" + inner + "</CreateBucketConfiguration>"
	}
	bucketACL := func(ctx context.Context) acl.Policy {
		GinkgoHelper()
		rec, err := store.GetBucket(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		p, err := op.BucketACLFor(ctx, rec)
		Expect(err).NotTo(HaveOccurred())
		return p
	}

	Describe("PUT bucket", func() {
		It("creates the bucket for the requester, answering 200 with no body", func(ctx SpecContext) {
			rec := put("/plain", "")
			Expect(rec.Code).To(Equal(200), rec.Body.String())
			Expect(rec.Body.String()).To(BeEmpty())
			Expect(rec.Header().Get("Content-Length")).To(Equal("0"))
			Expect(rec.Header()).NotTo(HaveKey("Content-Type"), "end_header sends no type for an empty body, rgw_rest.cc:611-619")
			b, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(b.Info.Owner).To(Equal(meta.UserOwner(bob.Info.UserID)))
			Expect(bucketACL(ctx)).To(Equal(acl.DefaultPolicy(meta.UserOwner(bob.Info.UserID), "Bob")),
				"a private canned ACL: the owner's FULL_CONTROL")
		})
		It("answers the owner's re-create 200 and another owner's 409", func() {
			Expect(put("/plain", "").Code).To(Equal(200))
			Expect(put("/plain", "").Code).To(Equal(200), "rgw_rest_s3.cc:2546-2547")
			rec := serveReq(as(alice), http.MethodPut, "/plain", nil)
			Expect(rec.Code).To(Equal(409))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>BucketAlreadyExists</Code>"))
		})
		It("refuses an invalid name", func() {
			rec := put("/ab", "")
			Expect(rec.Code).To(Equal(400))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidBucketName</Code>"))
		})
		It("checks the name under rgw_relaxed_s3_bucket_names", func() {
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_relaxed_s3_bucket_names": "true"})
			Expect(put("/Under_score", "").Code).To(Equal(200))
		})
		It("refuses a location constraint the period lacks with radosgw's message", func() {
			rec := put("/plain", config("<LocationConstraint>zz</LocationConstraint>"))
			Expect(rec.Code).To(Equal(400))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidLocationConstraint</Code><Message>The zz location constraint is not valid.</Message>"))
		})
		It("accepts this zonegroup's api name and takes the placement after a colon", func(ctx SpecContext) {
			Expect(put("/plain", config("<LocationConstraint>ceph-objectstore</LocationConstraint>")).Code).To(Equal(200))
			rec := put("/other", config("<LocationConstraint>ceph-objectstore:absent</LocationConstraint>"))
			Expect(rec.Code).To(Equal(400), "the placement half is a placement name, rgw_rest_s3.cc:2526-2531")
			Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidLocationConstraint</Code>"))
		})
		It("takes the storage class from x-amz-storage-class", func(ctx SpecContext) {
			Expect(put("/plain", "", "x-amz-storage-class", "WARM").Code).To(Equal(200))
			b, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(b.Info.PlacementRule).To(Equal(meta.PlacementRule{Name: "default-placement", StorageClass: "WARM"}))
		})
		DescribeTable("refuses a body that is not a CreateBucketConfiguration",
			func(body, message string) {
				rec := put("/plain", body)
				Expect(rec.Code).To(Equal(400), body)
				Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidArgument</Code><Message>" + message + "</Message>"))
			},
			Entry("not XML", "nope", ""),
			Entry("another root", "<Other><LocationConstraint>x</LocationConstraint></Other>", "Missing required element CreateBucketConfiguration"),
			Entry("a prefixed root", `<s3:CreateBucketConfiguration xmlns:s3="x"><LocationConstraint>ceph-objectstore</LocationConstraint></s3:CreateBucketConfiguration>`,
				"Missing required element CreateBucketConfiguration"),
		)
		It("creates the bucket in the default zonegroup for a configuration without a LocationConstraint", func(ctx SpecContext) {
			Expect(put("/plain", config("")).Code).To(Equal(200), "v20.2.4 rgw_rest_s3.cc:2644-2649")
			b, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(b.Info.Zonegroup).To(Equal("zg-1"))
		})
		DescribeTable("compares the object lock a re-create asks for with the bucket's",
			func(ctx SpecContext, first string, again []string, code int) {
				lock := func(values ...string) *httptest.ResponseRecorder {
					req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/plain", nil)
					for _, v := range values {
						req.Header.Add("X-Amz-Bucket-Object-Lock-Enabled", v)
					}
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					return rec
				}
				Expect(lock(first).Code).To(Equal(200))
				rec := lock(again...)
				Expect(rec.Code).To(Equal(code), rec.Body.String())
				switch code {
				case 200:
					Expect(rec.Body.String()).To(BeEmpty())
				case 400:
					Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidArgument</Code>"))
				default:
					Expect(rec.Body.String()).To(ContainSubstring("<Code>BucketAlreadyExists</Code><Message>Cannot modify existing bucket&apos;s object lock</Message>"))
				}
				b, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(b.Info.ObjLockEnabled()).To(Equal(first == "true"), "the bucket is as it was")
			},
			Entry("locked, true", "true", []string{"true"}, 200),
			Entry("locked, TRUE", "true", []string{"TRUE"}, 200),
			Entry("locked, False", "true", []string{"False"}, 409),
			Entry("locked, no header", "true", nil, 409),
			Entry("locked, another word", "true", []string{"maybe"}, 400),
			Entry("locked, true and then false", "true", []string{"true", "false"}, 409),
			Entry("unlocked, false", "false", []string{"false"}, 200),
			Entry("unlocked, no header", "false", nil, 200),
			Entry("unlocked, tRUE", "false", []string{"tRUE"}, 409),
			Entry("unlocked, false and then true", "false", []string{"false", "true"}, 409),
			Entry("unlocked, an empty value", "false", []string{""}, 400),
		)
		Describe("of a bucket another owner has", func() {
			const unavailable = "<Code>BucketAlreadyExists</Code><Message>The requested bucket name is not available. " +
				"The bucket namespace is shared by all users of the system. Specify a different name and try again.</Message>"
			asIdentity := func(id op.Identity) *s3.Handler {
				return s3.NewHandler(env, s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
					return &op.AuthResult{Identity: id}, nil
				}), testConfig(s3.Config{}))
			}
			identity := func(who *op.UserRecord) op.Identity {
				return op.Identity{User: &who.Info, Owner: meta.UserOwner(who.Info.UserID), Tenant: who.Info.UserID.Tenant, OpMask: who.Info.OpMask}
			}
			account := func(id op.Identity, acctID string) op.Identity {
				acct := meta.NewAccountInfo()
				acct.ID, acct.Name, acct.MaxBuckets = acctID, "acct-"+acctID, 1000
				store.AddAccount(acct)
				id.Account, id.Owner = &acct, meta.AccountOwner(acct.ID)
				return id
			}
			// probes sends to target a creation for each thing that a message
			// may tell of the bucket.
			probes := func(id op.Identity, target string) []*httptest.ResponseRecorder {
				by := asIdentity(id)
				var out []*httptest.ResponseRecorder
				for _, hdr := range [][]string{
					nil,
					{"X-Amz-Bucket-Object-Lock-Enabled", "true"},
					{"X-Amz-Bucket-Object-Lock-Enabled", "false"},
					{"X-Amz-Storage-Class", "WARM"},
					{"X-Amz-Acl", "public-read"},
				} {
					out = append(out, serveReq(by, http.MethodPut, target, nil, hdr...))
				}
				for _, index := range []string{"<Type>Indexless</Type>", "<Type>Normal</Type><NumShards>11</NumShards>", "<Type>Normal</Type><NumShards>12</NumShards>"} {
					out = append(out, serveReq(by, http.MethodPut, target, strings.NewReader(config("<BucketIndex>"+index+"</BucketIndex>"))))
				}
				return out
			}
			DescribeTable("tells nothing of it",
				func(ctx SpecContext, who func() op.Identity, target string, code int, body string) {
					id := who()
					for _, lock := range []string{"false", "true"} {
						Expect(put("/plain", "", "X-Amz-Bucket-Object-Lock-Enabled", lock).Code).To(Equal(200))
						before, err := store.GetBucket(ctx, "", "plain")
						Expect(err).NotTo(HaveOccurred())
						for i, rec := range probes(id, target) {
							Expect(rec.Code).To(Equal(code), "lock %s, probe %d: %s", lock, i, rec.Body.String())
							Expect(rec.Body.String()).To(ContainSubstring(body), "lock %s, probe %d", lock, i)
							Expect(rec.Body.String()).NotTo(ContainSubstring("Cannot modify"))
						}
						after, err := store.GetBucket(ctx, "", "plain")
						Expect(err).NotTo(HaveOccurred())
						Expect(after).To(Equal(before))
						Expect(store.DeleteBucket(ctx, after)).To(Succeed())
					}
				},
				Entry("to another user", func() op.Identity { return identity(alice) }, "/plain", 409, unavailable),
				Entry("to a user of an account", func() op.Identity { return account(identity(alice), "RGW00000000000000001") }, "/plain", 409, unavailable),
				Entry("to an admin", func() op.Identity {
					id := identity(alice)
					id.Admin = true
					return id
				}, "/plain", 409, unavailable),
				Entry("to a system user", func() op.Identity {
					id := identity(alice)
					id.Admin, id.System = true, true
					return id
				}, "/plain", 409, unavailable),
				Entry("to a user with no bucket left to create", func() op.Identity {
					carol := store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "carol"}, DisplayName: "Carol", OpMask: op.OpTypeAll, MaxBuckets: 1})
					if rec := serveReq(as(carol), http.MethodPut, "/carols", nil); rec.Code != 200 {
						Fail(rec.Body.String())
					}
					return identity(carol)
				}, "/plain", 400, "<Code>TooManyBuckets</Code>"),
				Entry("to a user of another tenant", func() op.Identity {
					return identity(store.AddUser(meta.UserInfo{UserID: meta.UserID{Tenant: "t2", ID: "bob"}, DisplayName: "Bob", OpMask: op.OpTypeAll, MaxBuckets: 1000}))
				}, "/:plain", 403, "<Code>AccessDenied</Code>"),
				Entry("to an anonymous one", op.Anonymous, "/plain", 403, "<Code>AccessDenied</Code>"),
			)
			It("still tells those who share the owner what differs", func() {
				first := account(identity(bob), "RGW00000000000000001")
				Expect(serveReq(asIdentity(first), http.MethodPut, "/plain", nil).Code).To(Equal(200))
				second := identity(alice)
				second.Account, second.Owner = first.Account, first.Owner
				Expect(serveReq(asIdentity(second), http.MethodPut, "/plain", nil).Code).To(Equal(200))
				rec := serveReq(asIdentity(second), http.MethodPut, "/plain", nil, "X-Amz-Bucket-Object-Lock-Enabled", "true")
				Expect(rec.Code).To(Equal(409))
				Expect(rec.Body.String()).To(ContainSubstring("object lock</Message>"))
				Expect(put("/bobs", "").Code).To(Equal(200))
				sub := identity(bob)
				sub.SubUser = "swift"
				Expect(serveReq(asIdentity(sub), http.MethodPut, "/bobs", nil).Code).To(Equal(200))
			})
		})
		// What a create stores is not always what its request says. A bucket that
		// the request itself has made must compare the same whatever it says.
		DescribeTable("does not refuse a creation over the bucket it made itself, nor the same request again",
			func(ctx SpecContext, body string, hdr ...string) {
				again := store.Site.On(cephtap.Writes, store.Site.At(store.EntryPoint(meta.BucketID{Name: "plain"}))).SendTwice()
				rec := put("/plain", body, hdr...)
				Expect(again.Hits()).To(Equal(1))
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				before, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				rec = put("/plain", body, hdr...)
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				after, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(after).To(Equal(before))
			},
			Entry("nothing named", ""),
			Entry("object lock", "", "X-Amz-Bucket-Object-Lock-Enabled", "TRUE"),
			Entry("the zone group by its api name", config("<LocationConstraint>ceph-objectstore</LocationConstraint>")),
			Entry("the placement by its name", config("<LocationConstraint>ceph-objectstore:default-placement</LocationConstraint>")),
			Entry("the placement by its name, without the zone group", config("<LocationConstraint>:default-placement</LocationConstraint>")),
			Entry("the class STANDARD", "", "X-Amz-Storage-Class", "STANDARD"),
			Entry("another storage class", "", "X-Amz-Storage-Class", "WARM"),
			Entry("the private ACL", "", "X-Amz-Acl", "private"),
			Entry("public-read-write", "", "X-Amz-Acl", "public-read-write"),
			Entry("authenticated-read", "", "X-Amz-Acl", "authenticated-read"),
			Entry("bucket-owner-read", "", "X-Amz-Acl", "bucket-owner-read"),
			Entry("bucket-owner-full-control", "", "X-Amz-Acl", "bucket-owner-full-control"),
			Entry("grants out of order, one twice", "",
				"X-Amz-Grant-Read", `id="bob", id="alice", uri="http://acs.amazonaws.com/groups/global/AllUsers", id="alice"`,
				"X-Amz-Grant-Full-Control", `id="alice"`),
			Entry("BucketOwnerPreferred", "", "X-Amz-Object-Ownership", "BucketOwnerPreferred", "X-Amz-Acl", "bucket-owner-full-control"),
			Entry("BucketOwnerEnforced", "", "X-Amz-Object-Ownership", "BucketOwnerEnforced"),
			Entry("BucketOwnerEnforced beside bucket-owner-full-control", "", "X-Amz-Object-Ownership", "BucketOwnerEnforced", "X-Amz-Acl", "bucket-owner-full-control"),
			Entry("BucketOwnerEnforced beside bucket-owner-read and object lock", "",
				"X-Amz-Object-Ownership", "BucketOwnerEnforced", "X-Amz-Acl", "bucket-owner-read", "X-Amz-Bucket-Object-Lock-Enabled", "true"),
		)
		It("compares a placement that the requester's own default fills in", func(ctx SpecContext) {
			bob.Info.DefaultPlacement = meta.PlacementRule{Name: "default-placement", StorageClass: "WARM"}
			store.Site.On(cephtap.Writes, store.Site.At(store.EntryPoint(meta.BucketID{Name: "plain"}))).SendTwice()
			Expect(put("/plain", "").Code).To(Equal(200))
			b, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(b.Info.PlacementRule.StorageClass).To(Equal("WARM"))
			Expect(put("/plain", "").Code).To(Equal(200))
		})
		It("reads a chunked body whole, as read_all_input allows chunked input whatever its caller asks", func() {
			chunked := func(body string) *httptest.ResponseRecorder {
				return serveReq(h, http.MethodPut, "/plain", io.MultiReader(strings.NewReader(body)))
			}
			rec := chunked("nope")
			Expect(rec.Code).To(Equal(400), "rgw_op.h:215-227 at v19.2.6, :229-241 at v20.2.4")
			Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidArgument</Code>"))
			rec = chunked(config("<LocationConstraint>zz</LocationConstraint>"))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidLocationConstraint</Code>"))
			Expect(chunked(config("<LocationConstraint>ceph-objectstore</LocationConstraint>")).Code).To(Equal(200))
		})
		It("bounds a chunked body by read_all_chunked_input's buffers, not the limit itself", func() {
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_max_put_param_size": "16"})
			body := config("<LocationConstraint>ceph-objectstore</LocationConstraint>")
			chunked := func(n int) *httptest.ResponseRecorder {
				return serveReq(h, http.MethodPut, "/plain", io.MultiReader(strings.NewReader(body+strings.Repeat(" ", n-len(body)))))
			}
			Expect(chunked(4095).Code).To(Equal(200), "the first 4096-byte buffer never fills, rgw_rest.cc:1526-1532 at v20.2.4")
			rec := chunked(4096)
			Expect(rec.Code).To(Equal(416), "a full buffer past the limit is -ERANGE")
			Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidRange</Code>"))
		})
		It("creates the bucket for a request with neither a length nor a chunked body", func() {
			Expect(put("/plain", "").Code).To(Equal(200), "get_params passes over -ERR_LENGTH_REQUIRED, rgw_rest_s3.cc:2491-2494 at v19.2.6")
		})
		It("refuses a body past rgw_max_put_param_size as InvalidRange", func() {
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_max_put_param_size": "16"})
			rec := put("/plain", config("<LocationConstraint>ceph-objectstore</LocationConstraint>"))
			Expect(rec.Code).To(Equal(416), "-ERANGE, rgw_rest.cc:1551-1552")
			Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidRange</Code>"))
		})
		It("returns the verifying reader's failure before it parses the body", func(ctx SpecContext) {
			auth := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
				body := config("<LocationConstraint>zz</LocationConstraint>")
				return &op.AuthResult{
					Identity:      op.Identity{User: &bob.Info, Owner: meta.UserOwner(bob.Info.UserID), OpMask: bob.Info.OpMask},
					Body:          &failingBody{r: strings.NewReader(body), err: op.ErrContentSHA256Mismatch},
					ContentLength: int64(len(body)),
				}, nil
			})
			rec := serveReq(s3.NewHandler(env, auth, testConfig(s3.Config{})), http.MethodPut, "/plain",
				strings.NewReader(config("<LocationConstraint>zz</LocationConstraint>")))
			Expect(rec.Code).To(Equal(400))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>XAmzContentSHA256Mismatch</Code>"))
			_, err := store.GetBucket(ctx, "", "plain")
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
		})
		DescribeTable("checks x-amz-bucket-object-lock-enabled",
			func(ctx SpecContext, v string, code int, errCode string, flags uint32) {
				rec := put("/plain", "", "x-amz-bucket-object-lock-enabled", v)
				Expect(rec.Code).To(Equal(code), rec.Body.String())
				if errCode != "" {
					Expect(rec.Body.String()).To(ContainSubstring("<Code>" + errCode + "</Code>"))
					_, err := store.GetBucket(ctx, "", "plain")
					Expect(err).To(MatchError(op.ErrNoSuchBucket))
					return
				}
				Expect(rec.Body.String()).To(BeEmpty())
				b, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(b.Info.Flags).To(Equal(flags))
			},
			Entry("maybe is InvalidArgument", "maybe", 400, "InvalidArgument", uint32(0)),
			Entry("true creates the bucket versioned with object lock enabled", "true", 200, "", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled)),
			Entry("false creates the bucket with neither", "false", 200, "", uint32(0)),
		)
		// U+017F, the long s, folds to s in Unicode and not in the C locale.
		DescribeTable("folds only the ASCII letters of x-amz-bucket-object-lock-enabled",
			func(ctx SpecContext, v string, code int) {
				rec := put("/plain", "", "x-amz-bucket-object-lock-enabled", v)
				Expect(rec.Code).To(Equal(code), rec.Body.String())
				_, err := store.GetBucket(ctx, "", "plain")
				if code == 200 {
					Expect(err).NotTo(HaveOccurred())
					return
				}
				Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidArgument</Code>"))
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
			},
			Entry("a long s on Squid", cephtest.On(denc.Squid), "fal\u017fe", 400),
			Entry("a long s on Tentacle", cephtest.On(denc.Tentacle), "fal\u017fe", 400),
			Entry("a long s among capitals on Squid", cephtest.On(denc.Squid), "FAL\u017fE", 400),
			Entry("a long s among capitals on Tentacle", cephtest.On(denc.Tentacle), "FAL\u017fE", 400),
			Entry("ASCII capitals on Squid", cephtest.On(denc.Squid), "FALSE", 200),
			Entry("ASCII capitals on Tentacle", cephtest.On(denc.Tentacle), "FALSE", 200),
		)
		It("creates a bucket with object lock that GetObjectLockConfiguration reads as enabled with no rule, and takes a rule", func(ctx SpecContext) {
			Expect(put("/plain", "", "x-amz-bucket-object-lock-enabled", "true").Code).To(Equal(200))
			rec := serveReq(h, http.MethodGet, "/plain?object-lock", nil)
			Expect(rec.Code).To(Equal(200), rec.Body.String())
			Expect(rec.Body.String()).To(Equal(`<?xml version="1.0" encoding="UTF-8"?><ObjectLockConfiguration>` +
				`<ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`))
			doc := `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention>` +
				`<Mode>GOVERNANCE</Mode><Days>1</Days></DefaultRetention></Rule></ObjectLockConfiguration>`
			Expect(put("/plain?object-lock", doc).Code).To(Equal(200))
			rec = serveReq(h, http.MethodGet, "/plain?object-lock", nil)
			Expect(rec.Body.String()).To(HaveSuffix(`<Rule><DefaultRetention><Mode>GOVERNANCE</Mode><Days>1</Days></DefaultRetention></Rule></ObjectLockConfiguration>`))
		})
		// Amazon S3's CreateBucket reference, retrieved 2026-10-21: "if you
		// specify an access control list (ACL) and set it to public-read,
		// public-read-write, authenticated-read, or if you explicitly specify
		// any other custom ACLs, both s3:CreateBucket and s3:PutBucketAcl
		// permissions are required".
		DescribeTable("authorizes as s3:PutBucketAcl a CreateBucket naming an ACL other than private",
			func(ctx SpecContext, needsACL bool, hdr ...string) {
				env.Authz = authz.New(authz.DefaultConfig(cephlink.Release()))
				policies := denc.NewEncoder()
				denc.EncodeMap(policies, map[string]string{"p": `{"Version":"2012-10-17","Statement":[` +
					`{"Effect":"Deny","Action":"s3:PutBucketAcl","Resource":"arn:aws:s3:::plain"}]}`},
					(*denc.Encoder).String, (*denc.Encoder).String)
				auth := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
					return &op.AuthResult{Identity: op.Identity{
						User: &bob.Info, Owner: meta.UserOwner(bob.Info.UserID), OpMask: bob.Info.OpMask,
						Attrs: map[string][]byte{"user.rgw.user-policy": policies.Bytes()},
					}}, nil
				})
				rec := serveReq(s3.NewHandler(env, auth, testConfig(s3.Config{})), http.MethodPut, "/plain", nil, hdr...)
				_, err := store.GetBucket(ctx, "", "plain")
				if needsACL {
					Expect(rec.Code).To(Equal(http.StatusForbidden), rec.Body.String())
					Expect(rec.Body.String()).To(ContainSubstring("<Code>AccessDenied</Code>"))
					Expect(err).To(MatchError(op.ErrNoSuchBucket), "nothing created")
					return
				}
				Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
				Expect(err).NotTo(HaveOccurred())
			},
			Entry("public-read", true, "x-amz-acl", "public-read"),
			Entry("public-read-write", true, "x-amz-acl", "public-read-write"),
			Entry("authenticated-read", true, "x-amz-acl", "authenticated-read"),
			Entry("another canned ACL, bucket-owner-full-control", true, "x-amz-acl", "bucket-owner-full-control"),
			Entry("a grant header", true, "x-amz-grant-read", `id="alice"`),
			Entry("a grant header naming the requester alone", true, "x-amz-grant-full-control", `id="bob"`),
			Entry("private, which needs s3:CreateBucket alone", false, "x-amz-acl", "private"),
			Entry("no ACL", false),
		)
		It("creates a bucket with object lock whose versioning PutBucketVersioning refuses to suspend with 409", func(ctx SpecContext) {
			const suspend = `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Suspended</Status></VersioningConfiguration>`
			Expect(put("/plain", "", "x-amz-bucket-object-lock-enabled", "true").Code).To(Equal(200))
			before, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			rec := put("/plain?versioning", suspend)
			Expect(rec.Code).To(Equal(http.StatusConflict), rec.Body.String())
			Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidBucketState</Code>"))
			Expect(rec.Body.String()).To(ContainSubstring("<Message>bucket versioning cannot be disabled on buckets with object lock enabled</Message>"))
			after, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(after.Info.Flags).To(Equal(uint32(meta.BucketVersioned|meta.BucketObjLockEnabled)), "rgw_op.cc:2788-2793 at v19.2.7, :3020-3025 at v20.2.4")
			Expect(after.Version).To(Equal(before.Version), "nothing written")
		})
		It("applies a canned ACL", func(ctx SpecContext) {
			Expect(put("/plain", "", "x-amz-acl", "public-read").Code).To(Equal(200))
			want, err := acl.Canned(acl.Owner{ID: meta.ParseOwner("bob"), DisplayName: "Bob"}, acl.Owner{}, "public-read")
			Expect(err).NotTo(HaveOccurred())
			e := denc.NewEncoder()
			want.Encode(e, cephlink.Release())
			Expect(bucketACL(ctx)).To(Equal(acl.DecodePolicy(denc.NewDecoder(e.Bytes()))), "the owner's FULL_CONTROL and AllUsers READ")
		})
		DescribeTable("leaves a bucket created with bucket-owner-full-control to its creator",
			func(ctx SpecContext, hdr ...string) {
				Expect(put("/plain", "", append([]string{"x-amz-acl", "bucket-owner-full-control"}, hdr...)...).Code).To(Equal(200))
				got := bucketACL(ctx)
				Expect(got.Owner).To(Equal(acl.Owner{ID: meta.ParseOwner("bob"), DisplayName: "Bob"}))
				Expect(got.ACL.Grants).To(ContainElement(HaveField("Grant", And(HaveField("ID", meta.ParseOwner("bob")), HaveField("Permission", acl.PermFullControl)))))
			},
			Entry("naming no ownership"),
			Entry("naming BucketOwnerPreferred", "x-amz-object-ownership", "BucketOwnerPreferred"),
			Entry("naming ObjectWriter", "x-amz-object-ownership", "ObjectWriter"),
		)
		It("refuses an unknown canned ACL", func() {
			rec := put("/plain", "", "x-amz-acl", "everyone")
			Expect(rec.Code).To(Equal(400))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidArgument</Code>"))
		})
		It("builds the ACL from grant headers alone, without the owner's grant", func(ctx SpecContext) {
			Expect(put("/plain", "", "x-amz-grant-read", `id="alice"`).Code).To(Equal(200))
			got := bucketACL(ctx)
			Expect(got.Owner).To(Equal(acl.Owner{ID: meta.ParseOwner("bob"), DisplayName: "Bob"}))
			Expect(got.ACL.Grants).To(HaveLen(1), "create_policy_from_headers, rgw_acl_s3.cc:691-709")
			Expect(got.ACL.Grants[0].Grant.ID.String()).To(Equal("alice"))
			Expect(got.ACL.Grants[0].Grant.Name).To(Equal("Alice"))
			Expect(got.ACL.Grants[0].Grant.Permission).To(Equal(acl.PermRead))
		})
		DescribeTable("reads the last of a repeated header, as RGWEnv::set keeps the last",
			func(ctx SpecContext, name string, values []string, check func(context.Context)) {
				req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/plain", nil)
				for _, v := range values {
					req.Header.Add(name, v)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				check(ctx)
			},
			Entry("x-amz-acl: the private ACL after a public one", "x-amz-acl", []string{"public-read", "private"}, func(ctx context.Context) {
				Expect(bucketACL(ctx)).To(Equal(acl.DefaultPolicy(meta.UserOwner(bob.Info.UserID), "Bob")))
			}),
			Entry("x-amz-grant-read: the grant to alice after one to bob", "x-amz-grant-read", []string{`id="bob"`, `id="alice"`}, func(ctx context.Context) {
				grants := bucketACL(ctx).ACL.Grants
				Expect(grants).To(HaveLen(1))
				Expect(grants[0].Grant.ID.String()).To(Equal("alice"))
			}),
			Entry("x-amz-storage-class: STANDARD after an unknown class", "x-amz-storage-class", []string{"COLD", "STANDARD"}, func(ctx context.Context) {
				b, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(b.Info.PlacementRule.CanonicalStorageClass()).To(Equal("STANDARD"))
			}),
			Entry("x-amz-bucket-object-lock-enabled: false after true", "x-amz-bucket-object-lock-enabled", []string{"true", "false"}, func(ctx context.Context) {
				b, err := store.GetBucket(ctx, "", "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(b.Info.Flags).To(BeZero(), "no object lock")
			}),
		)
		It("refuses a canned ACL together with a grant header", func() {
			rec := put("/plain", "", "x-amz-acl", "private", "x-amz-grant-read", `id="alice"`)
			Expect(rec.Code).To(Equal(400))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidRequest</Code>"), "rgw_rest_s3.cc:2412-2414")
		})
		It("answers a grant to an unknown user with radosgw's ENOENT", func() {
			rec := put("/plain", "", "x-amz-grant-read", `id="nobody"`)
			Expect(rec.Code).To(Equal(404))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>NoSuchKey</Code>"))
		})
		DescribeTable("resolves a grantee to a user or an account, as read_aclowner_by_email and read_owner_display_name do",
			func(ctx SpecContext, value, id, name string) {
				store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "carol"}, DisplayName: "Carol", Email: "carol@example.com"})
				store.AddAccount(meta.AccountInfo{ID: "RGW00000000000000009", Name: "acme", Email: "acme@example.com"})
				Expect(put("/plain", "", "x-amz-grant-read", value).Code).To(Equal(200))
				grants := bucketACL(ctx).ACL.Grants
				Expect(grants).To(HaveLen(1))
				Expect(grants[0].Grant.ID.String()).To(Equal(id))
				Expect(grants[0].Grant.Name).To(Equal(name))
			},
			Entry("a user's email", `emailAddress="carol@example.com"`, "carol", "Carol"),
			Entry("an account's email", `emailAddress="acme@example.com"`, "RGW00000000000000009", "acme"),
			Entry("an account's id", `id="RGW00000000000000009"`, "RGW00000000000000009", "acme"),
		)
		It("answers an email nothing holds with radosgw's ENOENT", func() {
			rec := put("/plain", "", "x-amz-grant-read", `emailAddress="nobody@example.com"`)
			Expect(rec.Code).To(Equal(404))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>NoSuchKey</Code>"))
		})
		It("fails closed on a lookup that fails other than by a miss", func() {
			pool, ns, oid := store.Account("RGW00000000000000009")
			store.Site.FailNextRead(pool, ns, oid, syscall.EIO)
			rec := put("/plain", "", "x-amz-grant-read", `id="RGW00000000000000009"`)
			Expect(rec.Code).To(Equal(500))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>UnknownError</Code>"))
		})

		Describe("on Tentacle", cephtest.On(denc.Tentacle), func() {
			DescribeTable("checks a BucketIndex as radosgw does",
				func(index string, code int, message string) {
					rec := put("/plain", config(index))
					Expect(rec.Code).To(Equal(code), rec.Body.String())
					if message != "" {
						Expect(rec.Body.String()).To(ContainSubstring("<Message>" + message + "</Message>"))
					}
				},
				Entry("without a Type", "<BucketIndex/>", 400, "Missing required element Type in BucketIndex"),
				Entry("an unknown Type", "<BucketIndex><Type>Fifo</Type></BucketIndex>", 400, "Unknown Type in BucketIndex"),
				Entry("NumShards of an indexless index", "<BucketIndex><Type>indexless</Type><NumShards>3</NumShards></BucketIndex>", 400, "NumShards requires Type to be Normal"),
				Entry("NumShards not a number", "<BucketIndex><Type>Normal</Type><NumShards>x</NumShards></BucketIndex>", 400, "Failed to parse integer NumShards in BucketIndex"),
				Entry("NumShards of zero", "<BucketIndex><Type>Normal</Type><NumShards>0</NumShards></BucketIndex>", 400, "NumShards must be greater than 0"),
				Entry("NumShards past rgw_max_dynamic_shards", "<BucketIndex><Type>Normal</Type><NumShards>2000</NumShards></BucketIndex>", 400, "NumShards cannot exceed 1999"),
				Entry("a Type of Indexless with long s's", "<BucketIndex><Type>Indexle\u017f\u017f</Type></BucketIndex>", 400, "Unknown Type in BucketIndex"),
				Entry("a Type of INDEXLESS ending in a long s", "<BucketIndex><Type>INDEXLES\u017f</Type></BucketIndex>", 400, "Unknown Type in BucketIndex"),
				Entry("a Type of Indexless with long s's, before its NumShards", "<BucketIndex><Type>Indexle\u017f\u017f</Type><NumShards>3</NumShards></BucketIndex>", 400, "Unknown Type in BucketIndex"),
				Entry("a Type of INDEXLESS ending in a long s, before its NumShards", "<BucketIndex><Type>INDEXLES\u017f</Type><NumShards>x</NumShards></BucketIndex>", 400, "Unknown Type in BucketIndex"),
				Entry("normal", "<BucketIndex><Type>normal</Type></BucketIndex>", 501, ""),
				Entry("NORMAL with NumShards", "<BucketIndex><Type>NORMAL</Type><NumShards>7</NumShards></BucketIndex>", 501, ""),
				Entry("INDEXLESS", "<BucketIndex><Type>INDEXLESS</Type></BucketIndex>", 501, ""),
				Entry("iNDEXlESS with NumShards", "<BucketIndex><Type>iNDEXlESS</Type><NumShards>7</NumShards></BucketIndex>", 400, "NumShards requires Type to be Normal"),
				Entry("a valid one, which rgw-go does not serve yet", "<BucketIndex><Type>Normal</Type><NumShards>7</NumShards></BucketIndex>", 501, ""),
			)
			It("compares a BucketIndex with the bucket's own", func() {
				Expect(put("/plain", "").Code).To(Equal(200))
				Expect(put("/plain", config("<BucketIndex><Type>normal</Type></BucketIndex>")).Code).To(Equal(200))
				Expect(put("/plain", config("<BucketIndex><Type>Normal</Type><NumShards>11</NumShards></BucketIndex>")).Code).To(Equal(200))
				for _, index := range []string{"<Type>Normal</Type><NumShards>12</NumShards>", "<Type>Indexless</Type>"} {
					rec := put("/plain", config("<BucketIndex>"+index+"</BucketIndex>"))
					Expect(rec.Code).To(Equal(409), index)
					Expect(rec.Body.String()).To(ContainSubstring("<Code>BucketAlreadyExists</Code><Message>Cannot modify existing bucket&apos;s index type or shard count</Message>"), index)
				}
			})
			It("refuses a Type of Indexless with a long s for a bucket the requester owns", func() {
				Expect(put("/plain", config("")).Code).To(Equal(200))
				rec := put("/plain", config("<BucketIndex><Type>Indexles\u017f</Type></BucketIndex>"))
				Expect(rec.Code).To(Equal(400), rec.Body.String())
				Expect(rec.Body.String()).To(ContainSubstring("<Message>Unknown Type in BucketIndex</Message>"))
			})
			It("checks the object-lock header before it refuses a valid one", func() {
				rec := put("/plain", config("<BucketIndex><Type>Normal</Type></BucketIndex>"), "x-amz-bucket-object-lock-enabled", "maybe")
				Expect(rec.Code).To(Equal(400))
				Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidArgument</Code>"))
			})
		})
	})

	Describe("DELETE bucket", func() {
		It("answers 204 and removes the bucket", func() {
			Expect(put("/plain", "").Code).To(Equal(200))
			rec := serveReq(h, http.MethodDelete, "/plain", nil)
			Expect(rec.Code).To(Equal(204))
			Expect(rec.Body.String()).To(BeEmpty())
			Expect(serveReq(h, http.MethodHead, "/plain", nil).Code).To(Equal(404))
		})
		It("answers 404 for a missing bucket", func() {
			rec := serveReq(h, http.MethodDelete, "/plain", nil)
			Expect(rec.Code).To(Equal(404))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>NoSuchBucket</Code>"))
		})
	})

	Describe("HEAD bucket", func() {
		BeforeEach(func(ctx SpecContext) {
			Expect(put("/plain", "").Code).To(Equal(200))
			rec, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: 50}
			Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
		})
		// open lets every identity read every bucket, so a non-owner's HEAD succeeds.
		open := func(who *op.UserRecord) *s3.Handler {
			env.Authz = &opfakes.FakeAuthorizer{}
			return as(who)
		}
		It("sends the counts and, to the owner, every quota on Squid", cephtest.On(denc.Squid), func() {
			rec := serveReq(h, http.MethodHead, "/plain", nil)
			Expect(rec.Code).To(Equal(200))
			hd := rec.Header()
			Expect(exactHeader(hd, "X-RGW-Object-Count")).To(Equal("0"))
			Expect(exactHeader(hd, "X-RGW-Bytes-Used")).To(Equal("0"))
			Expect(exactHeader(hd, "X-RGW-Quota-User-Size")).To(Equal("4096"))
			Expect(exactHeader(hd, "X-RGW-Quota-User-Objects")).To(Equal("7"))
			Expect(exactHeader(hd, "X-RGW-Quota-Max-Buckets")).To(Equal("1000"))
			Expect(exactHeader(hd, "X-RGW-Quota-Bucket-Size")).To(Equal("-1"))
			Expect(exactHeader(hd, "X-RGW-Quota-Bucket-Objects")).To(Equal("50"), "rgw_rest_s3.cc:2377-2393")
			Expect(hd.Get("Content-Length")).To(Equal("0"))
		})
		It("sends no quota to another identity", cephtest.On(denc.Squid), func() {
			rec := serveReq(open(alice), http.MethodHead, "/plain", nil)
			Expect(rec.Code).To(Equal(200))
			Expect(exactHeader(rec.Header(), "X-RGW-Object-Count")).To(Equal("0"))
			for _, k := range []string{"X-RGW-Quota-User-Size", "X-RGW-Quota-Max-Buckets", "X-RGW-Quota-Bucket-Size"} {
				Expect(rec.Header()).NotTo(haveHeaderAnyCase(k))
			}
		})
		Describe("on Tentacle", cephtest.On(denc.Tentacle), func() {
			It("sends the counts only with read-stats, and only the enabled quotas", func(ctx SpecContext) {
				rec := serveReq(h, http.MethodHead, "/plain", nil)
				Expect(rec.Code).To(Equal(200))
				hd := rec.Header()
				Expect(hd).NotTo(haveHeaderAnyCase("X-RGW-Object-Count"), "v20.2.4 rgw_rest_s3.cc:2497-2499")
				Expect(exactHeader(hd, "X-RGW-Quota-Max-Buckets")).To(Equal("1000"))
				Expect(exactHeader(hd, "X-RGW-Quota-User-Size")).To(Equal("4096"), "bob's user quota is enabled")
				Expect(hd).NotTo(haveHeaderAnyCase("X-RGW-Quota-Bucket-Size"), "the bucket quota is not")
				rec = serveReq(h, http.MethodHead, "/plain?read-stats", nil)
				Expect(exactHeader(rec.Header(), "X-RGW-Object-Count")).To(Equal("0"))
				Expect(exactHeader(rec.Header(), "X-RGW-Bytes-Used")).To(Equal("0"))
			})
		})
	})

	Describe("GET bucket location", func() {
		BeforeEach(func() { Expect(put("/plain", "").Code).To(Equal(200)) })
		It("names the zonegroup's api name with no Content-Type on Squid", cephtest.On(denc.Squid), func() {
			rec := serveReq(h, http.MethodGet, "/plain?location", nil)
			Expect(rec.Code).To(Equal(200))
			Expect(rec.Body.String()).To(Equal(locationHead + `ceph-objectstore</LocationConstraint>`))
			Expect(rec.Header().Get("Content-Type")).To(BeEmpty(), "end_header runs before dump_start, rgw_rest_s3.cc:2132-2133")
			Expect(rec.Header().Get("Content-Length")).To(Equal(strconv.Itoa(rec.Body.Len())))
			Expect(rec.Header()).NotTo(HaveKey("Accept-Ranges"))
			Expect(rec.Header()).NotTo(haveHeaderAnyCase("x-rgw-bucket-placement-target"))
		})
		It("escapes the api name as XMLFormatter does", func(ctx SpecContext) {
			setup(ctx, `a&'b`)
			Expect(put("/plain", "").Code).To(Equal(200))
			Expect(serveReq(h, http.MethodGet, "/plain?location", nil).Body.String()).To(Equal(locationHead + `a&amp;&apos;b</LocationConstraint>`))
		})
		It("sends the type and the placement target on Tentacle", cephtest.On(denc.Tentacle), func() {
			rec := serveReq(h, http.MethodGet, "/plain?location", nil)
			Expect(rec.Code).To(Equal(200))
			Expect(rec.Body.String()).To(Equal(locationHead + `ceph-objectstore</LocationConstraint>`))
			Expect(rec.Header().Get("Content-Type")).To(Equal("application/xml"), "v20.2.4 rgw_rest_s3.cc:2235")
			Expect(exactHeader(rec.Header(), "x-rgw-bucket-placement-target")).To(Equal("default-placement"), "v20.2.4 rgw_rest_s3.cc:2233-2234")
		})
	})
})
