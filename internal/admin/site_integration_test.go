//go:build integration

package admin_test

import (
	"context"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
)

// siteFixture is a fixture whose stores are a site of the spec's own on the
// run's cluster.
type siteFixture struct {
	*fixture
	store *cephsite.Store
}

func newSiteFixture(ctx context.Context, cfg admin.Config) *siteFixture {
	GinkgoHelper()
	return openSiteFixture(ctx, cfg, cephsite.Config{Params: zoneParams()})
}

// newSiteFixtureAt is newSiteFixture for a spec that only rel can pass, which
// cephtest.On labels.
func newSiteFixtureAt(ctx context.Context, rel denc.Release, cfg admin.Config) *siteFixture {
	GinkgoHelper()
	return openSiteFixture(ctx, cfg, cephsite.Config{Params: zoneParams(), Release: &rel})
}

// newSiteFixtureWith is newSiteFixture with the zone's parameters changed by
// params.
func newSiteFixtureWith(ctx context.Context, cfg admin.Config, params func(*meta.ZoneParams)) *siteFixture {
	GinkgoHelper()
	zone := zoneParams()
	params(&zone)
	return openSiteFixture(ctx, cfg, cephsite.Config{Params: zone})
}

func openSiteFixture(ctx context.Context, cfg admin.Config, site cephsite.Config) *siteFixture {
	GinkgoHelper()
	fx := &siteFixture{fixture: newStorelessFixture(cfg), store: cephsite.New(ctx, site)}
	fx.use(fx.store)
	return fx
}

// zoneParams are the parameters of the fixture's zone.
func zoneParams() meta.ZoneParams {
	pools := meta.NewZonePlacementInfo()
	pools.StorageClasses = meta.ZoneStorageClasses{meta.StorageClassStandard: {DataPool: &meta.Pool{}}, "FOO": {}}
	return meta.ZoneParams{
		ID: "zid", Name: "z1", DomainRoot: meta.ParsePool("z1.rgw.meta:root"),
		PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": pools},
	}
}

// use stores the two users in s and has fx's requests reach it.
func (fx *fixture) use(s *cephsite.Store) {
	GinkgoHelper()
	for _, u := range []struct{ id, caps string }{
		{"admin", "info=read;zone=read;users=*;buckets=*;usage=read;metadata=*;accounts=*"},
		{"nocaps", ""},
	} {
		info := meta.NewUserInfo()
		info.UserID = meta.UserID{ID: u.id}
		if u.caps != "" {
			Expect(info.Caps.AddString(u.caps)).To(Succeed())
		}
		s.AddUser(info)
	}
	fx.users = s
	fx.env.Zone, fx.env.Users, fx.env.Accounts, fx.env.Buckets = s, s, s, s
	fx.env.Objects, fx.env.Multipart, fx.env.Stats, fx.env.BucketAdmin = s, s, s, s
	fx.env.Metadata, fx.env.Usage, fx.env.Realms = s, s, s
}

// atOnce runs steps that need nothing of one another side by side, since a
// cluster answers each of their writes after a wait.
func atOnce(steps ...func()) {
	var wg sync.WaitGroup
	for _, step := range steps {
		wg.Go(func() {
			defer GinkgoRecover()
			step()
		})
	}
	wg.Wait()
}
