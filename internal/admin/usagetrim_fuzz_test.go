package admin_test

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/memstore"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
)

// FuzzUsageTrimQuery sends a usage trim with any query, and holds the records
// it removes to a reading of the query by net/url: none when a part of it does
// not decode; else those of the bucket's owner, whom a uid beside the bucket
// must name, and none for a tenant that is empty beside it; else the uid's; and with neither, every user's for a remove-all
// that says true.
func FuzzUsageTrimQuery(f *testing.F) {
	for _, q := range []string{
		"", "uid=alice", "uid=alice&start=2026-09-01", "uid=&start=2026-09-01", "uid&end=2026-10-01", "uid=%zz&start=2026-09-01",
		"uid=al%25zz&start=2026-09-01", "uid=alice%25&end=2026-10-01", "uid=$&start=2026-09-01", "uid=$$&start=2026-09-01",
		"uid=%2524&remove-all=true", "uid=acme$bob&start=2026-09-01", "uid=$$alice", "remove-all=", "remove-all=true", "remove-all=1",
		"bucket=b&start=2026-09-01", "bucket=&uid=alice", "uid=bob&bucket=b", "tenant=acme&bucket=c", "?uid=alice", "u%69d=alice",
		"uid%3Dalice", "uid=alice&uid=", "uid=al+ice", "rgwx-uid=alice&start=2026-09-01", "start=1.0",
		"uid=alice&bucket=b", "uid=acme$bob&tenant=acme&bucket=c", "tenant=acme&start=2026-09-01", "start=2026-09-01&remove-all=true",
		"UID=alice&start=2026-09-01", "uid=acme$&start=2026-09-01", "bucket=b&tenant=", "bucket=b&tenant=%00", "remove-all=%00",
	} {
		f.Add(q)
	}
	// owners are the users the log has a record of, each with a bucket.
	owners := map[string]meta.UserID{"b": {ID: "alice"}, "d": {ID: "bob"}, "c": {Tenant: "acme", ID: "bob"}}
	f.Fuzz(func(t *testing.T, query string) {
		ctx := context.Background()
		store := memstore.New(memstore.Config{Release: denc.Squid, Params: meta.ZoneParams{ID: "zid", Name: "z1"}})
		for bucket, u := range owners {
			if _, err := store.CreateBucket(ctx, op.CreateBucketParams{Tenant: u.Tenant, Name: bucket, Owner: meta.UserOwner(u)}); err != nil {
				t.Fatal(err)
			}
			store.AddUsage(op.UsageRecord{User: u.String(), Owner: u.String(), Bucket: bucket, Epoch: 1790000000})
		}
		caller := meta.NewUserInfo()
		caller.UserID, caller.Caps = meta.UserID{ID: "root"}, meta.Caps{"usage": meta.CapWrite}
		auth := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
			return &op.AuthResult{Identity: op.Identity{User: &caller, Owner: meta.UserOwner(caller.UserID), Caps: caller.Caps}}, nil
		})
		env := &op.Env{Zone: store, Users: store, Accounts: store, Buckets: store, UsageReader: store, Metrics: new(opfakes.FakeMetrics)}
		req := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/admin/usage", http.NoBody)
		req.URL.RawQuery = query
		req.RequestURI = req.URL.RequestURI()
		res := httptest.NewRecorder()
		admin.NewHandler(env, auth, admin.Config{Prefix: "admin"}).ServeHTTP(res, req)

		recs, _, err := store.ReadUsage(ctx, "", "", 0, math.MaxUint64, 1000, &op.UsageIter{})
		if err != nil {
			t.Fatal(err)
		}
		named := trimmedUsers(query, owners)
		for bucket, u := range owners {
			kept := slices.ContainsFunc(recs, func(r op.UsageRecord) bool { return r.User == u.String() && r.Bucket == bucket })
			if !kept && !named(u) {
				t.Errorf("DELETE /admin/usage?%q answered %d and removed the usage of %q, whom it does not name", query, res.Code, u.String())
			}
		}
	})
}

// trimmedUsers tells the users query lets a trim act on.
func trimmedUsers(query string, owners map[string]meta.UserID) func(meta.UserID) bool {
	args := map[string]string{}
	for pair := range strings.SplitSeq(strings.TrimPrefix(query, "?"), "&") {
		text, err := url.QueryUnescape(pair)
		if err != nil {
			return func(meta.UserID) bool { return false }
		}
		name, val, _ := strings.Cut(text, "=")
		args[name] = val
	}
	bucket, byBucket := args["bucket"]
	uid, byUser := args["uid"]
	return func(u meta.UserID) bool {
		if !byBucket && !byUser {
			all, _, _ := strings.Cut(args["remove-all"], "\x00")
			return strings.EqualFold(all, "true") || all == "1"
		}
		if byBucket {
			if tenant, ok := args["tenant"]; ok && tenant == "" {
				return false
			}
			name, err := url.QueryUnescape(bucket)
			if owner, ok := owners[name]; err != nil || !ok || owner != u {
				return false
			}
		}
		if byUser {
			name, err := url.QueryUnescape(uid)
			return err == nil && name != "" && meta.ParseUserID(name) == u
		}
		return true
	}
}
