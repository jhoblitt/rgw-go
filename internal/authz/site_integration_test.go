//go:build integration

package authz_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// newSiteFixture is the fixture in a site of the spec's own on the run's
// cluster, with an evaluator for the release r, whose label the spec carries.
// The buckets' owners are stored too: a write reads its bucket's owner for the
// quota.
func newSiteFixture(ctx context.Context, r denc.Release) *fixture {
	GinkgoHelper()
	return newSiteFixtureWith(ctx, r, cephsite.Config{})
}

// newSiteFixtureWith is newSiteFixture in the site cfg describes.
func newSiteFixtureWith(ctx context.Context, r denc.Release, cfg cephsite.Config) *fixture {
	GinkgoHelper()
	Expect(cephlink.Release()).To(Equal(r), "a spec of one release carries its label")
	store := cephsite.New(ctx, cfg)
	f := &fixture{store: store, env: &op.Env{Zone: store, Buckets: store, Objects: store}}
	user := func(id meta.UserID) func() {
		return func() { store.AddUser(meta.UserInfo{UserID: id, DisplayName: id.ID, OpMask: op.OpTypeAll}) }
	}
	account := func(id, name string) func() {
		return func() { store.AddAccount(meta.AccountInfo{ID: id, Name: name}) }
	}
	f.atOnce(
		user(meta.UserID{ID: "alice"}), user(meta.UserID{ID: "bob"}), user(meta.UserID{Tenant: "t2", ID: "carol"}),
		account(ownAcct, "own"), account(otherAcct, "other"),
	)
	f.seed(r)
	return f
}

// site is the store newSiteFixture gave f.
func (f *fixture) site() *cephsite.Store {
	GinkgoHelper()
	store, ok := f.store.(*cephsite.Store)
	Expect(ok).To(BeTrue())
	return store
}

// inData matches what is sent to the pool that holds the heads of priv's
// objects, whatever the key.
func (f *fixture) inData() cephtap.Match {
	GinkgoHelper()
	store := f.site()
	pool, ns, _ := store.Head(f.record("", "priv"), meta.ObjKey{})
	return cephtap.In(store.Site.Place(pool, ns))
}
