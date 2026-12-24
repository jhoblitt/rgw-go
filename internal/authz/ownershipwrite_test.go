package authz_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
)

// aclAnswer is what a write naming an ACL gets when writer sends it into a
// bucket of owner's: the ACL its object stores, or the S3 error code that
// refuses it.
type aclAnswer func(writer, owner meta.Owner) (acl.Policy, string)

func answers(code string) aclAnswer {
	return func(meta.Owner, meta.Owner) (acl.Policy, string) { return acl.Policy{}, code }
}

// ownersAlone stores the private ACL of the bucket's owner.
func ownersAlone(_, owner meta.Owner) (acl.Policy, string) { return ownerACL(owner), "" }

// writersOwn stores the writer's private ACL and grants.
func writersOwn(grants ...acl.Grant) aclAnswer {
	return func(writer, _ meta.Owner) (acl.Policy, string) { return withGrants(ownerACL(writer), grants...), "" }
}

// writersShared stores the writer's private ACL and perm for the bucket's
// owner, whose own object needs no second grant.
func writersShared(perm acl.Permission) aclAnswer {
	return func(writer, owner meta.Owner) (acl.Policy, string) {
		if writer.String() == owner.String() {
			return ownerACL(writer), ""
		}
		return withGrant(ownerACL(writer), userGrant(owner.String(), perm)), ""
	}
}

// writersGrants stores an ACL of the writer's that holds grants alone.
func writersGrants(grants ...acl.Grant) aclAnswer {
	return func(writer, _ meta.Owner) (acl.Policy, string) {
		return withGrants(acl.Policy{Owner: ownerACL(writer).Owner}, grants...), ""
	}
}

func withGrants(p acl.Policy, grants ...acl.Grant) acl.Policy {
	for _, g := range grants {
		p.ACL.AddGrant(g)
	}
	return p
}

const (
	// notSupported is ERR_ACLS_NOT_SUPPORTED's code, and disabledMessage the
	// message create_canned_acl sets with it
	// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_acl_s3.cc#L692-L697 at v21.1.2).
	notSupported    = "AccessControlListNotSupported"
	disabledMessage = "Cannot set ACLs when ObjectOwnership is BucketOwnerEnforced."

	ownerFull = "bucket-owner-full-control"
)

// aclWrite is a request that gives a new object its ACL: send makes shared's
// object new with the headers hdr, and answers what the request that carries
// them got.
type aclWrite struct {
	name string
	send func(ctx context.Context, h *s3.Handler, hdr ...string) *httptest.ResponseRecorder
}

// startUpload begins an upload of shared's object new, and is its id, empty
// when it is refused.
func startUpload(ctx context.Context, h *s3.Handler, hdr ...string) (string, *httptest.ResponseRecorder) {
	rec := serveRec(ctx, h, http.MethodPost, "/shared/new?uploads", "", hdr...)
	_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
	id, _, _ := strings.Cut(after, "</UploadId>")
	return id, rec
}

// finishUpload gives the upload its one part and completes it, and is the
// completed object's version, empty in a bucket without versioning.
func finishUpload(ctx context.Context, h *s3.Handler, id string) string {
	GinkgoHelper()
	rec := serveRec(ctx, h, http.MethodPut, "/shared/new?partNumber=1&uploadId="+id, "x")
	Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
	rec = serveRec(ctx, h, http.MethodPost, "/shared/new?uploadId="+id, completeOne)
	Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
	return headerAsSent(rec, "x-amz-version-id")
}

// headerAsSent is the header name spelled as radosgw spells it, which
// Header.Get, looking for the canonical form, misses.
func headerAsSent(rec *httptest.ResponseRecorder, name string) string {
	return strings.Join(rec.Header()[name], ",")
}

// everyone is public-read's grant.
var everyone = groupGrant(acl.GroupAllUsers, acl.PermRead)

var aclWrites = []aclWrite{
	{"PutObject", func(ctx context.Context, h *s3.Handler, hdr ...string) *httptest.ResponseRecorder {
		return serveRec(ctx, h, http.MethodPut, "/shared/new", "x", hdr...)
	}},
	{"CopyObject", func(ctx context.Context, h *s3.Handler, hdr ...string) *httptest.ResponseRecorder {
		return serveRec(ctx, h, http.MethodPut, "/shared/new", "", append([]string{"X-Amz-Copy-Source", "/bobbkt/o"}, hdr...)...)
	}},
	{"CreateMultipartUpload", func(ctx context.Context, h *s3.Handler, hdr ...string) *httptest.ResponseRecorder {
		id, rec := startUpload(ctx, h, hdr...)
		if rec.Code == http.StatusOK {
			finishUpload(ctx, h, id)
		}
		return rec
	}},
}

var _ = Describe("the ACL a write stores under a bucket's object ownership", func() {
	alices := func() acl.Policy { return ownerACL(userOwner("", "alice")) }
	admin := func() op.Identity { return adminOf(userIdentity("", "admin")) }
	system := func() op.Identity {
		i := adminOf(userIdentity("", "system"))
		i.System = true
		return i
	}
	for _, rel := range []struct {
		name    string
		release denc.Release
	}{{"Squid", denc.Squid}, {"Tentacle", denc.Tentacle}} {
		Describe("on "+rel.name, func() {
			var (
				f  *fixture
				h  *s3.Handler
				id op.Identity
			)
			// fresh is alice's bucket shared under o, which a policy opens to
			// allow's actions for everyone, bob sending the requests. Everyone
			// reads bob's bucket, a copy's source.
			fresh := func(o storedOwnership, allow string) {
				GinkgoHelper()
				f = newFixture(rel.release)
				f.addSharedBucket()
				f.setPolicy("bobbkt", doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::bobbkt/*", "")))
				f.setPolicy("shared", doc(stmt("Allow", `"*"`, allow, "arn:aws:s3:::shared/*", "")))
				f.setOwnership("shared", o)
				id = bob()
				h = writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: id} })
			}
			decode := func(b []byte) acl.Policy {
				GinkgoHelper()
				d := denc.NewDecoder(b)
				p := acl.DecodePolicy(d)
				Expect(d.Err()).NotTo(HaveOccurred())
				return p
			}
			// expectStoredAt checks the version of shared's object new, "" for
			// its plain one, carries want, and that a listing names want's owner.
			expectStoredAt := func(ctx context.Context, version string, want acl.Policy, what string) {
				GinkgoHelper()
				st, err := f.store.StatObject(ctx, f.record("", "shared"), meta.ObjKey{Name: "new", Instance: version})
				Expect(err).NotTo(HaveOccurred(), what)
				Expect(st.Exists).To(BeTrue(), what)
				Expect(decode(st.Attrs[meta.AttrACL])).To(Equal(decode(aclAttr(want))), what)
				id = admin()
				Expect(serveRec(ctx, h, http.MethodGet, "/shared?prefix=new", "").Body.String()).
					To(ContainSubstring("<Owner><ID>"+want.Owner.ID+"</ID><DisplayName>"+want.Owner.DisplayName+"</DisplayName></Owner>"), what)
			}
			expectStored := func(ctx context.Context, want acl.Policy, what string) {
				GinkgoHelper()
				expectStoredAt(ctx, "", want, what)
			}
			expectRefused := func(rec *httptest.ResponseRecorder, status int, code, what string) {
				GinkgoHelper()
				Expect(rec.Code).To(Equal(status), what)
				Expect(rec.Body.String()).To(ContainSubstring("<Code>"+code+"</Code>"), what)
				if code == notSupported {
					Expect(rec.Body.String()).To(ContainSubstring("<Message>"+disabledMessage+"</Message>"), what)
				}
				Expect(f.state(f.record("", "shared"), "new").Exists).To(BeFalse(), what)
			}

			DescribeTable("for an object sent",
				func(ctx SpecContext, hdr []string, enforced, preferred, writer aclAnswer) {
					alicesOwner, account := userOwner("", "alice"), meta.AccountOwner(ownAcct)
					for _, by := range []struct {
						name  string
						id    func() op.Identity
						owner meta.Owner
					}{
						{"bob's in alice's bucket", bob, alicesOwner},
						{"alice's in her own", alice, alicesOwner},
						{"an admin's in alice's", admin, alicesOwner},
						{"a system user's in alice's", system, alicesOwner},
						{"bob's in an account's", bob, account},
					} {
						for _, w := range aclWrites {
							for _, o := range storedOwnerships {
								want := writer
								switch {
								case o.enforced:
									want = enforced
								case o.name == "BucketOwnerPreferred":
									want = preferred
								}
								fresh(o, "s3:*")
								f.update("", "shared", func(i *meta.BucketInfo) { i.Owner = by.owner })
								f.setAttr("", "shared", meta.AttrACL, aclAttr(ownerACL(by.owner)))
								id = by.id()
								policy, code := want(id.Owner, by.owner)
								what := w.name + ", " + by.name + " under " + o.name
								rec := w.send(ctx, h, hdr...)
								if code != "" {
									expectRefused(rec, http.StatusBadRequest, code, what)
									continue
								}
								Expect(rec.Code).To(Equal(http.StatusOK), what)
								expectStored(ctx, policy, what)
							}
						}
					}
				},
				Entry("without an ACL", nil, aclAnswer(ownersAlone), writersOwn(), writersOwn()),
				Entry("with an empty canned ACL", []string{"X-Amz-Acl", ""}, aclAnswer(ownersAlone), writersOwn(), writersOwn()),
				Entry("with bucket-owner-full-control", []string{"X-Amz-Acl", ownerFull},
					aclAnswer(ownersAlone), aclAnswer(ownersAlone), writersShared(acl.PermFullControl)),
				Entry("with private", []string{"X-Amz-Acl", "private"}, answers(notSupported), writersOwn(), writersOwn()),
				Entry("with public-read", []string{"X-Amz-Acl", "public-read"},
					answers(notSupported), writersOwn(everyone), writersOwn(everyone)),
				Entry("with public-read-write", []string{"X-Amz-Acl", "public-read-write"}, answers(notSupported),
					writersOwn(everyone, groupGrant(acl.GroupAllUsers, acl.PermWrite)),
					writersOwn(everyone, groupGrant(acl.GroupAllUsers, acl.PermWrite))),
				Entry("with authenticated-read", []string{"X-Amz-Acl", "authenticated-read"}, answers(notSupported),
					writersOwn(groupGrant(acl.GroupAuthenticatedUsers, acl.PermRead)),
					writersOwn(groupGrant(acl.GroupAuthenticatedUsers, acl.PermRead))),
				Entry("with bucket-owner-read", []string{"X-Amz-Acl", "bucket-owner-read"},
					answers(notSupported), writersShared(acl.PermRead), writersShared(acl.PermRead)),
				Entry("with a canned ACL no release knows", []string{"X-Amz-Acl", "nope"},
					answers(notSupported), answers("InvalidArgument"), answers("InvalidArgument")),
				Entry("with bucket-owner-full-control in another case", []string{"X-Amz-Acl", "Bucket-Owner-Full-Control"},
					answers(notSupported), answers("InvalidArgument"), answers("InvalidArgument")),
				Entry("with a grant header", []string{"X-Amz-Grant-Read", `id="alice"`}, answers(notSupported),
					writersGrants(userGrant("alice", acl.PermRead)), writersGrants(userGrant("alice", acl.PermRead))),
				Entry("with a grant header giving alice full control", []string{"X-Amz-Grant-Full-Control", `id="alice"`}, answers(notSupported),
					writersGrants(userGrant("alice", acl.PermFullControl)), writersGrants(userGrant("alice", acl.PermFullControl))),
				Entry("with an empty grant header", []string{"X-Amz-Grant-Read", ""}, answers(notSupported), writersGrants(), writersGrants()),
				Entry("with a grant header naming nobody", []string{"X-Amz-Grant-Read", "junk"},
					answers(notSupported), answers("InvalidArgument"), answers("InvalidArgument")),
				Entry("with a grant header beside bucket-owner-full-control", []string{"X-Amz-Grant-Read", `id="alice"`, "X-Amz-Acl", ownerFull},
					answers("InvalidRequest"), answers("InvalidRequest"), answers("InvalidRequest")),
			)

			It("gives an anonymous writer's object to the bucket's owner, and the writer nothing where the bucket's owner owns it", func(ctx SpecContext) {
				writers := withGrant(acl.Policy{Owner: alices().Owner}, acl.Grant{Type: acl.GranteeCanonUser, ID: "anonymous", Permission: acl.PermFullControl})
				shared := withGrant(withGrant(acl.Policy{Owner: alices().Owner}, acl.Grant{Type: acl.GranteeCanonUser, ID: "anonymous", Permission: acl.PermFullControl}),
					userGrant("alice", acl.PermFullControl))
				for _, w := range aclWrites {
					for _, o := range storedOwnerships {
						plain, full := writers, shared
						switch {
						case o.enforced:
							plain, full = alices(), alices()
						case o.name == "BucketOwnerPreferred":
							full = alices()
						}
						for _, c := range []struct {
							canned string
							want   acl.Policy
						}{{"", plain}, {ownerFull, full}} {
							fresh(o, "s3:*")
							id = anon()
							Expect(w.send(ctx, h, "X-Amz-Acl", c.canned).Code).To(Equal(http.StatusOK))
							expectStored(ctx, c.want, w.name+" with "+c.canned+" under "+o.name)
						}
					}
				}
			})

			It("gives an object to the owner the bucket's ACL names, not its instance record's", func(ctx SpecContext) {
				carols := ownerACL(userOwner("", "carol"))
				stored := func() acl.Policy { return decode(f.state(f.record("", "shared"), "new").Attrs[meta.AttrACL]) }
				for _, w := range aclWrites {
					for _, c := range []struct {
						o      storedOwnership
						canned string
					}{{enforcedOwnership, ""}, {enforcedOwnership, ownerFull}, {storedOwnerships[1], ownerFull}} {
						fresh(c.o, "s3:*")
						f.setAttr("", "shared", meta.AttrACL, aclAttr(carols))
						what := w.name + " with " + c.canned + " under " + c.o.name
						Expect(w.send(ctx, h, "X-Amz-Acl", c.canned).Code).To(Equal(http.StatusOK), what)
						Expect(stored()).To(Equal(decode(aclAttr(carols))), what)
					}
				}
			})

			It("leaves the writer no right to an object the bucket's owner owns, once ACLs decide again", func(ctx SpecContext) {
				for _, w := range aclWrites {
					for _, c := range []struct {
						o      storedOwnership
						canned string
						bobs   int
					}{
						{enforcedOwnership, "", http.StatusForbidden},
						{enforcedOwnership, ownerFull, http.StatusForbidden},
						{storedOwnerships[1], ownerFull, http.StatusForbidden},
						{storedOwnerships[1], "", http.StatusOK},
						{storedOwnerships[2], ownerFull, http.StatusOK},
					} {
						what := w.name + " with " + c.canned + " under " + c.o.name
						fresh(c.o, "s3:*")
						Expect(w.send(ctx, h, "X-Amz-Acl", c.canned).Code).To(Equal(http.StatusOK), what)
						f.setOwnership("shared", storedOwnerships[2])
						f.setPolicy("shared", doc(stmt("Allow", `"*"`, "s3:ListBucket", "arn:aws:s3:::shared", "")))
						Expect(serveRec(ctx, h, http.MethodGet, "/shared/new", "").Code).To(Equal(c.bobs), "bob, %s", what)
						if c.canned == ownerFull || c.o.enforced {
							id = alice()
							Expect(serveRec(ctx, h, http.MethodGet, "/shared/new", "").Code).To(Equal(http.StatusOK), "alice, %s", what)
						}
					}
				}
			})

			It("completes an upload begun before BucketOwnerEnforced into the bucket owner's object, and any other with the ACL it was begun with", func(ctx SpecContext) {
				for _, by := range []func() op.Identity{bob, alice} {
					for _, versioned := range []bool{false, true} {
						for _, begun := range storedOwnerships {
							for _, done := range storedOwnerships {
								fresh(begun, "s3:*")
								id = by()
								what := id.User.UserID.ID + "'s begun under " + begun.name + ", completed under " + done.name
								haveVersion := BeEmpty()
								if versioned {
									haveVersion = Not(BeEmpty())
									f.update("", "shared", func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
									what += ", versioned"
								}
								hdr, want := []string{"X-Amz-Acl", "public-read"}, publicRead(id.Owner)
								if begun.enforced {
									hdr, want = nil, alices()
								}
								if done.enforced {
									want = alices()
								}
								upload, rec := startUpload(ctx, h, hdr...)
								Expect(rec.Code).To(Equal(http.StatusOK), what)
								f.setOwnershipTo("shared", done)
								version := finishUpload(ctx, h, upload)
								Expect(version).To(haveVersion, what)
								expectStoredAt(ctx, version, want, what)
							}
						}
					}
				}
			})

			It("names the upload's owner in ListParts, and in ListMultipartUploads its initiator as the owner too", func(ctx SpecContext) {
				for _, o := range storedOwnerships {
					for _, canned := range []string{"", ownerFull} {
						want := "bob"
						if o.enforced || o.name == "BucketOwnerPreferred" && canned == ownerFull {
							want = "alice"
						}
						fresh(o, "s3:*")
						upload, _ := startUpload(ctx, h, "X-Amz-Acl", canned)
						Expect(serveRec(ctx, h, http.MethodGet, "/shared/new?uploadId="+upload, "").Body.String()).
							To(ContainSubstring("<Owner><ID>"+want+"</ID>"), "%q under %s", canned, o.name)
						id = alice()
						Expect(serveRec(ctx, h, http.MethodGet, "/shared?uploads", "").Body.String()).
							To(ContainSubstring("<Initiator><ID>bob</ID><DisplayName>bob</DisplayName></Initiator>"+
								"<Owner><ID>bob</ID><DisplayName>bob</DisplayName></Owner>"), "%q under %s", canned, o.name)
					}
				}
			})

			It("refuses a requester before it judges the ACL", func(ctx SpecContext) {
				for _, w := range aclWrites {
					fresh(enforcedOwnership, "s3:PutObject")
					f.setPolicy("shared", doc(stmt("Allow", `"*"`, "s3:PutObject", "arn:aws:s3:::shared/*", ""),
						stmt("Deny", `"*"`, "s3:PutObjectAcl", "arn:aws:s3:::shared/*", "")))
					expectRefused(w.send(ctx, h, "X-Amz-Acl", "public-read"), http.StatusForbidden, "AccessDenied", w.name+" denied s3:PutObjectAcl")
					expectRefused(w.send(ctx, h, "X-Amz-Grant-Read", `id="alice"`), http.StatusForbidden, "AccessDenied", w.name+" denied s3:PutObjectAcl")
					fresh(enforcedOwnership, "s3:PutObject")
					expectRefused(w.send(ctx, h, "X-Amz-Acl", "public-read"), http.StatusBadRequest, notSupported, w.name+" with s3:PutObject alone")
					expectRefused(w.send(ctx, h, "X-Amz-Grant-Read", `id="alice"`), http.StatusBadRequest, notSupported, w.name+" with s3:PutObject alone")
					Expect(w.send(ctx, h, "X-Amz-Acl", ownerFull).Code).To(Equal(http.StatusOK), "%s with s3:PutObject alone", w.name)
					fresh(enforcedOwnership, "s3:GetObject")
					expectRefused(w.send(ctx, h, "X-Amz-Acl", "private"), http.StatusForbidden, "AccessDenied", w.name+" without s3:PutObject")
				}
			})

			It("answers a public ACL under a block of public ACLs as v21 orders the two", func(ctx SpecContext) {
				for _, w := range aclWrites {
					fresh(enforcedOwnership, "s3:*")
					f.setAttr("", "shared", op.AttrPublicAccess, pabAttr(acl.PublicAccessBlock{BlockPublicACLs: true}))
					status, code := http.StatusBadRequest, notSupported
					if w.name == "PutObject" {
						status, code = http.StatusForbidden, "AccessDenied"
					}
					expectRefused(w.send(ctx, h, "X-Amz-Acl", "public-read"), status, code, w.name)
					expectRefused(w.send(ctx, h, "X-Amz-Grant-Read", `uri="http://acs.amazonaws.com/groups/global/AllUsers"`),
						http.StatusBadRequest, notSupported, w.name+" with a grant header")
					Expect(w.send(ctx, h, "X-Amz-Acl", ownerFull).Code).To(Equal(http.StatusOK), w.name)
				}
			})

			It("gives an object another account's user writes to the bucket's account under BucketOwnerEnforced", func(ctx SpecContext) {
				for _, o := range storedOwnerships {
					fresh(o, "s3:*")
					f.setOwnership("acctbkt", o)
					f.setPolicy("acctbkt", doc(stmt("Allow", awsPrincipal("arn:aws:iam::"+otherAcct+":root"), "s3:*", "arn:aws:s3:::acctbkt/*", "")))
					id = withUserPolicy(accountIdentity(otherAcct, "u2", meta.IdentityRGW), doc(stmt("Allow", "", "s3:*", "*", "")))
					Expect(serveRec(ctx, h, http.MethodPut, "/acctbkt/new", "x").Code).To(Equal(http.StatusOK), o.name)
					want := otherAcct
					if o.enforced {
						want = ownAcct
					}
					p := decode(f.state(f.record("", "acctbkt"), "new").Attrs[meta.AttrACL])
					Expect(p.Owner.ID).To(Equal(want), o.name)
					Expect(p.ACL.Grants).To(HaveLen(1), o.name)
					Expect(p.ACL.Grants[0].Grant.ID).To(Equal(want), o.name)
				}
			})

			It("keeps the owner of an object whose ACL PutObjectAcl sets to bucket-owner-full-control", func(ctx SpecContext) {
				for _, o := range storedOwnerships {
					if o.enforced {
						continue
					}
					fresh(o, "s3:*")
					Expect(serveRec(ctx, h, http.MethodPut, "/shared/new", "x").Code).To(Equal(http.StatusOK), o.name)
					Expect(serveRec(ctx, h, http.MethodPut, "/shared/new?acl", "", "X-Amz-Acl", ownerFull, "Content-Length", "0").Code).
						To(Equal(http.StatusOK), o.name)
					expectStored(ctx, withGrant(ownerACL(userOwner("", "bob")), userGrant("alice", acl.PermFullControl)), o.name)
				}
			})
		})
	}
})

// setOwnershipTo is setOwnership for a bucket that may hold another setting,
// which a nil attr removes.
func (f *fixture) setOwnershipTo(bucket string, o storedOwnership) {
	GinkgoHelper()
	if o.attr != nil {
		f.setOwnership(bucket, o)
		return
	}
	rec := f.record("", bucket)
	Expect(f.store.PutBucketAttrs(f.ctx, rec, nil, []string{acl.AttrOwnershipControls})).To(Succeed())
}
