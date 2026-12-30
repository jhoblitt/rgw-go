package authz_test

import (
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// idRequester is a kind of requester and the aws:userid it has.
type idRequester struct {
	name, id string
	as       func() op.Identity
}

// abroad is the aws:userid an Allow in the policy of a default tenant's bucket
// reads.
func (r idRequester) abroad() string {
	if t := r.as().User.UserID.Tenant; t != "" {
		return t + "$" + r.id
	}
	return r.id
}

func idRequesters() []idRequester {
	return []idRequester{
		{"an anonymous request", "anonymous", op.Anonymous},
		{"a user", "bob", bob},
		{"a tenant's user", "carol", carol},
		{"a subuser", "bob", func() op.Identity {
			i := bob()
			i.SubUser = "app"
			return i
		}},
		{"an account's user", "u1", func() op.Identity { return accountIdentity(ownAcct, "u1", meta.IdentityRGW) }},
		{"an account's root user", ownAcct, func() op.Identity { return accountIdentity(ownAcct, "r1", meta.IdentityRoot) }},
	}
}

// Ceph sets the key for every local user from v21.2.0
// (https://github.com/ceph/ceph/blob/v21.2.0/src/rgw/rgw_auth.cc#L1189-L1193),
// and before for a role session alone.
//
// These judge a policy of the requester's own, which reads the environment as
// BuildEnv builds it; the specs of a bucket's follow.
var _ = Describe("a policy conditioned on aws:userid", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		judge := func(who op.Identity, cond string, hdr ...string) effectAnswers {
			GinkgoHelper()
			r := envRequest("GET", "b", "k", "", hdr...)
			r.Identity = who
			env, res := authz.BuildEnv(envConfig(rel), r, policy.S3GetObject), policy.ObjectARN("", "b", "k")
			eval := func(effect string) policy.Effect {
				p, err := policy.Parse(doc(stmt(effect, `"*"`, "s3:GetObject", "arn:aws:s3:::*", cond)), policy.ParseOptions{Release: rel})
				Expect(err).NotTo(HaveOccurred())
				return p.Eval(env, nil, policy.S3GetObject, &res, policy.SemanticsFor(rel))
			}
			return effectAnswers{allow: eval("Allow") == policy.Allow, deny: eval("Deny") == policy.Deny}
		}

		DescribeTable("reads the requester's id, on "+rel.String(),
			// own is the answer to a condition whose value, ID, is the
			// requester's id, and other to one whose value is another's.
			func(operator, value string, own, other effectAnswers) {
				for _, who := range idRequesters() {
					for id, want := range map[string]effectAnswers{who.id: own, "nobody": other} {
						cond := `{"` + operator + `": {"aws:userid": "` + strings.ReplaceAll(value, "ID", id) + `"}}`
						Expect(judge(who.as(), cond)).To(Equal(want), "%s, %s", who.name, cond)
					}
				}
			},
			Entry("StringEquals", "StringEquals", "ID", bothHold, noneHolds),
			Entry("StringEqualsIfExists", "StringEqualsIfExists", "ID", bothHold, noneHolds),
			Entry("StringEqualsIgnoreCase", "StringEqualsIgnoreCase", "ID", bothHold, noneHolds),
			Entry("StringLike", "StringLike", "ID*", bothHold, noneHolds),
			Entry("ForAnyValue:StringEquals", "ForAnyValue:StringEquals", "ID", bothHold, noneHolds),
			Entry("ForAllValues:StringEquals", "ForAllValues:StringEquals", "ID", bothHold, noneHolds),
			Entry("Null false", "Null", "false", bothHold, bothHold),
			Entry("Null true", "Null", "true", noneHolds, noneHolds),
		)

		It("reads a negated operator over the id, on "+rel.String(), func() {
			for _, who := range idRequesters() {
				for _, operator := range []string{"StringNotEquals", "StringNotEqualsIfExists", "StringNotEqualsIgnoreCase", "StringNotLike"} {
					own := noneHolds
					if who.as().User.UserID.Tenant != "" {
						// Another tenant may have a user of that id.
						own = effectAnswers{deny: true}
					}
					Expect(judge(who.as(), `{"`+operator+`": {"aws:userid": "`+who.id+`"}}`)).To(Equal(own), "%s, %s of its own", who.name, operator)
					Expect(judge(who.as(), `{"`+operator+`": {"aws:userid": "nobody"}}`)).To(Equal(bothHold), "%s, %s of another", who.name, operator)
				}
			}
		})

		It("reads the id as a variable, and the key in another case in a Deny, on "+rel.String(), func() {
			for _, who := range idRequesters() {
				Expect(judge(who.as(), `{"StringEquals": {"aws:Referer": "${aws:userid}"}}`, "Referer", who.id)).To(Equal(bothHold), who.name)
				Expect(judge(who.as(), `{"StringEquals": {"aws:Referer": "${aws:userid}"}}`, "Referer", "nobody")).To(Equal(noneHolds), who.name)
				Expect(judge(who.as(), `{"StringEquals": {"AWS:UserId": "`+who.id+`"}}`)).To(Equal(effectAnswers{deny: true}), who.name)
			}
		})

		It("tells a tenant's user from another's of the same id in a Deny, on "+rel.String(), func() {
			tenanted, plain := userIdentity("t2", "bob"), bob()
			for _, c := range []struct {
				cond            string
				tenanted, plain effectAnswers
			}{
				{`{"StringNotEquals": {"aws:userid": "bob"}}`, effectAnswers{deny: true}, noneHolds},
				{`{"StringNotEquals": {"aws:userid": ["bob", "t2$bob"]}}`, noneHolds, noneHolds},
				{`{"StringEquals": {"aws:userid": "t2$bob"}}`, effectAnswers{deny: true}, noneHolds},
				{`{"StringEquals": {"aws:userid": "bob"}}`, bothHold, bothHold},
			} {
				Expect(judge(tenanted, c.cond)).To(Equal(c.tenanted), "t2's bob, %s", c.cond)
				Expect(judge(plain, c.cond)).To(Equal(c.plain), "bob, %s", c.cond)
			}
		})

		It("stands beside the anonymous caller's other keys, on "+rel.String(), func() {
			for cond, want := range map[string]effectAnswers{
				`{"StringEquals": {"aws:userid": "anonymous", "aws:PrincipalType": "Anonymous"}}`: {deny: true},
				`{"StringEquals": {"aws:userid": "anonymous"}, "Null": {"aws:username": "true"}}`: {deny: true},
				`{"StringEquals": {"aws:userid": "bob", "aws:PrincipalType": "Anonymous"}}`:       noneHolds,
			} {
				Expect(judge(op.Anonymous(), cond)).To(Equal(want), cond)
				Expect(judge(bob(), cond)).To(Equal(noneHolds), cond)
			}
		})
	}
})

// usersNamedBob are three users of one id, by tenant.
func usersNamedBob() map[string]op.Identity {
	return map[string]op.Identity{"": bob(), "t2": userIdentity("t2", "bob"), "t3": userIdentity("t3", "bob")}
}

// sharedUserIDs seeds f with a bucket of each of three tenants, and returns the
// target of an object in each.
func sharedUserIDs(f *fixture) map[string]string {
	GinkgoHelper()
	for _, tenant := range []string{"", "t2", "t3"} {
		owner := userOwner(tenant, "keeper")
		f.tenantBucket(tenant, "shared", owner, aclAttr(ownerACL(owner)))
		f.tenantObject(tenant, "shared", "o", aclAttr(ownerACL(owner)), nil)
	}
	return map[string]string{"": ":shared", "t2": "t2:shared", "t3": "t3:shared"}
}

// sharedUserID is a condition on the key and the tenants whose bob an Allow of it
// grants on a bucket of each tenant.
type sharedUserID struct {
	value  string
	grants map[string]string
}

// listed is c's value as a policy lists it. One that begins with "$" is no value
// radosgw's parser takes, and "?" is the pattern for any one character.
func (c sharedUserID) listed() string {
	if strings.HasPrefix(c.value, "$") {
		return "?" + c.value[1:]
	}
	return c.value
}

// operators are those of all that can compare c's listed value.
func (c sharedUserID) operators(all ...string) []string {
	if c.listed() != c.value {
		return []string{"StringLike"}
	}
	return all
}

func sharedUserIDCases() []sharedUserID {
	return []sharedUserID{
		{"bob", map[string]string{"": "", "t2": "t2", "t3": "t3"}},
		{"$bob", map[string]string{"t2": "", "t3": ""}},
		{"t2$bob", map[string]string{"": "t2", "t3": "t2"}},
		{"t3$bob", map[string]string{"": "t3", "t2": "t3"}},
	}
}

// Amazon S3's aws:userid is unique to one principal, and the bare id of v21.2.0 is
// not: two tenants may each have a user bob.
var _ = Describe("a bucket policy that names one of several users of one id by aws:userid", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			var (
				f       *fixture
				targets map[string]string
			)
			BeforeEach(func() {
				f = newLoadedFixture(rel)
				targets = sharedUserIDs(f)
			})
			// granted is whether who reads the object of tenant's bucket under a
			// policy of statements.
			granted := func(who op.Identity, tenant, statements string, hdr ...string) bool {
				GinkgoHelper()
				f.setAttr(tenant, "shared", attrIAMPolicy, []byte(statements))
				err := f.getObject(who, targets[tenant], "o", hdr...)
				if err != nil {
					Expect(err).To(MatchError(op.ErrAccessDenied))
				}
				return err == nil
			}
			allow := func(cond string) string { return doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::*", cond)) }
			denyBeside := func(cond string) string {
				return doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::*", ""), stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::*", cond))
			}

			It("grants one user at most by an Allow, whichever bucket it is", func() {
				for _, c := range sharedUserIDCases() {
					for tenant := range targets {
						only, some := c.grants[tenant]
						for from, who := range usersNamedBob() {
							want := some && from == only
							for _, operator := range c.operators("StringEquals", "StringEqualsIfExists", "StringEqualsIgnoreCase", "StringLike", "ForAnyValue:StringEquals", "ForAllValues:StringEquals") {
								cond := `{"` + operator + `": {"aws:userid": "` + c.listed() + `"}}`
								Expect(granted(who, tenant, allow(cond))).To(Equal(want), "%q's bob, %q's bucket, %s", from, tenant, cond)
							}
							variable := `{"StringEquals": {"aws:Referer": "${aws:userid}"}}`
							Expect(granted(who, tenant, allow(variable), "Referer", c.value)).To(Equal(want), "%q's bob, %q's bucket, a Referer of %s", from, tenant, c.value)
							Expect(granted(who, tenant, allow(`{"StringLike": {"AWS:UserId": "`+c.listed()+`"}}`))).To(BeFalse(), "the key in another case")
						}
					}
				}
			})

			It("refuses by a Deny whom either form of the id names", func() {
				for tenant := range targets {
					for from, who := range usersNamedBob() {
						what := []any{"%q's bob, %q's bucket", from, tenant}
						Expect(granted(who, tenant, denyBeside(`{"StringEquals": {"aws:userid": "bob"}}`))).To(BeFalse(), what...)
						Expect(granted(who, tenant, denyBeside(`{"StringEquals": {"aws:Referer": "${aws:userid}"}}`), "Referer", "bob")).To(BeFalse(), what...)
						Expect(granted(who, tenant, denyBeside(`{"StringLike": {"aws:userid": "`+from+`?bob"}}`))).To(Equal(from == "" && tenant == ""), what...)
						Expect(granted(who, tenant, denyBeside(`{"StringEquals": {"aws:userid": "t4$bob"}}`))).To(BeTrue(), what...)
						// The default tenant's bob has one form in a bucket of its own.
						Expect(granted(who, tenant, denyBeside(`{"StringNotEquals": {"aws:userid": "bob"}}`))).To(Equal(from == "" && tenant == ""), what...)
						Expect(granted(who, tenant, denyBeside(`{"StringNotLike": {"aws:userid": "`+from+`?bob"}}`))).To(BeFalse(), what...)
						Expect(granted(who, tenant, denyBeside(`{"StringNotLike": {"aws:userid": ["bob", "`+from+`?bob"]}}`))).To(BeTrue(), what...)
					}
				}
			})

			It("holds in no Allow for a user no form tells from another", func() {
				named := func(u meta.UserID) op.Identity {
					i := userIdentity(u.Tenant, u.ID)
					i.User.UserID = u
					return i
				}
				for _, who := range []op.Identity{
					named(meta.UserID{ID: "t2$bob"}),
					named(meta.UserID{Tenant: "t2", ID: "a$b"}),
					named(meta.UserID{Tenant: "t2$a", ID: "b"}),
					named(meta.UserID{Tenant: "t2", NS: "a", ID: "b"}),
					named(meta.UserID{Tenant: "t2", ID: ownAcct}),
					named(meta.UserID{Tenant: "t2", ID: "anonymous"}),
				} {
					id := who.User.UserID.ID
					for tenant := range targets {
						for _, cond := range []string{
							`{"StringLike": {"aws:userid": ["` + id + `", "` + who.User.UserID.Tenant + `?` + id + `", "?` + id + `"]}}`,
							`{"StringLike": {"aws:userid": "*"}}`,
							`{"StringEqualsIfExists": {"aws:userid": "nobody"}}`,
							`{"ForAllValues:StringEquals": {"aws:userid": "nobody"}}`,
							`{"StringNotEquals": {"aws:userid": "nobody"}}`,
							`{"Null": {"aws:userid": "true"}}`,
							`{"Null": {"aws:userid": "false"}}`,
							`{"StringEquals": {"aws:Referer": "${aws:userid}"}}`,
						} {
							Expect(granted(who, tenant, allow(cond), "Referer", id)).To(BeFalse(), "%s, %q's bucket, %s", who.User.UserID, tenant, cond)
						}
						Expect(granted(who, tenant, allow(""))).To(BeTrue(), "%s, %q's bucket, no condition", who.User.UserID, tenant)
						Expect(granted(who, tenant, denyBeside(`{"StringEquals": {"aws:userid": "`+id+`"}}`))).To(BeFalse(), "%s, %q's bucket, a Deny", who.User.UserID, tenant)
					}
				}
			})

			It("reads one value on every tenant's bucket for an anonymous request and an account's root user", func() {
				root := accountIdentity(ownAcct, "r1", meta.IdentityRoot)
				for tenant := range targets {
					for value, who := range map[string]op.Identity{"anonymous": op.Anonymous(), ownAcct: root} {
						Expect(granted(who, tenant, allow(`{"StringEquals": {"aws:userid": "`+value+`"}}`))).To(BeTrue(), "%s, %q's bucket", value, tenant)
						Expect(granted(who, tenant, allow(`{"StringLike": {"aws:userid": "?`+value+`"}}`))).To(BeFalse(), "%s, %q's bucket", value, tenant)
						Expect(granted(who, tenant, denyBeside(`{"StringEquals": {"aws:userid": "`+value+`"}}`))).To(BeFalse(), "%s, %q's bucket", value, tenant)
					}
				}
			})

			It("reads the default tenant's user anonymous, signed, as a request without credentials", func() {
				who := userIdentity("", op.AnonymousUserID)
				for tenant := range targets {
					Expect(granted(who, tenant, allow(`{"StringEquals": {"aws:userid": "anonymous"}}`))).To(BeTrue(), "%q's bucket", tenant)
					Expect(granted(who, tenant, allow(`{"StringLike": {"aws:userid": "?anonymous"}}`))).To(BeFalse(), "%q's bucket", tenant)
					Expect(granted(who, tenant, denyBeside(`{"StringEquals": {"aws:userid": "anonymous"}}`))).To(BeFalse(), "%q's bucket", tenant)
				}
			})

			It("reads the id a copy's source gives the requester, whatever bucket the copy is to", func() {
				for _, c := range sharedUserIDCases() {
					for tenant := range targets {
						only, some := c.grants[tenant]
						source := f.record(tenant, "shared")
						source.Attrs[attrIAMPolicy] = []byte(allow(`{"StringLike": {"aws:userid": "` + c.listed() + `"}}`))
						for from, who := range usersNamedBob() {
							for to := range targets {
								r := f.req(who, targets[to], "copy", "X-Amz-Copy-Source", "shared/o")
								r.Method = http.MethodPut
								err := f.eval.VerifyObjectIn(f.ctx, r, policy.S3GetObject, acl.PermRead, source, f.state(source, "o"))
								what := []any{"%q's bob, from %q's bucket to %q's, %s", from, tenant, to, c.listed()}
								if some && from == only {
									Expect(err).NotTo(HaveOccurred(), what...)
								} else {
									Expect(err).To(MatchError(op.ErrAccessDenied), what...)
								}
							}
						}
					}
				}
			})

			It("reads the bare id in the requester's own policy, on any bucket", func() {
				own := func(who op.Identity, value string) op.Identity {
					return withUserPolicy(who, doc(stmt("Allow", "", "s3:GetObject", "*", `{"StringLike": {"aws:userid": "`+value+`"}}`)))
				}
				another := doc(stmt("Allow", `"*"`, "s3:PutObject", "arn:aws:s3:::*", ""))
				for tenant, who := range usersNamedBob() {
					Expect(granted(own(who, "bob"), tenant, another)).To(BeTrue(), "%q's bob", tenant)
					Expect(granted(own(who, tenant+"?bob"), tenant, another)).To(BeFalse(), "%q's bob", tenant)
				}
				// An account's user reaches another owner's bucket by both policies.
				for tenant := range targets {
					user := accountIdentity(ownAcct, "bob", meta.IdentityRGW)
					Expect(granted(own(user, "bob"), tenant, allow(""))).To(BeTrue(), "an account's bob, %q's bucket", tenant)
					Expect(granted(own(user, "?bob"), tenant, allow(""))).To(BeFalse(), "an account's bob, %q's bucket", tenant)
				}
			})
		})
	}
})
