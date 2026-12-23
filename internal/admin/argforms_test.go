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
	"os"
	"path/filepath"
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
)

// formsAccount is an account formsStore creates, and newAccount one it does
// not.
const (
	formsAccount = "RGW00000000000000063"
	newAccount   = "RGW00000000000000064"
)

// formsStore is a store with something in it for every admin route to read,
// change or remove: the users alice, bob and target, target's keys, subuser,
// bucket and object, an account, and a usage record of each user. The caller
// root holds every cap.
func formsStore(ctx context.Context, rel denc.Release) *fixture {
	GinkgoHelper()
	fx := newFixtureAt(rel, admin.Config{})
	fx.env.UsageReader = fx.store
	for _, id := range []string{"root", "alice", "bob", "target"} {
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
	for _, r := range [][2]string{
		{http.MethodPost, "/admin/user?uid=target&display-name=T&email=t%40example.com&access-key=AKT&secret-key=S"},
		{http.MethodPut, "/admin/user?subuser&uid=target&subuser=target:sub&access=full&key-type=swift&secret-key=S"},
		{http.MethodPost, "/admin/account?id=" + formsAccount + "&name=acct"},
	} {
		res := fx.request(r[0], r[1], "root")
		Expect(res.StatusCode).To(Equal(http.StatusOK), "%s: %s", r[1], body(res))
	}
	owner, policy := meta.UserOwner(meta.UserID{ID: "target"}), denc.NewEncoder()
	acl.DefaultPolicy(owner, "T").Encode(policy, rel)
	rec, err := fx.store.CreateBucket(ctx, op.CreateBucketParams{
		Name: "b", Owner: owner, Zonegroup: fx.store.ZoneGroup().ID, Placement: meta.PlacementRule{Name: "default-placement"},
		Attrs: map[string][]byte{meta.AttrACL: policy.Bytes()},
	})
	Expect(err).NotTo(HaveOccurred())
	_, err = fx.store.PutObject(ctx, rec, meta.ObjKey{Name: "o"}, strings.NewReader("x"), op.PutParams{Size: 1})
	Expect(err).NotTo(HaveOccurred())
	fx.store.AddRealm(meta.Realm{ID: "R", Name: "r1", CurrentPeriod: "P", Epoch: 1})
	fx.store.SetDefaultRealm("R")
	period := meta.NewPeriod()
	period.ID, period.Epoch, period.RealmID = "P", 1, "R"
	fx.store.AddPeriod(period)
	return fx
}

// formsState is every document of the metadata sections, whether the object
// is there, and every usage record.
func formsState(ctx context.Context, fx *fixture) map[string]string {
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
func usageUsers(ctx context.Context, fx *fixture) []string {
	GinkgoHelper()
	recs, _, err := fx.store.ReadUsage(ctx, "", "", 0, math.MaxUint64, 1000, &op.UsageIter{})
	Expect(err).NotTo(HaveOccurred())
	users := map[string]bool{}
	for i := range recs {
		users[recs[i].User] = true
	}
	return slices.Sorted(maps.Keys(users))
}

var _ = Describe("a usage trim whose uid names no user", func() {
	DescribeTable("answers 400 and trims nothing, whatever range it gives",
		func(ctx SpecContext, uid string) {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				fx := formsStore(ctx, rel)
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
		fx := formsStore(ctx, denc.Squid)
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
			fx := formsStore(ctx, denc.Squid)
			res := fx.request(http.MethodDelete, "/admin/usage?"+q, "root")
			Expect(res.StatusCode).To(Equal(http.StatusOK), "%s: %s", q, body(res))
			Expect(usageUsers(ctx, fx)).To(HaveExactElements(left), q)
		}
	})
})

var _ = Describe("a trim of every user's usage", func() {
	It("needs a remove-all that says true, whatever range it gives, and says so", func(ctx SpecContext) {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			fx := formsStore(ctx, rel)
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
		}
	})

	It("is not what a form's body or a tenant asks for", func(ctx SpecContext) {
		fx := formsStore(ctx, denc.Squid)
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

var _ = Describe("an empty tenant beside a usage request's bucket", func() {
	It("is refused, and does not name the bucket that has none", func(ctx SpecContext) {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			fx := formsStore(ctx, rel)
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
		}
	})
})

var _ = Describe("a value that starts with a NUL", func() {
	It("is refused where an empty one is", func(ctx SpecContext) {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			fx := formsStore(ctx, rel)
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
		}
	})
})

var _ = Describe("a key or subuser request whose uid is not the user it finds", func() {
	It("answers 400 and changes no user", func(ctx SpecContext) {
		const (
			byKey     = "the argument uid is not the user the access key belongs to"
			bySubuser = "the argument uid is not the user the argument subuser names"
			noUser    = "the argument uid names no user"
			byName    = "the argument subuser does not name the user the access key belongs to"
		)
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			fx := formsStore(ctx, rel)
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
		}
	})

	It("keeps the forms the clients send", func(ctx SpecContext) {
		for _, r := range [][2]string{
			{http.MethodDelete, "key&uid=target&access-key=AKT"},
			{http.MethodDelete, "key&access-key=AKT"},
			{http.MethodPut, "key&uid=target&access-key=AKT&secret-key=zz"},
			{http.MethodPut, "key&access-key=AKT&secret-key=zz"},
			{http.MethodPut, "key&uid=target&subuser=sub&key-type=swift&secret-key=zz"},
			{http.MethodPut, "key&subuser=target:sub&key-type=swift&secret-key=zz"},
			{http.MethodDelete, "key&uid=target&subuser=target:sub&key-type=swift"},
			{http.MethodDelete, "key&subuser=target:sub&key-type=swift"},
			{http.MethodPut, "subuser&uid=target&subuser=new&access=full"},
			{http.MethodPut, "subuser&subuser=target:new&access=full"},
			{http.MethodPost, "subuser&uid=target&subuser=sub&access=read"},
			{http.MethodDelete, "subuser&uid=target&subuser=sub"},
			{http.MethodDelete, "subuser&uid=target&subuser=target:sub"},
			{http.MethodDelete, "subuser&subuser=target:sub"},
			{http.MethodPut, "key&subuser=sub&access-key=AKT&key-type=s3"},
			{http.MethodDelete, "key&subuser=sub&access-key=AKT&key-type=s3"},
			{http.MethodPut, "subuser&subuser=new&access-key=AKT&key-type=s3&access=full"},
			{http.MethodDelete, "key&subuser=target:sub&access-key=AKT&key-type=s3"},
		} {
			fx := formsStore(ctx, denc.Squid)
			before := formsState(ctx, fx)
			res := fx.request(r[0], "/admin/user?"+r[1], "root")
			Expect(res.StatusCode).To(Equal(http.StatusOK), "%s %s: %s", r[0], r[1], body(res))
			Expect(formsState(ctx, fx)).NotTo(Equal(before), r[1])
		}
	})
})

var _ = Describe("a usage request that names a user and a bucket", func() {
	It("answers 400 and touches nothing unless the user owns the bucket", func(ctx SpecContext) {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			fx := formsStore(ctx, rel)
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
		}
	})
})

var _ = Describe("a uid that names a tenant or a namespace and no user", func() {
	It("is refused where, without a bucket, radosgw reads every bucket or user", func(ctx SpecContext) {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			fx := formsStore(ctx, rel)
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
		}
	})

	It("gives the tenant of the bucket a bucket info and a bucket quota name", func(ctx SpecContext) {
		fx := formsStore(ctx, denc.Squid)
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
		fx := formsStore(ctx, denc.Squid)
		for q, names := range map[string]string{"": `["b"]`, "uid=target": `["b"]`, "uid=alice": `[]`} {
			res := fx.get("/admin/bucket?"+q, "root")
			Expect(body(res)).To(Equal(names), q)
			Expect(res.StatusCode).To(Equal(http.StatusOK), q)
		}
	})
})

var _ = Describe("a usage show's categories", func() {
	It("are refused where they parse to none", func(ctx SpecContext) {
		fx := formsStore(ctx, denc.Squid)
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

// refused is the empty status of an argument whose empty value is refused.
const refused = 0

// argForm is one argument a route reads: its value in the route's own
// request, none when that request does not name it; whether the route reads it
// decoded once, as the metadata API reads its key and as a flag, a number and
// a date are read; and the status the request answers with the argument empty,
// which is radosgw's reading of it, or refused. since is the first release that
// reads it. picksRoute is that its value picks the route, so that no route
// takes a request whose value does not decode.
type argForm struct {
	name, value string
	once        bool
	empty       int
	since       denc.Release
	picksRoute  bool
}

// routeForm is a route's own request, which succeeds, and its arguments.
type routeForm struct {
	method, path string
	// selector is the sub-resource that picks the route, "" when none does.
	selector string
	body     string
	// need is the first release that has the route.
	need denc.Release
	args []argForm
}

// query is the route's request with arg's own text replaced by form.
func (rf routeForm) query(arg, form string) string {
	var q []string
	if rf.selector != "" && rf.selector != arg {
		q = append(q, rf.selector)
	}
	for _, a := range rf.args {
		if a.value != "" && a.name != arg {
			q = append(q, a.name+"="+a.value)
		}
	}
	if form != "" {
		q = append(q, form)
	}
	return rf.path + "?" + strings.Join(q, "&")
}

// userForms are the arguments a user's create and modify share.
var userForms = []argForm{
	{name: "email", value: "n%40example.com", empty: 200},
	{name: "access-key", empty: 200},
	{name: "secret-key", empty: 200},
	{name: "key-type", empty: 200},
	{name: "generate-key", once: true, empty: 200},
	{name: "max-buckets", once: true, empty: refused},
	{name: "suspended", once: true, empty: 200},
	{name: "system", once: true, empty: 400},
	{name: "account-root", once: true, empty: 400},
	{name: "op-mask", empty: 200},
	{name: "default-placement", value: "default-placement", empty: 200},
	{name: "default-storage-class", empty: 200, since: denc.Tentacle},
	{name: "placement-tags", empty: 200},
	{name: "account-id", empty: 200},
	{name: "path", empty: 200},
}

// quotaForms are the arguments a user's quota set and a bucket's share.
var quotaForms = []argForm{
	{name: "max-objects", value: "1", once: true, empty: refused},
	{name: "max-size", once: true, empty: refused},
	{name: "max-size-kb", once: true, empty: refused},
	{name: "enabled", value: "true", once: true, empty: 200},
}

// accountForms are the arguments an account's create and modify share.
var accountForms = []argForm{
	{name: "email", empty: 200},
	{name: "max-users", once: true, empty: refused},
	{name: "max-roles", once: true, empty: refused},
	{name: "max-groups", once: true, empty: refused},
	{name: "max-access-keys", once: true, empty: refused},
	{name: "max-buckets", once: true, empty: refused},
}

var routeForms = map[string]routeForm{
	"get_info":        {method: http.MethodGet, path: "/admin/info"},
	"get_zone_config": {method: http.MethodGet, path: "/admin/config", args: []argForm{{name: "type", value: "zone", once: true, empty: 405, picksRoute: true}}},

	"trim_usage": {method: http.MethodDelete, path: "/admin/usage", args: []argForm{
		{name: "uid", value: "alice", empty: refused},
		{name: "bucket", empty: refused},
		{name: "tenant", empty: refused},
		{name: "start", value: "2026-09-01", once: true, empty: refused},
		{name: "end", once: true, empty: refused},
		{name: "remove-all", once: true, empty: refused},
	}},
	"get_usage": {method: http.MethodGet, path: "/admin/usage", args: []argForm{
		{name: "uid", value: "alice", empty: refused},
		{name: "bucket", empty: refused},
		{name: "tenant", empty: refused},
		{name: "categories", empty: refused},
		{name: "start", value: "2026-09-01", once: true, empty: refused},
		{name: "end", once: true, empty: refused},
		{name: "show-entries", once: true, empty: 200},
		{name: "show-summary", once: true, empty: 200},
	}},

	"get_user_info": {method: http.MethodGet, path: "/admin/user", args: []argForm{
		{name: "uid", value: "target", empty: 200},
		{name: "access-key", value: "AKT", empty: 200},
		{name: "stats", once: true, empty: 200},
		{name: "sync", once: true, empty: 200},
	}},
	"list_user": {method: http.MethodGet, path: "/admin/user", selector: "list", args: []argForm{
		{name: "marker", empty: 200},
		{name: "max-entries", once: true, empty: 200},
	}},
	"create_user": {method: http.MethodPut, path: "/admin/user", args: append([]argForm{
		{name: "uid", value: "new", empty: 400},
		{name: "tenant", empty: 200},
		{name: "display-name", value: "N", empty: 400},
		{name: "user-caps", empty: 200},
		{name: "exclusive", once: true, empty: 200},
	}, userForms...)},
	"modify_user": {method: http.MethodPost, path: "/admin/user", args: append([]argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "display-name", value: "N", empty: 200},
	}, userForms...)},
	"remove_user": {method: http.MethodDelete, path: "/admin/user", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "purge-data", value: "true", once: true, empty: refused},
	}},
	"create_subuser": {method: http.MethodPut, path: "/admin/user", selector: "subuser", args: []argForm{
		{name: "uid", value: "target", empty: 200},
		{name: "subuser", value: "target:new", empty: 400},
		{name: "access", value: "read", empty: 200},
		{name: "access-key", empty: 200},
		{name: "secret-key", empty: 200},
		{name: "key-type", empty: 200},
		{name: "generate-secret", once: true, empty: 200},
		{name: "gen-access-key", once: true, empty: 200},
	}},
	"modify_subuser": {method: http.MethodPost, path: "/admin/user", selector: "subuser", args: []argForm{
		{name: "uid", value: "target", empty: 200},
		{name: "subuser", value: "target:sub", empty: 400},
		{name: "access", value: "read", empty: 200},
		{name: "secret-key", empty: 200},
		{name: "key-type", empty: 200},
		{name: "generate-secret", once: true, empty: 200},
	}},
	"remove_subuser": {method: http.MethodDelete, path: "/admin/user", selector: "subuser", args: []argForm{
		{name: "uid", value: "target", empty: 200},
		{name: "subuser", value: "target:sub", empty: 400},
		{name: "purge-keys", once: true, empty: 200},
	}},
	"create_access_key": {method: http.MethodPut, path: "/admin/user", selector: "key", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "subuser", empty: 200},
		{name: "access-key", value: "AKN", empty: 200},
		{name: "secret-key", value: "S", empty: 200},
		{name: "key-type", empty: 200},
		{name: "generate-key", once: true, empty: 200},
		{name: "active", once: true, empty: 400},
	}},
	"remove_access_key": {method: http.MethodDelete, path: "/admin/user", selector: "key", args: []argForm{
		{name: "uid", value: "target", empty: 200},
		{name: "subuser", empty: 200},
		{name: "access-key", value: "AKT", empty: 403},
		{name: "key-type", empty: 200},
	}},
	"add_user_caps": {method: http.MethodPut, path: "/admin/user", selector: "caps", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "user-caps", value: "users%3Dread", empty: 400},
	}},
	"remove_user_caps": {method: http.MethodDelete, path: "/admin/user", selector: "caps", args: []argForm{
		{name: "uid", value: "root", empty: 400},
		{name: "user-caps", value: "zone%3Dread", empty: 400},
	}},
	"get_quota_info": {method: http.MethodGet, path: "/admin/user", selector: "quota", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "quota-type", value: "user", empty: 200},
	}},
	"set_quota_info": {method: http.MethodPut, path: "/admin/user", selector: "quota", args: append([]argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "quota-type", value: "user", empty: 400},
	}, quotaForms...)},

	"get_bucket_info": {method: http.MethodGet, path: "/admin/bucket", args: []argForm{
		{name: "uid", value: "target", empty: refused},
		{name: "bucket", empty: refused},
		{name: "marker", empty: 200},
		{name: "max-entries", once: true, empty: 200},
		{name: "stats", once: true, empty: 200},
	}},
	"check_bucket_index": {method: http.MethodGet, path: "/admin/bucket", selector: "index", args: []argForm{
		{name: "bucket", value: "b", empty: 400},
		{name: "fix", value: "true", once: true, empty: refused},
		{name: "check-objects", value: "true", once: true, empty: 200},
	}},
	"get_policy": {method: http.MethodGet, path: "/admin/bucket", selector: "policy", args: []argForm{
		{name: "bucket", value: "b", empty: 400},
		{name: "object", empty: 200},
	}},
	"link_bucket": {method: http.MethodPut, path: "/admin/bucket", args: []argForm{
		{name: "uid", value: "alice", empty: 400},
		{name: "account-id", empty: 200},
		{name: "bucket", value: "b", empty: 404},
		{name: "bucket-id", empty: refused},
		{name: "new-bucket-name", empty: 200},
	}},
	"unlink_bucket": {method: http.MethodPost, path: "/admin/bucket", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "account-id", empty: 200},
		{name: "bucket", value: "b", empty: 404},
	}},
	"set_bucket_quota": {method: http.MethodPut, path: "/admin/bucket", selector: "quota", args: append([]argForm{
		{name: "uid", value: "target", empty: refused},
		{name: "bucket", value: "b", empty: 404},
	}, quotaForms...)},
	"remove_object": {method: http.MethodDelete, path: "/admin/bucket", selector: "object", args: []argForm{
		{name: "bucket", value: "b", empty: 400},
		{name: "object", value: "o", empty: 404},
	}},
	"remove_bucket": {method: http.MethodDelete, path: "/admin/bucket", args: []argForm{
		{name: "bucket", value: "b", empty: 404},
		{name: "tenant", empty: refused},
		{name: "purge-objects", value: "true", once: true, empty: refused},
		{name: "bypass-gc", once: true, empty: refused},
	}},

	"get_metadata": {method: http.MethodGet, path: "/admin/metadata/user", args: []argForm{
		{name: "key", value: "target", once: true, empty: 404},
	}},
	"get_metadata_myself": {method: http.MethodGet, path: "/admin/metadata/user", args: []argForm{
		{name: "myself", value: "1", once: true, empty: 200},
	}},
	"list_metadata": {method: http.MethodGet, path: "/admin/metadata/user", args: []argForm{
		{name: "marker", once: true, empty: 200},
		{name: "max-entries", once: true, empty: 400},
	}},
	"set_metadata": {
		method: http.MethodPut, path: "/admin/metadata/user",
		body: `{"key":"user:target","ver":{"tag":"t","ver":9},"mtime":"2030-01-01T00:00:00.000000Z","data":{"user_id":"target","display_name":"M"}}`,
		args: []argForm{
			{name: "key", value: "target", once: true, empty: 400},
			{name: "update-type", value: "always", once: true, empty: 400},
		},
	},
	"remove_metadata": {method: http.MethodDelete, path: "/admin/metadata/user", args: []argForm{
		{name: "key", value: "alice", once: true, empty: 404},
	}},

	"create_account": {method: http.MethodPost, path: "/admin/account", args: append([]argForm{
		{name: "id", value: newAccount, empty: 200},
		{name: "name", value: "acct2", empty: 200},
		{name: "tenant", empty: 200},
	}, accountForms...)},
	"modify_account": {method: http.MethodPut, path: "/admin/account", args: append([]argForm{
		{name: "id", value: formsAccount, empty: 404},
		{name: "name", value: "acct2", empty: 200},
		{name: "tenant", empty: 200},
	}, accountForms...)},
	"set_account_quota_info": {method: http.MethodPut, path: "/admin/account", selector: "quota", need: denc.Tentacle, args: []argForm{
		{name: "id", value: formsAccount, empty: 400},
		{name: "quota-type", value: "account", empty: 400},
		{name: "max-size", value: "1", once: true, empty: refused},
		{name: "max-objects", value: "1", once: true, empty: refused},
		{name: "enabled", value: "true", once: true, empty: 200},
	}},
	"get_account": {method: http.MethodGet, path: "/admin/account", args: []argForm{
		{name: "id", value: formsAccount, empty: 400},
		{name: "name", empty: 200},
		{name: "tenant", empty: 200},
	}},
	"delete_account": {method: http.MethodDelete, path: "/admin/account", args: []argForm{
		{name: "id", value: formsAccount, empty: 400},
		{name: "name", empty: 200},
		{name: "tenant", empty: 200},
	}},

	"get_ratelimit_info": {method: http.MethodGet, path: "/admin/ratelimit", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "ratelimit-scope", value: "user", empty: 400},
		{name: "bucket", empty: 200},
		{name: "tenant", empty: 200},
		{name: "global", once: true, empty: 400},
	}},
	"put_ratelimit_info": {method: http.MethodPost, path: "/admin/ratelimit", args: []argForm{
		{name: "uid", value: "target", empty: 400},
		{name: "ratelimit-scope", value: "user", empty: 400},
		{name: "bucket", empty: 200},
		{name: "tenant", empty: 200},
		{name: "max-read-ops", value: "1", once: true, empty: refused},
		{name: "max-write-ops", once: true, empty: refused},
		{name: "max-read-bytes", once: true, empty: refused},
		{name: "max-write-bytes", once: true, empty: refused},
		{name: "enabled", once: true, empty: 400},
		{name: "global", once: true, empty: 400},
	}},

	"list_realms": {method: http.MethodGet, path: "/admin/realm", selector: "list"},
	"get_realm": {method: http.MethodGet, path: "/admin/realm", args: []argForm{
		{name: "id", value: "R", empty: 200},
		{name: "name", empty: 200},
	}},
	"get_period": {method: http.MethodGet, path: "/admin/realm/period", args: []argForm{
		{name: "realm_id", value: "R", empty: 200},
		{name: "period_id", value: "P", empty: 200},
		{name: "epoch", value: "1", once: true, empty: 200},
	}},
}

var _ = Describe("the forms of an admin argument", func() {
	It("are listed for every route", func() {
		Expect(slices.Sorted(maps.Keys(routeForms))).To(Equal(slices.Sorted(slices.Values(admin.RouteNamesForTest))))
	})

	It("are refused where the route reads the argument only beside another", func(ctx SpecContext) {
		fx := formsStore(ctx, denc.Tentacle)
		before := formsState(ctx, fx)
		res := fx.request(http.MethodPost, "/admin/user?uid=target&display-name=N&default-storage-class=h%25zz", "root")
		Expect(res.StatusCode).To(Equal(http.StatusBadRequest), body(res))
		Expect(formsState(ctx, fx)).To(Equal(before))
	})

	It("reach no route where the one that picks it does not decode", func(ctx SpecContext) {
		fx := formsStore(ctx, denc.Squid)
		for _, form := range []string{"type=%zz", "type=zon%", "type%zz=zone"} {
			res := fx.get("/admin/config?"+form, "root")
			Expect(res.StatusCode).To(Equal(http.StatusMethodNotAllowed), "%s: %s", form, body(res))
		}
		Expect(fx.get("/admin/config?type=zone%", "root").StatusCode).To(Equal(http.StatusBadRequest))
	})

	It("are answered by runChecked alone, so that no route drops a refusal", func() {
		files, err := filepath.Glob("*.go")
		Expect(err).NotTo(HaveOccurred())
		var calls []string
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			src, err := os.ReadFile(name)
			Expect(err).NotTo(HaveOccurred())
			for range strings.Count(string(src), "op.Run(") {
				calls = append(calls, name)
			}
		}
		Expect(calls).To(Equal([]string{"user.go"}))
	})

	It("are refused where the lost name selects the op, which would else be the method's default", func(ctx SpecContext) {
		fx := formsStore(ctx, denc.Squid)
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
			It(fmt.Sprintf("are served by %s at %s", name, rel), func(ctx SpecContext) {
				path := rf.query("", "")
				routed(name, rf, rel, path)
				fx := formsStore(ctx, rel)
				res := fx.requestBody(rf.method, path, "root", strings.NewReader(rf.body))
				Expect(res.StatusCode).To(BeElementOf(http.StatusOK, http.StatusNoContent), "%s: %s", path, body(res))
			})

			It(fmt.Sprintf("are refused by %s at %s where they do not decode, with the store as it was", name, rel), func(ctx SpecContext) {
				fx := formsStore(ctx, rel)
				before := formsState(ctx, fx)
				check := func(form, message string) {
					GinkgoHelper()
					path := rf.query(strings.FieldsFunc(form, func(r rune) bool { return r == '=' || r == '%' })[0], form)
					res := fx.requestBody(rf.method, path, "root", strings.NewReader(rf.body))
					b := body(res)
					Expect(b).To(ContainSubstring(`"Code":"InvalidArgument","Message":"`+message+`"`), path)
					Expect(res.StatusCode).To(Equal(http.StatusBadRequest), path)
					Expect(formsState(ctx, fx)).To(Equal(before), path)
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
			})

			It(fmt.Sprintf("are refused by %s at %s or keep their meaning where they are empty", name, rel), func(ctx SpecContext) {
				var other []string
				for _, a := range rf.args {
					forms := []string{a.name, a.name + "="}
					if a.name == "uid" && a.empty == refused {
						forms = append(forms, "uid=$", "uid=$$")
					}
					for _, form := range forms {
						path := rf.query(a.name, form)
						fx := formsStore(ctx, rel)
						before := formsState(ctx, fx)
						res := fx.requestBody(rf.method, path, "root", strings.NewReader(rf.body))
						b := body(res)
						want := cmp.Or(a.empty, http.StatusBadRequest)
						if res.StatusCode != want {
							other = append(other, fmt.Sprintf("%s, %s answered %d and not %d", name, form, res.StatusCode, want))
							continue
						}
						if a.empty != refused {
							Expect(b).NotTo(ContainSubstring("argument "+a.name), path)
							continue
						}
						Expect(b).To(ContainSubstring(a.name), path)
						Expect(formsState(ctx, fx)).To(Equal(before), path)
						res = fx.requestBody(rf.method, path, "nocaps", strings.NewReader(rf.body))
						Expect(res.StatusCode).To(Equal(http.StatusForbidden), "%s without the cap: %s", path, body(res))
					}
				}
				Expect(other).To(BeEmpty())
			})
		}
	}

	It("name an argument they refuse only where its name is letters, digits, '-' and '_', at most 64 of them", func(ctx SpecContext) {
		fx := formsStore(ctx, denc.Squid)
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
		fx := formsStore(ctx, denc.Squid)
		res := fx.get("/admin/user?uid=root&%22%3Cb%3E=%zz&format=html", "root")
		Expect(res.StatusCode).To(Equal(http.StatusBadRequest))
		Expect(body(res)).NotTo(ContainSubstring("<b>"))
		var doc struct{ Message string }
		res = fx.get("/admin/user?uid=root&%22%3Cb%3E=%zz", "root")
		Expect(json.Unmarshal([]byte(body(res)), &doc)).To(Succeed())
		Expect(doc.Message).To(Equal("an argument's name does not decode"))
	})
})
