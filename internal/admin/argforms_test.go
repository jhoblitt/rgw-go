//go:build integration

package admin_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// formsStore is a store with something in it for every admin route to read,
// change or remove: the users alice, bob and target, target's keys, subuser,
// bucket and object, an account, and a usage record of each user. The caller
// root holds every cap.
func formsStore(ctx context.Context) *siteFixture {
	GinkgoHelper()
	fx := newSiteFixture(ctx, admin.Config{})
	fx.env.UsageReader = fx.store
	user := func(id string) {
		GinkgoHelper()
		info := meta.NewUserInfo()
		info.UserID = meta.UserID{ID: id}
		if id == "root" {
			Expect(info.Caps.AddString("users=*;buckets=*;metadata=*;usage=*;zone=read;info=read;ratelimit=*;accounts=*")).To(Succeed())
			info.Caps["account"] = meta.CapRead | meta.CapWrite
		}
		fx.store.AddUser(info)
		fx.store.AddUsage(op.UsageRecord{
			User: id, Owner: id, Bucket: "b", Epoch: uint64(time.Date(2026, 9, 25, 1, 0, 0, 0, time.UTC).Unix()),
			Categories: map[string]op.UsageData{"put_obj": {Ops: 1, SuccessfulOps: 1}},
		})
	}
	request := func(method, path string) {
		GinkgoHelper()
		res := fx.request(method, path, "root")
		Expect(res.StatusCode).To(Equal(http.StatusOK), "%s: %s", path, body(res))
	}
	user("root")
	atOnce(
		func() { user("alice") },
		func() { user("bob") },
		func() {
			user("target")
			request(http.MethodPost, "/admin/user?uid=target&display-name=T&email=t%40example.com&access-key=AKT&secret-key=S")
			request(http.MethodPut, "/admin/user?subuser&uid=target&subuser=target:sub&access=full&key-type=swift&secret-key=S")
		},
		func() { request(http.MethodPost, "/admin/account?id="+formsAccount+"&name=acct") },
		func() {
			owner, policy := meta.UserOwner(meta.UserID{ID: "target"}), denc.NewEncoder()
			acl.DefaultPolicy(owner, "T").Encode(policy, cephlink.Release())
			rec, err := fx.store.CreateBucket(ctx, op.CreateBucketParams{
				Name: "b", Owner: owner, Zonegroup: fx.store.ZoneGroup().ID, Placement: meta.PlacementRule{Name: "default-placement"},
				Attrs: map[string][]byte{meta.AttrACL: policy.Bytes()},
			})
			Expect(err).NotTo(HaveOccurred())
			_, err = fx.store.PutObject(ctx, rec, meta.ObjKey{Name: "o"}, strings.NewReader("x"), op.PutParams{Size: 1})
			Expect(err).NotTo(HaveOccurred())
		},
		func() {
			fx.store.AddRealm(meta.Realm{ID: "R", Name: "r1", CurrentPeriod: "P", Epoch: 1})
			fx.store.SetDefaultRealm("R")
			period := meta.NewPeriod()
			period.ID, period.Epoch, period.RealmID = "P", 1, "R"
			fx.store.AddPeriod(period)
		},
	)
	return fx
}

// formsState is every document of the metadata sections, whether the object
// is there, and every usage record.
func formsState(ctx context.Context, fx *siteFixture) map[string]string {
	GinkgoHelper()
	st := map[string]string{}
	for _, section := range []string{"user", "bucket", "bucket.instance"} {
		keys, _, _, err := fx.store.List(ctx, section, "", 1000)
		Expect(err).NotTo(HaveOccurred())
		for _, k := range keys {
			res := fx.get("/admin/metadata/"+section+"?key="+k, "root")
			b := body(res)
			Expect(res.StatusCode).To(Equal(http.StatusOK), b)
			st[section+" "+k] = b
		}
	}
	for _, id := range []string{formsAccount, newAccount} {
		if rec, err := fx.store.GetAccount(ctx, id); err == nil {
			st["account "+id] = fmt.Sprintf("%+v", rec.Info)
		}
	}
	if rec, err := fx.store.GetBucket(ctx, "", "b"); err == nil {
		obj, err := fx.store.StatObject(ctx, rec, meta.ObjKey{Name: "o"})
		Expect(err).NotTo(HaveOccurred())
		st["object"] = strconv.FormatBool(obj.Exists)
	}
	for _, u := range usageUsers(ctx, fx) {
		st["usage "+u] = "kept"
	}
	return st
}

// usageUsers are the users the usage log holds a record of.
func usageUsers(ctx context.Context, fx *siteFixture) []string {
	GinkgoHelper()
	recs, _, err := fx.store.ReadUsage(ctx, "", "", 0, math.MaxUint64, 1000, &op.UsageIter{})
	Expect(err).NotTo(HaveOccurred())
	users := map[string]bool{}
	for i := range recs {
		users[recs[i].User] = true
	}
	return slices.Sorted(maps.Keys(users))
}

var _ = Describe("a usage trim whose uid names no user", cephtest.CheckCluster, func() {
	DescribeTable("answers 400 and trims nothing, whatever range it gives",
		func(ctx SpecContext, uid string) {
			fx := formsStore(ctx)
			all := usageUsers(ctx, fx)
			for _, q := range []string{
				"", "&start=2026-09-01", "&end=2026-10-01", "&start=2026-09-01&end=2026-10-01",
				"&remove-all=true", "&remove-all=true&start=2026-09-01",
			} {
				res := fx.request(http.MethodDelete, "/admin/usage?"+uid+q, "root")
				Expect(body(res)).To(ContainSubstring(`"Code":"InvalidArgument"`), "%s%s", uid, q)
				Expect(res.StatusCode).To(Equal(http.StatusBadRequest), "%s%s", uid, q)
				Expect(usageUsers(ctx, fx)).To(Equal(all), "%s%s", uid, q)
			}
		},
		Entry("empty", "uid="),
		Entry("bare", "uid"),
		Entry("lost by the query's decoding", "uid=%zz"),
		Entry("lost by the second decoding", "uid=alice%25zz"),
		Entry("cut by the query's decoding", "uid=alice%"),
		Entry("cut by the second decoding", "uid=alice%25"),
		Entry("cut to nothing", "uid=%25"),
		Entry("its name lost", "uid%zz=alice"),
		Entry("$", "uid=$"),
		Entry("$$", "uid=$$"),
		Entry("$ encoded", "uid=%24"),
		Entry("$$ encoded twice", "uid=%2524%2524"),
		Entry("a last one that is empty", "uid=alice&uid="),
	)

	It("is not let through by a remove-all that does not say true, nor is a trim without a uid", func(ctx SpecContext) {
		fx := formsStore(ctx)
		all := usageUsers(ctx, fx)
		for _, q := range []string{
			"remove-all", "remove-all=", "remove-all=maybe", "remove-all=%zz", "remove-all&start=2026-09-01", "remove-all=&end=2026-10-01",
			"uid=&remove-all=", "uid=alice&remove-all=",
		} {
			res := fx.request(http.MethodDelete, "/admin/usage?"+q, "root")
			Expect(res.StatusCode).To(Equal(http.StatusBadRequest), "%s: %s", q, body(res))
			Expect(usageUsers(ctx, fx)).To(Equal(all), q)
		}
	})

	It("still trims the user a uid names, a bucket's owner in it, and every user for a remove-all", func(ctx SpecContext) {
		for q, left := range map[string][]string{
			"uid=alice&start=2026-09-01":             {"bob", "root", "target"},
			"uid=alice":                              {"bob", "root", "target"},
			"start=2026-09-01&remove-all=true":       nil,
			"end=2026-10-01&remove-all=1":            nil,
			"remove-all=true":                        nil,
			"start=2026-10-01&remove-all=true":       {"alice", "bob", "root", "target"},
			"bucket=b":                               {"alice", "bob", "root"},
			"bucket=b&start=2026-09-01":              {"alice", "bob", "root"},
			"uid=target&bucket=b":                    {"alice", "bob", "root"},
			"uid=$$target&bucket=b&start=2026-09-01": {"alice", "bob", "root"},
		} {
			fx := formsStore(ctx)
			res := fx.request(http.MethodDelete, "/admin/usage?"+q, "root")
			Expect(res.StatusCode).To(Equal(http.StatusOK), "%s: %s", q, body(res))
			Expect(usageUsers(ctx, fx)).To(HaveExactElements(left), q)
		}
	})
})

var _ = Describe("a trim of every user's usage", cephtest.CheckCluster, func() {
	It("needs a remove-all that says true, whatever range it gives, and says so", func(ctx SpecContext) {
		fx := formsStore(ctx)
		all := usageUsers(ctx, fx)
		for _, q := range []string{
			"", "start=2026-09-01", "end=2026-10-01", "start=2026-09-01&end=2026-10-01", "start=2026-09-01&remove-all=false",
			"UID=alice&start=2026-09-01", "uid%20=alice&start=2026-09-01", "user=alice&start=2026-09-01",
			"rgwx-uid=alice&start=2026-09-01", "=alice&start=2026-09-01",
		} {
			res := fx.request(http.MethodDelete, "/admin/usage?"+q, "root")
			Expect(body(res)).To(And(ContainSubstring(`"Code":"InvalidArgument"`), ContainSubstring("add remove-all=true")), q)
			Expect(res.StatusCode).To(Equal(http.StatusBadRequest), q)
			Expect(usageUsers(ctx, fx)).To(Equal(all), q)
			res = fx.request(http.MethodDelete, "/admin/usage?"+q, "nocaps")
			Expect(res.StatusCode).To(Equal(http.StatusForbidden), "%s: %s", q, body(res))
		}
	})

	It("is not what a form's body or a tenant asks for", func(ctx SpecContext) {
		fx := formsStore(ctx)
		all := usageUsers(ctx, fx)
		res := fx.requestBody(http.MethodDelete, "/admin/usage?start=2026-09-01", "root", strings.NewReader("uid=alice"),
			"Content-Type", "application/x-www-form-urlencoded")
		Expect(res.StatusCode).To(Equal(http.StatusBadRequest), body(res))
		for _, q := range []string{"tenant=acme", "tenant=acme&uid=bob", "tenant=acme&remove-all=true"} {
			for _, method := range []string{http.MethodGet, http.MethodDelete} {
				res := fx.request(method, "/admin/usage?"+q, "root")
				Expect(body(res)).To(ContainSubstring("the argument tenant is given without a bucket"), "%s %s", method, q)
				Expect(res.StatusCode).To(Equal(http.StatusBadRequest), "%s %s", method, q)
			}
		}
		Expect(usageUsers(ctx, fx)).To(Equal(all))
	})
})

var _ = Describe("an empty tenant beside a usage request's bucket", cephtest.CheckCluster, func() {
	It("is refused, and does not name the bucket that has none", func(ctx SpecContext) {
		fx := formsStore(ctx)
		all := usageUsers(ctx, fx)
		for _, q := range []string{
			"bucket=b&tenant=", "bucket=b&tenant", "bucket=b&tenant=&uid=target", "bucket=b&tenant=&start=2026-09-01",
		} {
			for _, method := range []string{http.MethodGet, http.MethodDelete} {
				res := fx.request(method, "/admin/usage?"+q, "root")
				Expect(body(res)).To(ContainSubstring("the argument tenant "), "%s %s", method, q)
				Expect(res.StatusCode).To(Equal(http.StatusBadRequest), "%s %s", method, q)
				res = fx.request(method, "/admin/usage?"+q, "nocaps")
				Expect(res.StatusCode).To(Equal(http.StatusForbidden), "%s %s: %s", method, q, body(res))
			}
		}
		Expect(usageUsers(ctx, fx)).To(Equal(all))
	})
})

var _ = Describe("a value that starts with a NUL", cephtest.CheckCluster, func() {
	It("is refused where an empty one is", func(ctx SpecContext) {
		fx := formsStore(ctx)
		before := formsState(ctx, fx)
		for _, r := range [][2]string{
			{http.MethodPost, "/admin/user?uid=target&max-buckets=%00"},
			{http.MethodPost, "/admin/user?uid=target&max-buckets=%0010"},
			{http.MethodPut, "/admin/user?uid=new&display-name=N&max-buckets=%00"},
			{http.MethodPut, "/admin/user?quota&uid=target&quota-type=user&max-size=%00"},
			{http.MethodPut, "/admin/bucket?quota&uid=target&bucket=b&max-objects=%00"},
			{http.MethodPost, "/admin/ratelimit?ratelimit-scope=user&uid=target&max-read-ops=%00"},
			{http.MethodDelete, "/admin/user?uid=target&purge-data=%00"},
			{http.MethodDelete, "/admin/usage?remove-all=%00"},
			{http.MethodDelete, "/admin/usage?uid=alice&start=%00"},
			{http.MethodGet, "/admin/usage?uid=alice&end=%002026-09-01"},
		} {
			res := fx.request(r[0], r[1], "root")
			Expect(body(res)).To(And(ContainSubstring("the argument "), ContainSubstring(" is empty")), "%s %s", r[0], r[1])
			Expect(res.StatusCode).To(Equal(http.StatusBadRequest), "%s %s", r[0], r[1])
		}
		Expect(formsState(ctx, fx)).To(Equal(before))
	})
})

var _ = Describe("a key or subuser request whose uid is not the user it finds", cephtest.CheckCluster, func() {
	It("answers 400 and changes no user", func(ctx SpecContext) {
		const (
			byKey     = "the argument uid is not the user the access key belongs to"
			bySubuser = "the argument uid is not the user the argument subuser names"
			noUser    = "the argument uid names no user"
			byName    = "the argument subuser does not name the user the access key belongs to"
		)

		fx := formsStore(ctx)
		before := formsState(ctx, fx)
		for _, r := range []struct{ method, query, message string }{
			{http.MethodDelete, "key&uid=nobody&access-key=AKT", byKey},
			{http.MethodDelete, "key&uid=acme$target&access-key=AKT", byKey},
			{http.MethodDelete, "key&uid=anonymous&access-key=AKT", byKey},
			{http.MethodPut, "key&uid=nobody&access-key=AKT&secret-key=zz", byKey},
			{http.MethodPut, "key&uid=nobody&access-key=AKT", byKey},
			{http.MethodPut, "subuser&uid=nobody&subuser=new&key-type=s3&access-key=AKT", byKey},
			{http.MethodDelete, "key&uid=acme$&access-key=AKT", noUser},
			{http.MethodDelete, "key&uid=alice&subuser=target:sub&key-type=swift", bySubuser},
			{http.MethodDelete, "key&uid=nobody&subuser=target:sub&key-type=swift", bySubuser},
			{http.MethodPut, "key&uid=alice&subuser=target:sub&key-type=swift&secret-key=zz", bySubuser},
			{http.MethodDelete, "subuser&uid=alice&subuser=target:sub", bySubuser},
			{http.MethodDelete, "subuser&uid=acme$alice&subuser=target:sub", bySubuser},
			{http.MethodDelete, "subuser&uid=acme$&subuser=target:sub", noUser},
			{http.MethodDelete, "subuser&uid=target&subuser=acme$target:sub", bySubuser},
			{http.MethodDelete, "subuser&uid=target&subuser=:sub", bySubuser},
			{http.MethodPut, "subuser&uid=alice&subuser=target:new&access=full", bySubuser},
			{http.MethodPost, "subuser&uid=alice&subuser=target:sub&access=read", bySubuser},
			{http.MethodPost, "subuser&uid=alice&subuser=target:sub&secret-key=zz", bySubuser},
			{http.MethodPut, "key&subuser=nobody:sub&access-key=AKT&key-type=s3", byName},
			{http.MethodDelete, "key&subuser=nobody:sub&access-key=AKT&key-type=s3", byName},
			{http.MethodPut, "subuser&subuser=nobody:new&access-key=AKT&key-type=s3&access=full", byName},
			{http.MethodPut, "key&uid=&subuser=nobody:sub&access-key=AKT&key-type=s3", byName},
			{http.MethodDelete, "key&subuser=acme$target:sub&access-key=AKT&key-type=s3", byName},
			{http.MethodDelete, "key&subuser=anonymous:sub&access-key=AKT&key-type=s3", byName},
			{http.MethodDelete, "key&subuser=:sub&access-key=AKT&key-type=s3", byName},
		} {
			path := "/admin/user?" + r.query
			res := fx.request(r.method, path, "root")
			Expect(body(res)).To(And(ContainSubstring(`"Code":"InvalidArgument"`), ContainSubstring(r.message)), "%s %s", r.method, path)
			Expect(res.StatusCode).To(Equal(http.StatusBadRequest), "%s %s", r.method, path)
			res = fx.request(r.method, path, "nocaps")
			Expect(res.StatusCode).To(Equal(http.StatusForbidden), "%s %s: %s", r.method, path, body(res))
		}
		Expect(formsState(ctx, fx)).To(Equal(before))
	})

	DescribeTable("keeps the forms the clients send",
		func(ctx SpecContext, method, query string) {
			fx := formsStore(ctx)
			before := formsState(ctx, fx)
			res := fx.request(method, "/admin/user?"+query, "root")
			Expect(res.StatusCode).To(Equal(http.StatusOK), body(res))
			Expect(formsState(ctx, fx)).NotTo(Equal(before))
		},
		func(method, query string) string { return method + " " + query },
		Entry(nil, http.MethodDelete, "key&uid=target&access-key=AKT"),
		Entry(nil, http.MethodDelete, "key&access-key=AKT"),
		Entry(nil, http.MethodPut, "key&uid=target&access-key=AKT&secret-key=zz"),
		Entry(nil, http.MethodPut, "key&access-key=AKT&secret-key=zz"),
		Entry(nil, http.MethodPut, "key&uid=target&subuser=sub&key-type=swift&secret-key=zz"),
		Entry(nil, http.MethodPut, "key&subuser=target:sub&key-type=swift&secret-key=zz"),
		Entry(nil, http.MethodDelete, "key&uid=target&subuser=target:sub&key-type=swift"),
		Entry(nil, http.MethodDelete, "key&subuser=target:sub&key-type=swift"),
		Entry(nil, http.MethodPut, "subuser&uid=target&subuser=new&access=full"),
		Entry(nil, http.MethodPut, "subuser&subuser=target:new&access=full"),
		Entry(nil, http.MethodPost, "subuser&uid=target&subuser=sub&access=read"),
		Entry(nil, http.MethodDelete, "subuser&uid=target&subuser=sub"),
		Entry(nil, http.MethodDelete, "subuser&uid=target&subuser=target:sub"),
		Entry(nil, http.MethodDelete, "subuser&subuser=target:sub"),
		Entry(nil, http.MethodPut, "key&subuser=sub&access-key=AKT&key-type=s3"),
		Entry(nil, http.MethodDelete, "key&subuser=sub&access-key=AKT&key-type=s3"),
		Entry(nil, http.MethodPut, "subuser&subuser=new&access-key=AKT&key-type=s3&access=full"),
		Entry(nil, http.MethodDelete, "key&subuser=target:sub&access-key=AKT&key-type=s3"),
	)
})

var _ = Describe("a usage request that names a user and a bucket", cephtest.CheckCluster, func() {
	It("answers 400 and touches nothing unless the user owns the bucket", func(ctx SpecContext) {
		fx := formsStore(ctx)
		all := usageUsers(ctx, fx)
		for _, uid := range []string{"alice", "nobody", "acme$target", "acme$", "$ns$", "$ns$target"} {
			for _, method := range []string{http.MethodGet, http.MethodDelete} {
				for _, q := range []string{"", "&start=2026-09-01", "&remove-all=true"} {
					path := "/admin/usage?bucket=b&uid=" + uid + q
					res := fx.request(method, path, "root")
					Expect(body(res)).To(And(ContainSubstring(`"Code":"InvalidArgument"`), ContainSubstring("does not own the bucket")), "%s %s", method, path)
					Expect(res.StatusCode).To(Equal(http.StatusBadRequest), "%s %s", method, path)
					res = fx.request(method, path, "nocaps")
					Expect(res.StatusCode).To(Equal(http.StatusForbidden), "%s %s: %s", method, path, body(res))
				}
			}
		}
		Expect(usageUsers(ctx, fx)).To(Equal(all))
		res := fx.get("/admin/usage?bucket=b&uid=target&show-summary=false", "root")
		Expect(body(res)).To(ContainSubstring(`"user":"target"`))
		Expect(res.StatusCode).To(Equal(http.StatusOK))
	})
})

var _ = Describe("a uid that names a tenant or a namespace and no user", cephtest.CheckCluster, func() {
	It("is refused where, without a bucket, radosgw reads every bucket or user", func(ctx SpecContext) {
		fx := formsStore(ctx)
		before := formsState(ctx, fx)
		for _, uid := range []string{"acme$", "$ns$", "acme$$", "acme$ns$", "acme%24", "acme%2524"} {
			for _, r := range [][2]string{
				{http.MethodGet, "/admin/bucket?uid=" + uid},
				{http.MethodGet, "/admin/bucket?stats=true&uid=" + uid},
				{http.MethodGet, "/admin/usage?uid=" + uid},
				{http.MethodDelete, "/admin/usage?uid=" + uid},
				{http.MethodDelete, "/admin/usage?start=2026-09-01&uid=" + uid},
				{http.MethodDelete, "/admin/usage?remove-all=true&uid=" + uid},
			} {
				res := fx.request(r[0], r[1], "root")
				Expect(body(res)).To(ContainSubstring("the argument uid names no user"), "%s %s", r[0], r[1])
				Expect(res.StatusCode).To(Equal(http.StatusBadRequest), "%s %s", r[0], r[1])
				res = fx.request(r[0], r[1], "nocaps")
				Expect(res.StatusCode).To(Equal(http.StatusForbidden), "%s %s: %s", r[0], r[1], body(res))
			}
		}
		Expect(formsState(ctx, fx)).To(Equal(before))
	})

	It("gives the tenant of the bucket a bucket info and a bucket quota name", func(ctx SpecContext) {
		fx := formsStore(ctx)
		owner := meta.UserOwner(meta.UserID{Tenant: "acme", ID: "bob"})
		_, err := fx.store.CreateBucket(ctx, op.CreateBucketParams{
			Tenant: "acme", Name: "data", Owner: owner, Zonegroup: fx.store.ZoneGroup().ID, Placement: meta.PlacementRule{Name: "default-placement"},
		})
		Expect(err).NotTo(HaveOccurred())
		res := fx.get("/admin/bucket?uid=acme$&bucket=data", "root")
		Expect(body(res)).To(ContainSubstring(`"bucket":"data","tenant":"acme"`))
		Expect(res.StatusCode).To(Equal(http.StatusOK))
		res = fx.request(http.MethodPut, "/admin/bucket?quota&uid=acme$&bucket=data&max-objects=7", "root")
		Expect(res.StatusCode).To(Equal(http.StatusOK), body(res))
		rec, err := fx.store.GetBucket(ctx, "acme", "data")
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.Info.Quota.MaxObjects).To(Equal(int64(7)))
	})

	It("leaves a uid that names a user, and no uid, their listings", func(ctx SpecContext) {
		fx := formsStore(ctx)
		for q, names := range map[string]string{"": `["b"]`, "uid=target": `["b"]`, "uid=alice": `[]`} {
			res := fx.get("/admin/bucket?"+q, "root")
			Expect(body(res)).To(Equal(names), q)
			Expect(res.StatusCode).To(Equal(http.StatusOK), q)
		}
	})
})

var _ = Describe("a usage show's categories", cephtest.CheckCluster, func() {
	It("are refused where they parse to none", func(ctx SpecContext) {
		fx := formsStore(ctx)
		for _, v := range []string{",", "+", "%2C", ";", "%3D", "%09", ",;+", "%252C"} {
			res := fx.get("/admin/usage?categories="+v, "root")
			Expect(body(res)).To(ContainSubstring("the argument categories names no category"), v)
			Expect(res.StatusCode).To(Equal(http.StatusBadRequest), v)
		}
		res := fx.get("/admin/usage?categories=,put_obj,", "root")
		Expect(body(res)).To(ContainSubstring(`"category":"put_obj"`))
		Expect(res.StatusCode).To(Equal(http.StatusOK))
	})
})

var _ = Describe("the forms of an admin argument", cephtest.CheckCluster, func() {
	It("are refused where the route reads the argument only beside another", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		fx := formsStore(ctx)
		before := formsState(ctx, fx)
		res := fx.request(http.MethodPost, "/admin/user?uid=target&display-name=N&default-storage-class=h%25zz", "root")
		Expect(res.StatusCode).To(Equal(http.StatusBadRequest), body(res))
		Expect(formsState(ctx, fx)).To(Equal(before))
	})

	It("reach no route where the one that picks it does not decode", func(ctx SpecContext) {
		fx := formsStore(ctx)
		for _, form := range []string{"type=%zz", "type=zon%", "type%zz=zone"} {
			res := fx.get("/admin/config?"+form, "root")
			Expect(res.StatusCode).To(Equal(http.StatusMethodNotAllowed), "%s: %s", form, body(res))
		}
		Expect(fx.get("/admin/config?type=zone%", "root").StatusCode).To(Equal(http.StatusBadRequest))
	})

	It("are refused where the lost name selects the op, which would else be the method's default", func(ctx SpecContext) {
		fx := formsStore(ctx)
		before := formsState(ctx, fx)
		for _, selector := range []string{"key%zz", "key=%zz", "key%", "subuser=target:sub%zz", "%zzcaps"} {
			res := fx.request(http.MethodDelete, "/admin/user?uid=target&purge-data=true&access-key=AKT&"+selector, "root")
			Expect(res.StatusCode).To(Equal(http.StatusBadRequest), "%s: %s", selector, body(res))
			Expect(formsState(ctx, fx)).To(Equal(before), selector)
		}
	})

	// routed asserts that rf's request reaches the route name.
	routed := func(name string, rf routeForm, rel denc.Release, path string) {
		GinkgoHelper()
		p, raw, _ := strings.Cut(path, "?")
		q, err := admin.ParseRequest(p, "admin", raw)
		Expect(err).NotTo(HaveOccurred())
		route, err := admin.Dispatch(rf.method, q, rel)
		Expect(err).NotTo(HaveOccurred())
		Expect(route.Name).To(Equal(name))
	}

	for name, rf := range routeForms {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			if rel < rf.need {
				continue
			}
			It(fmt.Sprintf("are served by %s at %s", name, rel), cephtest.On(rel), func(ctx SpecContext) {
				path := rf.query("", "")
				routed(name, rf, rel, path)
				fx := formsStore(ctx)
				res := fx.requestBody(rf.method, path, "root", strings.NewReader(rf.body))
				Expect(res.StatusCode).To(BeElementOf(http.StatusOK, http.StatusNoContent), "%s: %s", path, body(res))
			})

			It(fmt.Sprintf("are refused by %s at %s where they do not decode, with the store as it was", name, rel), cephtest.On(rel), func(ctx SpecContext) {
				fx := formsStore(ctx)
				before := formsState(ctx, fx)
				writes := fx.store.Site.Record(cephtap.Writes)
				check := func(form, message string) {
					GinkgoHelper()
					path := rf.query(strings.FieldsFunc(form, func(r rune) bool { return r == '=' || r == '%' })[0], form)
					res := fx.requestBody(rf.method, path, "root", strings.NewReader(rf.body))
					b := body(res)
					Expect(b).To(ContainSubstring(`"Code":"InvalidArgument","Message":"`+message+`"`), path)
					Expect(res.StatusCode).To(Equal(http.StatusBadRequest), path)
					Expect(writes.Ops()).To(BeEmpty(), path)
					res = fx.requestBody(rf.method, path, "nocaps", strings.NewReader(rf.body))
					Expect(res.StatusCode).To(Equal(http.StatusForbidden), "%s without the cap: %s", path, body(res))
				}
				for _, a := range append(slices.Clone(rf.args), argForm{name: "unread", once: true}) {
					if rel < a.since || a.picksRoute {
						continue
					}
					undecodable := "the argument " + a.name + " does not decode"
					for _, form := range []string{"=%zz", "=h%zz", "=h%", "=h%2", "=%"} {
						check(a.name+form, undecodable)
					}
					check(a.name+"%=h", "an argument's name does not decode")
					check(a.name+"%zz=h", "an argument's name does not decode")
					if a.once {
						continue
					}
					for _, form := range []string{"=h%25zz", "=h%25", "=h%252", "=%25"} {
						check(a.name+form, undecodable)
					}
				}
				Expect(formsState(ctx, fx)).To(Equal(before))
			})

			// Six arguments a spec, as each form that is taken costs a store.
			parts := slices.Collect(slices.Chunk(rf.args, 6))
			for _, args := range parts {
				which := ""
				if len(parts) > 1 {
					var names []string
					for _, a := range args {
						names = append(names, a.name)
					}
					which = ": " + strings.Join(names, ", ")
				}
				It(fmt.Sprintf("are refused by %s at %s or keep their meaning where they are empty", name, rel)+which, cephtest.On(rel), func(ctx SpecContext) {
					// The next form gets the same store, unless the last may have written to it.
					var (
						fx     *siteFixture
						writes *cephtap.Log
						other  []string
					)
					for _, a := range args {
						forms := []string{a.name, a.name + "="}
						if a.name == "uid" && a.empty == refused {
							forms = append(forms, "uid=$", "uid=$$")
						}
						for _, form := range forms {
							path := rf.query(a.name, form)
							if fx == nil {
								fx = formsStore(ctx)
								writes = fx.store.Site.Record(cephtap.Writes)
							}
							res := fx.requestBody(rf.method, path, "root", strings.NewReader(rf.body))
							b := body(res)
							want := cmp.Or(a.empty, http.StatusBadRequest)
							if res.StatusCode != want {
								other = append(other, fmt.Sprintf("%s, %s answered %d and not %d", name, form, res.StatusCode, want))
								fx = nil
								continue
							}
							if a.empty != refused {
								Expect(b).NotTo(ContainSubstring("argument "+a.name), path)
								if rf.method != http.MethodGet {
									fx = nil
								}
								continue
							}
							Expect(b).To(ContainSubstring(a.name), path)
							Expect(writes.Ops()).To(BeEmpty(), path)
							res = fx.requestBody(rf.method, path, "nocaps", strings.NewReader(rf.body))
							Expect(res.StatusCode).To(Equal(http.StatusForbidden), "%s without the cap: %s", path, body(res))
						}
					}
					Expect(other).To(BeEmpty())
				})
			}
		}
	}

	It("name an argument they refuse only where its name is letters, digits, '-' and '_', at most 64 of them", func(ctx SpecContext) {
		fx := formsStore(ctx)
		const unnamed = "an argument's name does not decode"
		for name, message := range map[string]string{
			strings.Repeat("a", 64): "the argument " + strings.Repeat("a", 64) + " does not decode",
			strings.Repeat("a", 65): unnamed,
			"Az09-_":                "the argument Az09-_ does not decode",
			"rgwx-uid":              "the argument rgwx-uid does not decode",
			"rgwx-zonegroup":        "the argument rgwx-zonegroup does not decode",
			"":                      unnamed,
			"a.b":                   unnamed,
			"a%2Fb":                 unnamed,
			"a'b":                   unnamed,
			"a<b":                   unnamed,
			"a:b":                   unnamed,
			"a@b":                   unnamed,
			"a[b":                   unnamed,
			"a{b":                   unnamed,
			"a%0Ab":                 unnamed,
			"%C3%A9":                unnamed,
			"a\x01b":                unnamed,
			"a\x7fb":                unnamed,
			"é":                     unnamed,
		} {
			// The query is set past net/http, which refuses a raw control byte.
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/admin/user", http.NoBody)
			req.URL.RawQuery = "uid=target&" + name + "=%zz"
			req.RequestURI = req.URL.RequestURI()
			req.Header.Set("X-Test-User", "root")
			res := httptest.NewRecorder()
			fx.server.Config.Handler.ServeHTTP(res, req)
			var doc struct{ Message string }
			Expect(json.Unmarshal(res.Body.Bytes(), &doc)).To(Succeed(), "%q", name)
			Expect(res.Code).To(Equal(http.StatusBadRequest), "%q", name)
			Expect(doc.Message).To(Equal(message), "%q", name)
		}
	})

	It("puts the text of a name in no answer", func(ctx SpecContext) {
		fx := formsStore(ctx)
		res := fx.get("/admin/user?uid=root&%22%3Cb%3E=%zz&format=html", "root")
		Expect(res.StatusCode).To(Equal(http.StatusBadRequest))
		Expect(body(res)).NotTo(ContainSubstring("<b>"))
		var doc struct{ Message string }
		res = fx.get("/admin/user?uid=root&%22%3Cb%3E=%zz", "root")
		Expect(json.Unmarshal([]byte(body(res)), &doc)).To(Succeed())
		Expect(doc.Message).To(Equal("an argument's name does not decode"))
	})
})
