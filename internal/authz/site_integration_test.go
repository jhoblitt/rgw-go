//go:build integration

package authz_test

import (
	"context"
	"net/http"
	"net/url"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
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

// removedUnder is alice's delete of key, which names a version, from a bucket
// of hers that is removed once the request has loaded it with policy: the check
// a DeleteObject makes, and the one a DeleteObjects makes, whose answers must
// be one. The stat of such a version fails with NoSuchKey, since the bucket's
// index, which the driver looks a missing version up in, is gone.
func (f *fixture) removedUnder(key meta.ObjKey, policyText string) (verify func() error) {
	GinkgoHelper()
	alice := alice()
	f.bucket("removed", userOwner("", "alice"), aclAttr(ownerACL(userOwner("", "alice"))))
	f.update("", "removed", func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
	f.setPolicy("removed", policyText)
	single, multi := f.req(alice, "removed", ""), f.req(alice, "removed", "")
	single.Method, single.Object, single.Query = http.MethodDelete, key, url.Values{"versionId": {key.Instance}}
	multi.Method, multi.Query = http.MethodPost, url.Values{"delete": {""}}
	Expect(f.site().DeleteBucket(f.ctx, single.BucketRec)).To(Succeed())
	Expect(f.store.StatObject(f.ctx, single.BucketRec, key)).Error().To(MatchError(op.ErrNoSuchKey))
	return func() error {
		GinkgoHelper()
		err := f.eval.VerifyBucket(f.ctx, single, policy.S3DeleteObjectVersion, acl.PermWrite)
		perKey := f.eval.VerifyBucketIn(f.ctx, multi, policy.S3DeleteObjectVersion, acl.PermWrite, multi.BucketRec, key)
		// ErrorCode answers nil with a failed read's code.
		Expect(perKey == nil).To(Equal(err == nil), "a DeleteObjects' check: %v", perKey)
		Expect(op.ErrorCode(perKey)).To(Equal(op.ErrorCode(err)), "a DeleteObjects' check")
		return err
	}
}

// inData matches what is sent to the pool that holds the heads of priv's
// objects, whatever the key.
func (f *fixture) inData() cephtap.Match {
	GinkgoHelper()
	store := f.site()
	pool, ns, _ := store.Head(f.record("", "priv"), meta.ObjKey{})
	return cephtap.In(store.Site.Place(pool, ns))
}
