package authz_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// Three tenants, two of whose names differ only in case, each hold a bucket
// named b (docs/differences.md, "A statement matches an ARN's account by the
// comparison that grants less").
var _ = Describe("an ARN's account in another case than the resource's tenant", func() {
	const own, otherCase, other = "Acme", "acme", "other"

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			var f *fixture

			// served are the tenants whose b/o id may read.
			served := func(id op.Identity) []string {
				GinkgoHelper()
				var ts []string
				for _, t := range []string{own, otherCase, other} {
					err := f.getObject(id, t+":b", "o")
					if err == nil {
						ts = append(ts, t)
						continue
					}
					Expect(err).To(MatchError(op.ErrAccessDenied), "tenant %s", t)
				}
				return ts
			}

			buckets := func(ownerOf func(tenant string) meta.Owner, public bool) {
				GinkgoHelper()
				for _, t := range []string{own, otherCase, other} {
					o := ownerOf(t)
					p := ownerACL(o)
					if public {
						p = publicRead(o)
					}
					f.tenantBucket(t, "b", o, aclAttr(p))
					f.tenantObject(t, "b", "o", aclAttr(p), nil)
				}
			}
			tenantOwner := func(t string) meta.Owner { return userOwner(t, "owner") }

			statement := func(effect, principal, element, resource string) string {
				return doc(`{"Effect": "` + effect + `", ` + principal + `"Action": "s3:GetObject", "` + element + `": "` + resource + `"}`)
			}

			BeforeEach(func() { f = newLoadedFixture(rel) })

			// The objects are private for an Allow, so that it alone grants, and
			// public for a Deny, so that it alone refuses.
			DescribeTable("an identity policy of a tenant's user",
				func(effect, element string, want ...string) {
					buckets(tenantOwner, effect == "Deny")
					id := withUserPolicy(userIdentity(own, "dana"), statement(effect, "", element, "arn:aws:s3:::b/*"))
					Expect(served(id)).To(Equal(want))
				},
				Entry("an Allow's Resource grants the user's tenant alone", "Allow", "Resource", own),
				Entry("an Allow's NotResource grants neither case", "Allow", "NotResource", other),
				Entry("a Deny's Resource refuses both cases", "Deny", "Resource", other),
				Entry("a Deny's NotResource excepts the user's tenant alone", "Deny", "NotResource", own),
			)

			// Within the account a policy must allow, so a Deny stands beside an
			// Allow of every resource.
			DescribeTable("an identity policy of an account's user, whose Resource may name any tenant",
				func(effect, element string, want ...string) {
					buckets(func(string) meta.Owner { return meta.AccountOwner(ownAcct) }, false)
					id := accountIdentity(ownAcct, "dana", meta.IdentityRGW)
					policies := map[string]string{"p": statement(effect, "", element, "arn:aws:s3::Acme:b/*")}
					if effect == "Deny" {
						policies["all"] = allowGet
					}
					id.Attrs = map[string][]byte{attrUserPolicy: encodeUserPolicies(policies)}
					Expect(served(id)).To(Equal(want))
				},
				Entry("an Allow's Resource", "Allow", "Resource", own),
				Entry("an Allow's NotResource", "Allow", "NotResource", other),
				Entry("a Deny's Resource", "Deny", "Resource", other),
				Entry("a Deny's NotResource", "Deny", "NotResource", own),
			)

			// A bucket's policy names its own tenant's resources alone, and is
			// evaluated on that bucket alone, so its account always equals the
			// resource's.
			DescribeTable("a bucket policy, on the bucket it is stored on",
				func(effect, element string, granted bool) {
					buckets(tenantOwner, effect == "Deny")
					f.setAttr(own, "b", attrIAMPolicy, []byte(statement(effect, `"Principal": "*", `, element, "arn:aws:s3:::b/*")))
					want := []string{own}
					if !granted {
						want = nil
					}
					if effect == "Deny" {
						want = append(want, otherCase, other)
					}
					Expect(served(userIdentity(other, "erin"))).To(Equal(want))
				},
				Entry("an Allow's Resource grants", "Allow", "Resource", true),
				Entry("an Allow's NotResource grants nothing", "Allow", "NotResource", false),
				Entry("a Deny's Resource refuses", "Deny", "Resource", false),
				Entry("a Deny's NotResource refuses nothing", "Deny", "NotResource", true),
			)

			// radosgw compares a principal's tenant exactly, as the names are, so
			// a principal's one reading holds in every position. Tentacle refuses
			// an Allow with NotPrincipal at parse.
			It("reads a principal's tenant exactly, in an Allow and in a Deny", func() {
				readers := func(effect, element, principal string) (ts []string) {
					GinkgoHelper()
					f = newLoadedFixture(rel)
					buckets(tenantOwner, effect == "Deny")
					f.setAttr(other, "b", attrIAMPolicy, []byte(statement(effect,
						`"`+element+`": {"AWS": "arn:aws:iam::Acme:`+principal+`"}, `, "Resource", "arn:aws:s3:::b/*")))
					for _, t := range []string{own, otherCase} {
						if f.getObject(userIdentity(t, "dana"), other+":b", "o") == nil {
							ts = append(ts, t)
						}
					}
					return ts
				}
				for _, p := range []string{"user/dana", "root"} {
					Expect(readers("Allow", "Principal", p)).To(Equal([]string{own}), "Allow Principal %s", p)
					Expect(readers("Deny", "Principal", p)).To(Equal([]string{otherCase}), "Deny Principal %s", p)
					Expect(readers("Deny", "NotPrincipal", p)).To(Equal([]string{own}), "Deny NotPrincipal %s", p)
					if rel == denc.Squid {
						Expect(readers("Allow", "NotPrincipal", p)).To(Equal([]string{otherCase}), "Allow NotPrincipal %s", p)
					}
				}
			})
		})
	}
})
