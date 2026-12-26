//go:build integration

package admin_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	. "github.com/onsi/ginkgo/v2"

	"github.com/jhoblitt/rgw-go/internal/admin"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephfuzz"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// usageTrimQueries are the queries every run sends.
var usageTrimQueries = []string{
	"", "uid=alice", "uid=alice&start=2026-09-01", "uid=&start=2026-09-01", "uid&end=2026-10-01", "uid=%zz&start=2026-09-01",
	"uid=al%25zz&start=2026-09-01", "uid=alice%25&end=2026-10-01", "uid=$&start=2026-09-01", "uid=$$&start=2026-09-01",
	"uid=%2524&remove-all=true", "uid=acme$bob&start=2026-09-01", "uid=$$alice", "remove-all=", "remove-all=true", "remove-all=1",
	"bucket=b&start=2026-09-01", "bucket=&uid=alice", "uid=bob&bucket=b", "tenant=acme&bucket=c", "?uid=alice", "u%69d=alice",
	"uid%3Dalice", "uid=alice&uid=", "uid=al+ice", "rgwx-uid=alice&start=2026-09-01", "start=1.0",
	"uid=alice&bucket=b", "uid=acme$bob&tenant=acme&bucket=c", "tenant=acme&start=2026-09-01", "start=2026-09-01&remove-all=true",
	"UID=alice&start=2026-09-01", "uid=acme$&start=2026-09-01", "bucket=b&tenant=", "bucket=b&tenant=%00", "remove-all=%00",
	"remove-all=0", "uid=%252561lice",
}

// usageOwners are the users the log has a record of, each by the bucket that is
// theirs.
var usageOwners = map[string]meta.UserID{"b": {ID: "alice"}, "d": {ID: "bob"}, "c": {Tenant: "acme", ID: "bob"}}

var _ = Describe("a trim of the usage log", cephtest.CheckCluster, cephfuzz.Turns(), func() {
	It("removes no usage of a user whom the query does not name (FuzzUsageTrimQuery)", func(ctx SpecContext) {
		cephfuzz.Run(ctx, "FuzzUsageTrimQuery", len(usageTrimQueries))
	})
})

// FuzzUsageTrimQuery sends a usage trim with any query, and holds the records
// it removes to a reading of the query by net/url: none when a part of it does
// not decode; else those of the bucket's owner, whom a uid beside the bucket
// must name, and none for a tenant that is empty beside it; else the uid's; and
// with neither, every user's for a remove-all that says true.
func FuzzUsageTrimQuery(f *testing.F) {
	p := cephfuzz.Start(f)
	for _, q := range usageTrimQueries {
		f.Add(q)
	}
	var log *usageLog
	if p != nil {
		log = newUsageLog(f, p)
	}
	f.Fuzz(func(t *testing.T, query string) {
		defer p.Try(t)()
		log.restore()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/admin/usage", http.NoBody)
		req.URL.RawQuery = query
		req.RequestURI = req.URL.RequestURI()
		res := httptest.NewRecorder()
		log.handler.ServeHTTP(res, req)

		log.look()
		named := trimmedUsers(query, usageOwners)
		for bucket, u := range usageOwners {
			if !log.has[bucket] && !named(u) {
				t.Errorf("DELETE /admin/usage?%q answered %d and removed the usage of %q, whom it does not name", query, res.Code, u.String())
			}
		}
	})
}

// usageLog is the usage log of a site of the process's own. A remove-all trims
// every shard of the log that the zone names, and the site's zone names a
// namespace nothing else uses, so the trims of the other workers of a fuzz run
// and the specs and runs beside it do not meet.
type usageLog struct {
	p       *cephfuzz.Process
	store   *cephsite.Store
	handler http.Handler
	// has says of which buckets the last look found the record.
	has map[string]bool
}

func newUsageLog(f *testing.F, p *cephfuzz.Process) *usageLog {
	l := &usageLog{p: p}
	l.store = cephsite.New(context.Background(), cephsite.Config{Params: zoneParams(), Cleanup: f.Cleanup})
	for bucket, u := range usageOwners {
		info := meta.NewUserInfo()
		info.UserID = u
		l.store.AddUser(info)
		_, err := l.store.CreateBucket(f.Context(), op.CreateBucketParams{
			Tenant: u.Tenant, Name: bucket, Owner: meta.UserOwner(u), Placement: l.store.ZoneGroup().DefaultPlacement,
		})
		if err != nil {
			f.Fatal(err)
		}
	}
	caller := meta.NewUserInfo()
	caller.UserID, caller.Caps = meta.UserID{ID: "root"}, meta.Caps{"usage": meta.CapWrite}
	auth := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
		return &op.AuthResult{Identity: op.Identity{User: &caller, Owner: meta.UserOwner(caller.UserID), Caps: caller.Caps}}, nil
	})
	env := &op.Env{Zone: l.store, Users: l.store, Accounts: l.store, Buckets: l.store, UsageReader: l.store, Metrics: new(opfakes.FakeMetrics)}
	l.handler = admin.NewHandler(env, auth, admin.Config{Prefix: "admin"})
	return l
}

// restore writes the records that the last look missed, and all before the
// first, so that the log has every one.
func (l *usageLog) restore() {
	l.each(func(bucket, user string) {
		if !l.has[bucket] {
			l.store.AddUsage(op.UsageRecord{User: user, Owner: user, Bucket: bucket, Epoch: 1790000000})
		}
	})
	// A try that ends before its look has the next write them all.
	l.has = nil
}

// look reads which records the log has, past the gateway.
func (l *usageLog) look() {
	var mu sync.Mutex
	has := map[string]bool{}
	l.each(func(bucket, user string) {
		pool, ns, oid := l.store.UsageShard(user)
		found := slices.ContainsFunc(l.store.Site.UsageEntries(pool, ns, oid), func(en rgwcls.UsageLogEntry) bool {
			return en.Owner == user && en.Bucket == bucket
		})
		mu.Lock()
		defer mu.Unlock()
		has[bucket] = found
	})
	l.has = has
	// The site keeps a list of what the gateway sent it.
	l.store.Site.ResetCounters()
}

// each runs do for every record's bucket and user, all at once.
func (l *usageLog) each(do func(bucket, user string)) {
	var all []func()
	for bucket, u := range usageOwners {
		all = append(all, func() { do(bucket, u.String()) })
	}
	l.p.Together(all...)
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
