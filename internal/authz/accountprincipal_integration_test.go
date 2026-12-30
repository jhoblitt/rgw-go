//go:build integration

package authz_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// Every check that takes a bucket's policy asks the same, a copy's source and
// each key of a DeleteObjects among them.
var _ = Describe("requests under a bucket policy that allows the account or the tenant", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It("need an identity policy too, on "+rel.String(), cephtest.On(rel), func(ctx SpecContext) {
			f := newSiteFixture(ctx, rel)
			who := accountIdentity(ownAcct, "u1", meta.IdentityRGW)
			h := handlerAs(f, func() op.Identity { return who })
			account := awsPrincipal("arn:aws:iam::" + ownAcct + ":root")
			// writes lets the user write its copies, and nothing else.
			writes := stmt("Allow", "", "s3:PutObject", "arn:aws:s3:::acctbkt/*", "")
			all := stmt("Allow", "", "s3:*", "*", "")
			allowAccount := doc(stmt("Allow", account, "s3:*", "arn:aws:s3:::acctbkt*", ""))
			allowUser := stmt("Allow", awsPrincipal("arn:aws:iam::"+ownAcct+":user/u1"), "s3:*", "arn:aws:s3:::acctbkt*", "")
			remove := func() string {
				return serveRec(ctx, h, http.MethodPost, "/acctbkt?delete", "<Delete><Object><Key>gone</Key></Object></Delete>").Body.String()
			}
			for _, c := range []struct {
				name, bucket, identity string
				granted                bool
			}{
				{"the account alone", allowAccount, doc(writes), false},
				{"the account, and the user's own policy", allowAccount, doc(all), true},
				{"the account, then the user", doc(stmt("Allow", account, "s3:*", "arn:aws:s3:::acctbkt*", ""), allowUser), doc(writes), true},
				{"the user, then the account", doc(allowUser, stmt("Allow", account, "s3:*", "arn:aws:s3:::acctbkt*", "")), doc(writes), true},
			} {
				who = withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), c.identity)
				f.setPolicy("acctbkt", c.bucket)
				want, deleted := 403, "<Error><Key>gone</Key>"
				if c.granted {
					want, deleted = 200, "<Deleted><Key>gone</Key>"
				}
				Expect(serve(ctx, h, http.MethodGet, "/acctbkt/o", "")).To(Equal(want), "%s, a GetObject", c.name)
				Expect(serve(ctx, h, http.MethodGet, "/acctbkt", "")).To(Equal(want), "%s, a ListObjects", c.name)
				Expect(serve(ctx, h, http.MethodPut, "/acctbkt/copy", "", "X-Amz-Copy-Source", "/acctbkt/o")).To(Equal(want), "%s, a copy's source", c.name)
				Expect(serve(ctx, h, http.MethodPut, "/acctbkt/new", "x")).To(Equal(200), "%s, a PutObject", c.name)
				Expect(remove()).To(ContainSubstring(deleted), "%s, a DeleteObjects", c.name)
			}
		})

		It("let a plain user in by the user or the ACL alone, on "+rel.String(), cephtest.On(rel), func(ctx SpecContext) {
			f := newSiteFixture(ctx, rel)
			tenant := stmt("Allow", awsPrincipal("arn:aws:iam:::root"), "s3:GetObject", "arn:aws:s3:::*", "")
			get := func(id op.Identity, target string) int {
				return serve(ctx, handlerAs(f, func() op.Identity { return id }), http.MethodGet, target, "")
			}
			f.setPolicy("priv", doc(tenant))
			Expect(get(bob(), "/priv/o")).To(Equal(403), "bob, through the tenant")
			Expect(get(op.Anonymous(), "/priv/o")).To(Equal(403), "an anonymous request, through the tenant")
			Expect(get(bob(), "/priv/shared")).To(Equal(200), "bob, by the object's ACL")
			Expect(get(alice(), "/priv/o")).To(Equal(200), "the owner")
			Expect(get(withUserPolicy(bob(), allowGet), "/priv/o")).To(Equal(200), "bob, whose own policy allows")
			f.setPolicy("priv", doc(tenant, stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::*", "")))
			Expect(get(bob(), "/priv/o")).To(Equal(200), "bob, whom the policy names")
		})
	}
})
