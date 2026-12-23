package authz_test

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/s3"
)

// The access levels rgw_str_to_perm names
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L2702-L2716 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L2758-L2772 at v20.2.4).
const (
	levelNone      = acl.PermNone
	levelRead      = acl.PermRead
	levelWrite     = acl.PermWrite
	levelReadWrite = acl.PermRead | acl.PermWrite
	levelFull      = acl.PermFullControl
)

var levelNames = map[acl.Permission]string{
	levelNone: "none", levelRead: "read", levelWrite: "write", levelReadWrite: "readwrite", levelFull: "full",
}

// subuserOf is id signed by the key of its subuser "sub", which holds level.
func subuserOf(id op.Identity, level acl.Permission) op.Identity {
	id.SubUser = "sub"
	id.User.SubUsers = map[string]meta.SubUser{"sub": {Name: "sub", Perm: uint32(level)}}
	return id
}

func aliceTyped(t meta.IdentityType) op.Identity {
	id := alice()
	id.User.Type = t
	return id
}

// createActions are s3:CreateBucket and the actions op.CreateBucket
// authorizes beside it for what a request asks of the bucket.
var createActions = []policy.Action{
	policy.S3CreateBucket, policy.S3PutBucketAcl, policy.S3PutBucketObjectLockConfiguration,
	policy.S3PutBucketVersioning, policy.S3PutBucketOwnershipControls,
}

// levelRequest is id's request for bucket and key "o", with rec as its
// bucket and st as its object.
func levelRequest(id op.Identity, bucket string, rec *op.BucketRecord, st *op.ObjectState) *op.Request {
	r := &op.Request{
		Method: http.MethodPut, Header: http.Header{}, Query: url.Values{}, RemoteAddr: "10.9.9.9:1",
		Tenant: id.Tenant, Bucket: bucket, Identity: id, BucketRec: rec, ObjState: st,
	}
	if st != nil {
		r.Object = st.Key
	}
	return r
}

func levelUser(e *authz.Evaluator, id op.Identity, a policy.Action) error {
	return e.VerifyUser(context.Background(), levelRequest(id, "new", nil, nil), a)
}

// aliceBucket is a bucket alice owns, by its instance and its ACL, with attrs
// beside the ACL.
func aliceBucket(attrs map[string][]byte) *op.BucketRecord {
	rec := &op.BucketRecord{
		Info:  meta.BucketInfo{Bucket: meta.BucketID{Name: "owned"}, Owner: aliceOwner},
		Attrs: map[string][]byte{meta.AttrACL: aclAttr(ownerACL(aliceOwner))},
	}
	maps.Copy(rec.Attrs, attrs)
	return rec
}

// objectIn is an object of alice's in rec, or of bob's when rec is
// BucketOwnerEnforced.
func objectIn(rec *op.BucketRecord) *op.ObjectState {
	owner := aliceOwner
	if acl.OwnershipOf(rec.Attrs) == acl.BucketOwnerEnforced {
		owner = userOwner("", "bob")
	}
	return &op.ObjectState{
		Bucket: rec, Key: meta.ObjKey{Name: "o"}, Exists: true,
		Attrs: map[string][]byte{meta.AttrACL: aclAttr(ownerACL(owner))},
	}
}

// levelActions is one action of each permission a level may lack.
var levelActions = map[acl.Permission]policy.Action{
	acl.PermRead: policy.S3GetObject, acl.PermWrite: policy.S3PutObject,
	acl.PermReadACP: policy.S3GetObjectAcl, acl.PermWriteACP: policy.S3PutObjectAcl,
}

// levelForms are the checks on a bucket alice owns or an object in it, each
// through one of the evaluator's methods.
var levelForms = map[string]func(e *authz.Evaluator, id op.Identity, rec *op.BucketRecord, a policy.Action, perm acl.Permission) error{
	"VerifyBucket": func(e *authz.Evaluator, id op.Identity, rec *op.BucketRecord, a policy.Action, perm acl.Permission) error {
		return e.VerifyBucket(context.Background(), levelRequest(id, "owned", rec, nil), a, perm)
	},
	"VerifyBucketOwnerOrPolicy": func(e *authz.Evaluator, id op.Identity, rec *op.BucketRecord, a policy.Action, perm acl.Permission) error {
		return e.VerifyBucketOwnerOrPolicy(context.Background(), levelRequest(id, "owned", rec, nil), a, perm)
	},
	"VerifyBucketIn": func(e *authz.Evaluator, id op.Identity, rec *op.BucketRecord, a policy.Action, perm acl.Permission) error {
		return e.VerifyBucketIn(context.Background(), levelRequest(id, "owned", rec, nil), a, perm, rec, meta.ObjKey{Name: "o"})
	},
	"VerifyMarkerIn": func(e *authz.Evaluator, id op.Identity, rec *op.BucketRecord, a policy.Action, perm acl.Permission) error {
		return e.VerifyMarkerIn(context.Background(), levelRequest(id, "owned", rec, nil), a, perm, rec, meta.ObjKey{Name: "o"})
	},
	"VerifyObject": func(e *authz.Evaluator, id op.Identity, rec *op.BucketRecord, a policy.Action, perm acl.Permission) error {
		return e.VerifyObject(context.Background(), levelRequest(id, "owned", rec, objectIn(rec)), a, perm)
	},
	"VerifyObjectIn": func(e *authz.Evaluator, id op.Identity, rec *op.BucketRecord, a policy.Action, perm acl.Permission) error {
		return e.VerifyObjectIn(context.Background(), levelRequest(id, "owned", rec, nil), a, perm, rec, objectIn(rec))
	},
}

// A subuser's access level is a permission mask radosgw reads only where it
// evaluates an ACL, so that a subuser of any level creates and lists its
// user's buckets (docs/ceph-upstream-bugs.md, "radosgw applies a subuser's
// access level only where an ACL is evaluated").
var _ = Describe("a subuser's access level", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context("on "+rel.String(), func() {
			var e *authz.Evaluator
			BeforeEach(func() { e = authz.New(evalConfig(rel)) })

			// passed is which of the two actions on no bucket id passes, each
			// refusal an access denial.
			passed := func(id op.Identity) []policy.Action {
				GinkgoHelper()
				got := []policy.Action{}
				for _, a := range []policy.Action{policy.S3ListAllMyBuckets, policy.S3CreateBucket} {
					err := levelUser(e, id, a)
					if err == nil {
						got = append(got, a)
						continue
					}
					Expect(err).To(MatchError(op.ErrAccessDenied), a.String())
				}
				return got
			}
			const list, create = policy.S3ListAllMyBuckets, policy.S3CreateBucket

			DescribeTable("limits what no policy decides on no bucket",
				func(level acl.Permission, want ...policy.Action) {
					Expect(passed(subuserOf(alice(), level))).To(Equal(want))
					Expect(passed(subuserOf(userIdentity("t1", "alice"), level))).To(Equal(want), "in a tenant")
				},
				Entry("none", levelNone),
				Entry("read lists", levelRead, list),
				Entry("write creates", levelWrite, create),
				Entry("readwrite does both", levelReadWrite, list, create),
				Entry("full does both", levelFull, list, create),
			)

			Describe("behind the S3 handler", func() {
				var (
					id op.Identity
					h  *s3.Handler
				)
				BeforeEach(func() {
					h = writeHandler(newFixture(rel), func() *op.AuthResult { return &op.AuthResult{Identity: id} })
				})
				// radosgw answers a bare -EACCES, whose document has no message.
				expectRefused := func(rec *httptest.ResponseRecorder) {
					GinkgoHelper()
					Expect(rec.Code).To(Equal(http.StatusForbidden))
					Expect(rec.Body.String()).To(ContainSubstring(`<Error><Code>AccessDenied</Code><Message></Message>`))
				}

				It("refuses with AccessDenied and no message", func(ctx SpecContext) {
					id = subuserOf(alice(), levelWrite)
					expectRefused(serveRec(ctx, h, http.MethodGet, "/", ""))
					id = subuserOf(alice(), levelRead)
					expectRefused(serveRec(ctx, h, http.MethodPut, "/new", ""))
				})

				// RGWCreateBucket::verify_permission asks for the permission first
				// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L3228-L3244 at v19.2.7,
				// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3456-L3472 at v20.2.4).
				It("refuses a create before it counts the user's buckets", func(ctx SpecContext) {
					atLimit := func(level acl.Permission) op.Identity {
						sub := subuserOf(alice(), level)
						sub.User.MaxBuckets = 1
						return sub
					}
					id = atLimit(levelRead)
					expectRefused(serveRec(ctx, h, http.MethodPut, "/new", ""))
					id = atLimit(levelWrite)
					rec := serveRec(ctx, h, http.MethodPut, "/new", "")
					Expect(rec.Code).To(Equal(http.StatusBadRequest))
					Expect(rec.Body.String()).To(ContainSubstring("<Code>TooManyBuckets</Code>"))
				})
			})

			It("limits a key whose subuser the user does not have to nothing", func() {
				id := subuserOf(alice(), levelFull)
				id.SubUser = "gone"
				Expect(passed(id)).To(BeEmpty())
			})

			It("limits a stored level that is none of radosgw's to the permissions in it", func() {
				Expect(passed(subuserOf(alice(), levelRead|acl.PermReadObjs))).To(Equal([]policy.Action{list}))
				Expect(passed(subuserOf(alice(), acl.PermInvalid))).To(BeEmpty())
			})

			DescribeTable("limits a subuser of a user of any type outside an account",
				func(t meta.IdentityType) {
					Expect(passed(subuserOf(aliceTyped(t), levelRead))).To(Equal([]policy.Action{list}))
				},
				Entry("none", meta.IdentityNone),
				Entry("rgw", meta.IdentityRGW),
				Entry("keystone", meta.IdentityKeystone),
				Entry("ldap", meta.IdentityLDAP),
				Entry("web", meta.IdentityWeb),
			)

			DescribeTable("leaves every other requester its answer, whatever the level",
				func(id func() op.Identity, want ...policy.Action) {
					for level, name := range levelNames {
						Expect(passed(subuserOf(id(), level))).To(Equal(want), "a subuser of level %s", name)
					}
				},
				Entry("an account's user, whom a policy must allow",
					func() op.Identity { return accountIdentity(ownAcct, "acct", meta.IdentityRGW) }),
				Entry("an account's user a policy allows",
					func() op.Identity {
						return withUserPolicy(accountIdentity(ownAcct, "acct", meta.IdentityRGW), doc(stmt("Allow", "", "s3:*", "*", "")))
					}, list, create),
				Entry("an account's root",
					func() op.Identity { return accountIdentity(ownAcct, "root", meta.IdentityRoot) }, list, create),
				Entry("an admin or system user", func() op.Identity { return adminOf(alice()) }, list, create),
				Entry("a role, whom a policy must allow", func() op.Identity { return aliceTyped(meta.IdentityRole) }),
			)

			It("does not limit a user's own key", func() {
				id := subuserOf(alice(), levelNone)
				id.SubUser = ""
				Expect(passed(id)).To(Equal([]policy.Action{list, create}))
			})

			It("does not change the anonymous user's answers", func() {
				Expect(passed(anon())).To(Equal([]policy.Action{list}))
			})

			DescribeTable("leaves a policy its decision",
				func(level acl.Permission, text string, want ...policy.Action) {
					Expect(passed(withUserPolicy(subuserOf(alice(), level), text))).To(Equal(want))
				},
				Entry("an Allow grants what the level lacks", levelNone,
					doc(stmt("Allow", "", "s3:CreateBucket", "arn:aws:s3:::new", "")), create),
				Entry("an Allow of another bucket grants nothing", levelRead,
					doc(stmt("Allow", "", "s3:CreateBucket", "arn:aws:s3:::other", "")), list),
				Entry("an Allow of s3:* grants both", levelNone, doc(stmt("Allow", "", "s3:*", "*", "")), list, create),
				Entry("a Deny refuses what the level holds", levelFull,
					doc(stmt("Deny", "", "s3:CreateBucket", "*", "")), list),
				Entry("a Deny refuses beside an Allow", levelRead,
					doc(stmt("Allow", "", "s3:*", "*", ""), stmt("Deny", "", "s3:CreateBucket", "*", "")), list),
			)

			It("asks no level of a create's other actions, which a policy may refuse", func() {
				for level, name := range levelNames {
					for _, a := range createActions[1:] {
						Expect(levelUser(e, subuserOf(alice(), level), a)).To(Succeed(), "%s, a subuser of level %s", a, name)
						deny := doc(stmt("Deny", "", a.String(), "arn:aws:s3:::new", ""))
						Expect(levelUser(e, withUserPolicy(subuserOf(alice(), level), deny), a)).
							To(MatchError(op.ErrAccessDenied), "%s under its Deny, a subuser of level %s", a, name)
					}
				}
			})

			It("refuses an action no permission covers to a level below full alone", func() {
				a := policy.SNSListTopics
				Expect(acl.PermFor(a)).To(Equal(acl.PermInvalid))
				for level, name := range levelNames {
					err := levelUser(e, subuserOf(alice(), level), a)
					if level == levelFull {
						Expect(err).NotTo(HaveOccurred(), name)
						continue
					}
					Expect(err).To(MatchError(op.ErrAccessDenied), name)
				}
				for name, id := range map[string]op.Identity{
					"the user's own key": alice(), "an admin's subuser": adminOf(subuserOf(alice(), levelNone)),
				} {
					Expect(levelUser(e, id, a)).To(Succeed(), name)
				}
			})

			DescribeTable("limits the owner of a bucket and of its objects in every check",
				func(attrs map[string][]byte) {
					for name, check := range levelForms {
						for level, levelName := range levelNames {
							for perm, a := range levelActions {
								err := check(e, subuserOf(alice(), level), aliceBucket(attrs), a, perm)
								if level&perm == perm {
									Expect(err).NotTo(HaveOccurred(), "%s of %s, level %s", name, a, levelName)
								} else {
									Expect(err).To(MatchError(op.ErrAccessDenied), "%s of %s, level %s", name, a, levelName)
								}
							}
						}
					}
				},
				Entry("by their ACLs", nil),
				Entry("under BucketOwnerEnforced, of another user's object too",
					map[string][]byte{acl.AttrOwnershipControls: enforcedOwnership.attr}),
			)

			DescribeTable("leaves a bucket policy its decision on a bucket the user owns",
				func(principal string, want bool) {
					rec := aliceBucket(map[string][]byte{attrIAMPolicy: []byte(doc(
						stmt("Allow", awsPrincipal(principal), "s3:PutObject", "arn:aws:s3:::owned/*", "")))})
					err := levelForms["VerifyBucketIn"](e, subuserOf(alice(), levelRead), rec, policy.S3PutObject, acl.PermWrite)
					if want {
						Expect(err).NotTo(HaveOccurred())
					} else {
						Expect(err).To(MatchError(op.ErrAccessDenied))
					}
				},
				Entry("an Allow that names the user names its subusers", "arn:aws:iam:::user/alice", true),
				Entry("an Allow that names the subuser", "arn:aws:iam:::user/alice:sub", true),
				Entry("an Allow that names another subuser", "arn:aws:iam:::user/alice:other", false),
			)
		})
	}
})
