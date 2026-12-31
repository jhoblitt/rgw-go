//go:build integration

package authz_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a bucket policy conditioned on aws:userid", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		var f *fixture
		get := func(ctx SpecContext, who op.Identity) int {
			if who.Account != nil {
				// An account's requester needs its own policy to allow too.
				who = withUserPolicy(who, allowGet)
			}
			return serve(ctx, handlerAs(f, func() op.Identity { return who }), http.MethodGet, "/:polbkt/o", "")
		}
		under := func(effect, cond string) string {
			return stmt(effect, `"*"`, "s3:GetObject", "arn:aws:s3:::polbkt/*", cond)
		}

		It("refuses and grants each requester by its id, on "+rel.String(), cephtest.On(rel), func(ctx SpecContext) {
			f = newSiteFixture(ctx, rel)
			for _, named := range idRequesters() {
				cond := `{"StringEquals": {"aws:userid": "` + named.id + `"}}`
				granting := `{"StringEquals": {"aws:userid": "` + named.abroad() + `"}}`
				for _, who := range idRequesters() {
					allowed, denied := 403, 200
					if who.id == named.id {
						allowed, denied = 200, 403
					}
					f.setPolicy("polbkt", doc(under("Allow", ""), under("Deny", cond)))
					Expect(get(ctx, who.as())).To(Equal(denied), "%s, under a Deny of %s", who.name, named.id)
					f.setPolicy("polbkt", doc(under("Allow", granting)))
					Expect(get(ctx, who.as())).To(Equal(allowed), "%s, under an Allow of %s", who.name, named.abroad())
				}
			}
			for _, operator := range []string{"Null", "StringNotLike"} {
				value := map[string]string{"Null": "true", "StringNotLike": "*"}[operator]
				f.setPolicy("polbkt", doc(under("Allow", ""), under("Deny", `{"`+operator+`": {"aws:userid": "`+value+`"}}`)))
				for _, who := range idRequesters() {
					Expect(get(ctx, who.as())).To(Equal(200), "%s, under a Deny of %s %s", who.name, operator, value)
				}
			}
		})

		It("tells users of one id in several tenants apart, on "+rel.String(), cephtest.On(rel), func(ctx SpecContext) {
			f = newSiteFixture(ctx, rel)
			for tenant := range usersNamedBob() {
				f.site().AddUser(meta.UserInfo{UserID: meta.UserID{Tenant: tenant, ID: "keeper"}, DisplayName: "keeper", OpMask: op.OpTypeAll})
			}
			for tenant, bucket := range sharedUserIDs(f) {
				read := func(who op.Identity, cond, deny string, hdr ...string) int {
					GinkgoHelper()
					statements := []string{stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::*", cond)}
					if deny != "" {
						statements = append(statements, stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::*", deny))
					}
					f.setAttr(tenant, "shared", attrIAMPolicy, []byte(doc(statements...)))
					return serve(ctx, handlerAs(f, func() op.Identity { return who }), http.MethodGet, "/"+bucket+"/o", "", hdr...)
				}
				for from, who := range usersNamedBob() {
					for _, c := range sharedUserIDCases() {
						want := 403
						if only, some := c.grants[tenant]; some && only == from {
							want = 200
						}
						Expect(read(who, `{"`+c.operators("StringEquals")[0]+`": {"aws:userid": "`+c.listed()+`"}}`, "")).To(Equal(want), "%q's bob, %q's bucket, %s", from, tenant, c.value)
						Expect(read(who, `{"StringEquals": {"aws:Referer": "${aws:userid}"}}`, "", "Referer", c.value)).To(Equal(want), "%q's bob, %q's bucket, a Referer of %s", from, tenant, c.value)
					}
					own := `{"StringNotLike": {"aws:userid": ["bob", "` + from + `?bob"]}}`
					Expect(read(who, "", own)).To(Equal(200), "%q's bob, %q's bucket, a Deny of the others", from, tenant)
					Expect(read(who, "", `{"StringNotEquals": {"aws:userid": "nobody"}}`)).To(Equal(403), "%q's bob, %q's bucket, a Deny of all but nobody", from, tenant)
					if from != tenant {
						Expect(read(who, "", `{"StringNotEquals": {"aws:userid": "bob"}}`)).To(Equal(403), "%q's bob, %q's bucket, a Deny of all but bob", from, tenant)
					}
				}
			}
		})

		It("restricts a grant to every anonymous request as a public one, on "+rel.String(), cephtest.On(rel), func(ctx SpecContext) {
			f = newSiteFixture(ctx, rel)
			for _, key := range []string{"aws:userid", "aws:UserId"} {
				f.setPolicy("polbkt", doc(under("Allow", `{"StringEquals": {"`+key+`": ["anonymous", "bob"]}}`), allowBob))
				f.setAttr("", "polbkt", attrPublicAccess, pabAttr(acl.PublicAccessBlock{BlockPublicPolicy: true}))
				granted := 200
				if key != "aws:userid" {
					// radosgw finds no key under another case.
					granted = 403
				}
				Expect(get(ctx, op.Anonymous())).To(Equal(granted), "%s, under a block of new policies alone", key)
				Expect(get(ctx, bob())).To(Equal(200), "%s, bob", key)
				f.setAttr("", "polbkt", attrPublicAccess, pabAttr(acl.PublicAccessBlock{RestrictPublicBuckets: true}))
				Expect(get(ctx, op.Anonymous())).To(Equal(403), "%s, an anonymous request, restricted", key)
				Expect(get(ctx, bob())).To(Equal(403), "%s, bob, restricted", key)
			}
		})
	}
})
