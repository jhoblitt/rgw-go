package s3_test

import (
	"context"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/memstore"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// testStore is what a spec seeds and reads, and what the handler under test
// works on: a *cephsite.Store, a site of the spec's own on a real cluster, for
// a spec that make check-cluster runs, and a *memstore.Store for any other.
type testStore interface {
	op.ZoneInfo
	op.UserStore
	op.AccountStore
	op.BucketStore
	op.BucketAdminStore
	op.ObjectStore
	op.MultipartStore
	op.StatsStore
	op.UsageLogger
	op.MetadataStore

	AddUser(info meta.UserInfo) *op.UserRecord
	AddAccount(info meta.AccountInfo) *op.AccountRecord
	Usage() []op.UsageEntry
}

// storeConfig says what store a spec needs.
type storeConfig struct {
	// Release is the cluster's, so a spec that names one release carries
	// that release's label.
	Release   denc.Release
	ZoneGroup meta.ZoneGroup
	Period    meta.Period
	Params    meta.ZoneParams
	// Now is the store's clock; nil is the real one.
	Now func() time.Time
}

// newSite is newStore on a real cluster. Only the integration build, which
// alone has specs for one, sets it.
var newSite func(ctx context.Context, cfg storeConfig) testStore

// newStore is an empty store, of the kind the running spec's labels call for.
func newStore(ctx context.Context, cfg storeConfig) testStore {
	GinkgoHelper()
	if slices.Contains(CurrentSpecReport().Labels(), checkrun.Label) {
		return newSite(ctx, cfg)
	}
	return memstore.New(memstore.Config{Release: cfg.Release, ZoneGroup: cfg.ZoneGroup, Period: cfg.Period, Now: cfg.Now})
}

// at is a clock that stands at t.
func at(t time.Time) func() time.Time { return func() time.Time { return t } }
